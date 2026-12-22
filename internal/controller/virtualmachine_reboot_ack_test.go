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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
)

// errStatusPatchForTest is the injected failure of the status restore.
var errStatusPatchForTest = errors.New("injected status patch failure")

// TestReconcileVM_RebootAckRestoreFailsClosed: the status lost its record of
// the request last acted on and only the annotation has it. When the status
// cannot be restored from the annotation, the reconcile stops with an error
// and no reboot is sent.
func TestReconcileVM_RebootAckRestoreFailsClosed(t *testing.T) {
	ctx := context.Background()
	s := coverageTestScheme(t)
	prov, class := providerAndClass("default")
	vm := baseVM("default")
	vm.Finalizers = []string{infravirtrigaudiov1beta1.VirtualMachineFinalizer}
	vm.Status.ID = "vm-100"
	vm.Status.BoundProvider = &infravirtrigaudiov1beta1.BoundProviderRef{Namespace: "default", Name: prov.Name}
	cpu, mem := int32(4), int64(8192)
	vm.Status.CurrentResources = &infravirtrigaudiov1beta1.VirtualMachineResources{CPU: &cpu, MemoryMiB: &mem}
	at := metav1.NewTime(time.Now().Add(2 * time.Second).Truncate(time.Second))
	vm.Spec.RebootRequestedAt = &at
	vm.Annotations = map[string]string{
		infravirtrigaudiov1beta1.VirtualMachineLastRebootRequestedAtAnnotation: infravirtrigaudiov1beta1.FormatLastRebootRequestedAt(at),
	}

	fc := fake.NewClientBuilder().WithScheme(s).WithObjects(prov, class, vm).
		WithIndex(&infravirtrigaudiov1beta1.VirtualMachine{}, placementProviderIndex, placementProviderIndexValue).
		WithIndex(&infravirtrigaudiov1beta1.VirtualMachine{}, placementHostIndex, placementHostIndexValue).
		WithStatusSubresource(&infravirtrigaudiov1beta1.VirtualMachine{}).
		WithInterceptorFuncs(interceptor.Funcs{SubResourcePatch: func(context.Context, client.Client, string, client.Object,
			client.Patch, ...client.SubResourcePatchOption) error {
			return errStatusPatchForTest
		}}).Build()
	rp := &rebootTestProvider{describe: contracts.DescribeResponse{Exists: true, PowerState: string(contracts.PowerStateOn)}}
	r := &VirtualMachineReconciler{Client: fc, Scheme: s, RemoteResolver: &stubResolver{provider: rp}}

	stored := &infravirtrigaudiov1beta1.VirtualMachine{}
	require.NoError(t, fc.Get(ctx, client.ObjectKeyFromObject(vm), stored))
	_, err := r.reconcileVM(ctx, stored)
	require.ErrorIs(t, err, errStatusPatchForTest)
	assert.Zero(t, rp.count(contracts.PowerOpReboot), "no reboot while the record cannot be restored")
	assert.Nil(t, stored.Status.LastRebootRequestedAt, "the in-memory status is left as stored")
}
