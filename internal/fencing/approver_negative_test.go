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
	"crypto/x509"
	"encoding/hex"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	infrav1alpha1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1alpha1"
	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// Negative cases of the regulated profile's approver signatures as a host
// checks them (grantverify.CheckRecordApprovals, the check a host running
// the regulated profile applies to a placement delete's host action
// record), with no API server: an approval list replayed onto another
// request or target, one approver counted twice, an approver whose
// certificate no pinned anchor signed, one that has expired, and an anchor
// rotation.

// pdRequest is a placement_delete request of alice's for one VM on host h1.
func pdRequest(uid string) *infrav1alpha1.FencingRecoveryRequest {
	req := newRequest("ns", "pd", infrav1alpha1.RecoveryIdentity{Username: alice.name, UID: alice.uid}, "ch",
		"0b5d7f2a-6c1e-4d3b-9a8f-2e7c1b4a5d6e")
	req.UID = types.UID(uid)
	req.Spec.Action, req.Spec.Hosts = infrav1alpha1.ActionPlacementDelete, []string{"h1"}
	req.Spec.NotAfter = metav1.NewTime(time.Now().Add(time.Hour).Truncate(time.Second))
	req.Spec.Parameters = &infrav1alpha1.RecoveryParameters{PlacementDelete: &infrav1alpha1.PlacementDeleteParameters{
		VM: infrav1alpha1.RecoveryVMRef{Namespace: "ns", Name: "web-1", UID: "vm-uid-1"}, BindingID: strings.Repeat("ab", 16)}}
	return req
}

// identityBytes is u's identity digest.
func identityBytes(t *testing.T, u testUser) []byte {
	t.Helper()
	d, err := hex.DecodeString(IdentityDigest(testInstallID, u.name, u.uid))
	require.NoError(t, err)
	return d
}

// recordApprovals is the approver list a host action record of req carries:
// the requester's entry, then one entry per approver credential (u, c).
func recordApprovals(t *testing.T, req *infrav1alpha1.FencingRecoveryRequest, approvers map[string]approverCred,
	order ...testUser) []*providerv1.EALApproval {
	t.Helper()
	digest, err := SpecDigest(req.Spec)
	require.NoError(t, err)
	spec, err := hex.DecodeString(digest)
	require.NoError(t, err)
	out := []*providerv1.EALApproval{{ApprovalUid: string(req.UID), ApprovalDigest: spec, IdentityDigest: identityBytes(t, alice)}}
	for i, u := range order {
		c := approvers[u.name]
		sig, err := SignApproval(c.key, c.der, testInstallID, req)
		require.NoError(t, err)
		out = append(out, &providerv1.EALApproval{ApprovalUid: "approval-" + string(rune('a'+i)), ApprovalDigest: spec,
			IdentityDigest: identityBytes(t, u), ApproverCertificate: sig.Certificate, ApproverSignature: sig.Signature})
	}
	return out
}

// subjectOf is the approval subject a host builds for req from its grant.
func subjectOf(t *testing.T, req *infrav1alpha1.FencingRecoveryRequest) grantverify.ApprovalSubject {
	t.Helper()
	digest, err := SpecDigest(req.Spec)
	require.NoError(t, err)
	s, err := ApprovalSubjectOf(req, digest)
	require.NoError(t, err)
	return s
}

// An approver list replayed onto another request, VM, binding, host,
// Provider, action, whenRunning or notAfter is refused at the host: each
// field of the subject the host builds from the grant it acts on is signed.
func TestRegulated_HostRefusesReplayedApprovals(t *testing.T) {
	p := newApproverPKI(t)
	req := pdRequest("req-uid-1")
	creds := map[string]approverCred{bob.name: p.issue(bob), carol.name: p.issue(carol)}
	list := recordApprovals(t, req, creds, bob, carol)
	s := subjectOf(t, req)
	now := time.Now()
	require.Nil(t, grantverify.CheckRecordApprovals(list, 2, s, testInstallID, p.pool(), approverTD, now), "the genuine list verifies")

	for name, edit := range map[string]func(*grantverify.ApprovalSubject){
		"another request":     func(s *grantverify.ApprovalSubject) { s.RequestUID = "req-uid-2" },
		"another spec digest": func(s *grantverify.ApprovalSubject) { s.SpecDigest = make([]byte, 32) },
		"another action":      func(s *grantverify.ApprovalSubject) { s.Action = grantverify.AdminActionClockFloorReset },
		"another Provider":    func(s *grantverify.ApprovalSubject) { s.ProviderUID = "1c2d3e4f-0000-4000-8000-000000000001" },
		"another host":        func(s *grantverify.ApprovalSubject) { s.Host = "h2" },
		"another VM":          func(s *grantverify.ApprovalSubject) { s.VMUID = "vm-uid-2" },
		"another binding":     func(s *grantverify.ApprovalSubject) { s.BindingID = make([]byte, 16) },
		"a running VM stop":   func(s *grantverify.ApprovalSubject) { s.AllowRunning = !s.AllowRunning },
		"another notAfter":    func(s *grantverify.ApprovalSubject) { s.NotAfter += 3600 },
	} {
		t.Run(name, func(t *testing.T) {
			other := s
			other.SpecDigest = append([]byte(nil), s.SpecDigest...)
			edit(&other)
			// The requester's entry names the request it was consumed for;
			// re-point it too, so the refusal is the signatures'.
			replayed := cloneEAL(list)
			replayed[0].ApprovalUid, replayed[0].ApprovalDigest = other.RequestUID, other.SpecDigest
			r := grantverify.CheckRecordApprovals(replayed, 2, other, testInstallID, p.pool(), approverTD, now)
			require.NotNil(t, r)
			assert.Equal(t, grantverify.RuleAdminApprovals, r.Rule)
		})
	}

	// Approvals of another request for the same VM, carried in this
	// request's record: refused.
	sibling := pdRequest("req-uid-3")
	carried := recordApprovals(t, sibling, creds, bob, carol)
	carried[0].ApprovalUid, carried[0].ApprovalDigest = list[0].ApprovalUid, list[0].ApprovalDigest
	require.NotNil(t, grantverify.CheckRecordApprovals(carried, 2, s, testInstallID, p.pool(), approverTD, now))
}

// One approver counted twice is refused at the host: the same entry twice,
// and the same person under two certificates (two keys).
func TestRegulated_HostRefusesApproverTwice(t *testing.T) {
	p := newApproverPKI(t)
	req := pdRequest("req-uid-1")
	s := subjectOf(t, req)
	now := time.Now()
	creds := map[string]approverCred{bob.name: p.issue(bob)}
	twice := recordApprovals(t, req, creds, bob, bob)
	r := grantverify.CheckRecordApprovals(twice, 2, s, testInstallID, p.pool(), approverTD, now)
	require.NotNil(t, r)
	assert.Contains(t, r.Error(), "already listed")

	again := recordApprovals(t, req, map[string]approverCred{bob.name: p.issue(bob)}, bob)
	twoKeys := append(recordApprovals(t, req, creds, bob), again[1])
	r = grantverify.CheckRecordApprovals(twoKeys, 2, s, testInstallID, p.pool(), approverTD, now)
	require.NotNil(t, r)
	assert.Contains(t, r.Error(), "already listed")

	// The requester signing as an approver is refused too.
	self := recordApprovals(t, req, map[string]approverCred{alice.name: p.issue(alice), bob.name: p.issue(bob)}, alice, bob)
	require.NotNil(t, grantverify.CheckRecordApprovals(self, 2, s, testInstallID, p.pool(), approverTD, now))
}

// An approver whose certificate no pinned anchor signed, or whose
// certificate has expired at the host's clock, is refused at the host.
func TestRegulated_HostRefusesUnanchoredOrExpiredApprover(t *testing.T) {
	p := newApproverPKI(t)
	foreign := newApproverPKI(t)
	req := pdRequest("req-uid-1")
	s := subjectOf(t, req)
	now := time.Now()

	unanchored := recordApprovals(t, req, map[string]approverCred{bob.name: p.issue(bob), carol.name: foreign.issue(carol)}, bob, carol)
	r := grantverify.CheckRecordApprovals(unanchored, 2, s, testInstallID, p.pool(), approverTD, now)
	require.NotNil(t, r)
	assert.Contains(t, r.Error(), "approval 2")

	expired := recordApprovals(t, req, map[string]approverCred{bob.name: p.issue(bob),
		carol.name: p.issueFor(carol, nil, now.Add(-2*time.Hour), now.Add(-time.Hour))}, bob, carol)
	r = grantverify.CheckRecordApprovals(expired, 2, s, testInstallID, p.pool(), approverTD, now)
	require.NotNil(t, r)
	assert.Contains(t, r.Error(), "approval 2")

	// Valid when signed, expired at the host's clock when the record
	// arrives: refused.
	valid := recordApprovals(t, req, map[string]approverCred{bob.name: p.issue(bob), carol.name: p.issue(carol)}, bob, carol)
	require.Nil(t, grantverify.CheckRecordApprovals(valid, 2, s, testInstallID, p.pool(), approverTD, now))
	require.NotNil(t, grantverify.CheckRecordApprovals(valid, 2, s, testInstallID, p.pool(), approverTD, now.Add(48*time.Hour)))
}

// An anchor rotation: approvals are verified against the anchors pinned at
// the time of each check, never against those pinned when they were signed.
// While both anchors are pinned (an overlap) an approval certified by
// either verifies; once the old anchor is removed, an approval it certified
// no longer verifies, at the host or in the manager's checker.
func TestRegulated_AnchorRotation(t *testing.T) {
	old, next := newApproverPKI(t), newApproverPKI(t)
	req := pdRequest("req-uid-1")
	s := subjectOf(t, req)
	now := time.Now()
	list := recordApprovals(t, req, map[string]approverCred{bob.name: old.issue(bob), carol.name: next.issue(carol)}, bob, carol)

	overlap := x509.NewCertPool()
	overlap.AddCert(old.anchor)
	overlap.AddCert(next.anchor)
	require.Nil(t, grantverify.CheckRecordApprovals(list, 2, s, testInstallID, overlap, approverTD, now), "the overlap")
	r := grantverify.CheckRecordApprovals(list, 2, s, testInstallID, next.pool(), approverTD, now)
	require.NotNil(t, r, "the old anchor is gone")
	assert.Contains(t, r.Error(), "approval 1")

	digest, err := SpecDigest(req.Spec)
	require.NoError(t, err)
	approval := func(u testUser, c approverCred) *infrav1alpha1.FencingRecoveryApproval {
		a := newApproval("ns", u.name, infrav1alpha1.RecoveryIdentity{Username: u.name, UID: u.uid}, req, digest,
			infrav1alpha1.DecisionApprove)
		sig, err := SignApproval(c.key, c.der, testInstallID, req)
		require.NoError(t, err)
		a.Spec.ApproverSignature = sig
		return a
	}
	bobOld := approval(bob, old.issue(bob))
	both := NewApproverChecker([]*x509.Certificate{old.anchor, next.anchor}, approverTD, testInstallID)
	assert.Empty(t, both.Check(req, bobOld, digest, now), "the overlap")
	rotated := NewApproverChecker([]*x509.Certificate{next.anchor}, approverTD, testInstallID)
	assert.Contains(t, rotated.Check(req, bobOld, digest, now), "does not verify")
}

// cloneEAL deep-copies an approver list.
func cloneEAL(in []*providerv1.EALApproval) []*providerv1.EALApproval {
	out := make([]*providerv1.EALApproval, 0, len(in))
	for _, a := range in {
		out = append(out, &providerv1.EALApproval{ApprovalUid: a.GetApprovalUid(), ApprovalDigest: append([]byte(nil), a.GetApprovalDigest()...),
			IdentityDigest: append([]byte(nil), a.GetIdentityDigest()...), ApproverCertificate: a.GetApproverCertificate(),
			ApproverSignature: a.GetApproverSignature()})
	}
	return out
}
