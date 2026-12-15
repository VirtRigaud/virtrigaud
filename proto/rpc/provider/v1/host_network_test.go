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

package providerv1

import (
	"bytes"
	"testing"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// These tests pin the host network wire shape: HostNetwork, PhysnetState and
// VLANRange, carried in HostAnswer.network, asked for by
// GetHostInfoRequest.network_version.

const (
	hostNetworkMessageName  = "provider.v1.HostNetwork"
	physnetStateMessageName = "provider.v1.PhysnetState"
	vlanRangeMessageName    = "provider.v1.VLANRange"
)

func fullVLANRange() *VLANRange { return &VLANRange{First: 100, Last: 120} }

func fullPhysnetState() *PhysnetState {
	return &PhysnetState{Name: "datacenter", Ready: true, Reason: "MTU_MISMATCH", Mtu: 9000, Untagged: true,
		AccessVlans: []*VLANRange{fullVLANRange()}, Capabilities: []string{"antispoof-mac"}}
}

func fullHostNetwork() *HostNetwork {
	return &HostNetwork{RequestedVersion: 1, Version: 1, Physnets: []*PhysnetState{fullPhysnetState()}}
}

func TestHostNetwork_RoundTrip(t *testing.T) {
	for _, m := range []proto.Message{fullHostNetwork(), fullPhysnetState(), fullVLANRange()} {
		assertEveryFieldSet(t, m)
		if got := roundTrip(t, m); !proto.Equal(got, m) {
			t.Errorf("round trip = %v, want %v", got, m)
		}
	}
	if got := roundTrip(t, &GetHostInfoRequest{HostId: "h"}).GetNetworkVersion(); got != 0 {
		t.Errorf("unset network_version = %d, want 0", got)
	}
	if got := roundTrip(t, &GetHostInfoRequest{HostId: "h", AnswerNonce: fill(0x01, 16), NetworkVersion: 1}).GetNetworkVersion(); got != 1 {
		t.Errorf("network_version = %d, want 1", got)
	}
	if (&HostAnswer{}).GetNetwork() != nil {
		t.Error("an unset network state is not nil")
	}
	// An empty physical network list (an agent that runs no VM networking)
	// still round-trips as a present message.
	if got := roundTrip(t, &HostAnswer{Network: &HostNetwork{RequestedVersion: 1, Version: 1}}).GetNetwork(); got == nil {
		t.Error("a network state without physical networks decoded as absent")
	}
}

func TestHostNetwork_FieldNumbersPinned(t *testing.T) {
	checkFields(t, (&HostNetwork{}).ProtoReflect().Descriptor(), []fieldSpec{
		{"requested_version", 1, protoreflect.Uint32Kind, "", false},
		{"version", 2, protoreflect.Uint32Kind, "", false},
		{"physnets", 3, protoreflect.MessageKind, physnetStateMessageName, true},
	}, true)
	checkFields(t, (&PhysnetState{}).ProtoReflect().Descriptor(), []fieldSpec{
		{"name", 1, protoreflect.StringKind, "", false},
		{"ready", 2, protoreflect.BoolKind, "", false},
		{"reason", 3, protoreflect.StringKind, "", false},
		{"mtu", 4, protoreflect.Uint32Kind, "", false},
		{"untagged", 5, protoreflect.BoolKind, "", false},
		{"access_vlans", 6, protoreflect.MessageKind, vlanRangeMessageName, true},
		{"capabilities", 7, protoreflect.StringKind, "", true},
	}, true)
	checkFields(t, (&VLANRange{}).ProtoReflect().Descriptor(), []fieldSpec{
		{"first", 1, protoreflect.Uint32Kind, "", false},
		{"last", 2, protoreflect.Uint32Kind, "", false},
	}, true)
	if got := string((&HostNetwork{}).ProtoReflect().Descriptor().FullName()); got != hostNetworkMessageName {
		t.Errorf("HostNetwork full name = %q", got)
	}
}

// TestVMNetworkState_FieldNumbersPinned pins the VM network state a VMAnswer
// carries: VMNetworkState and its per-NIC NICState, access_vlan (6) included.
func TestVMNetworkState_FieldNumbersPinned(t *testing.T) {
	checkFields(t, (&VMNetworkState{}).ProtoReflect().Descriptor(), []fieldSpec{
		{"requested_version", 1, protoreflect.Uint32Kind, "", false},
		{"version", 2, protoreflect.Uint32Kind, "", false},
		{"nics", 3, protoreflect.MessageKind, "provider.v1.NICState", true},
	}, true)
	checkFields(t, (&NICState{}).ProtoReflect().Descriptor(), []fieldSpec{
		{"name", 1, protoreflect.StringKind, "", false},
		{"mac", 2, protoreflect.BytesKind, "", false},
		{"active", 3, protoreflect.BoolKind, "", false},
		{"enforced", 4, protoreflect.EnumKind, "provider.v1.EnforcedAntiSpoof", false},
		{"authorized_ips", 5, protoreflect.BytesKind, "", true},
		{"access_vlan", 6, protoreflect.Uint32Kind, "", false},
	}, true)
	full := &NICState{Name: "net0", Mac: fill(0x02, 6), Active: true, Enforced: EnforcedAntiSpoof_ENFORCED_ANTI_SPOOF_STRICT,
		AuthorizedIps: [][]byte{fill(0x0a, 4)}, AccessVlan: 120}
	assertEveryFieldSet(t, full)
	if got := roundTrip(t, full); !proto.Equal(got, full) {
		t.Errorf("round trip = %v, want %v", got, full)
	}
	// A state without a VLAN encodes exactly as one from an agent that
	// knows no access_vlan.
	det := proto.MarshalOptions{Deterministic: true}
	plain := proto.CloneOf(full)
	plain.AccessVlan = 0
	a, err := det.Marshal(plain)
	if err != nil {
		t.Fatal(err)
	}
	b, err := det.Marshal(full)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(a, b) || !bytes.HasPrefix(b, a) {
		t.Error("access_vlan does not extend the NIC state (field 6 encodes last)")
	}
}

// TestHostNetwork_InSignedBody: the network state is part of the HostAnswer
// body a host signs, and a body without it encodes exactly as before.
func TestHostNetwork_InSignedBody(t *testing.T) {
	det := proto.MarshalOptions{Deterministic: true}
	base := &HostAnswer{Context: fullAnswerContext(), AgentVersion: "v0.0.1", AgentApiVersion: 8, GrantVersions: []uint32{1},
		Mode: AgentMode_AGENT_MODE_IDENTITY, Storage: fullHostStorage()}
	plain, err := det.Marshal(base)
	if err != nil {
		t.Fatal(err)
	}
	with := proto.CloneOf(base)
	with.Network = fullHostNetwork()
	signed, err := det.Marshal(with)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(plain, signed) || !bytes.HasPrefix(signed, plain) {
		t.Error("the network state does not extend the signed body (field 15 encodes last)")
	}
}
