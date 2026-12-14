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

package netcatalog

import (
	"maps"
	"testing"

	"k8s.io/utils/ptr"

	infrav1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

func accessEntry(name string, vlan int32, mtu int32, mode string) infrav1beta1.PoolNetworkRef {
	e := infrav1beta1.PoolNetworkRef{Name: name, PhysicalNetwork: "datacenter",
		Segmentation: &infrav1beta1.NetworkSegmentation{Mode: infrav1beta1.NetworkSegmentationAccess, VLANID: ptr.To(vlan)},
		MTU:          ptr.To(mtu), AntiSpoof: mode}
	if mode == infrav1beta1.NetworkAntiSpoofStrict {
		e.IPv4 = &infrav1beta1.CatalogAddressPolicy{Prefixes: []string{"192.0.2.0/24"}}
	}
	return e
}

func untaggedEntry(name string, mtu int32) infrav1beta1.PoolNetworkRef {
	return infrav1beta1.PoolNetworkRef{Name: name, PhysicalNetwork: "lab",
		Segmentation: &infrav1beta1.NetworkSegmentation{Mode: infrav1beta1.NetworkSegmentationUntagged},
		MTU:          ptr.To(mtu), AntiSpoof: infrav1beta1.NetworkAntiSpoofNone}
}

func report(ps ...*providerv1.PhysnetState) *providerv1.HostNetwork {
	return &providerv1.HostNetwork{RequestedVersion: 1, Version: 1, Physnets: ps}
}

func TestReportedLabels(t *testing.T) {
	filtering := &providerv1.PhysnetState{Name: "datacenter", Ready: true, Mtu: 9000,
		AccessVlans: []*providerv1.VLANRange{{First: 100, Last: 130}}}
	withMAC := &providerv1.PhysnetState{Name: "datacenter", Ready: true, Mtu: 9000,
		AccessVlans:  []*providerv1.VLANRange{{First: 100, Last: 130}},
		Capabilities: []string{hostidentity.PhysnetCapAntiSpoofMAC}}
	withAll := &providerv1.PhysnetState{Name: "datacenter", Ready: true, Mtu: 9000,
		AccessVlans:  []*providerv1.VLANRange{{First: 100, Last: 130}},
		Capabilities: []string{hostidentity.PhysnetCapAntiSpoofMAC, hostidentity.PhysnetCapAntiSpoofIPv4}}
	untagged := &providerv1.PhysnetState{Name: "lab", Ready: true, Mtu: 1500, Untagged: true}
	down := &providerv1.PhysnetState{Name: "lab", Reason: hostidentity.PhysnetBridgeMissing}
	none := func(name string, vlan int32) infrav1beta1.PoolNetworkRef {
		return accessEntry(name, vlan, 9000, infrav1beta1.NetworkAntiSpoofNone)
	}
	invalid := accessEntry("broken", 120, 9000, infrav1beta1.NetworkAntiSpoofNone)
	invalid.IPv4 = &infrav1beta1.CatalogAddressPolicy{Prefixes: []string{"10.0.0.0/8", "10.1.0.0/16"}}

	for name, tc := range map[string]struct {
		nw   *providerv1.HostNetwork
		nets []infrav1beta1.PoolNetworkRef
		want map[string]string
	}{
		"no report":    {nil, []infrav1beta1.PoolNetworkRef{none("a", 120)}, nil},
		"empty report": {report(), []infrav1beta1.PoolNetworkRef{none("a", 120)}, nil},
		"physnet only, no catalogue": {report(withMAC), []infrav1beta1.PoolNetworkRef{{Name: "br0"}},
			map[string]string{"physnet.net.virtrigaud.io/datacenter": "true", "cap.net.virtrigaud.io/datacenter.antispoof-mac": "true"}},
		"not ready physnet": {report(down), []infrav1beta1.PoolNetworkRef{untaggedEntry("lab", 1500)}, nil},
		"access VLAN allowed, None": {report(filtering), []infrav1beta1.PoolNetworkRef{none("a", 120)},
			map[string]string{"physnet.net.virtrigaud.io/datacenter": "true", "entry.net.virtrigaud.io/a": "true"}},
		"access VLAN not allowed": {report(filtering), []infrav1beta1.PoolNetworkRef{none("a", 131)},
			map[string]string{"physnet.net.virtrigaud.io/datacenter": "true"}},
		"access entry on an untagged bridge": {report(&providerv1.PhysnetState{Name: "datacenter", Ready: true, Mtu: 9000, Untagged: true}),
			[]infrav1beta1.PoolNetworkRef{none("a", 120)}, map[string]string{"physnet.net.virtrigaud.io/datacenter": "true"}},
		"untagged entry": {report(untagged), []infrav1beta1.PoolNetworkRef{untaggedEntry("lab-net", 1500)},
			map[string]string{"physnet.net.virtrigaud.io/lab": "true", "entry.net.virtrigaud.io/lab-net": "true"}},
		"untagged entry on a filtering bridge": {report(&providerv1.PhysnetState{Name: "lab", Ready: true, Mtu: 1500}),
			[]infrav1beta1.PoolNetworkRef{untaggedEntry("lab-net", 1500)}, map[string]string{"physnet.net.virtrigaud.io/lab": "true"}},
		"MTU differs": {report(untagged), []infrav1beta1.PoolNetworkRef{untaggedEntry("lab-net", 9000)},
			map[string]string{"physnet.net.virtrigaud.io/lab": "true"}},
		"MACOnly without the capability": {report(filtering),
			[]infrav1beta1.PoolNetworkRef{accessEntry("a", 120, 9000, infrav1beta1.NetworkAntiSpoofMACOnly)},
			map[string]string{"physnet.net.virtrigaud.io/datacenter": "true"}},
		"MACOnly with the capability": {report(withMAC),
			[]infrav1beta1.PoolNetworkRef{accessEntry("a", 120, 9000, infrav1beta1.NetworkAntiSpoofMACOnly)},
			map[string]string{"physnet.net.virtrigaud.io/datacenter": "true", "cap.net.virtrigaud.io/datacenter.antispoof-mac": "true",
				"entry.net.virtrigaud.io/a": "true"}},
		"Strict without antispoof-ipv4": {report(withMAC),
			[]infrav1beta1.PoolNetworkRef{accessEntry("a", 120, 9000, infrav1beta1.NetworkAntiSpoofStrict)},
			map[string]string{"physnet.net.virtrigaud.io/datacenter": "true", "cap.net.virtrigaud.io/datacenter.antispoof-mac": "true"}},
		"Strict with every capability": {report(withAll),
			[]infrav1beta1.PoolNetworkRef{accessEntry("a", 120, 9000, infrav1beta1.NetworkAntiSpoofStrict)},
			map[string]string{"physnet.net.virtrigaud.io/datacenter": "true", "cap.net.virtrigaud.io/datacenter.antispoof-mac": "true",
				"cap.net.virtrigaud.io/datacenter.antispoof-ipv4": "true", "entry.net.virtrigaud.io/a": "true"}},
		"invalid entry never labelled": {report(filtering), []infrav1beta1.PoolNetworkRef{invalid},
			map[string]string{"physnet.net.virtrigaud.io/datacenter": "true"}},
		"entry on an unreported physnet": {report(untagged), []infrav1beta1.PoolNetworkRef{none("a", 120)},
			map[string]string{"physnet.net.virtrigaud.io/lab": "true"}},
	} {
		t.Run(name, func(t *testing.T) {
			if got := ReportedLabels(tc.nw, tc.nets); !maps.Equal(got, tc.want) {
				t.Fatalf("ReportedLabels = %v, want %v", got, tc.want)
			}
		})
	}
}
