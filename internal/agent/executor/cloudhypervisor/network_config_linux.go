//go:build virtrigaud_dev && linux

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

package cloudhypervisor

import (
	"bytes"
	"fmt"
	"net"
	"net/netip"
	"sort"
	"strconv"
	"strings"

	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/agent/executor"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// The NoCloud seed of a Create that carries a network authorisation holds a
// cloud-init network-config (version 2, the netplan dialect) that configures
// each authorised NIC:
//   - the NIC is matched by its MAC (the claimed one, or the derived one the
//     NIC was created with), so the guest's interface naming does not matter;
//     no set-name is written, and the entry is keyed by the authorised NIC's
//     name;
//   - the addresses are the authorised ones, never an address read from
//     networks_json or observed on the host; a NIC with addresses does not
//     use DHCP and a NIC without them does (IPv4);
//   - the gateway (an IPv4 default route) and the DNS servers come from the
//     matching networks_json entry, and only when they are valid: a gateway
//     must be an IPv4 address inside one of the NIC's IPv4 prefixes, a DNS
//     entry that is not an IP address is left out;
//   - the MTU is the authorised guest MTU.
//
// The text is rendered by hand in a fixed order, so the same request always
// yields the same bytes.

// seedNetworkConfig is the network-config of the Create op carries (nil: the
// request carries no network authorisation, and the seed has none). The NIC
// MACs are the ones nicIntent records; host asks nicIntent to check the
// host's current state too (the rendered bytes never depend on it).
func (e *Executor) seedNetworkConfig(op executor.Operation, host bool) ([]byte, error) {
	var req providerv1.CreateRequest
	if err := proto.Unmarshal(op.Payload, &req); err != nil {
		return nil, fmt.Errorf("%w: does not decode", errRequest)
	}
	auth := req.GetNetworkAuthorization()
	raw := strings.TrimSpace(req.GetNetworksJson())
	if auth == nil || raw == "" || raw == "null" {
		return nil, nil
	}
	nets, err := decodeNetworks(raw)
	if err != nil {
		return nil, fmt.Errorf("%w: networks do not decode: %w", errRequest, err)
	}
	nics, err := e.nicIntent(op, host)
	if err != nil {
		return nil, err
	}
	macs := make([]string, len(nics))
	for i, n := range nics {
		macs[i] = n.MAC
	}
	return networkConfigFor(auth, nets, macs)
}

// networkConfigFor renders the network-config of auth's NICs. nets are the
// request's networks (one per authorised NIC, in order) and macs the MACs
// the NICs are created with.
func networkConfigFor(auth *providerv1.NetworkAuthorization, nets []networkJSON, macs []string) ([]byte, error) {
	if len(auth.GetNics()) != len(nets) || len(macs) != len(nets) {
		return nil, fmt.Errorf("%w: the network authorisation, the networks and the NICs differ in number", errRequest)
	}
	var b bytes.Buffer
	b.WriteString("version: 2\nethernets:\n")
	for i, n := range auth.GetNics() {
		if _, err := net.ParseMAC(macs[i]); err != nil {
			return nil, fmt.Errorf("%w: NIC %d has no valid MAC", errRequest, i)
		}
		addrs, err := authorizedPrefixes(n.GetAddresses())
		if err != nil {
			return nil, fmt.Errorf("%w: NIC %d: %w", errRequest, i, err)
		}
		fmt.Fprintf(&b, "  %s:\n    match:\n      macaddress: %s\n    mtu: %d\n", strconv.Quote(n.GetName()),
			strconv.Quote(strings.ToLower(macs[i])), n.GetGuestMtu())
		if len(addrs) == 0 {
			b.WriteString("    dhcp4: true\n")
			continue
		}
		b.WriteString("    dhcp4: false\n    dhcp6: false\n    addresses:\n")
		for _, p := range addrs {
			fmt.Fprintf(&b, "      - %s\n", strconv.Quote(p.String()))
		}
		gw, err := gatewayFor(nets[i].Gateway, addrs)
		if err != nil {
			return nil, fmt.Errorf("%w: NIC %d: %w", errRequest, i, err)
		}
		if gw.IsValid() {
			fmt.Fprintf(&b, "    routes:\n      - to: default\n        via: %s\n", strconv.Quote(gw.String()))
		}
		if dns := dnsServers(nets[i].DNS); len(dns) != 0 {
			b.WriteString("    nameservers:\n      addresses:\n")
			for _, d := range dns {
				fmt.Fprintf(&b, "        - %s\n", strconv.Quote(d.String()))
			}
		}
	}
	return b.Bytes(), nil
}

// authorizedPrefixes is the addresses of a NIC as prefixes (the address with
// its prefix length, not masked), sorted by address then length.
func authorizedPrefixes(addrs []*providerv1.AuthorizedAddress) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for j, a := range addrs {
		ip, ok := netip.AddrFromSlice(a.GetIp())
		if !ok {
			return nil, fmt.Errorf("address %d is not an IP", j)
		}
		ip = ip.Unmap()
		p, err := ip.Prefix(int(a.GetPrefixLen()))
		if err != nil {
			return nil, fmt.Errorf("address %d has a bad prefix length", j)
		}
		out = append(out, netip.PrefixFrom(ip, p.Bits()))
	}
	sort.Slice(out, func(i, j int) bool {
		if c := out[i].Addr().Compare(out[j].Addr()); c != 0 {
			return c < 0
		}
		return out[i].Bits() < out[j].Bits()
	})
	return out, nil
}

// gatewayFor is the default gateway raw names (none: the zero Addr). It must
// be an IPv4 address inside one of the NIC's IPv4 prefixes and not the NIC's
// own address.
func gatewayFor(raw string, addrs []netip.Prefix) (netip.Addr, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return netip.Addr{}, nil
	}
	gw, err := netip.ParseAddr(raw)
	if err != nil || !gw.Is4() {
		return netip.Addr{}, fmt.Errorf("the gateway is not an IPv4 address")
	}
	for _, p := range addrs {
		if p.Addr().Is4() && p.Contains(gw) {
			if p.Addr() == gw {
				return netip.Addr{}, fmt.Errorf("the gateway is the NIC's own address")
			}
			return gw, nil
		}
	}
	return netip.Addr{}, fmt.Errorf("the gateway is not inside one of the NIC's IPv4 prefixes")
}

// dnsServers is the IP addresses in raw, a comma-separated list; an entry
// that is not an IP address is left out. The order is kept, duplicates removed.
func dnsServers(raw string) []netip.Addr {
	var out []netip.Addr
	seen := map[netip.Addr]bool{}
	for _, f := range strings.Split(raw, ",") {
		ip, err := netip.ParseAddr(strings.TrimSpace(f))
		if err != nil || ip.Is4In6() || ip.IsUnspecified() || ip.IsMulticast() {
			continue
		}
		if !seen[ip] {
			seen[ip] = true
			out = append(out, ip)
		}
	}
	return out
}

// checkStaticIPs checks that every networks_json entry's StaticIP (and
// Prefix, when given) is one of the addresses its NIC is authorised: an
// address the request names but the manager did not claim is refused.
func checkStaticIPs(auth *providerv1.NetworkAuthorization, nets []networkJSON) error {
	for i, n := range auth.GetNics() {
		if i >= len(nets) || nets[i].StaticIP == "" {
			continue
		}
		ip, err := netip.ParseAddr(strings.TrimSpace(nets[i].StaticIP))
		if err != nil {
			return fmt.Errorf("%w: network %d's static IP is not an IP address", errRequest, i)
		}
		ok := false
		for _, a := range n.GetAddresses() {
			if au, aok := netip.AddrFromSlice(a.GetIp()); aok && au.Unmap() == ip.Unmap() &&
				(nets[i].Prefix == 0 || (nets[i].Prefix > 0 && uint32(nets[i].Prefix) == a.GetPrefixLen())) {
				ok = true
				break
			}
		}
		if !ok {
			return fmt.Errorf("%w: network %d's static IP is not one of the NIC's authorised addresses", errRequest, i)
		}
	}
	return nil
}
