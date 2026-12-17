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

package grantverify

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"testing"
	"time"

	"github.com/cloudflare/roughtime/protocol"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"

	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// roughtimeServer signs Roughtime replies with root through a delegated
// online key (the library's server side).
type roughtimeServer struct {
	root   ed25519.PrivateKey
	radius time.Duration
	vers   []protocol.Version
}

func newRoughtimeServer(t *testing.T) *roughtimeServer {
	_, root, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	return &roughtimeServer{root: root, radius: 3 * time.Second, vers: roughtimeVersions}
}

// reply asks the server at now for a reply to the proof request of source
// and the challenge nonce.
func (s *roughtimeServer) reply(t *testing.T, source string, nonce []byte, now time.Time) []byte {
	_, _, req, err := protocol.CreateRequest(s.vers, bytes.NewReader(RoughtimeProofBlind(source, nonce)), nil,
		s.root.Public().(ed25519.PublicKey))
	require.NoError(t, err)
	parsed, err := protocol.ParseRequest(req)
	require.NoError(t, err)
	ver, err := protocol.ResponseVersionFromSupported(parsed.Versions)
	require.NoError(t, err)
	_, online, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	cert, err := protocol.NewCertificate(now.Add(-time.Hour), now.Add(time.Hour), online, s.root)
	require.NoError(t, err)
	replies, err := protocol.CreateReplies(ver, []protocol.Request{{Nonce: parsed.Nonce, Versions: parsed.Versions}}, now,
		s.radius, cert)
	require.NoError(t, err)
	return replies[0]
}

// proof is the Roughtime proof of reply, naming midpoint and radius.
func roughtimeProof(source string, nonce, reply []byte, mid time.Time, radius time.Duration) *providerv1.TimeProof {
	return &providerv1.TimeProof{Source: source, Nonce: nonce, Midpoint: timestamppb.New(mid),
		RadiusMs: uint32(radius.Milliseconds()), RoughtimeReply: reply} // #nosec G115 -- a test radius
}

// A Roughtime proof verifies under the pinned key for the host's own
// challenge; every other proof is refused.
func TestVerifyTimeProof_Roughtime(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	srv := newRoughtimeServer(t)
	pins := []ClockPin{{Name: "rt-proof", Key: srv.root.Public().(ed25519.PublicKey), NotAfter: now.Add(time.Hour)}}
	nonce := bytes.Repeat([]byte{0x42}, IDLen)
	reply := srv.reply(t, "rt-proof", nonce, now)

	got, r := VerifyTimeProof(roughtimeProof("rt-proof", nonce, reply, now, 3*time.Second), pins, nonce, now)
	require.Nil(t, r)
	assert.Equal(t, "rt-proof", got.Source)
	assert.True(t, got.Midpoint.Equal(now))
	assert.Equal(t, 3*time.Second, got.Radius)

	_, other, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	impostor := &roughtimeServer{root: other, radius: 3 * time.Second, vers: roughtimeVersions}
	altered := append([]byte(nil), reply...)
	altered[len(altered)-50] ^= 0x01
	both := roughtimeProof("rt-proof", nonce, reply, now, 3*time.Second)
	both.Signature = make([]byte, ed25519.SignatureSize)

	for name, p := range map[string]*providerv1.TimeProof{
		"another key":         roughtimeProof("rt-proof", nonce, impostor.reply(t, "rt-proof", nonce, now), now, 3*time.Second),
		"altered":             roughtimeProof("rt-proof", nonce, altered, now, 3*time.Second),
		"bound to a source":   roughtimeProof("rt-proof", nonce, srv.reply(t, "rt-other", nonce, now), now, 3*time.Second),
		"with a signature":    both,
		"oversized":           roughtimeProof("rt-proof", nonce, append(append([]byte(nil), reply...), make([]byte, MaxRoughtimeReply)...), now, 3*time.Second),
		"unpinned source":     roughtimeProof("rt-c", nonce, srv.reply(t, "rt-c", nonce, now), now, 3*time.Second),
		"proof for elsewhere": roughtimeProof("rt-proof", bytes.Repeat([]byte{0x43}, IDLen), reply, now, 3*time.Second),
	} {
		t.Run(name, func(t *testing.T) {
			_, r := VerifyTimeProof(p, pins, nonce, now)
			require.NotNil(t, r)
			assert.Equal(t, RuleTimeProof, r.Rule)
		})
	}
}

// A reply fetched for an earlier challenge does not prove the time for a
// new one, though it names the new challenge's nonce in the proof.
func TestVerifyTimeProof_RoughtimeReplay(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	srv := newRoughtimeServer(t)
	pins := []ClockPin{{Name: "rt-proof", Key: srv.root.Public().(ed25519.PublicKey), NotAfter: now.Add(time.Hour)}}
	old := bytes.Repeat([]byte{0x01}, IDLen)
	fresh := bytes.Repeat([]byte{0x02}, IDLen)
	_, r := VerifyTimeProof(roughtimeProof("rt-proof", fresh, srv.reply(t, "rt-proof", old, now.Add(-time.Hour)), now.Add(-time.Hour),
		3*time.Second), pins, fresh, now)
	require.NotNil(t, r)
}

// A reply whose signed radius is above MaxTimeProofRadius is refused.
func TestVerifyTimeProof_RoughtimeRadius(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	srv := newRoughtimeServer(t)
	srv.radius = 20 * time.Second
	pins := []ClockPin{{Name: "rt-proof", Key: srv.root.Public().(ed25519.PublicKey), NotAfter: now.Add(time.Hour)}}
	nonce := bytes.Repeat([]byte{0x42}, IDLen)
	_, r := VerifyTimeProof(roughtimeProof("rt-proof", nonce, srv.reply(t, "rt-proof", nonce, now), now, 20*time.Second), pins, nonce,
		now)
	require.NotNil(t, r)
}

// A proof that names a midpoint other than the one its reply signs is
// refused.
func TestVerifyTimeProof_RoughtimeFields(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	srv := newRoughtimeServer(t)
	pins := []ClockPin{{Name: "rt-proof", Key: srv.root.Public().(ed25519.PublicKey), NotAfter: now.Add(time.Hour)}}
	nonce := bytes.Repeat([]byte{0x42}, IDLen)
	_, r := VerifyTimeProof(roughtimeProof("rt-proof", nonce, srv.reply(t, "rt-proof", nonce, now), now.Add(time.Hour), 3*time.Second),
		pins, nonce, now)
	require.NotNil(t, r)
}

// A draft-08 server's reply verifies too.
func TestVerifyTimeProof_RoughtimeDraft08(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	srv := newRoughtimeServer(t)
	srv.vers = []protocol.Version{protocol.VersionDraft08}
	pins := []ClockPin{{Name: "rt-proof", Key: srv.root.Public().(ed25519.PublicKey), NotAfter: now.Add(time.Hour)}}
	nonce := bytes.Repeat([]byte{0x42}, IDLen)
	_, r := VerifyTimeProof(roughtimeProof("rt-proof", nonce, srv.reply(t, "rt-proof", nonce, now), now, 3*time.Second), pins, nonce, now)
	require.Nil(t, r)
}

// The proof nonce is the chain nonce of no previous reply and the blind,
// and depends on the source and the challenge.
func TestRoughtimeProofNonce(t *testing.T) {
	n := bytes.Repeat([]byte{7}, IDLen)
	a := RoughtimeProofNonce("a", n)
	require.Len(t, a, 32)
	assert.NotEqual(t, a, RoughtimeProofNonce("b", n))
	assert.NotEqual(t, a, RoughtimeProofNonce("a", bytes.Repeat([]byte{8}, IDLen)))
	want := make([]byte, 32)
	protocol.CalculateChainNonce(want, nil, RoughtimeProofBlind("a", n))
	assert.Equal(t, want, a)
}
