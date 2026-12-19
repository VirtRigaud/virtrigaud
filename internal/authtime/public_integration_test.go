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
	"encoding/base64"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/cloudflare/roughtime"
	"github.com/stretchr/testify/require"
)

// PublicIntegrationEnv enables TestPublicRoughtimeSources: it queries the
// public Roughtime servers of the library's ecosystem list over the
// internet. It is skipped by default.
const PublicIntegrationEnv = "VIRTRIGAUD_AUTHTIME_PUBLIC"

// publicSources are the IETF Roughtime servers of the library's ecosystem
// list, as sources of distinct operators (their list names).
func publicSources() []Source {
	var out []Source
	for i, s := range roughtime.Ecosystem {
		if s.Version != "IETF-Roughtime" || s.PublicKeyType != "ed25519" || len(s.PublicKey) != ed25519.PublicKeySize ||
			len(s.Addresses) == 0 || s.Addresses[0].Protocol != "udp" {
			continue
		}
		out = append(out, Source{Name: fmt.Sprintf("public-%d", i), Address: s.Addresses[0].Address,
			PublicKey: base64.StdEncoding.EncodeToString(s.PublicKey), Operator: s.Name, Role: RoleReset})
	}
	return out
}

// TestPublicRoughtimeSources queries every public IETF Roughtime server of
// the ecosystem list once, then samples those that answered as reset
// sources (quorum two) and proves the time with one as a proof source. Each
// server is asked in the IETF framing first and in Google-Roughtime when
// that fails.
// Enabled by VIRTRIGAUD_AUTHTIME_PUBLIC=1.
func TestPublicRoughtimeSources(t *testing.T) {
	if os.Getenv(PublicIntegrationEnv) != "1" {
		t.Skipf("set %s=1 to query public Roughtime servers", PublicIntegrationEnv)
	}
	start := time.Now()
	mono := func() time.Duration { return time.Since(start) }
	var answered []Source
	for _, src := range publicSources() {
		for _, proto := range []string{ProtocolIETF, ProtocolGoogle} {
			src.Protocol = proto
			require.NoError(t, src.validate())
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			ev, err := Query(ctx, UDPTransport{}, src, nil, nil, mono)
			cancel()
			if err != nil {
				t.Logf("%s (%s): %v", src.Operator, proto, err)
				continue
			}
			require.NoError(t, VerifyEvidence(ev, src.Key()))
			t.Logf("%s (%s): midpoint %s radius %s round trip %s offset from the local clock %s", src.Operator, proto,
				ev.Midpoint.Format(time.RFC3339Nano), ev.Radius, ev.RoundTrip.Round(time.Millisecond),
				time.Since(ev.Midpoint).Round(time.Millisecond))
			answered = append(answered, src)
			break
		}
	}
	if len(answered) < 3 {
		t.Fatalf("%d public sources answered; at least 3 are needed", len(answered))
	}
	cfg := &Config{Sources: answered, ResetQuorum: 2}
	cfg.Sources[len(cfg.Sources)-1].Role = RoleProof
	require.NoError(t, cfg.Validate())
	c, err := NewClock(cfg, ClockOptions{})
	require.NoError(t, err)
	s, err := c.Sample(context.Background())
	require.NoError(t, err)
	names := make([]string, 0, len(s.Evidence))
	for _, ev := range s.Evidence {
		names = append(names, ev.Operator)
	}
	t.Logf("agreement [%s, %s] from %s", s.Agreement.Lower.Format(time.RFC3339), s.Agreement.Upper.Format(time.RFC3339),
		strings.Join(names, ", "))
	proof := cfg.ProofSources()[0]
	ev, err := c.Prove(context.Background(), proof.Name, make([]byte, GoogleNonceSize))
	require.NoError(t, err)
	require.NoError(t, VerifyEvidence(ev, proof.Key()))
}
