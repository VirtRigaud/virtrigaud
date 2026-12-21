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

package libvirt

// A VM's static IP settings (spec.networks[].ipAddress, prefix, gateway and
// dns, issue #696). They reach the guest in the NoCloud seed's
// network-config (version 2, rendered by nocloudnet), which Create writes
// next to the user-data when any network attachment sets a static IP or DNS
// servers. Each attachment i is interface i of the domain and becomes entry
// eth<i> of the network-config, matched by that interface's MAC address and
// renamed eth<i>: the provider picks every interface's MAC before the seed is
// built (libvirt would pick them only at define, after it) and writes the same
// MAC into the domain XML, so the match never depends on how the guest names
// its NICs. An attachment without a static IP is listed with DHCP, since a
// network-config replaces cloud-init's DHCP fallback on the first NIC; it
// gets dhcp4 and dhcp6, as the provider's default meta-data asks for.
//
// A VM that sets none of these fields gets no network-config and no
// provider-chosen MAC: its create is unchanged.

import (
	"fmt"
	"net"
	"regexp"
	"strings"

	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
	"github.com/projectbeskar/virtrigaud/internal/providers/nocloudnet"
)

const (
	// renderedNetworkConfigHeader starts every network-config Create renders.
	// A clone recognises its source's rendered network-config by it
	// (cloneNetworkConfig): the static addresses in it are the source's.
	renderedNetworkConfigHeader = "# Rendered by VirtRigaud from the VirtualMachine's spec.networks.\n"

	// networkIPSettingsWithoutAddressMessage refuses a prefix or gateway on
	// an attachment without a static IP: libvirt has nothing to apply them to.
	networkIPSettingsWithoutAddressMessage = "network %d: prefix and gateway apply to a static IP address only; set ipAddress or remove them"
	// networkMACInvalidMessage refuses a MAC the network-config cannot match.
	networkMACInvalidMessage = "network %d: the MAC address must be a unicast, non-zero 48-bit address"
	// networkMACDuplicateMessage refuses two attachments with the same MAC.
	networkMACDuplicateMessage = "network %d: the MAC address is already used by another network of the VM"

	// guestNICNamePrefix names entry i of the network-config: eth<i>.
	guestNICNamePrefix = "eth"
	// maxMACAttempts bounds the draws for a MAC no other NIC of the VM has.
	maxMACAttempts = 16
)

// reMACAddressValue is reMACAddress (clone.go) capturing the address: group
// 1 when single-quoted, group 2 when double-quoted.
var reMACAddressValue = regexp.MustCompile(`<mac\s+address=(?:'([^']*)'|"([^"]*)")\s*/>`)

// guestNetworkRequested reports whether any attachment sets a static IP, a
// prefix, a gateway or DNS servers: the VM needs a network-config.
func guestNetworkRequested(networks []contracts.NetworkAttachment) bool {
	for i := range networks {
		a := &networks[i]
		if strings.TrimSpace(a.StaticIP) != "" || a.Prefix != 0 ||
			strings.TrimSpace(a.Gateway) != "" || strings.TrimSpace(a.DNS) != "" {
			return true
		}
	}
	return false
}

// validateGuestNetworks refuses, as InvalidSpec, IP settings and MACs the
// provider cannot apply (checkGuestNetworks). It touches no host, so Create
// calls it before choosing one.
func validateGuestNetworks(networks []contracts.NetworkAttachment) error {
	if !guestNetworkRequested(networks) {
		return nil
	}
	_, _, err := checkGuestNetworks(networks)
	return err
}

// checkGuestNetworks validates every attachment's IP settings and MAC and
// returns the settings and the normalised MACs ("" where an attachment names
// none), by index. Every value it cannot apply is an InvalidSpec error naming
// the attachment's index, never the value: an invalid address, prefix,
// gateway or DNS server (nocloudnet.ParseIPSettings), a prefix or gateway
// without a static IP, and an invalid or duplicate MAC.
func checkGuestNetworks(networks []contracts.NetworkAttachment) ([]nocloudnet.IPSettings, []string, error) {
	settings := make([]nocloudnet.IPSettings, len(networks))
	macs := make([]string, len(networks))
	used := map[string]bool{}
	for i := range networks {
		a := &networks[i]
		s, err := nocloudnet.ParseIPSettings(i, a)
		if err != nil {
			return nil, nil, contracts.NewInvalidSpecError(err.Error(), nil)
		}
		if s.DHCP && (a.Prefix != 0 || strings.TrimSpace(a.Gateway) != "") {
			return nil, nil, contracts.NewInvalidSpecError(fmt.Sprintf(networkIPSettingsWithoutAddressMessage, i), nil)
		}
		settings[i] = s
		if raw := strings.TrimSpace(a.MacAddress); raw != "" {
			mac, ok := normaliseGuestMAC(raw)
			if !ok {
				return nil, nil, contracts.NewInvalidSpecError(fmt.Sprintf(networkMACInvalidMessage, i), nil)
			}
			if used[mac] {
				return nil, nil, contracts.NewInvalidSpecError(fmt.Sprintf(networkMACDuplicateMessage, i), nil)
			}
			used[mac] = true
			macs[i] = mac
		}
	}
	return settings, macs, nil
}

// planGuestNetwork returns the attachments a create defines its interfaces
// from and the seed's network-config. When no attachment sets IP settings
// (guestNetworkRequested), it returns networks as they are and "". Otherwise
// it validates them (checkGuestNetworks) and returns a copy in which every
// attachment has a MAC (its own, normalised, or one newMAC draws that no
// other attachment has) and the network-config that matches each by it:
// eth<i> with the static address, its default route and DNS servers, or DHCP
// (dhcp4 and dhcp6, as the default meta-data asks for, with its DNS servers)
// for an attachment without a static IP.
func planGuestNetwork(networks []contracts.NetworkAttachment, newMAC func() (string, error)) ([]contracts.NetworkAttachment, string, error) {
	if !guestNetworkRequested(networks) {
		return networks, "", nil
	}
	settings, macs, err := checkGuestNetworks(networks)
	if err != nil {
		return nil, "", err
	}
	used := map[string]bool{}
	for _, mac := range macs {
		if mac != "" {
			used[mac] = true
		}
	}

	out := make([]contracts.NetworkAttachment, len(networks))
	copy(out, networks)
	ifaces := make([]nocloudnet.Interface, 0, len(out))
	for i := range out {
		mac := macs[i]
		if mac == "" {
			if mac, err = drawUnusedMAC(newMAC, used); err != nil {
				return nil, "", fmt.Errorf("choose the MAC address of network %d: %w", i, err)
			}
		}
		out[i].MacAddress = mac
		s := settings[i]
		ifaces = append(ifaces, nocloudnet.Interface{
			Name:    fmt.Sprintf("%s%d", guestNICNamePrefix, i),
			MAC:     mac,
			DHCP4:   s.DHCP,
			DHCP6:   s.DHCP,
			Address: s.Address,
			Gateway: s.Gateway,
			DNS:     s.DNS,
		})
	}
	doc, err := nocloudnet.Render(renderedNetworkConfigHeader, ifaces)
	if err != nil {
		return nil, "", err
	}
	return out, string(doc), nil
}

// drawUnusedMAC draws MACs from newMAC until one is not in used (bounded by
// maxMACAttempts), records it in used and returns it.
func drawUnusedMAC(newMAC func() (string, error), used map[string]bool) (string, error) {
	for attempt := 0; attempt < maxMACAttempts; attempt++ {
		raw, err := newMAC()
		if err != nil {
			return "", err
		}
		mac, ok := normaliseGuestMAC(raw)
		if !ok {
			return "", fmt.Errorf("drew an unusable MAC address")
		}
		if !used[mac] {
			used[mac] = true
			return mac, nil
		}
	}
	return "", fmt.Errorf("no unused MAC address after %d draws", maxMACAttempts)
}

// normaliseGuestMAC returns mac lower-case and colon-separated (as libvirt
// writes it and the network-config matches it) and whether it is a 48-bit
// unicast address other than all zeros.
func normaliseGuestMAC(mac string) (string, bool) {
	hw, err := net.ParseMAC(mac)
	if err != nil || len(hw) != 6 || hw[0]&1 != 0 {
		return "", false
	}
	s := hw.String()
	if s == "00:00:00:00:00:00" {
		return "", false
	}
	return s, true
}

// cloneNetworkConfig is the network-config a clone's seed carries, given its
// source seed's (src) and the clone's domain XML (its new MACs). A
// network-config Create rendered (renderedNetworkConfigHeader) holds the
// source's static addresses matched by the source's MACs: on the clone it
// would claim the source's addresses, or configure no NIC at all. It is
// replaced by DHCP (dhcp4 and dhcp6) on every interface of the clone, matched by the clone's
// MACs (or dropped when the clone's XML shows none, leaving cloud-init's DHCP
// fallback). Any other network-config (a source made outside VirtRigaud) is
// kept as it is. replaced reports a replacement.
func cloneNetworkConfig(src, cloneXML string) (out string, replaced bool, err error) {
	if !strings.HasPrefix(src, renderedNetworkConfigHeader) {
		return src, false, nil
	}
	var ifaces []nocloudnet.Interface
	for _, m := range reMACAddressValue.FindAllStringSubmatch(cloneXML, -1) {
		mac, ok := normaliseGuestMAC(m[1] + m[2])
		if !ok {
			continue
		}
		ifaces = append(ifaces, nocloudnet.Interface{
			Name: fmt.Sprintf("%s%d", guestNICNamePrefix, len(ifaces)), MAC: mac, DHCP4: true, DHCP6: true,
		})
	}
	doc, err := nocloudnet.Render(renderedNetworkConfigHeader, ifaces)
	if err != nil {
		return "", false, err
	}
	return string(doc), true, nil
}
