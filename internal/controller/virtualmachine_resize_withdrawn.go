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
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/log"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/k8s"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
)

// This file handles a clustered resize its owner withdrew: the spec asks for
// exactly the size recorded in status.currentResources again.
//
// With a durable resize reservation still stored (status.placement.
// resizeReservation), a Reconfigure sent under it may have been sent and its
// outcome never recorded: the Reconfiguring condition records only the latest
// outcome, so a later refusal (ValidationError, InsufficientHostCapacity,
// InheritedAdmissionOverCapacity) or a restart (ResizeReserved) can hide it.
// Neither a timer nor a Describe at the recorded size proves that nothing can
// still apply. The reservation is released only on the same positive evidence
// as every other one (settleResizeReservation): a Reconfigure the provider
// answered synchronously and honestly AFTER the reservation was written, then
// a Describe that reports the vCPUs and memory maximum the VM holds (which
// raise the recorded size first). So a withdrawn reservation gets a
// confirming Reconfigure at the recorded size (withdrawnReservationRecheck):
//
//   - it asks for nothing beyond the recorded size, which counts on its own,
//     so it is sent under the reservation without a new capacity admission,
//     and needs no inherited-admission revalidation (it does not act on the
//     reservation's growth); it carries the CPU and memory only, never a disk
//     size;
//   - it is sent only when this pass's Describe reported the VM's vCPUs and
//     memory maximum, after they raised the recorded size to what the VM
//     holds (syncRecordedCPU, syncRecordedMemoryOfHeldResize): an earlier
//     growth that was applied then turns the withdrawal into a shrink, which a
//     running VM defers (ShrinkPendingPowerOff), the reservation kept;
//   - the libvirt provider never unplugs a clustered VM's vCPUs live: a
//     confirmation that arrives after an earlier grow it waited for is
//     persisted only and answered RestartRequired, which keeps the
//     reservation;
//   - the libvirt provider's Reconfigure is synchronous and declarative, and
//     runs one at a time per domain: once the confirmation returns, an
//     earlier call the provider accepted has ended and the domain is at the
//     recorded size (or the call failed, and the reservation stays);
//   - an asynchronous answer (a task) proves nothing about an earlier
//     operation the provider may still complete: the task is followed to its
//     end and the reservation is kept (ReasonResizeConfirmAsync);
//   - a Provider that requires operation identity is not offered this
//     recovery: its reservation is kept as before.
//
// Without a reservation (#473), a refusal recorded before anything was
// reserved or sent is stale once the resize is withdrawn: it is replaced by
// Reconfiguring=False/ResizeWithdrawn (retireWithdrawnRefusal), without a
// provider call, a reservation or a capacity assumption.

// withdrawnReservationRecheck reports whether a confirming Reconfigure at the
// recorded size is due for vm (due), or how long to wait before it is (wait >
// 0). The caller has established that vm is routed, needs no reconfigure (its
// spec asks for its recorded size) and that pendingReconfigureRecheck has
// nothing due or waiting. It is due only while vm holds a resize reservation
// with no reconfigure task outstanding and an outcome that does not settle it
// (resizeSettledCondition), its Provider does not require operation identity,
// no earlier confirmation was answered asynchronously, and desc (this pass's
// Describe) reported the VM's vCPUs and memory maximum; it waits for the VM's
// failed-Reconfigure backoff, if any.
func (r *VirtualMachineReconciler) withdrawnReservationRecheck(
	vm *infravirtrigaudiov1beta1.VirtualMachine,
	providerCR *infravirtrigaudiov1beta1.Provider,
	desc contracts.DescribeResponse,
) (due bool, wait time.Duration) {
	if !holdsReservationWithoutTask(vm) || identityRequired(providerCR) {
		return false, 0
	}
	if desc.VCPUs <= 0 || desc.MaxMemoryMiB <= 0 {
		// Without the VM's size, an earlier growth that was applied cannot be
		// ruled out: a confirmation could lower it. Kept until a Describe
		// reports it.
		return false, 0
	}
	cond := meta.FindStatusCondition(vm.Status.Conditions, k8s.ConditionReconfiguring)
	if resizeSettledCondition(cond) || (cond != nil && cond.Reason == k8s.ReasonResizeConfirmAsync) {
		// Settled: settleResizeReservation releases it. Answered by a task:
		// kept, never re-sent by itself.
		return false, 0
	}
	if w := r.reconfigureRetry.remaining(vmSchedulingUID(vm), r.now()); w > 0 {
		return false, w
	}
	return true, 0
}

// holdsReservationWithoutTask reports whether vm stores a resize reservation
// and records no reconfigure task.
func holdsReservationWithoutTask(vm *infravirtrigaudiov1beta1.VirtualMachine) bool {
	pl := vm.Status.Placement
	return pl != nil && pl.ResizeReservation != nil && vm.Status.ReconfigureTaskRef == ""
}

// confirmsWithdrawnResize reports whether a Reconfigure about to be sent for
// vm is the confirmation of a withdrawn resize: vm holds a resize reservation
// and its spec asks for its recorded size.
func (r *VirtualMachineReconciler) confirmsWithdrawnResize(
	vm *infravirtrigaudiov1beta1.VirtualMachine,
	vmClass *infravirtrigaudiov1beta1.VMClass,
) bool {
	if !holdsReservationWithoutTask(vm) {
		return false
	}
	needs, err := r.needsReconfigure(vm, vmClass)
	return err == nil && !needs && r.getCurrentCPU(vm) > 0 && r.getCurrentMemoryMiB(vm) > 0
}

// resizeConfirmAsyncRunningMessage and resizeConfirmAsyncEndedMessage are the
// messages of Reconfiguring/ResizeConfirmAsync while the task runs and once it
// has ended.
const (
	resizeConfirmAsyncRunningMessage = "the resize was withdrawn while its reservation was held, and the provider answered the " +
		"confirming Reconfigure at the recorded size with a task; the reservation is kept while the task runs"
	resizeConfirmAsyncEndedMessage = "the resize was withdrawn while its reservation was held, and the provider confirmed the " +
		"recorded size only asynchronously (with a task), which does not prove that no earlier Reconfigure can still apply; " +
		"the reservation is kept and still counts until a later resize the provider confirms, or the VM's deletion"
)

// confirmAsyncPending reports whether vm's Reconfiguring condition records a
// withdrawn resize's confirmation the provider answered with a task.
func confirmAsyncPending(vm *infravirtrigaudiov1beta1.VirtualMachine) bool {
	c := meta.FindStatusCondition(vm.Status.Conditions, k8s.ConditionReconfiguring)
	return c != nil && c.Reason == k8s.ReasonResizeConfirmAsync
}

// setConfirmAsync records Reconfiguring=status/ResizeConfirmAsync on vm.
func setConfirmAsync(vm *infravirtrigaudiov1beta1.VirtualMachine, status metav1.ConditionStatus) {
	msg := resizeConfirmAsyncRunningMessage
	if status == metav1.ConditionFalse {
		msg = resizeConfirmAsyncEndedMessage
	}
	meta.SetStatusCondition(&vm.Status.Conditions, metav1.Condition{
		Type:               k8s.ConditionReconfiguring,
		Status:             status,
		Reason:             k8s.ReasonResizeConfirmAsync,
		Message:            msg,
		ObservedGeneration: vm.Generation,
	})
}

// withdrawnRefusalReason reports whether reason is a Reconfiguring=False
// refusal recorded before anything was reserved or sent for the resize it
// refused: the resize gate's refusals and an invalid request.
func withdrawnRefusalReason(reason string) bool {
	switch reason {
	case k8s.ReasonInsufficientHostCapacity, k8s.ReasonPlacementError, k8s.ReasonShrinkPendingPowerOff,
		k8s.ReasonInheritedAdmissionOverCapacity, k8s.ReasonValidationError:
		return true
	}
	return false
}

// retireWithdrawnRefusal replaces a stale resize refusal on a clustered VM
// whose resize was withdrawn (#473) with Reconfiguring=False/ResizeWithdrawn.
// The caller has established that vm is routed, needs no reconfigure and has
// none due or waiting. It acts only when no resize reservation is stored, no
// reconfigure task is outstanding, a size is recorded, and the condition is
// False with a refusal reason (withdrawnRefusalReason) or the capability hold
// of a resize that was never sent (heldResizeNeverSent): nothing was sent for
// the withdrawn resize, so nothing is retried. Any other condition — an unresolved outcome
// (ProviderError, ResizePendingPowerOff, RestartRequired,
// any other ProviderLacksHonestReconfigure, ResizeReserved, ResizeConfirmAsync), any
// Reconfiguring=True, a success — is left exactly as it is. No provider call,
// reservation or capacity assumption is made; the change is persisted with
// the reconcile's status write.
func (r *VirtualMachineReconciler) retireWithdrawnRefusal(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine) {
	if pl := vm.Status.Placement; (pl != nil && pl.ResizeReservation != nil) || vm.Status.ReconfigureTaskRef != "" {
		return
	}
	cpu, mem := r.getCurrentCPU(vm), r.getCurrentMemoryMiB(vm)
	if cpu <= 0 || mem <= 0 {
		return
	}
	cond := meta.FindStatusCondition(vm.Status.Conditions, k8s.ConditionReconfiguring)
	if cond == nil || cond.Status != metav1.ConditionFalse ||
		(!withdrawnRefusalReason(cond.Reason) && !heldResizeNeverSent(cond)) {
		return
	}
	prev := cond.Reason
	meta.SetStatusCondition(&vm.Status.Conditions, metav1.Condition{
		Type:   k8s.ConditionReconfiguring,
		Status: metav1.ConditionFalse,
		Reason: k8s.ReasonResizeWithdrawn,
		Message: fmt.Sprintf("the resize was withdrawn: the spec asks for the recorded %d vCPU and %d MiB again, and nothing was "+
			"sent for it, so nothing is retried (the earlier refusal was %s)", cpu, mem, prev),
		ObservedGeneration: vm.Generation,
	})
	r.unschedulable.reset(vmSchedulingUID(vm))
	log.FromContext(ctx).Info("Retired the refusal of a withdrawn resize", "previousReason", prev)
}

// recordedMemoryCeiling returns a copy of vm's recorded memory ceiling
// (status.placement.memoryCeilingMiB), nil when none is recorded.
func recordedMemoryCeiling(vm *infravirtrigaudiov1beta1.VirtualMachine) *int64 {
	pl := vm.Status.Placement
	if pl == nil || pl.MemoryCeilingMiB == nil {
		return nil
	}
	v := *pl.MemoryCeilingMiB
	return &v
}

// syncRecordedMemoryOfHeldResize raises the recorded memory
// (status.currentResources.memoryMiB) of a bound clustered VM that holds a
// resize reservation whose outcome is not settled, with no reconfigure task,
// to the memory maximum its provider reports (desc.MaxMemoryMiB, bounded)
// when that exceeds both its recorded memory and the memory ceiling recorded
// before this pass (prevCeiling; nil: none recorded, and nothing is raised). That is a memory growth
// a Reconfigure sent under the reservation applied, whose outcome was never
// recorded. syncMemoryCeiling already counts it through the ceiling; raising
// the recorded memory too makes a withdrawn resize a shrink, which a running
// VM defers until it is powered off (ShrinkPendingPowerOff) with the
// reservation kept, instead of a confirmation that would set the memory of
// the VM's definition below what it holds — exactly as syncRecordedCPU does
// for vCPUs. A hot-add VM whose reported maximum is within its recorded
// ceiling is left alone. It never lowers anything.
func (r *VirtualMachineReconciler) syncRecordedMemoryOfHeldResize(
	ctx context.Context,
	vm *infravirtrigaudiov1beta1.VirtualMachine,
	ref contracts.VMRef,
	prevCeiling *int64,
	desc contracts.DescribeResponse,
) {
	pl, cur := vm.Status.Placement, vm.Status.CurrentResources
	if !ref.Routed() || pl == nil || pl.Host == "" || cur == nil || cur.MemoryMiB == nil || !holdsReservationWithoutTask(vm) ||
		resizeSettledCondition(meta.FindStatusCondition(vm.Status.Conditions, k8s.ConditionReconfiguring)) {
		return
	}
	maxMem := clampReportedMemoryMiB(desc.MaxMemoryMiB)
	if prevCeiling == nil || maxMem <= *cur.MemoryMiB || maxMem <= *prevCeiling {
		// No ceiling recorded before this pass (a VM placed before the field
		// existed): syncMemoryCeiling records it from this Describe, which
		// already counts the memory, and a hot-add VM's headroom must not be
		// taken for a growth.
		return
	}
	log.FromContext(ctx).Info("Raised the recorded memory of a VM holding a resize reservation to the memory maximum its provider reports",
		"from", *cur.MemoryMiB, "to", maxMem)
	cur.MemoryMiB = &maxMem
}
