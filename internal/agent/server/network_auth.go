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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	"github.com/projectbeskar/virtrigaud/internal/netmac"
	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// The network authorisation a Create, power-on or reboot carries
// (NetworkAuthorization, inside the signed request) is checked before the
// operation is admitted: a request that asks for a protection or a segment
// this agent cannot realise exactly is refused definitely (GRANT_MISMATCH:
// the request does not fit this host), so it is never accepted and never run
// with a weaker setting, not even when it is resumed without its request
// bytes after a restart.
//
// This agent realises each NIC on the physical network the NIC's
// authorisation names (one of the host's; the NICs of one VM may be on
// different ones), on its untagged segment or on the access VLAN the
// authorisation names, with anti-spoofing mode NONE, or MAC_ONLY or
// STRICT on a physical network whose current network report carries the
// mode's capabilities (the net helper filters TAPs: antispoof-mac for
// MAC_ONLY, all three for STRICT).
// It refuses:
//   - a version other than 1, more than maxAuthorizedNICs NICs, an authorisation
//     of no NICs (which states the VM has no network) for a Create that asks
//     for networks, an unnamed
//     NIC, a name used twice;
//   - an access VLAN that the NIC's physical network does not report now
//     (ready, filtering VLANs, the VLAN listed: the agent's configuration
//     permits it and the net helper allows it; the executor checks again);
//   - an unspecified mode, and MAC_ONLY or STRICT on a physical network
//     that does not report it enforced now (the executor checks again,
//     against the then current report, before the NIC forwards);
//   - a MAC that is not exactly six bytes, unicast, locally administered and
//     non-zero (and not starting with 0xfe, the host side of the TAP), or used
//     by two NICs; claimed addresses that are not valid
//     unicast addresses with a sensible prefix, more than
//     maxAuthorizedAddresses of them, a duplicate, or addresses without a MAC
//     (an address is authorised only together with the MAC claimed with it);
//   - an MTU outside the catalogue bounds or a guest MTU above it.
//
// The physical network and the MTU are checked by the executor against the
// host's own configuration when it creates or starts the VM.

// Bounds of a network authorisation.
const (
	// networkAuthorizationVersion is the only version this agent reads.
	networkAuthorizationVersion = 1
	// maxAuthorizedNICs is the most NICs one authorisation may name.
	maxAuthorizedNICs = 10
	// minAuthorizedMTU and maxAuthorizedMTU bound a NIC's MTU.
	minAuthorizedMTU = 1280
	maxAuthorizedMTU = 9216
	// maxAuthorizedAddresses is the most claimed addresses one NIC may carry.
	maxAuthorizedAddresses = 16
	// macLen is the length of an Ethernet MAC in bytes.
	macLen = 6
)

// errNetworkNotRealisable is the cause of every refusal of a network
// authorisation.
var errNetworkNotRealisable = errors.New("the request's network authorisation cannot be realised exactly on this host")

// checkNetworkAuthorization checks the network authorisation of a decoded
// request of kind (none: nil) against physnets, the host's physical
// networks now. Only a Create, power-on or reboot may carry one.
//
// With require, a Create that asks for NICs and carries no authorisation is
// refused too (a request without one states nothing, so it is never taken
// for permission); one that asks for none is admitted as before.
func checkNetworkAuthorization(kind providerv1.OperationKind, req any, vmUID string, physnets []*providerv1.PhysnetState, require bool) error {
	r, ok := req.(interface {
		GetNetworkAuthorization() *providerv1.NetworkAuthorization
	})
	if !ok || r.GetNetworkAuthorization() == nil {
		if cr, isCreate := req.(*providerv1.CreateRequest); isCreate && require && !guard.Off(guard.AdmitRequireNetworkAuth) &&
			kind == providerv1.OperationKind_OPERATION_KIND_CREATE && !asksNoNICs(cr.GetNetworksJson()) {
			return refuseAuth("the Create asks for networks and carries no network authorisation, which this host requires")
		}
		return nil
	}
	switch kind {
	case providerv1.OperationKind_OPERATION_KIND_CREATE, providerv1.OperationKind_OPERATION_KIND_POWER_ON,
		providerv1.OperationKind_OPERATION_KIND_REBOOT:
	default:
		return fmt.Errorf("%w: a %s carries no network authorisation", errNetworkNotRealisable, kind)
	}
	a := r.GetNetworkAuthorization()
	if err := checkAuthorization(a, vmUID, physnets); err != nil {
		return err
	}
	// A present authorisation with no NICs states that this realisation has
	// none (an absent one states nothing). It is valid only against a Create
	// that asks for no network: the Create's own NIC list is in the same
	// signed request, so a Create that asks for NICs is never admitted
	// under it.
	if len(a.GetNics()) == 0 && kind == providerv1.OperationKind_OPERATION_KIND_CREATE && !guard.Off(guard.AdmitZeroNICsNoNetworks) {
		if cr, ok := req.(*providerv1.CreateRequest); !ok || !asksNoNICs(cr.GetNetworksJson()) {
			return refuseAuth("an authorisation of no NICs for a Create that asks for networks")
		}
	}
	return nil
}

// checkPowerNICsAuthorized refuses, when this agent requires network
// authorisations, a power-on or reboot that carries none while the host holds
// NICs of the VM's placement (the VMNetwork source reads them back). A
// request carries no NIC list, so admission asks the host; a source that is
// absent or cannot answer leaves the decision to the executor, which refuses
// it too (not performed, nothing changes).
func (s *Server) checkPowerNICsAuthorized(verified *grantverify.Verified, body *providerv1.GrantBody) error {
	if !s.opts.RequireNetworkAuthorization || s.opts.VMNetwork == nil || guard.Off(guard.AdmitRequireAuthPower) {
		return nil
	}
	if verified.Kind != providerv1.OperationKind_OPERATION_KIND_POWER_ON && verified.Kind != providerv1.OperationKind_OPERATION_KIND_REBOOT {
		return nil
	}
	pr, ok := verified.Request.(*providerv1.PowerRequest)
	if !ok || pr.GetNetworkAuthorization() != nil {
		return nil
	}
	nics, err := s.opts.VMNetwork.VMNetworkState(context.Background(), body.GetVmUid(), body.GetBindingId())
	if err != nil || len(nics) == 0 {
		return nil
	}
	return refuseAuth("the VM has %d NICs and the request carries no network authorisation, which this host requires", len(nics))
}

// refuseAuth is the refusal of a network authorisation for the reason in
// format.
func refuseAuth(format string, args ...any) error {
	return fmt.Errorf("%w: %s", errNetworkNotRealisable, fmt.Sprintf(format, args...))
}

// asksNoNICs reports whether a Create's networks_json asks for no NIC: empty,
// null or an empty JSON array. Anything else (including what does not
// decode) is taken to ask for NICs.
func asksNoNICs(networksJSON string) bool {
	raw := strings.TrimSpace(networksJSON)
	if raw == "" || raw == "null" {
		return true
	}
	var nets []json.RawMessage
	return json.Unmarshal([]byte(raw), &nets) == nil && len(nets) == 0
}

// antiSpoofCapabilities are the capabilities a physical network must report
// for each anti-spoofing mode.
var antiSpoofCapabilities = map[providerv1.AntiSpoofMode][]string{
	providerv1.AntiSpoofMode_ANTI_SPOOF_MODE_NONE:     nil,
	providerv1.AntiSpoofMode_ANTI_SPOOF_MODE_MAC_ONLY: {hostidentity.PhysnetCapAntiSpoofMAC},
	providerv1.AntiSpoofMode_ANTI_SPOOF_MODE_STRICT: {hostidentity.PhysnetCapAntiSpoofMAC, hostidentity.PhysnetCapAntiSpoofIPv4,
		hostidentity.PhysnetCapAntiSpoofIPv6},
}

// enforcedOn reports whether the physical network named physnet, among
// physnets, reports every capability mode needs (an unknown mode: never).
func enforcedOn(physnets []*providerv1.PhysnetState, physnet string, mode providerv1.AntiSpoofMode) bool {
	need, known := antiSpoofCapabilities[mode]
	if !known {
		return false
	}
	if len(need) == 0 {
		return true
	}
	for _, p := range physnets {
		if p.GetName() != physnet {
			continue
		}
		for _, c := range need {
			if !slices.Contains(p.GetCapabilities(), c) {
				return false
			}
		}
		return p.GetReady()
	}
	return false
}

// vlanReportedOn reports whether the physical network named physnet, among
// physnets, is ready, filters VLANs (not untagged) and lists vlan (1 to
// 4094) among its access VLANs: the agent reports a VLAN only when its
// configuration permits it on the physical network and the net helper
// allows it on the bridge.
func vlanReportedOn(physnets []*providerv1.PhysnetState, physnet string, vlan uint32) bool {
	if guard.Off(guard.AdmitAccessVLANReported) {
		return true
	}
	if vlan < 1 || vlan > hostidentity.PhysnetMaxVLAN {
		return false
	}
	for _, p := range physnets {
		if p.GetName() == physnet {
			return p.GetReady() && !p.GetUntagged() && hostidentity.PhysnetAllowsVLAN(p, vlan)
		}
	}
	return false
}

func checkAuthorization(a *providerv1.NetworkAuthorization, vmUID string, physnets []*providerv1.PhysnetState) error {
	bad := refuseAuth
	if a.GetVersion() != networkAuthorizationVersion {
		return bad("version %d is not supported", a.GetVersion())
	}
	// No NICs is a valid statement (the VM has no network); whether it fits
	// the request is checked by checkNetworkAuthorization.
	if n := len(a.GetNics()); n > maxAuthorizedNICs {
		return bad("%d NICs", n)
	}
	names := map[string]bool{}
	macs := map[[macLen]byte]bool{}
	for i, n := range a.GetNics() {
		addrErr := checkAuthorizedAddresses(n.GetAddresses())
		switch {
		case n.GetName() == "" || names[n.GetName()]:
			return bad("NIC %d has no name or a name used twice", i)
		case n.GetPhysicalNetwork() == "":
			return bad("NIC %d names no physical network", i)
		case n.GetAccessVlan() != 0 && !vlanReportedOn(physnets, n.GetPhysicalNetwork(), n.GetAccessVlan()):
			return bad("NIC %d asks for an access VLAN this host does not report on its physical network now", i)
		case !enforcedOn(physnets, n.GetPhysicalNetwork(), n.GetAntiSpoof()):
			return bad("NIC %d asks for anti-spoofing mode %s, which this host does not enforce on its physical network now", i, n.GetAntiSpoof())
		case !validClaimedMAC(n.GetMac()):
			return bad("NIC %d names a MAC that is not a unicast, locally administered, non-zero MAC", i)
		case !derivedOrTenantMAC(n.GetMac(), vmUID, i):
			return bad("NIC %d names a MAC in the derived range that is not one of this VM's derivations", i)
		case len(n.GetMac()) == macLen && macs[[macLen]byte(n.GetMac())]:
			return bad("NIC %d names a MAC another NIC names", i)
		case len(n.GetAddresses()) != 0 && len(n.GetMac()) == 0:
			return bad("NIC %d names claimed addresses without a claimed MAC", i)
		case addrErr != nil:
			return bad("NIC %d: %v", i, addrErr)
		case n.GetMtu() < minAuthorizedMTU || n.GetMtu() > maxAuthorizedMTU:
			return bad("NIC %d has MTU %d", i, n.GetMtu())
		case n.GetGuestMtu() < minAuthorizedMTU || n.GetGuestMtu() > n.GetMtu():
			return bad("NIC %d has guest MTU %d (entry MTU %d)", i, n.GetGuestMtu(), n.GetMtu())
		}
		names[n.GetName()] = true
		if len(n.GetMac()) == macLen {
			macs[[macLen]byte(n.GetMac())] = true
		}
	}
	return nil
}

// validClaimedMAC reports whether mac is acceptable as a claimed MAC: empty
// (the agent derives the MAC) or exactly six bytes, unicast, locally
// administered and not all zero.
func validClaimedMAC(mac []byte) bool {
	if len(mac) == 0 {
		return true
	}
	if len(mac) != macLen {
		return false
	}
	const multicastBit, localBit = 0x01, 0x02
	if mac[0]&multicastBit != 0 || mac[0]&localBit == 0 {
		return false
	}
	// A first octet of 0xfe is the host side of the NIC's TAP (netlife.HostMAC):
	// a guest MAC with it would equal its own TAP's.
	const hostSideOctet = 0xfe
	if mac[0] == hostSideOctet {
		return false
	}
	return !bytes.Equal(mac, make([]byte, macLen))
}

// derivedMACOctet is the first octet of every derived guest MAC (netmac).
const derivedMACOctet = 0x02

// derivedOrTenantMAC reports whether mac (valid, or empty) is either outside
// the derived range (a tenant MAC: its first octet is not derivedMACOctet)
// or one of the derivations of NIC i of the VM vmUID (netmac.Derive with
// alternates 0..netmac.MaxAlternate). Tenant and derived MACs are disjoint,
// so a tenant can never name another VM's derived MAC.
func derivedOrTenantMAC(mac []byte, vmUID string, i int) bool {
	if len(mac) == 0 || mac[0] != derivedMACOctet {
		return true
	}
	for alt := 0; alt <= netmac.MaxAlternate; alt++ {
		if bytes.Equal(mac, netmac.Derive(vmUID, "net"+strconv.Itoa(i), alt)) {
			return true
		}
	}
	return false
}

// checkAuthorizedAddresses checks the claimed addresses of one NIC. The error
// names an index, never the address.
func checkAuthorizedAddresses(addrs []*providerv1.AuthorizedAddress) error {
	if len(addrs) > maxAuthorizedAddresses {
		return fmt.Errorf("%d claimed addresses, at most %d", len(addrs), maxAuthorizedAddresses)
	}
	seen := map[netip.Addr]bool{}
	for j, a := range addrs {
		ip, ok := netip.AddrFromSlice(a.GetIp())
		if !ok || len(a.GetIp()) != net.IPv4len && len(a.GetIp()) != net.IPv6len {
			return fmt.Errorf("address %d is not a 4 or 16 byte IP", j)
		}
		// The manager's rule (netclaim.ParseIP): a global unicast address
		// (private ranges included), never the limited broadcast address.
		if ip.Is4In6() || !ip.IsGlobalUnicast() {
			return fmt.Errorf("address %d is not a valid unicast address", j)
		}
		// #nosec G115 -- BitLen is 32 or 128
		if maxLen := uint32(ip.BitLen()); a.GetPrefixLen() < 1 || a.GetPrefixLen() > maxLen {
			return fmt.Errorf("address %d has prefix length %d", j, a.GetPrefixLen())
		}
		if seen[ip] {
			return fmt.Errorf("address %d is claimed twice", j)
		}
		seen[ip] = true
	}
	return nil
}
