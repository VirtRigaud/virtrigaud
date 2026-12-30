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

// Package netfilter is the per-host agent's backend-neutral anti-spoofing
// contract for one VM NIC (development builds only), and its nftables
// realisation for a NIC whose host-side endpoint is a TAP (the Linux bridge
// backend; an Open vSwitch backend is to realise the same Spec).
//
// A Spec names one endpoint, its mode and, when active, the traffic its
// guest may send. Every mode drops, before the frame reaches the bridge:
//
//   - a frame whose source MAC is not the NIC's MAC;
//   - a VLAN-tagged frame (802.1Q, 802.1ad, 0x9100, 0x88e7): the NIC is an
//     access port;
//   - DHCPv4 and DHCPv6 server messages and IPv6 router advertisements and
//     redirects (and router renumbering), including inside IPv6 extension
//     headers, and an IPv6 first fragment whose layer 4 header is not in it
//     or any link-scoped IPv6 fragment (a split header chain would hide
//     them);
//   - an ARP packet whose sender MAC is not the NIC's MAC or whose hardware
//     type is not Ethernet;
//   - every frame that is neither ARP, IPv4 nor IPv6 (STP, LLDP, ...).
//
// MACOnly accepts any IPv4 and IPv6 source address beyond that. Strict
// accepts, in addition:
//
//   - IPv4: an ARP sender address and an IPv4 source address in the
//     authorised set, an ARP probe (sender 0.0.0.0) and a DHCPv4 client's
//     discovery (0.0.0.0:68 to 255.255.255.255:67); every other IPv4 is
//     dropped;
//   - IPv6, when at least one IPv6 address is authorised: a source address
//     in the authorised set, the NIC's own link-local address (LinkLocal:
//     the one its MAC gives), the unspecified source for duplicate address
//     detection and multicast listener reports; the target of a neighbour
//     advertisement, and of duplicate address detection, must be that
//     link-local address or in the authorised set, and neighbour discovery
//     is never fragmented; every other IPv6 is dropped, a link-local
//     address the guest made another way (a stable privacy or random one)
//     included;
//   - IPv6, when no IPv6 address is authorised: nothing. Every IPv6 frame
//     is dropped, link-local, neighbour discovery, router solicitation,
//     duplicate address detection and multicast listener reports included,
//     so a NIC with IPv4 addresses only cannot claim another NIC's
//     link-local address.
//
// What it does not do: it is no stateful firewall and isolates nothing
// between guests of the same segment beyond these source checks (a guest
// may still send any traffic from its own addresses to any other guest);
// MACOnly binds no IP address, link-local included; and it learns nothing
// from observed traffic: the authorised set is the one the manager signed.
// The manager still never shares a segment that carries a Strict catalogue
// entry with IPv6 prefixes between namespaces: a helper of an earlier
// version accepts any link-local address, and the network report does not
// tell the two apart.
//
// An inactive Spec (Active false) drops everything: an endpoint is filtered
// deny-all before it ever forwards, and goes back to deny-all when its VM
// stops.
package netfilter

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"regexp"
	"slices"
)

// Mode is an anti-spoofing mode a backend enforces.
type Mode int

// The modes. There is no "none": an endpoint without anti-spoofing has no
// Spec.
const (
	// ModeUnknown is no valid mode.
	ModeUnknown Mode = iota
	// ModeMACOnly enforces the source MAC (and ARP sender MAC), drops VLAN
	// tags and DHCP/RA server messages, and accepts any IP source address.
	ModeMACOnly
	// ModeStrict enforces ModeMACOnly and, in addition, the IPv4 and IPv6
	// source addresses (and ARP sender address, IPv6 neighbour
	// advertisement target) against the authorised set.
	ModeStrict
)

// String names the mode as the contract does.
func (m Mode) String() string {
	switch m {
	case ModeMACOnly:
		return "MACOnly"
	case ModeStrict:
		return "Strict"
	}
	return "Unknown"
}

// Bounds of a Spec.
const (
	// MaxAddresses is the most authorised addresses of one family.
	MaxAddresses = 16
	// macLen is an Ethernet MAC's length.
	macLen = 6
)

// Capabilities are the anti-spoofing protections a backend that realises
// Specs enforces, in the contract's order (the network report's closed set).
var Capabilities = []string{CapabilityMAC, CapabilityIPv4, CapabilityIPv6}

// The capability names of the network report.
const (
	// CapabilityMAC: source MAC, ARP sender MAC, VLAN tag and server
	// message enforcement (ModeMACOnly).
	CapabilityMAC = "antispoof-mac"
	// CapabilityIPv4: IPv4 source and ARP sender address enforcement.
	CapabilityIPv4 = "antispoof-ipv4"
	// CapabilityIPv6: IPv6 source and neighbour advertisement target
	// enforcement. A helper that accepted any link-local address reported
	// it too: it does not prove that link-local addresses are bound.
	CapabilityIPv6 = "antispoof-ipv6"
)

// Spec is the anti-spoofing filter of one endpoint.
type Spec struct {
	// Device is the endpoint's host-side device (a TAP's name).
	Device string
	// Mode is the enforced mode.
	Mode Mode
	// Active: the authorised traffic passes. False: everything is dropped.
	Active bool
	// MAC is the guest's MAC (locally administered unicast).
	MAC net.HardwareAddr
	// IPv4 and IPv6 are the authorised source addresses (Strict only),
	// sorted, each at most once.
	IPv4, IPv6 []netip.Addr
}

// deviceRe is a device name the compiler accepts: the agent's TAP name
// shape (netlife.TapName), which is also a safe nftables identifier.
var deviceRe = regexp.MustCompile(`^vr[a-z2-7]{13}$`)

// ValidDevice reports a device name a Spec may name.
func ValidDevice(name string) bool { return deviceRe.MatchString(name) }

// ErrInvalid refuses a Spec outside its grammar.
var ErrInvalid = errors.New("netfilter: invalid filter")

// Validate refuses a Spec outside its grammar: a device that is not of the
// agent's TAP shape, an unknown mode, a MAC that is not locally administered
// unicast (or is the host side of a TAP, first octet 0xfe), addresses in
// MACOnly, more than MaxAddresses of a family, an address of the wrong
// family, an address that is not global unicast (loopback, link-local,
// multicast, unspecified, IPv4-mapped) or limited broadcast, unsorted or
// repeated addresses.
func (s Spec) Validate() error {
	bad := func(format string, args ...any) error {
		return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, args...))
	}
	switch {
	case !ValidDevice(s.Device):
		return bad("the device is not of the agent's TAP shape")
	case s.Mode != ModeMACOnly && s.Mode != ModeStrict:
		return bad("unknown mode %d", s.Mode)
	case !guestMAC(s.MAC):
		return bad("the MAC is not a locally administered unicast guest MAC")
	case s.Mode == ModeMACOnly && (len(s.IPv4) != 0 || len(s.IPv6) != 0):
		return bad("addresses in mode MACOnly")
	case len(s.IPv4) > MaxAddresses || len(s.IPv6) > MaxAddresses:
		return bad("more than %d addresses of a family", MaxAddresses)
	}
	if err := checkAddrs(s.IPv4, true); err != nil {
		return bad("IPv4: %v", err)
	}
	if err := checkAddrs(s.IPv6, false); err != nil {
		return bad("IPv6: %v", err)
	}
	return nil
}

// guestMAC reports a locally administered unicast MAC that is not all zero
// and not the host side of a TAP (netlife.HostMAC sets the first octet to
// 0xfe).
func guestMAC(m net.HardwareAddr) bool {
	const multicastBit, localBit, hostSide = 0x01, 0x02, 0xfe
	return len(m) == macLen && m[0]&multicastBit == 0 && m[0]&localBit != 0 && m[0] != hostSide &&
		!slices.Equal([]byte(m), make([]byte, macLen))
}

// LinkLocal is the IPv6 link-local address of a NIC with MAC m: fe80::/64
// with the modified EUI-64 interface identifier of m (RFC 4291, appendix A).
// It is the only link-local address a Strict filter lets the NIC use. m is
// a guest MAC (6 bytes); another length gives the zero Addr.
func LinkLocal(m net.HardwareAddr) netip.Addr {
	const localBit = 0x02
	if len(m) != macLen {
		return netip.Addr{}
	}
	return netip.AddrFrom16([16]byte{0: 0xfe, 1: 0x80,
		8: m[0] ^ localBit, 9: m[1], 10: m[2], 11: 0xff, 12: 0xfe, 13: m[3], 14: m[4], 15: m[5]})
}

// checkAddrs checks one family's addresses. The error names an index only.
func checkAddrs(as []netip.Addr, v4 bool) error {
	for i, a := range as {
		switch {
		case !a.IsValid() || a.Is4() != v4 || a.Is4In6() || a.Zone() != "":
			return fmt.Errorf("address %d is not of the family", i)
		case !a.IsGlobalUnicast() || a == netip.AddrFrom4([4]byte{255, 255, 255, 255}):
			return fmt.Errorf("address %d is not a unicast address", i)
		case i > 0 && as[i-1].Compare(a) >= 0:
			return fmt.Errorf("address %d is not sorted or is repeated", i)
		}
	}
	return nil
}

// Equal reports two Specs that enforce the same thing.
func (s Spec) Equal(o Spec) bool {
	return s.Device == o.Device && s.Mode == o.Mode && s.Active == o.Active && slices.Equal(s.MAC, o.MAC) &&
		slices.Equal(s.IPv4, o.IPv4) && slices.Equal(s.IPv6, o.IPv6)
}

// Addresses returns the authorised addresses, IPv4 first, each family
// sorted.
func (s Spec) Addresses() []netip.Addr {
	return append(slices.Clone(s.IPv4), s.IPv6...)
}

// SortAddrs sorts and splits addresses by family, dropping repeats.
func SortAddrs(as []netip.Addr) (v4, v6 []netip.Addr) {
	for _, a := range as {
		if a.Is4() {
			v4 = append(v4, a)
		} else {
			v6 = append(v6, a)
		}
	}
	slices.SortFunc(v4, netip.Addr.Compare)
	slices.SortFunc(v6, netip.Addr.Compare)
	return slices.Compact(v4), slices.Compact(v6)
}
