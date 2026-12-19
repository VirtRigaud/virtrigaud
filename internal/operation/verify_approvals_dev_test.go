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
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// The regulated recovery profile at the host (guards verify-approver-* and
// verify-admin-regulated-approvals): a host whose trust configuration names
// the regulated profile admits a placement delete only when the host action
// record's approver list proves two distinct approvers besides the
// requester, each by an approver certificate a pinned anchor signed for the
// entry's identity digest and a signature over the request's uid and spec
// digest.

// The identity digests of the tests' people.
var (
	requesterID = bytesOf(0x11, 32)
	approverAID = bytesOf(0x22, 32)
	approverBID = bytesOf(0x33, 32)
)

// approver is an approver certificate (DER), its key and the identity
// digest it names.
type approver struct {
	der []byte
	key *ecdsa.PrivateKey
	id  []byte
}

// regulatedVerifier is fencingVerifier on a host running the regulated
// profile.
func regulatedVerifier(t testing.TB, pki *testPKI) *Verifier {
	t.Helper()
	v, err := NewVerifier(VerifierConfig{
		Anchors: []*x509.Certificate{pki.anchor}, InstallID: pki.installID, ProviderUID: testProviderUID,
		HostID: testHostID, EnrolmentID: testEnrolment, Now: func() time.Time { return testEpoch },
		GrantVersion: grantverify.FencingGrantVersion, RegulatedRecoveryApprovals: true,
	})
	require.NoError(t, err)
	return v
}

// approverCert is approverCertWith a fresh key, valid around testEpoch,
// certified by pki's anchor.
func approverCert(t testing.TB, pki *testPKI, id []byte) approver {
	t.Helper()
	return approverCertWith(t, pki.anchor, pki.anchorKey, pki.installID, id, nil, testEpoch.Add(-time.Hour), testEpoch.Add(24*time.Hour),
		false)
}

// approverCertWith certifies key (a new one when nil) for id under the
// anchor (cert, key); isCA makes a CA certificate instead of a leaf.
func approverCertWith(t testing.TB, anchor *x509.Certificate, anchorKey *ecdsa.PrivateKey, install, id []byte, key *ecdsa.PrivateKey,
	notBefore, notAfter time.Time, isCA bool) approver {
	t.Helper()
	if key == nil {
		var err error
		key, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		require.NoError(t, err)
	}
	name, err := grantverify.ApproverURI(testTrustDomain, install, id)
	require.NoError(t, err)
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 64))
	require.NoError(t, err)
	tmpl := &x509.Certificate{SerialNumber: serial, Subject: pkix.Name{CommonName: "approver"}, NotBefore: notBefore, NotAfter: notAfter,
		KeyUsage: x509.KeyUsageDigitalSignature, BasicConstraintsValid: true, URIs: []*url.URL{name}}
	if isCA {
		tmpl.IsCA, tmpl.KeyUsage = true, x509.KeyUsageCertSign|x509.KeyUsageDigitalSignature
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, anchor, &key.PublicKey, anchorKey)
	require.NoError(t, err)
	return approver{der: der, key: key, id: id}
}

// approvedNotAfter is the notAfter of the approved request of the tests.
var approvedNotAfter = testEpoch.Add(time.Hour).Unix()

// approvedSubject is what the approvers of the test placement delete sign:
// the request and the target the grant and record name.
func approvedSubject() grantverify.ApprovalSubject {
	return grantverify.ApprovalSubject{RequestUID: adminRequestID, SpecDigest: adminSpec, Action: grantverify.AdminActionPlacementDelete,
		ProviderUID: testProviderUID, Host: testHostID, VMUID: placementVM, BindingID: placementBinding, AllowRunning: true,
		NotAfter: approvedNotAfter}
}

// approverSig signs the approval statement of s for a's identity.
func approverSig(t testing.TB, a approver, install []byte, s grantverify.ApprovalSubject) []byte {
	t.Helper()
	d := sha256.Sum256(grantverify.ApproverStatement(install, s, a.id))
	raw, err := ecdsa.SignASN1(rand.Reader, a.key, d[:])
	require.NoError(t, err)
	sig, err := grantverify.NormalizeLowS(raw, elliptic.P256())
	require.NoError(t, err)
	return sig
}

// approvedRecord is placementRecord carrying the requester's entry and one
// signed entry per approver, edited by edit.
func approvedRecord(t testing.TB, pki *testPKI, edit func([]*providerv1.EALApproval), as ...approver) *providerv1.EALRecord {
	t.Helper()
	m := placementRecord(pki)
	list := []*providerv1.EALApproval{{ApprovalUid: m.GetRequestUid(), ApprovalDigest: m.GetSpecDigest(), IdentityDigest: requesterID}}
	for i, a := range as {
		list = append(list, &providerv1.EALApproval{ApprovalUid: "approval-" + string(rune('a'+i)), ApprovalDigest: bytesOf(byte(0x40+i), 32),
			IdentityDigest: a.id, ApproverCertificate: a.der,
			ApproverSignature: approverSig(t, a, pki.installID, approvedSubject())})
	}
	if edit != nil {
		edit(list)
	}
	m.GetHostAction().GetPlacementDelete().Approvals = list
	m.GetHostAction().GetPlacementDelete().RequestNotAfter = approvedNotAfter
	return m
}

// TestRegulatedHost_TwoApproversAdmitted: a record proving two signed
// approvers verifies on a regulated host; a record carrying none verifies
// on a standard host and is refused on a regulated one; a jump approval
// needs no approver list on either.
func TestRegulatedHost_TwoApproversAdmitted(t *testing.T) {
	pki := ceremonyPKI(t)
	reg, std := regulatedVerifier(t, pki), ceremonyVerifier(t, pki)
	a, b := approverCert(t, pki, approverAID), approverCert(t, pki, approverBID)
	blob := seal(t, pki, approvedRecord(t, pki, nil, a, b))
	got, err := reg.VerifyAuthority(adminMethod, placementCall(t, pki, blob, nil), nil)
	require.NoError(t, err)
	assert.Equal(t, grantverify.AdminActionPlacementDelete, got.Admin.Action)

	bare := seal(t, pki, placementRecord(pki))
	_, err = std.VerifyAuthority(adminMethod, placementCall(t, pki, bare, nil), nil)
	require.NoError(t, err, "a standard host does not ask for approvals")
	_, err = reg.VerifyAuthority(adminMethod, placementCall(t, pki, bare, nil), nil)
	require.Error(t, err, "a regulated host refuses a record without its approver list")
	assert.Equal(t, grantverify.RuleAdminApprovals, ruleOf(t, err))

	jump := seal(t, pki, jumpRecord(pki))
	_, err = reg.VerifyAuthority(adminMethod, jumpCall(t, pki, jump, nil), nil)
	require.NoError(t, err, "a jump approval carries no approver list")
	assert.Equal(t, 2, grantverify.RegulatedRecordApprovers(grantverify.AdminActionPlacementDelete))
	assert.Zero(t, grantverify.RegulatedRecordApprovers(grantverify.AdminActionJumpApproval))
}

// TestRegulatedHost_TargetBinding: the approvals of a request, replayed on
// a grant and record naming another VM, binding, host or whenRunning, or a
// record that claims another notAfter, are refused; so is a placement delete
// whose approved request's notAfter has passed at the host's clock (guards
// verify-approver-target, verify-approver-not-after).
func TestRegulatedHost_TargetBinding(t *testing.T) {
	pki := ceremonyPKI(t)
	v := regulatedVerifier(t, pki)
	a, b := approverCert(t, pki, approverAID), approverCert(t, pki, approverBID)
	for name, tc := range map[string]struct {
		record func(*providerv1.EALRecord)
		grant  func(*providerv1.GrantBody)
		sign   func(*grantverify.ApprovalSubject)
	}{
		"another VM": {
			record: func(m *providerv1.EALRecord) { m.GetHostAction().GetPlacementDelete().VmUid = "vm-other" },
			grant:  func(g *providerv1.GrantBody) { g.VmUid = "vm-other" }},
		"another binding": {
			record: func(m *providerv1.EALRecord) { m.GetHostAction().GetPlacementDelete().BindingId = bytesOf(0x5b, 16) },
			grant:  func(g *providerv1.GrantBody) { g.BindingId = bytesOf(0x5b, 16) }},
		"another host": {
			sign: func(s *grantverify.ApprovalSubject) { s.Host = "host-b" }},
		"another Provider": {
			sign: func(s *grantverify.ApprovalSubject) { s.ProviderUID = "provider-uid-2" }},
		"another action": {
			sign: func(s *grantverify.ApprovalSubject) { s.Action = grantverify.AdminActionOperationRelease }},
		"a running VM not allowed": {
			sign: func(s *grantverify.ApprovalSubject) { s.AllowRunning = false }},
		"another notAfter in the record": {
			record: func(m *providerv1.EALRecord) {
				m.GetHostAction().GetPlacementDelete().RequestNotAfter = approvedNotAfter + 3600
			}},
		"no notAfter": {
			record: func(m *providerv1.EALRecord) { m.GetHostAction().GetPlacementDelete().RequestNotAfter = 0 }},
		"notAfter passed": {
			record: func(m *providerv1.EALRecord) {
				m.GetHostAction().GetPlacementDelete().RequestNotAfter = testEpoch.Unix()
			},
			sign: func(s *grantverify.ApprovalSubject) { s.NotAfter = testEpoch.Unix() }},
	} {
		m := approvedRecord(t, pki, func(l []*providerv1.EALApproval) {
			if tc.sign == nil {
				return
			}
			s := approvedSubject()
			tc.sign(&s)
			l[1].ApproverSignature = approverSig(t, a, pki.installID, s)
			l[2].ApproverSignature = approverSig(t, b, pki.installID, s)
		}, a, b)
		if tc.record != nil {
			tc.record(m)
		}
		_, err := v.VerifyAuthority(adminMethod, placementCall(t, pki, seal(t, pki, m), tc.grant), nil)
		require.Error(t, err, name)
		assert.Equal(t, grantverify.RuleAdminApprovals, ruleOf(t, err), name)
	}
}

// TestRegulatedHost_RecordRefusals: every way the approver list fails to
// prove two distinct signed approvers is refused with the approvals rule.
func TestRegulatedHost_RecordRefusals(t *testing.T) {
	pki := ceremonyPKI(t)
	v := regulatedVerifier(t, pki)
	a, b := approverCert(t, pki, approverAID), approverCert(t, pki, approverBID)
	other := ceremonyPKI(t)
	cases := map[string]*providerv1.EALRecord{
		"one approver": approvedRecord(t, pki, nil, a),
		"one person twice": approvedRecord(t, pki, nil, a,
			approverCert(t, pki, approverAID)),
		"the requester approves": approvedRecord(t, pki, nil, a, approverCert(t, pki, requesterID)),
		"one key for two people": approvedRecord(t, pki, nil, a,
			approverCertWith(t, pki.anchor, pki.anchorKey, pki.installID, approverBID, a.key, testEpoch.Add(-time.Hour),
				testEpoch.Add(time.Hour), false)),
		"a signature over another spec": approvedRecord(t, pki, func(l []*providerv1.EALApproval) {
			s := approvedSubject()
			s.SpecDigest = bytesOf(0x77, 32)
			l[2].ApproverSignature = approverSig(t, b, pki.installID, s)
		}, a, b),
		"a signature over another request": approvedRecord(t, pki, func(l []*providerv1.EALApproval) {
			s := approvedSubject()
			s.RequestUID = "another-request"
			l[2].ApproverSignature = approverSig(t, b, pki.installID, s)
		}, a, b),
		"a signature by another key": approvedRecord(t, pki, func(l []*providerv1.EALApproval) {
			l[2].ApproverSignature = approverSig(t, approver{key: a.key, id: b.id}, pki.installID, approvedSubject())
		}, a, b),
		"no signature": approvedRecord(t, pki, func(l []*providerv1.EALApproval) { l[2].ApproverSignature = nil }, a, b),
		"a certificate for another identity than the entry": approvedRecord(t, pki, func(l []*providerv1.EALApproval) {
			l[2].IdentityDigest = bytesOf(0x55, 32)
		}, a, b),
		"an expired certificate": approvedRecord(t, pki, nil, a,
			approverCertWith(t, pki.anchor, pki.anchorKey, pki.installID, approverBID, nil, testEpoch.Add(-48*time.Hour),
				testEpoch.Add(-time.Hour), false)),
		"a certificate of another anchor": approvedRecord(t, pki, nil, a,
			approverCertWith(t, other.anchor, other.anchorKey, pki.installID, approverBID, nil, testEpoch.Add(-time.Hour),
				testEpoch.Add(time.Hour), false)),
		"a CA certificate": approvedRecord(t, pki, nil, a,
			approverCertWith(t, pki.anchor, pki.anchorKey, pki.installID, approverBID, nil, testEpoch.Add(-time.Hour),
				testEpoch.Add(time.Hour), true)),
		"a certificate valid for too long": approvedRecord(t, pki, nil, a,
			approverCertWith(t, pki.anchor, pki.anchorKey, pki.installID, approverBID, nil, testEpoch.Add(-time.Hour),
				testEpoch.Add(grantverify.MaxApproverCertLifetime), false)),
		"a certificate of another installation": approvedRecord(t, pki, nil, a,
			approverCertWith(t, pki.anchor, pki.anchorKey, bytesOf(0x99, 16), approverBID, nil, testEpoch.Add(-time.Hour),
				testEpoch.Add(time.Hour), false)),
		"the requester's entry signs": approvedRecord(t, pki, func(l []*providerv1.EALApproval) {
			l[0].ApproverCertificate, l[0].ApproverSignature = l[1].ApproverCertificate, l[1].ApproverSignature
		}, a, b),
		"no requester entry": approvedRecord(t, pki, func(l []*providerv1.EALApproval) { l[0].ApprovalUid = "approval-x" }, a, b),
	}
	for name, m := range cases {
		_, err := v.VerifyAuthority(adminMethod, placementCall(t, pki, seal(t, pki, m), nil), nil)
		require.Error(t, err, name)
		assert.Equal(t, grantverify.RuleAdminApprovals, ruleOf(t, err), name)
		r, ok := grantverify.AsRefusal(err)
		require.True(t, ok, name)
		assert.Equal(t, grantverify.ReasonGrantUnauthenticated, r.Reason, name)
	}
}
