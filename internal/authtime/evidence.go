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
	"crypto/ed25519"
	"errors"
	"fmt"
	"time"

	"github.com/cloudflare/roughtime/protocol"
)

// VerifyEvidence verifies archived evidence ev again under key, with no
// network: the nonce is the chain nonce of its previous reply and blind,
// the reply verifies under key for that nonce (delegation signature,
// delegation window, response signature, Merkle path), and its signed
// midpoint and radius are the ones recorded.
func VerifyEvidence(ev Evidence, key ed25519.PublicKey) error {
	mid, rad, err := ReplyTime(ev, key)
	if err != nil {
		return err
	}
	if !mid.Equal(ev.Midpoint) || rad != ev.Radius {
		return fmt.Errorf("evidence of %s: the recorded time is not the one the reply signs", ev.Source)
	}
	return nil
}

// ReplyTime verifies ev as VerifyEvidence does, without a recorded time,
// and returns the midpoint and radius its reply signs.
func ReplyTime(ev Evidence, key ed25519.PublicKey) (time.Time, time.Duration, error) {
	if len(key) != ed25519.PublicKeySize {
		return time.Time{}, 0, errors.New("evidence: not an Ed25519 public key")
	}
	if ev.Protocol != ProtocolIETF && ev.Protocol != ProtocolGoogle {
		return time.Time{}, 0, fmt.Errorf("evidence of %s: protocol %q", ev.Source, ev.Protocol)
	}
	size := NonceSizeOf(ev.Protocol)
	if len(ev.Blind) != size || len(ev.Nonce) != size {
		return time.Time{}, 0, fmt.Errorf("evidence of %s: a blind and a nonce of %d bytes are required", ev.Source, size)
	}
	if len(ev.Reply) > MaxReplySize {
		return time.Time{}, 0, fmt.Errorf("evidence of %s: a reply of more than %d bytes", ev.Source, MaxReplySize)
	}
	if !bytes.Equal(ChainNonce(ev.Prev, ev.Blind), ev.Nonce) && !mutationOff(guardEvidenceBinding) {
		return time.Time{}, 0, fmt.Errorf("evidence of %s: the nonce is not derived from the previous reply and the blind", ev.Source)
	}
	mid, rad, err := protocol.VerifyReply(protocolVersions(ev.Protocol), ev.Reply, key, ev.Nonce)
	if err != nil {
		return time.Time{}, 0, fmt.Errorf("evidence of %s: %w", ev.Source, err)
	}
	return mid.UTC(), rad, nil
}

// MisbehaviourError reports two replies of one chain whose signed times
// contradict their order: the later request was built from the earlier
// reply, so its server read its clock after the earlier server did, yet it
// claims a time wholly before the earlier one. One of the two servers is
// wrong; the evidence proves it to anyone holding their keys.
type MisbehaviourError struct {
	// Earlier and Later name the two sources, in chain order.
	Earlier, Later string
	// Gap is how far the later interval ends before the earlier one starts.
	Gap time.Duration
}

// Error implements error.
func (e *MisbehaviourError) Error() string {
	return fmt.Sprintf("time sources %s and %s contradict their chain order by %s: one of them is wrong", e.Earlier, e.Later,
		e.Gap)
}

// VerifyChain verifies evs as one chain: every piece verifies under the key
// keys names for its source (VerifyEvidence), every piece after the first
// is chained to the reply before it, and no later reply claims a time
// wholly before an earlier one (a *MisbehaviourError).
func VerifyChain(evs []Evidence, keys map[string]ed25519.PublicKey) error {
	for i, ev := range evs {
		key, ok := keys[ev.Source]
		if !ok {
			return fmt.Errorf("chain: no key for time source %s", ev.Source)
		}
		if err := VerifyEvidence(ev, key); err != nil {
			return fmt.Errorf("chain link %d: %w", i, err)
		}
		if i > 0 && !bytes.Equal(ev.Prev, evs[i-1].Reply) {
			return fmt.Errorf("chain link %d (%s) is not chained to the reply of %s", i, ev.Source, evs[i-1].Source)
		}
	}
	for i := range evs {
		for j := i + 1; j < len(evs); j++ {
			earliest := evs[i].Midpoint.Add(-evs[i].Radius)
			latest := evs[j].Midpoint.Add(evs[j].Radius)
			if latest.Before(earliest) && !mutationOff(guardChainOrder) {
				return &MisbehaviourError{Earlier: evs[i].Source, Later: evs[j].Source, Gap: earliest.Sub(latest)}
			}
		}
	}
	return nil
}
