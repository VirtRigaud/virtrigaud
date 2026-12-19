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
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/projectbeskar/virtrigaud/internal/authtime"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// The authenticated time evidence of a clock-floor reset record: when the
// reset floor was read from Roughtime sources, the record carries, for
// every custody source, the signed reply, the blind its request's nonce was
// chained from, the source's public key and protocol, and the round trip
// and its bound, in query order. VerifyResetTimeEvidence verifies it from
// the record alone, offline.

// Bounds of a reset record's time evidence.
const (
	// MaxResetTimeEvidence bounds the entries (one per custody source).
	MaxResetTimeEvidence = authtime.MaxSources
	// resetEvidenceDriftSlack is how far below the earliest signed lower
	// bound the reset floor may lie: the drift bound over the longest a
	// sample is reused, with room.
	resetEvidenceDriftSlack = time.Second
)

// ResetTimeEvidence is one Roughtime exchange a reset floor was read from.
type ResetTimeEvidence struct {
	// Source names the custody source; Operator is its declared operator.
	Source, Operator string
	// Protocol is authtime.ProtocolIETF or authtime.ProtocolGoogle.
	Protocol string
	// PublicKey is the source's long-term Ed25519 public key.
	PublicKey []byte
	// Blind, Nonce and Reply are the request's blind and nonce (chained to
	// the previous entry's reply) and the server's reply.
	Blind, Nonce, Reply []byte
	// RoundTrip is the measured round trip; MaxRoundTrip its bound.
	RoundTrip, MaxRoundTrip time.Duration
}

// resetEvidenceOf converts a sample's evidence, accepted under maxRTT.
func resetEvidenceOf(evs []authtime.Evidence, maxRTT time.Duration) []ResetTimeEvidence {
	out := make([]ResetTimeEvidence, 0, len(evs))
	for _, ev := range evs {
		out = append(out, ResetTimeEvidence{Source: ev.Source, Operator: ev.Operator, Protocol: ev.Protocol,
			PublicKey: bytes.Clone(ev.PublicKey), Blind: bytes.Clone(ev.Blind), Nonce: bytes.Clone(ev.Nonce),
			Reply: bytes.Clone(ev.Reply), RoundTrip: ev.RoundTrip, MaxRoundTrip: maxRTT})
	}
	return out
}

// ceilMs is d in whole milliseconds, rounded up; ok is false when it is
// negative or above 2^32-1.
func ceilMs(d time.Duration) (uint32, bool) {
	if d < 0 {
		return 0, false
	}
	ms := (d + time.Millisecond - 1) / time.Millisecond
	if ms > time.Duration(^uint32(0)) {
		return 0, false
	}
	return uint32(ms), true // #nosec G115 -- bounded above
}

// timeEvidenceMessages converts the evidence for a record.
func timeEvidenceMessages(evs []ResetTimeEvidence) ([]*providerv1.TimeEvidence, error) {
	out := make([]*providerv1.TimeEvidence, 0, len(evs))
	for _, e := range evs {
		rtt, ok1 := ceilMs(e.RoundTrip)
		maxRTT, ok2 := ceilMs(e.MaxRoundTrip)
		if !ok1 || !ok2 {
			return nil, fmt.Errorf("%w: time evidence of %s with a round trip out of range", errRecordInvalid, e.Source)
		}
		d := sha256.Sum256(e.PublicKey)
		out = append(out, &providerv1.TimeEvidence{Source: e.Source, Protocol: e.Protocol, KeyDigest: d[:],
			PublicKey: bytes.Clone(e.PublicKey), Blind: bytes.Clone(e.Blind), Nonce: bytes.Clone(e.Nonce),
			Reply: bytes.Clone(e.Reply), RoundTripMs: rtt, MaxRoundTripMs: maxRTT, Operator: e.Operator})
	}
	return out, nil
}

// evidenceSettings are r's clock settings for its record, in the wire's
// units (zero without evidence).
func evidenceSettings(r *ClockFloorReset) (quorum, tolMs, ageMs uint32, err error) {
	if len(r.TimeEvidence) == 0 {
		return 0, 0, 0, nil
	}
	tol, ok1 := ceilMs(r.TimeTolerance)
	age, ok2 := ceilMs(r.MaxEvidenceAge)
	if !ok1 || !ok2 || r.TimeQuorum < 0 || r.TimeQuorum > MaxResetTimeEvidence {
		return 0, 0, 0, fmt.Errorf("%w: a clock-floor reset with time settings out of range", errRecordInvalid)
	}
	return uint32(r.TimeQuorum), tol, age, nil // #nosec G115 -- bounded above
}

// timeEvidenceOf converts a decoded record's evidence; a key digest that is
// not its public key's is refused.
func timeEvidenceOf(ms []*providerv1.TimeEvidence) ([]ResetTimeEvidence, error) {
	if len(ms) > MaxResetTimeEvidence {
		return nil, fmt.Errorf("%w: a clock-floor reset carries more than %d time evidence entries", errRecordInvalid,
			MaxResetTimeEvidence)
	}
	out := make([]ResetTimeEvidence, 0, len(ms))
	for _, m := range ms {
		d := sha256.Sum256(m.GetPublicKey())
		if !bytes.Equal(d[:], m.GetKeyDigest()) {
			return nil, fmt.Errorf("%w: time evidence of %s whose key digest is not its key's", errRecordInvalid, m.GetSource())
		}
		out = append(out, ResetTimeEvidence{Source: m.GetSource(), Operator: m.GetOperator(), Protocol: m.GetProtocol(),
			PublicKey: bytes.Clone(m.GetPublicKey()), Blind: bytes.Clone(m.GetBlind()), Nonce: bytes.Clone(m.GetNonce()),
			Reply: bytes.Clone(m.GetReply()), RoundTrip: time.Duration(m.GetRoundTripMs()) * time.Millisecond,
			MaxRoundTrip: time.Duration(m.GetMaxRoundTripMs()) * time.Millisecond})
	}
	return out, nil
}

// cloneEvidence is a deep copy of evs.
func cloneEvidence(evs []ResetTimeEvidence) []ResetTimeEvidence {
	if evs == nil {
		return nil
	}
	out := make([]ResetTimeEvidence, 0, len(evs))
	for _, e := range evs {
		e.PublicKey, e.Blind, e.Nonce, e.Reply = bytes.Clone(e.PublicKey), bytes.Clone(e.Blind), bytes.Clone(e.Nonce),
			bytes.Clone(e.Reply)
		out = append(out, e)
	}
	return out
}

// errNoTimeEvidence: the record carries no time evidence.
var errNoTimeEvidence = errors.New("the clock-floor reset carries no authenticated time evidence")

// VerifyResetTimeEvidence verifies the authenticated time evidence of reset
// record r offline, from the record alone:
//
//   - one entry per custody source, at most MaxResetTimeEvidence, each
//     naming a distinct custody source, with a valid protocol and operator,
//     whose public key's SHA-256 digest is the record's custody key digest
//     for that source (and, when keys is given, whose key is the one keys
//     names for it: an auditor's own copy of the pinned keys);
//   - the entries form one Roughtime chain (each nonce derived from the
//     previous entry's reply and its blind) and every reply verifies under
//     its key for its nonce (authtime.VerifyChain, which also refuses a
//     reply that contradicts the chain's order);
//   - each round trip is within its bound, and the bound within
//     authtime.LimitMaxRoundTrip;
//   - the archived clock settings are within their limits: a quorum of at
//     least authtime.MinResetSources met by the entries, a tolerance and a
//     maximum evidence age;
//   - the entries are independent (distinct keys and operators) and agree:
//     every two signed intervals overlap within the archived tolerance,
//     each widened by the longest the sample's queries can have taken;
//   - the reset floor is supported: not below the earliest signed lower
//     bound (by more than the drift slack), nor above the earliest upper
//     bound plus the archived maximum evidence age.
//
// A record without evidence is errNoTimeEvidence.
func VerifyResetTimeEvidence(r *ClockFloorReset, keys map[string]ed25519.PublicKey) error {
	if r == nil || len(r.TimeEvidence) == 0 {
		return errNoTimeEvidence
	}
	names := strings.Split(r.CustodySource, ",")
	if len(r.TimeEvidence) > MaxResetTimeEvidence || len(r.TimeEvidence) != len(names) ||
		len(r.CustodySourceKeyDigests) != len(names) {
		return fmt.Errorf("%w: the time evidence is not one entry per custody source", errRecordInvalid)
	}
	if (r.TimeQuorum < authtime.MinResetSources || r.TimeQuorum > len(r.TimeEvidence) || r.TimeTolerance <= 0 ||
		r.TimeTolerance > authtime.LimitTolerance || r.MaxEvidenceAge <= 0 || r.MaxEvidenceAge > authtime.LimitMaxEvidenceAge) &&
		!mutationOff(guardResetEvidenceAgreement) {
		return fmt.Errorf("%w: time evidence under settings out of range (quorum %d of %d entries, tolerance %s, evidence age %s)",
			errRecordInvalid, r.TimeQuorum, len(r.TimeEvidence), r.TimeTolerance, r.MaxEvidenceAge)
	}
	digests := make(map[string]string, len(names))
	for i, n := range names {
		digests[n] = r.CustodySourceKeyDigests[i]
	}
	chain := make([]authtime.Evidence, 0, len(r.TimeEvidence))
	chainKeys := make(map[string]ed25519.PublicKey, len(r.TimeEvidence))
	seen := map[string]bool{}
	var prev []byte
	var lowest, upper time.Time
	var span time.Duration
	type signed struct {
		source  string
		lo, hi  time.Time
		key, op string
	}
	var intervals []signed
	for _, e := range r.TimeEvidence {
		want, ok := digests[e.Source]
		if !ok || seen[e.Source] {
			return fmt.Errorf("%w: time evidence of %q, which is not a custody source or is named twice", errRecordInvalid, e.Source)
		}
		seen[e.Source] = true
		if e.Protocol != authtime.ProtocolIETF && e.Protocol != authtime.ProtocolGoogle {
			return fmt.Errorf("%w: time evidence of %s in protocol %q", errRecordInvalid, e.Source, e.Protocol)
		}
		if strings.TrimSpace(e.Operator) == "" || len(e.Operator) > authtime.MaxOperatorLen {
			return fmt.Errorf("%w: time evidence of %s names no operator", errRecordInvalid, e.Source)
		}
		if len(e.PublicKey) != ed25519.PublicKeySize {
			return fmt.Errorf("%w: time evidence of %s without an Ed25519 key", errRecordInvalid, e.Source)
		}
		d := sha256.Sum256(e.PublicKey)
		if hex.EncodeToString(d[:]) != want {
			return fmt.Errorf("%w: time evidence of %s under a key other than its custody key digest", errRecordInvalid, e.Source)
		}
		if keys != nil && !bytes.Equal(keys[e.Source], e.PublicKey) {
			return fmt.Errorf("%w: time evidence of %s under a key other than the one given for it", errRecordInvalid, e.Source)
		}
		op := strings.ToLower(strings.TrimSpace(e.Operator))
		for _, o := range intervals {
			if (o.key == string(e.PublicKey) || o.op == op) && !mutationOff(guardResetEvidenceAgreement) {
				return fmt.Errorf("%w: the time evidence of %s and %s is not independent (one key or one operator)",
					errRecordInvalid, o.source, e.Source)
			}
		}
		if e.MaxRoundTrip <= 0 || e.MaxRoundTrip > authtime.LimitMaxRoundTrip || e.RoundTrip < 0 || e.RoundTrip > e.MaxRoundTrip {
			return fmt.Errorf("%w: time evidence of %s with a round trip of %s (bound %s)", errRecordInvalid, e.Source, e.RoundTrip,
				e.MaxRoundTrip)
		}
		ev := authtime.Evidence{Source: e.Source, Operator: e.Operator, Protocol: e.Protocol, PublicKey: e.PublicKey, Prev: prev,
			Blind: e.Blind, Nonce: e.Nonce, Reply: e.Reply, RoundTrip: e.RoundTrip}
		mid, rad, err := authtime.ReplyTime(ev, e.PublicKey)
		if err != nil {
			return fmt.Errorf("%w: %w", errRecordInvalid, err)
		}
		ev.Midpoint, ev.Radius = mid, rad
		chain = append(chain, ev)
		chainKeys[e.Source] = e.PublicKey
		if lo := mid.Add(-rad); lowest.IsZero() || lo.Before(lowest) {
			lowest = lo
		}
		if hi := mid.Add(rad + e.RoundTrip); upper.IsZero() || hi.Before(upper) {
			upper = hi
		}
		span += 2 * e.MaxRoundTrip
		intervals = append(intervals, signed{source: e.Source, lo: mid.Add(-rad), hi: mid.Add(rad + e.RoundTrip),
			key: string(e.PublicKey), op: op})
		prev = e.Reply
	}
	for i, a := range intervals {
		for _, b := range intervals[i+1:] {
			if (a.lo.Sub(b.hi) > r.TimeTolerance+span || b.lo.Sub(a.hi) > r.TimeTolerance+span) &&
				!mutationOff(guardResetEvidenceAgreement) {
				return fmt.Errorf("%w: the time evidence of %s and %s disagrees", errRecordInvalid, a.source, b.source)
			}
		}
	}
	if err := authtime.VerifyChain(chain, chainKeys); err != nil {
		return fmt.Errorf("%w: %w", errRecordInvalid, err)
	}
	if (r.ResetFloor.Before(lowest.Add(-resetEvidenceDriftSlack)) ||
		r.ResetFloor.After(upper.Add(r.MaxEvidenceAge))) && !mutationOff(guardResetEvidenceFloor) {
		return fmt.Errorf("%w: the reset floor %s is not supported by its time evidence [%s, %s]", errRecordInvalid,
			r.ResetFloor.UTC().Format(time.RFC3339), lowest.UTC().Format(time.RFC3339), upper.UTC().Format(time.RFC3339))
	}
	return nil
}

// checkResetEvidence is checkReset's rule for the evidence: none, or
// evidence that verifies (VerifyResetTimeEvidence).
func checkResetEvidence(r *ClockFloorReset) error {
	if len(r.TimeEvidence) == 0 || mutationOff(guardResetEvidenceVerified) {
		return nil
	}
	return VerifyResetTimeEvidence(r, nil)
}

// requireResetEvidence refuses a reset read through the authenticated time
// clock whose custody sources do not each carry their evidence.
func (e *ResetExecutor) requireResetEvidence(src custodySources) error {
	if e.Clock == nil || mutationOff(guardResetEvidenceRequired) {
		return nil
	}
	names := strings.Split(src.names, ",")
	got := make([]string, 0, len(src.evidence))
	for _, ev := range src.evidence {
		got = append(got, ev.Source)
	}
	slices.Sort(got)
	if len(src.evidence) == 0 || !slices.Equal(got, names) {
		return fmt.Errorf("the authenticated time evidence does not cover the custody sources %s", src.names)
	}
	return nil
}

// raiseClockFloorFromLog raises the authenticated time clock's floor to the
// latest reset floor the fencing Providers' logs record with time evidence
// (from their newest checkpoint on): a clock whose floor file was lost, or
// restored from an older backup, then still refuses sources that turn back
// before a reset already taken.
func (e *ResetExecutor) raiseClockFloorFromLog(w *restoreWorld) error {
	if e.Clock == nil || mutationOff(guardResetFloorFromLog) {
		return nil
	}
	var latest time.Time
	for _, sv := range w.surveys {
		for _, r := range sv.Records {
			if r.Kind == LogRecordClockFloorReset && r.Reset != nil && len(r.Reset.TimeEvidence) > 0 && r.Reset.ResetFloor.After(latest) {
				latest = r.Reset.ResetFloor
			}
		}
	}
	if latest.IsZero() {
		return nil
	}
	if err := e.Clock.RaiseFloor(latest); err != nil {
		return fmt.Errorf("raise the authenticated time floor to the latest recorded reset floor: %w", err)
	}
	return nil
}

// authenticatedFloorAfterLog is authenticatedFloor after the clock's floor
// is raised to the latest reset floor recorded in the logs.
func (e *ResetExecutor) authenticatedFloorAfterLog(ctx context.Context, w *restoreWorld) (time.Time, custodySources, error) {
	if err := e.raiseClockFloorFromLog(w); err != nil {
		return time.Time{}, custodySources{}, err
	}
	return e.authenticatedFloor(ctx)
}
