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
