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

package operation

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// Placement delete grants at grant version 3 (guards
// verify-admin-placement-*): a Delete of one VM placement, at attempt 1, in
// the host's attestation session, carrying the host action record the host
// verifies before it acts.

var (
	placementOp      = bytesOf(0x0C, IDLen)
	placementBinding = bytesOf(0x9A, IDLen)
	placementSession = bytesOf(0x5A, IDLen)
	placementVM      = "7d1e0000-0000-4000-8000-000000000001"
)

// placementRecord is the host action record of a placement delete of the
// test host's placement.
func placementRecord(pki *testPKI) *providerv1.EALRecord {
	m := jumpRecord(pki)
	m.Payload = &providerv1.EALRecord_HostAction{HostAction: &providerv1.HostAction{Action: grantverify.AdminActionPlacementDelete,
		StoreId: adminStore, PlacementDelete: &providerv1.HostActionPlacementDelete{VmUid: placementVM, BindingId: placementBinding,
			OpId: placementOp, AllowRunning: true, OwnerNamespace: "tenant-a", OwnerName: "web-1", EvidenceDigest: bytesOf(0xE1, 32)}}}
	return m
}

// placementBody makes b a placement delete naming the record blob.
func placementBody(blob *providerv1.SignedBlob) func(*providerv1.GrantBody) {
	return func(b *providerv1.GrantBody) {
		b.Action, b.CeremonyRecordDigest, b.AttestationId = grantverify.AdminActionPlacementDelete, digestOf(blob), placementSession
		b.OpId, b.BindingId, b.VmUid = placementOp, placementBinding, placementVM
		b.Kind, b.Attempt = providerv1.OperationKind_OPERATION_KIND_DELETE, 1
	}
}

// placementCall is a placement delete carrying blob, edited by edit.
func placementCall(t testing.TB, pki *testPKI, blob *providerv1.SignedBlob, edit func(*providerv1.GrantBody)) *providerv1.AdminRequest {
	t.Helper()
	return adminCall(t, pki, blob, func(b *providerv1.GrantBody) {
		placementBody(blob)(b)
		if edit != nil {
			edit(b)
		}
	})
}

// TestAdminGrant_PlacementDeleteVerifies: a placement delete verifies, and
// the verified grant carries the operation, the session and what the
// record says (whether a running VM may be stopped).
func TestAdminGrant_PlacementDeleteVerifies(t *testing.T) {
	pki := ceremonyPKI(t)
	v := ceremonyVerifier(t, pki)
	blob := seal(t, pki, placementRecord(pki))
	got, err := v.VerifyAuthority(adminMethod, placementCall(t, pki, blob, nil), nil)
	require.NoError(t, err)
	a := got.Admin
	require.NotNil(t, a)
	assert.Equal(t, grantverify.AdminActionPlacementDelete, a.Action)
	require.NotNil(t, a.Operation)
	assert.Equal(t, placementOp, a.Operation.OpID)
	assert.Equal(t, placementBinding, a.Operation.BindingID)
	assert.Equal(t, placementVM, a.Operation.VMUID)
	assert.Equal(t, providerv1.OperationKind_OPERATION_KIND_DELETE, a.Operation.Kind)
	assert.Equal(t, uint64(1), a.Operation.Attempt)
	assert.Equal(t, placementSession, a.Session)
	assert.Equal(t, digestOf(blob), a.RecordDigest)
	require.NotNil(t, a.PlacementDelete)
	assert.True(t, a.PlacementDelete.AllowRunning)
	assert.Equal(t, bytesOf(0xE1, 32), a.PlacementDelete.EvidenceDigest)
	assert.True(t, grantverify.AdminNamesOperation(a.Action))
	assert.False(t, grantverify.OperationAdminAction(a.Action), "a placement delete is not an operation action")

	// whenRunning Refuse: the record does not allow a running VM.
	m := placementRecord(pki)
	m.GetHostAction().GetPlacementDelete().AllowRunning = false
	refuse := seal(t, pki, m)
	got, err = v.VerifyAuthority(adminMethod, placementCall(t, pki, refuse, nil), nil)
	require.NoError(t, err)
	assert.False(t, got.Admin.PlacementDelete.AllowRunning)
}

// TestAdminGrant_PlacementDeleteBodyRefusals: every body rule of a
// placement delete refuses on its own; every other administrative action
// still refuses an attestation session.
func TestAdminGrant_PlacementDeleteBodyRefusals(t *testing.T) {
	pki := ceremonyPKI(t)
	v := ceremonyVerifier(t, pki)
	blob := seal(t, pki, placementRecord(pki))
	for name, tc := range map[string]struct {
		edit func(*providerv1.GrantBody)
		rule Rule
	}{
		"not a Delete":        {func(b *providerv1.GrantBody) { b.Kind = providerv1.OperationKind_OPERATION_KIND_POWER_OFF }, RuleFieldNotForKind},
		"attempt 2":           {func(b *providerv1.GrantBody) { b.Attempt = 2 }, RuleFieldNotForKind},
		"no attempt":          {func(b *providerv1.GrantBody) { b.Attempt = 0 }, RuleCounterZero},
		"no session":          {func(b *providerv1.GrantBody) { b.AttestationId = nil }, RuleMalformedField},
		"short session":       {func(b *providerv1.GrantBody) { b.AttestationId = bytesOf(1, 15) }, RuleMalformedField},
		"no record digest":    {func(b *providerv1.GrantBody) { b.CeremonyRecordDigest = nil }, grantverify.RuleAdminRecord},
		"short record digest": {func(b *providerv1.GrantBody) { b.CeremonyRecordDigest = bytesOf(1, 31) }, grantverify.RuleAdminRecord},
		"no op_id":            {func(b *providerv1.GrantBody) { b.OpId = nil }, RuleMalformedField},
		"no VM":               {func(b *providerv1.GrantBody) { b.VmUid = "" }, RuleMalformedField},
		"intent digest":       {func(b *providerv1.GrantBody) { b.IntentDigest = bytesOf(1, 32) }, RuleFieldNotForKind},
	} {
		_, err := v.VerifyAuthority(adminMethod, placementCall(t, pki, blob, tc.edit), nil)
		require.Error(t, err, name)
		assert.Equal(t, tc.rule, ruleOf(t, err), name)
	}
	// Every other administrative action names no session.
	for _, action := range []string{grantverify.AdminActionQuarantine, grantverify.AdminActionOperationRelease,
		grantverify.AdminActionOperationReinspect} {
		_, err := v.VerifyAuthority(adminMethod, adminCall(t, pki, nil, func(b *providerv1.GrantBody) {
			if action != grantverify.AdminActionQuarantine {
				operationBody(action)(b)
			}
			b.Action, b.AttestationId = action, placementSession
		}), nil)
		require.Error(t, err, action)
		assert.Equal(t, RuleFieldNotForKind, ruleOf(t, err), action)
	}
	jump := seal(t, pki, jumpRecord(pki))
	_, err := v.VerifyAuthority(adminMethod, jumpCall(t, pki, jump, func(b *providerv1.GrantBody) { b.AttestationId = placementSession }), nil)
	require.Error(t, err, "a jump approval with a session")
	assert.Equal(t, RuleFieldNotForKind, ruleOf(t, err))
}

// TestAdminGrant_PlacementDeleteRecordRefusals: the host refuses a
// placement delete whose host action record does not name exactly the
// grant's operation and placement, or carries a field of another action;
// a record of another action, or none, is refused too.
func TestAdminGrant_PlacementDeleteRecordRefusals(t *testing.T) {
	pki := ceremonyPKI(t)
	v := ceremonyVerifier(t, pki)
	refused := func(name string, req *providerv1.AdminRequest) {
		t.Helper()
		_, err := v.VerifyAuthority(adminMethod, req, nil)
		require.Error(t, err, name)
		assert.Equal(t, grantverify.RuleAdminRecord, ruleOf(t, err), name)
	}
	blob := seal(t, pki, placementRecord(pki))
	noRecord := placementCall(t, pki, blob, nil)
	noRecord.AuthorityRecord = nil
	refused("the record is missing", noRecord)
	refused("a jump approval's record", placementCall(t, pki, seal(t, pki, jumpRecord(pki)), nil))
	for name, edit := range map[string]func(*providerv1.EALRecord){
		"another action":       func(m *providerv1.EALRecord) { m.GetHostAction().Action = grantverify.AdminActionJumpApproval },
		"no placement":         func(m *providerv1.EALRecord) { m.GetHostAction().PlacementDelete = nil },
		"another op_id":        func(m *providerv1.EALRecord) { m.GetHostAction().GetPlacementDelete().OpId = bytesOf(1, 16) },
		"another VM":           func(m *providerv1.EALRecord) { m.GetHostAction().GetPlacementDelete().VmUid = "vm-other" },
		"another binding":      func(m *providerv1.EALRecord) { m.GetHostAction().GetPlacementDelete().BindingId = bytesOf(1, 16) },
		"no evidence digest":   func(m *providerv1.EALRecord) { m.GetHostAction().GetPlacementDelete().EvidenceDigest = nil },
		"long owner namespace": func(m *providerv1.EALRecord) { m.GetHostAction().GetPlacementDelete().OwnerNamespace = string(bytesOf('n', 64)) },
		"long owner name":      func(m *providerv1.EALRecord) { m.GetHostAction().GetPlacementDelete().OwnerName = string(bytesOf('n', 254)) },
		"a target counter":     func(m *providerv1.EALRecord) { m.GetHostAction().TargetCounter = adminCounter },
		"an operation": func(m *providerv1.EALRecord) {
			m.GetHostAction().Operation = &providerv1.HostActionOperation{OpId: placementOp}
		},
		"a finished record":   func(m *providerv1.EALRecord) { m.GetHostAction().Finished = true },
		"another store":       func(m *providerv1.EALRecord) { m.GetHostAction().StoreId = bytesOf(2, 16) },
		"another host":        func(m *providerv1.EALRecord) { m.HostId = "host-b" },
		"another enrolment":   func(m *providerv1.EALRecord) { m.EnrolmentId = bytesOf(2, 16) },
		"another request":     func(m *providerv1.EALRecord) { m.RequestUid = "req-other" },
		"another spec digest": func(m *providerv1.EALRecord) { m.SpecDigest = bytesOf(2, 32) },
		"another generation":  func(m *providerv1.EALRecord) { m.AuthorityGeneration = ceremonyGen - 1 },
	} {
		m := placementRecord(pki)
		edit(m)
		refused(name, placementCall(t, pki, seal(t, pki, m), nil))
	}
	// A record digest that is not the carried record's.
	refused("another record's digest", placementCall(t, pki, blob, func(b *providerv1.GrantBody) { b.CeremonyRecordDigest = bytesOf(1, 32) }))
	// A broken signature.
	bad := proto.CloneOf(blob)
	bad.Signature = append([]byte(nil), blob.GetSignature()...)
	bad.Signature[len(bad.Signature)-1] ^= 0x01
	refused("a broken signature", placementCall(t, pki, bad, nil))
	// A jump approval whose record also names a placement.
	jm := jumpRecord(pki)
	jm.GetHostAction().PlacementDelete = placementRecord(pki).GetHostAction().GetPlacementDelete()
	refused("a jump approval naming a placement", jumpCall(t, pki, seal(t, pki, jm), nil))
}

// TestAdminGrant_PlacementDeleteMint: a minted placement delete verifies; a
// minted one without its session or record is refused by the minter.
func TestAdminGrant_PlacementDeleteMint(t *testing.T) {
	ctx := context.Background()
	pki := ceremonyPKI(t)
	v := ceremonyVerifier(t, pki)
	blob := seal(t, pki, placementRecord(pki))
	r := AdminMintRequest{ProviderUID: testProviderUID, TargetNamespace: "tenant-a", HostID: testHostID, EnrolmentID: testEnrolment,
		Epoch: Epoch{Counter: adminCounter, Holder: bytesOf(0xC9, IDLen)}, EALSeq: 7, Action: grantverify.AdminActionPlacementDelete,
		RequestUID: adminRequestID, SpecDigest: adminSpec, StoreID: adminStore, IssuedAt: testEpoch, RecordDigest: digestOf(blob),
		AttestationID: placementSession, Operation: &grantverify.AdminOperation{OpID: placementOp, BindingID: placementBinding,
			VMUID: placementVM, Kind: providerv1.OperationKind_OPERATION_KIND_DELETE, Attempt: 1}}
	g, err := MintAdminGrant(ctx, pki, r)
	require.NoError(t, err)
	got, err := v.VerifyAuthority(adminMethod, &providerv1.AdminRequest{TargetHostId: testHostID, AnswerNonce: bytesOf(1, 16), Grant: g,
		AuthorityRecord: blob}, nil)
	require.NoError(t, err)
	assert.Equal(t, placementSession, got.Admin.Session)

	noSession := r
	noSession.AttestationID = nil
	_, err = MintAdminGrant(ctx, pki, noSession)
	require.Error(t, err, "a placement delete without a session is never signed")
	noRecord := r
	noRecord.RecordDigest = nil
	_, err = MintAdminGrant(ctx, pki, noRecord)
	require.Error(t, err, "a placement delete without its record is never signed")
}
