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

// Package nocloudnet validates a VM's static IP settings and renders them as a
// cloud-init NoCloud network-config (version 2), for the providers that give a
// guest a NoCloud seed (libvirt and Proxmox).
//
// A network attachment's StaticIP, Prefix, Gateway and DNS are checked by
// ParseIPSettings; every value it refuses is an InvalidSpec error whose message
// names the attachment's index and the rule, never the (tenant-supplied)
// value. Render turns the resulting interfaces into the network-config: each
// NIC matched by its MAC address and named by the caller.
package nocloudnet

import (
	"fmt"
	"net/netip"
	"strings"

	"sigs.k8s.io/yaml"

	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
	"github.com/projectbeskar/virtrigaud/sdk/provider/errors"
)

// Messages of the InvalidSpec errors ParseIPSettings returns. Each takes the
// attachment's index; none echoes the value.
const (
	// StaticIPInvalidMessage: the static IP is not a usable unicast address.
	StaticIPInvalidMessage = "network %d: the static IP address is not a valid unicast address"
	// PrefixInvalidMessage: the static IP has no usable prefix length.
	PrefixInvalidMessage = "network %d: a static IP address needs a prefix length of 1 to 32 (IPv4) or 1 to 128 (IPv6)"
	// GatewayInvalidMessage: the gateway is not a unicast address of the
	// static IP's family.
	GatewayInvalidMessage = "network %d: the gateway is not a valid unicast address of the same family as the static IP address"
	// DNSInvalidMessage: a DNS server is not an IP address.
	DNSInvalidMessage = "network %d: the DNS servers must be a comma-separated list of IP addresses"
)

// Default routes of a static address, by family.
const (
	defaultRouteIPv4 = "0.0.0.0/0"
	defaultRouteIPv6 = "::/0"
)

// Network is a NoCloud network-config, version 2.
type Network struct {
	Version   int                 `json:"version"`
	Ethernets map[string]Ethernet `json:"ethernets"`
}

// Ethernet is one NIC of a Network: matched by its MAC and renamed to
// SetName.
type Ethernet struct {
	Match       Match        `json:"match"`
	SetName     string       `json:"set-name"`
	DHCP4       bool         `json:"dhcp4,omitempty"`
	DHCP6       bool         `json:"dhcp6,omitempty"`
	Addresses   []string     `json:"addresses,omitempty"`
	Routes      []Route      `json:"routes,omitempty"`
	Nameservers *Nameservers `json:"nameservers,omitempty"`
}

// Match matches a NIC by MAC address.
type Match struct {
	MACAddress string `json:"macaddress"`
}

// Route is a route of a NIC.
type Route struct {
	To  string `json:"to"`
	Via string `json:"via"`
}

// Nameservers are the DNS servers of a NIC.
type Nameservers struct {
	Addresses []string `json:"addresses"`
}

// IPSettings are one attachment's validated IP settings.
type IPSettings struct {
	// DHCP is true when the attachment has no static IP.
	DHCP bool
	// Address is the static IP with its prefix length ("192.0.2.10/24"),
	// empty for DHCP.
	Address string
	// Gateway is the static IP's gateway, empty when none is set (always
	// empty for DHCP).
	Gateway string
	// DNS are the attachment's DNS servers, normalised, in order (DHCP
	// entries keep theirs too).
	DNS []string
}

// Interface is one NIC Render configures.
type Interface struct {
	// Name is the entry's key and the name the NIC is given (set-name).
	Name string
	// MAC is the NIC's MAC address, as it is matched (lower-case).
	MAC string
	// DHCP4 asks for DHCPv4 on the NIC.
	DHCP4 bool
	// DHCP6 asks for DHCPv6 on the NIC (omitted from the output when false,
	// so a caller that never sets it renders exactly as before).
	DHCP6 bool
	// Address is a static IP with its prefix length (Address of IPSettings).
	Address string
	// Gateway, when set with Address, is the next hop of the NIC's default
	// route (0.0.0.0/0, or ::/0 for an IPv6 Address).
	Gateway string
	// DNS are the NIC's DNS servers.
	DNS []string
}

// ParseIPSettings validates attachment i's IP settings: DHCP when it has no
// StaticIP, otherwise the address with its prefix and the gateway. The prefix
// comes from Prefix, or from the address itself when it is written in CIDR
// form (then Prefix, if also set, must agree). The DNS servers are kept for
// both. The prefix and gateway of a DHCP entry are not checked and not
// returned. Every refusal is an InvalidSpec error (see the messages above).
func ParseIPSettings(i int, a *contracts.NetworkAttachment) (IPSettings, error) {
	settings := IPSettings{DHCP: true}
	dns, err := ParseDNSServers(i, a.DNS)
	if err != nil {
		return settings, err
	}
	settings.DNS = dns
	raw := strings.TrimSpace(a.StaticIP)
	if raw == "" {
		return settings, nil
	}

	var addr netip.Addr
	bits := int(a.Prefix)
	if strings.Contains(raw, "/") {
		prefix, err := netip.ParsePrefix(raw)
		if err != nil {
			return settings, errors.NewInvalidSpec(StaticIPInvalidMessage, i)
		}
		if bits != 0 && bits != prefix.Bits() {
			return settings, errors.NewInvalidSpec(PrefixInvalidMessage, i)
		}
		addr, bits = prefix.Addr(), prefix.Bits()
	} else {
		parsed, err := netip.ParseAddr(raw)
		if err != nil {
			return settings, errors.NewInvalidSpec(StaticIPInvalidMessage, i)
		}
		addr = parsed
	}
	if !UsableUnicast(addr) {
		return settings, errors.NewInvalidSpec(StaticIPInvalidMessage, i)
	}
	maxBits := 128
	if addr.Is4() {
		maxBits = 32
	}
	if bits < 1 || bits > maxBits {
		return settings, errors.NewInvalidSpec(PrefixInvalidMessage, i)
	}
	settings.DHCP = false
	settings.Address = fmt.Sprintf("%s/%d", addr, bits)

	if gw := strings.TrimSpace(a.Gateway); gw != "" {
		gwAddr, err := netip.ParseAddr(gw)
		if err != nil || !UsableUnicast(gwAddr) || gwAddr.Is4() != addr.Is4() {
			return settings, errors.NewInvalidSpec(GatewayInvalidMessage, i)
		}
		settings.Gateway = gwAddr.String()
	}
	return settings, nil
}

// ParseDNSServers validates attachment i's comma-separated DNS servers and
// returns them normalised, in order (empty entries skipped). A server that is
// not a usable unicast IP address is an InvalidSpec error.
func ParseDNSServers(i int, dns string) ([]string, error) {
	var servers []string
	for _, server := range strings.Split(dns, ",") {
		server = strings.TrimSpace(server)
		if server == "" {
			continue
		}
		serverAddr, err := netip.ParseAddr(server)
		if err != nil || !UsableUnicast(serverAddr) {
			return nil, errors.NewInvalidSpec(DNSInvalidMessage, i)
		}
		servers = append(servers, serverAddr.String())
	}
	return servers, nil
}

// UsableUnicast reports whether addr is a plain unicast address: valid, not
// zoned, not an IPv4-mapped IPv6 one, and neither unspecified, loopback nor
// multicast.
func UsableUnicast(addr netip.Addr) bool {
	return addr.IsValid() && addr.Zone() == "" && !addr.Is4In6() &&
		!addr.IsUnspecified() && !addr.IsLoopback() && !addr.IsMulticast()
}

// Render renders the network-config of ifaces, prefixed by header (a YAML
// comment block, or "" for none). Each interface becomes the entry Name: its
// MAC matched, set-name Name, dhcp4 or its static Address with a default
// route through Gateway, and its DNS servers. dhcp6 is written only for an
// interface that sets DHCP6. It returns nil when ifaces is
// empty: a seed without network-config, so cloud-init falls back to DHCP on
// the first NIC.
func Render(header string, ifaces []Interface) ([]byte, error) {
	if len(ifaces) == 0 {
		return nil, nil
	}
	doc := Network{Version: 2, Ethernets: make(map[string]Ethernet, len(ifaces))}
	for _, iface := range ifaces {
		eth := Ethernet{Match: Match{MACAddress: iface.MAC}, SetName: iface.Name, DHCP4: iface.DHCP4, DHCP6: iface.DHCP6}
		if iface.Address != "" {
			eth.Addresses = []string{iface.Address}
			if iface.Gateway != "" {
				to := defaultRouteIPv4
				if strings.Contains(iface.Address, ":") {
					to = defaultRouteIPv6
				}
				eth.Routes = []Route{{To: to, Via: iface.Gateway}}
			}
		}
		if len(iface.DNS) > 0 {
			eth.Nameservers = &Nameservers{Addresses: iface.DNS}
		}
		doc.Ethernets[iface.Name] = eth
	}
	out, err := yaml.Marshal(doc)
	if err != nil {
		return nil, fmt.Errorf("render the cloud-init network-config: %w", err)
	}
	if header == "" {
		return out, nil
	}
	return append([]byte(header), out...), nil
}
