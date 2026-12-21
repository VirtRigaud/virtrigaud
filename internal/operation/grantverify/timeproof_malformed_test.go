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
	"encoding/binary"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// A host refuses a Roughtime proof whose reply is malformed (empty, framing
// with lying lengths or tag counts, a valid reply cut short or extended,
// noise, oversized) without a panic, in either protocol; and a proof with no
// reply and no signature.
func TestVerifyTimeProof_RoughtimeMalformed(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	srv := newRoughtimeServer(t)
	pins := []ClockPin{{Name: "rt-proof", Key: pubOf(srv.root), NotAfter: now.Add(time.Hour)}}
	nonce := bytes.Repeat([]byte{0x42}, IDLen)
	valid := srv.reply(t, "rt-proof", nonce, now)
	_, r := VerifyTimeProof(roughtimeProof("rt-proof", nonce, valid, now, 3*time.Second), pins, nonce, now)
	require.Nil(t, r, "the valid reply verifies")

	header := func(length uint32, body []byte) []byte {
		b := append([]byte("ROUGHTIM"), binary.LittleEndian.AppendUint32(nil, length)...)
		return append(b, body...)
	}
	replies := map[string][]byte{
		"one byte":                  {0x01},
		"magic only":                []byte("ROUGHTIM"),
		"length beyond the packet":  header(1<<31, []byte{1, 0, 0, 0}),
		"tag count beyond the body": header(8, []byte{0, 0, 0, 0x40, 0, 0, 0, 0}),
		"valid reply truncated":     valid[:len(valid)/2],
		"valid reply less one byte": valid[:len(valid)-1],
		"valid reply and trailing":  append(bytes.Clone(valid), 1, 2, 3, 4),
		"noise":                     bytes.Repeat([]byte{0xA5, 0x5A}, 256),
		"oversized":                 make([]byte, MaxRoughtimeReply+1),
	}
	for name, reply := range replies {
		for _, proto := range []string{RoughtimeProtocolIETF, RoughtimeProtocolGoogle} {
			t.Run(name+"/"+proto, func(t *testing.T) {
				p := roughtimeProof("rt-proof", nonce, reply, now, 3*time.Second)
				p.RoughtimeProtocol = proto
				var r *Refusal
				require.NotPanics(t, func() { _, r = VerifyTimeProof(p, pins, nonce, now) })
				require.NotNil(t, r)
				assert.Equal(t, RuleTimeProof, r.Rule)
			})
		}
	}
	empty := &providerv1.TimeProof{Source: "rt-proof", Nonce: nonce}
	require.NotPanics(t, func() { _, r = VerifyTimeProof(empty, pins, nonce, now) })
	require.NotNil(t, r, "no reply and no signature")
	require.NotPanics(t, func() { _, r = VerifyTimeProof(nil, pins, nonce, now) })
	require.NotNil(t, r, "no proof")
}
