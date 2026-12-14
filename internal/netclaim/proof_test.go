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

package netclaim_test

import (
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/netclaim"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// TestNotAuthorised is proof P2's host part, case by case: an address is
// proven unused only when every active NIC enforces Strict without it.
func TestNotAuthorised(t *testing.T) {
	ip, _ := netclaim.IPKey("lab", 0, "192.0.2.10")
	ip6, _ := netclaim.IPKey("lab", 120, "2001:db8::10")
	mac, _ := netclaim.MACKey("lab", "02:00:00:00:00:01")
	strict := func(active bool, ips ...[]byte) *providerv1.NICState {
		return &providerv1.NICState{Name: "net0", Mac: []byte{2, 0, 0, 0, 0, 9}, Active: active,
			Enforced: providerv1.EnforcedAntiSpoof_ENFORCED_ANTI_SPOOF_STRICT, AuthorizedIps: ips}
	}
	state := func(nics ...*providerv1.NICState) *providerv1.VMNetworkState {
		return &providerv1.VMNetworkState{RequestedVersion: 1, Version: 1, Nics: nics}
	}
	v4other := []byte{192, 0, 2, 11}
	v4key := []byte{192, 0, 2, 10}
	for name, tc := range map[string]struct {
		st    *providerv1.VMNetworkState
		k     netclaim.Key
		proof bool
	}{
		"no statement":              {nil, ip, false},
		"no NIC":                    {state(), ip, true},
		"strict without it":         {state(strict(true, v4other)), ip, true},
		"strict with it":            {state(strict(true, v4other, v4key)), ip, false},
		"inactive with it":          {state(strict(false, v4key)), ip, true},
		"MACOnly active":            {state(&providerv1.NICState{Name: "net0", Mac: []byte{2, 0, 0, 0, 0, 9}, Active: true, Enforced: providerv1.EnforcedAntiSpoof_ENFORCED_ANTI_SPOOF_MAC_ONLY}), ip, false},
		"unenforced active":         {state(&providerv1.NICState{Name: "net0", Mac: []byte{2, 0, 0, 0, 0, 9}, Active: true, Enforced: providerv1.EnforcedAntiSpoof_ENFORCED_ANTI_SPOOF_NONE}), ip, false},
		"second NIC has it":         {state(strict(true, v4other), &providerv1.NICState{Name: "net1", Mac: []byte{2, 0, 0, 0, 0, 8}, Active: true, Enforced: providerv1.EnforcedAntiSpoof_ENFORCED_ANTI_SPOOF_STRICT, AuthorizedIps: [][]byte{v4key}}), ip, false},
		"v6 strict without it":      {state(strict(true, v4key)), ip6, true},
		"MAC: active NIC has it":    {state(&providerv1.NICState{Name: "net0", Mac: []byte{2, 0, 0, 0, 0, 1}, Active: true, Enforced: providerv1.EnforcedAntiSpoof_ENFORCED_ANTI_SPOOF_STRICT}), mac, false},
		"MAC: inactive NIC has it":  {state(&providerv1.NICState{Name: "net0", Mac: []byte{2, 0, 0, 0, 0, 1}, Enforced: providerv1.EnforcedAntiSpoof_ENFORCED_ANTI_SPOOF_STRICT}), mac, true},
		"MAC: unenforced other NIC": {state(&providerv1.NICState{Name: "net0", Mac: []byte{2, 0, 0, 0, 0, 9}, Active: true, Enforced: providerv1.EnforcedAntiSpoof_ENFORCED_ANTI_SPOOF_NONE}), mac, false},
		"MAC: enforced other NIC":   {state(&providerv1.NICState{Name: "net0", Mac: []byte{2, 0, 0, 0, 0, 9}, Active: true, Enforced: providerv1.EnforcedAntiSpoof_ENFORCED_ANTI_SPOOF_MAC_ONLY}), mac, true},
		"unknown key type":          {state(), netclaim.Key{Type: "X", Address: "1"}, false},
	} {
		if got := netclaim.NotAuthorised(tc.st, tc.k); got != tc.proof {
			t.Errorf("%s: proof %v, want %v", name, got, tc.proof)
		}
	}
}
