//go:build virtrigaud_dev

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
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/k8s"
	"github.com/projectbeskar/virtrigaud/internal/operation"
	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
	"github.com/projectbeskar/virtrigaud/test/conformance/clustered/agenttarget"
)

// These tests run the host ledger's retirement, store-loss hold and network
// refusal of an in-flight Create against a real per-host agent enrolled in
// fencing mode (agenttarget): the manager attests it, activates its term's
// epoch there and signs every grant at grant version 3.

// newFencingAgentEnv is one VM on a real agent enrolled in fencing mode,
// attested by the manager in its host ledger and activated at the manager's
// term epoch: operations to it are signed at grant version 3.
func newFencingAgentEnv(t *testing.T) *agentEnv {
	t.Helper()
	if !grantverify.FencingCompiled {
		t.Skip("fencing mode is compiled into development builds only")
	}
	e := newAgentEnvMode(t, true, true)
	v, ok := e.r.HostAnswers.sendVersion(e.provider, agentHost)
	require.True(t, ok)
	require.Equal(t, grantverify.FencingGrantVersion, v, "the host takes grant version 3")
	require.True(t, e.r.HostAnswers.fencingModeOf(e.provider, agentHost), "the manager holds the host in fencing mode")
	require.True(t, e.r.HostAnswers.readyAtTerm(e.provider, agentHost, e.enrol), "the host activated the term's epoch")
	return e
}

// fencingLostCreate is lostCreate on a host in fencing mode: the lost
// Create's intent records the host ledger (store and generation) the host is
// attested in.
func (e *agentEnv) fencingLostCreate(t *testing.T) (*infravirtrigaudiov1beta1.OperationAttempt, contracts.PreparedOperation) {
	t.Helper()
	ctx := context.Background()
	e.lie.set(func(l *lyingProvider) { l.dropCreate = true })
	_, err := e.r.Reconcile(ctx, e.req)
	require.NoError(t, err)
	vm := e.vm(t)
	a := findAttempt(vm, contracts.OperationKindCreate)
	require.NotNil(t, a)
	require.NotEqual(t, infravirtrigaudiov1beta1.OperationAttemptPhaseTerminal, a.Phase)
	p, found, err := e.r.loadIntent(ctx, vm, a.OpID, e.provider.Namespace)
	require.NoError(t, err)
	require.True(t, found)
	st := e.r.HostAnswers.ledgerOf(e.provider, agentHost)
	assert.Equal(t, st.store[:], p.LedgerStoreID, "the attempt at grant version 3 is stamped with the host ledger's store")
	assert.Equal(t, st.generation, p.LedgerGeneration, "and its generation")
	if len(p.LedgerStoreID) == len(st.store) {
		rec, err := e.ledger.LoadBound(ctx, e.provider, agentHost, [16]byte(p.LedgerStoreID))
		require.NoError(t, err)
		assert.True(t, ledgerContinuous(p, rec), "the attempt is continuous with the host ledger")
	}
	return a, p
}

// TestFencingManager_NetworkRefusalRetiredCreateThenDelete: on a host in
// fencing mode, a refused Create lost before it reached the agent closes
// Retired on the agent's signed retirement (grant version 3, under the term's
// epoch), never on a bare NO_RECORD; the VM is then held as not created and a
// plain Delete releases it (guard fencing-attempt-ledger-stamp). Before the
// fix the attempt was never stamped, so it was held forever.
func TestFencingManager_NetworkRefusalRetiredCreateThenDelete(t *testing.T) {
	e := newFencingAgentEnv(t)
	e.withNetwork(t)
	a, _ := e.fencingLostCreate(t)
	e.askIsolation(t)

	var closed *infravirtrigaudiov1beta1.OperationAttempt
	for i := 0; i < 10 && closed == nil; i++ {
		e.step(t, 1)
		if c := findAttempt(e.vm(t), contracts.OperationKindCreate); c != nil && c.Phase == infravirtrigaudiov1beta1.OperationAttemptPhaseTerminal {
			closed = c
		}
	}
	require.NotNil(t, closed, "the lost Create did not close: ready %s: %s", readyReason(e.vm(t)), readyMessage(e.vm(t)))
	assert.Equal(t, a.OpID, closed.OpID)
	assert.Equal(t, infravirtrigaudiov1beta1.OperationAttemptOutcomeRetired, closed.Outcome, "closed only on the signed retirement")
	assert.Equal(t, retiredNeverReceived, closed.OutcomeReason)
	assert.Equal(t, grantverify.FencingGrantVersion, e.auth.retireVersion.Load(), "the retirement went at grant version 3")
	e.step(t, 2)
	vm := e.vm(t)
	assert.Equal(t, k8s.ReasonNetworkNotSupported, readyReason(vm))
	assert.True(t, strings.HasPrefix(readyMessage(vm), networkRefusalCreatePrefix), readyMessage(vm))
	assert.Empty(t, vm.Status.ID)
	assert.Zero(t, e.createOps(t), "the Create never ran")

	e.markDeleted(t)
	for i := 0; i < 10 && e.vm(t) != nil; i++ {
		e.step(t, 1)
	}
	require.Nil(t, e.vm(t), "a plain Delete releases the VM")
	assert.Zero(t, e.createOps(t))
}

// TestFencingManager_RetireNeverDeliveredOp: on a host in fencing mode, a
// Create lost before it reached the agent closes Retired (never_received);
// a late delivery of its op_id (under its grant, at grant version 3) then
// never runs.
func TestFencingManager_RetireNeverDeliveredOp(t *testing.T) {
	e := newFencingAgentEnv(t)
	ctx := context.Background()
	a, p := e.fencingLostCreate(t)
	var first *infravirtrigaudiov1beta1.OperationAttempt
	for i := 0; i < 10 && first == nil; i++ {
		e.step(t, 1)
		if c := findAttempt(e.vm(t), contracts.OperationKindCreate); c != nil && c.Attempt == 1 &&
			c.Phase == infravirtrigaudiov1beta1.OperationAttemptPhaseTerminal {
			first = c
		}
	}
	require.NotNil(t, first, "the lost Create did not close: ready %s: %s", readyReason(e.vm(t)), readyMessage(e.vm(t)))
	assert.Equal(t, infravirtrigaudiov1beta1.OperationAttemptOutcomeRetired, first.Outcome)
	assert.Equal(t, retiredNeverReceived, first.OutcomeReason)

	// The copy in transit arrives after the retirement: the agent meets the
	// tombstone and never runs it.
	e.lie.set(func(l *lyingProvider) { l.dropCreate = false })
	vm := e.vm(t)
	ia, _, ok := e.r.identityAttemptFor(ctx, vm, e.provider, e.cli)
	require.True(t, ok)
	_, _ = e.r.signedSend(ctx, vm, ia, a, &p, false)
	require.Equal(t, grantverify.FencingGrantVersion, p.GrantVersion, "the late delivery went at grant version 3")
	require.NoError(t, e.tg.FinishTasks())
	effects, err := e.host.Effects()
	require.NoError(t, err)
	for _, ef := range effects {
		assert.NotEqual(t, a.OpID, ef.OpID, "the retired operation never ran")
	}
	assert.Zero(t, e.createOps(t))
}

// TestFencingManager_ArchivedStoreAttemptsOutcomeUnknown: on a host in
// fencing mode, an attempt prepared under a store whose ledger a new store
// archived (the host's store was replaced) is held as outcome unknown
// (store_lost): it is neither re-sent nor retired.
func TestFencingManager_ArchivedStoreAttemptsOutcomeUnknown(t *testing.T) {
	e := newFencingAgentEnv(t)
	ctx := context.Background()
	a, _ := e.fencingLostCreate(t)
	lh, err := e.ledger.resolve(ctx, e.provider, agentHost)
	require.NoError(t, err)
	_, err = e.ledger.archive(ctx, lh, e.r.HostAnswers.ledgerOf(e.provider, agentHost).store, [16]byte{0xff})
	require.NoError(t, err)
	e.lie.set(func(l *lyingProvider) { l.dropCreate = false })
	e.step(t, 1)
	vm := e.vm(t)
	assert.Equal(t, k8s.ReasonOperationOutcomeUnknown, readyReason(vm))
	assert.Contains(t, readyMessage(vm), outcomeStoreLost)
	cur := findAttempt(vm, contracts.OperationKindCreate)
	assert.Equal(t, a.OpID, cur.OpID, "no new attempt")
	assert.NotEqual(t, infravirtrigaudiov1beta1.OperationAttemptPhaseTerminal, cur.Phase)
	assert.Zero(t, e.createOps(t), "never re-sent")
}

// TestFencingManager_UnstampedAttemptHeld: an in-flight refused Create on a
// host in fencing mode whose intent records no host ledger (one an earlier
// manager prepared before attempts at grant version 3 were stamped) keeps
// today's behaviour: it is never retired nor delivered again, and stays held
// with the message that its host is never asked to retire it.
func TestFencingManager_UnstampedAttemptHeld(t *testing.T) {
	e := newFencingAgentEnv(t)
	ctx := context.Background()
	e.withNetwork(t)
	// The attempt is prepared as an earlier manager did: no ledger stamp
	// (LedgerStamp reports no generation while it is prepared).
	gen := e.r.HostAnswers.ledgerOf(e.provider, agentHost).generation
	e.r.HostAnswers.updateLedger(e.provider, agentHost, func(st *hostLedgerState) { st.generation = 0 })
	e.lie.set(func(l *lyingProvider) { l.dropCreate = true })
	_, err := e.r.Reconcile(ctx, e.req)
	require.NoError(t, err)
	e.r.HostAnswers.updateLedger(e.provider, agentHost, func(st *hostLedgerState) { st.generation = gen })
	vm := e.vm(t)
	a := findAttempt(vm, contracts.OperationKindCreate)
	require.NotNil(t, a)
	p, found, err := e.r.loadIntent(ctx, vm, a.OpID, e.provider.Namespace)
	require.NoError(t, err)
	require.True(t, found)
	require.Zero(t, p.LedgerGeneration, "an unstamped attempt")
	require.Empty(t, p.LedgerStoreID)
	e.askIsolation(t)

	retires := e.auth.retires.Load()
	e.step(t, 4)
	vm = e.vm(t)
	cur := findAttempt(vm, contracts.OperationKindCreate)
	require.NotNil(t, cur)
	assert.Equal(t, a.OpID, cur.OpID)
	assert.NotEqual(t, infravirtrigaudiov1beta1.OperationAttemptPhaseTerminal, cur.Phase, "never closed on a bare NO_RECORD")
	assert.Equal(t, k8s.ReasonNetworkNotSupported, readyReason(vm))
	assert.True(t, strings.HasPrefix(readyMessage(vm), strings.Split(msgNetworkCreateHeldNoRetirement, "%d")[0]), readyMessage(vm))
	assert.Contains(t, readyMessage(vm), "never asked to retire it")
	assert.Equal(t, retires, e.auth.retires.Load(), "no retirement is asked for an unstamped attempt")
	assert.Zero(t, e.createOps(t), "never delivered again")
}

// TestFencingManager_FrozenPredecessorClosure: on a host in fencing mode, a
// Create lost before it reached the agent, whose host then re-enrolled in
// place (in fencing mode; its store keeps the earlier, now frozen,
// enrolment's records): once the host activated the term's epoch under its
// new enrolment, the agent signs, in the ledger's adopted session, that it
// holds no record of the operation under the frozen enrolment, and the
// attempt closes Retired (unknown_to_frozen_enrolment) without any grant; the
// operation never ran.
func TestFencingManager_FrozenPredecessorClosure(t *testing.T) {
	e := newFencingAgentEnv(t)
	ctx := context.Background()
	a, _ := e.fencingLostCreate(t)
	newEnrolment, err := e.tg.ReenrolHost(agentHost, agenttarget.StartEpoch+1)
	require.NoError(t, err)
	e.trust.mu.Lock()
	tr := e.trust.trusts[agentHost]
	tr.Predecessors = append(tr.Predecessors, tr.Enrolment.EnrolmentID)
	tr.Enrolment.EnrolmentID = newEnrolment
	tr.Enrolment.MintEpoch = operation.Epoch{Counter: agenttarget.StartEpoch + 1, Holder: bytes.Clone(newEnrolment)}
	e.trust.trusts[agentHost] = tr
	e.trust.mu.Unlock()
	retires := e.auth.retires.Load()
	var closed *infravirtrigaudiov1beta1.OperationAttempt
	ok := assert.Eventually(t, func() bool {
		e.r.HostAnswers.DriveHostLedger(ctx, e.provider, e.cli, agentHost)
		if _, err := e.r.Reconcile(ctx, e.req); err != nil {
			return false
		}
		c := findAttempt(e.vm(t), contracts.OperationKindCreate)
		if c != nil && c.OpID == a.OpID && c.Phase == infravirtrigaudiov1beta1.OperationAttemptPhaseTerminal {
			closed = c
			return true
		}
		return false
	}, 30*time.Second, 300*time.Millisecond, "the frozen enrolment's attempt closes")
	if !ok {
		vm := e.vm(t)
		t.Fatalf("not closed: %s: %s", readyReason(vm), readyMessage(vm))
	}
	assert.True(t, e.r.HostAnswers.readyAtTerm(e.provider, agentHost, newEnrolment), "the new enrolment activated the term's epoch")
	assert.Equal(t, infravirtrigaudiov1beta1.OperationAttemptOutcomeRetired, closed.Outcome)
	assert.Equal(t, retiredUnknownToFrozenEnrolment, closed.OutcomeReason)
	assert.Equal(t, retires, e.auth.retires.Load(), "closed without a retirement grant")
	effects, err := e.host.Effects()
	require.NoError(t, err)
	for _, ef := range effects {
		assert.NotEqual(t, a.OpID, ef.OpID, "the operation never ran")
	}
}

// TestFencingManager_LedgerRetires: the held-Create message's choice follows
// the host ledger's retirement rules on the host's verified NO_RECORD: a
// stamped attempt continuous with the ledger is one it retires; one stamped
// under another generation or store, or unstamped, is not.
func TestFencingManager_LedgerRetires(t *testing.T) {
	e := newFencingAgentEnv(t)
	ctx := context.Background()
	a, p := e.fencingLostCreate(t)
	vm := e.vm(t)
	ia, _, ok := e.r.identityAttemptFor(ctx, vm, e.provider, e.cli)
	require.True(t, ok)
	poll := e.r.pollSigned(ctx, vm, ia, refOf(p))
	require.True(t, poll.ledger, "a verified answer from a host the ledger drives")
	assert.True(t, e.r.ledgerRetires(ctx, ia, a, p, poll), "stamped and continuous")
	other := p
	other.LedgerGeneration++
	assert.False(t, e.r.ledgerRetires(ctx, ia, a, other, poll), "stamped under another generation")
	other = p
	other.LedgerStoreID = bytes.Repeat([]byte{0xee}, 16)
	assert.False(t, e.r.ledgerRetires(ctx, ia, a, other, poll), "stamped under another store")
	other = p
	other.LedgerStoreID, other.LedgerGeneration = nil, 0
	assert.False(t, e.r.ledgerRetires(ctx, ia, a, other, poll), "unstamped")
	noLedger := poll
	noLedger.ledger = false
	assert.False(t, e.r.ledgerRetires(ctx, ia, a, p, noLedger), "not a host the ledger drives")
}
