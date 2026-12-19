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
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/cloudflare/roughtime/protocol"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	infrav1alpha1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1alpha1"
	"github.com/projectbeskar/virtrigaud/internal/authtime"
	"github.com/projectbeskar/virtrigaud/internal/operation"
	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
)

// rtServer is an in-process Roughtime server on the real clock.
type rtServer struct {
	root ed25519.PrivateKey
	peer string
	mu   sync.Mutex
	down bool
	skew time.Duration
}

// rtTransport routes Roughtime queries to in-process servers by address.
type rtTransport struct{ servers map[string]*rtServer }

// Exchange implements authtime.Transport.
func (tr *rtTransport) Exchange(_ context.Context, address string, request []byte) (authtime.Exchange, error) {
	s, ok := tr.servers[address]
	if !ok {
		return authtime.Exchange{}, fmt.Errorf("no route to %s", address)
	}
	s.mu.Lock()
	down := s.down
	s.mu.Unlock()
	if down {
		return authtime.Exchange{}, errors.New("i/o timeout")
	}
	req, err := protocol.ParseRequest(request)
	if err != nil {
		return authtime.Exchange{}, err
	}
	ver, err := protocol.ResponseVersionFromSupported(req.Versions)
	if err != nil {
		return authtime.Exchange{}, err
	}
	_, online, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return authtime.Exchange{}, err
	}
	now := time.Now().Add(s.skew)
	cert, err := protocol.NewCertificate(now.Add(-time.Hour), now.Add(time.Hour), online, s.root)
	if err != nil {
		return authtime.Exchange{}, err
	}
	replies, err := protocol.CreateReplies(ver, []protocol.Request{{Nonce: req.Nonce, Versions: req.Versions}}, now, time.Second, cert)
	if err != nil {
		return authtime.Exchange{}, err
	}
	return authtime.Exchange{Reply: replies[0], Peer: s.peer, RoundTrip: 10 * time.Millisecond}, nil
}

// rtWorld is three reset sources (rt-a, rt-b, rt-c; quorum two) and one
// proof source (rt-proof) of four operators.
type rtWorld struct {
	cfg     authtime.Config
	servers map[string]*rtServer
	clock   *authtime.Clock
}

// newRTWorld builds the world and its clock.
func newRTWorld(t *testing.T) *rtWorld {
	t.Helper()
	w := &rtWorld{servers: map[string]*rtServer{}, cfg: authtime.Config{ResetQuorum: 2}}
	for i, n := range []string{"rt-a", "rt-b", "rt-c", "rt-proof"} {
		pub, root, err := ed25519.GenerateKey(rand.Reader)
		require.NoError(t, err)
		addr := n + ".example.test:2002"
		w.servers[addr] = &rtServer{root: root, peer: fmt.Sprintf("192.0.2.%d:2002", i+1)}
		role := authtime.RoleReset
		if n == "rt-proof" {
			role = authtime.RoleProof
		}
		w.cfg.Sources = append(w.cfg.Sources, authtime.Source{Name: n, Address: addr, Operator: "operator of " + n, Role: role,
			PublicKey: base64.StdEncoding.EncodeToString(pub)})
	}
	require.NoError(t, w.cfg.Validate())
	clock, err := authtime.NewClock(&w.cfg, authtime.ClockOptions{Transport: &rtTransport{servers: w.servers}})
	require.NoError(t, err)
	w.clock = clock
	return w
}

// setDown takes source name's server down or up.
func (w *rtWorld) setDown(name string, down bool) {
	s := w.servers[name+".example.test:2002"]
	s.mu.Lock()
	defer s.mu.Unlock()
	s.down = down
}

// resetSources is the world's reset sources as ResetTimeSources.
func (w *rtWorld) resetSources() []ResetTimeSource {
	reset, _ := RoughtimeSources(w.clock)
	out := make([]ResetTimeSource, 0, len(reset))
	for _, s := range reset {
		out = append(out, s)
	}
	return out
}

// The Roughtime reset sources read the authenticated time of a fresh
// agreement, declare their operators and the digest of the pinned key; a
// source that does not answer is left out under the quorum.
func TestRoughtimeTimeSources_ResetFloor(t *testing.T) {
	ctx := context.Background()
	w := newRTWorld(t)
	reset, proof := RoughtimeSources(w.clock)
	require.Len(t, reset, 3)
	require.Len(t, proof, 1)
	assert.Equal(t, "operator of rt-a", reset[0].IndependenceDomain())
	sum := sha256.Sum256(w.cfg.Sources[0].Key())
	assert.Equal(t, sum[:], reset[0].KeyDigest())

	e := &ResetExecutor{TimeSources: w.resetSources(), TimeQuorum: 2}
	floor, src, err := e.authenticatedFloor(ctx)
	require.NoError(t, err)
	assert.Equal(t, "rt-a,rt-b,rt-c", src.names)
	assert.WithinDuration(t, time.Now(), floor, 5*time.Second)
	assert.False(t, floor.After(time.Now()))

	w.setDown("rt-b", true)
	w2 := &ResetExecutor{TimeSources: newRTWorldSharing(t, w).resetSources(), TimeQuorum: 2}
	_, src, err = w2.authenticatedFloor(ctx)
	require.NoError(t, err)
	assert.Equal(t, "rt-a,rt-c", src.names, "the source that did not answer is not a custody source")
	w.setDown("rt-c", true)
	_, _, err = (&ResetExecutor{TimeSources: newRTWorldSharing(t, w).resetSources(), TimeQuorum: 2}).authenticatedFloor(ctx)
	require.ErrorIs(t, err, authtime.ErrNoQuorum)
}

// newRTWorldSharing is a new clock (no cached sample) over w's servers.
func newRTWorldSharing(t *testing.T, w *rtWorld) *rtWorld {
	clock, err := authtime.NewClock(&w.cfg, authtime.ClockOptions{Transport: &rtTransport{servers: w.servers}})
	require.NoError(t, err)
	return &rtWorld{cfg: w.cfg, servers: w.servers, clock: clock}
}

// A Roughtime prover's proof verifies at the host under the pinned key for
// the host's challenge, and only for it.
func TestRoughtimeProver_VerifiedByHost(t *testing.T) {
	w := newRTWorld(t)
	_, provers := RoughtimeSources(w.clock)
	require.Len(t, provers, 1)
	p := provers[0]
	assert.Equal(t, "rt-proof", p.Name())
	nonce := bytes.Repeat([]byte{0x5a}, grantverify.IDLen)
	proof, err := p.Prove(context.Background(), nonce)
	require.NoError(t, err)
	assert.Empty(t, proof.GetSignature())
	src, _ := w.cfg.Source("rt-proof")
	pins := []grantverify.ClockPin{{Name: "rt-proof", Key: src.Key(), NotAfter: time.Now().Add(time.Hour)}}
	v, r := grantverify.VerifyTimeProof(proof, pins, nonce, time.Now())
	require.Nil(t, r)
	assert.WithinDuration(t, time.Now(), v.Midpoint, 2*time.Second)
	_, r = grantverify.VerifyTimeProof(proof, pins, bytes.Repeat([]byte{0x5b}, grantverify.IDLen), time.Now())
	require.NotNil(t, r, "another challenge")
	_, err = p.Prove(context.Background(), []byte("short"))
	require.Error(t, err)
	w.setDown("rt-proof", true)
	_, err = p.Prove(context.Background(), nonce)
	require.Error(t, err)
}

// domainTime is a fake time source with an independence domain.
type domainTime struct {
	*fakeTime
	domain string
}

// IndependenceDomain implements IndependentTimeSource.
func (d *domainTime) IndependenceDomain() string { return d.domain }

// fakeRecords is a ResetRecords that holds nothing.
type fakeRecords struct{}

// ResetRecord implements ResetRecords.
func (fakeRecords) ResetRecord(context.Context, string, uint64, LogPosition) ([]byte, error) {
	return nil, errors.New("none")
}

// Two time sources of one operator are one authority: the executor refuses
// them (guard fencing-reset-source-domains).
func TestResetExecutor_SourceDomains(t *testing.T) {
	a := &domainTime{fakeTime: &fakeTime{name: "a"}, domain: "Org One"}
	b := &domainTime{fakeTime: &fakeTime{name: "b"}, domain: "org one "}
	e := &ResetExecutor{Restore: &RestoreExecutor{}, Hosts: &fakeResetHosts{}, Records: fakeRecords{}, TimeSources: []ResetTimeSource{a, b}}
	require.ErrorContains(t, e.check(), "independence domain")
	b.domain = ""
	require.ErrorContains(t, e.check(), "independence domain", "an empty domain is refused")
	b.domain = "org two"
	err := e.check()
	if err != nil {
		assert.NotContains(t, err.Error(), "independence domain")
	}
	e.TimeQuorum = 3
	require.ErrorContains(t, e.check(), "time quorum")
}

// With a time quorum, a source that cannot be read is left out; fewer
// readings than the quorum fail (guard fencing-reset-time-quorum); without
// a quorum, any unread source fails as before.
func TestResetExecutor_TimeQuorum(t *testing.T) {
	ctx := context.Background()
	a := &fakeTime{name: "a", radius: time.Second}
	b := &fakeTime{name: "b", radius: time.Second}
	c := &fakeTime{name: "c", radius: time.Second, err: errors.New("down")}
	e := &ResetExecutor{TimeSources: []ResetTimeSource{a, b, c}, TimeQuorum: 2}
	_, src, err := e.authenticatedFloor(ctx)
	require.NoError(t, err)
	assert.Equal(t, "a,b", src.names)
	b.err = errors.New("down too")
	_, _, err = e.authenticatedFloor(ctx)
	require.ErrorContains(t, err, "1 of the 2")
	b.err = nil
	e.TimeQuorum = 0
	_, _, err = e.authenticatedFloor(ctx)
	require.ErrorContains(t, err, "down")
}

// No reset floor is taken while the reset issuer's certificate is not
// valid over the whole authenticated interval (guard
// fencing-reset-issuer-validity).
func TestResetExecutor_IssuerValidity(t *testing.T) {
	ctx := context.Background()
	a := &fakeTime{name: "a", radius: time.Second}
	b := &fakeTime{name: "b", radius: time.Second}
	e := &ResetExecutor{TimeSources: []ResetTimeSource{a, b},
		IssuerCertificate: &x509.Certificate{NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}}
	_, _, err := e.authenticatedFloor(ctx)
	require.NoError(t, err)
	e.IssuerCertificate.NotAfter = time.Now().Add(500 * time.Millisecond)
	_, _, err = e.authenticatedFloor(ctx)
	require.ErrorIs(t, err, authtime.ErrExpired)
	e.IssuerCertificate.NotAfter, e.IssuerCertificate.NotBefore = time.Now().Add(time.Hour), time.Now().Add(-500*time.Millisecond)
	_, _, err = e.authenticatedFloor(ctx)
	require.ErrorIs(t, err, authtime.ErrNotYetValid)
}

// The authenticated time configuration replaces the key-file time sources,
// needs a floor file and a reset issuer, and loads into a clock.
func TestResetFlags_AuthenticatedTime(t *testing.T) {
	w := newRTWorld(t)
	dir := t.TempDir()
	data, err := json.Marshal(w.cfg)
	require.NoError(t, err)
	cfgPath := filepath.Join(dir, "authtime.json")
	require.NoError(t, os.WriteFile(cfgPath, data, 0o600))
	floor := filepath.Join(dir, "floor")

	ok := ResetFlags{IssuerFile: "issuer", AuthTimeConfig: cfgPath, AuthTimeFloorFile: floor}
	require.NoError(t, ok.Check(true))
	require.Error(t, ok.Check(false), "needs the fencing authority")
	for name, f := range map[string]ResetFlags{
		"no floor file":  {IssuerFile: "issuer", AuthTimeConfig: cfgPath},
		"no config":      {IssuerFile: "issuer", AuthTimeFloorFile: floor},
		"no issuer":      {AuthTimeConfig: cfgPath, AuthTimeFloorFile: floor},
		"and key files":  {IssuerFile: "issuer", AuthTimeConfig: cfgPath, AuthTimeFloorFile: floor, TimeSources: []string{"a=x"}},
		"and proof file": {IssuerFile: "issuer", AuthTimeConfig: cfgPath, AuthTimeFloorFile: floor, ProofSources: []string{"a=x"}},
		"and single":     {IssuerFile: "issuer", AuthTimeConfig: cfgPath, AuthTimeFloorFile: floor, SingleTimeSource: true},
	} {
		require.Error(t, f.Check(true), name)
	}
	clock, err := ok.LoadAuthenticatedTime(authtime.NewMetrics())
	require.NoError(t, err)
	assert.Equal(t, 2, clock.Config().ResetQuorum)
	none, err := ResetFlags{}.LoadAuthenticatedTime(nil)
	require.NoError(t, err)
	assert.Nil(t, none)
	require.NoError(t, os.Chmod(cfgPath, 0o666))
	_, err = ok.LoadAuthenticatedTime(nil)
	require.Error(t, err, "a configuration others may write")
}

// A clock-floor reset reads its floor from Roughtime sources end to end:
// with one of three reset sources down, the reset completes under the
// quorum, and its record names the two sources that answered, with the
// digests of their pinned keys.
func TestReset_RoughtimeEndToEnd(t *testing.T) {
	f := newResetFixture(t, time.Nanosecond)
	w := newRTWorld(t)
	w.setDown("rt-b", true)
	f.e.TimeSources, f.e.TimeQuorum, f.e.Clock = w.resetSources(), 2, w.clock
	ch := string(f.provider.UID)
	req := f.runToAdvance(t)
	require.NoError(t, f.reconcile(req))
	require.Equal(t, infrav1alpha1.PhaseCompleted, f.get(req).Status.Phase, "%+v", execCondition(f.get(req)))
	rec := f.resetRecord(ch, string(req.UID))
	require.NotNil(t, rec)
	assert.Equal(t, "rt-a,rt-c", rec.Reset.CustodySource)
	a, _ := w.cfg.Source("rt-a")
	c, _ := w.cfg.Source("rt-c")
	assert.Equal(t, []string{hex.EncodeToString(a.KeyDigest()), hex.EncodeToString(c.KeyDigest())}, rec.Reset.CustodySourceKeyDigests)
	assert.Equal(t, 1, f.hosts.appliedCount("h-ch"))

	// The stored record carries the evidence; an auditor re-verifies it
	// from the record alone, and a tampered record does not read back.
	require.Len(t, rec.Reset.TimeEvidence, 2)
	blob, err := f.olog.ResetRecord(context.Background(), ch, 2, rec.Position)
	require.NoError(t, err)
	sb, _, err := operation.CeremonyRecordOf(blob)
	require.NoError(t, err)
	m, err := operation.DecodeAuthorityRecord(sb.GetBody())
	require.NoError(t, err)
	require.Len(t, m.GetClockFloorReset().GetTimeEvidence(), 2)
	stored := *rec
	stored.Reset = nil
	require.NoError(t, resetOf(m, &stored))
	keys := map[string]ed25519.PublicKey{"rt-a": a.Key(), "rt-c": c.Key()}
	require.NoError(t, VerifyResetTimeEvidence(stored.Reset, keys))
	tampered := proto.CloneOf(m)
	reply := tampered.GetClockFloorReset().GetTimeEvidence()[1].GetReply()
	reply[len(reply)/2] ^= 1
	again := *rec
	again.Reset = nil
	require.ErrorIs(t, resetOf(tampered, &again), errRecordInvalid)
}
