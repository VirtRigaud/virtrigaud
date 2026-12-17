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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/cloudflare/roughtime/protocol"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testVector is the format of the library's recorded test vectors.
type testVector struct {
	Info      string   `json:"info"`
	RootKey   string   `json:"root_key"`
	OnlineKey string   `json:"online_key"`
	Requests  []string `json:"request"`
	Replies   []string `json:"replies"`
}

// The recorded draft-08 and draft-11 vectors verify under their root key
// for their requests' nonces, and do not under another key, for another
// nonce, or altered.
func TestRecordedVectors(t *testing.T) {
	for _, f := range []string{"testdata/roughtime_ietf_draft08_001.json", "testdata/roughtime_ietf_draft11_010.json"} {
		t.Run(f, func(t *testing.T) {
			data, err := os.ReadFile(f)
			require.NoError(t, err)
			var v testVector
			require.NoError(t, json.Unmarshal(data, &v))
			seed, err := hex.DecodeString(v.RootKey)
			require.NoError(t, err)
			pub := ed25519.NewKeyFromSeed(seed).Public().(ed25519.PublicKey)
			other := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize)).Public().(ed25519.PublicKey)
			require.Equal(t, len(v.Requests), len(v.Replies))
			for i := range v.Requests {
				reqBytes, err := hex.DecodeString(v.Requests[i])
				require.NoError(t, err)
				reply, err := hex.DecodeString(v.Replies[i])
				require.NoError(t, err)
				req, err := protocol.ParseRequest(reqBytes)
				require.NoError(t, err)
				mid, rad, err := protocol.VerifyReply(Versions, reply, pub, req.Nonce)
				require.NoError(t, err)
				assert.False(t, mid.Before(time.Unix(0, 0)) || mid.After(time.Unix(100, 0)), "%s", v.Info)
				assert.LessOrEqual(t, rad, DefaultMaxRadius)
				_, _, err = protocol.VerifyReply(Versions, reply, other, req.Nonce)
				require.Error(t, err, "another key")
				wrong := sha256.Sum256(req.Nonce)
				_, _, err = protocol.VerifyReply(Versions, reply, pub, wrong[:])
				require.Error(t, err, "another nonce")
				bad := append([]byte(nil), reply...)
				bad[len(bad)-40] ^= 0x80
				_, _, err = protocol.VerifyReply(Versions, bad, pub, req.Nonce)
				require.Error(t, err, "altered")
			}
		})
	}
}

// Evidence verifies again after a JSON round trip, and not with another
// blind or a recorded time other than the signed one.
func TestVerifyEvidence(t *testing.T) {
	w := newWorld(t, 2)
	src, _ := w.cfg.Source("r1")
	ev, err := Query(context.Background(), &fakeTransport{servers: w.servers}, src, nil, []byte("previous reply"), w.mono.now)
	require.NoError(t, err)
	data, err := json.Marshal(ev)
	require.NoError(t, err)
	var back Evidence
	require.NoError(t, json.Unmarshal(data, &back))
	require.NoError(t, VerifyEvidence(back, src.Key()))

	rebound := back
	rebound.Blind = append([]byte(nil), back.Blind...)
	rebound.Blind[0] ^= 1
	require.ErrorContains(t, VerifyEvidence(rebound, src.Key()), "not derived")

	retimed := back
	retimed.Midpoint = back.Midpoint.Add(time.Hour)
	require.Error(t, VerifyEvidence(retimed, src.Key()))

	other, _ := w.cfg.Source("r2")
	require.Error(t, VerifyEvidence(back, other.Key()))
}

// A chain whose later reply lies wholly before an earlier one names the
// pair; a link not chained to the reply before it is refused.
func TestVerifyChain_Misbehaviour(t *testing.T) {
	w := newWorld(t, 2)
	tr := &fakeTransport{servers: w.servers}
	r1, _ := w.cfg.Source("r1")
	r2, _ := w.cfg.Source("r2")
	keys := map[string]ed25519.PublicKey{"r1": r1.Key(), "r2": r2.Key()}
	w.server("r2").clock = func() time.Time { return w.now().Add(-time.Hour) }
	a, err := Query(context.Background(), tr, r1, nil, nil, w.mono.now)
	require.NoError(t, err)
	b, err := Query(context.Background(), tr, r2, nil, a.Reply, w.mono.now)
	require.NoError(t, err)
	var mis *MisbehaviourError
	require.ErrorAs(t, VerifyChain([]Evidence{a, b}, keys), &mis)
	assert.Equal(t, "r1", mis.Earlier)
	assert.Equal(t, "r2", mis.Later)

	c, err := Query(context.Background(), tr, r2, nil, nil, w.mono.now)
	require.NoError(t, err)
	require.ErrorContains(t, VerifyChain([]Evidence{a, c}, keys), "not chained")
}

// Query refuses an oversized reply and a source without a validated key.
func TestQuery_Refusals(t *testing.T) {
	w := newWorld(t, 2)
	src, _ := w.cfg.Source("r1")
	w.server("r1").tamper = func(b []byte) []byte { return append(b, make([]byte, MaxReplySize)...) }
	_, err := Query(context.Background(), &fakeTransport{servers: w.servers}, src, nil, nil, w.mono.now)
	var qe *QueryError
	require.ErrorAs(t, err, &qe)
	assert.Equal(t, ResultUnreachable, qe.Result)
	_, err = Query(context.Background(), &fakeTransport{servers: w.servers}, Source{Name: "x"}, nil, nil, w.mono.now)
	require.ErrorAs(t, err, &qe)
	assert.Equal(t, ResultInvalid, qe.Result)
}
