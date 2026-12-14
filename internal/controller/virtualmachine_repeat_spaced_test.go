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
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/k8s"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
)

// A power operation asked for again within the repeat gap is not sent, and
// the VM says so: Ready=False/OperationRepeatSpaced with the time the next
// attempt is sent, which is when it is sent. The spacing itself is
// unchanged.
func TestIdentityPower_RepeatSpacedIsReported(t *testing.T) {
	stub := newIdentityStub()
	r, req := createdIdentityVM(t, stub)
	now := time.Now().Truncate(time.Second)
	r.clock = func() time.Time { return now }
	stub.describeResp.PowerState = "Off"
	setVMSpec(t, r, func(vm *infravirtrigaudiov1beta1.VirtualMachine) {
		vm.Spec.PowerState = infravirtrigaudiov1beta1.PowerStateOn
	})
	reconcileN(t, r, req, 1)
	first := findAttempt(idVM(t, r), contracts.OperationKindPowerOn)
	require.NotNil(t, first)
	require.Equal(t, infravirtrigaudiov1beta1.OperationAttemptOutcomeSucceeded, first.Outcome)
	sends := countKind(stub, contracts.OperationKindPowerOn)

	// The VM is reported Off again: the repeat waits for the gap.
	now = now.Add(time.Second)
	res := reconcileN(t, r, req, 1)
	assert.Equal(t, sends, countKind(stub, contracts.OperationKindPowerOn), "not sent within the gap")
	vm := idVM(t, r)
	c := meta.FindStatusCondition(vm.Status.Conditions, k8s.ConditionReady)
	require.NotNil(t, c)
	assert.Equal(t, k8s.ReasonOperationRepeatSpaced, c.Reason)
	next := now.Add(res.RequeueAfter).UTC().Truncate(time.Second).Format(time.RFC3339)
	assert.Contains(t, c.Message, "attempt 2 is sent at "+next)
	assert.Positive(t, res.RequeueAfter)
	assert.LessOrEqual(t, res.RequeueAfter, repeatGap)

	now = now.Add(res.RequeueAfter)
	reconcileN(t, r, req, 1)
	assert.Equal(t, sends+1, countKind(stub, contracts.OperationKindPowerOn), "sent at the time reported")
	assert.NotEqual(t, k8s.ReasonOperationRepeatSpaced, readyReason(idVM(t, r)))
}
