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
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/k8s"
	"github.com/projectbeskar/virtrigaud/internal/obs/metrics"
)

// This file shortens two operation-identity holds whose cause usually clears
// within seconds: a host in fencing mode while the manager holds no epoch for
// its Provider (a new leadership term commits one almost at once), and a host
// whose agent is not attested in its host ledger's session (a restarted
// Provider or agent is attested again on the next host answer). Held VMs are
// woken when the cause clears (the Provider's FencingAuthorityHeld turns
// False or its epoch moves; the host becomes ready to be sent operations),
// and, as a fallback for a missed wake, rechecked on a short interval that
// grows with the age of the hold up to operationHoldRecheckInterval, so a
// host that stays down does not turn its VMs into a poll. Every other hold
// keeps operationHoldRecheckInterval.

const (
	// operationHostHoldIndex is the cache field index of every
	// VirtualMachine held with Ready=False/OperationHostAnswerUnavailable,
	// by its Provider ("provider:namespace/name") and, when it names one,
	// by its host ("host:namespace/name", the Provider's namespace). A VM
	// that is not held has no value, so a wake lists only the held VMs of
	// one Provider or one host.
	operationHostHoldIndex = "virtrigaud.io/operation-host-hold"
	// operationHoldProviderPrefix and operationHoldHostPrefix prefix the two
	// kinds of operationHostHoldIndex value.
	operationHoldProviderPrefix = "provider:"
	operationHoldHostPrefix     = "host:"
	// transientHoldRecheckMin is the first recheck of a transient hold.
	transientHoldRecheckMin = 5 * time.Second
	// transientHoldContinuity is how long after its last recheck a
	// transient hold still counts as the same hold: a held VM is rechecked
	// at least every operationHoldRecheckInterval, so a longer gap means the
	// hold ended and a new one began.
	transientHoldContinuity = 2 * operationHoldRecheckInterval
)

// transientHold is the in-process record of one VM's transient hold.
type transientHold struct {
	since time.Time
	last  time.Time
}

// transientHolds records the transient holds of VMs by UID. The zero value
// is ready and it is safe for concurrent use. In-process state is correct:
// only the elected leader reconciles, and a new leader starts every hold
// over at the shortest recheck.
type transientHolds struct {
	mu    sync.Mutex
	byUID map[types.UID]transientHold
}

// recheck records a transient hold of uid at now and returns its requeue:
// the age of the hold, at least transientHoldRecheckMin and at most
// operationHoldRecheckInterval. Records left by holds that ended are
// dropped.
func (t *transientHolds) recheck(uid types.UID, now time.Time) time.Duration {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.byUID == nil {
		t.byUID = map[types.UID]transientHold{}
	}
	for k, h := range t.byUID {
		if now.Sub(h.last) > transientHoldContinuity {
			delete(t.byUID, k)
		}
	}
	h, ok := t.byUID[uid]
	if !ok || now.Before(h.since) {
		h.since = now
	}
	h.last = now
	t.byUID[uid] = h
	return min(max(now.Sub(h.since), transientHoldRecheckMin), operationHoldRecheckInterval)
}

// clear forgets the transient hold of uid (its cause cleared).
func (t *transientHolds) clear(uid types.UID) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.byUID, uid)
}

// transientHoldRecheck records a transient hold of vm and returns its
// requeue (transientHolds.recheck).
func (r *VirtualMachineReconciler) transientHoldRecheck(vm *infravirtrigaudiov1beta1.VirtualMachine) time.Duration {
	return r.transientHolds.recheck(vm.UID, r.now())
}

// heldForHostAnswer reports whether vm is held with
// Ready=False/OperationHostAnswerUnavailable.
func heldForHostAnswer(vm *infravirtrigaudiov1beta1.VirtualMachine) bool {
	c := meta.FindStatusCondition(vm.Status.Conditions, k8s.ConditionReady)
	return c != nil && c.Status == metav1.ConditionFalse && c.Reason == k8s.ReasonOperationHostAnswerUnavailable
}

// operationHostHoldIndexValues is the operationHostHoldIndex extractor.
func operationHostHoldIndexValues(obj client.Object) []string {
	vm, ok := obj.(*infravirtrigaudiov1beta1.VirtualMachine)
	if !ok || !heldForHostAnswer(vm) {
		return nil
	}
	vals := []string{operationHoldProviderPrefix + placementProviderKey(vm).String()}
	if key, ok := gatedHostKey(vm); ok {
		vals = append(vals, operationHoldHostPrefix+key.String())
	}
	return vals
}

// operationHostHoldIndexRegistered records the field indexers (one per
// manager cache) operationHostHoldIndex is registered in.
var operationHostHoldIndexRegistered sync.Map

// indexOperationHostHolds registers operationHostHoldIndex in mgr's cache
// once.
func indexOperationHostHolds(mgr ctrl.Manager) error {
	indexer := mgr.GetFieldIndexer()
	if _, done := operationHostHoldIndexRegistered.LoadOrStore(indexer, struct{}{}); done {
		return nil
	}
	if err := indexer.IndexField(context.Background(), &infravirtrigaudiov1beta1.VirtualMachine{},
		operationHostHoldIndex, operationHostHoldIndexValues); err != nil {
		operationHostHoldIndexRegistered.Delete(indexer)
		return fmt.Errorf("index VirtualMachine by %s: %w", operationHostHoldIndex, err)
	}
	return nil
}

// operationHostHoldsOf returns a reconcile request for every VirtualMachine
// held for a host answer under the index value value. The fan-out is
// bounded to the held VMs of one Provider or one host. The listed items are
// shared with the cache and only read.
func operationHostHoldsOf(ctx context.Context, reader client.Reader, value string) []reconcile.Request {
	var vms infravirtrigaudiov1beta1.VirtualMachineList
	if err := reader.List(ctx, &vms, client.MatchingFields{operationHostHoldIndex: value},
		client.UnsafeDisableDeepCopy); err != nil {
		log.FromContext(ctx).Error(err, "Failed to list the VirtualMachines held for a host answer; "+
			"they are retried at the end of their requeue", "key", value)
		return nil
	}
	reqs := make([]reconcile.Request, 0, len(vms.Items))
	for i := range vms.Items {
		vm := &vms.Items[i]
		// The value is re-checked (defense in depth).
		if !slices.Contains(operationHostHoldIndexValues(vm), value) {
			continue
		}
		reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(vm)})
	}
	return reqs
}

// providerFencingEpoch is the epoch a Provider's status records (0: none).
func providerFencingEpoch(p *infravirtrigaudiov1beta1.Provider) int64 {
	if p.Status.Fencing == nil {
		return 0
	}
	return p.Status.Fencing.Epoch
}

// fencingEpochCommitted reports whether a Provider update records an epoch
// committed for it that was not before: FencingAuthorityHeld turned False,
// or stayed False with another epoch (a new leadership term).
func fencingEpochCommitted(oldP, newP *infravirtrigaudiov1beta1.Provider) bool {
	c := meta.FindStatusCondition(newP.Status.Conditions, ProviderConditionFencingAuthorityHeld)
	if c == nil || c.Status != metav1.ConditionFalse {
		return false
	}
	oc := meta.FindStatusCondition(oldP.Status.Conditions, ProviderConditionFencingAuthorityHeld)
	return oc == nil || oc.Status != metav1.ConditionFalse || providerFencingEpoch(oldP) != providerFencingEpoch(newP)
}

// epochCommits is the predicate of the Provider watch that wakes held VMs
// (fencingEpochCommitted).
func epochCommits() predicate.Funcs {
	return predicate.Funcs{
		CreateFunc:  func(event.CreateEvent) bool { return false },
		DeleteFunc:  func(event.DeleteEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldP, ok1 := e.ObjectOld.(*infravirtrigaudiov1beta1.Provider)
			newP, ok2 := e.ObjectNew.(*infravirtrigaudiov1beta1.Provider)
			return ok1 && ok2 && fencingEpochCommitted(oldP, newP)
		},
	}
}

// vmsHeldOnProvider maps a Provider whose epoch was committed to its VMs held
// for a host answer.
func (r *VirtualMachineReconciler) vmsHeldOnProvider(ctx context.Context, obj client.Object) []reconcile.Request {
	reqs := operationHostHoldsOf(ctx, r.Client, operationHoldProviderPrefix+client.ObjectKeyFromObject(obj).String())
	metrics.RecordVMWake(client.ObjectKeyFromObject(obj).String(), metrics.WakeReasonEpochCommitted, len(reqs))
	return reqs
}

// wakeHostHolds enqueues the VMs held for a host answer on hostID of
// provider, which just became ready to be sent operations. It never blocks:
// a wake dropped on a full buffer leaves the VM on its own recheck.
func (r *VirtualMachineReconciler) wakeHostHolds(ctx context.Context, provider *infravirtrigaudiov1beta1.Provider, hostID string) {
	if r.Client == nil {
		return
	}
	key := types.NamespacedName{Namespace: provider.Namespace, Name: hostID}
	reqs := operationHostHoldsOf(ctx, r.Client, operationHoldHostPrefix+key.String())
	metrics.RecordVMWake(client.ObjectKeyFromObject(provider).String(), metrics.WakeReasonHostSendReady, len(reqs))
	if len(reqs) > 0 {
		log.FromContext(ctx).V(1).Info("Waking the VMs held until their host could be sent operations", "host", hostID,
			"count", len(reqs))
	}
	for _, q := range reqs {
		r.wakePlacementWaiter(ctx, q.NamespacedName)
	}
}

// withOperationHoldWakes adds the Provider watch that wakes VMs held for a
// host answer when an epoch is committed for their Provider, and registers
// the host wake with the manager's host answers.
func (r *VirtualMachineReconciler) withOperationHoldWakes(b *builder.Builder) *builder.Builder {
	if r.HostAnswers != nil {
		r.HostAnswers.OnSendReady(r.wakeHostHolds)
	}
	return b.Watches(&infravirtrigaudiov1beta1.Provider{}, handler.EnqueueRequestsFromMapFunc(r.vmsHeldOnProvider),
		builder.WithPredicates(epochCommits()))
}
