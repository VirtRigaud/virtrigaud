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
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/projectbeskar/virtrigaud/internal/agent/answer"
	"github.com/projectbeskar/virtrigaud/internal/agent/clockfloor"
	"github.com/projectbeskar/virtrigaud/internal/agent/executor"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/agent/server"
	"github.com/projectbeskar/virtrigaud/internal/agent/trust/trusttest"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
	"github.com/projectbeskar/virtrigaud/internal/operation/signtest"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// Placement deletes at the agent's server (development builds): an
// approved placement delete, delivered by HostAuthority Admin to a host in
// fencing mode, admits an ordinary Delete with the manager's op_id, which
// the runner runs to the VM tombstone.

// placementExec is the environment's executor that also runs a Delete
// without its request bytes (as the Cloud Hypervisor executor does) and
// holds a VM (executor.VMHolder): a running VM is its VMM.
type placementExec struct{ *testExec }

func (placementExec) RunsWithoutRequest(k providerv1.OperationKind) bool {
	return k != providerv1.OperationKind_OPERATION_KIND_CREATE
}

func (p placementExec) HoldVM(_ context.Context, vm string) (func(), bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return func() {}, p.running[vm], nil
}

var (
	_ executor.VMHolder        = placementExec{}
	_ executor.RequestOptional = placementExec{}
)

// newPlacementEnv is newFencingEnv whose store runs on placementExec.
func newPlacementEnv(t *testing.T) *authEnv {
	t.Helper()
	p := trusttest.NewWithRecord(t, func(r *hostidentity.Record) { r.Mode, r.FenceFloor = hostidentity.ModeFencing, serverFloor })
	off := &atomic.Int64{}
	var floor *clockfloor.Floor
	withFloor := func(o *server.Options) {
		var err error
		floor, err = clockfloor.Open(context.Background(), clockfloor.Config{Store: &clockfloor.MemStore{}, FirstUse: true,
			Corroborated: true, Raw: rawOf{o.ChallengeClock}, BootID: fixedBoot{}, TimeNS: noTimeNS{},
			Wall: grantverify.ClockFunc(func() time.Time { return time.Now().Add(time.Duration(off.Load())) })})
		require.NoError(t, err)
		o.Clock = floor
	}
	e := newAuthEnvPKI(t, p, func(o *opstore.Options) {
		o.Fencing = true
		x, ok := o.Executor.(*testExec)
		require.True(t, ok, "the environment's executor")
		o.Executor = placementExec{x}
	}, withFloor)
	e.floor, e.wallOff = floor, off
	return e
}

// markV3 raises the ledger mark of session c to the store's position.
func (e *authEnv) markV3(t *testing.T, c []byte) {
	t.Helper()
	l := e.store.Position()
	mb := commonV3(e, providerv1.GrantKind_GRANT_KIND_LEDGER_MARK, termEpoch())
	mb.Ledger, mb.AttestationId = &providerv1.LedgerPosition{StoreId: l.StoreID[:], Seq: l.Seq, Head: l.Head[:]}, c
	resp, err := e.ha.LedgerMark(ctx(t), &providerv1.LedgerMarkRequest{TargetHostId: trusttest.HostName, AnswerNonce: nonce(0x34),
		Grant: signV3(t, e, mb)})
	require.NoError(t, err)
	a := &providerv1.AuthorityAnswer{}
	verifyBlob(t, e.opsEnv, resp.GetHostAnswer(), answer.BodyTypeAuthorityAnswer, a)
	require.Contains(t, []providerv1.AuthorityOutcome{providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_APPLIED,
		providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_ALREADY_APPLIED}, a.GetOutcome(), "ledger mark: %v", a)
}

// placementRecord is the host action record of a placement delete of the
// environment's host for request uid: op_id op of (vm, binding).
func placementRecord(e *authEnv, s *signtest.Signer, uid string, store, op []byte, vm string, binding []byte,
	allowRunning bool) *providerv1.EALRecord {
	m := jumpApprovalRecord(e, s, uid, store, 0)
	m.Payload = &providerv1.EALRecord_HostAction{HostAction: &providerv1.HostAction{Action: grantverify.AdminActionPlacementDelete,
		StoreId: store, PlacementDelete: &providerv1.HostActionPlacementDelete{VmUid: vm, BindingId: binding, OpId: op,
			AllowRunning: allowRunning, OwnerNamespace: "ns", OwnerName: "vm", EvidenceDigest: make([]byte, 32)}}}
	return m
}

// placementCase is one placement delete of the environment's placement.
type placementCase struct {
	e     *authEnv
	s     *signtest.Signer
	c     []byte
	store []byte
	vm    string
	b     []byte
}

// send delivers a placement delete of request uid, op_id op, whose record
// allows a running VM when allow; rec and grant adjust the record and the
// grant body first. It returns the answer and the record's digest.
func (p placementCase) send(t *testing.T, uid string, op []byte, allow bool, rec func(*providerv1.EALRecord),
	grant func(*providerv1.GrantBody)) (*providerv1.AuthorityAnswer, []byte) {
	t.Helper()
	m := placementRecord(p.e, p.s, uid, p.store, op, p.vm, p.b, allow)
	if rec != nil {
		rec(m)
	}
	blob := sealRecord(t, p.s, m)
	d := sha256.Sum256(blob.GetBody())
	a := p.e.adminV3(t, p.s, grantverify.AdminActionPlacementDelete, uid, termEpoch(), p.store, blob, func(b *providerv1.GrantBody) {
		b.OpId, b.BindingId, b.VmUid, b.AttestationId = op, p.b, p.vm, p.c
		b.Kind, b.Attempt = providerv1.OperationKind_OPERATION_KIND_DELETE, 1
		if grant != nil {
			grant(b)
		}
	})
	return a, d[:]
}

// TestFencingServer_AdminPlacementDelete: a placement delete of a running
// VM whose request does not allow it is NOT_APPLICABLE vm_running (nothing
// recorded); a record that does not name the grant's operation, another
// session or another binding is refused; one that allows a running VM is
// APPLIED, the runner runs the Delete plan, and the host answers the
// placement DELETED with delete_op_id the minted op_id; a replay is
// ALREADY_APPLIED and another op_id for the request REQUEST_CONSUMED.
func TestFencingServer_AdminPlacementDelete(t *testing.T) {
	e := newPlacementEnv(t)
	_, c := e.attestV3(t, pAttest, termEpoch(), 1, nil)
	s := ceremonySigner(t, e, e.grants.AuthorityGeneration())
	l := e.store.Position()
	p := placementCase{e: e, s: s, c: c, store: l.StoreID[:], vm: "vm-1", b: randID()}
	o := e.newOp(kCreate, p.vm, p.b, 1, createReq(p.vm, nil))
	require.NoError(t, e.sendV3(t, o, termEpoch(), c))
	e.markV3(t, c)
	require.Equal(t, providerv1.TaskOutcome_TASK_OUTCOME_SUCCEEDED,
		e.waitDone(server.TaskRef(opstore.OpRef{EnrolmentID: o.id.EnrolmentID, OpID: o.id.OpID})).GetOutcome())
	e.exec.mu.Lock()
	require.True(t, e.exec.running[p.vm], "the VM runs")
	e.exec.mu.Unlock()

	refused := providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED
	op := randID()
	// whenRunning Refuse: nothing is recorded.
	a, _ := p.send(t, "req-pd", op, false, nil, nil)
	wantOutcome(t, a, providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_NOT_APPLICABLE, opstore.ReasonVMRunning)
	assert.Equal(t, op, a.GetOpId())
	assert.Equal(t, providerv1.OperationRecordState_OPERATION_RECORD_STATE_NO_RECORD, a.GetOpState())
	_, found, err := e.store.Lookup(t.Context(), opstore.OpRef{EnrolmentID: e.pki.Record.EnrolmentID, OpID: op})
	require.NoError(t, err)
	assert.False(t, found, "a refused placement delete records nothing")

	// The record names another op_id than the grant.
	a, _ = p.send(t, "req-pd", op, true, func(m *providerv1.EALRecord) { m.GetHostAction().GetPlacementDelete().OpId = randID() }, nil)
	wantOutcome(t, a, refused, answer.ReasonGrantInvalid)
	// Another session.
	a, _ = p.send(t, "req-pd", op, true, nil, func(b *providerv1.GrantBody) { b.AttestationId = nonce(0x55) })
	wantOutcome(t, a, refused, answer.ReasonStaleAttestation)
	// Another binding (in the grant and its record).
	q := p
	q.b = randID()
	a, _ = q.send(t, "req-pd", op, true, nil, nil)
	wantOutcome(t, a, refused, opstore.ReasonVMBindingStale)
	// An action this agent does not implement.
	a, _ = p.send(t, "req-pd", op, true, nil, func(b *providerv1.GrantBody) { b.Action = "placement_purge" })
	wantOutcome(t, a, refused, answer.ReasonGrantInvalid)

	// The state filesystem admits no new operation: the closed reason set has
	// no reason of its own for it, and the host's log names it.
	disk, ok := e.storeOpts.StateDisk.(*stateDisk)
	require.True(t, ok)
	for state, why := range map[int32]string{diskLow: "STATE_DISK_LOW", diskFails: "state_disk_not_measured"} {
		disk.state.Store(state)
		a, _ = p.send(t, "req-pd", op, true, nil, nil)
		wantOutcome(t, a, refused, answer.ReasonStoreFull)
		assert.Contains(t, strings.Join(e.logs.all(), "\n"), `"reason"="`+why+`"`)
	}
	disk.state.Store(diskPlenty)

	// whenRunning Stop: admitted, run, deleted.
	a, digest := p.send(t, "req-pd", op, true, nil, nil)
	wantOutcome(t, a, providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_APPLIED, "")
	assert.Equal(t, op, a.GetOpId())
	assert.Equal(t, providerv1.OperationRecordState_OPERATION_RECORD_STATE_ACCEPTED, a.GetOpState())
	e.markV3(t, c)
	ref := opstore.OpRef{EnrolmentID: e.pki.Record.EnrolmentID, OpID: op}
	require.Equal(t, providerv1.TaskOutcome_TASK_OUTCOME_SUCCEEDED, e.waitDone(server.TaskRef(ref)).GetOutcome())
	v, found, err := e.store.Lookup(t.Context(), ref)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, digest, v.IntentDigest, "the operation names its host action record")
	assert.Equal(t, kDelete, v.Kind)

	resp, err := e.client().Describe(ctx(t), &providerv1.DescribeRequest{Owner: ownerOf(p.vm), TargetHostId: trusttest.HostName,
		AnswerNonce: nonce(0x61), BindingId: p.b})
	require.NoError(t, err)
	va := &providerv1.VMAnswer{}
	verifyBlob(t, e.opsEnv, resp.GetHostAnswer(), answer.BodyTypeVMAnswer, va)
	assert.Equal(t, providerv1.VMPresence_VM_PRESENCE_DELETED, va.GetPresence())
	assert.True(t, bytes.Equal(op, va.GetDeleteOpId()), "delete_op_id is the minted op_id")

	// A replay is answered from the operation; another op_id is refused.
	a, _ = p.send(t, "req-pd", op, true, nil, nil)
	wantOutcome(t, a, providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_ALREADY_APPLIED, "")
	assert.Equal(t, providerv1.OperationRecordState_OPERATION_RECORD_STATE_COMPLETED, a.GetOpState())
	a, _ = p.send(t, "req-pd", randID(), true, nil, nil)
	wantOutcome(t, a, refused, opstore.ReasonRequestConsumed)
	e.exec.mu.Lock()
	assert.Equal(t, 1, e.exec.effects[hex.EncodeToString(op)+"/destroy"], "the Delete ran once")
	e.exec.mu.Unlock()
}

// TestFencingServer_AdminPlacementDeleteNeedsAdministrator: an authority
// that does not admit placement deletes refuses one store_busy and changes
// nothing.
func TestFencingServer_AdminPlacementDeleteNeedsAdministrator(t *testing.T) {
	e := newFencingEnv(t, func(o *server.Options) { o.Authority = adminOnly{o.Authority} })
	_, c := e.attestV3(t, pAttest, termEpoch(), 1, nil)
	s := ceremonySigner(t, e, e.grants.AuthorityGeneration())
	l := e.store.Position()
	p := placementCase{e: e, s: s, c: c, store: l.StoreID[:], vm: "vm-1", b: randID()}
	a, _ := p.send(t, "req-pd", randID(), true, nil, nil)
	wantOutcome(t, a, providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED, answer.ReasonStoreBusy)
}

// adminOnly is an Authority without server.PlacementAdministrator.
type adminOnly struct{ server.Authority }
