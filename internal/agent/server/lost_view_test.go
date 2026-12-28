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

package server_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/agent/answer"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/agent/server"
	"github.com/projectbeskar/virtrigaud/internal/agent/trust/trusttest"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// loseStore closes the store's database as a failed write does, and gives the
// fake agent the view the store remembers. The agent's trust state stays what
// it was: that of a request that read it just before the loss.
func (e *authEnv) loseStore() {
	e.t.Helper()
	e.store.Journal().Quarantine(journal.LostIOError, "test")
	v, err := e.store.AnswerHostView(e.t.Context(), 0)
	require.NoError(e.t, err)
	require.Equal(e.t, journal.LostIOError, v.Lost)
	e.agent.mu.Lock()
	e.agent.view = v
	e.agent.mu.Unlock()
}

// TestLostView_NeverSignedAsCurrent: a request that read READY just before the
// store was lost is answered QUARANTINED with the reason, not READY at the
// position the store remembers. The reports made from the store's records are
// not repeated: the pools are not ready with nothing counted, and the residue is
// not measured.
func TestLostView_NeverSignedAsCurrent(t *testing.T) {
	e := newEnvWith(t, server.Throttle{}, func(o *server.Options) {
		o.Storage = storageFunc(func() server.StorageState { return server.StorageState{Pools: reportedPools()} })
		o.Residue = residueFunc(oneTombstonedTAP)
	})
	e.agent.mu.Lock()
	e.agent.view.Lost = journal.LostIOError
	e.agent.mu.Unlock()
	info, err := providerv1.NewProviderClient(e.dial(e.provider(), 0)).GetHostInfo(ctx(t),
		&providerv1.GetHostInfoRequest{AnswerNonce: nonce(3), StorageVersion: 1, ResidueVersion: 1})
	require.NoError(t, err)
	a := verifyAnswer(t, e, info.GetHostAnswer())
	assert.Equal(t, providerv1.AgentState_AGENT_STATE_QUARANTINED, a.GetContext().GetAgentState())
	assert.Equal(t, string(journal.LostIOError), a.GetContext().GetStateReason())
	require.Len(t, a.GetStorage().GetPools(), 2)
	for i, p := range a.GetStorage().GetPools() {
		want := &providerv1.StoragePoolState{Name: reportedPools()[i].GetName(),
			State: providerv1.StoragePoolReadiness_STORAGE_POOL_READINESS_NOT_READY, Reason: hostidentity.StoragePoolRecovering}
		assert.True(t, proto.Equal(want, p), "pool %v", p)
	}
	assert.Equal(t, providerv1.ResidueReportState_RESIDUE_REPORT_STATE_NOT_MEASURED, a.GetResidue().GetState())
	assert.Empty(t, a.GetResidue().GetPlacements())
}

// TestLostView_Authority: after the loss a challenge is refused as quarantined,
// signed, also when the request read its trust state just before. The answer to
// an authority grant stays unsigned: the manager takes a signed QUARANTINED
// there as proof about the grant's operation or request.
func TestLostView_Authority(t *testing.T) {
	e := newAuthEnv(t)
	c := e.challenge(t, pAttest).GetChallengeNonce()
	g := e.attestGrant(t, c, e.store.Position(), nil)
	e.loseStore()
	ch := e.challenge(t, pAttest)
	assert.Empty(t, ch.GetChallengeNonce())
	assert.Equal(t, answer.NotIssuedQuarantined, ch.GetNotIssuedReason())
	assert.Equal(t, providerv1.AgentState_AGENT_STATE_QUARANTINED, ch.GetContext().GetAgentState())
	resp, err := e.ha.Attest(ctx(t), &providerv1.AttestRequest{TargetHostId: trusttest.HostName, AnswerNonce: nonce(0x32), Grant: g})
	require.NoError(t, err)
	assert.Nil(t, resp.GetHostAnswer())

	e.agent.set(providerv1.AgentState_AGENT_STATE_QUARANTINED, string(journal.LostIOError))
	_, err = e.send(e.newOp(kCreate, "vm-1", randID(), 1, createReq("vm-1", nil)))
	assert.Equal(t, opstore.ReasonQuarantined, reasonOf(err))
}

// authorityCall delivers a grant to one HostAuthority method.
type authorityCall struct {
	name string
	send func() (*providerv1.AuthorityResponse, error)
}

// unsignedAfterLoss delivers each call before the loss, when it is answered
// signed whatever is decided, and after it, when it is not: with the trust
// state of a request that read READY just before, and with QUARANTINED.
func (e *authEnv) unsignedAfterLoss(calls []authorityCall) {
	e.t.Helper()
	for _, c := range calls {
		resp, err := c.send()
		require.NoError(e.t, err, c.name)
		require.NotNil(e.t, resp.GetHostAnswer(), "%s: no signed answer from a healthy store", c.name)
	}
	st, _ := e.store.Journal().State()
	require.NotEqual(e.t, journal.StateLost, st, "a call quarantined the store")
	e.loseStore()
	for _, state := range []providerv1.AgentState{providerv1.AgentState_AGENT_STATE_READY, providerv1.AgentState_AGENT_STATE_QUARANTINED} {
		reason := ""
		if state == providerv1.AgentState_AGENT_STATE_QUARANTINED {
			reason = string(journal.LostIOError)
		}
		e.agent.set(state, reason)
		for _, c := range calls {
			resp, err := c.send()
			require.NoError(e.t, err, c.name)
			assert.Nil(e.t, resp.GetHostAnswer(), "%s, agent state %s", c.name, state)
		}
	}
	// The host itself is still answered for, signed.
	info, err := e.client().GetHostInfo(ctx(e.t), &providerv1.GetHostInfoRequest{AnswerNonce: nonce(5)})
	require.NoError(e.t, err)
	require.NotNil(e.t, info.GetHostAnswer())
}

// TestLostView_AuthorityGrantsUnsigned: no authority grant of the host ledger
// protocol is answered signed after the loss.
func TestLostView_AuthorityGrantsUnsigned(t *testing.T) {
	e := newAuthEnvWith(t, nil, func(o *server.Options) { o.AnswersPerSecond, o.AnswerBurst = 1000, 1000 })
	c := e.attestAt(t)
	pos := e.store.Position()
	attest := e.attestGrant(t, c, pos, nil)
	mark := e.ledgerMarkGrant(t, c, pos, nil)
	retire := e.retireGrant(t, e.newOp(kCreate, "vm-1", randID(), 1, createReq("vm-1", nil)), c, nil)
	e.unsignedAfterLoss([]authorityCall{
		{"Attest", func() (*providerv1.AuthorityResponse, error) {
			return e.ha.Attest(ctx(t), &providerv1.AttestRequest{TargetHostId: trusttest.HostName, AnswerNonce: nonce(0x32), Grant: attest})
		}},
		{"LedgerMark", func() (*providerv1.AuthorityResponse, error) {
			return e.ha.LedgerMark(ctx(t), &providerv1.LedgerMarkRequest{TargetHostId: trusttest.HostName, AnswerNonce: nonce(0x33), Grant: mark})
		}},
		{"RetireIfUnknown", func() (*providerv1.AuthorityResponse, error) {
			return e.ha.RetireIfUnknown(ctx(t), &providerv1.RetireIfUnknownRequest{TargetHostId: trusttest.HostName, AnswerNonce: nonce(0x36), Grant: retire})
		}},
	})
}
