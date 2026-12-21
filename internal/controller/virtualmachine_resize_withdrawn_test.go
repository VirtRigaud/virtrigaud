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
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/k8s"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
)

// These tests pin the recovery of a withdrawn clustered resize (#468): a
// resize reservation whose resize was withdrawn is released only after the
// provider synchronously confirmed the recorded size AFTER the reservation was
// written, and a Describe then reported the VM's size; never on time alone,
// never on a Describe alone. And the retirement of a stale refusal of a
// withdrawn resize that never reserved anything (#473).

// reconcileApp runs n reconciles of app on r.
func reconcileApp(t *testing.T, r *VirtualMachineReconciler, n int) {
	t.Helper()
	for range n {
		_, err := r.reconcileVM(context.Background(), getVM(t, r, "app"))
		require.NoError(t, err)
	}
}

// failingAppStatusWrites makes r's status writes of app fail while *fail is set.
func failingAppStatusWrites(t *testing.T, r *VirtualMachineReconciler, fail *atomic.Bool) {
	t.Helper()
	deny := func(obj client.Object) error {
		if fail.Load() && obj.GetName() == "app" {
			return errors.New("status write timed out")
		}
		return nil
	}
	r.Client = interceptedClient(t, r.Client, interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			if err := deny(obj); err != nil {
				return err
			}
			return c.SubResource(sub).Update(ctx, obj, opts...)
		},
		SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			if err := deny(obj); err != nil {
				return err
			}
			return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
		},
	})
}

// TestWithdrawnResize_NeverDispatchedIsConfirmedThenReleased: the reservation
// was stored and the manager stopped before sending the Reconfigure; on a new
// manager the resize is withdrawn. The new manager confirms the recorded size
// with the provider (a Reconfigure at 2 vCPU, under the reservation, without a
// new admission) and releases the reservation once Describe reports it. The
// host is never overbooked: the room is freed only after the confirmation.
func TestWithdrawnResize_NeverDispatchedIsConfirmedThenReleased(t *testing.T) {
	prov := reportingProvider(2, 4096)
	r := resizeFixture(t, prov, wantsCPU(sized("app", 2), 4), capVM("newvm"))
	admitted, err := admitApp(t, r, getVM(t, r, "app"))
	require.NoError(t, err)
	require.True(t, admitted)
	require.Empty(t, prov.reconfigureRefs, "stopped before the call")

	r2 := restartedVM(r)
	withdrawResize(t, r2, "app", 2)
	var reservedAtCall bool
	prov.onReconfigure = func() { reservedAtCall = reservationOf(t, r2, "app") != nil }
	reconcileApp(t, r2, 1)
	require.Len(t, prov.reconfigureReqs, 1, "the recorded size is confirmed with the provider")
	assert.Equal(t, int32(2), prov.reconfigureReqs[0].Class.CPU, "at the recorded size, never the withdrawn one")
	assert.Equal(t, "host-alpha", prov.reconfigureRefs[0].HostID)
	assert.True(t, reservedAtCall, "the reservation is still held while the confirmation runs")
	assert.Empty(t, assumedUIDs(r2), "no capacity admission for a confirmation")
	got := getVM(t, r2, "app")
	assert.Equal(t, k8s.ReasonReconcileSuccess, reconfiguringCondition(got).Reason)
	require.NotNil(t, got.Status.Placement.ResizeReservation, "released in a later pass, after Describe")
	assert.False(t, newVMFits(t, r2), "4 + 4 of 8 vCPU until then")

	reconcileApp(t, r2, 1)
	got = getVM(t, r2, "app")
	assert.Nil(t, got.Status.Placement.ResizeReservation, "released on the confirmation and the Describe")
	assert.Equal(t, int32(2), *got.Status.CurrentResources.CPU)
	assert.True(t, newVMFits(t, r2), "the room the withdrawn resize held is free again")
	reconcileApp(t, r2, 2)
	assert.Len(t, prov.reconfigureRefs, 1, "confirmed once")
}

// TestWithdrawnResize_NotReleasedByTimeAlone: while the provider does not
// confirm the recorded size (the call fails: it is busy with an earlier
// operation on the domain, or unreachable), the reservation stays however
// long it takes and whatever Describe reports, and the confirmation is retried
// on the failure backoff; it is released only once the provider answers.
func TestWithdrawnResize_NotReleasedByTimeAlone(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	prov := reportingProvider(2, 4096)
	prov.reconfigureErr = contracts.NewRetryableError("reconfigure of libvirt domain not performed: another operation on the same domain is still running", nil)
	vm := reservedSteadyVM(metav1.ConditionTrue, k8s.ReasonResizeReserved)
	r := resizeFixture(t, prov, vm, capVM("newvm"))
	r.clock = func() time.Time { return now }

	for range 6 {
		now = now.Add(24 * time.Hour)
		reconcileApp(t, r, 1)
		require.NotNil(t, reservationOf(t, r, "app"), "kept while unconfirmed")
		assert.False(t, newVMFits(t, r))
	}
	assert.Equal(t, k8s.ReasonProviderError, reconfiguringCondition(getVM(t, r, "app")).Reason)
	sent := len(prov.reconfigureRefs)
	assert.Equal(t, 6, sent, "one confirmation per pass once its backoff has passed")
	reconcileApp(t, r, 1)
	assert.Len(t, prov.reconfigureRefs, sent, "not re-sent within the failure backoff")

	prov.reconfigureErr = nil
	now = now.Add(reconfigureRetryMaxInterval)
	reconcileApp(t, r, 2)
	assert.Nil(t, reservationOf(t, r, "app"), "released once the provider confirmed the recorded size")
	assert.True(t, newVMFits(t, r))
}

// TestWithdrawnResize_DispatchedAndAppliedWaitsForTheVMSize: the earlier
// Reconfigure was sent and applied (the domain now has 4 vCPU), and the
// manager stopped before recording it; then the resize was withdrawn.
// Describe raises the recorded size to the 4 vCPU the VM holds, so the VM now
// asks to shrink: while it runs nothing is sent and the reservation stays.
func TestWithdrawnResize_DispatchedAndAppliedWaitsForTheVMSize(t *testing.T) {
	prov := reportingProvider(4, 4096) // applied
	r := resizeFixture(t, prov, reservedSteadyVM(metav1.ConditionTrue, k8s.ReasonResizeReserved), capVM("newvm"))
	reconcileApp(t, r, 3)
	got := getVM(t, r, "app")
	assert.Equal(t, int32(4), *got.Status.CurrentResources.CPU, "counted at what the VM holds")
	require.NotNil(t, got.Status.Placement.ResizeReservation, "kept")
	assert.Equal(t, k8s.ReasonShrinkPendingPowerOff, reconfiguringCondition(got).Reason)
	assert.Empty(t, prov.reconfigureRefs, "a running clustered VM is not shrunk")
	assert.False(t, newVMFits(t, r))
}

// TestWithdrawnResize_DispatchedMemoryGrowthWaitsForTheVMSize: the memory
// twin of the case above. The earlier Reconfigure grew the memory to 8192 MiB
// (the domain's maximum now reports it) and its outcome was never recorded;
// then the resize was withdrawn to the recorded 4096. Describe raises the
// recorded memory to 8192, so the VM now asks to shrink: while it runs no
// confirmation lowers its definition and the reservation stays. Once it is
// powered off the shrink is applied, and the reservation is released only
// after that is confirmed.
func TestWithdrawnResize_DispatchedMemoryGrowthWaitsForTheVMSize(t *testing.T) {
	prov := reportingProvider(2, 8192) // the memory growth was applied
	vm := reservedSteadyVM(metav1.ConditionTrue, k8s.ReasonResizeReserved)
	vm.Status.Placement.ResizeReservation = &infravirtrigaudiov1beta1.PlacementResources{CPU: 2, MemoryMiB: 8192}
	r := resizeFixture(t, prov, vm, capVM("newvm"))
	reconcileApp(t, r, 3)
	got := getVM(t, r, "app")
	assert.Equal(t, int64(8192), *got.Status.CurrentResources.MemoryMiB, "counted at what the VM holds")
	require.NotNil(t, got.Status.Placement.ResizeReservation, "kept")
	assert.Equal(t, k8s.ReasonShrinkPendingPowerOff, reconfiguringCondition(got).Reason)
	assert.Empty(t, prov.reconfigureRefs, "no confirmation lowers the running VM's memory")

	withdrawSpecPower(t, r, "app", infravirtrigaudiov1beta1.PowerStateOff)
	prov.describeResp.PowerState = string(contracts.PowerStateOff)
	prov.onReconfigure = func() { prov.describeResp.MaxMemoryMiB = 4096 } // applied offline
	reconcileApp(t, r, 1)
	require.Len(t, prov.reconfigureReqs, 1, "the shrink is applied while the VM is off")
	assert.Equal(t, int32(4096), prov.reconfigureReqs[0].Class.MemoryMiB)
	require.NotNil(t, reservationOf(t, r, "app"), "released only in a later pass, after Describe")
	reconcileApp(t, r, 1)
	assert.Nil(t, reservationOf(t, r, "app"))
	assert.Equal(t, int64(4096), *getVM(t, r, "app").Status.CurrentResources.MemoryMiB)
}

// TestWithdrawnResize_HotAddCeilingIsNotAGrowth: a hot-add VM whose reported
// memory maximum is its recorded ceiling has applied no growth: its recorded
// memory is not raised and the withdrawn resize is confirmed and released.
func TestWithdrawnResize_HotAddCeilingIsNotAGrowth(t *testing.T) {
	prov := reportingProvider(2, 8192)
	vm := reservedSteadyVM(metav1.ConditionTrue, k8s.ReasonResizeReserved)
	vm.Status.Placement.MemoryCeilingMiB = i64p(8192)
	r := resizeFixture(t, prov, vm, capVM("newvm"))
	reconcileApp(t, r, 2)
	got := getVM(t, r, "app")
	assert.Equal(t, int64(4096), *got.Status.CurrentResources.MemoryMiB)
	assert.Len(t, prov.reconfigureRefs, 1)
	assert.Nil(t, got.Status.Placement.ResizeReservation)
}

// TestWithdrawnResize_ConfirmationCarriesNoDiskSize: the confirmation sends
// the VM's CPU and memory only; a VMClass disk size is never grown by it.
func TestWithdrawnResize_ConfirmationCarriesNoDiskSize(t *testing.T) {
	prov := reportingProvider(2, 4096)
	r := resizeFixture(t, prov, reservedSteadyVM(metav1.ConditionTrue, k8s.ReasonResizeReserved), capVM("newvm"))
	class := &infravirtrigaudiov1beta1.VMClass{}
	require.NoError(t, r.Get(context.Background(), client.ObjectKey{Namespace: capNS, Name: "test-class"}, class))
	class.Spec.DiskDefaults = &infravirtrigaudiov1beta1.DiskDefaults{Size: resource.MustParse("40Gi")}
	require.NoError(t, r.Update(context.Background(), class))
	reconcileApp(t, r, 1)
	require.Len(t, prov.reconfigureReqs, 1)
	assert.Nil(t, prov.reconfigureReqs[0].Class.DiskDefaults, "no disk size in a confirmation")
	assert.Empty(t, prov.reconfigureReqs[0].Disks, "nor any disk")
	assert.Equal(t, int32(2), prov.reconfigureReqs[0].Class.CPU)
	assert.Equal(t, int32(4096), prov.reconfigureReqs[0].Class.MemoryMiB)
}

// TestWithdrawnResize_LegacyCeilingIsNotAGrowth: a VM placed before the
// memory ceiling was recorded has none; its first Describe records the
// ceiling (which counts the memory) and does not raise the recorded memory,
// which could take a hot-add VM's headroom for a growth.
func TestWithdrawnResize_LegacyCeilingIsNotAGrowth(t *testing.T) {
	prov := reportingProvider(2, 8192)
	vm := reservedSteadyVM(metav1.ConditionTrue, k8s.ReasonResizeReserved)
	vm.Status.Placement.MemoryCeilingMiB = nil
	r := resizeFixture(t, prov, vm, capVM("newvm"))
	prov.reconfigureErr = errors.New("confirmation refused")
	reconcileApp(t, r, 1)
	got := getVM(t, r, "app")
	assert.Equal(t, int64(4096), *got.Status.CurrentResources.MemoryMiB, "the recorded memory is not raised")
	require.NotNil(t, got.Status.Placement.MemoryCeilingMiB)
	assert.Equal(t, int64(8192), *got.Status.Placement.MemoryCeilingMiB, "the ceiling recorded from the Describe counts it")
	assert.Equal(t, int64(8192), admittedFootprint(got, smallVMClass(capNS)).MemoryMiB)
	assert.NotNil(t, got.Status.Placement.ResizeReservation)
}

// TestWithdrawnResize_ConfirmationKeepsTheDiskLimitWarning: a confirmation
// sends no disk size, so it must not remove an existing
// DiskSizeWithinLimit=False warning while the class disk is still over the
// limit.
func TestWithdrawnResize_ConfirmationKeepsTheDiskLimitWarning(t *testing.T) {
	prov := reportingProvider(2, 4096)
	vm := reservedSteadyVM(metav1.ConditionTrue, k8s.ReasonResizeReserved)
	meta.SetStatusCondition(&vm.Status.Conditions, metav1.Condition{
		Type: k8s.ConditionDiskSizeWithinLimit, Status: metav1.ConditionFalse, Reason: "DiskSizeExceedsLimit", Message: "withheld",
	})
	r := resizeFixture(t, prov, vm, capVM("newvm"))
	limit := resource.MustParse("20Gi")
	r.MaxDiskSize = &limit
	class := &infravirtrigaudiov1beta1.VMClass{}
	require.NoError(t, r.Get(context.Background(), client.ObjectKey{Namespace: capNS, Name: "test-class"}, class))
	class.Spec.DiskDefaults = &infravirtrigaudiov1beta1.DiskDefaults{Size: resource.MustParse("40Gi")}
	require.NoError(t, r.Update(context.Background(), class))

	reconcileApp(t, r, 1)
	require.Len(t, prov.reconfigureReqs, 1, "confirmed")
	c := meta.FindStatusCondition(getVM(t, r, "app").Status.Conditions, k8s.ConditionDiskSizeWithinLimit)
	require.NotNil(t, c, "the warning is kept: the class disk is still over the limit")
	assert.Equal(t, metav1.ConditionFalse, c.Status)
}

// withdrawSpecPower sets the VM's spec.powerState in the API server.
func withdrawSpecPower(t *testing.T, r *VirtualMachineReconciler, name string, ps infravirtrigaudiov1beta1.PowerState) {
	t.Helper()
	vm := getVM(t, r, name)
	vm.Spec.PowerState = ps
	require.NoError(t, r.Update(context.Background(), vm))
}

// TestWithdrawnResize_EachStrandingReasonRecovers: a withdrawn resize whose
// reservation is held with each reason that used to strand it gets the
// confirmation and is released, and the host is never overbooked: the room
// stays taken until the release.
func TestWithdrawnResize_EachStrandingReasonRecovers(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status metav1.ConditionStatus
		reason string
	}{
		{"ValidationError", metav1.ConditionFalse, k8s.ReasonValidationError},
		{"InsufficientHostCapacity", metav1.ConditionFalse, k8s.ReasonInsufficientHostCapacity},
		{"InheritedAdmissionOverCapacity", metav1.ConditionFalse, k8s.ReasonInheritedAdmissionOverCapacity},
		{"ResizeReserved", metav1.ConditionTrue, k8s.ReasonResizeReserved},
		{"PlacementError", metav1.ConditionFalse, k8s.ReasonPlacementError},
		{"ShrinkPendingPowerOff", metav1.ConditionFalse, k8s.ReasonShrinkPendingPowerOff},
		{"no condition", "", ""},
		{"synthetic unrecognised reason", metav1.ConditionFalse, syntheticUnknownReason},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prov := reportingProvider(2, 4096)
			r := restartedVM(resizeFixture(t, prov, reservedSteadyVM(tc.status, tc.reason), capVM("newvm")))
			prov.onReconfigure = func() { assert.False(t, newVMFits(t, r), "still reserved during the confirmation") }
			reconcileApp(t, r, 1)
			require.Len(t, prov.reconfigureReqs, 1)
			assert.Equal(t, int32(2), prov.reconfigureReqs[0].Class.CPU)
			assert.False(t, newVMFits(t, r), "not released by the answer alone")
			reconcileApp(t, r, 1)
			assert.Nil(t, reservationOf(t, r, "app"))
			assert.True(t, newVMFits(t, r))
		})
	}
}

// TestWithdrawnResize_InsufficientCapacityFlow: a reservation for 4 vCPU is
// held when a further growth to 6 is refused (InsufficientHostCapacity);
// withdrawing it to the recorded 2 confirms and releases.
func TestWithdrawnResize_InsufficientCapacityFlow(t *testing.T) {
	prov := reportingProvider(2, 4096)
	r := resizeFixture(t, prov, wantsCPU(sized("app", 2), 4), capVM("newvm"))
	admitted, err := admitApp(t, r, getVM(t, r, "app"))
	require.NoError(t, err)
	require.True(t, admitted) // stored; stopped before the call

	r2 := restartedVM(r)
	withdrawResize(t, r2, "app", 6)
	reconcileApp(t, r2, 1)
	got := getVM(t, r2, "app")
	require.Equal(t, k8s.ReasonInsufficientHostCapacity, reconfiguringCondition(got).Reason)
	require.NotNil(t, got.Status.Placement.ResizeReservation)
	require.Empty(t, prov.reconfigureRefs)

	withdrawResize(t, r2, "app", 2)
	reconcileApp(t, r2, 2)
	require.Len(t, prov.reconfigureReqs, 1)
	assert.Equal(t, int32(2), prov.reconfigureReqs[0].Class.CPU)
	assert.Nil(t, reservationOf(t, r2, "app"))
	assert.True(t, newVMFits(t, r2))
}

// TestWithdrawnResize_InheritedOverCapacityFlow: after a leader change the
// inherited reservation (4 vCPU) no longer fits, because another VM took 2 of
// the host's vCPU (InheritedAdmissionOverCapacity). Withdrawn, its recorded
// size is confirmed without revalidating the reservation (the confirmation
// asks for nothing beyond the recorded size) and the reservation is released:
// the host then counts 4 + 2 + 2 of 8.
func TestWithdrawnResize_InheritedOverCapacityFlow(t *testing.T) {
	prov := reportingProvider(2, 4096)
	r := resizeFixture(t, prov, wantsCPU(sized("app", 2), 4), capVM("newvm"))
	admitted, err := admitApp(t, r, getVM(t, r, "app"))
	require.NoError(t, err)
	require.True(t, admitted)
	// Another VM bound on the host meanwhile (a deposed leader's late write).
	require.NoError(t, r.Create(context.Background(), sized("late", 2)))
	late := getVM(t, r, "late")
	late.Status = sized("late", 2).Status
	require.NoError(t, r.Status().Update(context.Background(), late))

	r2 := restartedVM(r)
	admitted, err = admitApp(t, r2, getVM(t, r2, "app"))
	require.NoError(t, err)
	require.False(t, admitted, "4 (neighbour) + 2 (late) + 4 (reserved) of 8: held")
	require.Equal(t, k8s.ReasonInheritedAdmissionOverCapacity, reconfiguringCondition(getVM(t, r2, "app")).Reason)

	withdrawResize(t, r2, "app", 2)
	reconcileApp(t, r2, 2)
	require.Len(t, prov.reconfigureReqs, 1)
	assert.Equal(t, int32(2), prov.reconfigureReqs[0].Class.CPU)
	assert.Nil(t, reservationOf(t, r2, "app"))
	assert.Equal(t, int32(2), admittedFootprint(getVM(t, r2, "app"), smallVMClass(capNS)).CPU, "counted at its recorded size")
}

// TestWithdrawnResize_RequestThatCannotBeBuiltKeepsIt: while the reconfigure
// request cannot be built (an invalid VMClass), nothing is sent, so nothing
// confirms: the reservation stays (fail closed). Once the class is fixed, the
// confirmation goes out and the reservation is released.
func TestWithdrawnResize_RequestThatCannotBeBuiltKeepsIt(t *testing.T) {
	prov := reportingProvider(2, 4096)
	r := resizeFixture(t, prov, reservedSteadyVM(metav1.ConditionFalse, k8s.ReasonValidationError), capVM("newvm"))
	class := &infravirtrigaudiov1beta1.VMClass{}
	require.NoError(t, r.Get(context.Background(), client.ObjectKey{Namespace: capNS, Name: "test-class"}, class))
	class.Spec.DiskDefaults = &infravirtrigaudiov1beta1.DiskDefaults{Size: resource.MustParse("2Pi")}
	require.NoError(t, r.Update(context.Background(), class))

	reconcileApp(t, r, 3)
	assert.Empty(t, prov.reconfigureRefs)
	assert.NotNil(t, reservationOf(t, r, "app"))
	assert.Equal(t, k8s.ReasonValidationError, reconfiguringCondition(getVM(t, r, "app")).Reason)
	assert.False(t, newVMFits(t, r))

	class.Spec.DiskDefaults = nil
	require.NoError(t, r.Update(context.Background(), class))
	reconcileApp(t, r, 2)
	assert.Len(t, prov.reconfigureRefs, 1)
	assert.Nil(t, reservationOf(t, r, "app"))
}

// TestWithdrawnResize_AsyncConfirmationKeepsIt: a provider that answers the
// confirmation with a task (an asynchronous Reconfigure) proves nothing about
// an earlier operation it may still complete. The task is followed to its
// end and the reservation is kept, with an accurate condition; the
// confirmation is not sent again by itself.
func TestWithdrawnResize_AsyncConfirmationKeepsIt(t *testing.T) {
	prov := reportingProvider(2, 4096)
	prov.reconfigureResult.TaskRef = "task-1"
	var taskDone bool
	prov.IsTaskCompleteFn = func(context.Context, string) (bool, error) { return taskDone, nil }
	r := resizeFixture(t, prov, reservedSteadyVM(metav1.ConditionTrue, k8s.ReasonResizeReserved), capVM("newvm"))

	reconcileApp(t, r, 1)
	got := getVM(t, r, "app")
	require.Equal(t, "task-1", got.Status.ReconfigureTaskRef)
	c := reconfiguringCondition(got)
	assert.Equal(t, metav1.ConditionTrue, c.Status)
	assert.Equal(t, k8s.ReasonResizeConfirmAsync, c.Reason)
	reconcileApp(t, r, 1)
	assert.Equal(t, k8s.ReasonResizeConfirmAsync, reconfiguringCondition(getVM(t, r, "app")).Reason, "kept while the task runs")

	taskDone = true
	reconcileApp(t, r, 3)
	got = getVM(t, r, "app")
	assert.Empty(t, got.Status.ReconfigureTaskRef)
	c = reconfiguringCondition(got)
	assert.Equal(t, metav1.ConditionFalse, c.Status)
	assert.Equal(t, k8s.ReasonResizeConfirmAsync, c.Reason)
	assert.Equal(t, got.Generation, c.ObservedGeneration)
	assert.NotNil(t, got.Status.Placement.ResizeReservation, "an asynchronous confirmation releases nothing")
	assert.False(t, newVMFits(t, r))
	assert.Len(t, prov.reconfigureRefs, 1, "not sent again by itself")
}

// TestWithdrawnResize_LostOutcomeWriteConfirmsAgain: the confirmation was
// answered but its outcome write failed. The stored status keeps the
// reservation and the earlier condition; the next pass confirms again (a
// repeat of a declarative Reconfigure at the recorded size changes nothing)
// and releases.
func TestWithdrawnResize_LostOutcomeWriteConfirmsAgain(t *testing.T) {
	prov := reportingProvider(2, 4096)
	r := resizeFixture(t, prov, reservedSteadyVM(metav1.ConditionFalse, k8s.ReasonInsufficientHostCapacity), capVM("newvm"))
	var fail atomic.Bool
	failingAppStatusWrites(t, r, &fail)
	prov.onReconfigure = func() { fail.Store(true) }
	reconcileApp(t, r, 1)
	stored := getVM(t, r, "app")
	assert.NotNil(t, stored.Status.Placement.ResizeReservation)
	assert.Equal(t, k8s.ReasonInsufficientHostCapacity, reconfiguringCondition(stored).Reason, "the outcome was not stored")

	fail.Store(false)
	prov.onReconfigure = nil
	reconcileApp(t, r, 2)
	assert.Len(t, prov.reconfigureRefs, 2, "confirmed again")
	assert.Nil(t, reservationOf(t, r, "app"))
}

// TestWithdrawnResize_FailedReleaseWriteKeepsIt: a release whose write was not
// stored keeps the reservation stored and counting; the next pass releases it.
func TestWithdrawnResize_FailedReleaseWriteKeepsIt(t *testing.T) {
	prov := reportingProvider(2, 4096)
	r := resizeFixture(t, prov, reservedSteadyVM(metav1.ConditionTrue, k8s.ReasonResizeReserved), capVM("newvm"))
	var fail atomic.Bool
	failingAppStatusWrites(t, r, &fail)
	reconcileApp(t, r, 1) // confirmed and stored
	require.Equal(t, k8s.ReasonReconcileSuccess, reconfiguringCondition(getVM(t, r, "app")).Reason)

	fail.Store(true)
	reconcileApp(t, r, 1)
	assert.NotNil(t, reservationOf(t, r, "app"), "kept: the release was not stored")
	assert.False(t, newVMFits(t, r))

	fail.Store(false)
	reconcileApp(t, r, 1)
	assert.Nil(t, reservationOf(t, r, "app"))
	assert.Len(t, prov.reconfigureRefs, 1)
}

// TestWithdrawnResize_LateGrowthIsCountedAgain: the residual this recovery
// does not close (no provider-side fencing of a deposed leader). Should a
// Reconfigure sent earlier still apply after the release, the next Describe
// raises the recorded CPU to what the VM holds, so it counts again.
func TestWithdrawnResize_LateGrowthIsCountedAgain(t *testing.T) {
	prov := reportingProvider(2, 4096)
	r := resizeFixture(t, prov, reservedSteadyVM(metav1.ConditionTrue, k8s.ReasonResizeReserved), capVM("newvm"))
	reconcileApp(t, r, 2)
	require.Nil(t, reservationOf(t, r, "app"))

	prov.describeResp.VCPUs = 4 // a late Reconfigure applied
	reconcileApp(t, r, 1)
	assert.Equal(t, int32(4), *getVM(t, r, "app").Status.CurrentResources.CPU)
	assert.False(t, newVMFits(t, r), "counted at the 4 vCPU it holds again")
}

// TestWithdrawnReservationRecheck_Gates pins when a confirmation is due.
func TestWithdrawnReservationRecheck_Gates(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	r := &VirtualMachineReconciler{clock: func() time.Time { return now }}
	libvirt := clusteredProviderCR("prov-cluster", capNS)
	ch := clusteredProviderCR("prov-ch", capNS)
	ch.Spec.Type = infravirtrigaudiov1beta1.ProviderTypeCloudHypervisor

	sizedDesc := contracts.DescribeResponse{VCPUs: 2, MaxMemoryMiB: 4096}
	due, wait := r.withdrawnReservationRecheck(reservedSteadyVM(metav1.ConditionTrue, k8s.ReasonResizeReserved), libvirt, sizedDesc)
	assert.True(t, due)
	assert.Zero(t, wait)

	for _, d := range []contracts.DescribeResponse{{}, {VCPUs: 2}, {MaxMemoryMiB: 4096}} {
		due, _ = r.withdrawnReservationRecheck(reservedSteadyVM(metav1.ConditionTrue, k8s.ReasonResizeReserved), libvirt, d)
		assert.False(t, due, "not without a Describe that reports the VM's size: %+v", d)
	}

	due, _ = r.withdrawnReservationRecheck(reservedSteadyVM(metav1.ConditionTrue, k8s.ReasonResizeReserved), ch, sizedDesc)
	assert.False(t, due, "not offered where operation identity is required")

	due, _ = r.withdrawnReservationRecheck(reservedSteadyVM(metav1.ConditionFalse, k8s.ReasonReconcileSuccess), libvirt, sizedDesc)
	assert.False(t, due, "a settled outcome is released by settleResizeReservation")

	due, _ = r.withdrawnReservationRecheck(reservedSteadyVM(metav1.ConditionFalse, k8s.ReasonResizeConfirmAsync), libvirt, sizedDesc)
	assert.False(t, due, "an asynchronous confirmation is not re-sent by itself")

	withTask := reservedSteadyVM(metav1.ConditionTrue, k8s.ReasonTaskInProgress)
	withTask.Status.ReconfigureTaskRef = "task-1"
	due, _ = r.withdrawnReservationRecheck(withTask, libvirt, sizedDesc)
	assert.False(t, due, "a task is outstanding")

	none := sized("app", 2)
	due, _ = r.withdrawnReservationRecheck(none, libvirt, sizedDesc)
	assert.False(t, due, "no reservation")

	vm := reservedSteadyVM(metav1.ConditionFalse, k8s.ReasonInsufficientHostCapacity)
	r.reconfigureRetry.nextWithin(vmSchedulingUID(vm), now, providerErrorRetryInterval, reconfigureRetryMaxInterval)
	due, wait = r.withdrawnReservationRecheck(vm, libvirt, sizedDesc)
	assert.False(t, due)
	assert.Positive(t, wait, "waits for the failure backoff")
}

// ─── #473: a refusal of a withdrawn resize that reserved nothing ─────────────

// TestWithdrawnRefusal_RetiredWithoutProviderCall: a resize-up refused with
// InsufficientHostCapacity (nothing reserved or sent), then withdrawn: the
// next reconcile replaces the refusal with ResizeWithdrawn, with no provider
// call, no reservation and no assumption; phase and Ready are unchanged.
func TestWithdrawnRefusal_RetiredWithoutProviderCall(t *testing.T) {
	prov := reportingProvider(2, 4096)
	r := resizeFixture(t, prov, wantsCPU(sized("app", 2), 5), capVM("newvm")) // 4 + 5 of 8
	reconcileApp(t, r, 1)
	refused := getVM(t, r, "app")
	require.Equal(t, k8s.ReasonInsufficientHostCapacity, reconfiguringCondition(refused).Reason)
	require.Nil(t, refused.Status.Placement.ResizeReservation)

	withdrawResize(t, r, "app", 2)
	reconcileApp(t, r, 1)
	got := getVM(t, r, "app")
	c := reconfiguringCondition(got)
	require.NotNil(t, c)
	assert.Equal(t, metav1.ConditionFalse, c.Status)
	assert.Equal(t, k8s.ReasonResizeWithdrawn, c.Reason)
	assert.Equal(t, got.Generation, c.ObservedGeneration)
	assert.Contains(t, c.Message, "nothing is retried")
	assert.NotContains(t, c.Message, "next check")
	assert.Empty(t, prov.reconfigureRefs, "no provider call")
	assert.Nil(t, got.Status.Placement.ResizeReservation, "no reservation")
	assert.Empty(t, assumedUIDs(r), "no assumption")
	assert.False(t, waitingForCapacity(got), "no longer woken for capacity")
	assert.Equal(t, refused.Status.Phase, got.Status.Phase)
	assert.Equal(t, metav1.ConditionTrue, readyStatus(got), "the VM stays Ready (the steady state)")

	reconcileApp(t, r, 2)
	assert.Empty(t, prov.reconfigureRefs)
	assert.Equal(t, k8s.ReasonResizeWithdrawn, reconfiguringCondition(getVM(t, r, "app")).Reason, "stable")
}

// readyStatus is vm's Ready condition status ("" when absent).
func readyStatus(vm *infravirtrigaudiov1beta1.VirtualMachine) metav1.ConditionStatus {
	for _, c := range vm.Status.Conditions {
		if c.Type == k8s.ConditionReady {
			return c.Status
		}
	}
	return ""
}

// TestWithdrawnRefusal_ActiveRequestKeepsRefusal: while the over-capacity
// request is still asked for, the refusal stays and is retried on its backoff.
func TestWithdrawnRefusal_ActiveRequestKeepsRefusal(t *testing.T) {
	prov := reportingProvider(2, 4096)
	r := resizeFixture(t, prov, wantsCPU(sized("app", 2), 5), capVM("newvm"))
	var last time.Duration
	for i := range 3 {
		res, err := r.reconcileVM(context.Background(), getVM(t, r, "app"))
		require.NoError(t, err)
		assert.Equal(t, k8s.ReasonInsufficientHostCapacity, reconfiguringCondition(getVM(t, r, "app")).Reason)
		if i > 0 {
			assert.Greater(t, res.RequeueAfter, last, "backs off")
		}
		last = res.RequeueAfter
	}
	assert.Empty(t, prov.reconfigureRefs)
}

// TestWithdrawnRefusal_ThenAResizeThatFits: after the retirement, a resize
// that fits behaves exactly as before: ResizeReserved, then ReconcileSuccess,
// then the reservation is released.
func TestWithdrawnRefusal_ThenAResizeThatFits(t *testing.T) {
	prov := reportingProvider(2, 4096)
	r := resizeFixture(t, prov, wantsCPU(sized("app", 2), 5), capVM("newvm"))
	reconcileApp(t, r, 1)
	withdrawResize(t, r, "app", 2)
	reconcileApp(t, r, 1)
	require.Equal(t, k8s.ReasonResizeWithdrawn, reconfiguringCondition(getVM(t, r, "app")).Reason)

	withdrawResize(t, r, "app", 4)
	var atCall string
	prov.onReconfigure = func() {
		atCall = reconfiguringCondition(getVM(t, r, "app")).Reason
		prov.describeResp.VCPUs = 4
	}
	reconcileApp(t, r, 1)
	assert.Equal(t, k8s.ReasonResizeReserved, atCall)
	assert.Equal(t, k8s.ReasonReconcileSuccess, reconfiguringCondition(getVM(t, r, "app")).Reason)
	require.NotNil(t, reservationOf(t, r, "app"))
	reconcileApp(t, r, 1)
	assert.Nil(t, reservationOf(t, r, "app"))
	assert.Equal(t, int32(4), *getVM(t, r, "app").Status.CurrentResources.CPU)
}

// TestRetireWithdrawnRefusal_OnlyRefusalsWithoutReservation: only a refusal
// recorded before anything was reserved or sent is retired; an unresolved
// outcome, any Reconfiguring=True, a success, a held reservation or a task is
// left exactly as it is.
func TestRetireWithdrawnRefusal_OnlyRefusalsWithoutReservation(t *testing.T) {
	r := &VirtualMachineReconciler{}
	for _, tc := range []struct {
		status  metav1.ConditionStatus
		reason  string
		retired bool
	}{
		{metav1.ConditionFalse, k8s.ReasonInsufficientHostCapacity, true},
		{metav1.ConditionFalse, k8s.ReasonPlacementError, true},
		{metav1.ConditionFalse, k8s.ReasonShrinkPendingPowerOff, true},
		{metav1.ConditionFalse, k8s.ReasonInheritedAdmissionOverCapacity, true},
		{metav1.ConditionFalse, k8s.ReasonValidationError, true},
		{metav1.ConditionFalse, k8s.ReasonProviderError, false},
		{metav1.ConditionFalse, k8s.ReasonResizePendingPowerOff, false},
		{metav1.ConditionFalse, k8s.ReasonProviderLacksHonestReconfigure, false},
		{metav1.ConditionFalse, k8s.ReasonResizeConfirmAsync, false},
		{metav1.ConditionFalse, k8s.ReasonReconcileSuccess, false},
		{metav1.ConditionFalse, syntheticUnknownReason, false},
		{metav1.ConditionTrue, k8s.ReasonRestartRequired, false},
		{metav1.ConditionTrue, k8s.ReasonResizeReserved, false},
		{metav1.ConditionTrue, k8s.ReasonInsufficientHostCapacity, false},
	} {
		vm := sized("app", 2)
		vm.Generation = 3
		k8s.SetReconfiguringCondition(&vm.Status.Conditions, tc.status, tc.reason, "test", 2)
		r.retireWithdrawnRefusal(context.Background(), vm)
		c := reconfiguringCondition(vm)
		if tc.retired {
			assert.Equal(t, k8s.ReasonResizeWithdrawn, c.Reason, "%s", tc.reason)
			assert.Equal(t, int64(3), c.ObservedGeneration)
			continue
		}
		assert.Equal(t, tc.reason, c.Reason, "%s/%s is left alone", tc.status, tc.reason)

	}
	held := reservedSteadyVM(metav1.ConditionFalse, k8s.ReasonInsufficientHostCapacity)
	r.retireWithdrawnRefusal(context.Background(), held)
	assert.Equal(t, k8s.ReasonInsufficientHostCapacity, reconfiguringCondition(held).Reason, "a held reservation is #468's case")

	task := sized("app", 2)
	task.Status.ReconfigureTaskRef = "task-1"
	k8s.SetReconfiguringCondition(&task.Status.Conditions, metav1.ConditionFalse, k8s.ReasonInsufficientHostCapacity, "test", 1)
	r.retireWithdrawnRefusal(context.Background(), task)
	assert.Equal(t, k8s.ReasonInsufficientHostCapacity, reconfiguringCondition(task).Reason, "a task is outstanding")
}
