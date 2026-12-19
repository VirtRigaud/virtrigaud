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

package authtime

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An agreement of honest sources contains the true time, raises and
// persists the floor, and its evidence verifies again as one chain.
func TestClock_SampleAgrees(t *testing.T) {
	w := newWorld(t, 3)
	c := w.clock()
	s, err := c.Sample(context.Background())
	require.NoError(t, err)
	assert.False(t, s.Agreement.Lower.After(w.now()), "lower %s after truth %s", s.Agreement.Lower, w.now())
	assert.False(t, s.Agreement.Upper.Before(w.now()))
	assert.LessOrEqual(t, s.Agreement.Radius(), 2*time.Second)
	floor, err := w.store.Load()
	require.NoError(t, err)
	assert.Equal(t, s.Agreement.Lower, floor)
	require.Len(t, s.Evidence, 3)
	keys := map[string]ed25519.PublicKey{}
	for _, src := range w.cfg.Sources {
		keys[src.Name] = src.Key()
	}
	require.NoError(t, VerifyChain(s.Evidence, keys))
	assert.Nil(t, s.Evidence[0].Prev)
	assert.Equal(t, s.Evidence[0].Reply, s.Evidence[1].Prev)
	assert.Equal(t, 1.0, testutil.ToFloat64(w.metrics.samples.WithLabelValues(SampleOK)))
	assert.Equal(t, 1.0, testutil.ToFloat64(w.metrics.queries.WithLabelValues("r2", ResultOK)))
}

// A reply signed under a key other than the pinned one does not verify.
func TestClock_WrongKey(t *testing.T) {
	w := newWorld(t, 2)
	_, other, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	w.server("r1").signer = other
	_, err = w.clock().Sample(context.Background())
	require.ErrorIs(t, err, ErrNoQuorum)
	assert.Equal(t, 1.0, testutil.ToFloat64(w.metrics.queries.WithLabelValues("r1", ResultInvalid)))
}

// A reply whose signature is altered does not verify.
func TestClock_InvalidSignature(t *testing.T) {
	w := newWorld(t, 2)
	w.server("r2").tamper = func(b []byte) []byte {
		b[len(b)/2] ^= 0x01
		return b
	}
	_, err := w.clock().Sample(context.Background())
	require.ErrorIs(t, err, ErrNoQuorum)
	assert.Equal(t, 1.0, testutil.ToFloat64(w.metrics.queries.WithLabelValues("r2", ResultInvalid)))
}

// A server that replays an earlier reply (signed for another nonce) is
// refused: every request carries a fresh nonce.
func TestClock_ReplayedReply(t *testing.T) {
	w := newWorld(t, 2)
	c := w.clock()
	_, err := c.Sample(context.Background())
	require.NoError(t, err)
	w.server("r1").replay = true
	w.mono.advance(time.Minute)
	_, err = c.Sample(context.Background())
	require.ErrorIs(t, err, ErrNoQuorum)
	assert.Equal(t, 1.0, testutil.ToFloat64(w.metrics.queries.WithLabelValues("r1", ResultInvalid)))
}

// A reply whose radius is above the maximum is left out.
func TestClock_ExcessiveRadius(t *testing.T) {
	w := newWorld(t, 2)
	w.server("r1").radius = 30 * time.Second
	_, err := w.clock().Sample(context.Background())
	require.ErrorIs(t, err, ErrNoQuorum)
	assert.Equal(t, 1.0, testutil.ToFloat64(w.metrics.queries.WithLabelValues("r1", ResultRadius)))
}

// A reply that took longer than the maximum round trip is left out.
func TestClock_ExcessiveRoundTrip(t *testing.T) {
	w := newWorld(t, 2)
	w.server("r2").rtt = 5 * time.Second
	_, err := w.clock().Sample(context.Background())
	require.ErrorIs(t, err, ErrNoQuorum)
	assert.Equal(t, 1.0, testutil.ToFloat64(w.metrics.queries.WithLabelValues("r2", ResultRoundTrip)))
}

// Two sources a minute apart disagree: the sample fails rather than
// outvoting either, and the floor stays.
func TestClock_SkewBetweenSources(t *testing.T) {
	w := newWorld(t, 3)
	w.cfg.ResetQuorum = 2
	w.server("r3").clock = func() time.Time { return w.now().Add(time.Minute) }
	_, err := w.clock().Sample(context.Background())
	require.ErrorIs(t, err, ErrDisagreement)
	floor, _ := w.store.Load()
	assert.True(t, floor.IsZero())
	assert.Equal(t, 1.0, testutil.ToFloat64(w.metrics.samples.WithLabelValues(SampleDisagreement)))
}

// Skew within the radii plus the tolerance agrees.
func TestClock_SmallSkewAgrees(t *testing.T) {
	w := newWorld(t, 2)
	w.server("r2").clock = func() time.Time { return w.now().Add(2 * time.Second) }
	_, err := w.clock().Sample(context.Background())
	require.NoError(t, err)
}

// With a quorum of two of three, one source down is tolerated and two are
// not.
func TestClock_Quorum(t *testing.T) {
	w := newWorld(t, 3)
	w.cfg.ResetQuorum = 2
	c := w.clock()
	w.server("r2").down = true
	s, err := c.Sample(context.Background())
	require.NoError(t, err)
	assert.Len(t, s.Evidence, 2)
	assert.Equal(t, s.Evidence[0].Reply, s.Evidence[1].Prev, "the chain skips the source that did not answer")
	w.server("r3").down = true
	_, err = c.Sample(context.Background())
	require.ErrorIs(t, err, ErrNoQuorum)
	assert.Equal(t, 1.0, testutil.ToFloat64(w.metrics.samples.WithLabelValues(SampleNoQuorum)))
	assert.Equal(t, 2.0, testutil.ToFloat64(w.metrics.queries.WithLabelValues("r2", ResultUnreachable)))
}

// Two sources answering from one network address are not independent.
func TestClock_SharedPeer(t *testing.T) {
	w := newWorld(t, 2)
	w.server("r2").peer = "192.0.2.1:4000"
	_, err := w.clock().Sample(context.Background())
	require.ErrorIs(t, err, ErrNotIndependent)
}

// Sources that agree on a time before the persisted floor (a rollback of
// the sources, or of a restored floor) fail closed; the floor stays.
func TestClock_Rollback(t *testing.T) {
	w := newWorld(t, 2)
	future := w.now().Add(time.Hour)
	require.NoError(t, w.store.Store(future))
	_, err := w.clock().Sample(context.Background())
	require.ErrorIs(t, err, ErrRollback)
	floor, _ := w.store.Load()
	assert.Equal(t, future, floor)
	assert.Equal(t, 1.0, testutil.ToFloat64(w.metrics.samples.WithLabelValues(SampleRollback)))
}

// A floor that cannot be persisted fails the sample: nothing is used that
// a restart could forget.
func TestClock_FloorPersistFirst(t *testing.T) {
	w := newWorld(t, 2)
	w.store = &MemFloorStore{Fail: errors.New("disk full")}
	c := w.clock()
	_, err := c.Sample(context.Background())
	require.ErrorIs(t, err, ErrPersist)
	_, err = c.Now()
	require.ErrorIs(t, err, ErrNoAgreement)
}

// The floor survives a restart; a restarted clock has no agreement until
// the sources agree again, and then not before the floor.
func TestClock_RestoredState(t *testing.T) {
	w := newWorld(t, 2)
	w.store = &FileFloorStore{Path: filepath.Join(t.TempDir(), "floor")}
	c := w.clock()
	s, err := c.Sample(context.Background())
	require.NoError(t, err)

	w.mono = &fakeMono{d: 10 * time.Minute} // a new process: a new monotonic clock, time has passed
	w.truth = w.truth.Add(-10 * time.Minute).Add(time.Hour)
	c2 := w.clock()
	assert.Equal(t, s.Agreement.Lower, c2.Floor())
	_, err = c2.Now()
	require.ErrorIs(t, err, ErrNoAgreement)
	s2, err := c2.Sample(context.Background())
	require.NoError(t, err)
	assert.True(t, s2.Agreement.Lower.After(s.Agreement.Lower))

	// Every source turned back by a day after the restart: refused.
	for _, srv := range w.servers {
		srv.clock = func() time.Time { return w.now().Add(-24 * time.Hour) }
	}
	_, err = w.clock().Sample(context.Background())
	require.ErrorIs(t, err, ErrRollback)
}

// The manager's wall clock stepping back changes nothing: authenticated
// time runs on the sources and the monotonic clock.
func TestClock_LocalClockRollback(t *testing.T) {
	w := newWorld(t, 2)
	c := w.clock()
	_, err := c.Sample(context.Background())
	require.NoError(t, err)
	w.wall = w.wall.Add(-48 * time.Hour)
	w.mono.advance(5 * time.Minute)
	now, err := c.Now()
	require.NoError(t, err)
	assert.False(t, now.Lower.After(w.now()))
	assert.False(t, now.Upper.Before(w.now()))
	_, err = c.Sample(context.Background())
	require.NoError(t, err)
	assert.InDelta(t, (-48*time.Hour - 5*time.Minute).Seconds(), testutil.ToFloat64(w.metrics.localOffset), 5)
}

// Offline, the last agreement is extrapolated with a widening drift bound
// for at most the maximum offline duration, then fails closed.
func TestClock_ProlongedOffline(t *testing.T) {
	w := newWorld(t, 2)
	c := w.clock()
	s, err := c.Sample(context.Background())
	require.NoError(t, err)
	for _, srv := range w.servers {
		srv.down = true
	}
	w.mono.advance(50 * time.Minute)
	now, err := c.Now()
	require.NoError(t, err)
	assert.False(t, now.Lower.After(w.now()))
	assert.False(t, now.Upper.Before(w.now()))
	assert.Greater(t, now.Radius(), s.Agreement.Radius(), "the drift bound widens the interval")
	_, err = c.Sample(context.Background())
	require.ErrorIs(t, err, ErrNoQuorum)
	w.mono.advance(11 * time.Minute)
	_, err = c.Now()
	require.ErrorIs(t, err, ErrStale)
	require.ErrorIs(t, c.CheckCertificate(&x509.Certificate{NotBefore: w.now().Add(-time.Hour), NotAfter: w.now().Add(time.Hour)}),
		ErrStale)
}

// Fresh reuses a sample within the maximum evidence age and samples again
// after it.
func TestClock_FreshReuse(t *testing.T) {
	w := newWorld(t, 2)
	c := w.clock()
	_, err := c.Fresh(context.Background())
	require.NoError(t, err)
	w.mono.advance(10 * time.Second)
	_, err = c.Fresh(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 1, w.server("r1").calls)
	w.mono.advance(time.Minute)
	_, err = c.Fresh(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 2, w.server("r1").calls)
}

// A source's interval comes from a fresh sample, extrapolated; a source
// that did not answer has none.
func TestClock_SourceInterval(t *testing.T) {
	w := newWorld(t, 3)
	w.cfg.ResetQuorum = 2
	w.server("r3").down = true
	c := w.clock()
	i, err := c.SourceInterval(context.Background(), "r1")
	require.NoError(t, err)
	assert.False(t, i.Lower.After(w.now()))
	_, err = c.SourceInterval(context.Background(), "r3")
	require.Error(t, err)
}

// A proof is bound to the blind it is asked with, verifies, and is not
// relayed when it lies before the floor.
func TestClock_Prove(t *testing.T) {
	w := newWorld(t, 2)
	c := w.clock()
	blind := make([]byte, GoogleNonceSize)
	blind[0] = 7
	ev, err := c.Prove(context.Background(), "p1", blind)
	require.NoError(t, err)
	assert.Equal(t, ChainNonce(nil, blind[:NonceSize]), ev.Nonce)
	_, err = c.Prove(context.Background(), "p1", blind[:NonceSize])
	require.Error(t, err, "a proof blind is 64 bytes")
	src, _ := w.cfg.Source("p1")
	require.NoError(t, VerifyEvidence(ev, src.Key()))
	_, err = c.Prove(context.Background(), "r1", blind)
	require.Error(t, err, "a reset source is not a proof source")

	require.NoError(t, w.store.Store(w.now().Add(time.Hour)))
	c = w.clock()
	_, err = c.Prove(context.Background(), "p1", blind)
	var qe *QueryError
	require.ErrorAs(t, err, &qe)
	assert.Equal(t, ResultBelowFloor, qe.Result)
}

// A validity window must hold over the whole authenticated interval.
func TestInterval_CheckValidity(t *testing.T) {
	t0 := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	i := Interval{Lower: t0.Add(-3 * time.Second), Upper: t0.Add(3 * time.Second)}
	require.NoError(t, i.CheckValidity(t0.Add(-time.Hour), t0.Add(time.Hour)))
	require.ErrorIs(t, i.CheckValidity(t0.Add(-time.Hour), t0.Add(time.Second)), ErrExpired)
	require.ErrorIs(t, i.CheckValidity(t0.Add(-time.Second), t0.Add(time.Hour)), ErrNotYetValid)
}

// CheckCertificate checks a certificate at the authenticated time.
func TestClock_CheckCertificate(t *testing.T) {
	w := newWorld(t, 2)
	c := w.clock()
	cert := &x509.Certificate{NotBefore: w.now().Add(-time.Hour), NotAfter: w.now().Add(10 * time.Minute)}
	require.ErrorIs(t, c.CheckCertificate(cert), ErrNoAgreement)
	_, err := c.Sample(context.Background())
	require.NoError(t, err)
	require.NoError(t, c.CheckCertificate(cert))
	w.mono.advance(10 * time.Minute)
	require.ErrorIs(t, c.CheckCertificate(cert), ErrExpired)
}

// A source configured for Google-Roughtime is asked in it (64-byte nonces,
// microsecond times) and agrees with IETF sources; its evidence verifies.
func TestClock_GoogleRoughtimeSource(t *testing.T) {
	w := newWorld(t, 3)
	w.cfg.Sources[1].Protocol = ProtocolGoogle
	w.cfg.Sources[3].Protocol = ProtocolGoogle
	c := w.clock()
	s, err := c.Sample(context.Background())
	require.NoError(t, err)
	require.Len(t, s.Evidence, 3)
	assert.Len(t, s.Evidence[1].Nonce, GoogleNonceSize)
	assert.Equal(t, ProtocolGoogle, s.Evidence[1].Protocol)
	keys := map[string]ed25519.PublicKey{}
	for _, src := range w.cfg.Sources {
		keys[src.Name] = src.Key()
	}
	require.NoError(t, VerifyChain(s.Evidence, keys))
	blind := make([]byte, GoogleNonceSize)
	ev, err := c.Prove(context.Background(), "p1", blind)
	require.NoError(t, err)
	assert.Equal(t, ChainNonce(nil, blind), ev.Nonce)
	require.NoError(t, VerifyEvidence(ev, keys["p1"]))
	ev.Protocol = ProtocolIETF
	require.Error(t, VerifyEvidence(ev, keys["p1"]), "evidence is verified in its own protocol")
}

// An IPv4 peer and its IPv4-mapped IPv6 spelling are one address.
func TestClock_SharedPeerMapped(t *testing.T) {
	w := newWorld(t, 2)
	w.server("r2").peer = "[::ffff:192.0.2.1]:2002"
	_, err := w.clock().Sample(context.Background())
	require.ErrorIs(t, err, ErrNotIndependent)
	assert.Equal(t, "192.0.2.1", peerHost("[::ffff:192.0.2.1]:4000"))
	assert.Equal(t, "2001:db8::1", peerHost("[2001:db8::1%eth0]:4000"))
	assert.Equal(t, "time.example.test", peerHost("TIME.example.test.:2002"))
}

// RaiseFloor persists a floor learnt from elsewhere first; sources behind
// it are then refused, and a lower value changes nothing.
func TestClock_RaiseFloor(t *testing.T) {
	w := newWorld(t, 2)
	c := w.clock()
	future := w.now().Add(time.Hour)
	require.NoError(t, c.RaiseFloor(future))
	require.NoError(t, c.RaiseFloor(future.Add(-time.Minute)))
	assert.True(t, c.Floor().Equal(future))
	stored, err := w.store.Load()
	require.NoError(t, err)
	assert.True(t, stored.Equal(future))
	_, err = c.Sample(context.Background())
	require.ErrorIs(t, err, ErrRollback)
	failing := &MemFloorStore{Fail: errors.New("disk full")}
	w.store = failing
	require.ErrorIs(t, w.clock().RaiseFloor(future), ErrPersist)
}
