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

package fencing

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/hex"
	"errors"
	"math/big"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	infrav1alpha1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1alpha1"
	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// The regulated profile's approvals: two distinct approvers besides the
// requester for an action that advances the authority generation,
// operation_release and placement_delete, each counted only with an approver
// signature whose certificate a grant anchor signed for the approval's sealed
// identity, over the request's uid and spec digest, unexpired and not
// revoked; the consumed record and a placement delete's host action record
// carry the certificates and signatures, which the host verifies.

// approverTD is the trust domain approver certificates name in these tests.
const approverTD = "cluster.test"

// dave is a fourth person who may approve.
var dave = testUser{name: "dave", uid: "uid-dave"}

// fakeRevocations is a revocation list a test edits.
type fakeRevocations struct {
	mu  sync.Mutex
	set map[string]bool
	err error
}

// Revoked implements ApproverRevocations.
func (f *fakeRevocations) Revoked(context.Context) (map[string]bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	out := map[string]bool{}
	for k, v := range f.set {
		out[k] = v
	}
	return out, nil
}

// revoke adds digest (hex) to the list.
func (f *fakeRevocations) revoke(digest string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.set[digest] = true
}

// approverPKI is an approver anchor and its revocation list.
type approverPKI struct {
	t      *testing.T
	key    *ecdsa.PrivateKey
	anchor *x509.Certificate
	rev    *fakeRevocations
}

// approverCred is an approver's certificate and key.
type approverCred struct {
	der []byte
	key *ecdsa.PrivateKey
}

// newApproverPKI makes a self-signed anchor.
func newApproverPKI(t *testing.T) *approverPKI {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test-approver-anchor"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour), KeyUsage: x509.KeyUsageCertSign,
		BasicConstraintsValid: true, IsCA: true, MaxPathLen: 1}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	c, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return &approverPKI{t: t, key: key, anchor: c, rev: &fakeRevocations{set: map[string]bool{}}}
}

// verifier is the manager's approver verifier for p.
func (p *approverPKI) verifier() *ApproverVerifier {
	return &ApproverVerifier{Anchors: []*x509.Certificate{p.anchor}, TrustDomain: approverTD, Revocations: p.rev}
}

// pool holds p's anchor.
func (p *approverPKI) pool() *x509.CertPool {
	pool := x509.NewCertPool()
	pool.AddCert(p.anchor)
	return pool
}

// issueFor certifies key (a new one when nil) for u's identity digest,
// valid from notBefore to notAfter.
func (p *approverPKI) issueFor(u testUser, key *ecdsa.PrivateKey, notBefore, notAfter time.Time) approverCred {
	p.t.Helper()
	if key == nil {
		var err error
		key, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		require.NoError(p.t, err)
	}
	id, err := hex.DecodeString(IdentityDigest(testInstallID, u.name, u.uid))
	require.NoError(p.t, err)
	name, err := grantverify.ApproverURI(approverTD, testInstallID, id)
	require.NoError(p.t, err)
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 64))
	require.NoError(p.t, err)
	tmpl := &x509.Certificate{SerialNumber: serial, Subject: pkix.Name{CommonName: "approver"}, NotBefore: notBefore,
		NotAfter: notAfter, KeyUsage: x509.KeyUsageDigitalSignature, BasicConstraintsValid: true, URIs: []*url.URL{name}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, p.anchor, &key.PublicKey, p.key)
	require.NoError(p.t, err)
	return approverCred{der: der, key: key}
}

// issue certifies a new key for u for the next 24 hours.
func (p *approverPKI) issue(u testUser) approverCred {
	return p.issueFor(u, nil, time.Now().Add(-time.Minute), time.Now().Add(24*time.Hour))
}

// signs signs an approval of req (its uid, spec and target) by c.
func (p *approverPKI) signs(c approverCred, req *infrav1alpha1.FencingRecoveryRequest) func(*infrav1alpha1.FencingRecoveryApproval) {
	return func(a *infrav1alpha1.FencingRecoveryApproval) {
		s, err := SignApproval(c.key, c.der, testInstallID, req)
		require.NoError(p.t, err)
		a.Spec.ApproverSignature = s
	}
}

// malleated is der with its anchor signature's s replaced by n-s: another
// DER encoding of the same signed certificate, which still verifies.
func malleated(t *testing.T, der []byte) []byte {
	t.Helper()
	var c struct {
		TBS asn1.RawValue
		Alg asn1.RawValue
		Sig asn1.BitString
	}
	_, err := asn1.Unmarshal(der, &c)
	require.NoError(t, err)
	var sig struct{ R, S *big.Int }
	_, err = asn1.Unmarshal(c.Sig.Bytes, &sig)
	require.NoError(t, err)
	sig.S = new(big.Int).Sub(elliptic.P256().Params().N, sig.S)
	raw, err := asn1.Marshal(sig)
	require.NoError(t, err)
	c.Sig = asn1.BitString{Bytes: raw, BitLength: 8 * len(raw)}
	out, err := asn1.Marshal(c)
	require.NoError(t, err)
	return out
}

// regulated switches the fixture's reconciler to the regulated profile with
// a new approver anchor, and lets dave approve too.
func (f *recFixture) regulated() *approverPKI {
	f.t.Helper()
	p := newApproverPKI(f.t)
	f.r.Profile, f.r.Approvers = RecoveryProfileRegulated, p.verifier()
	_, err := f.admin.RbacV1().RoleBindings(f.ns).Create(context.Background(), roleBindingFor("recovery-dave", "recovery", dave.name),
		metav1.CreateOptions{})
	require.NoError(f.t, err)
	return p
}

// approvalReason is the reason the status gives for the approval by user u
// (the last one listed).
func approvalReason(t *testing.T, st infrav1alpha1.FencingRecoveryRequestStatus, u testUser) string {
	t.Helper()
	reason, found := "", false
	for _, a := range st.Approvals {
		if a.Username == u.name {
			reason, found = a.Reason, true
		}
	}
	require.True(t, found, "an approval by %s is listed", u.name)
	return reason
}

// requireMessage requires the Approved condition's message to contain s.
func requireMessage(t *testing.T, st infrav1alpha1.FencingRecoveryRequestStatus, s string) {
	t.Helper()
	c := meta.FindStatusCondition(st.Conditions, RecoveryConditionApproved)
	require.NotNil(t, c)
	assert.Contains(t, c.Message, s)
}

// Two distinct approvers with valid signatures approve; one leaves the
// request pending; unsigned approvals never count (guard
// fencing-regulated-approver-signature). The consumed record carries both
// certificates and signatures, and the host's own check accepts its
// approver list; a manager restarted mid-approval and after the consumption
// judges the same way from the API server and the authority log alone.
func TestRegulated_TwoSignedApprovers(t *testing.T) {
	ctx := context.Background()
	f := newRecFixture(t)
	p := f.regulated()

	unsigned := f.file(alice, "unsigned", nil)
	f.approve(bob, unsigned, infrav1alpha1.DecisionApprove, nil)
	f.approve(carol, unsigned, infrav1alpha1.DecisionApprove, nil)
	st := f.eval(unsigned)
	requirePhase(t, st, infrav1alpha1.PhasePending, ReasonAwaitingApprovals)
	assert.Contains(t, approvalReason(t, st, bob), "no approver signature")
	requireMessage(t, st, "0 of 2 approvals")

	req := f.file(alice, "restore", nil)
	f.approve(bob, req, infrav1alpha1.DecisionApprove, p.signs(p.issue(bob), req))
	st = f.eval(req)
	requirePhase(t, st, infrav1alpha1.PhasePending, ReasonAwaitingApprovals)
	requireMessage(t, st, "1 of 2 approvals")

	// A manager restarted mid-approval keeps nothing: the same result.
	f.r = &RecoveryReconciler{Client: f.cl, APIReader: f.cl, SAR: f.r.SAR, Log: f.auth, InstallID: testInstallID,
		Profile: RecoveryProfileRegulated, Approvers: p.verifier()}
	requireMessage(t, f.eval(req), "1 of 2 approvals")

	f.approve(carol, req, infrav1alpha1.DecisionApprove, p.signs(p.issue(carol), req))
	ev := f.r.Evaluate(ctx, f.get(req))
	requirePhase(t, ev.Status, infrav1alpha1.PhaseApproved, ReasonApproved)
	requireMessage(t, ev.Status, "2 of 2 approvals")

	c, err := ConsumedRecord(testInstallID, f.get(req), ev)
	require.NoError(t, err)
	require.Len(t, c.Approvals, 3, "the requester and two approvers")
	assert.Empty(t, c.Approvals[0].ApproverCertificate, "the requester signs nothing")
	for _, ap := range c.Approvals[1:] {
		assert.NotEmpty(t, ap.ApproverCertificate)
		assert.NotEmpty(t, ap.ApproverSignature)
	}
	subject, err := ApprovalSubjectOf(f.get(req), c.SpecDigest)
	require.NoError(t, err)
	assert.Nil(t, grantverify.CheckRecordApprovals(approvalMessages(c.Approvals), 2, subject, testInstallID, p.pool(),
		approverTD, time.Now()), "the host accepts the consumed approver list")

	// The record keeps the evidence through the authority log.
	_, err = f.auth.ConsumeRequest(ctx, string(f.provider.UID), c)
	require.NoError(t, err)
	h, err := f.auth.RecoveryHistory(ctx, string(f.provider.UID))
	require.NoError(t, err)
	require.Len(t, h.ConsumedApprovals[string(req.UID)], 3)
	assert.Equal(t, c.Approvals[2].ApproverSignature, h.ConsumedApprovals[string(req.UID)][2].ApproverSignature)

	// After the consumption, a restarted manager rejects the request: the
	// approvals are never used again.
	f.r = &RecoveryReconciler{Client: f.cl, APIReader: f.cl, SAR: f.r.SAR, Log: f.auth, InstallID: testInstallID,
		Profile: RecoveryProfileRegulated, Approvers: p.verifier()}
	requirePhase(t, f.eval(req), infrav1alpha1.PhaseRejected, ReasonRequestConsumed)
}

// The same person twice counts once, also under two keys; the requester
// with an approver certificate never counts; one key certified for two
// people counts once (guard fencing-approver-key-distinct); a certificate
// for another person does not count for the approver (guard
// fencing-approver-cert-identity).
func TestRegulated_DistinctPrincipals(t *testing.T) {
	f := newRecFixture(t)
	p := f.regulated()

	twice := f.file(alice, "twice", nil)
	f.approve(bob, twice, infrav1alpha1.DecisionApprove, p.signs(p.issue(bob), twice))
	f.approve(bob, twice, infrav1alpha1.DecisionApprove, p.signs(p.issue(bob), twice))
	st := f.eval(twice)
	requirePhase(t, st, infrav1alpha1.PhasePending, ReasonAwaitingApprovals)
	requireMessage(t, st, "1 of 2 approvals")

	self := f.file(alice, "self", nil)
	f.approve(alice, self, infrav1alpha1.DecisionApprove, p.signs(p.issue(alice), self))
	f.approve(bob, self, infrav1alpha1.DecisionApprove, p.signs(p.issue(bob), self))
	st = f.eval(self)
	requirePhase(t, st, infrav1alpha1.PhasePending, ReasonAwaitingApprovals)
	assert.Contains(t, approvalReason(t, st, alice), "requester")
	requireMessage(t, st, "1 of 2 approvals")

	shared := f.file(alice, "shared-key", nil)
	bobCred := p.issue(bob)
	f.approve(bob, shared, infrav1alpha1.DecisionApprove, p.signs(bobCred, shared))
	daveSameKey := p.issueFor(dave, bobCred.key, time.Now().Add(-time.Minute), time.Now().Add(time.Hour))
	f.approve(dave, shared, infrav1alpha1.DecisionApprove, p.signs(daveSameKey, shared))
	st = f.eval(shared)
	requirePhase(t, st, infrav1alpha1.PhasePending, ReasonAwaitingApprovals)
	assert.Contains(t, approvalReason(t, st, dave), "key has already approved")

	other := f.file(alice, "other-identity", nil)
	f.approve(bob, other, infrav1alpha1.DecisionApprove, p.signs(p.issue(bob), other))
	f.approve(carol, other, infrav1alpha1.DecisionApprove, p.signs(p.issue(dave), other))
	st = f.eval(other)
	requirePhase(t, st, infrav1alpha1.PhasePending, ReasonAwaitingApprovals)
	assert.Contains(t, approvalReason(t, st, carol), "not for the approval's sealed identity")
}

// A signature binds the request's uid and its spec digest: one made over
// the spec of an earlier version of the request (the same name filed again
// with another spec) does not count; one copied from another request's
// approval does not count; one whose keyID is not its certificate's digest
// does not count. Once the request is consumed, its approvals are never
// counted again (it is rejected).
func TestRegulated_SignatureBinding(t *testing.T) {
	f := newRecFixture(t)
	p := f.regulated()
	bobCred, carolCred := p.issue(bob), p.issue(carol)

	req := f.file(alice, "bound", nil)
	older := req.DeepCopy()
	older.Spec.Reason = "an earlier spec of this request"
	f.approve(bob, req, infrav1alpha1.DecisionApprove, p.signs(bobCred, older))

	otherReq := f.file(alice, "other", nil)
	copied := p.signs(carolCred, otherReq)
	f.approve(carol, req, infrav1alpha1.DecisionApprove, copied)

	f.approve(dave, req, infrav1alpha1.DecisionApprove, func(a *infrav1alpha1.FencingRecoveryApproval) {
		p.signs(p.issue(dave), req)(a)
		a.Spec.ApproverSignature.KeyID = strings.Repeat("a", 64)
	})
	st := f.eval(req)
	requirePhase(t, st, infrav1alpha1.PhasePending, ReasonAwaitingApprovals)
	requireMessage(t, st, "0 of 2 approvals")
	assert.Contains(t, approvalReason(t, st, bob), "does not verify over this request")
	assert.Contains(t, approvalReason(t, st, carol), "does not verify over this request")
	assert.Contains(t, approvalReason(t, st, dave), "keyID")
}

// Expired, not yet valid, revoked (by certificate or by key; guard
// fencing-approver-revoked) and foreign-anchor certificates do not count;
// a certificate revoked after the approval stops counting at the next
// evaluation.
func TestRegulated_ExpiredAndRevoked(t *testing.T) {
	f := newRecFixture(t)
	p := f.regulated()
	now := time.Now()

	req := f.file(alice, "expired", nil)
	f.approve(bob, req, infrav1alpha1.DecisionApprove, p.signs(p.issueFor(bob, nil, now.Add(-48*time.Hour), now.Add(-time.Hour)), req))
	f.approve(carol, req, infrav1alpha1.DecisionApprove, p.signs(p.issueFor(carol, nil, now.Add(time.Hour), now.Add(2*time.Hour)), req))
	foreign := newApproverPKI(t)
	f.approve(dave, req, infrav1alpha1.DecisionApprove, foreign.signs(foreign.issue(dave), req))
	st := f.eval(req)
	requirePhase(t, st, infrav1alpha1.PhasePending, ReasonAwaitingApprovals)
	for _, u := range []testUser{bob, carol, dave} {
		assert.Contains(t, approvalReason(t, st, u), "does not verify to a pinned anchor", u.name)
	}

	revoked := f.file(alice, "revoked", nil)
	bobCred, carolCred := p.issue(bob), p.issue(carol)
	f.approve(bob, revoked, infrav1alpha1.DecisionApprove, p.signs(bobCred, revoked))
	f.approve(carol, revoked, infrav1alpha1.DecisionApprove, p.signs(carolCred, revoked))
	requirePhase(t, f.eval(revoked), infrav1alpha1.PhaseApproved, ReasonApproved)

	bobCert, err := x509.ParseCertificate(bobCred.der)
	require.NoError(t, err)
	tbs := sha256.Sum256(bobCert.RawTBSCertificate)
	p.rev.revoke(hex.EncodeToString(tbs[:]))
	st = f.eval(revoked)
	requirePhase(t, st, infrav1alpha1.PhasePending, ReasonAwaitingApprovals)
	assert.Contains(t, approvalReason(t, st, bob), "revoked")

	// Another DER encoding of the revoked certificate is revoked too.
	again := approverCred{der: malleated(t, bobCred.der), key: bobCred.key}
	require.NotEqual(t, bobCred.der, again.der)
	againCert, err := x509.ParseCertificate(again.der)
	require.NoError(t, err)
	require.NoError(t, againCert.CheckSignatureFrom(p.anchor), "the malleated certificate still verifies")
	f.approve(bob, revoked, infrav1alpha1.DecisionApprove, p.signs(again, revoked))
	assert.Contains(t, approvalReason(t, f.eval(revoked), bob), "revoked")

	carolCert, err := x509.ParseCertificate(carolCred.der)
	require.NoError(t, err)
	keyDigest := sha256.Sum256(carolCert.RawSubjectPublicKeyInfo)
	p.rev.revoke(hex.EncodeToString(keyDigest[:]))
	assert.Contains(t, approvalReason(t, f.eval(revoked), carol), "revoked")
}

// Identity evidence that is unavailable counts nothing and the request
// waits (never rejected): no verifier, no anchor, and a revocation list that
// cannot be read (guard fencing-approver-revocations-required).
func TestRegulated_EvidenceUnavailable(t *testing.T) {
	f := newRecFixture(t)
	p := f.regulated()
	req := f.file(alice, "unavailable", nil)
	f.approve(bob, req, infrav1alpha1.DecisionApprove, p.signs(p.issue(bob), req))
	f.approve(carol, req, infrav1alpha1.DecisionApprove, p.signs(p.issue(carol), req))
	requirePhase(t, f.eval(req), infrav1alpha1.PhaseApproved, ReasonApproved)

	for name, set := range map[string]func(){
		"no verifier":              func() { f.r.Approvers = nil },
		"no anchor":                func() { f.r.Approvers = p.verifier(); f.r.Approvers.Anchors = nil },
		"no trust domain":          func() { f.r.Approvers = p.verifier(); f.r.Approvers.TrustDomain = "" },
		"revocations unreadable":   func() { f.r.Approvers = p.verifier(); p.rev.err = errors.New("the list is gone") },
		"no revocation list given": func() { f.r.Approvers = p.verifier(); f.r.Approvers.Revocations = nil },
	} {
		set()
		st := f.eval(req)
		requirePhase(t, st, infrav1alpha1.PhasePending, ReasonAwaitingApprovals)
		assert.Contains(t, approvalReason(t, st, bob), "evidence is unavailable", name)
		p.rev.err = nil
	}
	f.r.Approvers = p.verifier()
	requirePhase(t, f.eval(req), infrav1alpha1.PhaseApproved, ReasonApproved)
}

// A regulated evaluation is consumed only with its required count of
// approvals, each carrying its approver certificate and signature (guard
// fencing-consumed-regulated-evidence); the standard profile's consumed
// record carries no approver evidence.
func TestRegulated_ConsumedRecordEvidence(t *testing.T) {
	ctx := context.Background()
	f := newRecFixture(t)
	p := f.regulated()
	req := f.file(alice, "consume", nil)
	f.approve(bob, req, infrav1alpha1.DecisionApprove, p.signs(p.issue(bob), req))
	f.approve(carol, req, infrav1alpha1.DecisionApprove, p.signs(p.issue(carol), req))
	ev := f.r.Evaluate(ctx, f.get(req))
	requirePhase(t, ev.Status, infrav1alpha1.PhaseApproved, ReasonApproved)

	short := ev
	short.Counted = ev.Counted[:1]
	_, err := ConsumedRecord(testInstallID, f.get(req), short)
	require.Error(t, err, "one approval of two")

	stripped := ev
	stripped.Counted = []infrav1alpha1.FencingRecoveryApproval{*ev.Counted[0].DeepCopy(), *ev.Counted[1].DeepCopy()}
	stripped.Counted[1].Spec.ApproverSignature = nil
	_, err = ConsumedRecord(testInstallID, f.get(req), stripped)
	require.Error(t, err, "an approval without its signature")

	f.r.Profile, f.r.Approvers = RecoveryProfileStandard, nil
	std := f.r.Evaluate(ctx, f.get(req))
	requirePhase(t, std.Status, infrav1alpha1.PhaseApproved, ReasonApproved)
	c, err := ConsumedRecord(testInstallID, f.get(req), std)
	require.NoError(t, err)
	for _, ap := range c.Approvals {
		assert.Empty(t, ap.ApproverCertificate, "the standard profile records no approver evidence")
	}
}

// The approver list a placement delete record carries: the host-side check
// refuses a list that does not prove two distinct signed approvers.
func TestRegulated_RecordApproverListShape(t *testing.T) {
	ok := []LogApproval{{ApprovalUID: "r", ApprovalDigest: strings.Repeat("1", 64), IdentityDigest: strings.Repeat("2", 64)},
		{ApprovalUID: "a", ApprovalDigest: strings.Repeat("3", 64), IdentityDigest: strings.Repeat("4", 64),
			ApproverCertificate: []byte{1}, ApproverSignature: []byte{2}}}
	require.NoError(t, checkApproverList(nil))
	require.NoError(t, checkApproverList(ok))
	for name, edit := range map[string]func([]LogApproval){
		"requester signs":   func(as []LogApproval) { as[0].ApproverSignature, as[0].ApproverCertificate = []byte{1}, []byte{1} },
		"half the evidence": func(as []LogApproval) { as[1].ApproverSignature = nil },
		"one person twice":  func(as []LogApproval) { as[1].IdentityDigest = as[0].IdentityDigest },
		"no object uid":     func(as []LogApproval) { as[1].ApprovalUID = "" },
	} {
		as := cloneApprovals(ok)
		edit(as)
		assert.Error(t, checkApproverList(as), name)
	}
	assert.Error(t, checkApproverList(ok[:1]), "one person")
}

// regulatedHost makes the placement delete host verify, as a host running
// the regulated profile does, the approver list of every record delivered
// to it under p's anchor; a record that does not prove two signed approvers
// is refused (grant_invalid) and nothing is admitted.
func regulatedHost(h *storeHost, p *approverPKI) {
	h.verifyRecord = func(m *providerv1.EALRecord) string {
		pd := m.GetHostAction().GetPlacementDelete()
		s := grantverify.ApprovalSubject{RequestUID: m.GetRequestUid(), SpecDigest: m.GetSpecDigest(), Action: m.GetHostAction().GetAction(),
			ProviderUID: m.GetProviderUid(), Host: m.GetHostId(), VMUID: pd.GetVmUid(), BindingID: pd.GetBindingId(),
			AllowRunning: pd.GetAllowRunning(), NotAfter: pd.GetRequestNotAfter()}
		if !time.Now().Before(time.Unix(s.NotAfter, 0)) {
			return "grant_invalid"
		}
		if r := grantverify.CheckRecordApprovals(pd.GetApprovals(), 2, s, testInstallID, p.pool(), approverTD, time.Now()); r != nil {
			return "grant_invalid"
		}
		return ""
	}
}

// A regulated placement_delete approved by two signed approvers is
// consumed, recorded with its consumed approver list (guard
// fencing-placement-record-approvals), admitted by a host that verifies the
// list, and completed; a restarted manager keeps it completed. With one
// approver it stays pending and nothing is consumed or sent.
func TestRegulated_PlacementDeleteExecuted(t *testing.T) {
	f := newPDExecFixture(t)
	p := f.regulated()
	regulatedHost(f.host, p)
	f.host.set(func() { f.host.exec.vmm = false })
	file := func(name string) *infrav1alpha1.FencingRecoveryRequest {
		return f.hostActionFixture.file(alice, name, func(r *infrav1alpha1.FencingRecoveryRequest) {
			r.Spec.Action, r.Spec.Hosts = infrav1alpha1.ActionPlacementDelete, []string{"h1"}
			r.Spec.Parameters = &infrav1alpha1.RecoveryParameters{PlacementDelete: &infrav1alpha1.PlacementDeleteParameters{
				VM: infrav1alpha1.RecoveryVMRef{Namespace: f.ns, Name: f.vmName, UID: string(f.owner)}, BindingID: f.binding}}
		})
	}

	one := file("pd-one")
	f.approve(bob, one, infrav1alpha1.DecisionApprove, p.signs(p.issue(bob), one))
	one = f.run(one)
	requirePhase(t, one.Status, infrav1alpha1.PhasePending, ReasonAwaitingApprovals)
	assert.False(t, f.consumed(one))
	assert.Zero(t, f.host.delivered())

	req := file("pd-two")
	f.approve(bob, req, infrav1alpha1.DecisionApprove, p.signs(p.issue(bob), req))
	f.approve(carol, req, infrav1alpha1.DecisionApprove, p.signs(p.issue(carol), req))
	req = f.run(req)
	requirePD(t, req, infrav1alpha1.PhaseExecuting, ReasonHostActionsPending)
	assert.True(t, f.consumed(req))
	rec, ok := f.pdRecord(req)
	require.True(t, ok)
	require.Len(t, rec.HostAction.PlacementDelete.Approvals, 3, "the record carries the consumed approver list")
	require.Len(t, f.host.admitted, 1, "the regulated host admits the Delete")

	f.host.runAll()
	req = f.reconcile(req)
	requirePD(t, req, infrav1alpha1.PhaseCompleted, ReasonPlacementDeleted)
	f.pdRestart()
	req = f.reconcile(req)
	requirePD(t, req, infrav1alpha1.PhaseCompleted, ReasonPlacementDeleted)
	assert.Equal(t, 1, f.host.delivered(), "nothing is sent after the end")
}

// A host running the regulated profile refuses a record without a valid
// approver list: a standard manager's placement delete fails there with
// nothing admitted.
func TestRegulated_HostRefusesUnprovenRecord(t *testing.T) {
	f := newPDExecFixture(t)
	p := newApproverPKI(t)
	regulatedHost(f.host, p)
	f.host.set(func() { f.host.exec.vmm = false })
	req := f.run(f.filePD("pd-std", false))
	requirePD(t, req, infrav1alpha1.PhaseFailed, ReasonHostActionFailed)
	assert.Empty(t, f.host.admitted, "nothing is admitted")
	assert.Equal(t, 1, f.host.delivered())
}
