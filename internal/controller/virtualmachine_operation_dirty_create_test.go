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

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/k8s"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
)

// Only a Create that failed dirty with the host's not_performed reason is
// shown the plain-delete recovery: any other dirty failure (an effect in
// doubt that inspection decided, which holds the VM on its host), and any
// other kind, keeps the operator recovery (guard
// dirty-create-delete-guidance).
func TestFailedDirtyMessage(t *testing.T) {
	attempt := func(kind infravirtrigaudiov1beta1.OperationAttemptKind, reason string) *infravirtrigaudiov1beta1.OperationAttempt {
		return &infravirtrigaudiov1beta1.OperationAttempt{Kind: kind, Outcome: infravirtrigaudiov1beta1.OperationAttemptOutcomeFailedDirty,
			OutcomeReason: reason}
	}
	create := infravirtrigaudiov1beta1.OperationAttemptKindCreate
	assert.Equal(t, msgCreateFailedDirtyNotPerformed, failedDirtyMessage(attempt(create, operationOutcomeNotPerformed)))
	for _, reason := range []string{"", "effect_error", "witness_no_effect", "goal_not_observed", "step_deadline", "probe_error"} {
		assert.Equal(t, msgOperationFailedDirty, failedDirtyMessage(attempt(create, reason)), "reason %q", reason)
	}
	for _, kind := range []infravirtrigaudiov1beta1.OperationAttemptKind{infravirtrigaudiov1beta1.OperationAttemptKindDelete,
		infravirtrigaudiov1beta1.OperationAttemptKindPowerOn} {
		assert.Equal(t, msgOperationFailedDirty, failedDirtyMessage(attempt(kind, operationOutcomeNotPerformed)), "kind %s", kind)
	}
	clean := attempt(create, operationOutcomeNotPerformed)
	clean.Outcome = infravirtrigaudiov1beta1.OperationAttemptOutcomeFailedClean
	assert.False(t, createDirtyNotPerformed(clean))
	assert.False(t, createDirtyNotPerformed(nil))

	// The guidance names the plain delete and warns off the two releases
	// that never reach the host.
	assert.Contains(t, msgCreateFailedDirtyNotPerformed, "Delete the VirtualMachine without")
	assert.Contains(t, msgCreateFailedDirtyNotPerformed, infravirtrigaudiov1beta1.VirtualMachineOrphanOnDeleteAnnotation)
	assert.Contains(t, msgCreateFailedDirtyNotPerformed, "claims Orphaned")
	assert.NotContains(t, msgCreateFailedDirtyNotPerformed, "set "+infravirtrigaudiov1beta1.VirtualMachineOrphanOnDeleteAnnotation+"=true")
}

// A Create whose host signed FailedDirty with not_performed holds the VM
// with the plain-delete guidance; deleting the VM sends its host the
// signed Delete (never released without it), and the VM is released once
// that Delete Succeeded.
func TestIdentityCreateDirtyNotPerformed_PlainDeleteSendsDelete(t *testing.T) {
	stub := newIdentityStub()
	r, req := identityFixture(t, stub)
	creating := true
	stub.onSend = func(contracts.PreparedOperation) (contracts.OperationAnswer, error) {
		return contracts.OperationAnswer{TaskRef: "task-1"}, nil
	}
	stub.onTask = func(string) (contracts.TaskStatus, error) {
		if creating {
			return contracts.TaskStatus{Outcome: contracts.TaskOutcomeFailedDirty, IsCompleted: true, Error: "x",
				OutcomeReason: operationOutcomeNotPerformed}, nil
		}
		return contracts.TaskStatus{Outcome: contracts.TaskOutcomeSucceeded, IsCompleted: true}, nil
	}
	reconcileN(t, r, req, 2)
	vm := idVM(t, r)
	c := findAttempt(vm, contracts.OperationKindCreate)
	require.NotNil(t, c)
	require.Equal(t, infravirtrigaudiov1beta1.OperationAttemptOutcomeFailedDirty, c.Outcome)
	require.Equal(t, operationOutcomeNotPerformed, c.OutcomeReason)
	assert.Equal(t, k8s.ReasonOperationFailedDirty, readyReason(vm))
	ready := k8s.GetCondition(vm.Status.Conditions, k8s.ConditionReady)
	require.NotNil(t, ready)
	assert.Equal(t, msgCreateFailedDirtyNotPerformed, ready.Message)
	require.Len(t, stub.sent(), 1, "no new Create attempt")

	creating = false
	markDeleted(t, r, nil)
	reconcileN(t, r, req, 1)
	require.Equal(t, 1, countKind(stub, contracts.OperationKindDelete), "the Delete is sent to the host")
	require.Equal(t, 1, countKind(stub, contracts.OperationKindCreate))
	reconcileN(t, r, req, 2)
	assert.True(t, vmGone(t, r), "released once the host's Delete Succeeded")
}
