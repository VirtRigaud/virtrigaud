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

package role

import pb "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/hostsuppb"

// The reasons of the net role's verbs.
const (
	// ReasonNetwork: the helper configuration names no bridge, so the net
	// role serves no TAP verb (NOT_YET).
	ReasonNetwork = "network"
	// ReasonBridge: the requested bridge is not one the configuration names,
	// or the host has no bridge of that name (UNSUPPORTED_HOST); or the
	// attachment's TAP is enslaved to another bridge (TARGET_MISMATCH), and
	// is never moved.
	ReasonBridge = "bridge"
	// ReasonStamp: the TAP exists and its stamp does not name the request's
	// VM, NIC and binding, or it is not a TAP of the agent's (TARGET_MISMATCH).
	// It is never modified.
	ReasonStamp = "stamp"
	// ReasonTapMissing: the TAP to open or set does not exist (LEAF_UNKNOWN).
	ReasonTapMissing = "tap_missing"
	// ReasonTapBusy: the TAP's one queue is held already, by a VMM or a
	// descriptor not yet passed to one (LEAF_BUSY).
	ReasonTapBusy = "tap_busy"
	// ReasonVLAN: the access VLAN is not one the configuration allows on the
	// bridge (OUT_OF_RANGE), or the bridge cannot enforce the request's VLAN
	// rule: a VLAN on a bridge that does not filter VLANs with 802.1Q, or
	// no VLAN on a bridge that filters them; or, at TAP_SET_STATE up, the
	// TAP's VLANs are not ones the helper would make (UNSUPPORTED_HOST).
	ReasonVLAN = "vlan"
	// ReasonMTU: the bridge's MTU is not the request's, or a port of the
	// bridge has a smaller one (UNSUPPORTED_HOST).
	ReasonMTU = "mtu"
	// ReasonFilter: the TAP's anti-spoofing filter cannot be enforced: the
	// helper has no working nft, or the filter could not be installed or
	// read back as asked (UNSUPPORTED_HOST; the TAP is left or set down);
	// or the request's filter does not fit the TAP (a filtered TAP set up
	// without its filter, a filter for an unfiltered TAP, another guest
	// MAC: TARGET_MISMATCH); or the filter is malformed (BAD_REQUEST).
	ReasonFilter = "filter"
)

// netReasons extends the closed reason sets with the net role's.
var netReasons = map[pb.Status][]string{
	pb.Status_NOT_YET:          {ReasonNetwork},
	pb.Status_BAD_REQUEST:      {ReasonFilter},
	pb.Status_UNSUPPORTED_HOST: {ReasonBridge, ReasonVLAN, ReasonMTU, ReasonFilter},
	pb.Status_OUT_OF_RANGE:     {ReasonVLAN},
	pb.Status_TARGET_MISMATCH:  {ReasonStamp, ReasonBridge, ReasonFilter},
	pb.Status_LEAF_UNKNOWN:     {ReasonTapMissing},
	pb.Status_LEAF_BUSY:        {ReasonTapBusy},
}

func init() {
	for s, rs := range netReasons {
		reasons[s] = append(reasons[s], rs...)
	}
}

// MaxTapResponseFDs is the number of descriptors a TAP_OPEN answer carries:
// one queue (multi-queue TAPs are not made yet).
const MaxTapResponseFDs = 1

// The bounds of TAP_LIST.
const (
	// MaxTapList is the most TAPs of the agent's shape the net role lists
	// (the host maximum): a host with more is refused with an overflow
	// answer, never a partial list. It bounds what the helper holds to
	// answer one page, and the agent's list.
	MaxTapList = 4096
	// MaxTapPage is the most TAPs one TAP_LIST page, or the unpaged answer,
	// holds (the response's list bound, wire.MaxResponseList).
	MaxTapPage = 256
	// TapListEpochLen is the length of a TAP_LIST epoch, a SHA-256.
	TapListEpochLen = 32
)
