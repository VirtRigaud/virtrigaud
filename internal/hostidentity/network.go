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
	"regexp"
	"slices"

	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// NetworkVersion is the highest version of HostNetwork this build
// implements: what a manager sends as GetHostInfoRequest.network_version and
// the highest an agent answers.
const NetworkVersion uint32 = 1

// NetworkAgentAPIVersion is the agent API version from which an agent
// reports the state of its physical networks in every answer to a request
// that asks for it (with no physical networks when it runs no VM
// networking).
const NetworkAgentAPIVersion uint32 = 8

// MultiNICAgentAPIVersion is the agent API version from which an agent
// realises a VM with more than one NIC (up to ten, on one or several of its
// physical networks). An older agent refuses every Create that asks for a
// second NIC, so a VM with several NICs is placed only on a host whose
// verified answer comes from an agent of this version or later.
const MultiNICAgentAPIVersion uint32 = 10

// MaxPhysnets bounds the physical networks of one HostNetwork.
const MaxPhysnets = 16

// MaxVLANRanges bounds the access VLAN ranges of one physical network.
const MaxVLANRanges = 256

// Physical network MTU and VLAN bounds.
const (
	// PhysnetMinMTU is the smallest MTU of a ready physical network.
	PhysnetMinMTU = 1280
	// PhysnetMaxMTU is the largest MTU of a physical network.
	PhysnetMaxMTU = 9216
	// PhysnetMaxVLAN is the largest access VLAN ID.
	PhysnetMaxVLAN = 4094
)

// The closed set of reasons a physical network is not ready, as a host
// answer carries them (PhysnetState.reason). A ready one carries none.
const (
	// PhysnetBridgeMissing: the physical network's bridge does not exist or
	// is not a Linux bridge.
	PhysnetBridgeMissing = "BRIDGE_MISSING"
	// PhysnetNotFiltering: the host's configuration allows access VLANs on
	// the bridge, but the bridge does not filter VLANs.
	PhysnetNotFiltering = "NOT_FILTERING"
	// PhysnetFiltering: the host's configuration allows no access VLAN on
	// the bridge, but the bridge filters VLANs (an untagged NIC would join
	// its default VLAN).
	PhysnetFiltering = "FILTERING"
	// PhysnetMTUMismatch: the bridge's MTU is not the configured one, or a
	// port of the bridge has a smaller one.
	PhysnetMTUMismatch = "MTU_MISMATCH"
	// PhysnetHelperUnavailable: the host helper that manages VM NICs is not
	// available.
	PhysnetHelperUnavailable = "HELPER_UNAVAILABLE"
	// PhysnetCheckerFailed: the agent could not check the physical network.
	PhysnetCheckerFailed = "CHECKER_FAILED"
)

// PhysnetReasons is the closed set of not-ready reasons, in contract order.
var PhysnetReasons = []string{
	PhysnetBridgeMissing, PhysnetNotFiltering, PhysnetFiltering, PhysnetMTUMismatch, PhysnetHelperUnavailable,
	PhysnetCheckerFailed,
}

// The closed set of network protections a host may report for a physical
// network (PhysnetState.capabilities), in contract order. A host reports one
// only when it enforces it on every NIC it attaches to the physical network.
const (
	// PhysnetCapAntiSpoofMAC: source MAC anti-spoofing.
	PhysnetCapAntiSpoofMAC = "antispoof-mac"
	// PhysnetCapAntiSpoofIPv4: IPv4 source address anti-spoofing.
	PhysnetCapAntiSpoofIPv4 = "antispoof-ipv4"
	// PhysnetCapAntiSpoofIPv6: IPv6 source address anti-spoofing.
	PhysnetCapAntiSpoofIPv6 = "antispoof-ipv6"
)

// PhysnetCapabilities is the closed set of capabilities, in contract order.
var PhysnetCapabilities = []string{PhysnetCapAntiSpoofMAC, PhysnetCapAntiSpoofIPv4, PhysnetCapAntiSpoofIPv6}

// physnetNameRE is a physical network's configured name (the same rule as
// HostPool spec.networks[].physicalNetwork).
var physnetNameRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,30}[a-z0-9])?$`)

// VerifyNetwork checks the network state n of a HostAnswer from an agent of
// API version agentAPI against the network_version the manager sent
// (requested):
//   - none is allowed when it sent 0;
//   - a state echoes requested (requested_version) and names the content
//     version it used (version): at least 1, at most requested and at most
//     NetworkVersion;
//   - at most MaxPhysnets physical networks, each named once by a valid
//     name; a ready one carries no reason and an MTU between PhysnetMinMTU
//     and PhysnetMaxMTU, a not-ready one a reason of the closed set
//     PhysnetReasons; an untagged one has no access VLANs; access VLAN
//     ranges are within 1..PhysnetMaxVLAN, first <= last, ascending, neither
//     overlapping nor adjacent, at most MaxVLANRanges; capabilities are of
//     the closed set PhysnetCapabilities, each once, in contract order;
//   - when it sent at least 1, an agent of NetworkAgentAPIVersion or later
//     must have answered with one: its absence means the request lost its
//     network_version in transit (or a faulty agent), never "not reported".
//
// A nil n from an older agent is valid: the manager treats it as no report.
func VerifyNetwork(n *providerv1.HostNetwork, requested, agentAPI uint32) error {
	if n == nil {
		if requested != 0 && agentAPI >= NetworkAgentAPIVersion {
			return refuse("the request asked for the network state and an agent of API version %d answered without it "+
				"(the request was altered in transit, or the agent is faulty)", agentAPI)
		}
		return nil
	}
	switch {
	case requested == 0:
		return refuse("a network state in the answer to a request that asked for none")
	case n.GetRequestedVersion() != requested:
		return refuse("the network state echoes version %d, but the request sent %d", n.GetRequestedVersion(), requested)
	case n.GetVersion() == 0 || n.GetVersion() > requested || n.GetVersion() > NetworkVersion:
		return refuse("the network state uses version %d, not between 1 and the lower of the request's %d and %d",
			n.GetVersion(), requested, NetworkVersion)
	case len(n.GetPhysnets()) > MaxPhysnets:
		return refuse("the network state names %d physical networks, above %d", len(n.GetPhysnets()), MaxPhysnets)
	}
	seen := make(map[string]bool, len(n.GetPhysnets()))
	for i, p := range n.GetPhysnets() {
		if broken := physnetRule(p); broken != "" {
			return refuse("physical network %d: %s", i, broken)
		}
		if seen[p.GetName()] {
			return refuse("physical network %d: the name is repeated", i)
		}
		seen[p.GetName()] = true
	}
	return nil
}

// physnetRule returns the field rule of one physical network that p breaks,
// or "".
func physnetRule(p *providerv1.PhysnetState) string {
	switch {
	case !physnetNameRE.MatchString(p.GetName()):
		return "the name is malformed"
	case p.GetReady() && p.GetReason() != "":
		return "a ready physical network carries a reason"
	case !p.GetReady() && !slices.Contains(PhysnetReasons, p.GetReason()):
		return "the not-ready reason is not in the closed set"
	case p.GetReady() && (p.GetMtu() < PhysnetMinMTU || p.GetMtu() > PhysnetMaxMTU):
		return "a ready physical network's MTU is out of range"
	case p.GetMtu() > PhysnetMaxMTU:
		return "the MTU is out of range"
	case p.GetUntagged() && len(p.GetAccessVlans()) > 0:
		return "an untagged physical network names access VLANs"
	case len(p.GetAccessVlans()) > MaxVLANRanges:
		return "too many access VLAN ranges"
	}
	var prev uint32
	for _, r := range p.GetAccessVlans() {
		switch {
		case r.GetFirst() < 1 || r.GetLast() > PhysnetMaxVLAN || r.GetFirst() > r.GetLast():
			return "an access VLAN range is out of range or reversed"
		case prev != 0 && r.GetFirst() <= prev+1:
			return "the access VLAN ranges are not ascending, separate ranges"
		}
		prev = r.GetLast()
	}
	next := 0
	for _, c := range p.GetCapabilities() {
		i := slices.Index(PhysnetCapabilities, c)
		if i < next {
			return "a capability is unknown, repeated or out of order"
		}
		next = i + 1
	}
	return ""
}

// PhysnetAllowsVLAN reports whether a verified physical network state p
// allows vlan as an access VLAN.
func PhysnetAllowsVLAN(p *providerv1.PhysnetState, vlan uint32) bool {
	for _, r := range p.GetAccessVlans() {
		if vlan >= r.GetFirst() && vlan <= r.GetLast() {
			return true
		}
	}
	return false
}
