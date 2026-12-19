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
	"errors"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// serveUDP serves s on a loopback UDP socket until the test ends and
// returns its address. silent drops every request.
func serveUDP(t *testing.T, s *testServer, silent bool) string {
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	require.NoError(t, err)
	done := make(chan struct{})
	t.Cleanup(func() {
		_ = pc.Close()
		<-done
	})
	go func() {
		defer close(done)
		buf := make([]byte, 2048)
		for {
			n, from, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			if silent {
				continue
			}
			reply, err := s.answer(append([]byte(nil), buf[:n]...))
			if err != nil {
				continue
			}
			_, _ = pc.WriteTo(reply, from)
		}
	}()
	return pc.LocalAddr().String()
}

// A real UDP exchange with an in-process server verifies, with its round
// trip measured and its peer recorded.
func TestUDPTransport(t *testing.T) {
	s := newTestServer(t, "", time.Now)
	addr := serveUDP(t, s, false)
	src := Source{Name: "udp", Address: addr, key: s.pub(), Operator: "o", Role: RoleReset}
	start := time.Now()
	ev, err := Query(context.Background(), UDPTransport{}, src, nil, nil, func() time.Duration { return time.Since(start) })
	require.NoError(t, err)
	assert.Equal(t, addr, ev.Peer)
	assert.Positive(t, ev.RoundTrip)
	assert.WithinDuration(t, time.Now(), ev.Midpoint, 2*time.Second)
	require.NoError(t, VerifyEvidence(ev, s.pub()))
}

// A silent server ends the exchange at the context's deadline, and a
// cancelled context ends it at once.
func TestUDPTransport_Silent(t *testing.T) {
	s := newTestServer(t, "", time.Now)
	addr := serveUDP(t, s, true)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_, err := UDPTransport{}.Exchange(ctx, addr, make([]byte, 1024))
	require.Error(t, err)

	ctx2, cancel2 := context.WithCancel(context.Background())
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel2()
	}()
	start := time.Now()
	_, err = UDPTransport{}.Exchange(ctx2, addr, make([]byte, 1024))
	require.Error(t, err)
	assert.Less(t, time.Since(start), 2*time.Second)
	var ne net.Error
	assert.True(t, errors.As(err, &ne) && ne.Timeout())
}
