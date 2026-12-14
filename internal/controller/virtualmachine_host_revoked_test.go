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
	"k8s.io/apimachinery/pkg/types"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/k8s"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
)

// A VM with an attempt in flight on a host that is then revoked (its
// enrolment retired) is held as OperationHostRevoked, not as a tampered
// intent; the same retired enrolment on a host that is not revoked is still
// OperationIntentTampered. Either way nothing is sent and the intent Secret
// is kept.
func TestHostRevoked_InFlightAttemptNotTampered(t *testing.T) {
	for _, revoked := range []bool{true, false} {
		t.Run(map[bool]string{true: "revoked", false: "not revoked"}[revoked], func(t *testing.T) {
			stub := newIdentityStub()
			r, req := createdIdentityVM(t, stub)
			stub.describeResp.PowerState = "Off"
			stub.onSend = func(p contracts.PreparedOperation) (contracts.OperationAnswer, error) {
				if p.Kind == contracts.OperationKindPowerOn {
					return contracts.OperationAnswer{}, &contracts.ProviderError{Type: contracts.ErrorTypeUnavailable, Message: "host down"}
				}
				return contracts.OperationAnswer{ID: "vm-1"}, nil
			}
			setVMSpec(t, r, func(vm *infravirtrigaudiov1beta1.VirtualMachine) {
				vm.Spec.PowerState = infravirtrigaudiov1beta1.PowerStateOn
			})
			reconcileN(t, r, req, 1)
			a := findAttempt(idVM(t, r), contracts.OperationKindPowerOn)
			require.NotNil(t, a)
			require.NotEqual(t, infravirtrigaudiov1beta1.OperationAttemptPhaseTerminal, a.Phase, "in flight")
			sends := len(stub.sent())

			// The host's enrolment is retired: the trust holds none.
			trust, ok := r.HostAnswers.Trust.(*staticTrust)
			require.True(t, ok)
			trust.mu.Lock()
			delete(trust.hosts, "host-alpha")
			trust.mu.Unlock()
			if revoked {
				host := &infravirtrigaudiov1beta1.Host{}
				require.NoError(t, r.Get(context.Background(), types.NamespacedName{Namespace: clusteredNS, Name: "host-alpha"}, host))
				host.Spec.Revoked = true
				require.NoError(t, r.Update(context.Background(), host))
			}
			reconcileN(t, r, req, 2)
			vm := idVM(t, r)
			want := k8s.ReasonOperationIntentTampered
			if revoked {
				want = k8s.ReasonOperationHostRevoked
			}
			assert.Equal(t, want, readyReason(vm))
			if revoked {
				// The power state shown is the last known one, never presented
				// as confirmed by a revoked host.
				ready := k8s.GetCondition(vm.Status.Conditions, k8s.ConditionReady)
				require.NotNil(t, ready)
				assert.Contains(t, ready.Message, "status.powerState Off is the last power state known before the host was revoked")
			}
			assert.Equal(t, infravirtrigaudiov1beta1.VirtualMachinePhaseFailed, vm.Status.Phase)
			assert.Len(t, stub.sent(), sends, "nothing is sent")
			assert.NotEmpty(t, intentSecrets(t, r), "the intent Secret is kept as evidence")
		})
	}
}
