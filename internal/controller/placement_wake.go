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
	stderrors "errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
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
	"sigs.k8s.io/controller-runtime/pkg/source"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/k8s"
	"github.com/projectbeskar/virtrigaud/internal/obs/metrics"
	"github.com/projectbeskar/virtrigaud/internal/scheduler"
)

// This file wakes the clustered VMs that wait for capacity as soon as capacity
// may have been freed on their Provider, instead of at the end of their
// unschedulable backoff, and keeps a VM that has waited from losing the freed
// capacity to one that arrived after it (FIFO among waiters). Only clustered
// Providers have waiters: a single-host Provider never schedules, so none of
// this ever acts for it.

const (
	// placementWaiterIndex is the cache field index of every VirtualMachine
	// that waits for capacity on a clustered Provider (waitingForCapacity),
	// by its placement Provider (placementProviderKey, "namespace/name"). A
	// VM that does not wait has no value, so a wake lists only the waiters of
	// one Provider.
	placementWaiterIndex = "virtrigaud.io/placement-waiter"
	// placementWakeBuffer is the capacity of the channel through which a
	// reconcile wakes another VM (the FIFO hand-over). A send never blocks:
	// when the buffer is full the wake is dropped and the waiter is retried
	// at the end of its own backoff, as without a wake.
	placementWakeBuffer = 256
	// placementYieldRetryInterval is the requeue of a VM that yielded the
	// host it would have taken to a VM that has waited longer: once the
	// waiter is placed (or turns out not to take the host) the VM is placed
	// on what is left, without a backoff.
	placementYieldRetryInterval = 5 * time.Second
	// placementYieldGrace is how long VMs keep yielding to one waiter after
	// the first yield to it. A waiter whose next attempt does not come back
	// within it (its reconcile stopped before scheduling, for any reason) is
	// passed over until it is recorded again, so it can never hold capacity
	// it does not take.
	placementYieldGrace = 30 * time.Second
	// placementWaiterTTL is how long a waiter's record counts after its last
	// no-fit. A waiter retries at least every
	// placementUnschedulableMaxRetryInterval, so a record older than twice
	// that (plus the first interval) belongs to a VM that stopped waiting by
	// a path that did not forget it.
	placementWaiterTTL = 2*placementUnschedulableMaxRetryInterval + placementUnschedulableRetryInterval
)

// waitingForCapacity reports whether vm, not being deleted, waits for capacity
// on its clustered Provider: Placed=False with reason Unschedulable (no host
// can take it) or InheritedAdmissionOverCapacity (a held inherited create or
// clone), or Reconfiguring=False with reason InsufficientHostCapacity or
// InheritedAdmissionOverCapacity (a held resize-up).
func waitingForCapacity(vm *infravirtrigaudiov1beta1.VirtualMachine) bool {
	if !vm.DeletionTimestamp.IsZero() {
		return false
	}
	if c := meta.FindStatusCondition(vm.Status.Conditions, k8s.ConditionPlaced); c != nil && c.Status == metav1.ConditionFalse &&
		(c.Reason == k8s.ReasonUnschedulable || c.Reason == k8s.ReasonInheritedAdmissionOverCapacity) {
		return true
	}
	c := meta.FindStatusCondition(vm.Status.Conditions, k8s.ConditionReconfiguring)
	return c != nil && c.Status == metav1.ConditionFalse &&
		(c.Reason == k8s.ReasonInsufficientHostCapacity || c.Reason == k8s.ReasonInheritedAdmissionOverCapacity)
}

// placementWaiterIndexValue is the placementWaiterIndex extractor.
func placementWaiterIndexValue(obj client.Object) []string {
	vm, ok := obj.(*infravirtrigaudiov1beta1.VirtualMachine)
	if !ok || !waitingForCapacity(vm) {
		return nil
	}
	return []string{placementProviderKey(vm).String()}
}

// placementWaiterIndexRegistered records the field indexers (one per manager
// cache) placementWaiterIndex is registered in.
var placementWaiterIndexRegistered sync.Map

// indexPlacementWaiters registers placementWaiterIndex in mgr's cache once.
func indexPlacementWaiters(mgr ctrl.Manager) error {
	indexer := mgr.GetFieldIndexer()
	if _, done := placementWaiterIndexRegistered.LoadOrStore(indexer, struct{}{}); done {
		return nil
	}
	if err := indexer.IndexField(context.Background(), &infravirtrigaudiov1beta1.VirtualMachine{},
		placementWaiterIndex, placementWaiterIndexValue); err != nil {
		placementWaiterIndexRegistered.Delete(indexer)
		return fmt.Errorf("index VirtualMachine by %s: %w", placementWaiterIndex, err)
	}
	return nil
}

// vmDeleteReleasesCapacity reports whether the removal of vm from the cache
// may free capacity: its last record named a host. The record is read
// without holdsPlacement: the object of a delete event may still carry the
// finalizer whose removal deleted it.
func vmDeleteReleasesCapacity(vm *infravirtrigaudiov1beta1.VirtualMachine) bool {
	return boundHost(vm) != "" || pendingHost(vm) != ""
}

// vmUpdateReleasesCapacity reports whether an update of a VM may have freed
// capacity on a host of its Provider: a host it held is no longer held (its
// placement was cleared or moved, a pending create was released, or its
// VirtualMachine finalizer is gone), or what it counts at on its hosts may
// have shrunk (footprintMayShrink). Only a VM that held a host counts.
func vmUpdateReleasesCapacity(oldVM, newVM *infravirtrigaudiov1beta1.VirtualMachine) bool {
	oldHosts := placementHosts(oldVM)
	if len(oldHosts) == 0 {
		return false
	}
	newHosts := placementHosts(newVM)
	for _, h := range oldHosts {
		if !slices.Contains(newHosts, h) {
			return true
		}
	}
	if placementProviderKey(oldVM) != placementProviderKey(newVM) {
		return true
	}
	return footprintMayShrink(oldVM, newVM)
}

// footprintMayShrink reports whether any status record a VM's admitted
// footprint is read from (admittedFootprint) decreased or was cleared between
// oldVM and newVM: its recorded size, memory ceiling, pending size or resize
// reservation. It needs no VMClass: it only says the footprint may have
// shrunk, so a false positive costs one wake.
func footprintMayShrink(oldVM, newVM *infravirtrigaudiov1beta1.VirtualMachine) bool {
	shrunk32 := func(o, n *int32) bool { return o != nil && (n == nil || *n < *o) }
	shrunk64 := func(o, n *int64) bool { return o != nil && (n == nil || *n < *o) }
	if oc, nc := oldVM.Status.CurrentResources, newVM.Status.CurrentResources; oc != nil {
		if nc == nil || shrunk32(oc.CPU, nc.CPU) || shrunk64(oc.MemoryMiB, nc.MemoryMiB) {
			return true
		}
	}
	op, np := oldVM.Status.Placement, newVM.Status.Placement
	if op == nil {
		return false
	}
	if np == nil || shrunk64(op.MemoryCeilingMiB, np.MemoryCeilingMiB) {
		return true
	}
	if or, nr := op.ResizeReservation, np.ResizeReservation; or != nil &&
		(nr == nil || nr.CPU < or.CPU || nr.MemoryMiB < or.MemoryMiB) {
		return true
	}
	or, nr := op.PendingResources, np.PendingResources
	return or != nil && (nr == nil || nr.CPU < or.CPU || nr.MemoryMiB < or.MemoryMiB)
}

// capacityReleased is the predicate of the VirtualMachine watch that wakes
// waiters: a delete of a VM whose record named a host, or an update that may
// have freed capacity (vmUpdateReleasesCapacity). Creates and generic events
// never free capacity.
func capacityReleased() predicate.TypedFuncs[*infravirtrigaudiov1beta1.VirtualMachine] {
	return predicate.TypedFuncs[*infravirtrigaudiov1beta1.VirtualMachine]{
		CreateFunc: func(event.TypedCreateEvent[*infravirtrigaudiov1beta1.VirtualMachine]) bool { return false },
		UpdateFunc: func(e event.TypedUpdateEvent[*infravirtrigaudiov1beta1.VirtualMachine]) bool {
			return vmUpdateReleasesCapacity(e.ObjectOld, e.ObjectNew)
		},
		DeleteFunc: func(e event.TypedDeleteEvent[*infravirtrigaudiov1beta1.VirtualMachine]) bool {
			return vmDeleteReleasesCapacity(e.Object)
		},
		GenericFunc: func(event.TypedGenericEvent[*infravirtrigaudiov1beta1.VirtualMachine]) bool { return false },
	}
}

// hostMaxVMsRaw is the VM limit h's status reports for its current enrolment
// (hostMaxVMs without the Provider scope), 0 for none.
func hostMaxVMsRaw(h *infravirtrigaudiov1beta1.Host) int32 {
	m, a := h.Status.AgentInventory, h.Status.Agent
	if m == nil || m.MaxVMs <= 0 || a == nil || a.EnrolmentID == "" || m.EnrolmentID != a.EnrolmentID {
		return 0
	}
	return m.MaxVMs
}

// hostCapacityMayRise reports whether a Host update may let it take a VM it
// could not take before: its spec or metadata labels changed (schedulable,
// labels, pool), its health became Ready, a condition became True, its
// allocatable CPU, memory or storage rose, or its VM limit rose or was lifted.
// The heartbeat each sync writes changes none of these.
func hostCapacityMayRise(oldHost, newHost *infravirtrigaudiov1beta1.Host) bool {
	if oldHost.Generation != newHost.Generation || !equality.Semantic.DeepEqual(oldHost.Spec, newHost.Spec) ||
		!maps.Equal(oldHost.Labels, newHost.Labels) {
		return true
	}
	o, n := &oldHost.Status, &newHost.Status
	if o.Health != n.Health && n.Health == infravirtrigaudiov1beta1.HostHealthReady {
		return true
	}
	rose32 := func(a, b *int32) bool { return b != nil && (a == nil || *b > *a) }
	rose64 := func(a, b *int64) bool { return b != nil && (a == nil || *b > *a) }
	if rose32(o.AllocatableCPU, n.AllocatableCPU) || rose64(o.AllocatableMemoryMiB, n.AllocatableMemoryMiB) ||
		rose64(o.AllocatableStorageBytes, n.AllocatableStorageBytes) {
		return true
	}
	if om, nm := hostMaxVMsRaw(oldHost), hostMaxVMsRaw(newHost); om > 0 && (nm == 0 || nm > om) {
		return true
	}
	for _, c := range n.Conditions {
		if c.Status != metav1.ConditionTrue {
			continue
		}
		if prev := meta.FindStatusCondition(o.Conditions, c.Type); prev == nil || prev.Status != metav1.ConditionTrue {
			return true
		}
	}
	return false
}

// hostCapacityRose is the predicate of the Host watch that wakes waiters: a
// new Host, or an update for which hostCapacityMayRise holds. A deleted Host
// frees nothing.
func hostCapacityRose() predicate.Funcs {
	return predicate.Funcs{
		CreateFunc: func(event.CreateEvent) bool { return true },
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldHost, okOld := e.ObjectOld.(*infravirtrigaudiov1beta1.Host)
			newHost, okNew := e.ObjectNew.(*infravirtrigaudiov1beta1.Host)
			return okOld && okNew && hostCapacityMayRise(oldHost, newHost)
		},
		DeleteFunc:  func(event.DeleteEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
}

// waitersOf returns a reconcile request for every VirtualMachine that waits
// for capacity on provider (placementWaiterIndex), except the VM named
// except. The listed items are shared with the cache and only read.
func waitersOf(ctx context.Context, reader client.Reader, provider, except types.NamespacedName) []reconcile.Request {
	var vms infravirtrigaudiov1beta1.VirtualMachineList
	if err := reader.List(ctx, &vms, client.MatchingFields{placementWaiterIndex: provider.String()},
		client.UnsafeDisableDeepCopy); err != nil {
		log.FromContext(ctx).Error(err, "Failed to list the VirtualMachines waiting for capacity; they are retried at the end of their backoff",
			"provider", provider.String())
		return nil
	}
	reqs := make([]reconcile.Request, 0, len(vms.Items))
	for i := range vms.Items {
		vm := &vms.Items[i]
		key := client.ObjectKeyFromObject(vm)
		// The key is re-checked (defense in depth): the index value is the key.
		if key == except || placementProviderKey(vm) != provider || !waitingForCapacity(vm) {
			continue
		}
		reqs = append(reqs, reconcile.Request{NamespacedName: key})
	}
	return reqs
}

// waitersForReleasedVM maps a VM that released capacity to the waiters of its
// Provider.
func (r *VirtualMachineReconciler) waitersForReleasedVM(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine) []reconcile.Request {
	provider := placementProviderKey(vm)
	reqs := waitersOf(ctx, r.Client, provider, client.ObjectKeyFromObject(vm))
	metrics.RecordVMWake(provider.String(), metrics.WakeReasonCapacityReleased, len(reqs))
	return reqs
}

// waitersForHost maps a Host whose capacity may have risen to the waiters of
// its Provider (in the Host's namespace, like every clustered object).
func (r *VirtualMachineReconciler) waitersForHost(ctx context.Context, obj client.Object) []reconcile.Request {
	h, ok := obj.(*infravirtrigaudiov1beta1.Host)
	if !ok || h.Spec.ProviderRef.Name == "" {
		return nil
	}
	provider := types.NamespacedName{Namespace: h.Namespace, Name: h.Spec.ProviderRef.Name}
	reqs := waitersOf(ctx, r.Client, provider, types.NamespacedName{})
	metrics.RecordVMWake(provider.String(), metrics.WakeReasonHostCapacity, len(reqs))
	return reqs
}

// withCapacityWakeWatches adds to b the watches that wake the VMs waiting for
// capacity: other VMs releasing capacity, Hosts whose capacity may have risen,
// and the in-process hand-over channel of the FIFO rule (wakePlacementWaiter).
// The same Host watch also wakes the VMs whose power-on or Create is held
// until their Host is Ready (holdUntilHostReady), once it is.
// The VM watch and the channel are raw sources, so the controller's event
// filter — which drops VM deletes and status-only VM updates — does not apply
// to them; their goroutines are the controller's and stop with the manager.
//
// A woken VM is simply reconciled at once: the unschedulable backoff only
// sets the requeue of a no-fit, it never gates a reconcile, so a waiter that
// now fits is placed by that reconcile, and one that still does not fit gets
// the same (unchanged, so unwritten) Unschedulable condition and the next step
// of its backoff.
func (r *VirtualMachineReconciler) withCapacityWakeWatches(b *builder.Builder, mgr ctrl.Manager) *builder.Builder {
	r.placementWake = make(chan event.TypedGenericEvent[*infravirtrigaudiov1beta1.VirtualMachine], placementWakeBuffer)
	return b.
		WatchesRawSource(source.Kind(mgr.GetCache(), &infravirtrigaudiov1beta1.VirtualMachine{},
			handler.TypedEnqueueRequestsFromMapFunc(r.waitersForReleasedVM), capacityReleased())).
		WatchesRawSource(source.Channel(r.placementWake,
			&handler.TypedEnqueueRequestForObject[*infravirtrigaudiov1beta1.VirtualMachine]{})).
		Watches(&infravirtrigaudiov1beta1.Host{}, handler.EnqueueRequestsFromMapFunc(r.vmsToWakeForHost),
			builder.WithPredicates(hostWakes()))
}

// hostWakes is the predicate of the Host watch: hostCapacityRose for the VMs
// that wait for capacity, or a Host that became Ready for a power-on
// (hostBecameReady) for the VMs held until it is (holdUntilHostReady).
func hostWakes() predicate.Funcs {
	capacity := hostCapacityRose()
	return predicate.Funcs{
		CreateFunc: capacity.CreateFunc,
		UpdateFunc: func(e event.UpdateEvent) bool {
			if capacity.UpdateFunc(e) {
				return true
			}
			oldHost, okOld := e.ObjectOld.(*infravirtrigaudiov1beta1.Host)
			newHost, okNew := e.ObjectNew.(*infravirtrigaudiov1beta1.Host)
			return okOld && okNew && hostBecameReady(oldHost, newHost)
		},
		DeleteFunc:  capacity.DeleteFunc,
		GenericFunc: capacity.GenericFunc,
	}
}

// vmsToWakeForHost maps a Host event that passed hostWakes to the VMs waiting
// for capacity on its Provider (waitersForHost) and the VMs held until this
// Host is Ready (hostReadyWaitersOf). A VM woken that has nothing new to do
// gets the same (unchanged, so unwritten) condition again.
func (r *VirtualMachineReconciler) vmsToWakeForHost(ctx context.Context, obj client.Object) []reconcile.Request {
	reqs := r.waitersForHost(ctx, obj)
	h, ok := obj.(*infravirtrigaudiov1beta1.Host)
	if !ok || !hostReadyForPowerOn(h) {
		return reqs
	}
	ready := hostReadyWaitersOf(ctx, r.Client, client.ObjectKeyFromObject(h))
	metrics.RecordVMWake(hostProviderKey(h).String(), metrics.WakeReasonHostReady, len(ready))
	for _, q := range ready {
		if !slices.Contains(reqs, q) {
			reqs = append(reqs, q)
		}
	}
	return reqs
}

// wakePlacementWaiter enqueues the VM key at once through the hand-over
// channel. It never blocks: without a channel (no manager) or with a full
// buffer the waiter keeps its own backoff.
func (r *VirtualMachineReconciler) wakePlacementWaiter(ctx context.Context, key types.NamespacedName) {
	if r.placementWake == nil {
		return
	}
	vm := &infravirtrigaudiov1beta1.VirtualMachine{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name}}
	select {
	case r.placementWake <- event.TypedGenericEvent[*infravirtrigaudiov1beta1.VirtualMachine]{Object: vm}:
	default:
		log.FromContext(ctx).V(1).Info("Placement wake buffer full; the waiter keeps its own backoff", "vm", key.String())
	}
}

// ─── FIFO among waiters ──────────────────────────────────────────────────────

// placementWaiter is the in-process record of one VM waiting for capacity
// on a clustered Provider, kept from its no-fit until it is placed, deleted,
// or its record expires (placementWaiterTTL).
type placementWaiter struct {
	key types.NamespacedName
	uid string
	// since is when the VM started waiting (waitStart at its first record).
	since time.Time
	// recorded is when the record was last refreshed (each no-fit).
	recorded time.Time
	// resources is the VM's request at its last no-fit.
	resources scheduler.ResourceRequest
	// hosts are the hosts it could take if they had room: at its last no-fit
	// rejected only for capacity or the VM limit
	// (scheduler.NoFeasibleHostError.CapacityRejectedHosts), or the host it
	// yielded.
	hosts []string
	// yieldedAt is when a VM first yielded to it since its last record; zero
	// when none has.
	yieldedAt time.Time
}

// older reports whether w is ahead of the waiter (since, uid) in the queue:
// it started waiting earlier, the UID breaking a tie. It is a strict total
// order, so two waiters can never each be ahead of the other.
func (w *placementWaiter) older(since time.Time, uid string) bool {
	if !w.since.Equal(since) {
		return w.since.Before(since)
	}
	return w.uid < uid
}

// placementWaiters is the in-process FIFO record of the VMs waiting for
// capacity, per clustered Provider. It is consulted and updated only with
// the Provider's assume lock held (scheduleAndAssume), so the decisions of
// concurrent reconciles of one Provider are serialised. The zero value is
// ready to use and it is safe for concurrent use. In-process state is
// correct: only the elected leader runs this reconciler; after a restart the
// queue is rebuilt from the waiters' next no-fits, in the order of their
// Placed conditions.
type placementWaiters struct {
	mu         sync.Mutex
	byProvider map[string]map[string]*placementWaiter
	providerOf map[string]string
}

// waitStart is when vm started waiting, as of now: the transition time of its
// Placed=False/Unschedulable condition when set and not in the future, now
// otherwise.
func waitStart(vm *infravirtrigaudiov1beta1.VirtualMachine, now time.Time) time.Time {
	c := meta.FindStatusCondition(vm.Status.Conditions, k8s.ConditionPlaced)
	if c != nil && c.Status == metav1.ConditionFalse && c.Reason == k8s.ReasonUnschedulable &&
		!c.LastTransitionTime.IsZero() && c.LastTransitionTime.Before(&metav1.Time{Time: now}) {
		return c.LastTransitionTime.Time
	}
	return now
}

// record notes a no-fit (or a yield) of vm on provider at now: a new waiter
// starts waiting at waitStart, an existing one keeps its place. Refreshing a
// record ends the grace of any yield to it.
func (q *placementWaiters) record(provider string, vm *infravirtrigaudiov1beta1.VirtualMachine,
	res scheduler.ResourceRequest, hosts []string, now time.Time) {
	uid := vmSchedulingUID(vm)
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.byProvider == nil {
		q.byProvider = map[string]map[string]*placementWaiter{}
		q.providerOf = map[string]string{}
	}
	since := waitStart(vm, now)
	if w, ok := q.byProvider[provider][uid]; ok {
		since = w.since
	}
	q.forgetLocked(uid)
	q.sweepLocked(now)
	m := q.byProvider[provider]
	if m == nil {
		m = map[string]*placementWaiter{}
		q.byProvider[provider] = m
	}
	m[uid] = &placementWaiter{
		key: client.ObjectKeyFromObject(vm), uid: uid, since: since, recorded: now,
		resources: res, hosts: slices.Clone(hosts),
	}
	q.providerOf[uid] = provider
}

// sweepLocked drops every record older than placementWaiterTTL, of any
// Provider, so records of VMs or Providers deleted without a reconcile that
// forgets them do not accumulate. It runs with q.mu held.
func (q *placementWaiters) sweepLocked(now time.Time) {
	for p, m := range q.byProvider {
		for id, w := range m {
			if now.Sub(w.recorded) > placementWaiterTTL {
				delete(m, id)
				delete(q.providerOf, id)
			}
		}
		if len(m) == 0 {
			delete(q.byProvider, p)
		}
	}
}

// forget drops the VM uid's record, if any.
func (q *placementWaiters) forget(uid string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.forgetLocked(uid)
}

// forgetLocked is forget with q.mu held.
func (q *placementWaiters) forgetLocked(uid string) {
	p, ok := q.providerOf[uid]
	if !ok {
		return
	}
	delete(q.byProvider[p], uid)
	if len(q.byProvider[p]) == 0 {
		delete(q.byProvider, p)
	}
	delete(q.providerOf, uid)
}

// position returns when vm started waiting on provider: its record's start
// or, without a record (after a manager restart, a failover or an expired
// record), the start of its Unschedulable condition (waitStart), so a VM that
// has waited long does not queue behind waiters that started after it.
func (q *placementWaiters) position(provider string, vm *infravirtrigaudiov1beta1.VirtualMachine, now time.Time) time.Time {
	q.mu.Lock()
	defer q.mu.Unlock()
	if w, ok := q.byProvider[provider][vmSchedulingUID(vm)]; ok {
		return w.since
	}
	return waitStart(vm, now)
}

// ahead returns copies of the live waiters of provider ahead of (since, uid),
// oldest first. A record older than placementWaiterTTL is dropped; a waiter a
// VM yielded to more than placementYieldGrace ago without coming back is
// passed over.
func (q *placementWaiters) ahead(provider, uid string, since, now time.Time) []placementWaiter {
	q.mu.Lock()
	defer q.mu.Unlock()
	var out []placementWaiter
	for id, w := range q.byProvider[provider] {
		if now.Sub(w.recorded) > placementWaiterTTL {
			q.forgetLocked(id)
			continue
		}
		if id == uid || !w.older(since, uid) {
			continue
		}
		if !w.yieldedAt.IsZero() && now.Sub(w.yieldedAt) > placementYieldGrace {
			continue
		}
		out = append(out, *w)
	}
	slices.SortFunc(out, func(a, b placementWaiter) int {
		if a.older(b.since, b.uid) {
			return -1
		}
		return 1
	})
	return out
}

// yielded notes that a VM yielded to the waiter uid at now; the grace counts
// from the first yield since the waiter's last record.
func (q *placementWaiters) yielded(provider, uid string, now time.Time) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if w, ok := q.byProvider[provider][uid]; ok && w.yieldedAt.IsZero() {
		w.yieldedAt = now
	}
}

// yieldTarget returns the first of waiters (oldest first) that the VM self,
// about to be placed on host, must yield to: a waiter that could take host
// (it is among its capacity-rejected hosts) and fits there now
// (scheduler.CheckResize as a create: the free CPU, memory and VM slots left
// by placed and committed, without self) but would not fit once self is
// placed there too. A waiter that does not fit host now, or that fits beside
// self, is no reason to yield, so a waiter never blocks a VM that fits
// elsewhere, a smaller VM where the waiter cannot fit, or a host with room for
// both.
func yieldTarget(
	waiters []placementWaiter,
	host *infravirtrigaudiov1beta1.Host,
	pool infravirtrigaudiov1beta1.HostPoolSpec,
	placed []scheduler.PlacedVM,
	committed map[string]scheduler.HostCommitted,
	maxVMs int32,
	self scheduler.PlacedVM,
) (placementWaiter, bool) {
	var withSelf []scheduler.PlacedVM
	for _, w := range waiters {
		if !slices.Contains(w.hosts, host.Name) {
			continue
		}
		check := scheduler.ResizeRequest{
			Host: *host, Pool: pool, VMUID: w.uid, Desired: w.resources,
			PlacedVMs: placed, Committed: committed, MaxVMs: maxVMs,
		}
		if scheduler.CheckResize(check) != nil {
			continue
		}
		if withSelf == nil {
			withSelf = append(slices.Clip(placed), self)
		}
		check.PlacedVMs = withSelf
		if scheduler.CheckResize(check) == nil {
			continue
		}
		return w, true
	}
	return placementWaiter{}, false
}

// placementYieldError is the outcome of a schedule whose pick was given up
// for a VM that has waited longer (yieldTarget): nothing was assumed, and
// waiter is woken once the Provider's lock is released.
type placementYieldError struct {
	waiter types.NamespacedName
}

// Error implements error. It names no VM: the waiter may be another tenant's.
func (e *placementYieldError) Error() string {
	return "the capacity this VM would take is held for a VM of the same Provider that has waited longer for it"
}

// placementYieldMessage is the Placed and Provisioning message of a VM that
// yielded. It is the same on every yield, so a repeated yield writes nothing,
// and it names no host and no other VM.
const placementYieldMessage = "the capacity this VM would take is held for a VirtualMachine of the same Provider that " +
	"has waited longer for it; this VM is retried shortly and placed on what is left"

// fifoApplies reports whether a VM being scheduled with req takes part in the
// FIFO rule: a fresh placement only. A VM re-selecting its current binding,
// or a migration target bound to the host its disk was imported to, neither
// yields nor is yielded to.
func fifoApplies(req *scheduler.Request) bool {
	return req.CurrentBinding == "" && req.RequiredHost == ""
}

// notePlacementOutcome updates the FIFO record of vm after a schedule on
// provider, with its assume lock held: a no-fit records (or refreshes) it as
// a waiter on the hosts that only lacked room; any other outcome forgets it.
func (r *VirtualMachineReconciler) notePlacementOutcome(provider string, vm *infravirtrigaudiov1beta1.VirtualMachine,
	req *scheduler.Request, err error) {
	var nf *scheduler.NoFeasibleHostError
	if err != nil && fifoApplies(req) && stderrors.As(err, &nf) {
		r.waiters.record(provider, vm, req.Resources, nf.CapacityRejectedHosts(), r.now())
		return
	}
	r.waiters.forget(vmSchedulingUID(vm))
}

// yieldToWaiter applies the FIFO rule to vm, about to be placed on hostID by
// req, with provider's assume lock held: when a VM ahead of it in the queue
// would take hostID and vm would leave it no room (yieldTarget), vm is
// recorded as a waiter for hostID and the waiter to wake is returned.
func (r *VirtualMachineReconciler) yieldToWaiter(provider string, vm *infravirtrigaudiov1beta1.VirtualMachine,
	req *scheduler.Request, hostID string) (types.NamespacedName, bool) {
	if !fifoApplies(req) {
		return types.NamespacedName{}, false
	}
	now := r.now()
	uid := vmSchedulingUID(vm)
	waiters := r.waiters.ahead(provider, uid, r.waiters.position(provider, vm, now), now)
	if len(waiters) == 0 {
		return types.NamespacedName{}, false
	}
	var host *infravirtrigaudiov1beta1.Host
	for i := range req.Candidates {
		if req.Candidates[i].Name == hostID {
			host = &req.Candidates[i]
			break
		}
	}
	if host == nil {
		return types.NamespacedName{}, false
	}
	self := scheduler.PlacedVM{Name: vm.Name, UID: uid, HostID: hostID, Resources: req.Resources, CapacityOnly: true}
	w, ok := yieldTarget(waiters, host, req.Pool, req.PlacedVMs, req.Committed, req.HostMaxVMs[hostID], self)
	if !ok {
		return types.NamespacedName{}, false
	}
	r.waiters.yielded(provider, w.uid, now)
	r.waiters.record(provider, vm, req.Resources, []string{hostID}, now)
	return w.key, true
}
