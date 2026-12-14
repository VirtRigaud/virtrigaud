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

package config

import (
	"bytes"
	"errors"
	"testing"
)

// TestConfigNetwork: the network section names between one and MaxBridges
// distinct bridges, none with the agent's TAP prefix; absent, the net role
// is unconfigured and the digest of a configuration without it is unchanged.
func TestConfigNetwork(t *testing.T) {
	base, err := Parse(sample(t))
	if err != nil {
		t.Fatal(err)
	}
	if base.Network != nil || base.Network.HasBridge("vrtgbr0") {
		t.Fatal("the sample configures no network")
	}
	withNet := func(bridges ...any) []byte {
		return edited(t, func(m map[string]any) { m["network"] = map[string]any{"bridges": bridges} })
	}
	c, err := Parse(withNet("vrtgbr0", "br-dev"))
	if err != nil {
		t.Fatal(err)
	}
	if !c.Network.HasBridge("vrtgbr0") || c.Network.HasBridge("eth0") {
		t.Errorf("HasBridge: %+v", c.Network)
	}
	if bytes.Equal(c.Digest(), base.Digest()) {
		t.Error("the network section is not in the digest")
	}
	for name, b := range map[string][]byte{
		"empty":     withNet(),
		"tap shape": withNet("vrabcdefghijklm"),
		"repeated":  withNet("br0", "br0"),
		"too long":  withNet("abcdefghijklmnop"),
		"slash":     withNet("br/0"),
		"uppercase": withNet("BR0"),
		"too many":  withNet("b1", "b2", "b3", "b4", "b5", "b6", "b7", "b8", "b9"),
	} {
		if _, err := Parse(b); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: Parse = %v", name, err)
		}
	}
	lab := edited(t, func(m map[string]any) { obj(m, "helperLabels")["net"] = "not a label" })
	if _, err := Parse(lab); !errors.Is(err, ErrInvalid) {
		t.Errorf("a malformed net label: %v", err)
	}
	if (HelperLabels{Net: "x"}).LabelFor("net") != "x" {
		t.Error("LabelFor(net)")
	}
}

// TestConfigNetworkAccessVLANs: network.accessVLANs names, per configured
// bridge, between one and MaxAccessVLANs distinct VLANs of 1 to 4094;
// AllowsVLAN answers only those.
func TestConfigNetworkAccessVLANs(t *testing.T) {
	withVLANs := func(vlans map[string]any) []byte {
		return edited(t, func(m map[string]any) {
			m["network"] = map[string]any{"bridges": []any{"vrtgbr0", "br-dev"}, "accessVLANs": vlans}
		})
	}
	c, err := Parse(withVLANs(map[string]any{"vrtgbr0": []any{120, 4094}}))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		bridge string
		vlan   uint16
		want   bool
	}{
		{"vrtgbr0", 120, true}, {"vrtgbr0", 4094, true}, {"vrtgbr0", 121, false}, {"vrtgbr0", 0, false},
		{"br-dev", 120, false}, {"eth0", 120, false},
	} {
		if got := c.Network.AllowsVLAN(tc.bridge, tc.vlan); got != tc.want {
			t.Errorf("AllowsVLAN(%s, %d) = %v", tc.bridge, tc.vlan, got)
		}
	}
	var none *Network
	if none.AllowsVLAN("vrtgbr0", 120) {
		t.Error("an absent network section allows a VLAN")
	}
	many := make([]any, MaxAccessVLANs+1)
	for i := range many {
		many[i] = i + 1
	}
	for name, b := range map[string][]byte{
		"unknown bridge": withVLANs(map[string]any{"eth0": []any{120}}),
		"empty":          withVLANs(map[string]any{"vrtgbr0": []any{}}),
		"zero":           withVLANs(map[string]any{"vrtgbr0": []any{0}}),
		"reserved":       withVLANs(map[string]any{"vrtgbr0": []any{4095}}),
		"repeated":       withVLANs(map[string]any{"vrtgbr0": []any{120, 120}}),
		"too many":       withVLANs(map[string]any{"vrtgbr0": many}),
	} {
		if _, err := Parse(b); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: Parse = %v", name, err)
		}
	}
}
