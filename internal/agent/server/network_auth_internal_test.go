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
	"errors"
	"testing"

	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

func noneNIC(name string) *providerv1.NICAuthorization {
	return &providerv1.NICAuthorization{Name: name, CatalogEntry: "lab", PhysicalNetwork: "lab", Mtu: 1500, GuestMtu: 1500,
		AntiSpoof: providerv1.AntiSpoofMode_ANTI_SPOOF_MODE_NONE}
}

func authOf(nics ...*providerv1.NICAuthorization) *providerv1.NetworkAuthorization {
	return &providerv1.NetworkAuthorization{Version: 1, Nics: nics}
}

func TestCheckAuthorization(t *testing.T) {
	edit := func(f func(n *providerv1.NICAuthorization)) *providerv1.NetworkAuthorization {
		n := noneNIC("eth0")
		f(n)
		return authOf(n)
	}
	if err := checkAuthorization(authOf(noneNIC("eth0"))); err != nil {
		t.Fatalf("untagged NONE: %v", err)
	}
	eleven := authOf()
	for i := 0; i < 11; i++ {
		eleven.Nics = append(eleven.Nics, noneNIC(string(rune('a'+i))))
	}
	for name, a := range map[string]*providerv1.NetworkAuthorization{
		"version 0":      {Nics: []*providerv1.NICAuthorization{noneNIC("eth0")}},
		"version 2":      {Version: 2, Nics: []*providerv1.NICAuthorization{noneNIC("eth0")}},
		"no NIC":         authOf(),
		"eleven NICs":    eleven,
		"duplicate name": authOf(noneNIC("eth0"), noneNIC("eth0")),
		"no name":        edit(func(n *providerv1.NICAuthorization) { n.Name = "" }),
		"no physnet":     edit(func(n *providerv1.NICAuthorization) { n.PhysicalNetwork = "" }),
		"access VLAN":    edit(func(n *providerv1.NICAuthorization) { n.AccessVlan = 120 }),
		"MAC_ONLY":       edit(func(n *providerv1.NICAuthorization) { n.AntiSpoof = providerv1.AntiSpoofMode_ANTI_SPOOF_MODE_MAC_ONLY }),
		"STRICT":         edit(func(n *providerv1.NICAuthorization) { n.AntiSpoof = providerv1.AntiSpoofMode_ANTI_SPOOF_MODE_STRICT }),
		"unspecified mode": edit(func(n *providerv1.NICAuthorization) {
			n.AntiSpoof = providerv1.AntiSpoofMode_ANTI_SPOOF_MODE_UNSPECIFIED
		}),
		"MAC": edit(func(n *providerv1.NICAuthorization) { n.Mac = []byte{2, 0, 0, 0, 0, 1} }),
		"addresses": edit(func(n *providerv1.NICAuthorization) {
			n.Addresses = []*providerv1.AuthorizedAddress{{Ip: []byte{192, 0, 2, 10}, PrefixLen: 24}}
		}),
		"MTU too small":       edit(func(n *providerv1.NICAuthorization) { n.Mtu = 1000 }),
		"MTU too large":       edit(func(n *providerv1.NICAuthorization) { n.Mtu = 9300 }),
		"guest MTU above MTU": edit(func(n *providerv1.NICAuthorization) { n.GuestMtu = 9000 }),
		"guest MTU too small": edit(func(n *providerv1.NICAuthorization) { n.GuestMtu = 576 }),
	} {
		if err := checkAuthorization(a); !errors.Is(err, errNetworkNotRealisable) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
