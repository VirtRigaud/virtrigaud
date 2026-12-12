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
	"encoding/hex"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/k8s"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
)

// A Create the host refused for capacity (FailedClean, host_capacity, for
// example at its VM leaf cap) is backpressure, never a permanent failure:
// the VM shows Ready=False OperationHostAtCapacity, no attempt is sent
// during the backoff, then a new attempt (attempt 2, a new op_id, the same
// binding) is sent and, once the host has room, the VM is created.
func TestIdentityCreate_HostAtCapacityIsRetried(t *testing.T) {
	stub := newIdentityStub()
	r, req := identityFixture(t, stub)
	now := time.Now()
	r.clock = func() time.Time { return now }
	stub.onSend = func(p contracts.PreparedOperation) (contracts.OperationAnswer, error) {
		return contracts.OperationAnswer{ID: "vm-1", TaskRef: "task-" + hex.EncodeToString(p.Identity.OpID)}, nil
	}
	stub.onTask = func(string) (contracts.TaskStatus, error) {
		return contracts.TaskStatus{Outcome: contracts.TaskOutcomeFailedClean, IsCompleted: true,
			OutcomeReason: operationOutcomeHostCapacity}, nil
	}
	reconcileN(t, r, req, 2)
	vm := idVM(t, r)
	a := findAttempt(vm, contracts.OperationKindCreate)
	require.NotNil(t, a)
	require.Equal(t, infravirtrigaudiov1beta1.OperationAttemptPhaseTerminal, a.Phase)
	assert.Equal(t, infravirtrigaudiov1beta1.OperationAttemptOutcomeFailedClean, a.Outcome)
	assert.Equal(t, operationOutcomeHostCapacity, a.OutcomeReason, "the reason is on the attempt marker")
	ready := k8s.GetCondition(vm.Status.Conditions, k8s.ConditionReady)
	require.NotNil(t, ready)
	assert.Equal(t, k8s.ReasonOperationHostAtCapacity, ready.Reason)
	assert.Contains(t, ready.Message, "has no room for it now")
	assert.Contains(t, ready.Message, "attempt 2 is sent in")

	// During the backoff nothing is sent, and the condition stays.
	reconcileN(t, r, req, 1)
	assert.Len(t, stub.sent(), 1, "no new attempt during the backoff")
	assert.Equal(t, k8s.ReasonOperationHostAtCapacity, readyReason(idVM(t, r)))

	// After the backoff a new attempt is sent; the host has room now.
	now = now.Add(blockedRetryMin + time.Second)
	stub.onTask = func(string) (contracts.TaskStatus, error) {
		return contracts.TaskStatus{Outcome: contracts.TaskOutcomeSucceeded, IsCompleted: true}, nil
	}
	reconcileN(t, r, req, 3)
	sends := stub.sent()
	require.Len(t, sends, 2)
	assert.NotEqual(t, sends[0].Identity.OpID, sends[1].Identity.OpID)
	assert.Equal(t, uint64(2), sends[1].Identity.Attempt)
	assert.Equal(t, sends[0].Identity.BindingID, sends[1].Identity.BindingID, "same placement, same binding id")
	vm = idVM(t, r)
	assert.Equal(t, "vm-1", vm.Status.ID)
	assert.Equal(t, infravirtrigaudiov1beta1.OperationAttemptOutcomeSucceeded, findAttempt(vm, contracts.OperationKindCreate).Outcome)
}

// Any other clean not-performed outcome keeps the generic backoff reason.
func TestRetryBackoffCondition(t *testing.T) {
	a := &infravirtrigaudiov1beta1.OperationAttempt{Kind: infravirtrigaudiov1beta1.OperationAttemptKindCreate, Attempt: 3,
		HostID: "h1", Outcome: infravirtrigaudiov1beta1.OperationAttemptOutcomeFailedClean, OutcomeReason: operationOutcomeHostCapacity}
	reason, msg := retryBackoffCondition(a, 30*time.Second)
	assert.Equal(t, k8s.ReasonOperationHostAtCapacity, reason)
	assert.Contains(t, msg, "host h1 has no room")
	assert.Contains(t, msg, "attempt 4 is sent in 30s")
	for _, other := range []*infravirtrigaudiov1beta1.OperationAttempt{
		{Kind: a.Kind, Attempt: 1, Outcome: infravirtrigaudiov1beta1.OperationAttemptOutcomeFailedClean, OutcomeReason: "not_performed"},
		{Kind: a.Kind, Attempt: 1, Outcome: infravirtrigaudiov1beta1.OperationAttemptOutcomeRetired, OutcomeReason: operationOutcomeHostCapacity},
	} {
		reason, _ := retryBackoffCondition(other, time.Second)
		assert.Equal(t, k8s.ReasonOperationRetryBackoff, reason)
	}
}
