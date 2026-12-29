/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"fmt"
	"slices"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/k8s"
)

// The deletion of a VM waits for the operation its host still runs. The host
// may run it without an end (a per-host agent waits for a host helper that
// does not answer for as long as that takes), so an operator's force-delete
// releases the VM at some point. The bounds differ by what the host runs:
//
//   - the VM's own Delete is at the host already, so a release loses nothing
//     the manager would still send: ForceReleaseDeleteAfter;
//   - a Create or a power operation comes before the signed Delete, which is
//     never sent once the VM is released: a release while the host is healthy
//     would leave a running guest nobody manages. The manager does not know
//     the agent's Create deadline (it depends on the agent's image size cap).
//     It waits until the Host has had an unhealthy component for a while, a
//     sign (not a proof, hostUnhealthySince) that the operation does not go on
//     (ForceReleaseHostDownAfter), or for ForceReleaseCap.
//
// A test of the agent (internal/agent/daemon) checks the bounds against the
// agent's real step deadlines.
const (
	// ForceReleaseDeleteAfter is how long after its delivery a force-delete
	// waits for a Delete its host still runs: the per-host agent's deadline
	// of one step of a Delete (15 minutes) and a margin of 5 minutes. A Delete
	// has four steps, so a healthy one can take longer. Releasing its VM early
	// costs little: the host has the Delete and finishes it, but the VM's
	// address claims stay Orphaned until a claim_release.
	ForceReleaseDeleteAfter = 20 * time.Minute
	// ForceReleaseHostDownAfter is how long the Host must have reported an
	// unhealthy component, and the attempt have been delivered, before a
	// force-delete no longer waits for a Create, a power operation or a
	// Reconfigure its host still runs: longer than a restart of the host's
	// services or an upgrade of its components.
	ForceReleaseHostDownAfter = 20 * time.Minute
	// ForceReleaseCap is how long after its delivery a force-delete waits, in
	// any case, for a Create its host still runs, so that nothing waits for
	// ever: some waits at the host leave its components healthy. It is above
	// the per-host agent's Create deadline for an image size cap of up to
	// about 2 TB (about an hour for the default cap). For a power operation or
	// a Reconfigure it is sentAttemptDeadline, at which the VM's Delete
	// supersedes it on a host that is not in fencing mode.
	ForceReleaseCap = 24 * time.Hour
	// ForceReleaseHostGoneAfter is how long the Host must have reported that
	// no answer of its agent verifies (AgentAnswerVerified not True) before a
	// force-delete takes the host for gone: longer than a restart of its agent
	// or of the host, or a short network partition.
	ForceReleaseHostGoneAfter = 20 * time.Minute
)

// stillExecutingAfter is how long after its delivery an attempt its host
// signs still running is reported, for a VM being deleted, as
// OperationStillExecuting instead of OperationInProgress: longer than a usual
// delete, whose guest has a minute to shut down.
const stillExecutingAfter = 2 * time.Minute

// operationExecuting records that a, delivered, is still running by its
// host's signed answer: OperationInProgress, and, for a VM being deleted,
// OperationStillExecuting (reportUnended) when there is more to say
// (sayUnended).
func (r *VirtualMachineReconciler) operationExecuting(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine,
	ia identityAttempt, a *infravirtrigaudiov1beta1.OperationAttempt) ctrl.Result {
	f := forceHoldOf(ctx)
	if f == nil || !r.sayUnended(ctx, ia, a) {
		return r.operationInProgress(ctx, vm, a, operationPollInterval)
	}
	r.reportUnended(ctx, vm, a, f)
	return ctrl.Result{RequeueAfter: operationPollInterval}
}

// lateFor reports whether a was delivered stillExecutingAfter ago (a delivery
// in the future, from an edited status, counts as now).
func (r *VirtualMachineReconciler) lateFor(a *infravirtrigaudiov1beta1.OperationAttempt) bool {
	return r.now().Sub(a.LastTransitionTime.Time) >= stillExecutingAfter
}

// sayUnended reports whether the Ready condition of a VM being deleted says
// more about its attempt a, not ended, than that it is in flight: a takes
// longer than usual, a force-delete waits for it, or the manager's term does.
func (r *VirtualMachineReconciler) sayUnended(ctx context.Context, ia identityAttempt, a *infravirtrigaudiov1beta1.OperationAttempt) bool {
	return ia.force || r.lateFor(a) || r.termOf(ctx, ia.providerCR, a).wait != ""
}

// reportUnended writes the Ready condition of a VM being deleted whose
// attempt a has not ended: OperationStillExecuting, with when a force-delete
// is honoured. The message is the same whether the host answered this
// time or not, and changes only with its facts, so a missed answer neither
// changes the time an operator reads nor writes a status. When the host has
// signed that it holds no record of a and refuses new operations (notTaken),
// the message says so and does not offer to release the VM.
func (r *VirtualMachineReconciler) reportUnended(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine,
	a *infravirtrigaudiov1beta1.OperationAttempt, f *forceHold) {
	in, h := f.facts(ctx, vm, a.Kind)
	msg := unendedMessage(a)
	if a.Kind != infravirtrigaudiov1beta1.OperationAttemptKindDelete {
		msg += "; the VM's Delete is sent once it ends"
	}
	if r.lateFor(a) && h != nil && agentHostGateApplies(f.provider) {
		if cause := hostNotReadyCause(h); cause != "" {
			msg += fmt.Sprintf(". Host %s is not Ready: %s", a.HostID, cause)
		}
	}
	bound := forceBound(in)
	if cause := r.notTaken(a, in, h); cause != (refusalCause{}) && bound.never == "" {
		msg += notTakenMessage(cause, bound, f.force)
	} else {
		msg += bound.message(f.force)
	}
	k8s.SetReadyCondition(&vm.Status.Conditions, metav1.ConditionFalse, k8s.ReasonOperationStillExecuting, msg, vm.Generation)
	r.updateStatus(ctx, vm)
}

// unendedMessage says what a's marker records of a, which has not ended: only
// Accepted holds its host's receipt. A Sent attempt may never have reached the
// host. The text rests on the marker alone, so it does not change when the
// host answers one poll and not the next.
func unendedMessage(a *infravirtrigaudiov1beta1.OperationAttempt) string {
	at := a.LastTransitionTime.UTC().Format(time.RFC3339)
	switch a.Phase {
	case infravirtrigaudiov1beta1.OperationAttemptPhaseAccepted:
		return fmt.Sprintf("%s attempt %d was sent at %s and accepted by its host, which has not reported its end", a.Kind, a.Attempt, at)
	case infravirtrigaudiov1beta1.OperationAttemptPhaseSent:
		return fmt.Sprintf("%s attempt %d was sent at %s; no receipt of its host is recorded, and its host has not reported its end",
			a.Kind, a.Attempt, at)
	}
	return fmt.Sprintf("%s attempt %d was recorded at %s; whether it was sent is not recorded, and its host has not reported its end",
		a.Kind, a.Attempt, at)
}

// notTaken is why a's host had not taken a when it last answered, and what
// cures it, when the manager can say so from what the host signed: its last
// answer about a holds no record of it, no
// receipt of a is recorded, and the host refuses new operations by its last
// verified answer (the Host's conditions) or signed that it does not retire a
// because its store takes nothing now. It is empty otherwise: an unsigned
// refusal of the delivery, or a Host condition alone, says nothing about a. A
// Create is left out: a release loses no guest then. While no answer of the
// host verifies it is empty too, because what it signed before may be over.
//
// It is for the Ready message only: when a VM is released does not depend on it.
func (r *VirtualMachineReconciler) notTaken(a *infravirtrigaudiov1beta1.OperationAttempt, in forceFacts,
	h *infravirtrigaudiov1beta1.Host) refusalCause {
	if h == nil || !in.silentSince.IsZero() || a.Kind == infravirtrigaudiov1beta1.OperationAttemptKindCreate ||
		a.Phase != infravirtrigaudiov1beta1.OperationAttemptPhaseSent || a.Receipt != nil {
		return refusalCause{}
	}
	last := r.attemptAnswers.of(a.OpID)
	if !last.noRecord && !mutationOff(guardNotTakenVerified) {
		return refusalCause{}
	}
	const (
		refuses = "it refuses new operations because "
		of      = " (Host condition "
	)
	store := meta.FindStatusCondition(h.Status.Conditions, HostConditionAgentStorePressure)
	disk := meta.FindStatusCondition(h.Status.Conditions, HostConditionAgentStateDiskPressure)
	switch {
	case store != nil && store.Reason == reasonStoreFull:
		return refusalCause{why: refuses + "its operation store is above its size threshold" + of + HostConditionAgentStorePressure + ")",
			cure: "Resolve the operations that are open on the host, then re-key the Host (" + storeRecoveryDoc + ")"}
	case disk != nil && disk.Reason == reasonStateDiskLow:
		return refusalCause{why: refuses + "the filesystem of its agent's state directory is low on free space" + of +
			HostConditionAgentStateDiskPressure + ")", cure: "Free or add space on that filesystem (" + stateDiskDoc + ")"}
	case stateDiskMeasurementFailed(disk):
		return refusalCause{why: refuses + "it cannot measure the free space of its agent's state directory" + of +
			HostConditionAgentStateDiskPressure + ")", cure: "Repair what the agent's log on the host names (" + stateDiskDoc + ")"}
	case store != nil && store.Reason == reasonStoreCapacityNotMeasured, disk != nil && disk.Reason == reasonStateDiskNotMeasured:
		// The agent takes nothing for another reason, such as a quarantine,
		// which no cure below ends.
		return refusalCause{}
	case last.storeBusy:
		return refusalCause{why: "its operation store takes nothing now (store_busy)", cure: "Look at the Host's conditions " +
			HostConditionAgentStorePressure + " and " + HostConditionAgentStateDiskPressure + ", and at the agent's log on the host, for the cause"}
	}
	return refusalCause{}
}

// refusalCause is why a host takes no new operation, and what an operator does
// about it; empty when neither is known.
type refusalCause struct{ why, cure string }

// notTakenMessage is the end of a Ready message about an attempt its host had
// not taken (c: notTaken). It does not offer the annotations that release the
// VirtualMachine: nothing at the host would delete the VM then. It speaks of
// the host's last answer, because a delivery may still be on its way.
func notTakenMessage(c refusalCause, bound forceTime, force bool) string {
	orphan := infravirtrigaudiov1beta1.VirtualMachineOrphanOnDeleteAnnotation
	msg := ". Its host had not taken it when it last answered: it signed that it holds no record of it, and " + c.why + ". " + c.cure +
		"; the deletion goes on by itself once the host takes operations again"
	if force {
		return msg + bound.message(true) + ". Either release leaves the VM on its host, running if it runs now and managed by nobody; " +
			"to keep it managed, remove " + forceDeleteAnnotation
	}
	return msg + fmt.Sprintf(". Do not set %s=true or %s=true: either releases the VirtualMachine and leaves the VM on its host, "+
		"running if it runs now and managed by nobody", forceDeleteAnnotation, orphan)
}

// termState is what the manager's fencing term means for an attempt.
type termState struct {
	// fencing: the attempt's host is in fencing mode, or that is not known.
	fencing bool
	// wait is why the term does not cover the attempt; empty when it does.
	wait string
}

// termOf is what this manager's fencing term means for the attempt a. While it
// does not cover a (wait), a must neither be superseded nor given up by a
// force-delete: the host runs a's next step, and takes another operation of the
// VM, only after the term adopts a, and only an open attempt of a VM that
// exists is adopted. Closing a, or releasing its VM, before that would stop it
// on its host for good, with every Delete of the VM refused.
func (r *VirtualMachineReconciler) termOf(ctx context.Context, provider *infravirtrigaudiov1beta1.Provider,
	a *infravirtrigaudiov1beta1.OperationAttempt) termState {
	h := r.HostAnswers
	if h == nil || h.Fencing == nil || provider == nil {
		return termState{}
	}
	t, err := h.Trust.HostTrust(ctx, provider, a.HostID)
	switch {
	case err != nil:
		return termState{true, "the enrolment of its host cannot be read"}
	case !t.FencingMode:
		return termState{}
	case !h.readyAtTerm(provider, a.HostID, t.Enrolment.EnrolmentID):
		return termState{true, "its host has not activated this manager's term yet"}
	}
	st := h.fencingOf(provider, a.HostID)
	if st.adopt[a.OpID] || st.sent[a.OpID] {
		return termState{true, "this manager's term has not taken over the operation at its host yet"}
	}
	for _, ops := range st.orphans {
		if slices.Contains(ops, a.OpID) {
			return termState{true, "its host refused to hand the operation over to this manager's term"}
		}
	}
	return termState{fencing: true}
}
