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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	"github.com/projectbeskar/virtrigaud/internal/k8s"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// awaitingPoll is a verified answer from a host the ledger drives about an
// operation of its current enrolment in state, with awaiting_request set to
// awaiting.
func awaitingPoll(state providerv1.OperationRecordState, awaiting bool) opPoll {
	enrol := []byte("0123456789abcdef")
	return opPoll{verdict: answerVerified, ledger: true, v: hostidentity.VerifiedAnswer{
		Context:   &providerv1.AnswerContext{EnrolmentId: enrol},
		Operation: &providerv1.OperationAnswer{OpEnrolmentId: enrol, State: state, AcceptedSeq: 3, AwaitingRequest: awaiting}}}
}

// TestAwaitingRedelivery: only a ledgered answer of the current enrolment
// that sets awaiting_request asks for a delivery, once per reconcile.
func TestAwaitingRedelivery(t *testing.T) {
	executing := providerv1.OperationRecordState_OPERATION_RECORD_STATE_EXECUTING
	assert.True(t, awaitingRedelivery(awaitingPoll(executing, true), false, false))
	assert.True(t, awaitingRedelivery(awaitingPoll(providerv1.OperationRecordState_OPERATION_RECORD_STATE_ACCEPTED, true), false, false))
	assert.False(t, awaitingRedelivery(awaitingPoll(executing, false), false, false), "not awaiting")
	assert.False(t, awaitingRedelivery(awaitingPoll(executing, true), true, false), "a predecessor's attempt is never re-sent")
	assert.False(t, awaitingRedelivery(awaitingPoll(executing, true), false, true), "already delivered by this reconcile")
	p := awaitingPoll(executing, true)
	p.ledger = false
	assert.False(t, awaitingRedelivery(p, false, false), "only from a host the ledger drives")
}

// awaitingWorld is the identity fixture with a Create sent and running on
// its host, its stored request loaded, and a clock the test moves.
func awaitingWorld(t *testing.T) (*VirtualMachineReconciler, *identityStub, *infravirtrigaudiov1beta1.VirtualMachine,
	*infravirtrigaudiov1beta1.OperationAttempt, contracts.PreparedOperation, identityAttempt, *time.Time) {
	t.Helper()
	stub := newIdentityStub()
	r, req := identityFixture(t, stub)
	stub.onSend = func(contracts.PreparedOperation) (contracts.OperationAnswer, error) {
		return contracts.OperationAnswer{ID: "vm-async", TaskRef: "task-1"}, nil
	}
	stub.onTask = func(string) (contracts.TaskStatus, error) {
		return contracts.TaskStatus{Outcome: contracts.TaskOutcomeRunning}, nil
	}
	reconcileN(t, r, req, 2)
	require.Len(t, stub.sent(), 1)
	vm := idVM(t, r)
	a := findAttempt(vm, contracts.OperationKindCreate)
	require.NotNil(t, a)
	require.Equal(t, infravirtrigaudiov1beta1.OperationAttemptPhaseSent, a.Phase)
	prov := providerOf(t, r)
	prepared, found, err := r.loadIntent(context.Background(), vm, a.OpID, prov.Namespace)
	require.NoError(t, err)
	require.True(t, found)
	now := time.Now()
	r.clock = func() time.Time { return now }
	return r, stub, vm, a, prepared, identityAttempt{providerCR: prov, sender: stub, reader: stub, result: &attemptResult{}}, &now
}

// TestIdentityCreate_AwaitingRequestRedelivered: a Create in flight whose
// host signs that it waits for the request bytes (resumed after an agent
// restart) is delivered again: the same op_id, request bytes and salt, from
// its intent Secret. Without awaiting_request nothing is sent.
func TestIdentityCreate_AwaitingRequestRedelivered(t *testing.T) {
	r, stub, vm, a, prepared, ia, _ := awaitingWorld(t)
	executing := providerv1.OperationRecordState_OPERATION_RECORD_STATE_EXECUTING

	_, _, done, err := r.redeliverAwaiting(context.Background(), vm, ia, a, prepared, awaitingPoll(executing, false), false, false)
	require.NoError(t, err)
	assert.False(t, done)
	assert.Len(t, stub.sent(), 1, "nothing is sent while the host holds the request")

	_, _, done, err = r.redeliverAwaiting(context.Background(), vm, ia, a, prepared, awaitingPoll(executing, true), false, false)
	require.NoError(t, err)
	assert.True(t, done)
	sends := stub.sent()
	require.Len(t, sends, 2, "delivered again")
	assert.Equal(t, sends[0].Identity.OpID, sends[1].Identity.OpID)
	assert.Equal(t, sends[0].Identity.Attempt, sends[1].Identity.Attempt)
	assert.Equal(t, sends[0].RequestBytes, sends[1].RequestBytes)
	assert.Equal(t, sends[0].DigestSalt, sends[1].DigestSalt)
}

// TestAwaitingRedelivery_PacedAndBounded: deliveries of one attempt are paced
// and capped; past the cap, or past the window from the attempt's Sent time
// (durable on its marker), the attempt is held OperationOutcomeUnknown and
// nothing more is sent.
func TestAwaitingRedelivery_PacedAndBounded(t *testing.T) {
	r, stub, vm, a, prepared, ia, now := awaitingWorld(t)
	poll := awaitingPoll(providerv1.OperationRecordState_OPERATION_RECORD_STATE_EXECUTING, true)
	ctx := context.Background()
	for i := 0; i < awaitingResendMax; i++ {
		_, _, done, err := r.redeliverAwaiting(ctx, vm, ia, a, prepared, poll, false, false)
		require.NoError(t, err)
		require.True(t, done)
		if i < awaitingResendMax-1 {
			// Paced: a second poll within the interval sends nothing (after
			// the last delivery the cap is reached first, below).
			step, _, done, err := r.redeliverAwaiting(ctx, vm, ia, a, prepared, poll, false, false)
			require.NoError(t, err)
			require.False(t, done, "iteration %d: step %v, Ready %s", i, step, readyReason(vm))
		}
		*now = now.Add(awaitingResendInterval)
	}
	require.Len(t, stub.sent(), 1+awaitingResendMax)
	step, _, done, err := r.redeliverAwaiting(ctx, vm, ia, a, prepared, poll, false, false)
	require.NoError(t, err)
	assert.True(t, done)
	assert.Equal(t, stepHeld, step)
	assert.Len(t, stub.sent(), 1+awaitingResendMax, "nothing more is sent past the cap")
	assert.Equal(t, k8s.ReasonOperationOutcomeUnknown, readyReason(vm))

	// A restarted manager (fresh in-process record) still stops past the
	// window from the attempt's Sent time.
	r.awaitingResends = awaitingResends{}
	*now = a.LastTransitionTime.Add(awaitingResendWindow + time.Second)
	step, _, done, err = r.redeliverAwaiting(ctx, vm, ia, a, prepared, poll, false, false)
	require.NoError(t, err)
	assert.True(t, done)
	assert.Equal(t, stepHeld, step)
	assert.Len(t, stub.sent(), 1+awaitingResendMax, "nothing is sent past the window")
}

// TestAwaitingRedelivery_NotForADeletedCreate: a Create of a VirtualMachine
// being deleted is not delivered again (the host's bounded wait ends it not
// performed, then the Delete follows).
func TestAwaitingRedelivery_NotForADeletedCreate(t *testing.T) {
	r, stub, vm, a, prepared, ia, _ := awaitingWorld(t)
	deleting := vm.DeepCopy()
	deleting.DeletionTimestamp = &metav1.Time{Time: time.Now()}
	poll := awaitingPoll(providerv1.OperationRecordState_OPERATION_RECORD_STATE_EXECUTING, true)
	_, _, done, err := r.redeliverAwaiting(context.Background(), deleting, ia, a, prepared, poll, false, false)
	require.NoError(t, err)
	assert.False(t, done)
	assert.Len(t, stub.sent(), 1, "nothing is sent for a VM being deleted")
}

// TestAwaitingRedelivery_HeldUntilHostReady: the delivery resumes a Create,
// so it waits while the Host is not Ready.
func TestAwaitingRedelivery_HeldUntilHostReady(t *testing.T) {
	r, stub, vm, a, prepared, ia, _ := awaitingWorld(t)
	setHostConditions(t, r, func(h *infravirtrigaudiov1beta1.Host) {
		hostCond(h, k8s.ConditionReady, metav1.ConditionFalse, "NotReady")
	})
	poll := awaitingPoll(providerv1.OperationRecordState_OPERATION_RECORD_STATE_EXECUTING, true)
	step, _, done, err := r.redeliverAwaiting(context.Background(), vm, ia, a, prepared, poll, false, false)
	require.NoError(t, err)
	assert.True(t, done)
	assert.Equal(t, stepHeld, step)
	assert.Len(t, stub.sent(), 1, "nothing is sent to a Host that is not Ready")
	assert.Equal(t, k8s.ReasonWaitingForHostReady, readyReason(vm))
}

// TestAwaitingRedelivery_FutureSentTimeHolds: a Sent time in the future on
// the attempt's marker (a status write can set it) does not keep the window
// open: the attempt is held at once and nothing is sent.
func TestAwaitingRedelivery_FutureSentTimeHolds(t *testing.T) {
	r, stub, vm, a, prepared, ia, now := awaitingWorld(t)
	future := *a
	future.LastTransitionTime = metav1.NewTime(now.Add(24 * time.Hour))
	poll := awaitingPoll(providerv1.OperationRecordState_OPERATION_RECORD_STATE_EXECUTING, true)
	step, _, done, err := r.redeliverAwaiting(context.Background(), vm, ia, &future, prepared, poll, false, false)
	require.NoError(t, err)
	assert.True(t, done)
	assert.Equal(t, stepHeld, step)
	assert.Len(t, stub.sent(), 1, "nothing is sent for a Sent time in the future")
	assert.Equal(t, k8s.ReasonOperationOutcomeUnknown, readyReason(vm))
}
