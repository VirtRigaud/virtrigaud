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
	"errors"
	"strings"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/k8s"
	"github.com/projectbeskar/virtrigaud/internal/operation"
)

// A hold met while a VM is being deleted is definite or transient for a
// force-delete. It is definite only where the site that sets it names its
// evidence (holdEvidence, forceHold.settle); what follows is decided in one
// place, decideForceDelete.

// forceHold collects what one reconcile of a VM being deleted learns that
// decideForceDelete needs. It travels in the context to the places that meet
// a hold. A nil forceHold learns nothing.
type forceHold struct {
	r        *VirtualMachineReconciler
	provider *infravirtrigaudiov1beta1.Provider
	// hostID is the host the VM's Delete goes to, for when no attempt in
	// flight names one.
	hostID string
	// force: an honoured force-delete is set.
	force bool
	// forceSince is when this process first saw the force-delete, of a VM it
	// had seen being deleted without one.
	forceSince time.Time
	// evidence makes this reconcile's hold definite.
	evidence holdEvidence
	// running: the host signed, in this reconcile, that it holds the attempt
	// accepted or executing.
	running bool
}

// newForceHold returns the forceHold of a reconcile of a VM being deleted.
// provider is nil when it cannot be read.
func (r *VirtualMachineReconciler) newForceHold(vm *infravirtrigaudiov1beta1.VirtualMachine, provider *infravirtrigaudiov1beta1.Provider,
	hostID string, force bool) *forceHold {
	r.deletionWatch()
	return &forceHold{r: r, provider: provider, hostID: hostID, force: force, forceSince: r.forcesSeen.see(string(vm.UID), force, r.now())}
}

// forcesSeen is when this process first saw the force-delete of each VM it had
// seen being deleted without one. The zero value is ready and it is safe for
// concurrent use.
type forcesSeen struct {
	mu   sync.Mutex
	byVM map[string]time.Time
}

// see records whether the VM uid, being deleted, is force-deleted at now, and
// returns since when, zero when it was from the first time this process saw
// it.
func (s *forcesSeen) see(uid string, force bool, now time.Time) time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	since, known := s.byVM[uid]
	switch {
	case !force:
		if s.byVM == nil {
			s.byVM = map[string]time.Time{}
		}
		s.byVM[uid] = time.Time{}
		return time.Time{}
	case known && since.IsZero():
		s.byVM[uid] = now
		return now
	}
	return since
}

// forget drops the record of a VM that is released.
func (s *forcesSeen) forget(uid string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.byVM, uid)
}

// deletionWatch is since when this process weighs deletions of VMs of
// Providers that require operation identity.
func (r *VirtualMachineReconciler) deletionWatch() time.Time {
	now := r.now()
	if r.deletionsWatchedSince.CompareAndSwap(nil, &now) {
		return now
	}
	return *r.deletionsWatchedSince.Load()
}

// forceHoldKey is the context key of the forceHold.
type forceHoldKey struct{}

// withForceHold returns ctx carrying f.
func withForceHold(ctx context.Context, f *forceHold) context.Context {
	return context.WithValue(ctx, forceHoldKey{}, f)
}

// forceHoldOf returns the forceHold ctx carries, nil when none.
func forceHoldOf(ctx context.Context) *forceHold {
	f, _ := ctx.Value(forceHoldKey{}).(*forceHold)
	return f
}

// settle makes this reconcile's hold definite, on evidence.
func (f *forceHold) settle(e holdEvidence) {
	if f != nil {
		f.evidence = e
	}
}

// setRunning records that the host signed the attempt in flight running.
func (f *forceHold) setRunning() {
	if f != nil {
		f.running = true
	}
}

// attemptAnswers is what the hosts signed about the attempts of VMs being
// deleted, as this process saw it. A new process knows nothing: what it
// decides then waits for forceWatch. The zero value is ready and it is safe
// for concurrent use.
type attemptAnswers struct {
	mu   sync.Mutex
	byOp map[string]attemptAnswer
}

// attemptAnswer is one attempt's record.
type attemptAnswer struct {
	// at is when the host last signed anything about the attempt.
	at time.Time
	// noRecordSince is since when it signs that it holds no record of the
	// attempt, with nothing delivered to it in between.
	noRecordSince time.Time
	// noRecord: its last signed answer says that it holds no record of the
	// attempt, also right after a delivery. For the message only.
	noRecord bool
	// storeBusy: it also signed, with nothing delivered in between, that it
	// does not retire the attempt because its store takes nothing now
	// (store_busy). For the message only.
	storeBusy bool
}

// attemptAnswersKept is how long the record of an attempt is kept after the
// host's last answer about it: longer than any wait it can shorten.
const attemptAnswersKept = 2 * ForceReleaseCap

// answered records that the host signed an answer about opID at now, and
// whether it says that it holds no record of it.
func (t *attemptAnswers) answered(opID string, now time.Time, noRecord bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.byOp == nil {
		t.byOp = map[string]attemptAnswer{}
	}
	e, known := t.byOp[opID]
	if !known {
		for id, old := range t.byOp {
			if now.Sub(old.at) > attemptAnswersKept {
				delete(t.byOp, id)
			}
		}
	}
	e.at = now
	if !noRecord {
		e.noRecordSince = time.Time{}
	} else if e.noRecordSince.IsZero() {
		e.noRecordSince = now
	}
	t.byOp[opID] = e
}

// delivered records that opID is delivered to its host again: an earlier
// answer that the host holds no record of it says nothing any more.
func (t *attemptAnswers) delivered(opID string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if e, ok := t.byOp[opID]; ok {
		e.noRecordSince, e.noRecord, e.storeBusy = time.Time{}, false, false
		t.byOp[opID] = e
	}
}

// holdsRecord records whether the host's last signed answer about opID, which
// answered recorded, shows a record of it.
func (t *attemptAnswers) holdsRecord(opID string, record bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if e, ok := t.byOp[opID]; ok {
		e.noRecord, e.storeBusy = !record, e.storeBusy && !record
		t.byOp[opID] = e
	}
}

// forgetNotTaken drops what the message about an operation its host has not
// taken rests on (notTaken): the host signed something that ends it, such as a
// quarantine, which proves nothing about opID any more. It changes nothing a
// release rests on.
func (t *attemptAnswers) forgetNotTaken(opID string) { t.holdsRecord(opID, true) }

// refusedBusy records that the host signed that it does not retire opID,
// store_busy.
func (t *attemptAnswers) refusedBusy(opID string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if e, ok := t.byOp[opID]; ok {
		e.storeBusy = true
		t.byOp[opID] = e
	}
}

// of returns the record of opID.
func (t *attemptAnswers) of(opID string) attemptAnswer {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.byOp[opID]
}

// hostSilentSince is since when no signed answer of h verifies, as its
// AgentAnswerVerified condition records it; zero while the condition is True,
// or missing. A True one that has expired meanwhile is not silence: nobody may
// have asked the host (the manager was down); the Host controller turns it
// Unknown when it does not answer.
func hostSilentSince(h *infravirtrigaudiov1beta1.Host) time.Time {
	c := meta.FindStatusCondition(h.Status.Conditions, HostConditionAgentAnswer)
	if c == nil || c.Status == metav1.ConditionTrue {
		return time.Time{}
	}
	return c.LastTransitionTime.Time
}

// hostUnhealthySince is since when h is
// ComponentsReady=False/ComponentUnhealthy; zero when it is not.
//
// That reason is broader than a host helper that does not answer: the agent
// reports it for a digest mismatch, an unexpected system extension, a failed
// self-test or a digest limit too, and an operation may go on meanwhile (an
// image download). A force-delete may then release a VM whose Create still
// finishes, as a guest nobody manages.
func hostUnhealthySince(h *infravirtrigaudiov1beta1.Host) time.Time {
	c := meta.FindStatusCondition(h.Status.Conditions, infravirtrigaudiov1beta1.HostConditionComponentsReady)
	if c == nil || c.Status != metav1.ConditionFalse || c.Reason != infravirtrigaudiov1beta1.HostReasonComponentsUnhealthy {
		return time.Time{}
	}
	return c.LastTransitionTime.Time
}

// hostGone is the evidence that nothing can ever be signed for h again: it is
// revoked, or it is being deleted and its enrolment is gone. Neither can be
// undone. A Host that cannot be read, or that is not there, is no evidence, nor
// is an enrolment that cannot be read.
func (f *forceHold) hostGone(ctx context.Context, h *infravirtrigaudiov1beta1.Host) holdEvidence {
	if h.Spec.Revoked {
		return evidenceHostRevoked
	}
	if h.DeletionTimestamp.IsZero() || f.r.HostAnswers == nil {
		return ""
	}
	if _, err := f.r.HostAnswers.Trust.HostTrust(ctx, f.provider, h.Name); errors.Is(err, operation.ErrNoEnrolment) {
		return evidenceHostDeleted
	}
	return ""
}

// facts gathers the forceFacts of vm, whose deletion waits for its operation
// of kind, and returns the Host they were read from (nil: not known). An
// attempt in flight counts before kind.
func (f *forceHold) facts(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine,
	kind infravirtrigaudiov1beta1.OperationAttemptKind) (forceFacts, *infravirtrigaudiov1beta1.Host) {
	in := forceFacts{now: f.r.now(), watchedSince: f.r.deletionWatch(), forceSince: f.forceSince, kind: kind, since: deleteDueSince(vm),
		running: f.running, hold: holdEvidenceClasses[f.evidence]}
	hostID := f.hostID
	var last attemptAnswer
	if a := inFlightAttempt(vm); a != nil {
		hostID = a.HostID
		in.kind, in.inFlight, in.delivered, in.since = a.Kind, true, attemptDelivered(a.Phase), a.LastTransitionTime.Time
		in.term = f.r.termOf(ctx, f.provider, a).wait
		last = f.r.attemptAnswers.of(a.OpID)
		in.noRecordSince = last.noRecordSince
	}
	if hostID == "" || f.provider == nil {
		return in, nil
	}
	h, err := f.r.providerHost(ctx, f.provider, hostID)
	switch {
	case err != nil:
		return in, nil
	case h == nil:
		in.hostMissing, in.silentSince = true, in.since
	default:
		in.silentSince, in.unhealthySince = hostSilentSince(h), hostUnhealthySince(h)
		if in.silentSince.IsZero() && !h.DeletionTimestamp.IsZero() {
			// A Host being deleted is not asked any more, so its conditions
			// stay as they are, and its enrolment is removed.
			in.silentSince = h.DeletionTimestamp.Time
		}
		if gone := f.hostGone(ctx, h); gone != "" {
			in.hold = holdEvidenceClasses[gone]
		}
	}
	if !in.silentSince.IsZero() && last.at.After(in.silentSince) {
		in.silentSince = last.at
	}
	return in, h
}

// deleteDueSince is since when nothing but the VM's own Delete is left to do:
// its deletion, or the end of the last other operation it waited for, or of a
// Delete recorded Succeeded, which its host must confirm again.
func deleteDueSince(vm *infravirtrigaudiov1beta1.VirtualMachine) time.Time {
	var since time.Time
	if vm.DeletionTimestamp != nil {
		since = vm.DeletionTimestamp.Time
	}
	for i := range vm.Status.OperationAttempts {
		a := &vm.Status.OperationAttempts[i]
		if (a.Kind != infravirtrigaudiov1beta1.OperationAttemptKindDelete ||
			a.Outcome == infravirtrigaudiov1beta1.OperationAttemptOutcomeSucceeded) && a.LastTransitionTime.After(since) {
			since = a.LastTransitionTime.Time
		}
	}
	return since
}

// note is the end of the message of a hold: when the honoured force-delete
// releases the VM, or, without one, that the deletion waits for the manager's
// term and what else releases the VM. It is empty when neither is so.
func (f *forceHold) note(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine) string {
	if f == nil {
		return ""
	}
	in, _ := f.facts(ctx, vm, infravirtrigaudiov1beta1.OperationAttemptKindDelete)
	if !f.force {
		if t := forceBound(in); t.never != "" {
			return t.message(false)
		}
		return ""
	}
	v := decideForceDelete(in)
	if v.at.IsZero() {
		return ""
	}
	return v.message(true)
}

// waitsForTerm reports whether no force-delete would be honoured now, because
// the manager's term does not cover the attempt in flight.
func (f *forceHold) waitsForTerm(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine) bool {
	if f == nil {
		return false
	}
	in, _ := f.facts(ctx, vm, infravirtrigaudiov1beta1.OperationAttemptKindDelete)
	return forceBound(in).never != ""
}

// orphanOnly takes the force-delete out of a hold message that names it beside
// orphan-on-delete, for a hold in which it would not be honoured.
var orphanOnly = strings.NewReplacer(" (or "+forceDeleteAnnotation+"=true)", "", ": either can remove", ": it can remove")

// forceHeld acts on what decideForceDelete says about a deletion that cannot
// go on now: step is how the reconcile's step of the attempt of kind ended (or
// of the Delete that could not be sent), and res and err are what the
// reconcile returns while the VM waits. Without an honoured force-delete it
// returns them.
func (r *VirtualMachineReconciler) forceHeld(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine,
	kind infravirtrigaudiov1beta1.OperationAttemptKind, step attemptStep, res ctrl.Result, err error) (ctrl.Result, error) {
	f := forceHoldOf(ctx)
	if f == nil || !f.force {
		return res, err
	}
	in, _ := f.facts(ctx, vm, kind)
	in.notPerformed = step == stepNotPerformed && err == nil
	v := decideForceDelete(in)
	switch {
	case v.action == forceRelease:
		return r.releaseLeavingHypervisorVM(ctx, vm, v.why)
	case err != nil:
		if a := inFlightAttempt(vm); a != nil {
			r.reportUnended(ctx, vm, a, f)
		}
		return res, err
	case v.action == forceSendDelete:
		return ctrl.Result{Requeue: true}, nil
	}
	c := k8s.GetCondition(vm.Status.Conditions, k8s.ConditionReady)
	if c != nil && c.Status == metav1.ConditionFalse && !strings.Contains(c.Message, forceDeleteAnnotation+"=true is set") {
		// A hold that does not say it itself.
		k8s.SetReadyCondition(&vm.Status.Conditions, metav1.ConditionFalse, c.Reason, c.Message+v.message(true), vm.Generation)
		r.updateStatus(ctx, vm)
	}
	if left := v.at.Sub(in.now); v.never == "" && !res.Requeue && (res.RequeueAfter == 0 || left < res.RequeueAfter) {
		res.RequeueAfter = left
	}
	return res, nil
}

// forceUnroutable is a force-delete of vm, which has operation attempts, while
// its Provider is not found or not granted to its namespace (cause). That may
// pass, and its host may still run an operation of it, so the release has its
// bound.
func (r *VirtualMachineReconciler) forceUnroutable(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine, cause error) (ctrl.Result, error) {
	ctx = withForceHold(ctx, r.newForceHold(vm, nil, "", true))
	reason, msg := k8s.ReasonOperationDeleteUnconfirmed, msgOperationDeleteUnconfirmed
	if isConsumerNotAllowed(cause) {
		reason, msg = k8s.ReasonConsumerNotAllowed, cause.Error()
	}
	return r.forceHeld(ctx, vm, infravirtrigaudiov1beta1.OperationAttemptKindDelete, stepHeld,
		r.holdOperation(ctx, vm, reason, msg, consumerNotAllowedRetryInterval), nil)
}

// vmLeftNoAnswer is why a force-delete released a VM about whose operation, or
// from whose host, no answer could be used until its bound.
const vmLeftNoAnswer = "its host gave no answer that settles its operations in time"
