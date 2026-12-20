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
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// rawTransport answers every request with reply, from peer.
type rawTransport struct {
	reply []byte
	peer  string
}

// Exchange implements Transport.
func (r rawTransport) Exchange(context.Context, string, []byte) (Exchange, error) {
	return Exchange{Reply: bytes.Clone(r.reply), Peer: r.peer}, nil
}

// malformedReplies are replies that no pinned key signed for any nonce: an
// empty datagram, single bytes, the IETF framing with lying lengths and tag
// counts, a valid reply cut short or extended, and noise.
func malformedReplies(t *testing.T, valid []byte) map[string][]byte {
	t.Helper()
	header := func(length uint32, body []byte) []byte {
		b := append([]byte("ROUGHTIM"), binary.LittleEndian.AppendUint32(nil, length)...)
		return append(b, body...)
	}
	tags := func(n uint32) []byte { return binary.LittleEndian.AppendUint32(nil, n) }
	noise := bytes.Repeat([]byte{0xA5, 0x5A, 0x00, 0xFF}, 128)
	return map[string][]byte{
		"empty":                     {},
		"one byte":                  {0x00},
		"magic only":                []byte("ROUGHTIM"),
		"length beyond the packet":  header(1<<31, tags(1)),
		"length zero":               header(0, nil),
		"tag count beyond the body": header(8, append(tags(1<<30), 0, 0, 0, 0)),
		"tag count zero":            header(4, tags(0)),
		"unaligned body":            header(5, []byte{1, 0, 0, 0, 9}),
		"valid reply truncated":     valid[:len(valid)/2],
		"valid reply less one byte": valid[:len(valid)-1],
		"valid reply and trailing":  append(bytes.Clone(valid), 0x01, 0x02, 0x03, 0x04),
		"noise":                     noise,
		"oversized":                 make([]byte, MaxReplySize+1),
	}
}

// A malformed or oversized reply is refused as invalid (or, above
// MaxReplySize, unreachable), never with a panic, and a clock whose sources
// all answer that way has no agreement.
func TestQuery_MalformedReplies(t *testing.T) {
	w := newWorld(t, 2)
	src, _ := w.cfg.Source("r1")
	good, err := Query(context.Background(), &fakeTransport{servers: w.servers}, src, nil, nil, w.mono.now)
	require.NoError(t, err)
	for name, reply := range malformedReplies(t, good.Reply) {
		t.Run(name, func(t *testing.T) {
			var ev Evidence
			require.NotPanics(t, func() {
				ev, err = Query(context.Background(), rawTransport{reply: reply, peer: "192.0.2.1:2002"}, src, nil, nil, w.mono.now)
			})
			var qe *QueryError
			require.ErrorAs(t, err, &qe)
			want := ResultInvalid
			if len(reply) > MaxReplySize {
				want = ResultUnreachable
			}
			assert.Equal(t, want, qe.Result)
			assert.Empty(t, ev.Reply, "nothing is kept as evidence")
		})
	}
	for _, srv := range w.servers {
		srv.tamper = func([]byte) []byte { return []byte("ROUGHTIM\x00\x00\x00\x00") }
	}
	_, err = w.clock().Sample(context.Background())
	require.ErrorIs(t, err, ErrNoQuorum)
}

// A recorded reply relayed as evidence for another nonce, or under another
// key, does not verify again (VerifyEvidence), and malformed evidence is
// refused without a panic.
func TestVerifyEvidence_Malformed(t *testing.T) {
	w := newWorld(t, 2)
	src, _ := w.cfg.Source("r1")
	ev, err := Query(context.Background(), &fakeTransport{servers: w.servers}, src, nil, nil, w.mono.now)
	require.NoError(t, err)
	for name, reply := range malformedReplies(t, ev.Reply) {
		bad := ev
		bad.Reply = reply
		require.NotPanics(t, func() { err = VerifyEvidence(bad, src.Key()) }, name)
		require.Error(t, err, name)
	}
	short := ev
	short.Blind = short.Blind[:NonceSize-1]
	require.Error(t, VerifyEvidence(short, src.Key()), "a short blind")
	none := ev
	none.Nonce = nil
	require.Error(t, VerifyEvidence(none, src.Key()), "no nonce")
}

// FuzzQueryReply: whatever a source answers, Query neither panics nor
// accepts a reply that the pinned key did not sign for the request's nonce.
func FuzzQueryReply(f *testing.F) {
	w := newWorld(f, 2)
	src, _ := w.cfg.Source("r1")
	good, err := Query(context.Background(), &fakeTransport{servers: w.servers}, src, nil, nil, w.mono.now)
	if err != nil {
		f.Fatal(err)
	}
	f.Add(good.Reply)
	f.Add([]byte{})
	f.Add([]byte("ROUGHTIM\xff\xff\xff\xff"))
	f.Add(bytes.Repeat([]byte{0}, 1024))
	f.Fuzz(func(t *testing.T, reply []byte) {
		_, err := Query(context.Background(), rawTransport{reply: reply, peer: "192.0.2.1:2002"}, src, nil, nil, w.mono.now)
		// Every query draws a fresh nonce: no fixed reply can be signed
		// for it.
		var qe *QueryError
		if !errors.As(err, &qe) {
			t.Fatalf("a reply not signed for the request's nonce was accepted: %v", err)
		}
	})
}
