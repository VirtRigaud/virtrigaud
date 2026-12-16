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

package hostidentity

import (
	"net"
	"net/netip"

	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// VMNetworkVersion is the highest version of VMNetworkState this build
// implements: what a manager sends as DescribeRequest.network_version and
// the highest an agent answers.
const VMNetworkVersion uint32 = 1

// VMNetworkAgentAPIVersion is the agent API version from which an agent
// knows DescribeRequest.network_version and answers it with the state of
// the VM's NICs. A manager sends it only to such an agent.
const VMNetworkAgentAPIVersion uint32 = 9

// Bounds of a VMNetworkState.
const (
	// MaxNICStates bounds the NICs of one VMNetworkState.
	MaxNICStates = 10
	// MaxNICAuthorizedIPs bounds the authorised addresses of one NIC (16
	// of each family).
	MaxNICAuthorizedIPs = 32
	// maxNICNameLen bounds a NIC's name (a Kubernetes name).
	maxNICNameLen = 63
)

// VerifyVMNetwork checks the NIC state n of a VMAnswer against the
// network_version the manager sent (requested):
//   - none is allowed when it sent 0, and is no evidence of anything when
//     it sent one (the manager treats a missing state as unknown);
//   - a state echoes requested and names a content version between 1 and
//     the lower of requested and VMNetworkVersion;
//   - at most MaxNICStates NICs, each named once, with a 6-byte MAC, an
//     access VLAN of at most 4094 (0: none) and an enforcement of the
//     closed set NONE, MAC_ONLY, STRICT;
//   - authorised addresses only for STRICT: at most MaxNICAuthorizedIPs,
//     each 4 or 16 bytes, unicast, IPv4 first and each family strictly
//     ascending.
func VerifyVMNetwork(n *providerv1.VMNetworkState, requested uint32) error {
	if n == nil {
		return nil
	}
	switch {
	case requested == 0:
		return refuse("a VM network state in the answer to a request that asked for none")
	case n.GetRequestedVersion() != requested:
		return refuse("the VM network state echoes version %d, but the request sent %d", n.GetRequestedVersion(), requested)
	case n.GetVersion() == 0 || n.GetVersion() > requested || n.GetVersion() > VMNetworkVersion:
		return refuse("the VM network state uses version %d, not between 1 and the lower of the request's %d and %d",
			n.GetVersion(), requested, VMNetworkVersion)
	case len(n.GetNics()) > MaxNICStates:
		return refuse("the VM network state names %d NICs, above %d", len(n.GetNics()), MaxNICStates)
	}
	seen := make(map[string]bool, len(n.GetNics()))
	for i, c := range n.GetNics() {
		switch {
		case c.GetName() == "" || len(c.GetName()) > maxNICNameLen || seen[c.GetName()]:
			return refuse("VM network state NIC %d has no name, a name too long or a name used twice", i)
		case len(c.GetMac()) != len(net.HardwareAddr{0, 0, 0, 0, 0, 0}):
			return refuse("VM network state NIC %d has no 6-byte MAC", i)
		case c.GetAccessVlan() > PhysnetMaxVLAN && !mutationOff(guardVMNetworkVLANRange):
			return refuse("VM network state NIC %d names access VLAN %d, above %d", i, c.GetAccessVlan(), PhysnetMaxVLAN)
		}
		seen[c.GetName()] = true
		switch c.GetEnforced() {
		case providerv1.EnforcedAntiSpoof_ENFORCED_ANTI_SPOOF_NONE, providerv1.EnforcedAntiSpoof_ENFORCED_ANTI_SPOOF_MAC_ONLY:
			if len(c.GetAuthorizedIps()) != 0 {
				return refuse("VM network state NIC %d names authorised addresses without strict enforcement", i)
			}
		case providerv1.EnforcedAntiSpoof_ENFORCED_ANTI_SPOOF_STRICT:
			if err := checkAuthorizedIPs(c.GetAuthorizedIps()); err != nil {
				return refuse("VM network state NIC %d: %v", i, err)
			}
		default:
			return refuse("VM network state NIC %d has enforcement %d, outside the closed set", i, c.GetEnforced())
		}
	}
	return nil
}

// checkAuthorizedIPs checks a NIC's authorised addresses.
func checkAuthorizedIPs(ips [][]byte) error {
	if len(ips) > MaxNICAuthorizedIPs {
		return refuse("%d authorised addresses, above %d", len(ips), MaxNICAuthorizedIPs)
	}
	var prev netip.Addr
	for j, raw := range ips {
		a, ok := netip.AddrFromSlice(raw)
		if !ok || (len(raw) != net.IPv4len && len(raw) != net.IPv6len) {
			return refuse("authorised address %d is not 4 or 16 bytes", j)
		}
		if len(raw) == net.IPv4len {
			a = a.Unmap()
		}
		if a.Is4In6() || !a.IsGlobalUnicast() {
			return refuse("authorised address %d is not a unicast address", j)
		}
		if j > 0 && (prev.Is4() == a.Is4() && prev.Compare(a) >= 0 || !prev.Is4() && a.Is4()) {
			return refuse("authorised address %d is not in order (IPv4 first, each family ascending, no repeat)", j)
		}
		prev = a
	}
	return nil
}

// AuthorizedIP reads an authorised address of a verified NIC state.
func AuthorizedIP(raw []byte) (netip.Addr, bool) {
	a, ok := netip.AddrFromSlice(raw)
	if !ok {
		return netip.Addr{}, false
	}
	if len(raw) == net.IPv4len {
		a = a.Unmap()
	}
	return a, true
}
