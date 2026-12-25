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
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// The host action record of an operation_release: a release that carries one
// says that the operation's VirtualMachine is gone, and only then may the
// host end an operation that is not held with its outcome unknown (guard
// verify-admin-release-record).

// releaseRecord is the host action record of a release of the operation
// operationBody names, of a VirtualMachine that is gone.
func releaseRecord(pki *testPKI) *providerv1.EALRecord {
	m := jumpRecord(pki)
	m.Payload = &providerv1.EALRecord_HostAction{HostAction: &providerv1.HostAction{Action: grantverify.AdminActionOperationRelease,
		StoreId: adminStore, Operation: &providerv1.HostActionOperation{OpId: bytesOf(0x0A, IDLen), BindingId: bytesOf(0x0B, IDLen),
			VmUid: "vm-uid-1", Kind: providerv1.OperationKind_OPERATION_KIND_POWER_ON, Attempt: 3,
			ResidueAnswerDigest: bytesOf(0xE1, 32), ResidueVerifiedAt: timestamppb.New(testEpoch.Add(-time.Minute)),
			OperationAnswerDigest: bytesOf(0xE2, 32), OperationVerifiedAt: timestamppb.New(testEpoch.Add(-time.Minute))}}}
	return m
}

// releaseCall is a release naming and carrying blob, edited by edit.
func releaseCall(t testing.TB, pki *testPKI, blob *providerv1.SignedBlob, edit func(*providerv1.GrantBody)) *providerv1.AdminRequest {
	t.Helper()
	return adminCall(t, pki, blob, func(b *providerv1.GrantBody) {
		operationBody(grantverify.AdminActionOperationRelease)(b)
		b.CeremonyRecordDigest = digestOf(blob)
		if edit != nil {
			edit(b)
		}
	})
}

// TestAdminGrant_ReleaseRecordVerifies: a release that carries the record of
// a gone VirtualMachine's operation verifies, minted too, and says so; a
// reinspection never carries one.
func TestAdminGrant_ReleaseRecordVerifies(t *testing.T) {
	pki := ceremonyPKI(t)
	v := ceremonyVerifier(t, pki)
	blob := seal(t, pki, releaseRecord(pki))
	got, err := v.VerifyAuthority(adminMethod, releaseCall(t, pki, blob, nil), nil)
	require.NoError(t, err)
	require.NotNil(t, got.Admin)
	assert.True(t, got.Admin.VMGone)
	assert.Equal(t, digestOf(blob), got.Admin.RecordDigest)
	assert.Equal(t, bytesOf(0x0A, IDLen), got.Admin.Operation.OpID)
	assert.Nil(t, got.Admin.Session)

	g, err := MintAdminGrant(context.Background(), pki, AdminMintRequest{ProviderUID: testProviderUID, TargetNamespace: "tenant-a",
		HostID: testHostID, EnrolmentID: testEnrolment, Epoch: Epoch{Counter: adminCounter, Holder: bytesOf(0xC9, IDLen)}, EALSeq: 7,
		Action: grantverify.AdminActionOperationRelease, RequestUID: adminRequestID, SpecDigest: adminSpec, StoreID: adminStore,
		IssuedAt: testEpoch, RecordDigest: digestOf(blob), Operation: &grantverify.AdminOperation{OpID: bytesOf(0x0A, IDLen),
			BindingID: bytesOf(0x0B, IDLen), VMUID: "vm-uid-1", Kind: providerv1.OperationKind_OPERATION_KIND_POWER_ON, Attempt: 3}})
	require.NoError(t, err)
	got, err = v.VerifyAuthority(adminMethod, &providerv1.AdminRequest{TargetHostId: testHostID, AnswerNonce: bytesOf(1, 16), Grant: g,
		AuthorityRecord: blob}, nil)
	require.NoError(t, err)
	assert.True(t, got.Admin.VMGone)

	_, err = v.VerifyAuthority(adminMethod, releaseCall(t, pki, blob, func(b *providerv1.GrantBody) {
		b.Action = grantverify.AdminActionOperationReinspect
	}), nil)
	require.Error(t, err)
	assert.Equal(t, RuleFieldNotForKind, ruleOf(t, err))
}

// TestAdminGrant_ReleaseRecordRefusals: a record that does not name exactly
// the grant's operation, that does not name the host's signed answers of a
// gone VirtualMachine (the record of an existing one's attempt), or that is
// another action's or request's, refuses the whole release.
func TestAdminGrant_ReleaseRecordRefusals(t *testing.T) {
	pki := ceremonyPKI(t)
	v := ceremonyVerifier(t, pki)
	refused := func(name string, req *providerv1.AdminRequest) {
		t.Helper()
		_, err := v.VerifyAuthority(adminMethod, req, nil)
		require.Error(t, err, name)
		assert.Equal(t, grantverify.RuleAdminRecord, ruleOf(t, err), name)
	}
	blob := seal(t, pki, releaseRecord(pki))
	missing := releaseCall(t, pki, blob, nil)
	missing.AuthorityRecord = nil
	refused("the record is missing", missing)
	refused("the grant names no record", releaseCall(t, pki, blob, func(b *providerv1.GrantBody) { b.CeremonyRecordDigest = nil }))
	refused("a short digest", releaseCall(t, pki, blob, func(b *providerv1.GrantBody) { b.CeremonyRecordDigest = bytesOf(1, 31) }))
	refused("another record's digest", releaseCall(t, pki, blob, func(b *providerv1.GrantBody) { b.CeremonyRecordDigest = bytesOf(1, 32) }))
	refused("a placement delete's record", releaseCall(t, pki, seal(t, pki, placementRecord(pki)), nil))
	op := func(m *providerv1.EALRecord) *providerv1.HostActionOperation { return m.GetHostAction().GetOperation() }
	for name, edit := range map[string]func(*providerv1.EALRecord){
		"a reinspection's record": func(m *providerv1.EALRecord) { m.GetHostAction().Action = grantverify.AdminActionOperationReinspect },
		"no operation":            func(m *providerv1.EALRecord) { m.GetHostAction().Operation = nil },
		"another op_id":           func(m *providerv1.EALRecord) { op(m).OpId = bytesOf(1, 16) },
		"another binding":         func(m *providerv1.EALRecord) { op(m).BindingId = bytesOf(1, 16) },
		"another VM":              func(m *providerv1.EALRecord) { op(m).VmUid = "vm-other" },
		"another kind":            func(m *providerv1.EALRecord) { op(m).Kind = providerv1.OperationKind_OPERATION_KIND_DELETE },
		"another attempt":         func(m *providerv1.EALRecord) { op(m).Attempt = 4 },
		"an existing VirtualMachine's attempt": func(m *providerv1.EALRecord) {
			op(m).ResidueAnswerDigest, op(m).ResidueVerifiedAt, op(m).OperationAnswerDigest, op(m).OperationVerifiedAt = nil, nil, nil, nil
		},
		"no residue answer":     func(m *providerv1.EALRecord) { op(m).ResidueAnswerDigest = nil },
		"no residue time":       func(m *providerv1.EALRecord) { op(m).ResidueVerifiedAt = nil },
		"no operation answer":   func(m *providerv1.EALRecord) { op(m).OperationAnswerDigest = nil },
		"no operation time":     func(m *providerv1.EALRecord) { op(m).OperationVerifiedAt = nil },
		"a zero operation time": func(m *providerv1.EALRecord) { op(m).OperationVerifiedAt = &timestamppb.Timestamp{} },
		"a target counter":      func(m *providerv1.EALRecord) { m.GetHostAction().TargetCounter = adminCounter },
		"a placement too": func(m *providerv1.EALRecord) {
			m.GetHostAction().PlacementDelete = placementRecord(pki).GetHostAction().GetPlacementDelete()
		},
		"a finished record":   func(m *providerv1.EALRecord) { m.GetHostAction().Finished = true },
		"another store":       func(m *providerv1.EALRecord) { m.GetHostAction().StoreId = bytesOf(2, 16) },
		"another host":        func(m *providerv1.EALRecord) { m.HostId = "host-b" },
		"another enrolment":   func(m *providerv1.EALRecord) { m.EnrolmentId = bytesOf(2, 16) },
		"another request":     func(m *providerv1.EALRecord) { m.RequestUid = "req-other" },
		"another spec digest": func(m *providerv1.EALRecord) { m.SpecDigest = bytesOf(2, 32) },
		"another generation":  func(m *providerv1.EALRecord) { m.AuthorityGeneration = ceremonyGen - 1 },
	} {
		m := releaseRecord(pki)
		edit(m)
		refused(name, releaseCall(t, pki, seal(t, pki, m), nil))
	}
}
