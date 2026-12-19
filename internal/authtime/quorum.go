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
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"time"
)

// Interval is an authenticated time: true time lies within [Lower, Upper].
type Interval struct {
	Lower, Upper time.Time
}

// Midpoint is the interval's midpoint.
func (i Interval) Midpoint() time.Time { return i.Lower.Add(i.Upper.Sub(i.Lower) / 2) }

// Radius is half the interval's width.
func (i Interval) Radius() time.Duration { return i.Upper.Sub(i.Lower) / 2 }

// Errors of an interval check.
var (
	// ErrNotYetValid: some time in the interval lies before the validity
	// window.
	ErrNotYetValid = errors.New("not yet valid at the authenticated time")
	// ErrExpired: some time in the interval lies after the validity window.
	ErrExpired = errors.New("expired at the authenticated time")
)

// CheckValidity reports whether the validity window [notBefore, notAfter]
// holds at every time of the interval: a window that holds only for part of
// it (the interval straddles a bound) is refused, since true time may lie
// on the other side.
func (i Interval) CheckValidity(notBefore, notAfter time.Time) error {
	lo, hi := i.Lower, i.Upper
	if mutationOff(guardValidityInterval) {
		lo, hi = i.Midpoint(), i.Midpoint()
	}
	if lo.Before(notBefore) {
		return fmt.Errorf("%w (valid from %s, the authenticated time may be as early as %s)", ErrNotYetValid,
			notBefore.UTC().Format(time.RFC3339), lo.UTC().Format(time.RFC3339))
	}
	if hi.After(notAfter) {
		return fmt.Errorf("%w (valid until %s, the authenticated time may be as late as %s)", ErrExpired,
			notAfter.UTC().Format(time.RFC3339), hi.UTC().Format(time.RFC3339))
	}
	return nil
}

// Reading is one source's verified time at a common reference instant.
type Reading struct {
	// Source names the source; Operator is its independence domain; Peer
	// is the address its reply came from.
	Source, Operator, Peer string
	// Interval is the source's time at the reference instant.
	Interval
}

// Errors of an agreement. Each is wrapped with the sources concerned.
var (
	// ErrNoQuorum: fewer sources than the quorum answered.
	ErrNoQuorum = errors.New("no quorum of authenticated time sources")
	// ErrDisagreement: two sources' readings do not overlap.
	ErrDisagreement = errors.New("authenticated time sources disagree")
	// ErrNotIndependent: two sources share an operator or answered from one
	// network address.
	ErrNotIndependent = errors.New("authenticated time sources are not independent")
)

// peerHost is the host part of a peer address, an IP address normalised
// (an IPv4-mapped IPv6 address is its IPv4 address, zones dropped).
func peerHost(peer string) string {
	h, _, err := net.SplitHostPort(peer)
	if err != nil {
		h = peer
	}
	return normalHost(h)
}

// normalHost is h lower-cased, or, when it is an IP address, that address
// unmapped and without its zone.
func normalHost(h string) string {
	if a, err := netip.ParseAddr(strings.Trim(h, "[]")); err == nil {
		return a.Unmap().WithZone("").String()
	}
	return strings.ToLower(strings.TrimSuffix(h, "."))
}

// Agree combines readings taken at one reference instant. Every two
// readings must come from different operators and network addresses
// (ErrNotIndependent), must overlap within tolerance (ErrDisagreement: one
// source that disagrees fails the agreement rather than being outvoted,
// since a disagreement is evidence of a fault that an operator must see),
// and at least quorum must be present (ErrNoQuorum). The agreement is the
// readings' intersection; when they miss each other by at most tolerance,
// it is the gap between them.
func Agree(rs []Reading, quorum int, tolerance time.Duration) (Interval, error) {
	if len(rs) < quorum && !mutationOff(guardQuorum) {
		return Interval{}, fmt.Errorf("%w: %d of the %d required answered", ErrNoQuorum, len(rs), quorum)
	}
	if len(rs) == 0 {
		return Interval{}, fmt.Errorf("%w: no source answered", ErrNoQuorum)
	}
	for i, a := range rs {
		for _, b := range rs[i+1:] {
			if strings.EqualFold(strings.TrimSpace(a.Operator), strings.TrimSpace(b.Operator)) {
				return Interval{}, fmt.Errorf("%w: %s and %s name one operator", ErrNotIndependent, a.Source, b.Source)
			}
			if a.Peer != "" && peerHost(a.Peer) == peerHost(b.Peer) && !mutationOff(guardIndependentPeers) {
				return Interval{}, fmt.Errorf("%w: %s and %s answered from one address", ErrNotIndependent, a.Source, b.Source)
			}
			if (a.Lower.Sub(b.Upper) > tolerance || b.Lower.Sub(a.Upper) > tolerance) && !mutationOff(guardAgreement) {
				return Interval{}, fmt.Errorf("%w: %s [%s, %s] and %s [%s, %s]", ErrDisagreement, a.Source,
					a.Lower.UTC().Format(time.RFC3339), a.Upper.UTC().Format(time.RFC3339), b.Source,
					b.Lower.UTC().Format(time.RFC3339), b.Upper.UTC().Format(time.RFC3339))
			}
		}
	}
	maxLower, minUpper := rs[0].Lower, rs[0].Upper
	for _, r := range rs[1:] {
		if r.Lower.After(maxLower) {
			maxLower = r.Lower
		}
		if r.Upper.Before(minUpper) {
			minUpper = r.Upper
		}
	}
	if maxLower.After(minUpper) {
		return Interval{Lower: minUpper, Upper: maxLower}, nil
	}
	return Interval{Lower: maxLower, Upper: minUpper}, nil
}
