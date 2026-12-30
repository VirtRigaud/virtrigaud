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
	"net"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/agent/netfilter"
	"github.com/projectbeskar/virtrigaud/internal/agent/netfilter/nfttest"
)

// TestLinkLocal: the link-local address of a MAC is its modified EUI-64 one
// (the second is the example of RFC 4291, appendix A).
func TestLinkLocal(t *testing.T) {
	for m, want := range map[string]string{
		"02:11:22:33:44:55": "fe80::11:22ff:fe33:4455",
		"36:56:78:9a:bc:de": "fe80::3456:78ff:fe9a:bcde",
		"02:00:00:00:00:01": "fe80::ff:fe00:1",
	} {
		hw, err := net.ParseMAC(m)
		if err != nil {
			t.Fatal(err)
		}
		if got := netfilter.LinkLocal(hw); got != netip.MustParseAddr(want) {
			t.Errorf("LinkLocal(%s) = %s, want %s", m, got, want)
		}
	}
	if got := netfilter.LinkLocal(net.HardwareAddr{0x02, 0, 0}); got.IsValid() {
		t.Errorf("LinkLocal of a short MAC = %s", got)
	}
}

// TestRenderStrictLinkLocalBound: a Strict NIC with an IPv6 address uses one
// link-local address, the one its MAC gives. No rule but the two fragment
// drops names all of fe80::/10, and the drops of fragmented neighbour
// discovery and of a foreign advertisement or duplicate address detection
// target come before every IPv6 accept.
func TestRenderStrictLinkLocalBound(t *testing.T) {
	script, err := netfilter.Apply(strict(true))
	if err != nil {
		t.Fatal(err)
	}
	rs := baseRules(script)
	at := func(tag string) int {
		i := slices.IndexFunc(rs, func(r string) bool { return strings.HasSuffix(r, ` comment "`+tag+`"`) })
		if i < 0 {
			t.Fatalf("no rule %q:\n%s", tag, strings.Join(rs, "\n"))
		}
		return i
	}
	for _, r := range rs {
		if strings.Contains(r, "fe80::/10") && (!strings.Contains(r, "exthdr frag exists") || !strings.Contains(r, " counter drop ")) {
			t.Errorf("a rule names every link-local address: %s", r)
		}
	}
	firstAccept := min(at("dad-mld"), at("link-local-own"), at("ip6"))
	for _, tag := range []string{"nd-fragment", "na-target-own", "dad-target-own"} {
		if at(tag) > firstAccept {
			t.Errorf("%s comes after an IPv6 accept", tag)
		}
	}
	// Another MAC has another address.
	s := strict(true)
	s.MAC = net.HardwareAddr{0x02, 0x11, 0x22, 0x33, 0x44, 0x56}
	other, err := netfilter.Apply(s)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(other, "fe80::11:22ff:fe33:4455") || strings.Count(other, "fe80::11:22ff:fe33:4456") != 3 {
		t.Errorf("the link-local address does not follow the MAC:\n%s", other)
	}
}

// unboundLinkLocal turns the filter of dev that f holds into the one a
// helper that accepted any link-local address installed.
func unboundLinkLocal(t *testing.T, f *nfttest.Fake) {
	t.Helper()
	changed := 0
	f.Mutate(func(ts map[string]*nfttest.Table) {
		c := ts["netdev vrtg"].Chains["a_"+dev]
		var rs []nfttest.Rule
		for _, r := range c.Rules {
			switch r.Comment {
			case "nd-fragment", "dad-target-own":
				changed++
				continue
			case "na-target-own", "link-local-own":
				changed++
				r.Comment = strings.TrimSuffix(r.Comment, "-own")
				r.Text = strings.Replace(r.Text, "fe80::11:22ff:fe33:4455", "fe80::/10", 1)
			}
			rs = append(rs, r)
		}
		c.Rules = rs
	})
	if changed != 4 {
		t.Fatalf("changed %d rules, want 4", changed)
	}
}

// TestReadBackUnboundLinkLocal: a dual-stack Strict filter installed by a
// helper that accepted any link-local address reads back NOT intact, with
// its Spec rebuilt, so that the upgraded helper installs the current one.
func TestReadBackUnboundLinkLocal(t *testing.T) {
	for _, v := range versions {
		f := nfttest.New()
		f.Version = v
		f.Devices[dev] = true
		apply(t, f, strict(true))
		unboundLinkLocal(t, f)
		in, _ := readBack(t, f)
		if got := in[dev]; got.Intact || !strings.Contains(got.Detail, "rules are not the ones") || !got.Spec.Equal(strict(true)) {
			t.Errorf("%s: read back %+v, want not intact with its Spec", v, got)
		}
		apply(t, f, strict(true))
		if in, _ := readBack(t, f); !in[dev].Intact {
			t.Errorf("%s: not intact after it was installed again: %+v", v, in[dev])
		}
	}
}
