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

package hostidentity_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// readyPhysnet is a ready physical network filtering VLANs 100-120 and 200.
func readyPhysnet(name string) *providerv1.PhysnetState {
	return &providerv1.PhysnetState{Name: name, Ready: true, Mtu: 9000,
		AccessVlans: []*providerv1.VLANRange{{First: 100, Last: 120}, {First: 200, Last: 200}}}
}

func hostNetwork(physnets ...*providerv1.PhysnetState) *providerv1.HostNetwork {
	return &providerv1.HostNetwork{RequestedVersion: hostidentity.NetworkVersion, Version: hostidentity.NetworkVersion, Physnets: physnets}
}

// networkAnswer is a host answer of a current agent carrying n, and an
// expectation that asked for the network state.
func (f *answerFixture) networkAnswer(n *providerv1.HostNetwork) (*providerv1.HostAnswer, hostidentity.AnswerExpectation) {
	exp := f.exp(hostidentity.BodyTypeHostAnswer)
	exp.NetworkVersion = hostidentity.NetworkVersion
	return &providerv1.HostAnswer{Context: f.ctx(), AgentApiVersion: hostidentity.NetworkAgentAPIVersion, GrantVersions: []uint32{1},
		Mode: providerv1.AgentMode_AGENT_MODE_IDENTITY, Network: n}, exp
}

func TestVerifyAnswer_Network(t *testing.T) {
	f := newAnswerFixture(t)
	untagged := &providerv1.PhysnetState{Name: "lab", Ready: true, Mtu: 1500, Untagged: true,
		Capabilities: []string{hostidentity.PhysnetCapAntiSpoofMAC, hostidentity.PhysnetCapAntiSpoofIPv6}}
	down := &providerv1.PhysnetState{Name: "storage", Reason: hostidentity.PhysnetMTUMismatch}
	for _, n := range []*providerv1.HostNetwork{
		hostNetwork(),
		hostNetwork(readyPhysnet("datacenter")),
		hostNetwork(readyPhysnet("datacenter"), untagged, down),
	} {
		ha, exp := f.networkAnswer(n)
		v, err := hostidentity.VerifyAnswer(f.sign(t, ha), exp)
		if err != nil {
			t.Fatalf("%v: %v", n, err)
		}
		if !proto.Equal(v.Host.GetNetwork(), n) {
			t.Errorf("verified network = %v, want %v", v.Host.GetNetwork(), n)
		}
	}
	// An older agent answers without the field: verified, no network state.
	ha, exp := f.networkAnswer(nil)
	ha.AgentApiVersion = hostidentity.NetworkAgentAPIVersion - 1
	v, err := hostidentity.VerifyAnswer(f.sign(t, ha), exp)
	if err != nil || v.Host.GetNetwork() != nil {
		t.Fatalf("an answer of an older agent without a network state: %v, %v", v.Host.GetNetwork(), err)
	}
	// Every reason of the closed set is accepted on a not-ready physical
	// network.
	for _, r := range hostidentity.PhysnetReasons {
		ha, exp := f.networkAnswer(hostNetwork(&providerv1.PhysnetState{Name: "p", Reason: r}))
		if _, err := hostidentity.VerifyAnswer(f.sign(t, ha), exp); err != nil {
			t.Errorf("reason %s: %v", r, err)
		}
	}
}

func TestVerifyAnswer_NetworkRules(t *testing.T) {
	f := newAnswerFixture(t)
	edit := func(e func(*providerv1.PhysnetState)) *providerv1.HostNetwork {
		p := readyPhysnet("datacenter")
		e(p)
		return hostNetwork(p)
	}
	tooMany := hostNetwork()
	for i := 0; i <= hostidentity.MaxPhysnets; i++ {
		tooMany.Physnets = append(tooMany.Physnets, readyPhysnet(fmt.Sprintf("p%d", i)))
	}
	for name, tc := range map[string]struct {
		n    *providerv1.HostNetwork
		sent uint32
		want string
	}{
		"not asked for":                {hostNetwork(readyPhysnet("a")), 0, "asked for none"},
		"version above":                {nil, hostidentity.NetworkVersion + 1, "above"},
		"echo 0":                       {&providerv1.HostNetwork{Version: 1}, 1, "echoes version 0"},
		"version 0":                    {&providerv1.HostNetwork{RequestedVersion: 1}, 1, "uses version 0"},
		"version above the request":    {&providerv1.HostNetwork{RequestedVersion: 1, Version: 2}, 1, "uses version 2"},
		"missing from a current agent": {nil, 1, "answered without it"},
		"too many physnets":            {tooMany, 1, "above 16"},
		"repeated name":                {hostNetwork(readyPhysnet("a"), readyPhysnet("a")), 1, "repeated"},
		"name is a bridge path":        {edit(func(p *providerv1.PhysnetState) { p.Name = "/sys/class/net/br0" }), 1, "malformed"},
		"upper-case name":              {edit(func(p *providerv1.PhysnetState) { p.Name = "DC" }), 1, "malformed"},
		"ready with reason": {edit(func(p *providerv1.PhysnetState) { p.Reason = hostidentity.PhysnetMTUMismatch }), 1,
			"carries a reason"},
		"not ready, open reason": {edit(func(p *providerv1.PhysnetState) { p.Ready, p.Reason = false, "br0 missing" }), 1,
			"closed set"},
		"not ready, no reason": {edit(func(p *providerv1.PhysnetState) { p.Ready = false }), 1, "closed set"},
		"ready, MTU 0":         {edit(func(p *providerv1.PhysnetState) { p.Mtu = 0 }), 1, "MTU is out of range"},
		"MTU above":            {edit(func(p *providerv1.PhysnetState) { p.Mtu = 9217 }), 1, "MTU is out of range"},
		"untagged with VLANs":  {edit(func(p *providerv1.PhysnetState) { p.Untagged = true }), 1, "untagged"},
		"VLAN 0":               {edit(func(p *providerv1.PhysnetState) { p.AccessVlans[0].First = 0 }), 1, "out of range or reversed"},
		"VLAN 4095":            {edit(func(p *providerv1.PhysnetState) { p.AccessVlans[1].Last = 4095 }), 1, "out of range or reversed"},
		"reversed range":       {edit(func(p *providerv1.PhysnetState) { p.AccessVlans[0].Last = 99 }), 1, "out of range or reversed"},
		"overlapping ranges": {edit(func(p *providerv1.PhysnetState) { p.AccessVlans[1].First, p.AccessVlans[1].Last = 110, 130 }), 1,
			"ascending"},
		"adjacent ranges": {edit(func(p *providerv1.PhysnetState) { p.AccessVlans[1].First, p.AccessVlans[1].Last = 121, 121 }), 1,
			"ascending"},
		"descending ranges": {edit(func(p *providerv1.PhysnetState) { p.AccessVlans[1].First, p.AccessVlans[1].Last = 5, 5 }), 1,
			"ascending"},
		"unknown capability": {edit(func(p *providerv1.PhysnetState) { p.Capabilities = []string{"isolation"} }), 1, "capability"},
		"repeated capability": {edit(func(p *providerv1.PhysnetState) {
			p.Capabilities = []string{hostidentity.PhysnetCapAntiSpoofMAC, hostidentity.PhysnetCapAntiSpoofMAC}
		}), 1, "capability"},
		"capabilities out of order": {edit(func(p *providerv1.PhysnetState) {
			p.Capabilities = []string{hostidentity.PhysnetCapAntiSpoofIPv4, hostidentity.PhysnetCapAntiSpoofMAC}
		}), 1, "capability"},
	} {
		t.Run(name, func(t *testing.T) {
			ha, exp := f.networkAnswer(tc.n)
			exp.NetworkVersion = tc.sent
			_, err := hostidentity.VerifyAnswer(f.sign(t, ha), exp)
			if !errors.Is(err, hostidentity.ErrAnswer) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("VerifyAnswer = %v, want a refusal containing %q", err, tc.want)
			}
		})
	}
}

// TestVerifyAnswer_NetworkSigned: the network state is part of the signed
// body; altering, adding or stripping it after signing fails verification.
func TestVerifyAnswer_NetworkSigned(t *testing.T) {
	f := newAnswerFixture(t)
	ha, exp := f.networkAnswer(hostNetwork(readyPhysnet("datacenter")))
	blob := f.sign(t, ha)
	if _, err := hostidentity.VerifyAnswer(blob, exp); err != nil {
		t.Fatal(err)
	}
	for name, e := range map[string]func(*providerv1.HostAnswer){
		"VLAN widened": func(a *providerv1.HostAnswer) { a.Network.Physnets[0].AccessVlans[0].Last = 4000 },
		"capability added": func(a *providerv1.HostAnswer) {
			a.Network.Physnets[0].Capabilities = []string{hostidentity.PhysnetCapAntiSpoofMAC}
		},
		"stripped": func(a *providerv1.HostAnswer) { a.Network = nil },
	} {
		t.Run(name, func(t *testing.T) {
			altered := proto.CloneOf(ha)
			e(altered)
			body, err := proto.MarshalOptions{Deterministic: true}.Marshal(altered)
			if err != nil {
				t.Fatal(err)
			}
			b := proto.CloneOf(blob)
			b.Body = body
			if _, err := hostidentity.VerifyAnswer(b, exp); !errors.Is(err, hostidentity.ErrAnswer) {
				t.Fatalf("an altered network state verified: %v", err)
			}
		})
	}
}

func TestPhysnetAllowsVLAN(t *testing.T) {
	p := readyPhysnet("datacenter")
	for vlan, want := range map[uint32]bool{99: false, 100: true, 120: true, 121: false, 200: true, 201: false} {
		if got := hostidentity.PhysnetAllowsVLAN(p, vlan); got != want {
			t.Errorf("PhysnetAllowsVLAN(%d) = %v, want %v", vlan, got, want)
		}
	}
}
