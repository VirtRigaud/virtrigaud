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
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/k8s"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
	"github.com/projectbeskar/virtrigaud/internal/scheduler"
)

// Waking the clustered VMs that wait for capacity, and FIFO among them
// (placement_wake.go).

// wakeFixture is a reconciler over a fake client with every placement index,
// a clock the test advances, a hand-over channel the test reads, and a count
// of the VM status writes.
type wakeFixture struct {
	r      *VirtualMachineReconciler
	now    time.Time
	writes atomic.Int32
}

func newWakeFixture(t *testing.T, objs ...client.Object) *wakeFixture {
	t.Helper()
	f := &wakeFixture{now: time.Now()}
	fc := fake.NewClientBuilder().
		WithScheme(coverageTestScheme(t)).
		WithObjects(objs...).
		WithIndex(&infravirtrigaudiov1beta1.VirtualMachine{}, placementProviderIndex, placementProviderIndexValue).
		WithIndex(&infravirtrigaudiov1beta1.VirtualMachine{}, placementHostIndex, placementHostIndexValue).
		WithIndex(&infravirtrigaudiov1beta1.VirtualMachine{}, placementWaiterIndex, placementWaiterIndexValue).
		WithStatusSubresource(&infravirtrigaudiov1beta1.VirtualMachine{}).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				if _, ok := obj.(*infravirtrigaudiov1beta1.VirtualMachine); ok {
					f.writes.Add(1)
				}
				return c.SubResource(sub).Update(ctx, obj, opts...)
			},
		}).
		Build()
	f.r = &VirtualMachineReconciler{
		Client:         fc,
		Scheme:         fc.Scheme(),
		RemoteResolver: &stubResolver{provider: &concurrentCreateProvider{}},
		clock:          func() time.Time { return f.now },
		placementWake:  make(chan event.TypedGenericEvent[*infravirtrigaudiov1beta1.VirtualMachine], placementWakeBuffer),
	}
	return f
}

// advance moves the fixture's clock.
func (f *wakeFixture) advance(d time.Duration) { f.now = f.now.Add(d) }

// resolveSized schedules the stored VM name with a request of cpu vCPUs and
// returns the host it chose ("" when not placed) and the result. The VM is
// read afresh first, as a reconcile does.
func (f *wakeFixture) resolveSized(t *testing.T, name string, cpu int32) (string, ctrl.Result) {
	t.Helper()
	vm := readVM(t, f.r.Client, name)
	req := contracts.CreateRequest{Class: contracts.VMClass{CPU: cpu, MemoryMiB: 4096}}
	p, res, err := f.r.resolveClusterPlacement(context.Background(), vm, clusteredProviderCR("prov-cluster", capNS), req, nil)
	require.NoError(t, err)
	if p == nil {
		return "", res
	}
	// The pick is recorded, as the pendingHost write would; the assumption
	// is then settled by the record.
	vm.Status.Placement = &infravirtrigaudiov1beta1.PlacementStatus{PendingHost: p.hostID, Pool: "pool-a"}
	require.NoError(t, f.r.Status().Update(context.Background(), vm))
	return p.hostID, res
}

// woken returns the VMs woken through the hand-over channel so far.
func (f *wakeFixture) woken() []string {
	var out []string
	for {
		select {
		case e := <-f.r.placementWake:
			out = append(out, e.Object.Name)
		default:
			return out
		}
	}
}

// waiterVM is a VM of provider waiting with Placed=False/Unschedulable.
func waiterVM(name, provider string) *infravirtrigaudiov1beta1.VirtualMachine {
	vm := capVM(name)
	vm.Spec.ProviderRef.Name = provider
	setPlacedCondition(vm, metav1.ConditionFalse, k8s.ReasonUnschedulable, "no feasible host")
	return vm
}

func requestNames(reqs []reconcile.Request) []string {
	out := make([]string, 0, len(reqs))
	for _, r := range reqs {
		out = append(out, r.Name)
	}
	return out
}

func TestWaitingForCapacity(t *testing.T) {
	assert.False(t, waitingForCapacity(capVM("fresh")))
	assert.True(t, waitingForCapacity(waiterVM("w", "prov-cluster")))
	assert.Equal(t, []string{capNS + "/prov-cluster"}, placementWaiterIndexValue(waiterVM("w", "prov-cluster")))

	held := capVM("held")
	setPlacedCondition(held, metav1.ConditionFalse, k8s.ReasonInheritedAdmissionOverCapacity, "held")
	assert.True(t, waitingForCapacity(held))

	resize := capVM("resize")
	setResizeRefused(resize, k8s.ReasonInsufficientHostCapacity, "no room")
	assert.True(t, waitingForCapacity(resize))

	excluded := capVM("excluded")
	setPlacedCondition(excluded, metav1.ConditionFalse, k8s.ReasonAllHostsExcluded, "excluded")
	assert.False(t, waitingForCapacity(excluded), "a name conflict is not a wait for capacity")

	deleting := waiterVM("deleting", "prov-cluster")
	deleting.DeletionTimestamp = &metav1.Time{Time: time.Now()}
	assert.False(t, waitingForCapacity(deleting))
	assert.Nil(t, placementWaiterIndexValue(deleting))
}

func TestVMUpdateReleasesCapacity(t *testing.T) {
	bound := func() *infravirtrigaudiov1beta1.VirtualMachine {
		vm := withPlacement(capVM("a"), "host-alpha", "")
		vm.Finalizers = []string{infravirtrigaudiov1beta1.VirtualMachineFinalizer}
		vm.Status.CurrentResources = &infravirtrigaudiov1beta1.VirtualMachineResources{CPU: i32p(4), MemoryMiB: i64p(4096)}
		return vm
	}
	cases := []struct {
		name   string
		mutate func(vm *infravirtrigaudiov1beta1.VirtualMachine)
		want   bool
	}{
		{"status-only change keeping the host", func(vm *infravirtrigaudiov1beta1.VirtualMachine) { vm.Status.Phase = "Running" }, false},
		{"growth", func(vm *infravirtrigaudiov1beta1.VirtualMachine) { vm.Status.CurrentResources.CPU = i32p(8) }, false},
		{"placement cleared", func(vm *infravirtrigaudiov1beta1.VirtualMachine) { vm.Status.Placement = nil }, true},
		{"moved", func(vm *infravirtrigaudiov1beta1.VirtualMachine) { vm.Status.Placement.Host = "host-beta" }, true},
		{"finalizer removed while deleting", func(vm *infravirtrigaudiov1beta1.VirtualMachine) {
			vm.DeletionTimestamp = &metav1.Time{Time: time.Now()}
			vm.Finalizers = nil
		}, true},
		{"CPU shrink recorded", func(vm *infravirtrigaudiov1beta1.VirtualMachine) { vm.Status.CurrentResources.CPU = i32p(2) }, true},
		{"memory ceiling lowered", func(vm *infravirtrigaudiov1beta1.VirtualMachine) {
			vm.Status.Placement.MemoryCeilingMiB = i64p(1024)
		}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			oldVM, newVM := bound(), bound()
			tc.mutate(newVM)
			assert.Equal(t, tc.want, vmUpdateReleasesCapacity(oldVM, newVM))
		})
	}

	t.Run("resize reservation released", func(t *testing.T) {
		oldVM, newVM := bound(), bound()
		oldVM.Status.Placement.ResizeReservation = &infravirtrigaudiov1beta1.PlacementResources{CPU: 8, MemoryMiB: 8192}
		assert.True(t, vmUpdateReleasesCapacity(oldVM, newVM))
	})
	t.Run("memory ceiling lowered from a recorded one", func(t *testing.T) {
		oldVM, newVM := bound(), bound()
		oldVM.Status.Placement.MemoryCeilingMiB = i64p(16384)
		newVM.Status.Placement.MemoryCeilingMiB = i64p(4096)
		assert.True(t, vmUpdateReleasesCapacity(oldVM, newVM))
	})
	t.Run("an unplaced VM releases nothing", func(t *testing.T) {
		assert.False(t, vmUpdateReleasesCapacity(capVM("x"), capVM("x")))
	})
	t.Run("delete of a VM whose record names a host", func(t *testing.T) {
		gone := bound()
		gone.Finalizers = nil
		gone.DeletionTimestamp = &metav1.Time{Time: time.Now()}
		assert.True(t, vmDeleteReleasesCapacity(gone), "read without holdsPlacement")
		assert.False(t, vmDeleteReleasesCapacity(capVM("unplaced")))
	})
}

func TestHostCapacityMayRise(t *testing.T) {
	base := func() *infravirtrigaudiov1beta1.Host {
		h := capHost("host-alpha", 4)
		h.Status.Agent = &infravirtrigaudiov1beta1.HostAgentStatus{EnrolmentID: "e1"}
		h.Status.AgentInventory = &infravirtrigaudiov1beta1.HostAgentInventoryStatus{EnrolmentID: "e1", MaxVMs: 2}
		return h
	}
	cases := []struct {
		name   string
		mutate func(h *infravirtrigaudiov1beta1.Host)
		want   bool
	}{
		{"heartbeat only", func(h *infravirtrigaudiov1beta1.Host) {
			h.Status.LastHeartbeatTime = &metav1.Time{Time: time.Now().Add(time.Minute)}
		}, false},
		{"maxVMs raised", func(h *infravirtrigaudiov1beta1.Host) { h.Status.AgentInventory.MaxVMs = 3 }, true},
		{"maxVMs lifted", func(h *infravirtrigaudiov1beta1.Host) { h.Status.AgentInventory.MaxVMs = 0 }, true},
		{"maxVMs lowered", func(h *infravirtrigaudiov1beta1.Host) { h.Status.AgentInventory.MaxVMs = 1 }, false},
		{"CPU raised", func(h *infravirtrigaudiov1beta1.Host) { h.Status.AllocatableCPU = i32p(8) }, true},
		{"CPU lowered", func(h *infravirtrigaudiov1beta1.Host) { h.Status.AllocatableCPU = i32p(2) }, false},
		{"spec changed (schedulable)", func(h *infravirtrigaudiov1beta1.Host) { h.Spec.Schedulable = false }, true},
		{"condition became True", func(h *infravirtrigaudiov1beta1.Host) {
			meta.SetStatusCondition(&h.Status.Conditions, metav1.Condition{
				Type: infravirtrigaudiov1beta1.HostConditionStorageReady, Status: metav1.ConditionTrue, Reason: "Ready"})
		}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			oldHost, newHost := base(), base()
			tc.mutate(newHost)
			assert.Equal(t, tc.want, hostCapacityMayRise(oldHost, newHost))
		})
	}
	t.Run("became Ready", func(t *testing.T) {
		oldHost, newHost := base(), base()
		oldHost.Status.Health = infravirtrigaudiov1beta1.HostHealthNotReady
		assert.True(t, hostCapacityMayRise(oldHost, newHost))
	})
}

// TestWake_ReleasedVMWakesOnlyItsProvidersWaiters: a deleted bound VM enqueues
// the waiters of its own Provider, never those of another Provider, nor VMs
// that do not wait; a Host whose capacity rose does the same for its Provider.
func TestWake_ReleasedVMWakesOnlyItsProvidersWaiters(t *testing.T) {
	other := clusteredProviderCR("prov-other", capNS)
	f := newWakeFixture(t, append(capBase(), other,
		waiterVM("waiter-a", "prov-cluster"),
		waiterVM("waiter-b", "prov-cluster"),
		waiterVM("waiter-other", "prov-other"),
		withPlacement(capVM("placed"), "host-alpha", ""),
	)...)
	gone := withPlacement(capVM("gone"), "host-alpha", "")
	gone.Finalizers = []string{infravirtrigaudiov1beta1.VirtualMachineFinalizer}

	got := requestNames(f.r.waitersForReleasedVM(context.Background(), gone))
	assert.ElementsMatch(t, []string{"waiter-a", "waiter-b"}, got)

	host := capHost("host-alpha", 4)
	assert.ElementsMatch(t, []string{"waiter-a", "waiter-b"}, requestNames(f.r.waitersForHost(context.Background(), host)))
	host.Spec.ProviderRef.Name = "prov-other"
	assert.ElementsMatch(t, []string{"waiter-other"}, requestNames(f.r.waitersForHost(context.Background(), host)))

	// The VM releasing capacity is never its own waiter.
	self := waiterVM("waiter-a", "prov-cluster")
	assert.ElementsMatch(t, []string{"waiter-b"}, requestNames(f.r.waitersForReleasedVM(context.Background(), self)))
}

// TestWake_WokenWaiterThatFitsIsPlacedAtOnce: a waiter deep in its backoff is
// placed by the reconcile its wake triggers, not at the end of the backoff;
// one that still does not fit writes nothing and keeps backing off.
func TestWake_WokenWaiterThatFitsIsPlacedAtOnce(t *testing.T) {
	f := newWakeFixture(t, append(capBase(), capHost("host-alpha", 2), capVM("waiter"),
		withPlacement(capVM("blocker"), "host-alpha", ""))...)

	var backoff []time.Duration
	for i := 0; i < 3; i++ {
		host, res := f.resolveSized(t, "waiter", 2)
		require.Empty(t, host)
		backoff = append(backoff, res.RequeueAfter)
	}
	assert.Equal(t, []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute}, backoff)

	// A wake that frees nothing (a spurious one): nothing is written, and
	// the backoff goes on.
	writes := f.writes.Load()
	host, res := f.resolveSized(t, "waiter", 2)
	assert.Empty(t, host)
	assert.Equal(t, 2*time.Minute, res.RequeueAfter)
	assert.Equal(t, writes, f.writes.Load(), "a repeated identical refusal writes nothing")

	// The blocker goes: the wake's reconcile places the waiter immediately.
	require.NoError(t, f.r.Delete(context.Background(), readVM(t, f.r.Client, "blocker")))
	host, _ = f.resolveSized(t, "waiter", 2)
	assert.Equal(t, "host-alpha", host)
	assert.Equal(t, time.Duration(0), f.r.unschedulable.remaining(vmSchedulingUID(capVM("waiter")), f.now))
}

// TestFIFO_OlderWaiterWinsTheFreedHost: a slot frees up on a full host; a VM
// created after the waiter started waiting yields it, the waiter is woken and
// takes it, and the newcomer then waits on its own backoff.
func TestFIFO_OlderWaiterWinsTheFreedHost(t *testing.T) {
	f := newWakeFixture(t, append(capBase(), capHost("host-alpha", 4), capVM("waiter"),
		withPlacement(capVM("blocker-1"), "host-alpha", ""),
		withPlacement(capVM("blocker-2"), "host-alpha", ""))...)

	host, _ := f.resolveSized(t, "waiter", 2)
	require.Empty(t, host)

	f.advance(10 * time.Second)
	require.NoError(t, f.r.Delete(context.Background(), readVM(t, f.r.Client, "blocker-1")))
	require.NoError(t, f.r.Create(context.Background(), capVM("fresh")))

	// The newcomer is scheduled first, but yields.
	host, res := f.resolveSized(t, "fresh", 2)
	assert.Empty(t, host)
	assert.Equal(t, placementYieldRetryInterval, res.RequeueAfter, "a short retry, not a backoff")
	fresh := readVM(t, f.r.Client, "fresh")
	c := placedCondition(fresh)
	require.NotNil(t, c)
	assert.Equal(t, k8s.ReasonUnschedulable, c.Reason)
	assert.Equal(t, placementYieldMessage, c.Message)
	assert.NotContains(t, c.Message, "waiter")
	assert.NotContains(t, c.Message, "host-alpha")
	assert.Equal(t, []string{"waiter"}, f.woken())

	// A repeated yield writes nothing.
	writes := f.writes.Load()
	_, res = f.resolveSized(t, "fresh", 2)
	assert.Equal(t, placementYieldRetryInterval, res.RequeueAfter)
	assert.Equal(t, writes, f.writes.Load())
	f.woken()

	// The waiter takes the host; the newcomer then finds it full.
	host, _ = f.resolveSized(t, "waiter", 2)
	assert.Equal(t, "host-alpha", host)
	host, res = f.resolveSized(t, "fresh", 2)
	assert.Empty(t, host)
	assert.Equal(t, placementUnschedulableRetryInterval, res.RequeueAfter)
	assert.Empty(t, f.woken())
}

// TestFIFO_WaiterThatFitsNowhereDoesNotBlock: a waiter too large for any host
// never makes a smaller VM that fits yield.
func TestFIFO_WaiterThatFitsNowhereDoesNotBlock(t *testing.T) {
	f := newWakeFixture(t, append(capBase(), capHost("host-alpha", 4), capHost("host-beta", 2), capVM("big"),
		withPlacement(capVM("blocker"), "host-alpha", ""))...)

	host, _ := f.resolveSized(t, "big", 4)
	require.Empty(t, host, "4 vCPU fit on no host: alpha has 2 free, beta 2")

	f.advance(10 * time.Second)
	require.NoError(t, f.r.Create(context.Background(), capVM("small")))
	host, _ = f.resolveSized(t, "small", 2)
	assert.NotEmpty(t, host, "the small VM is placed")
	assert.Empty(t, f.woken())
}

// TestFIFO_RoomForBothYieldsNothing: a freed host with room for the waiter and
// the newcomer places the newcomer at once.
func TestFIFO_RoomForBothYieldsNothing(t *testing.T) {
	f := newWakeFixture(t, append(capBase(), capHost("host-alpha", 4), capVM("waiter"),
		withPlacement(capVM("blocker-1"), "host-alpha", ""),
		withPlacement(capVM("blocker-2"), "host-alpha", ""))...)
	host, _ := f.resolveSized(t, "waiter", 2)
	require.Empty(t, host)

	f.advance(10 * time.Second)
	require.NoError(t, f.r.Delete(context.Background(), readVM(t, f.r.Client, "blocker-1")))
	require.NoError(t, f.r.Delete(context.Background(), readVM(t, f.r.Client, "blocker-2")))
	require.NoError(t, f.r.Create(context.Background(), capVM("fresh")))
	host, _ = f.resolveSized(t, "fresh", 2)
	assert.Equal(t, "host-alpha", host)
	assert.Empty(t, f.woken())
}

// TestFIFO_TwoWaitersNoDeadlock: of two waiters for one freed slot the older
// is placed, whichever is scheduled first; the younger never blocks the older,
// and a waiter that does not come back stops holding the slot after the grace.
func TestFIFO_TwoWaitersNoDeadlock(t *testing.T) {
	t.Run("the older is placed", func(t *testing.T) {
		f := newWakeFixture(t, append(capBase(), capHost("host-alpha", 2), capVM("older"), capVM("younger"),
			withPlacement(capVM("blocker"), "host-alpha", ""))...)
		host, _ := f.resolveSized(t, "older", 2)
		require.Empty(t, host)
		f.advance(time.Second)
		host, _ = f.resolveSized(t, "younger", 2)
		require.Empty(t, host)

		f.advance(time.Second)
		require.NoError(t, f.r.Delete(context.Background(), readVM(t, f.r.Client, "blocker")))
		host, _ = f.resolveSized(t, "younger", 2)
		assert.Empty(t, host, "the younger yields")
		assert.Equal(t, []string{"older"}, f.woken())
		host, _ = f.resolveSized(t, "older", 2)
		assert.Equal(t, "host-alpha", host, "the older never yields to the younger")
		host, _ = f.resolveSized(t, "younger", 2)
		assert.Empty(t, host)
		assert.Empty(t, f.woken())
	})

	t.Run("a waiter that does not come back is passed over after the grace", func(t *testing.T) {
		f := newWakeFixture(t, append(capBase(), capHost("host-alpha", 2), capVM("older"), capVM("younger"),
			withPlacement(capVM("blocker"), "host-alpha", ""))...)
		host, _ := f.resolveSized(t, "older", 2)
		require.Empty(t, host)
		f.advance(time.Second)
		require.NoError(t, f.r.Delete(context.Background(), readVM(t, f.r.Client, "blocker")))
		host, _ = f.resolveSized(t, "younger", 2)
		require.Empty(t, host)

		// The older never reconciles again; the younger keeps yielding only
		// for the grace, then takes the host.
		f.advance(placementYieldGrace / 2)
		host, _ = f.resolveSized(t, "younger", 2)
		assert.Empty(t, host)
		f.advance(placementYieldGrace)
		host, _ = f.resolveSized(t, "younger", 2)
		assert.Equal(t, "host-alpha", host)
	})

	t.Run("a deleted waiter is forgotten", func(t *testing.T) {
		f := newWakeFixture(t, append(capBase(), capHost("host-alpha", 2), capVM("older"),
			withPlacement(capVM("blocker"), "host-alpha", ""))...)
		host, _ := f.resolveSized(t, "older", 2)
		require.Empty(t, host)
		f.r.forgetPlacement(readVM(t, f.r.Client, "older"))
		f.advance(time.Second)
		require.NoError(t, f.r.Delete(context.Background(), readVM(t, f.r.Client, "blocker")))
		require.NoError(t, f.r.Create(context.Background(), capVM("fresh")))
		host, _ = f.resolveSized(t, "fresh", 2)
		assert.Equal(t, "host-alpha", host)
	})
}

// TestFIFO_HostVMLimit: the VM limit is a scarce resource like CPU: a waiter
// rejected for the limit is ahead of a newcomer when a slot frees up.
func TestFIFO_HostVMLimit(t *testing.T) {
	hostQueue := func(max int32) *infravirtrigaudiov1beta1.Host {
		h := capHost("host-alpha", 64)
		h.Status.Agent = &infravirtrigaudiov1beta1.HostAgentStatus{EnrolmentID: "e1"}
		h.Status.AgentInventory = &infravirtrigaudiov1beta1.HostAgentInventoryStatus{EnrolmentID: "e1", MaxVMs: max}
		return h
	}
	waiters := []placementWaiter{{uid: "w", hosts: []string{"host-alpha"}, resources: scheduler.ResourceRequest{CPU: 1, MemoryMiB: 128}}}
	placed := []scheduler.PlacedVM{{UID: "a", HostID: "host-alpha", Resources: scheduler.ResourceRequest{CPU: 1, MemoryMiB: 128}}}
	self := scheduler.PlacedVM{UID: "self", HostID: "host-alpha", Resources: scheduler.ResourceRequest{CPU: 1, MemoryMiB: 128}, CapacityOnly: true}

	w, ok := yieldTarget(waiters, hostQueue(2), infravirtrigaudiov1beta1.HostPoolSpec{}, placed, nil, 2, self)
	assert.True(t, ok, "one slot left: the waiter would lose it")
	assert.Equal(t, "w", w.uid)
	_, ok = yieldTarget(waiters, hostQueue(3), infravirtrigaudiov1beta1.HostPoolSpec{}, placed, nil, 3, self)
	assert.False(t, ok, "two slots left: room for both")
	_, ok = yieldTarget(waiters, hostQueue(1), infravirtrigaudiov1beta1.HostPoolSpec{}, placed, nil, 1, self)
	assert.False(t, ok, "no slot: the waiter does not fit anyway")
	other := []placementWaiter{{uid: "w", hosts: []string{"host-beta"}, resources: waiters[0].resources}}
	_, ok = yieldTarget(other, hostQueue(2), infravirtrigaudiov1beta1.HostPoolSpec{}, placed, nil, 2, self)
	assert.False(t, ok, "a waiter that could not take this host is no reason to yield")
}

// TestPlacementWaiters_Order: the queue is a strict order by wait start, the
// UID breaking ties, and a record expires.
func TestPlacementWaiters_Order(t *testing.T) {
	var q placementWaiters
	now := time.Now()
	a, b := capVM("a"), capVM("b")
	q.record("p", b, scheduler.ResourceRequest{}, nil, now)
	q.record("p", a, scheduler.ResourceRequest{}, nil, now)
	ahead := q.ahead("p", "uid-z", now.Add(time.Second), now)
	require.Len(t, ahead, 2)
	assert.Equal(t, "uid-a", ahead[0].uid, "a tie is broken by UID")
	assert.Empty(t, q.ahead("p", "uid-a", now, now), "nothing is ahead of the first")
	assert.Len(t, q.ahead("p", "uid-b", now, now), 1)

	// A refreshed record keeps its place.
	q.record("p", b, scheduler.ResourceRequest{}, nil, now.Add(time.Minute))
	assert.Equal(t, now, q.position("p", b, now.Add(time.Hour)))

	// Another Provider's queue is separate.
	assert.Empty(t, q.ahead("other", "uid-z", now.Add(time.Second), now))

	// Records expire.
	assert.Empty(t, q.ahead("p", "uid-z", now.Add(time.Hour), now.Add(time.Minute+placementWaiterTTL+time.Second)))
	assert.Equal(t, now.Add(time.Hour), q.position("p", b, now.Add(time.Hour)))
}

// TestWaitStart: a waiter recorded after a manager restart keeps the start of
// its wait from its condition.
func TestWaitStart(t *testing.T) {
	now := time.Now()
	vm := waiterVM("w", "prov-cluster")
	c := meta.FindStatusCondition(vm.Status.Conditions, k8s.ConditionPlaced)
	c.LastTransitionTime = metav1.NewTime(now.Add(-time.Hour))
	assert.True(t, waitStart(vm, now).Equal(c.LastTransitionTime.Time))
	c.LastTransitionTime = metav1.NewTime(now.Add(time.Hour))
	assert.Equal(t, now, waitStart(vm, now), "a future transition time is not trusted")
	assert.Equal(t, now, waitStart(capVM("fresh"), now))
}

// TestPosition_UnrecordedWaiterKeepsItsPlace: without a record (after a
// manager restart or failover), a VM that has waited since before a recorded
// waiter is not queued behind it.
func TestPosition_UnrecordedWaiterKeepsItsPlace(t *testing.T) {
	now := time.Now()
	var q placementWaiters
	old := waiterVM("old", "prov-cluster")
	c := meta.FindStatusCondition(old.Status.Conditions, k8s.ConditionPlaced)
	c.LastTransitionTime = metav1.NewTime(now.Add(-time.Hour))
	young := capVM("young")
	q.record("p", young, scheduler.ResourceRequest{}, nil, now.Add(-time.Minute))

	since := q.position("p", old, now)
	assert.True(t, since.Equal(c.LastTransitionTime.Time), "the start comes from the condition")
	assert.Empty(t, q.ahead("p", vmSchedulingUID(old), since, now), "a younger waiter is not ahead of it")
	assert.Equal(t, now, q.position("p", capVM("fresh"), now), "a VM that never waited starts now")
}

// TestPlacementWaiters_SweepAcrossProviders: recording on one Provider drops
// expired records of every Provider.
func TestPlacementWaiters_SweepAcrossProviders(t *testing.T) {
	now := time.Now()
	var q placementWaiters
	gone := capVM("gone")
	q.record("deleted-provider", gone, scheduler.ResourceRequest{}, nil, now)
	q.record("p", capVM("live"), scheduler.ResourceRequest{}, nil, now.Add(placementWaiterTTL+time.Second))
	q.mu.Lock()
	defer q.mu.Unlock()
	assert.NotContains(t, q.byProvider, "deleted-provider")
	assert.NotContains(t, q.providerOf, vmSchedulingUID(gone))
	assert.Len(t, q.byProvider["p"], 1)
}
