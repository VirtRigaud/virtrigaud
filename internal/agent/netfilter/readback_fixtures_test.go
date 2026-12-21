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

// The read-back against listings captured from real nft on lab hosts (the
// development build's helper made every object). Each capture is
// normalised only in its TAP names, MACs and addresses; handles, object
// order and nft's formatting are as printed, and each JSON/text pair was
// listed together, so their handles agree.
//
//   - testdata/nft-1.0.9-active.json and .txt: captured from nftables
//     1.0.9-1ubuntu0.2 (Ubuntu 24.04), "nft -j list table netdev vrtg" and
//     "nft -a list table netdev vrtg", two TAPs with active Strict filters.
//     The JSON base chains have no "dev"; the text lists every set, then
//     every chain.
//   - testdata/nft-1.0.9-deny.json and .txt: the same, after one TAP was
//     narrowed to deny-all (the other still active).
//   - testdata/nft-1.1.7-table.json: "nft -j list table netdev vrtg" from
//     nft 1.1.7 (built from source), two active Strict filters; the base
//     chains have "dev".
//   - testdata/nft-1.1.7-table.txt: "nft list table netdev vrtg" (text,
//     without handles) from nft 1.1.7.
//
// Every capture holds IPv4-only Strict filters made by a helper that still
// accepted link-local IPv6 on them. The tests below read the captures as
// the current helper renders those filters (upgraded: the IPv6 accepts it
// no longer renders left out, every other rule as nft printed it); the
// captures as they are read back not intact
// (TestReadBackPreUpgradeStrictIPv4).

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

// The two TAPs of the nft 1.0.9 captures.
const (
	tapA = "vraaaaaaaaaaaaa"
	tapB = "vrbbbbbbbbbbbbb"
)

var (
	macA = net.HardwareAddr{0x02, 0, 0, 0, 0x0a, 0x01}
	macB = net.HardwareAddr{0x02, 0, 0, 0, 0x0b, 0x01}
)

func activeB() netfilter.Spec {
	return netfilter.Spec{Device: tapB, Mode: netfilter.ModeStrict, Active: true, MAC: macB,
		IPv4: []netip.Addr{netip.MustParseAddr("192.0.2.22")}}
}

// nft109Captures are the 1.0.9 captures and the filters each holds.
func nft109Captures() map[string]map[string]netfilter.Spec {
	return map[string]map[string]netfilter.Spec{
		"active": {
			tapA: {Device: tapA, Mode: netfilter.ModeStrict, Active: true, MAC: macA,
				IPv4: []netip.Addr{netip.MustParseAddr("192.0.2.21")}},
			tapB: activeB(),
		},
		"deny": {
			tapA: {Device: tapA, Mode: netfilter.ModeStrict, MAC: macA},
			tapB: activeB(),
		},
	}
}

// TestReadBackNft109: nft 1.0.9's JSON listing names no device; the device
// of each TAP's base chain comes from the text listing, tied to it by the
// table's and chain's handles, and every TAP of the real captures reads back
// intact as the filter it holds. The JSON listing alone never makes a filter
// intact.
func TestReadBackNft109(t *testing.T) {
	for name, want := range nft109Captures() {
		t.Run(name, func(t *testing.T) {
			js := upgraded(t, fixture(t, "nft-1.0.9-"+name+".json"))
			txt := fixture(t, "nft-1.0.9-"+name+".txt")
			if need, err := netfilter.NeedsText(js); err != nil || !need {
				t.Fatalf("NeedsText = %v, %v; want true", need, err)
			}
			in, orphans, err := netfilter.ReadBackWithText(js, txt)
			if err != nil {
				t.Fatal(err)
			}
			if len(in) != len(want) || len(orphans) != 0 {
				t.Fatalf("read back %v (orphans %v)", in, orphans)
			}
			for d, w := range want {
				if got := in[d]; !got.Intact || !got.Spec.Equal(w) || got.Digest == "" {
					t.Errorf("%s: read back %+v, want intact %+v", d, got, w)
				}
			}
			// The JSON listing alone does not establish the devices.
			in, _, err = netfilter.ReadBack(js)
			if err != nil {
				t.Fatal(err)
			}
			for d := range want {
				if in[d].Intact || !strings.Contains(in[d].Detail, "device") {
					t.Errorf("%s without the text listing: %+v", d, in[d])
				}
			}
		})
	}
}

// TestReadBackNft109TextDisagrees: every disagreement between the real
// listings, or a text listing of another shape, leaves the filter it
// concerns not intact (one TAP's chain: that TAP only; the table: every
// TAP).
func TestReadBackNft109TextDisagrees(t *testing.T) {
	js := upgraded(t, fixture(t, "nft-1.0.9-active.json"))
	s := string(fixture(t, "nft-1.0.9-active.txt"))
	hookA := `device "` + tapA + `"`
	headA := "chain a_" + tapA + " { # handle 166"
	if !strings.Contains(s, hookA) || !strings.Contains(s, headA) || !strings.Contains(s, "table netdev vrtg { # handle 2\n") {
		t.Fatal("the capture changed shape")
	}
	both := []string{tapA, tapB}
	for name, c := range map[string]struct {
		text   string
		broken []string
	}{
		"another device":         {strings.Replace(s, hookA, `device "vrzzzzzzzzzzzzz"`, 1), []string{tapA}},
		"the other TAP's device": {strings.Replace(s, hookA, `device "`+tapB+`"`, 1), []string{tapA}},
		"two devices":            {strings.Replace(s, hookA, `devices = { "`+tapA+`", "vrzzzzzzzzzzzzz" }`, 1), []string{tapA}},
		"no device":              {strings.Replace(s, " "+hookA, "", 1), []string{tapA}},
		"device not a TAP name":  {strings.Replace(s, hookA, `device "eth0"`, 1), []string{tapA}},
		"another chain handle":   {strings.Replace(s, headA, "chain a_"+tapA+" { # handle 167", 1), []string{tapA}},
		"chain missing":          {strings.Replace(s, headA, "chain a_vrzzzzzzzzzzzzz { # handle 166", 1), []string{tapA}},
		"hook line unreadable":   {strings.Replace(s, hookA+" priority", hookA+" prio", 1), []string{tapA}},
		"chain listed twice": {s + "\tchain a_" + tapA + " { # handle 166\n\t\ttype filter hook ingress " + hookA +
			" priority -500; policy drop;\n\t}\n", []string{tapA}},
		"another table handle": {strings.Replace(s, "table netdev vrtg { # handle 2\n", "table netdev vrtg { # handle 3\n", 1), both},
		"another table":        {strings.Replace(s, "table netdev vrtg {", "table netdev other {", 1), both},
		"table listed twice":   {s + "table netdev vrtg { # handle 2\n}\n", both},
		"no handles":           {strings.ReplaceAll(s, " # handle ", " # h "), both},
		"empty":                {"", both},
		"garbage":              {"Error: syntax error\n", both},
		// Two listings of different moments: the other capture's text
		// (another table handle, other chain handles).
		"another capture's text": {string(fixture(t, "nft-1.0.9-deny.txt")), both},
	} {
		in, _, err := netfilter.ReadBackWithText(js, []byte(c.text))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for _, d := range both {
			broken := false
			for _, b := range c.broken {
				broken = broken || b == d
			}
			if in[d].Intact == broken {
				t.Errorf("%s: %s intact = %v", name, d, in[d].Intact)
			}
		}
	}
}

// TestReadBackNft109Tampered: a rule of the real 1.0.9 listing changed (a
// TAP's final drop made accept) is not intact even with the text listing
// that establishes the device.
func TestReadBackNft109Tampered(t *testing.T) {
	js := fixture(t, "nft-1.0.9-active.json")
	old := []byte(`"comment": "other-ethertypes", "expr": [{"counter": {"packets": 0, "bytes": 0}}, {"drop": null}]`)
	bad := bytes.Replace(js, old, []byte(`"comment": "other-ethertypes", "expr": [{"counter": {"packets": 0, "bytes": 0}}, {"accept": null}]`), 1)
	if bytes.Equal(bad, js) {
		t.Fatal("the capture changed shape")
	}
	in, _, err := netfilter.ReadBackWithText(upgraded(t, bad), fixture(t, "nft-1.0.9-active.txt"))
	if err != nil {
		t.Fatal(err)
	}
	intact := 0
	for _, i := range in {
		if i.Intact {
			intact++
		}
	}
	if len(in) != 2 || intact != 1 {
		t.Errorf("a final accept: %d of %d read back intact, want 1 of 2", intact, len(in))
	}
}

// TestReadBackNft117: nft 1.1.7's JSON listing names each base chain's
// device; the text listing is not needed. A "dev" changed is another
// device; a "dev" removed needs the text listing, and its absence (or a
// text listing without handles, as plain "nft list" prints it) leaves the
// filter not intact.
func TestReadBackNft117(t *testing.T) {
	js := upgraded(t, fixture(t, "nft-1.1.7-table.json"))
	if need, err := netfilter.NeedsText(js); err != nil || need {
		t.Fatalf("NeedsText = %v, %v; want false", need, err)
	}
	if v, v109 := netfilter.Version(js), netfilter.Version(fixture(t, "nft-1.0.9-active.json")); v != "1.1.7" || v109 != "1.0.9" {
		t.Errorf("Version = %q, %q", v, v109)
	}
	if v := netfilter.Version([]byte(`{"nftables":[{"metainfo":{"version":"1.0.9\nx"}}]}`)); v != "" {
		t.Errorf("a malformed version: %q", v)
	}
	in, orphans, err := netfilter.ReadBack(js)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]netfilter.Spec{
		"vrccccccccccccc": {Device: "vrccccccccccccc", Mode: netfilter.ModeStrict, Active: true,
			MAC: net.HardwareAddr{0x02, 0, 0, 0, 0x0c, 0x01}, IPv4: []netip.Addr{netip.MustParseAddr("192.0.2.32")}},
		"vrddddddddddddd": {Device: "vrddddddddddddd", Mode: netfilter.ModeStrict, Active: true,
			MAC: net.HardwareAddr{0x02, 0, 0, 0, 0x0d, 0x01}, IPv4: []netip.Addr{netip.MustParseAddr("192.0.2.31")}},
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
	// (upgraded re-encodes the listing without spaces.)
	moved := bytes.Replace(js, []byte(`"dev":"vrccccccccccccc"`), []byte(`"dev":"vrddddddddddddd"`), 1)
	if bytes.Equal(moved, js) {
		t.Fatal("the capture changed shape")
	}
	if in, _, _ := netfilter.ReadBack(moved); in["vrccccccccccccc"].Intact {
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
