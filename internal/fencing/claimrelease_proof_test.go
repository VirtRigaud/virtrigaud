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
	"bytes"
	"encoding/hex"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	infrav1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// proofTarget is a claim target on host h1 for the proof tests.
func proofTarget() claimTarget {
	b := bytes.Repeat([]byte{0xcd}, 16)
	return claimTarget{host: "h1", ownerUID: "11111111-2222-3333-4444-555555555555", bindingID: b,
		binding: infrav1beta1.NetworkClaimBinding{Host: "h1", ID: hex.EncodeToString(b)}}
}

// goodProof is a proof for proofTarget verified at at.
func goodProof(at time.Time) ClaimPlacementAnswer {
	t := proofTarget()
	return ClaimPlacementAnswer{Verified: true, HostID: t.host, EnrolmentID: bytes.Repeat([]byte{0x01}, 16), VMUID: t.ownerUID,
		BindingID: bytes.Clone(t.bindingID), Presence: providerv1.VMPresence_VM_PRESENCE_DELETED,
		AnswerDigest: bytes.Repeat([]byte{0x02}, 32), VerifiedAt: at}
}

// judgeClaimProof accepts only a verified DELETED answer of the claims'
// host about their VM uid and binding, made at or after the claims were
// read, at most ClaimProofMaxAge old, naming its enrolment and digest.
func TestJudgeClaimProof(t *testing.T) {
	read := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	now := read.Add(time.Second)
	assert.Empty(t, judgeClaimProof(goodProof(read), proofTarget(), read, now))
	assert.Empty(t, judgeClaimProof(goodProof(read), proofTarget(), read, read.Add(ClaimProofMaxAge)), "at the bound")
	for name, edit := range map[string]func(*ClaimPlacementAnswer){
		"unverified":     func(a *ClaimPlacementAnswer) { a.Verified = false },
		"other host":     func(a *ClaimPlacementAnswer) { a.HostID = "h2" },
		"other VM":       func(a *ClaimPlacementAnswer) { a.VMUID = "99999999-2222-3333-4444-555555555555" },
		"other binding":  func(a *ClaimPlacementAnswer) { a.BindingID = bytes.Repeat([]byte{0xce}, 16) },
		"no binding":     func(a *ClaimPlacementAnswer) { a.BindingID = nil },
		"present":        func(a *ClaimPlacementAnswer) { a.Presence = providerv1.VMPresence_VM_PRESENCE_PRESENT },
		"creating":       func(a *ClaimPlacementAnswer) { a.Presence = providerv1.VMPresence_VM_PRESENCE_CREATING },
		"other binding2": func(a *ClaimPlacementAnswer) { a.Presence = providerv1.VMPresence_VM_PRESENCE_OTHER_BINDING },
		"no record":      func(a *ClaimPlacementAnswer) { a.Presence = providerv1.VMPresence_VM_PRESENCE_NO_RECORD },
		"unspecified":    func(a *ClaimPlacementAnswer) { a.Presence = providerv1.VMPresence_VM_PRESENCE_UNSPECIFIED },
		"before read":    func(a *ClaimPlacementAnswer) { a.VerifiedAt = read.Add(-time.Nanosecond) },
		"no enrolment":   func(a *ClaimPlacementAnswer) { a.EnrolmentID = nil },
		"no digest":      func(a *ClaimPlacementAnswer) { a.AnswerDigest = a.AnswerDigest[:31] },
	} {
		a := goodProof(read)
		edit(&a)
		assert.NotEmpty(t, judgeClaimProof(a, proofTarget(), read, now), name)
	}
	assert.Contains(t, judgeClaimProof(goodProof(read), proofTarget(), read, read.Add(ClaimProofMaxAge+time.Nanosecond)), "older than")
}

// validClaimRelease is a well-formed claim release record.
func validClaimRelease() *ClaimReleaseRecord {
	return &ClaimReleaseRecord{VMUID: "11111111-2222-3333-4444-555555555555", BindingID: bytes.Repeat([]byte{0xcd}, 16),
		Claims: []string{"nac-a", "nac-b"}, Proof: ClaimProofPlacementDeleted, AnswerDigest: bytes.Repeat([]byte{0x02}, 32)}
}

// claimReleaseLogRecord is a per-host claim_release record carrying c.
func claimReleaseLogRecord(c *ClaimReleaseRecord) LogRecord {
	return LogRecord{Kind: LogRecordHostAction, HostID: "h1", EnrolmentID: strings.Repeat("01", 16),
		HostAction: &HostActionRecord{Action: HostActionClaimRelease, RequestUID: "req-1", SpecDigest: strings.Repeat("ab", 32),
			ClaimRelease: c}}
}

// A claim release record names exactly its fields: a per-host record with
// a well-formed claim release and nothing an other action uses; no other
// action, and no Provider-level record, carries one. It survives the wire
// form unchanged.
func TestClaimReleaseRecordShape(t *testing.T) {
	require.NoError(t, checkHostAction(claimReleaseLogRecord(validClaimRelease())))
	for name, edit := range map[string]func(*ClaimReleaseRecord){
		"no VM uid":       func(c *ClaimReleaseRecord) { c.VMUID = "" },
		"short binding":   func(c *ClaimReleaseRecord) { c.BindingID = c.BindingID[:15] },
		"no claims":       func(c *ClaimReleaseRecord) { c.Claims = nil },
		"unsorted claims": func(c *ClaimReleaseRecord) { c.Claims = []string{"nac-b", "nac-a"} },
		"duplicate claim": func(c *ClaimReleaseRecord) { c.Claims = []string{"nac-a", "nac-a"} },
		"empty claim":     func(c *ClaimReleaseRecord) { c.Claims = []string{""} },
		"unknown proof":   func(c *ClaimReleaseRecord) { c.Proof = "host_fenced" },
		"short digest":    func(c *ClaimReleaseRecord) { c.AnswerDigest = c.AnswerDigest[:31] },
	} {
		c := validClaimRelease()
		edit(c)
		assert.ErrorIs(t, checkHostAction(claimReleaseLogRecord(c)), errRecordInvalid, name)
	}
	none := claimReleaseLogRecord(nil)
	assert.ErrorIs(t, checkHostAction(none), errRecordInvalid, "a claim release without its content")
	other := claimReleaseLogRecord(validClaimRelease())
	other.HostAction.Action = HostActionReenrol
	other.HostAction.RekeyRequest = "2026-12-01T10:00:00Z"
	assert.ErrorIs(t, checkHostAction(other), errRecordInvalid, "a claim release on another action")
	store := claimReleaseLogRecord(validClaimRelease())
	store.HostAction.StoreID = strings.Repeat("02", 16)
	assert.ErrorIs(t, checkHostAction(store), errRecordInvalid, "a claim release names no store")
	provider := claimReleaseLogRecord(validClaimRelease())
	provider.HostID, provider.EnrolmentID, provider.HostAction.Finished = "", "", true
	assert.ErrorIs(t, checkHostAction(provider), errRecordInvalid, "a failed release's finished record carries no claim release")
	provider.HostAction.Completed = true
	assert.ErrorIs(t, checkHostAction(provider), errRecordInvalid, "a completed release's finished record names the signing enrolment")
	provider.HostAction.ClaimRelease.EnrolmentID = bytes.Repeat([]byte{0x03}, 16)
	require.NoError(t, checkHostAction(provider), "the finished record of a completed release names the proof it used")
	provider.HostAction.Action = HostActionQuarantine
	assert.ErrorIs(t, checkHostAction(provider), errRecordInvalid, "only a claim release's finished record")
	withEnrol := claimReleaseLogRecord(validClaimRelease())
	withEnrol.HostAction.ClaimRelease.EnrolmentID = bytes.Repeat([]byte{0x03}, 16)
	assert.ErrorIs(t, checkHostAction(withEnrol), errRecordInvalid, "a per-host record's enrolment is its own")

	rec := claimReleaseLogRecord(validClaimRelease())
	rec.HostAction.ClaimRelease.EnrolmentID = bytes.Repeat([]byte{0x03}, 16)
	m, err := hostActionMessage(*rec.HostAction)
	require.NoError(t, err)
	b, err := proto.Marshal(m)
	require.NoError(t, err)
	back := &providerv1.HostAction{}
	require.NoError(t, proto.Unmarshal(b, back))
	spec, err := hex.DecodeString(rec.HostAction.SpecDigest)
	require.NoError(t, err)
	got := hostActionRecordOf(back, rec.HostAction.RequestUID, spec)
	assert.True(t, got.Equal(*rec.HostAction))
	changed := *got
	cr := *got.ClaimRelease
	cr.Claims = []string{"nac-a"}
	changed.ClaimRelease = &cr
	assert.False(t, changed.Equal(*rec.HostAction), "another claim list is another record")
}
