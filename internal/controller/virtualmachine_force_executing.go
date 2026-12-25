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
	// (sentAttemptDeadline), and is then released.
	ForceReleaseCap = 24 * time.Hour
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
// waits for it. The message says when a force-delete is honoured, and
// ia.result.forceNow whether that is now. The message changes only with its
// facts, so an unchanged wait writes no status.
func (r *VirtualMachineReconciler) operationExecuting(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine,
	ia identityAttempt, a *infravirtrigaudiov1beta1.OperationAttempt) ctrl.Result {
	// A delivery in the future (an edited status) counts as now.
	late := r.now().Sub(a.LastTransitionTime.Time) >= stillExecutingAfter
	if vm.DeletionTimestamp.IsZero() || (!late && !ia.force) {
		return r.operationInProgress(ctx, vm, a, operationPollInterval)
	}
	msg := fmt.Sprintf("%s attempt %d was delivered at %s and its host still reports it running", a.Kind, a.Attempt,
		a.LastTransitionTime.UTC().Format(time.RFC3339))
	if a.Kind != infravirtrigaudiov1beta1.OperationAttemptKindDelete {
		msg += "; the VM's Delete is sent once it ends"
	}
	h, err := r.providerHost(ctx, ia.providerCR, a.HostID)
	if err != nil {
		h = nil
	}
	if late && h != nil && agentHostGateApplies(ia.providerCR) {
		if cause := hostNotReadyCause(h); cause != "" {
			msg += fmt.Sprintf(". Host %s is not Ready: %s", a.HostID, cause)
		}
	}
	at, hostDown := forceReleaseAt(a, h)
	when := "at " + at.UTC().Format(time.RFC3339)
	if a.Kind != infravirtrigaudiov1beta1.OperationAttemptKindDelete && !hostDown {
		when += fmt.Sprintf(", or sooner if its host reports an unhealthy component for %s", ForceReleaseHostDownAfter)
	}
	switch wait := r.forceTermWait(ctx, ia, a); {
	case ia.force && wait != "":
		msg += forceWaitsMessage(wait)
	case ia.force:
		ia.result.forceNow = !r.now().Before(at)
		msg += fmt.Sprintf(". %s=true is set; it is honoured %s, if this still runs then. %s=true releases the VirtualMachine at once",
			forceDeleteAnnotation, when, infravirtrigaudiov1beta1.VirtualMachineOrphanOnDeleteAnnotation)
	default:
		msg += fmt.Sprintf(". To release the VirtualMachine without waiting: %s=true (at once), or %s=true (honoured %s); "+
			"either can leave the VM on its host (docs/operation-grants-manager.md)",
			infravirtrigaudiov1beta1.VirtualMachineOrphanOnDeleteAnnotation, forceDeleteAnnotation, when)
	}
	k8s.SetReadyCondition(&vm.Status.Conditions, metav1.ConditionFalse, k8s.ReasonOperationStillExecuting, msg, vm.Generation)
	r.updateStatus(ctx, vm)
	return ctrl.Result{RequeueAfter: operationPollInterval}
}

// forceTermWait is why a force-delete must not release a VM whose attempt a
// was delivered to a host under host-scoped fencing: this manager's term has
// not taken a over. The host runs a's next step only after the term adopts
// it, and only the attempt of a VM that exists is adopted, so a release
// before that would stop the operation on its host for good. It is "" when
// the term covers a, or without fencing.
func (r *VirtualMachineReconciler) forceTermWait(ctx context.Context, ia identityAttempt, a *infravirtrigaudiov1beta1.OperationAttempt) string {
	h := r.HostAnswers
	if h == nil || h.Fencing == nil {
		return ""
	}
	t, err := h.Trust.HostTrust(ctx, ia.providerCR, a.HostID)
	switch {
	case err != nil:
		return "the enrolment of its host cannot be read"
	case !t.FencingMode:
		return ""
	case !h.readyAtTerm(ia.providerCR, a.HostID, t.Enrolment.EnrolmentID):
		return "its host has not activated this manager's term yet"
	}
	st := h.fencingOf(ia.providerCR, a.HostID)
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

// forceWaitsMessage is the end of a Ready message of a VM whose force-delete
// is not honoured for wait (forceTermWait).
func forceWaitsMessage(wait string) string {
	return fmt.Sprintf(". %s=true is set and is not honoured yet: %s. If that does not change, %s=true releases the VirtualMachine at once",
		forceDeleteAnnotation, wait, infravirtrigaudiov1beta1.VirtualMachineOrphanOnDeleteAnnotation)
}

// noteForceWaits decides, for a delivered attempt a held because its host's
// answer cannot be used now, whether an honoured force-delete waits for the
// manager's term (forceTermWait), records it (attemptResult.forceWaits) and
// returns the text the hold's message ends with. A force-delete waits only
// while the Host reports that its agent answers: that the manager cannot use
// the answers is then a matter of its new term. A host that does not answer
// is released, as ever.
func (r *VirtualMachineReconciler) noteForceWaits(ctx context.Context, ia identityAttempt, a *infravirtrigaudiov1beta1.OperationAttempt) string {
	if !ia.force || ia.result == nil || !attemptDelivered(a.Phase) {
		return ""
	}
	wait := r.forceTermWait(ctx, ia, a)
	if wait == "" {
		return ""
	}
	h, err := r.providerHost(ctx, ia.providerCR, a.HostID)
	if err != nil || h == nil || !meta.IsStatusConditionTrue(h.Status.Conditions, HostConditionAgentAnswer) {
		return ""
	}
	ia.result.forceWaits = wait
	return forceWaitsMessage(wait)
}
