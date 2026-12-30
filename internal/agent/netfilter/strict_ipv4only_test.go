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

import (
	"encoding/json"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/agent/netfilter"
	"github.com/projectbeskar/virtrigaud/internal/agent/netfilter/nfttest"
)

// strictV4 is an active Strict filter with an IPv4 address and no IPv6 one.
func strictV4() netfilter.Spec {
	return netfilter.Spec{Device: dev, Mode: netfilter.ModeStrict, Active: true, MAC: mac,
		IPv4: []netip.Addr{netip.MustParseAddr("10.20.0.10")}}
}

// baseRules are the "add rule" lines of script's base chain, in order.
func baseRules(script string) []string {
	var out []string
	for _, l := range strings.Split(script, "\n") {
		if strings.HasPrefix(l, "add rule netdev vrtg a_"+dev+" ") {
			out = append(out, l)
		}
	}
	return out
}

// TestRenderStrictWithoutIPv6: a Strict NIC with no IPv6 address sends no
// IPv6 at all. Its base chain has no rule that accepts IPv6 (link-local,
// duplicate address detection, multicast listener reports) and none that
// names the IPv6 allow-set: every IPv6 frame that the earlier drops leave
// reaches the final IPv6 drop, which comes before the catch-all. A Strict
// NIC with an IPv6 address keeps the link-local and DAD rules.
func TestRenderStrictWithoutIPv6(t *testing.T) {
	s, err := netfilter.Apply(strictV4())
	if err != nil {
		t.Fatal(err)
	}
	rs := baseRules(s)
	for _, no := range []string{"fe80::11:22ff:fe33:4455", "ip6 saddr ::", "_v6 counter accept", "icmpv6 taddr",
		`comment "link-local-own"`, `comment "nd-fragment"`, `comment "dad-target-own"`, `comment "dad-mld"`, `comment "na-target-own"`, `comment "ip6"`, "ip6-any"} {
		for _, r := range rs {
			if strings.Contains(r, no) {
				t.Errorf("IPv4-only Strict renders %q: %s", no, r)
			}
		}
	}
	// Every accept is ARP or IPv4.
	for _, r := range rs {
		if strings.Contains(r, " accept ") && !strings.Contains(r, "meta protocol arp ") && !strings.Contains(r, "meta protocol ip ") {
			t.Errorf("IPv4-only Strict accepts something other than ARP or IPv4: %s", r)
		}
	}
	want := `add rule netdev vrtg a_` + dev + ` meta protocol ip6 counter drop comment "ip6-other"`
	i := slices.Index(rs, want)
	if i < 0 || i != len(rs)-2 || !strings.Contains(rs[len(rs)-1], `"other-ethertypes"`) {
		t.Fatalf("the IPv6 drop is not the rule before the catch-all:\n%s", strings.Join(rs, "\n"))
	}
	// With an IPv6 address the link-local and DAD rules are kept.
	full, err := netfilter.Apply(strict(true))
	if err != nil {
		t.Fatal(err)
	}
	for _, keep := range []string{`counter accept comment "link-local-own"`, `comment "dad-target-own"`, `comment "dad-mld"`, `comment "na-target-own"`} {
		if !strings.Contains(full, keep) {
			t.Errorf("dual-stack Strict lost %q", keep)
		}
	}
	// The check-mode probe still exercises the dual-stack rules.
	if p := netfilter.Probe(); !strings.Contains(p, `comment "link-local-own"`) || !strings.Contains(p, `comment "dad-target-own"`) || !strings.Contains(p, `comment "na-target-own"`) {
		t.Error("the probe no longer exercises the IPv6 rules of a dual-stack Strict filter")
	}
}

// TestReadBackStrictWithoutIPv6: the IPv4-only Strict filter reads back
// intact as itself on both nft versions, and the start check installs it.
func TestReadBackStrictWithoutIPv6(t *testing.T) {
	for _, v := range versions {
		f := nfttest.New()
		f.Version = v
		f.Devices[dev] = true
		apply(t, f, strictV4())
		in, orphans := readBack(t, f)
		if got := in[dev]; !got.Intact || !got.Spec.Equal(strictV4()) || len(orphans) != 0 {
			t.Errorf("%s: read back %+v (orphans %v)", v, got, orphans)
		}
	}
	found := false
	for _, s := range netfilter.ProbeSpecs() {
		found = found || (s.Mode == netfilter.ModeStrict && s.Active && len(s.IPv4) > 0 && len(s.IPv6) == 0)
	}
	if !found {
		t.Error("the start check does not install an IPv4-only Strict filter")
	}
}

// preIPv6DropTags are the rules a Strict filter with no IPv6 address had
// before it dropped all IPv6.
var preIPv6DropTags = []string{"na-target", "dad-mld", "link-local", "ip6"}

// upgraded is the JSON listing js as the current helper renders its
// IPv4-only Strict filters: the captured rules (as real nft printed them)
// with the IPv6 accepts that it no longer renders left out.
func upgraded(t *testing.T, js []byte) []byte {
	t.Helper()
	var d map[string][]map[string]any
	if err := json.Unmarshal(js, &d); err != nil {
		t.Fatal(err)
	}
	var keep []map[string]any
	removed := 0
	for _, o := range d["nftables"] {
		if r, ok := o["rule"].(map[string]any); ok {
			if c, _ := r["comment"].(string); slices.Contains(preIPv6DropTags, c) {
				removed++
				continue
			}
		}
		keep = append(keep, o)
	}
	if removed == 0 {
		t.Fatal("the capture has no rule to leave out")
	}
	d["nftables"] = keep
	out, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// TestReadBackPreUpgradeStrictIPv4: an IPv4-only Strict filter installed by
// a helper that still accepted link-local IPv6 (the real captures) reads
// back NOT intact, with its Spec rebuilt from its header and sets: the
// upgraded helper installs the current filter on it again at its start (or
// sets its TAP down), so a running VM is never left with the old rules.
func TestReadBackPreUpgradeStrictIPv4(t *testing.T) {
	for _, c := range []struct{ js, txt string }{
		{"nft-1.0.9-active.json", "nft-1.0.9-active.txt"},
		{"nft-1.0.9-deny.json", "nft-1.0.9-deny.txt"},
		{"nft-1.1.7-table.json", ""},
	} {
		var txt []byte
		if c.txt != "" {
			txt = fixture(t, c.txt)
		}
		in, _, err := netfilter.ReadBackWithText(fixture(t, c.js), txt)
		if err != nil {
			t.Fatal(err)
		}
		active := 0
		for d, i := range in {
			if !i.Spec.Active {
				continue
			}
			active++
			if i.Intact || !strings.Contains(i.Detail, "rules are not the ones") || len(i.Spec.IPv4) == 0 || len(i.Spec.IPv6) != 0 ||
				i.Spec.Mode != netfilter.ModeStrict {
				t.Errorf("%s %s: read back %+v, want not intact with its IPv4-only Strict Spec", c.js, d, i)
			}
		}
		if active == 0 {
			t.Fatalf("%s: no active filter", c.js)
		}
	}
}
