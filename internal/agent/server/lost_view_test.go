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
