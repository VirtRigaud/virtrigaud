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
	"strings"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/k8s"
)

// A hold met while a VM is being deleted is definite or transient for a
// force-delete:
//
//   - definite: only an operator can change it, or the host signed how the
//     operation stands. Waiting teaches the manager nothing, so an honoured
//     force-delete releases the VM at once;
//   - transient: the next answer may move the VM on (a missed or unusable
//     answer, a host not attested yet, a Provider being rolled out, a failed
//     read of the API server). A release could leave a guest nobody manages,
//     so the force-delete waits, no less than for an answer that says the
//     operation is running.
//
// Definite holds are named (forceReleaseReasons, or setDefinite where the
// reason alone does not tell). Every other hold is transient, so a new one
// waits until somebody decides about it. What follows from it is decided in
// one place, decideForceDelete.

// forceReleaseReasons are the Ready reasons of the holds that are not
// transient.
var forceReleaseReasons = map[string]holdClass{
	// The host signed that it cannot tell, or that it does not know the
	// operation.
	k8s.ReasonOperationOutcomeUnknown: holdUnknown,
	k8s.ReasonOperationUnknownToAgent: holdUnknown,
	// The manager will never deliver or adopt it again.
	k8s.ReasonNetworkNotSupported: holdDefinite,
	k8s.ReasonOperationOrphan:     holdDefinite,
	// The attempt ended, dirty.
	k8s.ReasonOperationFailedDirty: holdDefinite,
	// The manager's own record is lost, does not verify, or cannot be used.
	k8s.ReasonOperationStateLost:       holdDefinite,
	k8s.ReasonOperationIntentLost:      holdDefinite,
	k8s.ReasonOperationIntentTampered:  holdDefinite,
	k8s.ReasonOperationRequestTooLarge: holdDefinite,
	// The host is no longer the one the attempt was made for.
	k8s.ReasonOperationHostRevoked:        holdDefinite,
	k8s.ReasonOperationHostRekeyed:        holdDefinite,
	k8s.ReasonOperationHostStoreRegressed: holdDefinite,
	k8s.ReasonOperationProviderMismatch:   holdDefinite,
	// The manager or the Provider is not configured for it.
	k8s.ReasonOperationSignerUnavailable: holdDefinite,
	k8s.ReasonOperationIdentityMismatch:  holdDefinite,
}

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
	// definite and transient say the class of a hold whose reason does not
	// tell.
	definite, transient bool
	// running: the host signed, in this reconcile, that the attempt runs.
	running bool
}

// newForceHold returns the forceHold of a reconcile of a VM being deleted.
func (r *VirtualMachineReconciler) newForceHold(provider *infravirtrigaudiov1beta1.Provider, hostID string, force bool) *forceHold {
	r.deletionWatch()
	return &forceHold{r: r, provider: provider, hostID: hostID, force: force}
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

// setDefinite marks this reconcile's hold definite.
func (f *forceHold) setDefinite() {
	if f != nil {
		f.definite = true
	}
}

// setTransient marks this reconcile's hold transient, whatever its reason.
func (f *forceHold) setTransient() {
	if f != nil {
		f.transient = true
	}
}

// setRunning records that the host signed the attempt in flight running.
func (f *forceHold) setRunning() {
	if f != nil {
		f.running = true
	}
}

// class is the class of a hold with reason.
func (f *forceHold) class(reason string) holdClass {
	switch {
	case f.transient:
		return holdTransient
	case f.definite:
		return holdDefinite
	}
	return forceReleaseReasons[reason]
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
		e.noRecordSince = time.Time{}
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

// facts gathers the forceFacts of vm, whose deletion waits for its operation
// of kind in a hold of class hold, and returns the Host they were read from
// (nil: not known). An attempt in flight counts before kind.
func (f *forceHold) facts(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine,
	kind infravirtrigaudiov1beta1.OperationAttemptKind, hold holdClass) (forceFacts, *infravirtrigaudiov1beta1.Host) {
	in := forceFacts{now: f.r.now(), watchedSince: f.r.deletionWatch(), kind: kind, since: deleteDueSince(vm),
		running: f.running, hold: hold}
	hostID := f.hostID
	var last attemptAnswer
	if a := inFlightAttempt(vm); a != nil {
		hostID = a.HostID
		in.kind, in.inFlight, in.since = a.Kind, true, a.LastTransitionTime.Time
		in.term = f.r.forceTermWait(ctx, f.provider, a)
		last = f.r.attemptAnswers.of(a.OpID)
		in.noRecordSince = last.noRecordSince
	}
	if hostID == "" {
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
	}
	if !in.silentSince.IsZero() && last.at.After(in.silentSince) {
		in.silentSince = last.at
	}
	return in, h
}

// deleteDueSince is since when nothing but the VM's own Delete is left to do:
// its deletion, or the end of the last other operation it waited for.
func deleteDueSince(vm *infravirtrigaudiov1beta1.VirtualMachine) time.Time {
	var since time.Time
	if vm.DeletionTimestamp != nil {
		since = vm.DeletionTimestamp.Time
	}
	for i := range vm.Status.OperationAttempts {
		a := &vm.Status.OperationAttempts[i]
		if a.Kind != infravirtrigaudiov1beta1.OperationAttemptKindDelete && a.LastTransitionTime.After(since) {
			since = a.LastTransitionTime.Time
		}
	}
	return since
}

// note is the end of the message of a hold with reason: when the honoured
// force-delete releases the VM. It is empty without one, and when the
// force-delete does not wait.
func (f *forceHold) note(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine, reason string) string {
	if f == nil || !f.force {
		return ""
	}
	in, _ := f.facts(ctx, vm, infravirtrigaudiov1beta1.OperationAttemptKindDelete, f.class(reason))
	v := decideForceDelete(in)
	if v.at.IsZero() {
		return ""
	}
	return v.message(true)
}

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
	c := k8s.GetCondition(vm.Status.Conditions, k8s.ConditionReady)
	reason := ""
	if c != nil && step == stepHeld && err == nil {
		// Only a hold wrote its reason in this reconcile.
		reason = c.Reason
	}
	in, _ := f.facts(ctx, vm, kind, f.class(reason))
	in.notPerformed = step == stepNotPerformed && err == nil
	v := decideForceDelete(in)
	switch {
	case v.action == forceRelease:
		return r.releaseLeavingHypervisorVM(ctx, vm, v.why)
	case err != nil:
		return res, err
	case v.action == forceSendDelete:
		return ctrl.Result{Requeue: true}, nil
	}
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

// vmLeftNoAnswer is why a force-delete released a VM about whose operation, or
// from whose host, no answer could be used until its bound.
const vmLeftNoAnswer = "its host gave no answer that settles its operations in time"
