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
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/k8s"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
)

// A hold met while a VM is being deleted is definite or transient for a
// force-delete:
//
//   - definite: only an operator can change it, or the host signed how the
//     operation stands. Waiting teaches the manager nothing, so an honoured
//     force-delete releases the VM at once;
//   - transient: the next answer may move the VM on (a missed or unusable
//     answer, a host not attested yet, a Provider being rolled out). A release
//     could leave a guest nobody manages, so the force-delete waits, no less
//     than for an answer that says the operation is running.
//
// Definite holds are named (forceReleaseReasons, or setDefinite where the
// reason alone does not tell). Every other hold is transient, so a new one
// waits until somebody decides about it.
//
// How long a transient hold makes a force-delete wait is read from what
// survives a restart of the manager (the attempt's delivery time, the VM's
// deletion time, the Host's conditions), never from a count of missed answers.

// forceReleaseReasons are the Ready reasons of the definite holds.
var forceReleaseReasons = map[string]bool{
	// The host signed that it cannot tell, or that it does not know the
	// operation; or the manager will never deliver or adopt it again.
	k8s.ReasonOperationOutcomeUnknown: true,
	k8s.ReasonOperationUnknownToAgent: true,
	k8s.ReasonNetworkNotSupported:     true,
	k8s.ReasonOperationOrphan:         true,
	// The attempt ended, dirty.
	k8s.ReasonOperationFailedDirty: true,
	// The manager's own record is lost, does not verify, or cannot be used.
	k8s.ReasonOperationStateLost:       true,
	k8s.ReasonOperationIntentLost:      true,
	k8s.ReasonOperationIntentTampered:  true,
	k8s.ReasonOperationRequestTooLarge: true,
	// The host is no longer the one the attempt was made for.
	k8s.ReasonOperationHostRevoked:        true,
	k8s.ReasonOperationHostRekeyed:        true,
	k8s.ReasonOperationHostStoreRegressed: true,
	k8s.ReasonOperationProviderMismatch:   true,
	// The manager or the Provider is not configured for it.
	k8s.ReasonOperationSignerUnavailable: true,
	k8s.ReasonOperationIdentityMismatch:  true,
}

// forceHold is what one reconcile of a VM being deleted needs to judge an
// honoured force-delete against a hold. It travels in the context to the
// places that write a hold's message. A nil forceHold judges nothing.
type forceHold struct {
	r        *VirtualMachineReconciler
	provider *infravirtrigaudiov1beta1.Provider
	// hostID is the host the VM's Delete goes to, for when no attempt in
	// flight names one.
	hostID string
	// force: an honoured force-delete is set.
	force bool
	// definite and transient decide for a hold whose reason does not tell.
	definite, transient bool
	// noRecord: the host signed, in this reconcile, that it holds no record of
	// the attempt in flight.
	noRecord bool
}

// newForceHold returns the forceHold of a reconcile of a VM being deleted.
func (r *VirtualMachineReconciler) newForceHold(provider *infravirtrigaudiov1beta1.Provider, hostID string, force bool) *forceHold {
	return &forceHold{r: r, provider: provider, hostID: hostID, force: force}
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

// setNoRecord records that the host signed it holds no record of the attempt
// in flight.
func (f *forceHold) setNoRecord() {
	if f != nil {
		f.noRecord = true
	}
}

// releases reports whether a hold with reason is definite.
func (f *forceHold) releases(reason string) bool {
	return !f.transient && (f.definite || forceReleaseReasons[reason])
}

// forceTime is when an honoured force-delete no longer waits.
type forceTime struct {
	at time.Time
	// sooner: the host's condition may bring at forward.
	sooner bool
	// never is why the force-delete is not honoured as things stand, whatever
	// the time (forceTermWait); empty when at holds.
	never string
	// silentSince is since when no answer of the host verifies, when that is
	// so.
	silentSince time.Time
}

// due reports whether the wait is over at now.
func (t forceTime) due(now time.Time) bool { return t.never == "" && !now.Before(t.at) }

// message is the end of a Ready message that says when a force-delete is
// honoured: the one that is set (force), or one the operator may set.
func (t forceTime) message(force bool) string {
	orphan := infravirtrigaudiov1beta1.VirtualMachineOrphanOnDeleteAnnotation
	silent := ""
	if !t.silentSince.IsZero() {
		silent = ". No answer of its host verifies since " + t.silentSince.UTC().Format(time.RFC3339)
	}
	if t.never != "" && force {
		return silent + fmt.Sprintf(". %s=true is set and is not honoured yet: %s. If that does not change, %s=true releases the "+
			"VirtualMachine at once", forceDeleteAnnotation, t.never, orphan)
	}
	when := "at " + t.at.UTC().Format(time.RFC3339)
	if t.sooner {
		when += fmt.Sprintf(", or sooner if its host reports an unhealthy component for %s or no answer of it verifies for %s",
			ForceReleaseHostDownAfter, ForceReleaseHostGoneAfter)
	}
	if force {
		return silent + fmt.Sprintf(". %s=true is set; it is honoured %s, unless this ends before. %s=true releases the VirtualMachine at once",
			forceDeleteAnnotation, when, orphan)
	}
	return silent + fmt.Sprintf(". To release the VirtualMachine without waiting: %s=true (at once), or %s=true (honoured %s); either can "+
		"leave the VM on its host (docs/operation-grants-manager.md)", orphan, forceDeleteAnnotation, when)
}

// hostSilentSince is since when no signed answer of h verifies, as its
// AgentAnswerVerified condition records it. ok is false while the condition
// is True, or missing. A True one that has expired meanwhile is not silence:
// nobody may have asked the host (the manager was down); the Host controller
// turns it Unknown when it does not answer.
func hostSilentSince(h *infravirtrigaudiov1beta1.Host) (since time.Time, ok bool) {
	if h == nil {
		return time.Time{}, false
	}
	c := meta.FindStatusCondition(h.Status.Conditions, HostConditionAgentAnswer)
	if c == nil || c.Status == metav1.ConditionTrue {
		return time.Time{}, false
	}
	return c.LastTransitionTime.Time, true
}

// time is when an honoured force-delete of vm no longer waits in a transient
// hold, and the Host it was read from (nil: not known):
//
//   - behind an attempt in flight: when it would for an answer that says the
//     attempt is running (forceReleaseAt), or, when its host signed that it
//     holds no record of it, ForceReleaseDeleteAfter after its delivery;
//   - with none in flight (the Delete could not be sent, or was not
//     performed): ForceReleaseDeleteAfter after the deletion of vm, or after
//     the last operation the Delete had to wait for;
//   - in both cases sooner once the Host has reported for
//     ForceReleaseHostGoneAfter that no answer of it verifies, counted from
//     the delivery at the earliest;
//   - under host-scoped fencing, never while the host answers and the
//     manager's term has not taken over the attempt (forceTermWait).
//
// A manager that just started finds a Host condition that nobody updated
// while it was down. Silence therefore counts only once this process has
// weighed a silent host for hostAnswerTTL, which gives the Host's heartbeat
// the time to correct it.
func (f *forceHold) time(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine) (forceTime, *infravirtrigaudiov1beta1.Host) {
	if f == nil {
		return forceTime{}, nil
	}
	a := inFlightAttempt(vm)
	hostID := f.hostID
	if a != nil {
		hostID = a.HostID
	}
	h, err := f.r.providerHost(ctx, f.provider, hostID)
	if err != nil {
		h = nil
	}
	var t forceTime
	var delivered time.Time
	if a != nil {
		at, hostDown := forceReleaseAt(a, h)
		t.at, t.sooner = at, a.Kind != infravirtrigaudiov1beta1.OperationAttemptKindDelete && !hostDown
		if end := a.LastTransitionTime.Add(ForceReleaseDeleteAfter); f.noRecord && end.Before(t.at) {
			t.at, t.sooner = end, false
		}
		if attemptDelivered(a.Phase) {
			delivered = a.LastTransitionTime.Time
			t.never = f.r.forceTermWait(ctx, f.provider, a)
		}
	} else {
		t.at = deleteDueSince(vm).Add(ForceReleaseDeleteAfter)
	}
	since, silent := hostSilentSince(h)
	if !silent {
		return t, h
	}
	t.silentSince = since
	if delivered.After(since) {
		since = delivered
	}
	gone := since.Add(ForceReleaseHostGoneAfter)
	if watched := f.r.silentWatch().Add(hostAnswerTTL); watched.After(gone) {
		gone = watched
	}
	if t.never != "" || gone.Before(t.at) {
		// A host that does not answer never lets the term take over.
		t.at, t.sooner, t.never = gone, false, ""
	}
	return t, h
}

// silentWatch is when this process first weighed a silent host.
func (r *VirtualMachineReconciler) silentWatch() time.Time {
	now := r.now()
	if r.forceSilentSince.CompareAndSwap(nil, &now) {
		return now
	}
	return *r.forceSilentSince.Load()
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
// force-delete releases the VM. It is empty without one, and for a definite
// hold, which it releases at once.
func (f *forceHold) note(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine, reason string) string {
	if f == nil || !f.force || f.releases(reason) {
		return ""
	}
	t, _ := f.time(ctx, vm)
	return t.message(true)
}

// forceHeld decides about a deletion that is held (step stepHeld) or whose
// attempt of kind was not performed (stepNotPerformed), with res as the
// requeue. Without an honoured force-delete it returns res. With one, it
// releases the VM at once from a definite hold, and from a transient one when
// its bound has passed (forceHold.time); until then it waits:
//
//   - a power operation or a Reconfigure that ended, however it did, lets the
//     VM's Delete go, which is sent next;
//   - a Create that was not performed left nothing on the host;
//   - a Delete that was not performed is tried again until the bound.
func (r *VirtualMachineReconciler) forceHeld(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine,
	kind infravirtrigaudiov1beta1.OperationAttemptKind, step attemptStep, res ctrl.Result) (ctrl.Result, error) {
	f := forceHoldOf(ctx)
	if f == nil || !f.force {
		return res, nil
	}
	reason := ""
	c := k8s.GetCondition(vm.Status.Conditions, k8s.ConditionReady)
	if c != nil {
		reason = c.Reason
	}
	if repeatableKind(contracts.OperationKind(kind)) && inFlightAttempt(vm) == nil {
		return ctrl.Result{Requeue: true}, nil
	}
	t, _ := f.time(ctx, vm)
	now := r.now()
	why := ""
	switch {
	case step == stepNotPerformed && kind == infravirtrigaudiov1beta1.OperationAttemptKindCreate,
		step == stepHeld && f.releases(reason):
		why = vmLeftOperationHeld
	case t.due(now):
		why = vmLeftNoAnswer
	}
	if why != "" {
		return r.releaseLeavingHypervisorVM(ctx, vm, why)
	}
	if c != nil && !strings.Contains(c.Message, forceDeleteAnnotation+"=true is set") {
		// A hold that does not say it itself.
		k8s.SetReadyCondition(&vm.Status.Conditions, metav1.ConditionFalse, reason, c.Message+t.message(true), vm.Generation)
		r.updateStatus(ctx, vm)
	}
	if left := t.at.Sub(now); t.never == "" && (res.RequeueAfter == 0 || left < res.RequeueAfter) {
		res.RequeueAfter = left
	}
	return res, nil
}

// vmLeftNoAnswer is why a force-delete released a VM about whose operation, or
// from whose host, no answer could be used until its bound.
const vmLeftNoAnswer = "its host gave no answer that settles its operations in time"
