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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/k8s"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
)

// These tests cover the conditions of a clustered VM whose resize is held,
// and of one whose held resize was withdrawn: its Ready and Provisioning
// conditions follow the VM, whatever its resize waits for.

const stalePowerOffMessage = "PowerOff attempt 6 is in flight (Accepted)"

// withStalePowerOperation puts on vm the conditions a power operation left
// while it was in flight.
func withStalePowerOperation(vm *infravirtrigaudiov1beta1.VirtualMachine) *infravirtrigaudiov1beta1.VirtualMachine {
	k8s.SetReadyCondition(&vm.Status.Conditions, metav1.ConditionFalse, k8s.ReasonPowerStateUnconfirmed, "stale", vm.Generation)
	k8s.SetProvisioningCondition(&vm.Status.Conditions, metav1.ConditionTrue, k8s.ReasonOperationInProgress, stalePowerOffMessage, vm.Generation)
	return vm
}

// storeStalePowerOperation is withStalePowerOperation on the stored VM.
func storeStalePowerOperation(t *testing.T, r *VirtualMachineReconciler) {
	t.Helper()
	require.NoError(t, r.Status().Update(context.Background(), withStalePowerOperation(getVM(t, r, "app"))))
}

// assertPowerConditionsFresh requires that vm shows it is ready and that no
// operation is in flight.
func assertPowerConditionsFresh(t *testing.T, vm *infravirtrigaudiov1beta1.VirtualMachine) {
	t.Helper()
	ready := meta.FindStatusCondition(vm.Status.Conditions, k8s.ConditionReady)
	require.NotNil(t, ready)
	assert.Equal(t, metav1.ConditionTrue, ready.Status, "Ready: %s", ready.Message)
	prov := meta.FindStatusCondition(vm.Status.Conditions, k8s.ConditionProvisioning)
	require.NotNil(t, prov)
	assert.Equal(t, metav1.ConditionFalse, prov.Status, "Provisioning: %s", prov.Message)
	assert.NotContains(t, prov.Message, "in flight")
}

// setHonestReconfigure sets whether the stored Provider reports the honest
// Reconfigure result.
func setHonestReconfigure(t *testing.T, r *VirtualMachineReconciler, honest bool) {
	t.Helper()
	p := &infravirtrigaudiov1beta1.Provider{}
	require.NoError(t, r.Get(context.Background(), client.ObjectKey{Namespace: capNS, Name: "prov-cluster"}, p))
	p.Status.ReportedCapabilities = &infravirtrigaudiov1beta1.ReportedCapabilities{SupportsHonestReconfigure: honest}
	require.NoError(t, r.Update(context.Background(), p))
}

// TestHeldResize_WithdrawnRefreshesTheConditions: a resize the Provider does
// not support is asked for and withdrawn, with nothing ever sent for it. A
// power operation then ends: the VM's conditions must say so, and the held
// resize must be over.
func TestHeldResize_WithdrawnRefreshesTheConditions(t *testing.T) {
	prov := reportingProvider(2, 4096)
	r := resizeFixture(t, prov, wantsCPU(sized("app", 2), 4))
	setHonestReconfigure(t, r, false)
	reconcileApp(t, r, 1)
	require.Equal(t, k8s.ReasonProviderLacksHonestReconfigure, reconfiguringCondition(getVM(t, r, "app")).Reason)

	withdrawResize(t, r, "app", 2)
	storeStalePowerOperation(t, r)
	reconcileApp(t, r, 1)
	got := getVM(t, r, "app")
	assertPowerConditionsFresh(t, got)
	assert.Equal(t, k8s.ReasonResizeWithdrawn, reconfiguringCondition(got).Reason)
	assert.Nil(t, got.Status.LastReconfigureTime)

	// Nor is anything sent once the Provider does report the capability.
	setHonestReconfigure(t, r, true)
	reconcileApp(t, r, 2)
	assert.Empty(t, prov.reconfigureRefs)
}

// TestHeldResize_RefreshesTheConditionsWhileHeld: the resize is still asked
// for. Whatever holds it, the VM's other conditions follow the VM.
func TestHeldResize_RefreshesTheConditionsWhileHeld(t *testing.T) {
	for name, tc := range map[string]struct {
		cpu    int32
		honest bool
		off    bool
		reason string
	}{
		"not supported":                   {4, false, false, k8s.ReasonProviderLacksHonestReconfigure},
		"not supported, shrink while off": {1, false, true, k8s.ReasonProviderLacksHonestReconfigure},
		"no room on the host":             {6, true, false, k8s.ReasonInsufficientHostCapacity},
		"shrink of a running VM":          {1, true, false, k8s.ReasonShrinkPendingPowerOff},
		"invalid size":                    {maxVMClassCPU + 1, true, false, k8s.ReasonValidationError},
	} {
		t.Run(name, func(t *testing.T) {
			prov := reportingProvider(2, 4096)
			vm := withStalePowerOperation(wantsCPU(sized("app", 2), tc.cpu))
			if tc.off {
				vm.Spec.PowerState = infravirtrigaudiov1beta1.PowerStateOff
				prov.describeResp.PowerState = string(contracts.PowerStateOff)
			}
			r := resizeFixture(t, prov, vm)
			setHonestReconfigure(t, r, tc.honest)
			reconcileApp(t, r, 1)
			got := getVM(t, r, "app")
			require.Equal(t, tc.reason, reconfiguringCondition(got).Reason)
			assertPowerConditionsFresh(t, got)
			assert.Empty(t, prov.reconfigureRefs)
			assert.Equal(t, int32(2), *got.Status.CurrentResources.CPU, "the VM keeps its size")
		})
	}
}

// TestHeldResize_UnresolvedOutcomeIsKept: a Reconfigure that may have changed
// the VM is not forgotten because its Provider stops reporting the capability
// and the resize is withdrawn meanwhile. The conditions follow the VM, and the
// Reconfigure is sent again once the Provider reports the capability.
func TestHeldResize_UnresolvedOutcomeIsKept(t *testing.T) {
	for name, tc := range map[string]struct {
		status  metav1.ConditionStatus
		reason  string
		reserve bool
	}{
		"failed":                       {metav1.ConditionFalse, k8s.ReasonProviderError, false},
		"answered without the marker":  {metav1.ConditionFalse, k8s.ReasonProviderLacksHonestReconfigure, false},
		"pending a restart":            {metav1.ConditionTrue, k8s.ReasonRestartRequired, false},
		"reserved, outcome not stored": {metav1.ConditionTrue, k8s.ReasonResizeReserved, true},
	} {
		t.Run(name, func(t *testing.T) {
			prov := reportingProvider(2, 4096)
			vm := reservedSteadyVM(tc.status, tc.reason)
			if !tc.reserve {
				vm.Status.Placement.ResizeReservation = nil
			}
			r := resizeFixture(t, prov, withStalePowerOperation(vm))
			setHonestReconfigure(t, r, false)
			reconcileApp(t, r, 3)
			got := getVM(t, r, "app")
			assert.Empty(t, prov.reconfigureRefs, "nothing is sent without the capability")
			assert.Equal(t, k8s.ReasonProviderLacksHonestReconfigure, reconfiguringCondition(got).Reason, "still unresolved")
			assert.Equal(t, tc.reserve, got.Status.Placement.ResizeReservation != nil, "the reservation is as it was")
			assertPowerConditionsFresh(t, got)

			setHonestReconfigure(t, r, true)
			reconcileApp(t, r, 1)
			require.Len(t, prov.reconfigureRefs, 1, "the recorded size is sent to settle the earlier outcome")
			assert.Equal(t, k8s.ReasonReconcileSuccess, reconfiguringCondition(getVM(t, r, "app")).Reason)
		})
	}
}

// TestHeldResize_SentOnceTheCapabilityIsReported: a held resize that is still
// asked for is sent at once when the Provider reports the capability.
func TestHeldResize_SentOnceTheCapabilityIsReported(t *testing.T) {
	prov := reportingProvider(2, 4096)
	r := resizeFixture(t, prov, wantsCPU(sized("app", 2), 4))
	setHonestReconfigure(t, r, false)
	reconcileApp(t, r, 2)
	require.Empty(t, prov.reconfigureRefs)
	setHonestReconfigure(t, r, true)
	reconcileApp(t, r, 1)
	require.Len(t, prov.reconfigureReqs, 1)
	assert.Equal(t, int32(4), prov.reconfigureReqs[0].Class.CPU)
}

// TestHeldResize_Advice: only a Provider whose newer image can resize a VM is
// said to need an upgrade.
func TestHeldResize_Advice(t *testing.T) {
	p := clusteredProviderCR("prov-cluster", capNS)
	assert.Contains(t, resizeHeldMessage(p), "Upgrade the provider image")
	p.Spec.Type = infravirtrigaudiov1beta1.ProviderTypeCloudHypervisor
	msg := resizeHeldMessage(p)
	assert.NotContains(t, msg, "pgrade")
	assert.NotContains(t, msg, "older")
	assert.Contains(t, msg, "does not support resizing")
}

// TestHeldResize_ShrinkDoesNotKeepTheVMOff: a VM that is off is asked for a
// smaller size and to be powered on. Its Provider does not support the
// resize, so nothing is sent for it, and the VM is powered on at the size it
// has.
func TestHeldResize_ShrinkDoesNotKeepTheVMOff(t *testing.T) {
	prov := reportingProvider(2, 4096)
	prov.describeResp.PowerState = string(contracts.PowerStateOff)
	r := resizeFixture(t, prov, wantsCPU(sized("app", 2), 1))
	setHonestReconfigure(t, r, false)
	reconcileApp(t, r, 1)
	require.Len(t, prov.powerRefs, 1, "the VM is powered on as its spec asks")
	assert.Empty(t, prov.reconfigureRefs)
	got := getVM(t, r, "app")
	assert.Equal(t, k8s.ReasonProviderLacksHonestReconfigure, reconfiguringCondition(got).Reason, "the resize is still shown as held")
	assert.Equal(t, int32(2), *got.Status.CurrentResources.CPU, "the VM keeps its size")

	// Once it runs, it is ready, the resize is still held, and it is not
	// powered on again.
	prov.describeResp.PowerState = string(contracts.PowerStateOn)
	reconcileApp(t, r, 2)
	got = getVM(t, r, "app")
	assertPowerConditionsFresh(t, got)
	assert.Equal(t, k8s.ReasonProviderLacksHonestReconfigure, reconfiguringCondition(got).Reason)
	assert.Len(t, prov.powerRefs, 1)
	assert.Empty(t, prov.reconfigureRefs)
}

// TestHeldResize_UnresolvedShrinkIsNotPoweredOn: a Reconfigure that may have
// changed the VM comes before a power-on, also while its Provider does not
// report the capability.
func TestHeldResize_UnresolvedShrinkIsNotPoweredOn(t *testing.T) {
	prov := reportingProvider(2, 4096)
	prov.describeResp.PowerState = string(contracts.PowerStateOff)
	vm := wantsCPU(sized("app", 2), 1)
	k8s.SetReconfiguringCondition(&vm.Status.Conditions, metav1.ConditionFalse, k8s.ReasonProviderError, "failed", vm.Generation)
	r := resizeFixture(t, prov, vm)
	setHonestReconfigure(t, r, false)
	reconcileApp(t, r, 2)
	assert.Empty(t, prov.powerRefs)
	assert.Empty(t, prov.reconfigureRefs)
}
