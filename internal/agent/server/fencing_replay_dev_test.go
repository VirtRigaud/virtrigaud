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

package server_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/agent/server"
	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// envelopeV3 builds the signed envelope of o under a version 3 operation
// grant at epoch in session c, without sending it: what a manager would
// deliver (and what --dev-grant-capture-dir keeps for a later re-delivery).
func (e *authEnv) envelopeV3(t *testing.T, o *op, epoch *providerv1.Epoch, c []byte) *providerv1.OperationEnvelope {
	t.Helper()
	g := e.grant(o, time.Now(), 0)
	b := &providerv1.GrantBody{}
	require.NoError(t, proto.Unmarshal(g.GetBody(), b))
	b.GrantVersion, b.Epoch, b.AttestationId = grantverify.FencingGrantVersion, epoch, c
	return &providerv1.OperationEnvelope{Request: o.request, Grant: signV3(t, e, b)}
}

// TestFencingServer_GrantReplay: the agent refuses to run an old grant again.
//
//   - Replaying the exact envelope of an operation that completed, while its
//     epoch is still the activated one, is answered from the operation's
//     record: the same task, the completed state, no second effect and no new
//     record in the store.
//   - After a host fence (an activation at a higher epoch), the same replay,
//     and the first delivery of a grant minted before the fence, are refused
//     STALE_EPOCH: nothing is accepted, nothing runs, and no record is made.
func TestFencingServer_GrantReplay(t *testing.T) {
	e := newFencingEnv(t)
	_, c := e.attestV3(t, pAttest, termEpoch(), 1, nil)

	o := e.newOp(kCreate, "vm-1", randID(), 1, createReq("vm-1", nil))
	env := e.envelopeV3(t, o, termEpoch(), c)
	// A second operation's grant is minted now and held back: it is "minted
	// before the fence" and delivered after it.
	held := e.newOp(kCreate, "vm-2", randID(), 1, createReq("vm-2", nil))
	heldEnv := e.envelopeV3(t, held, termEpoch(), c)

	task, err := e.sendEnvelope(o.method, env, nil)
	require.NoError(t, err)
	e.markV3(t, c)
	ref := opstore.OpRef{EnrolmentID: e.pki.Record.EnrolmentID, OpID: o.id.OpID}
	require.Equal(t, providerv1.TaskOutcome_TASK_OUTCOME_SUCCEEDED, e.waitDone(task).GetOutcome())
	require.Equal(t, server.TaskRef(ref), task)
	effects := e.exec.total()
	require.Positive(t, effects)
	position := e.store.Position()

	// Replay of a completed operation's grant: the known final state.
	again, err := e.sendEnvelope(o.method, env, nil)
	require.NoError(t, err, "a replay at the activated epoch is answered from the record")
	assert.Equal(t, task, again, "the same operation, not a new one")
	v, found, err := e.store.Lookup(t.Context(), ref)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, opstore.StateCompleted, v.State)
	assert.Equal(t, effects, e.exec.total(), "the replay ran nothing")
	assert.Equal(t, position, e.store.Position(), "the replay wrote no record")

	// The host fence: an activation at a higher epoch.
	e2 := &providerv1.Epoch{Counter: serverFloor + 9, Holder: nonce(2)}
	wantOutcome(t, e.activateV3(t, c, e2, 2, nil), providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_APPLIED, "")
	position = e.store.Position()

	// The same replay, and the held grant, are now stale.
	_, err = e.sendEnvelope(o.method, env, nil)
	assert.Equal(t, opstore.ReasonStaleEpoch, reasonOf(err), "a replay after the fence: %v", err)
	_, err = e.sendEnvelope(held.method, heldEnv, nil)
	assert.Equal(t, opstore.ReasonStaleEpoch, reasonOf(err), "a grant minted before the fence: %v", err)
	_, found, err = e.store.Lookup(t.Context(), opstore.OpRef{EnrolmentID: e.pki.Record.EnrolmentID, OpID: held.id.OpID})
	require.NoError(t, err)
	assert.False(t, found, "a stale grant makes no operation")
	assert.Equal(t, effects, e.exec.total(), "nothing ran after the fence")
	assert.Equal(t, position, e.store.Position(), "the refusals wrote no record")

	// A grant minted at the new epoch is accepted: the refusal is the epoch's.
	fresh := e.envelopeV3(t, held, e2, c)
	_, err = e.sendEnvelope(held.method, fresh, nil)
	require.NoError(t, err)
}
