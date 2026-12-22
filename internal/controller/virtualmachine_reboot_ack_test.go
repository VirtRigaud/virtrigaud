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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/k8s"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
)

// errStatusPatchForTest is the injected failure of the status restore.
var errStatusPatchForTest = errors.New("injected status patch failure")

// errMetaPatchForTest is the injected failure of an annotation write.
var errMetaPatchForTest = errors.New("injected metadata patch failure")

// rebootAckFakeVM is a bound, On VM with a reboot request at, on a fake
// client built with funcs; the reconciler sends to the returned provider.
func rebootAckFakeVM(t *testing.T, at metav1.Time, funcs interceptor.Funcs,
	edit func(*infravirtrigaudiov1beta1.VirtualMachine)) (*VirtualMachineReconciler, *rebootTestProvider, client.Client,
	*infravirtrigaudiov1beta1.VirtualMachine) {
	t.Helper()
	s := coverageTestScheme(t)
	prov, class := providerAndClass("default")
	vm := baseVM("default")
	vm.Finalizers = []string{infravirtrigaudiov1beta1.VirtualMachineFinalizer}
	vm.Status.ID = "vm-100"
	vm.Status.BoundProvider = &infravirtrigaudiov1beta1.BoundProviderRef{Namespace: "default", Name: prov.Name}
	cpu, mem := int32(4), int64(8192)
	vm.Status.CurrentResources = &infravirtrigaudiov1beta1.VirtualMachineResources{CPU: &cpu, MemoryMiB: &mem}
	vm.Spec.RebootRequestedAt = &at
	if edit != nil {
		edit(vm)
	}
	fc := fake.NewClientBuilder().WithScheme(s).WithObjects(prov, class, vm).
		WithIndex(&infravirtrigaudiov1beta1.VirtualMachine{}, placementProviderIndex, placementProviderIndexValue).
		WithIndex(&infravirtrigaudiov1beta1.VirtualMachine{}, placementHostIndex, placementHostIndexValue).
		WithStatusSubresource(&infravirtrigaudiov1beta1.VirtualMachine{}).
		WithInterceptorFuncs(funcs).Build()
	rp := &rebootTestProvider{describe: contracts.DescribeResponse{Exists: true, PowerState: string(contracts.PowerStateOn)}}
	r := &VirtualMachineReconciler{Client: fc, Scheme: s, RemoteResolver: &stubResolver{provider: rp}}
	stored := &infravirtrigaudiov1beta1.VirtualMachine{}
	require.NoError(t, fc.Get(context.Background(), client.ObjectKeyFromObject(vm), stored))
	return r, rp, fc, stored
}

// dropRebootStatusFake rewrites vm's stored status without its reboot
// record, as a manager that does not know those fields does.
func dropRebootStatusFake(t *testing.T, c client.Client, vm *infravirtrigaudiov1beta1.VirtualMachine) *infravirtrigaudiov1beta1.VirtualMachine {
	t.Helper()
	ctx := context.Background()
	got := &infravirtrigaudiov1beta1.VirtualMachine{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(vm), got))
	got.Status.LastRebootRequestedAt, got.Status.RebootInProgress, got.Status.LastTaskRef = nil, nil, ""
	require.NoError(t, c.Status().Update(ctx, got))
	return got
}

// isVMMetaPatch reports whether obj, patched, is a VirtualMachine (a
// metadata patch of the main resource: the reboot record annotation).
func isVMMetaPatch(obj client.Object) bool {
	_, ok := obj.(*infravirtrigaudiov1beta1.VirtualMachine)
	return ok
}

// TestReconcileVM_RebootAckRestoreFailsClosed: the status lost its record of
// the request last acted on and only the annotation has it. When the status
// cannot be restored from the annotation, the reconcile stops with an error
// and no reboot is sent.
func TestReconcileVM_RebootAckRestoreFailsClosed(t *testing.T) {
	at := metav1.NewTime(time.Now().Add(2 * time.Second).Truncate(time.Second))
	r, rp, _, stored := rebootAckFakeVM(t, at, interceptor.Funcs{SubResourcePatch: func(context.Context, client.Client, string,
		client.Object, client.Patch, ...client.SubResourcePatchOption) error {
		return errStatusPatchForTest
	}}, func(vm *infravirtrigaudiov1beta1.VirtualMachine) {
		vm.Annotations = map[string]string{
			infravirtrigaudiov1beta1.VirtualMachineLastRebootRequestedAtAnnotation: infravirtrigaudiov1beta1.FormatLastRebootRequestedAt(at),
		}
	})
	_, err := r.reconcileVM(context.Background(), stored)
	require.ErrorIs(t, err, errStatusPatchForTest)
	assert.Zero(t, rp.count(contracts.PowerOpReboot), "no reboot while the record cannot be restored")
	assert.Nil(t, stored.Status.LastRebootRequestedAt, "the in-memory status is left as stored")
}

// TestReconcileVM_RebootNotSentWhenTheIntentCannotBeRecorded: the
// annotation write that must precede the reboot fails. Nothing is sent, and
// the record is cleared so the request is decided again (not resolved as
// RebootOutcomeUnknown for a reboot never sent); once the write succeeds the
// reboot is sent once.
func TestReconcileVM_RebootNotSentWhenTheIntentCannotBeRecorded(t *testing.T) {
	at := metav1.NewTime(time.Now().Add(2 * time.Second).Truncate(time.Second))
	var failPatches atomic.Bool
	failPatches.Store(true)
	r, rp, _, stored := rebootAckFakeVM(t, at, interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch,
		obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
		if isVMMetaPatch(obj) && failPatches.Load() {
			return errMetaPatchForTest
		}
		return c.Patch(ctx, obj, patch, opts...)
	}}, nil)

	got := reconcileOnce(t, r, stored)
	assert.Zero(t, rp.count(contracts.PowerOpReboot), "nothing is sent without the annotation")
	assert.Nil(t, got.Status.RebootInProgress, "the unsent record is cleared")
	assert.Nil(t, got.Status.LastRebootRequestedAt)
	assert.Equal(t, k8s.ReasonRebootWaiting, rebootReason(got))
	assert.NotContains(t, got.Annotations, infravirtrigaudiov1beta1.VirtualMachineLastRebootRequestedAtAnnotation)

	failPatches.Store(false)
	got = reconcileOnce(t, r, got)
	got = reconcileOnce(t, r, got)
	assert.Equal(t, 1, rp.count(contracts.PowerOpReboot))
	assert.True(t, recordedAt(got, at))
	assert.Equal(t, infravirtrigaudiov1beta1.FormatLastRebootRequestedAt(at),
		got.Annotations[infravirtrigaudiov1beta1.VirtualMachineLastRebootRequestedAtAnnotation])
}

// TestReconcileVM_RebootNotReplayedAfterACrashBetweenTheWrites: the manager
// stops after the status write that records the reboot as done and before
// any later annotation write (every annotation write after it fails), and
// an older manager then drops the status record. The request is not acted
// on again: the annotation was written before the reboot was sent.
func TestReconcileVM_RebootNotReplayedAfterACrashBetweenTheWrites(t *testing.T) {
	at := metav1.NewTime(time.Now().Add(2 * time.Second).Truncate(time.Second))
	var acked atomic.Bool
	r, rp, fc, stored := rebootAckFakeVM(t, at, interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object,
			opts ...client.SubResourceUpdateOption) error {
			if err := c.SubResource(sub).Update(ctx, obj, opts...); err != nil {
				return err
			}
			if v, ok := obj.(*infravirtrigaudiov1beta1.VirtualMachine); ok && v.Status.LastRebootRequestedAt != nil {
				acked.Store(true)
			}
			return nil
		},
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if isVMMetaPatch(obj) && acked.Load() {
				return errMetaPatchForTest
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	}, nil)

	got := reconcileOnce(t, r, stored)
	require.Equal(t, 1, rp.count(contracts.PowerOpReboot))
	require.True(t, recordedAt(got, at))

	got = dropRebootStatusFake(t, fc, got)
	for range 3 {
		got = reconcileOnce(t, r, got)
	}
	assert.Equal(t, 1, rp.count(contracts.PowerOpReboot), "the request is not replayed")
	assert.True(t, recordedAt(got, at), "the record is restored from the annotation")
}

// TestReconcileVM_InFlightRebootNotResentAfterItsStatusWasDropped: a reboot
// was sent and its task still runs when an older manager drops the status
// record (status.rebootInProgress with it). The reboot is not sent again: the
// request is restored from the annotation and, since the surviving condition
// shows it in progress, recorded as RebootOutcomeUnknown.
func TestReconcileVM_InFlightRebootNotResentAfterItsStatusWasDropped(t *testing.T) {
	at := metav1.NewTime(time.Now().Add(2 * time.Second).Truncate(time.Second))
	r, rp, fc, stored := rebootAckFakeVM(t, at, interceptor.Funcs{}, nil)
	rp.set(func(p *rebootTestProvider) { p.powerTask = "task-reboot-1" })

	got := reconcileOnce(t, r, stored)
	require.Equal(t, 1, rp.count(contracts.PowerOpReboot))
	require.NotNil(t, got.Status.RebootInProgress)
	require.Equal(t, k8s.ReasonRebootInProgress, rebootReason(got))

	got = dropRebootStatusFake(t, fc, got)
	for range 3 {
		got = reconcileOnce(t, r, got)
	}
	assert.Equal(t, 1, rp.count(contracts.PowerOpReboot), "the in-flight reboot is not sent again")
	assert.True(t, recordedAt(got, at))
	assert.Equal(t, k8s.ReasonRebootOutcomeUnknown, rebootReason(got))
}

// TestVMUpdateNeedsReconcile_IgnoresTheRebootRecordAnnotation: on a VM being
// deleted, a change of only the reboot record annotation (the operator's own
// bookkeeping) does not trigger a reconcile; any other annotation does.
func TestVMUpdateNeedsReconcile_IgnoresTheRebootRecordAnnotation(t *testing.T) {
	now := metav1.Now()
	oldVM := baseVM("default")
	oldVM.DeletionTimestamp = &now
	oldVM.Annotations = map[string]string{"other": "x"}
	newVM := oldVM.DeepCopy()
	newVM.Annotations[infravirtrigaudiov1beta1.VirtualMachineLastRebootRequestedAtAnnotation] = "2026-12-22T00:00:00Z"
	assert.False(t, vmUpdateNeedsReconcile(oldVM, newVM))
	newVM.Annotations["other"] = "y"
	assert.True(t, vmUpdateNeedsReconcile(oldVM, newVM))

	// On a live VM, annotation changes (this one's removal by a
	// replace-style write included) never trigger a reconcile: the
	// annotation is written again on the VM's next reconcile, periodic or
	// otherwise (syncRebootAck), and always before a reboot is sent
	// (recordRebootIntent).
	live := baseVM("default")
	live.Annotations = map[string]string{
		infravirtrigaudiov1beta1.VirtualMachineLastRebootRequestedAtAnnotation: "2026-12-22T00:00:00Z",
	}
	removed := live.DeepCopy()
	removed.Annotations = nil
	assert.False(t, vmUpdateNeedsReconcile(live, removed))
}
