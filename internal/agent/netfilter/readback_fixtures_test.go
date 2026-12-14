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

package netfilter_test

// The read-back against listings printed by real nft (a lab run of the
// development build):
//
//   - testdata/nft-1.0.9-active.json and nft-1.0.9-deny.json: "nft -j list
//     table" from nft 1.0.9 (Ubuntu 24.04, package 1.0.9-1ubuntu0.2), an
//     active Strict filter and a deny-all one (the table renamed vrtg; the
//     lab listed a separate probe table). The base chain has no "dev".
//   - testdata/nft-1.1.7-table.json: "nft -j list table netdev vrtg" from
//     nft 1.1.7, two active Strict filters; the base chains have "dev".
//   - testdata/nft-1.1.7-table.txt: "nft list table netdev vrtg" (text,
//     without handles) from nft 1.1.7.
//
// testdata/nft-1.0.9-active.txt and nft-1.0.9-deny.txt are the matching
// text listings with handles ("nft -a list table netdev vrtg"), written in
// nft's text format (the hook line as the 1.1.7 listing prints it; the lab
// recorded that 1.0.9's text listing prints device "<tap>" too) with the
// handles of the JSON listings: they were not captured from a host.

import (
	"bytes"
	"encoding/json"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/agent/netfilter"
)

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

const labDev = "vraaaaaaaaaaaaa"

var labMAC = net.HardwareAddr{0x02, 0x2e, 0xea, 0x4d, 0x4d, 0x44}

// TestReadBackNft109: nft 1.0.9's JSON listing names no device; the device
// comes from the text listing, tied to it by the table's and chain's
// handles. The JSON listing alone never makes the filter intact.
func TestReadBackNft109(t *testing.T) {
	for _, c := range []struct {
		name string
		want netfilter.Spec
	}{
		{"active", netfilter.Spec{Device: labDev, Mode: netfilter.ModeStrict, Active: true, MAC: labMAC,
			IPv4: []netip.Addr{netip.MustParseAddr("10.77.0.21")}}},
		{"deny", netfilter.Spec{Device: labDev, Mode: netfilter.ModeStrict, MAC: labMAC}},
	} {
		t.Run(c.name, func(t *testing.T) {
			js := fixture(t, "nft-1.0.9-"+c.name+".json")
			txt := fixture(t, "nft-1.0.9-"+c.name+".txt")
			if need, err := netfilter.NeedsText(js); err != nil || !need {
				t.Fatalf("NeedsText = %v, %v; want true", need, err)
			}
			in, orphans, err := netfilter.ReadBackWithText(js, txt)
			if err != nil {
				t.Fatal(err)
			}
			got := in[labDev]
			if !got.Intact || !got.Spec.Equal(c.want) || len(orphans) != 0 || got.Digest == "" {
				t.Fatalf("read back %+v (orphans %v), want intact %+v", got, orphans, c.want)
			}
			// The JSON listing alone does not establish the device.
			in, _, err = netfilter.ReadBack(js)
			if err != nil {
				t.Fatal(err)
			}
			if in[labDev].Intact || !strings.Contains(in[labDev].Detail, "device") {
				t.Errorf("without the text listing: %+v", in[labDev])
			}
			// Every disagreement between the listings, or a text listing
			// of another shape, leaves the filter not intact.
			s := string(txt)
			hook := `device "` + labDev + `"`
			for name, bad := range map[string]string{
				"another device":        strings.Replace(s, hook, `device "vrbbbbbbbbbbbbb"`, 1),
				"two devices":           strings.Replace(s, hook, `devices = { "`+labDev+`", "vrbbbbbbbbbbbbb" }`, 1),
				"no device":             strings.Replace(s, " "+hook, "", 1),
				"another chain handle":  strings.Replace(s, "chain a_"+labDev+" { # handle 10", "chain a_"+labDev+" { # handle 11", 1),
				"another table handle":  strings.Replace(s, "table netdev vrtg { # handle 4", "table netdev vrtg { # handle 5", 1),
				"another table":         strings.Replace(s, "table netdev vrtg {", "table netdev other {", 1),
				"no handles":            strings.ReplaceAll(strings.ReplaceAll(s, " # handle 10", ""), " # handle 4", ""),
				"chain missing":         strings.Replace(s, "chain a_"+labDev+" {", "chain a_vrbbbbbbbbbbbbb {", 1),
				"chain listed twice":    s + "\tchain a_" + labDev + " { # handle 10\n\t\ttype filter hook ingress device \"" + labDev + "\" priority -500; policy drop;\n\t}\n",
				"hook line unreadable":  strings.Replace(s, hook+" priority", hook+" prio", 1),
				"empty":                 "",
				"garbage":               "Error: syntax error\n",
				"table listed twice":    s + "table netdev vrtg { # handle 4\n}\n",
				"device not a TAP name": strings.Replace(s, hook, `device "eth0"`, 1),
			} {
				in, _, err := netfilter.ReadBackWithText(js, []byte(bad))
				if err != nil {
					t.Fatalf("%s: %v", name, err)
				}
				if in[labDev].Intact {
					t.Errorf("%s: read back intact", name)
				}
			}
		})
	}
}

// TestReadBackNft109Tampered: a rule of the real 1.0.9 listing changed (the
// final drop made accept) is not intact even with a text listing that
// establishes the device.
func TestReadBackNft109Tampered(t *testing.T) {
	js := fixture(t, "nft-1.0.9-active.json")
	bad := bytes.Replace(js, []byte(`"comment": "other-ethertypes", "expr": [{"counter": {"packets": 0, "bytes": 0}}, {"drop": null}]`),
		[]byte(`"comment": "other-ethertypes", "expr": [{"counter": {"packets": 0, "bytes": 0}}, {"accept": null}]`), 1)
	if bytes.Equal(bad, js) {
		t.Fatal("the fixture changed shape")
	}
	in, _, err := netfilter.ReadBackWithText(bad, fixture(t, "nft-1.0.9-active.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if in[labDev].Intact {
		t.Errorf("a final accept read back intact: %+v", in[labDev])
	}
}

// TestReadBackNft117: nft 1.1.7's JSON listing names each base chain's
// device; the text listing is not needed. A "dev" changed is another
// device; a "dev" removed needs the text listing, and its absence (or a
// text listing without handles, as plain "nft list" prints it) leaves the
// filter not intact.
func TestReadBackNft117(t *testing.T) {
	js := fixture(t, "nft-1.1.7-table.json")
	if need, err := netfilter.NeedsText(js); err != nil || need {
		t.Fatalf("NeedsText = %v, %v; want false", need, err)
	}
	in, orphans, err := netfilter.ReadBack(js)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]netfilter.Spec{
		"vrsytg277h7llfi": {Device: "vrsytg277h7llfi", Mode: netfilter.ModeStrict, Active: true,
			MAC: net.HardwareAddr{0x02, 0xae, 0x7d, 0x27, 0xea, 0xa3}, IPv4: []netip.Addr{netip.MustParseAddr("10.77.0.32")}},
		"vrbinlsmjnpxqhe": {Device: "vrbinlsmjnpxqhe", Mode: netfilter.ModeStrict, Active: true,
			MAC: net.HardwareAddr{0x02, 0x7c, 0x38, 0x5e, 0xd0, 0xc1}, IPv4: []netip.Addr{netip.MustParseAddr("10.77.0.31")}},
	}
	if len(in) != len(want) || len(orphans) != 0 {
		t.Fatalf("read back %v (orphans %v)", in, orphans)
	}
	for d, w := range want {
		if !in[d].Intact || !in[d].Spec.Equal(w) {
			t.Errorf("%s: read back %+v, want intact %+v", d, in[d], w)
		}
	}

	// The device changed in the JSON listing.
	moved := bytes.Replace(js, []byte(`"dev": "vrsytg277h7llfi"`), []byte(`"dev": "vrbinlsmjnpxqhe"`), 1)
	if in, _, _ := netfilter.ReadBack(moved); in["vrsytg277h7llfi"].Intact {
		t.Error("a base chain on another device read back intact")
	}
	// The device left out (as 1.0.9 prints it): not intact without a text
	// listing, nor with the real text listing, which has no handles.
	var d map[string][]map[string]map[string]any
	if err := json.Unmarshal(js, &d); err != nil {
		t.Fatal(err)
	}
	for _, o := range d["nftables"] {
		if c := o["chain"]; c != nil {
			delete(c, "dev")
		}
	}
	nodev, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	if need, _ := netfilter.NeedsText(nodev); !need {
		t.Error("a listing without dev does not need the text listing")
	}
	for name, txt := range map[string][]byte{"none": nil, "plain nft list (no handles)": fixture(t, "nft-1.1.7-table.txt")} {
		in, _, err := netfilter.ReadBackWithText(nodev, txt)
		if err != nil {
			t.Fatal(err)
		}
		for dv := range want {
			if in[dv].Intact {
				t.Errorf("%s: %s read back intact without its device", name, dv)
			}
		}
	}
}
