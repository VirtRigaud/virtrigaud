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

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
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

// TestIdentityCreate_AwaitingRequestRedelivered: a Create in flight whose
// host signs that it waits for the request bytes (resumed after an agent
// restart) is delivered again: the same op_id, request bytes and salt, from
// its intent Secret. Without awaiting_request nothing is sent.
func TestIdentityCreate_AwaitingRequestRedelivered(t *testing.T) {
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
	ia := identityAttempt{providerCR: prov, sender: stub, reader: stub, result: &attemptResult{}}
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
