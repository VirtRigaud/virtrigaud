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

package server

import (
	"errors"
	"net/netip"
	"strconv"
	"strings"
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/netmac"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// testVMUID is the VM the authorisations under test are for.
const testVMUID = "6f9619ff-8b86-4d01-b42d-00cf4fc964ff"

// derivedNIC is NIC name (index i) carrying the VM's derived MAC (alternate
// alt) of NIC index of.
func derivedNIC(name string, of, alt int) *providerv1.NICAuthorization {
	n := noneNIC(name)
	n.Mac = netmac.Derive(testVMUID, "net"+strconv.Itoa(of), alt)
	return n
}

func noneNIC(name string) *providerv1.NICAuthorization {
	return &providerv1.NICAuthorization{Name: name, CatalogEntry: "lab", PhysicalNetwork: "lab", Mtu: 1500, GuestMtu: 1500,
		AntiSpoof: providerv1.AntiSpoofMode_ANTI_SPOOF_MODE_NONE}
}

func authOf(nics ...*providerv1.NICAuthorization) *providerv1.NetworkAuthorization {
	return &providerv1.NetworkAuthorization{Version: 1, Nics: nics}
}

func macNIC(name string, last byte) *providerv1.NICAuthorization {
	n := noneNIC(name)
	n.Mac = []byte{6, 0, 0, 0, 0, last}
	return n
}

func v4(a, b, c, d byte, prefix uint32) *providerv1.AuthorizedAddress {
	return &providerv1.AuthorizedAddress{Ip: []byte{a, b, c, d}, PrefixLen: prefix}
}

func v6(s string, prefix uint32) *providerv1.AuthorizedAddress {
	ip := netip.MustParseAddr(s).As16()
	return &providerv1.AuthorizedAddress{Ip: ip[:], PrefixLen: prefix}
}

func addrs(a ...*providerv1.AuthorizedAddress) []*providerv1.AuthorizedAddress { return a }

func manyAddrs(n int) []*providerv1.AuthorizedAddress {
	var out []*providerv1.AuthorizedAddress
	for i := 0; i < n; i++ {
		out = append(out, v4(192, 0, 2, byte(10+i), 24))
	}
	return out
}

// withAddrs is an authorisation of one NIC with a claimed MAC and addrs.
func withAddrs(a ...*providerv1.AuthorizedAddress) *providerv1.NetworkAuthorization {
	n := macNIC("eth0", 1)
	n.Addresses = a
	return authOf(n)
}

// TestCheckAuthorizationClaims: a claimed MAC and claimed addresses that are
// well formed are admitted; the refusals are in TestCheckAuthorization.
func TestCheckAuthorizationClaims(t *testing.T) {
	two := macNIC("eth1", 2)
	two.Addresses = addrs(v6("2001:db8::10", 64))
	for name, a := range map[string]*providerv1.NetworkAuthorization{
		"MAC only":         authOf(macNIC("eth0", 1)),
		"MAC and v4":       withAddrs(v4(192, 0, 2, 10, 24)),
		"MAC and v6":       withAddrs(v6("2001:db8::10", 64)),
		"v4, v6, host /32": withAddrs(v4(192, 0, 2, 10, 32), v6("2001:db8::10", 128), v4(198, 51, 100, 1, 1)),
		"sixteen":          withAddrs(manyAddrs(16)...),
		"two NICs":         authOf(macNIC("eth0", 1), two),
		"derived (no MAC)": authOf(noneNIC("eth0")),
		"derived MAC":      authOf(derivedNIC("eth0", 0, 0)),
		"derived alt 3":    authOf(derivedNIC("eth0", 0, netmac.MaxAlternate)),
	} {
		if err := checkAuthorization(a, testVMUID, nil); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	// A refusal never quotes the claimed address.
	err := checkAuthorization(withAddrs(v4(127, 0, 0, 1, 8)), testVMUID, nil)
	if err == nil || strings.Contains(err.Error(), "127.0.0.1") {
		t.Errorf("refusal quotes the request: %v", err)
	}
}

func TestCheckAuthorization(t *testing.T) {
	edit := func(f func(n *providerv1.NICAuthorization)) *providerv1.NetworkAuthorization {
		n := noneNIC("eth0")
		f(n)
		return authOf(n)
	}
	if err := checkAuthorization(authOf(noneNIC("eth0")), testVMUID, nil); err != nil {
		t.Fatalf("untagged NONE: %v", err)
	}
	// No NIC is a valid statement (the VM has none); it is matched against
	// the request by checkNetworkAuthorization.
	if err := checkAuthorization(authOf(), testVMUID, nil); err != nil {
		t.Fatalf("no NIC: %v", err)
	}
	eleven := authOf()
	for i := 0; i < 11; i++ {
		eleven.Nics = append(eleven.Nics, noneNIC(string(rune('a'+i))))
	}
	for name, a := range map[string]*providerv1.NetworkAuthorization{
		"version 0":        {Nics: []*providerv1.NICAuthorization{noneNIC("eth0")}},
		"version 2":        {Version: 2, Nics: []*providerv1.NICAuthorization{noneNIC("eth0")}},
		"eleven NICs":      eleven,
		"duplicate name":   authOf(noneNIC("eth0"), noneNIC("eth0")),
		"no name":          edit(func(n *providerv1.NICAuthorization) { n.Name = "" }),
		"no physnet":       edit(func(n *providerv1.NICAuthorization) { n.PhysicalNetwork = "" }),
		"access VLAN":      edit(func(n *providerv1.NICAuthorization) { n.AccessVlan = 120 }),
		"access VLAN 4095": edit(func(n *providerv1.NICAuthorization) { n.AccessVlan = 4095 }),
		"MAC_ONLY":         edit(func(n *providerv1.NICAuthorization) { n.AntiSpoof = providerv1.AntiSpoofMode_ANTI_SPOOF_MODE_MAC_ONLY }),
		"STRICT":           edit(func(n *providerv1.NICAuthorization) { n.AntiSpoof = providerv1.AntiSpoofMode_ANTI_SPOOF_MODE_STRICT }),
		"unspecified mode": edit(func(n *providerv1.NICAuthorization) {
			n.AntiSpoof = providerv1.AntiSpoofMode_ANTI_SPOOF_MODE_UNSPECIFIED
		}),
		"MAC five bytes":               edit(func(n *providerv1.NICAuthorization) { n.Mac = []byte{2, 0, 0, 0, 1} }),
		"MAC seven bytes":              edit(func(n *providerv1.NICAuthorization) { n.Mac = []byte{2, 0, 0, 0, 0, 0, 1} }),
		"MAC multicast":                edit(func(n *providerv1.NICAuthorization) { n.Mac = []byte{3, 0, 0, 0, 0, 1} }),
		"MAC universal":                edit(func(n *providerv1.NICAuthorization) { n.Mac = []byte{0, 0x16, 0x3e, 0, 0, 1} }),
		"MAC host-side octet":          edit(func(n *providerv1.NICAuthorization) { n.Mac = []byte{0xfe, 0, 0, 0, 0, 1} }),
		"MAC all zero":                 edit(func(n *providerv1.NICAuthorization) { n.Mac = make([]byte, 6) }),
		"addresses, no MAC":            edit(func(n *providerv1.NICAuthorization) { n.Addresses = addrs(v4(192, 0, 2, 10, 24)) }),
		"same MAC twice":               authOf(macNIC("a", 1), macNIC("b", 1)),
		"unspecified v4":               withAddrs(v4(0, 0, 0, 0, 24)),
		"unspecified v6":               withAddrs(&providerv1.AuthorizedAddress{Ip: make([]byte, 16), PrefixLen: 64}),
		"loopback v4":                  withAddrs(v4(127, 0, 0, 1, 8)),
		"loopback v6":                  withAddrs(v6("::1", 128)),
		"multicast v4":                 withAddrs(v4(224, 0, 0, 1, 24)),
		"multicast v6":                 withAddrs(v6("ff02::1", 64)),
		"link-local v4":                withAddrs(v4(169, 254, 1, 1, 16)),
		"link-local v6":                withAddrs(v6("fe80::1", 64)),
		"IPv4-mapped v6":               withAddrs(v6("::ffff:192.0.2.1", 120)),
		"IP of 5 bytes":                withAddrs(&providerv1.AuthorizedAddress{Ip: []byte{1, 2, 3, 4, 5}, PrefixLen: 24}),
		"empty IP":                     withAddrs(&providerv1.AuthorizedAddress{PrefixLen: 24}),
		"v4 prefix 0":                  withAddrs(v4(192, 0, 2, 10, 0)),
		"v4 prefix 33":                 withAddrs(v4(192, 0, 2, 10, 33)),
		"v6 prefix 0":                  withAddrs(v6("2001:db8::10", 0)),
		"v6 prefix 129":                withAddrs(v6("2001:db8::10", 129)),
		"duplicate address":            withAddrs(v4(192, 0, 2, 10, 24), v4(192, 0, 2, 10, 25)),
		"seventeen addrs":              withAddrs(manyAddrs(17)...),
		"derived range, not this VM's": edit(func(n *providerv1.NICAuthorization) { n.Mac = []byte{2, 0, 0, 0, 0, 1} }),
		"another NIC's derived MAC":    authOf(derivedNIC("eth0", 1, 0)),
		"another VM's derived MAC": edit(func(n *providerv1.NICAuthorization) {
			n.Mac = netmac.Derive("00000000-0000-0000-0000-000000000001", "net0", 0)
		}),
		"limited broadcast v4": withAddrs(v4(255, 255, 255, 255, 32)),
		"MTU too small":        edit(func(n *providerv1.NICAuthorization) { n.Mtu = 1000 }),
		"MTU too large":        edit(func(n *providerv1.NICAuthorization) { n.Mtu = 9300 }),
		"guest MTU above MTU":  edit(func(n *providerv1.NICAuthorization) { n.GuestMtu = 9000 }),
		"guest MTU too small":  edit(func(n *providerv1.NICAuthorization) { n.GuestMtu = 576 }),
	} {
		if err := checkAuthorization(a, testVMUID, nil); !errors.Is(err, errNetworkNotRealisable) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// TestCheckAuthorizationAccessVLAN: an access VLAN is admitted only on a
// ready physical network whose current report filters VLANs and lists that
// VLAN; an untagged NIC needs no VLAN in the report.
func TestCheckAuthorizationAccessVLAN(t *testing.T) {
	vlan := func(v uint32) *providerv1.NetworkAuthorization {
		n := noneNIC("eth0")
		n.AccessVlan = v
		return authOf(n)
	}
	filtering := func(name string, ready bool, ranges ...*providerv1.VLANRange) []*providerv1.PhysnetState {
		return []*providerv1.PhysnetState{{Name: name, Ready: ready, Mtu: 1500, AccessVlans: ranges}}
	}
	r := func(first, last uint32) *providerv1.VLANRange { return &providerv1.VLANRange{First: first, Last: last} }
	for name, tc := range map[string]struct {
		a     *providerv1.NetworkAuthorization
		nets  []*providerv1.PhysnetState
		admit bool
	}{
		"listed":             {vlan(120), filtering("lab", true, r(120, 121)), true},
		"listed in range":    {vlan(121), filtering("lab", true, r(100, 130)), true},
		"not listed":         {vlan(122), filtering("lab", true, r(120, 121)), false},
		"no VLAN listed":     {vlan(120), filtering("lab", true), false},
		"not ready":          {vlan(120), filtering("lab", false, r(120, 120)), false},
		"other physnet":      {vlan(120), filtering("san", true, r(120, 120)), false},
		"no report":          {vlan(120), nil, false},
		"untagged report":    {vlan(120), []*providerv1.PhysnetState{{Name: "lab", Ready: true, Mtu: 1500, Untagged: true}}, false},
		"VLAN 4095 listed":   {vlan(4095), filtering("lab", true, r(4000, 4095)), false},
		"untagged, no VLANs": {authOf(noneNIC("eth0")), filtering("lab", true, r(120, 120)), true},
	} {
		err := checkAuthorization(tc.a, testVMUID, tc.nets)
		if (err == nil) != tc.admit {
			t.Errorf("%s: admitted %v (%v), want %v", name, err == nil, err, tc.admit)
		}
	}
}

// TestCheckAuthorizationAntiSpoof: MAC_ONLY and STRICT are admitted only on
// a ready physical network whose current report carries the mode's
// capabilities (antispoof-mac; all three for STRICT).
func TestCheckAuthorizationAntiSpoof(t *testing.T) {
	all := []string{"antispoof-mac", "antispoof-ipv4", "antispoof-ipv6"}
	ready := func(name string, caps ...string) []*providerv1.PhysnetState {
		return []*providerv1.PhysnetState{{Name: name, Ready: true, Mtu: 1500, Untagged: true, Capabilities: caps}}
	}
	mode := func(m providerv1.AntiSpoofMode) *providerv1.NetworkAuthorization {
		n := noneNIC("eth0")
		n.AntiSpoof = m
		return authOf(n)
	}
	macOnly, strict := mode(providerv1.AntiSpoofMode_ANTI_SPOOF_MODE_MAC_ONLY), mode(providerv1.AntiSpoofMode_ANTI_SPOOF_MODE_STRICT)
	for name, tc := range map[string]struct {
		a     *providerv1.NetworkAuthorization
		nets  []*providerv1.PhysnetState
		admit bool
	}{
		"MACOnly, mac":          {macOnly, ready("lab", "antispoof-mac"), true},
		"MACOnly, all":          {macOnly, ready("lab", all...), true},
		"MACOnly, none":         {macOnly, ready("lab"), false},
		"MACOnly, no report":    {macOnly, nil, false},
		"strict, all":           {strict, ready("lab", all...), true},
		"strict, mac only":      {strict, ready("lab", "antispoof-mac"), false},
		"strict, no ipv6":       {strict, ready("lab", "antispoof-mac", "antispoof-ipv4"), false},
		"strict, other physnet": {strict, ready("other", all...), false},
		"strict, not ready":     {strict, []*providerv1.PhysnetState{{Name: "lab", Capabilities: all}}, false},
		"none, no report":       {authOf(noneNIC("eth0")), nil, true},
		"unspecified, all":      {mode(providerv1.AntiSpoofMode_ANTI_SPOOF_MODE_UNSPECIFIED), ready("lab", all...), false},
		"unknown enum, all":     {mode(providerv1.AntiSpoofMode(9)), ready("lab", all...), false},
	} {
		err := checkAuthorization(tc.a, testVMUID, tc.nets)
		if (err == nil) != tc.admit {
			t.Errorf("%s: admitted %v (%v), want %v", name, err == nil, err, tc.admit)
		}
	}
}
