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

// Package netclaim holds the manager's address-ownership primitives for the
// network catalogue of cloudhypervisor Providers. In this release it only
// parses and canonicalises the addresses and MACs a tenant configures: no
// configured value is trusted (checked against a policy, claimed or sent to
// a host) before it passes ParseIP or ParseMAC.
package netclaim

import (
	"errors"
	"net"
	"net/netip"
	"strings"
)

// Reasons an address or MAC is refused. The messages name the rule only,
// never the value.
var (
	// ErrUnparsable: not an IPv4 or IPv6 address (or not a 6-byte MAC).
	ErrUnparsable = errors.New("does not parse")
	// ErrZone: an IPv6 address with a zone.
	ErrZone = errors.New("has a zone")
	// ErrMapped: an IPv4-mapped IPv6 address.
	ErrMapped = errors.New("is an IPv4-mapped IPv6 address")
	// ErrSpecial: unspecified, loopback, multicast, link-local or the
	// limited broadcast address (not a global unicast address).
	ErrSpecial = errors.New("is an unspecified, loopback, multicast, link-local or broadcast address")
	// ErrMACNotUnicast: a multicast (or broadcast) MAC.
	ErrMACNotUnicast = errors.New("is not a unicast MAC")
	// ErrMACZero: the all-zero MAC.
	ErrMACZero = errors.New("is the all-zero MAC")
)

// ParseIP parses s as a host address a VM may configure and returns it
// canonical (dotted IPv4, RFC 5952 IPv6 via String). It refuses anything
// that does not parse as a plain address (a prefix length included), a
// zone, an IPv4-mapped IPv6 address, and the unspecified, loopback,
// multicast and link-local addresses.
func ParseIP(s string) (netip.Addr, error) {
	a, err := netip.ParseAddr(strings.TrimSpace(s))
	if err != nil || strings.TrimSpace(s) != s {
		return netip.Addr{}, ErrUnparsable
	}
	switch {
	case a.Zone() != "":
		return netip.Addr{}, ErrZone
	case a.Is4In6():
		return netip.Addr{}, ErrMapped
	case a.IsUnspecified(), a.IsLoopback(), a.IsMulticast(), a.IsLinkLocalUnicast(), a.IsLinkLocalMulticast(),
		a.IsInterfaceLocalMulticast(), !a.IsGlobalUnicast():
		return netip.Addr{}, ErrSpecial
	}
	return a, nil
}

// ParseMAC parses s as a 6-byte unicast MAC that is not all-zero and
// returns it canonical: lower-case, colon-separated.
func ParseMAC(s string) (string, net.HardwareAddr, error) {
	hw, err := net.ParseMAC(s)
	if err != nil || len(hw) != 6 {
		return "", nil, ErrUnparsable
	}
	if hw[0]&0x01 != 0 {
		return "", nil, ErrMACNotUnicast
	}
	zero := true
	for _, b := range hw {
		if b != 0 {
			zero = false
		}
	}
	if zero {
		return "", nil, ErrMACZero
	}
	return strings.ToLower(hw.String()), hw, nil
}

// LocallyAdministered reports whether hw has the locally administered bit
// set (the only MACs a tenant may supply).
func LocallyAdministered(hw net.HardwareAddr) bool {
	return len(hw) == 6 && hw[0]&0x02 != 0
}
