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
	"net/netip"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

func strictNIC() *providerv1.NICState {
	return &providerv1.NICState{Name: "eth0", Mac: []byte{2, 0, 0, 0, 0, 1}, Active: true,
		Enforced: providerv1.EnforcedAntiSpoof_ENFORCED_ANTI_SPOOF_STRICT,
		AuthorizedIps: [][]byte{netip.MustParseAddr("192.0.2.10").AsSlice(), netip.MustParseAddr("192.0.2.11").AsSlice(),
			netip.MustParseAddr("2001:db8::10").AsSlice()}}
}

func vmNetwork(nics ...*providerv1.NICState) *providerv1.VMNetworkState {
	return &providerv1.VMNetworkState{RequestedVersion: 1, Version: 1, Nics: nics}
}

func TestVerifyVMNetwork(t *testing.T) {
	if err := hostidentity.VerifyVMNetwork(nil, 1); err != nil {
		t.Errorf("no state (no evidence): %v", err)
	}
	macOnly := &providerv1.NICState{Name: "eth1", Mac: []byte{2, 0, 0, 0, 0, 2}, Enforced: providerv1.EnforcedAntiSpoof_ENFORCED_ANTI_SPOOF_MAC_ONLY}
	for name, n := range map[string]*providerv1.VMNetworkState{
		"strict":          vmNetwork(strictNIC()),
		"no NIC":          vmNetwork(),
		"strict, MACOnly": vmNetwork(strictNIC(), macOnly),
		"access VLAN 4094": func() *providerv1.VMNetworkState {
			n := vmNetwork(strictNIC())
			n.Nics[0].AccessVlan = 4094
			return n
		}(),
	} {
		if err := hostidentity.VerifyVMNetwork(n, 1); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	edit := func(f func(n *providerv1.VMNetworkState)) *providerv1.VMNetworkState {
		n := vmNetwork(strictNIC())
		f(n)
		return n
	}
	for name, n := range map[string]*providerv1.VMNetworkState{
		"echo":         edit(func(n *providerv1.VMNetworkState) { n.RequestedVersion = 2 }),
		"version 0":    edit(func(n *providerv1.VMNetworkState) { n.Version = 0 }),
		"version 2":    edit(func(n *providerv1.VMNetworkState) { n.Version, n.RequestedVersion = 2, 2 }),
		"no name":      edit(func(n *providerv1.VMNetworkState) { n.Nics[0].Name = "" }),
		"name twice":   edit(func(n *providerv1.VMNetworkState) { n.Nics = append(n.Nics, proto.CloneOf(n.Nics[0])) }),
		"short MAC":    edit(func(n *providerv1.VMNetworkState) { n.Nics[0].Mac = n.Nics[0].Mac[:5] }),
		"VLAN 4095":    edit(func(n *providerv1.VMNetworkState) { n.Nics[0].AccessVlan = 4095 }),
		"unspecified":  edit(func(n *providerv1.VMNetworkState) { n.Nics[0].Enforced = 0 }),
		"unknown enum": edit(func(n *providerv1.VMNetworkState) { n.Nics[0].Enforced = 9 }),
		"IPs without IPs": edit(func(n *providerv1.VMNetworkState) {
			n.Nics[0].Enforced = providerv1.EnforcedAntiSpoof_ENFORCED_ANTI_SPOOF_MAC_ONLY
		}),
		"IPs with none": edit(func(n *providerv1.VMNetworkState) {
			n.Nics[0].Enforced = providerv1.EnforcedAntiSpoof_ENFORCED_ANTI_SPOOF_NONE
		}),
		"3-byte IP": edit(func(n *providerv1.VMNetworkState) { n.Nics[0].AuthorizedIps[0] = []byte{1, 2, 3} }),
		"loopback":  edit(func(n *providerv1.VMNetworkState) { n.Nics[0].AuthorizedIps[0] = []byte{127, 0, 0, 1} }),
		"unsorted": edit(func(n *providerv1.VMNetworkState) {
			n.Nics[0].AuthorizedIps[0], n.Nics[0].AuthorizedIps[1] = n.Nics[0].AuthorizedIps[1], n.Nics[0].AuthorizedIps[0]
		}),
		"v6 before v4": edit(func(n *providerv1.VMNetworkState) {
			ips := n.Nics[0].AuthorizedIps
			n.Nics[0].AuthorizedIps = [][]byte{ips[2], ips[0]}
		}),
		"repeated": edit(func(n *providerv1.VMNetworkState) { n.Nics[0].AuthorizedIps[1] = n.Nics[0].AuthorizedIps[0] }),
		"eleven NICs": edit(func(n *providerv1.VMNetworkState) {
			for i := 0; i < 10; i++ {
				c := proto.CloneOf(n.Nics[0])
				c.Name = string(rune('a' + i))
				n.Nics = append(n.Nics, c)
			}
		}),
	} {
		if err := hostidentity.VerifyVMNetwork(n, 1); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if err := hostidentity.VerifyVMNetwork(vmNetwork(), 0); err == nil {
		t.Error("a state the request did not ask for was accepted")
	}
}
