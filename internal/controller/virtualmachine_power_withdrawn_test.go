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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
)

// TestPowerIntentWithdrawn: which power attempts the defaulted
// spec.powerState no longer asks for.
func TestPowerIntentWithdrawn(t *testing.T) {
	now := metav1.Now()
	for _, tc := range []struct {
		name     string
		spec     infravirtrigaudiov1beta1.PowerState
		kind     infravirtrigaudiov1beta1.OperationAttemptKind
		refusal  string
		deleting bool
		want     bool
	}{
		{"PowerOff, spec On", infravirtrigaudiov1beta1.PowerStateOn, infravirtrigaudiov1beta1.OperationAttemptKindPowerOff, "", false, true},
		{"PowerOff, spec unset (On)", "", infravirtrigaudiov1beta1.OperationAttemptKindPowerOff, "", false, true},
		{"ShutdownGraceful, spec On", infravirtrigaudiov1beta1.PowerStateOn,
			infravirtrigaudiov1beta1.OperationAttemptKindShutdownGraceful, "", false, true},
		{"PowerOff, spec Off", infravirtrigaudiov1beta1.PowerStateOff, infravirtrigaudiov1beta1.OperationAttemptKindPowerOff, "", false, false},
		{"PowerOff, spec OffGraceful", infravirtrigaudiov1beta1.PowerStateOffGraceful,
			infravirtrigaudiov1beta1.OperationAttemptKindPowerOff, "", false, false},
		{"PowerOff, network refusal", infravirtrigaudiov1beta1.PowerStateOn,
			infravirtrigaudiov1beta1.OperationAttemptKindPowerOff, "refused", false, false},
		{"PowerOn, spec Off", infravirtrigaudiov1beta1.PowerStateOff, infravirtrigaudiov1beta1.OperationAttemptKindPowerOn, "", false, true},
		{"PowerOn, spec On", infravirtrigaudiov1beta1.PowerStateOn, infravirtrigaudiov1beta1.OperationAttemptKindPowerOn, "", false, false},
		{"Reboot, spec Off (a recorded reboot is carried out)", infravirtrigaudiov1beta1.PowerStateOff,
			infravirtrigaudiov1beta1.OperationAttemptKindReboot, "", false, false},
		{"Reboot, spec On", infravirtrigaudiov1beta1.PowerStateOn, infravirtrigaudiov1beta1.OperationAttemptKindReboot, "", false, false},
		{"Create", infravirtrigaudiov1beta1.PowerStateOff, infravirtrigaudiov1beta1.OperationAttemptKindCreate, "", false, false},
		{"PowerOff, being deleted", infravirtrigaudiov1beta1.PowerStateOn,
			infravirtrigaudiov1beta1.OperationAttemptKindPowerOff, "", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vm := &infravirtrigaudiov1beta1.VirtualMachine{}
			vm.Spec.PowerState = tc.spec
			if tc.deleting {
				vm.DeletionTimestamp = &now
			}
			a := &infravirtrigaudiov1beta1.OperationAttempt{Kind: tc.kind}
			assert.Equal(t, tc.want, powerIntentWithdrawn(vm, tc.refusal, a))
		})
	}
}

// heldPowerOffRedelivery leaves the fixture VM, observed On, with a power-off
// attempt of kind (asked for by spec) in flight whose delivery was lost: the
// host signs NO_RECORD and the same op_id is due to be delivered again.
func heldPowerOffRedelivery(t *testing.T, spec infravirtrigaudiov1beta1.PowerState,
	kind contracts.OperationKind) (*VirtualMachineReconciler, *identityStub, ctrl.Request) {
	t.Helper()
	stub := newIdentityStub()
	r, req := createdIdentityVM(t, stub)
	stub.describeResp.PowerState = "On"
	stub.onSend = func(p contracts.PreparedOperation) (contracts.OperationAnswer, error) {
		if p.Kind == kind {
			return contracts.OperationAnswer{}, &contracts.ProviderError{Type: contracts.ErrorTypeUnavailable, Message: "host down"}
		}
		return contracts.OperationAnswer{ID: "vm-1"}, nil
	}
	setVMSpec(t, r, func(vm *infravirtrigaudiov1beta1.VirtualMachine) { vm.Spec.PowerState = spec })
	reconcileN(t, r, req, 1)
	require.Equal(t, 1, countKind(stub, kind), "the first delivery")
	a := findAttempt(idVM(t, r), kind)
	require.NotNil(t, a)
	require.NotEqual(t, infravirtrigaudiov1beta1.OperationAttemptPhaseTerminal, a.Phase, "in flight")
	stub.onSend = nil
	return r, stub, req
}

// A power-off whose delivery was lost is not delivered again once the spec
// asks the VM to run again: the host signed it holds no record of it, so it
// is superseded, and the guest is never powered off for a withdrawn intent.
// While the spec still asks for it, it is delivered again under the same
// op_id, as before.
func TestPowerRedelivery_WithdrawnPowerOffNotSent(t *testing.T) {
	for _, tc := range []struct {
		spec infravirtrigaudiov1beta1.PowerState
		kind contracts.OperationKind
	}{
		{infravirtrigaudiov1beta1.PowerStateOff, contracts.OperationKindPowerOff},
		{infravirtrigaudiov1beta1.PowerStateOffGraceful, contracts.OperationKindShutdownGraceful},
	} {
		t.Run(string(tc.kind)+" withdrawn", func(t *testing.T) {
			r, stub, req := heldPowerOffRedelivery(t, tc.spec, tc.kind)
			setVMSpec(t, r, func(vm *infravirtrigaudiov1beta1.VirtualMachine) {
				vm.Spec.PowerState = infravirtrigaudiov1beta1.PowerStateOn
			})
			reconcileN(t, r, req, 3)
			assert.Equal(t, 1, countKind(stub, tc.kind), "the withdrawn power-off is never delivered again")
			a := findAttempt(idVM(t, r), tc.kind)
			require.NotNil(t, a)
			assert.Equal(t, infravirtrigaudiov1beta1.OperationAttemptPhaseTerminal, a.Phase)
			assert.Equal(t, infravirtrigaudiov1beta1.OperationAttemptOutcomeSuperseded, a.Outcome)
			assert.Equal(t, 0, countKind(stub, contracts.OperationKindPowerOn), "the VM runs: nothing else is sent")

			// Asked for again, it is a new attempt with a new op_id.
			setVMSpec(t, r, func(vm *infravirtrigaudiov1beta1.VirtualMachine) { vm.Spec.PowerState = tc.spec })
			reconcileN(t, r, req, 1)
			require.Equal(t, 2, countKind(stub, tc.kind), "a new attempt")
			sends := stub.sent()
			assert.NotEqual(t, a.OpID, sends[len(sends)-1].Identity.OpID)
			assert.Equal(t, int64(2), findAttempt(idVM(t, r), tc.kind).Attempt)
		})
		t.Run(string(tc.kind)+" still asked for", func(t *testing.T) {
			r, stub, req := heldPowerOffRedelivery(t, tc.spec, tc.kind)
			reconcileN(t, r, req, 2)
			require.Equal(t, 2, countKind(stub, tc.kind), "delivered again")
			sends := stub.sent()
			assert.Equal(t, sends[len(sends)-2].Identity.OpID, sends[len(sends)-1].Identity.OpID, "the same op_id")
		})
	}
}
