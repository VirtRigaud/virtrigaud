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
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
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
//     sign (not a proof, forceReleaseAt) that the operation does not go on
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
	// about 2 TB (about an hour for the default cap). A power operation or a
	// Reconfigure is held as OperationOutcomeUnknown sooner
	// (sentAttemptDeadline), and is then superseded by the VM's Delete.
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

// forceReleaseAt is when a force-delete no longer waits for a, delivered and
// still run by its host, whose Host object is h (nil: not known). hostDown
// reports that h is ComponentsReady=False/ComponentUnhealthy, which shortens
// the wait.
//
// That reason is broader than a host helper that does not answer: the agent
// reports it for a digest mismatch, an unexpected system extension, a failed
// self-test or a digest limit too, and an operation may go on meanwhile (an
// image download). A force-delete may then release a VM whose Create still
// finishes, as a guest nobody manages.
func forceReleaseAt(a *infravirtrigaudiov1beta1.OperationAttempt, h *infravirtrigaudiov1beta1.Host) (at time.Time, hostDown bool) {
	sent := a.LastTransitionTime.Time
	if a.Kind == infravirtrigaudiov1beta1.OperationAttemptKindDelete {
		return sent.Add(ForceReleaseDeleteAfter), false
	}
	at = sent.Add(ForceReleaseCap)
	if repeatableKind(contracts.OperationKind(a.Kind)) {
		at = sent.Add(sentAttemptDeadline)
	}
	if h == nil {
		return at, false
	}
	c := meta.FindStatusCondition(h.Status.Conditions, infravirtrigaudiov1beta1.HostConditionComponentsReady)
	if c == nil || c.Status != metav1.ConditionFalse || c.Reason != infravirtrigaudiov1beta1.HostReasonComponentsUnhealthy {
		return at, false
	}
	since := sent
	if c.LastTransitionTime.After(since) {
		since = c.LastTransitionTime.Time
	}
	if down := since.Add(ForceReleaseHostDownAfter); down.Before(at) {
		return down, true
	}
	return at, true
}

// operationExecuting records that a, delivered, is still running by its
// host's signed answer: OperationInProgress, and, for a VM being deleted,
// OperationStillExecuting once it takes longer than usual or a force-delete
// waits for it (reportUnended). ia.result.forceNow says whether an honoured
// force-delete no longer waits.
func (r *VirtualMachineReconciler) operationExecuting(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine,
	ia identityAttempt, a *infravirtrigaudiov1beta1.OperationAttempt) ctrl.Result {
	if vm.DeletionTimestamp.IsZero() || (!r.lateFor(a) && !ia.force) {
		return r.operationInProgress(ctx, vm, a, operationPollInterval)
	}
	h, err := r.providerHost(ctx, ia.providerCR, a.HostID)
	if err != nil {
		h = nil
	}
	// The host answers: only what it runs, and the manager's term, count.
	at, hostDown := forceReleaseAt(a, h)
	t := forceTime{at: at, sooner: a.Kind != infravirtrigaudiov1beta1.OperationAttemptKindDelete && !hostDown,
		never: r.forceTermWait(ctx, ia.providerCR, a)}
	ia.result.forceNow = ia.force && t.due(r.now())
	r.reportUnended(ctx, vm, ia, a, h, t)
	return ctrl.Result{RequeueAfter: operationPollInterval}
}

// lateFor reports whether a was delivered stillExecutingAfter ago (a delivery
// in the future, from an edited status, counts as now).
func (r *VirtualMachineReconciler) lateFor(a *infravirtrigaudiov1beta1.OperationAttempt) bool {
	return r.now().Sub(a.LastTransitionTime.Time) >= stillExecutingAfter
}

// reportUnended writes the Ready condition of a VM being deleted whose
// attempt a has not ended: OperationStillExecuting, with when a force-delete
// is honoured (t). The message is the same whether the host answered this
// time or not, and changes only with its facts, so a missed answer neither
// changes the time an operator reads nor writes a status.
func (r *VirtualMachineReconciler) reportUnended(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine,
	ia identityAttempt, a *infravirtrigaudiov1beta1.OperationAttempt, h *infravirtrigaudiov1beta1.Host, t forceTime) {
	msg := fmt.Sprintf("%s attempt %d was delivered at %s and its host has not reported its end", a.Kind, a.Attempt,
		a.LastTransitionTime.UTC().Format(time.RFC3339))
	if a.Kind != infravirtrigaudiov1beta1.OperationAttemptKindDelete {
		msg += "; the VM's Delete is sent once it ends"
	}
	if r.lateFor(a) && h != nil && agentHostGateApplies(ia.providerCR) {
		if cause := hostNotReadyCause(h); cause != "" {
			msg += fmt.Sprintf(". Host %s is not Ready: %s", a.HostID, cause)
		}
	}
	msg += t.message(ia.force)
	k8s.SetReadyCondition(&vm.Status.Conditions, metav1.ConditionFalse, k8s.ReasonOperationStillExecuting, msg, vm.Generation)
	r.updateStatus(ctx, vm)
}

// forceTermWait is why a force-delete must not release a VM whose attempt a
// was delivered to a host under host-scoped fencing: this manager's term has
// not taken a over. The host runs a's next step only after the term adopts
// it, and only the attempt of a VM that exists is adopted, so a release
// before that would stop the operation on its host for good. It is "" when
// the term covers a, or without fencing.
func (r *VirtualMachineReconciler) forceTermWait(ctx context.Context, provider *infravirtrigaudiov1beta1.Provider,
	a *infravirtrigaudiov1beta1.OperationAttempt) string {
	h := r.HostAnswers
	if h == nil || h.Fencing == nil {
		return ""
	}
	t, err := h.Trust.HostTrust(ctx, provider, a.HostID)
	switch {
	case err != nil:
		return "the enrolment of its host cannot be read"
	case !t.FencingMode:
		return ""
	case !h.readyAtTerm(provider, a.HostID, t.Enrolment.EnrolmentID):
		return "its host has not activated this manager's term yet"
	}
	st := h.fencingOf(provider, a.HostID)
	if st.adopt[a.OpID] || st.sent[a.OpID] {
		return "this manager's term has not taken over the operation at its host yet"
	}
	for _, ops := range st.orphans {
		if slices.Contains(ops, a.OpID) {
			return "its host refused to hand the operation over to this manager's term"
		}
	}
	return ""
}
