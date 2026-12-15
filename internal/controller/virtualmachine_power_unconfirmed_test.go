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
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/k8s"
)

// While a per-host agent briefly reports a VM's power state Unknown (it
// restarts), the VM keeps its last known power state and phase, with
// Ready=False/PowerStateUnconfirmed; an Unknown that lasts beyond the grace
// is recorded (phase Failed), and a classifiable state ends it.
func TestAgentUnknownPower_KeepsLastKnown(t *testing.T) {
	stub := newIdentityStub()
	r, req := createdIdentityVM(t, stub)
	now := time.Unix(2_000_000, 0)
	r.clock = func() time.Time { return now }
	stub.describeResp.PowerState = "Off"
	reconcileN(t, r, req, 1)
	require.Equal(t, infravirtrigaudiov1beta1.VirtualMachinePhaseStopped, idVM(t, r).Status.Phase)

	stub.describeResp.PowerState = "Unknown"
	res := reconcileN(t, r, req, 1)
	vm := idVM(t, r)
	assert.Equal(t, infravirtrigaudiov1beta1.ObservedPowerStateOff, vm.Status.PowerState, "last known kept")
	assert.Equal(t, infravirtrigaudiov1beta1.VirtualMachinePhaseStopped, vm.Status.Phase, "phase kept")
	assert.Equal(t, k8s.ReasonPowerStateUnconfirmed, readyReason(vm))
	assert.Equal(t, powerUnconfirmedRecheck, res.RequeueAfter)

	now = now.Add(powerUnconfirmedGrace - time.Second)
	reconcileN(t, r, req, 1)
	assert.Equal(t, infravirtrigaudiov1beta1.VirtualMachinePhaseStopped, idVM(t, r).Status.Phase, "within the grace")

	now = now.Add(2 * time.Second)
	reconcileN(t, r, req, 1)
	vm = idVM(t, r)
	assert.Equal(t, infravirtrigaudiov1beta1.ObservedPowerStateUnknown, vm.Status.PowerState, "beyond the grace")
	assert.Equal(t, infravirtrigaudiov1beta1.VirtualMachinePhaseFailed, vm.Status.Phase)
	assert.Equal(t, k8s.ReasonPowerStateUnmanaged, readyReason(vm))

	stub.describeResp.PowerState = "Off"
	reconcileN(t, r, req, 1)
	assert.Equal(t, infravirtrigaudiov1beta1.VirtualMachinePhaseStopped, idVM(t, r).Status.Phase)
	stub.describeResp.PowerState = "Unknown"
	reconcileN(t, r, req, 1)
	assert.Equal(t, k8s.ReasonPowerStateUnconfirmed, readyReason(idVM(t, r)), "a new grace after a classifiable state")
}

// A Provider whose type runs no per-host agent records Unknown at once, as
// before.
func TestUnconfirmedPower_OnlyAgentHosts(t *testing.T) {
	var u unconfirmedPower
	vm := &infravirtrigaudiov1beta1.VirtualMachine{}
	vm.UID = "u"
	vm.Status.PowerState = infravirtrigaudiov1beta1.ObservedPowerStateOn
	now := time.Unix(1, 0)
	assert.False(t, u.keep(vm, false, "Unknown", now))
	assert.True(t, u.keep(vm, true, "Unknown", now))
	assert.False(t, u.keep(vm, true, "On", now))
	vm.Status.PowerState = infravirtrigaudiov1beta1.ObservedPowerStateUnknown
	assert.False(t, u.keep(vm, true, "Unknown", now), "no last known state")
}

// A VM deleted while its power state is unconfirmed leaves no grace record
// behind: the record would otherwise stay for the rest of the leader's term,
// one per such VM.
func TestUnconfirmedPower_ForgottenOnDeletion(t *testing.T) {
	r := &VirtualMachineReconciler{}
	vm := &infravirtrigaudiov1beta1.VirtualMachine{}
	vm.UID = "deleted-while-unknown"
	vm.Status.PowerState = infravirtrigaudiov1beta1.ObservedPowerStateOn
	other := vm.DeepCopy()
	other.UID = "still-here"
	now := time.Unix(1, 0)
	require.True(t, r.unconfirmedPower.keep(vm, true, "Unknown", now))
	require.True(t, r.unconfirmedPower.keep(other, true, "Unknown", now))
	require.Equal(t, 2, r.unconfirmedPower.size())

	_, err := r.handleDeletion(context.Background(), vm)
	require.NoError(t, err)
	assert.Equal(t, 1, r.unconfirmedPower.size(), "only the deleted VM's record goes")
	assert.True(t, r.unconfirmedPower.keep(other, true, "Unknown", now), "the other VM keeps its grace")
}
