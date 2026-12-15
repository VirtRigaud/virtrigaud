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
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/k8s"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
)

// What the VM controller does once an approved operation action settled a
// held attempt at its host: it reads the host's signed record as for any
// attempt, and never sends the operation again.

// heldPowerOn is a created VM whose PowerOn attempt the host signs
// OUTCOME_UNKNOWN; state scripts the host's record from then on.
func heldPowerOn(t *testing.T) (*identityStub, *VirtualMachineReconciler, func(contracts.TaskStatus), func() int) {
	t.Helper()
	stub := newIdentityStub()
	r, req := createdIdentityVM(t, stub)
	st := contracts.TaskStatus{Outcome: contracts.TaskOutcomeUnknown, OutcomeReason: "witness_no_effect"}
	stub.onSend = func(contracts.PreparedOperation) (contracts.OperationAnswer, error) {
		return contracts.OperationAnswer{TaskRef: "task-power"}, nil
	}
	stub.onTask = func(string) (contracts.TaskStatus, error) { return st, nil }
	stub.describeResp.PowerState = "Off"
	setVMSpec(t, r, func(vm *infravirtrigaudiov1beta1.VirtualMachine) {
		vm.Spec.PowerState = infravirtrigaudiov1beta1.PowerStateOn
	})
	reconcileN(t, r, req, 3)
	require.Equal(t, k8s.ReasonOperationOutcomeUnknown, readyReason(idVM(t, r)))
	msg := k8s.GetCondition(idVM(t, r).Status.Conditions, k8s.ConditionReady).Message
	require.Contains(t, msg, "operation_reinspect")
	// The safe operator path comes first; the annotations last, with what
	// they leave behind.
	reinspect, release := strings.Index(msg, "operation_reinspect"), strings.Index(msg, "operation_release")
	orphan := strings.Index(msg, infravirtrigaudiov1beta1.VirtualMachineOrphanOnDeleteAnnotation)
	force := strings.Index(msg, forceDeleteAnnotation)
	require.True(t, reinspect >= 0 && release > reinspect && orphan > release && force > orphan,
		"the recovery requests come before the annotations: %q", msg)
	require.Contains(t, msg, "may stay on the host unmanaged")
	require.Contains(t, msg, "left Orphaned")
	sent := len(stub.sent())
	return stub, r, func(s contracts.TaskStatus) {
			st = s
			reconcileN(t, r, req, 3)
		}, func() int {
			return len(stub.sent()) - sent
		}
}

// TestOperationRecovery_ReinspectedClosesSucceeded: the original PowerOn
// actually took effect and the host recorded it COMPLETED on an approved
// reinspection: the attempt closes Succeeded and no PowerOn is sent again
// (the duplicate-execution scenario: nothing is retried).
func TestOperationRecovery_ReinspectedClosesSucceeded(t *testing.T) {
	stub, r, host, newSends := heldPowerOn(t)
	stub.describeResp.PowerState = "On"
	host(contracts.TaskStatus{Outcome: contracts.TaskOutcomeSucceeded, OutcomeReason: "reinspected"})
	a := findAttempt(idVM(t, r), contracts.OperationKindPowerOn)
	require.NotNil(t, a)
	assert.Equal(t, infravirtrigaudiov1beta1.OperationAttemptOutcomeSucceeded, a.Outcome)
	assert.Equal(t, int64(1), a.Attempt)
	assert.Zero(t, newSends(), "nothing is sent again")
}

// TestOperationRecovery_ReleasedPowerOnNeverRetried: a PowerOn released at
// its host closes FailedDirty and stays held; no new PowerOn follows.
func TestOperationRecovery_ReleasedPowerOnNeverRetried(t *testing.T) {
	_, r, host, newSends := heldPowerOn(t)
	host(contracts.TaskStatus{Outcome: contracts.TaskOutcomeFailedDirty, IsCompleted: true, Error: "x", OutcomeReason: outcomeOperationRelease})
	vm := idVM(t, r)
	a := findAttempt(vm, contracts.OperationKindPowerOn)
	assert.Equal(t, infravirtrigaudiov1beta1.OperationAttemptOutcomeFailedDirty, a.Outcome)
	assert.Equal(t, outcomeOperationRelease, a.OutcomeReason)
	assert.Equal(t, k8s.ReasonOperationFailedDirty, readyReason(vm))
	assert.Zero(t, newSends(), "a released operation is never retried")
}

// TestOperationRecovery_ReleasedDeleteFollowedByDelete: a Delete released at
// its host is followed by a new Delete attempt, which releases the VM once
// the host signs it completed; a Delete that failed dirty otherwise stays
// held.
func TestOperationRecovery_ReleasedDeleteFollowedByDelete(t *testing.T) {
	stub := newIdentityStub()
	r, req := createdIdentityVM(t, stub)
	deletes := 0
	stub.onSend = func(p contracts.PreparedOperation) (contracts.OperationAnswer, error) {
		deletes++
		return contracts.OperationAnswer{TaskRef: "del-task-" + string(rune('0'+deletes))}, nil
	}
	stub.onTask = func(ref string) (contracts.TaskStatus, error) {
		if ref == "del-task-1" {
			return contracts.TaskStatus{Outcome: contracts.TaskOutcomeFailedDirty, IsCompleted: true, Error: "x",
				OutcomeReason: outcomeOperationRelease}, nil
		}
		return contracts.TaskStatus{Outcome: contracts.TaskOutcomeSucceeded}, nil
	}
	markDeleted(t, r, nil)
	reconcileN(t, r, req, 6)
	assert.Equal(t, 2, deletes, "the released Delete is followed by exactly one new Delete")
	assert.True(t, vmGone(t, r), "released once the new Delete Succeeded")
}
