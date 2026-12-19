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
	"encoding/base64"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/cloudflare/roughtime/protocol"
	"github.com/stretchr/testify/require"
)

// testServer is an in-process Roughtime server: the protocol package's
// server side, signing with a root key through a delegated online key.
type testServer struct {
	t      *testing.T
	root   ed25519.PrivateKey
	signer ed25519.PrivateKey // the root key the delegation is signed with (root unless a test swaps it)
	clock  func() time.Time
	radius time.Duration
	rtt    time.Duration
	peer   string

	mu     sync.Mutex
	calls  int
	last   []byte
	down   bool
	replay bool
	tamper func([]byte) []byte
}

// newTestServer returns a server whose clock is clock, with a 1 s radius.
func newTestServer(t *testing.T, peer string, clock func() time.Time) *testServer {
	_, root, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	return &testServer{t: t, root: root, signer: root, clock: clock, radius: time.Second, rtt: 20 * time.Millisecond, peer: peer}
}

// pub is the server's pinned public key.
func (s *testServer) pub() ed25519.PublicKey { return pubOf(s.root) }

// pubOf is k's public key.
func pubOf(k ed25519.PrivateKey) ed25519.PublicKey {
	p, _ := k.Public().(ed25519.PublicKey)
	return p
}

// answer builds the reply to one request.
func (s *testServer) answer(request []byte) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	if s.down {
		return nil, errors.New("i/o timeout")
	}
	if s.replay && s.last != nil {
		return s.last, nil
	}
	req, err := protocol.ParseRequest(request)
	if err != nil {
		return nil, err
	}
	ver, err := protocol.ResponseVersionFromSupported(req.Versions)
	if err != nil {
		return nil, err
	}
	now := s.clock()
	_, online, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	cert, err := protocol.NewCertificate(now.Add(-time.Hour), now.Add(time.Hour), online, s.signer)
	if err != nil {
		return nil, err
	}
	// Only the exported fields: the server answers whatever key the client
	// expected (an impostor would).
	replies, err := protocol.CreateReplies(ver, []protocol.Request{{Nonce: req.Nonce, Versions: req.Versions}}, now, s.radius, cert)
	if err != nil {
		return nil, err
	}
	reply := replies[0]
	if s.tamper != nil {
		reply = s.tamper(append([]byte(nil), reply...))
	}
	s.last = reply
	return reply, nil
}

// fakeTransport routes queries to in-process servers by address.
type fakeTransport struct {
	servers map[string]*testServer
}

// Exchange implements Transport.
func (f *fakeTransport) Exchange(_ context.Context, address string, request []byte) (Exchange, error) {
	s, ok := f.servers[address]
	if !ok {
		return Exchange{}, fmt.Errorf("no route to %s", address)
	}
	reply, err := s.answer(request)
	if err != nil {
		return Exchange{}, err
	}
	return Exchange{Reply: reply, Peer: s.peer, RoundTrip: s.rtt}, nil
}

// fakeMono is a settable monotonic clock.
type fakeMono struct {
	mu sync.Mutex
	d  time.Duration
}

func (m *fakeMono) now() time.Duration {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.d
}

func (m *fakeMono) advance(d time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.d += d
}

// world is a test configuration: reset sources r1..rN and one proof source
// p1, each an in-process server with its own operator and peer address,
// all on a shared true clock.
type world struct {
	t       *testing.T
	truth   time.Time
	servers map[string]*testServer
	cfg     *Config
	mono    *fakeMono
	wall    time.Time
	store   FloorStore
	metrics *Metrics
}

// newWorld returns a world with reset reset sources.
func newWorld(t *testing.T, reset int) *world {
	w := &world{t: t, truth: time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC), servers: map[string]*testServer{},
		mono: &fakeMono{}, store: &MemFloorStore{}, metrics: NewMetrics()}
	w.wall = w.truth
	cfg := &Config{}
	add := func(name, role string, i int) {
		addr := fmt.Sprintf("%s.example.test:2002", name)
		s := newTestServer(t, fmt.Sprintf("192.0.2.%d:2002", i+1), func() time.Time { return w.now() })
		w.servers[addr] = s
		cfg.Sources = append(cfg.Sources, Source{Name: name, Address: addr, PublicKey: base64.StdEncoding.EncodeToString(s.pub()),
			Operator: "operator-" + name, Role: role})
	}
	for i := 0; i < reset; i++ {
		add(fmt.Sprintf("r%d", i+1), RoleReset, i)
	}
	add("p1", RoleProof, reset)
	require.NoError(t, cfg.Validate())
	w.cfg = cfg
	return w
}

// now is the true time: the start plus the monotonic time elapsed.
func (w *world) now() time.Time { return w.truth.Add(w.mono.now()) }

// server returns the server of source name.
func (w *world) server(name string) *testServer {
	src, ok := w.cfg.Source(name)
	require.True(w.t, ok)
	return w.servers[src.Address]
}

// clock builds a clock over the world.
func (w *world) clock() *Clock {
	c, err := NewClock(w.cfg, ClockOptions{Transport: &fakeTransport{servers: w.servers}, Store: w.store, Mono: w.mono.now,
		Wall: func() time.Time { return w.wall }, Metrics: w.metrics})
	require.NoError(w.t, err)
	return c
}
