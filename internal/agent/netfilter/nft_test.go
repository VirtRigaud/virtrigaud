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
	"errors"
	"net"
	"net/netip"
	"strings"
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/agent/netfilter"
	"github.com/projectbeskar/virtrigaud/internal/agent/netfilter/nfttest"
)

const dev = "vraaaaaaaaaaaaa"

var mac = net.HardwareAddr{0x02, 0x11, 0x22, 0x33, 0x44, 0x55}

func strict(active bool) netfilter.Spec {
	return netfilter.Spec{Device: dev, Mode: netfilter.ModeStrict, Active: active, MAC: mac,
		IPv4: []netip.Addr{netip.MustParseAddr("10.20.0.10")}, IPv6: []netip.Addr{netip.MustParseAddr("2001:db8:20::10")}}
}

func apply(t *testing.T, f *nfttest.Fake, s netfilter.Spec) {
	t.Helper()
	script, err := netfilter.Apply(s)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Run(script, false); err != nil {
		t.Fatal(err)
	}
}

func readBack(t *testing.T, f *nfttest.Fake) (map[string]netfilter.Installed, []string) {
	t.Helper()
	l, err := f.List(netfilter.Family, netfilter.Table)
	if err != nil {
		t.Fatal(err)
	}
	// As the helper reads: the text listing only when the JSON one names
	// no device for a base chain (nft 1.0.9).
	need, err := netfilter.NeedsText(l)
	if err != nil {
		t.Fatal(err)
	}
	var text []byte
	if need {
		if text, err = f.ListText(netfilter.Family, netfilter.Table); err != nil {
			t.Fatal(err)
		}
	}
	in, orphans, err := netfilter.ReadBackWithText(l, text)
	if err != nil {
		t.Fatal(err)
	}
	return in, orphans
}

// versions are the nft versions the fake lists as.
var versions = []string{nfttest.V109, nfttest.V117}

func TestValidate(t *testing.T) {
	ok := strict(true)
	if err := ok.Validate(); err != nil {
		t.Fatalf("valid strict refused: %v", err)
	}
	mo := netfilter.Spec{Device: dev, Mode: netfilter.ModeMACOnly, Active: true, MAC: mac}
	if err := mo.Validate(); err != nil {
		t.Fatalf("valid MACOnly refused: %v", err)
	}
	for name, mut := range map[string]func(*netfilter.Spec){
		"device":            func(s *netfilter.Spec) { s.Device = "eth0" },
		"device injection":  func(s *netfilter.Spec) { s.Device = `vraaaaaaaaaaaa"` },
		"mode":              func(s *netfilter.Spec) { s.Mode = netfilter.ModeUnknown },
		"multicast MAC":     func(s *netfilter.Spec) { s.MAC = net.HardwareAddr{0x03, 0, 0, 0, 0, 1} },
		"universal MAC":     func(s *netfilter.Spec) { s.MAC = net.HardwareAddr{0x00, 0x11, 0, 0, 0, 1} },
		"host-side MAC":     func(s *netfilter.Spec) { s.MAC = net.HardwareAddr{0xfe, 0x11, 0, 0, 0, 1} },
		"short MAC":         func(s *netfilter.Spec) { s.MAC = s.MAC[:5] },
		"v4 in v6":          func(s *netfilter.Spec) { s.IPv6 = []netip.Addr{netip.MustParseAddr("10.0.0.1")} },
		"mapped":            func(s *netfilter.Spec) { s.IPv6 = []netip.Addr{netip.MustParseAddr("::ffff:10.0.0.1")} },
		"loopback":          func(s *netfilter.Spec) { s.IPv4 = []netip.Addr{netip.MustParseAddr("127.0.0.1")} },
		"link-local v6":     func(s *netfilter.Spec) { s.IPv6 = []netip.Addr{netip.MustParseAddr("fe80::1")} },
		"multicast":         func(s *netfilter.Spec) { s.IPv4 = []netip.Addr{netip.MustParseAddr("224.0.0.1")} },
		"unspecified":       func(s *netfilter.Spec) { s.IPv4 = []netip.Addr{netip.MustParseAddr("0.0.0.0")} },
		"limited broadcast": func(s *netfilter.Spec) { s.IPv4 = []netip.Addr{netip.MustParseAddr("255.255.255.255")} },
		"unsorted": func(s *netfilter.Spec) {
			s.IPv4 = []netip.Addr{netip.MustParseAddr("10.0.0.2"), netip.MustParseAddr("10.0.0.1")}
		},
		"repeated": func(s *netfilter.Spec) {
			s.IPv4 = []netip.Addr{netip.MustParseAddr("10.0.0.1"), netip.MustParseAddr("10.0.0.1")}
		},
		"addresses in MACOnly": func(s *netfilter.Spec) { s.Mode = netfilter.ModeMACOnly },
		"too many": func(s *netfilter.Spec) {
			s.IPv4 = nil
			for i := 1; i <= netfilter.MaxAddresses+1; i++ {
				s.IPv4 = append(s.IPv4, netip.AddrFrom4([4]byte{10, 0, 0, byte(i)}))
			}
		},
	} {
		s := strict(true)
		mut(&s)
		if err := s.Validate(); !errors.Is(err, netfilter.ErrInvalid) {
			t.Errorf("%s: accepted (%v)", name, err)
		}
		if _, err := netfilter.Apply(s); err == nil {
			t.Errorf("%s: rendered", name)
		}
	}
}

// TestRenderPerMode checks the rules each mode installs: what both modes
// drop, what only Strict enforces, and the deny-all state.
func TestRenderPerMode(t *testing.T) {
	common := []string{
		`ether saddr != 02:11:22:33:44:55 counter drop`,
		`ether type { 8021q, 8021ad, 0x9100, 0x88e7 } counter drop`,
		`udp sport 67 counter drop`, `udp dport 68 counter drop`, `udp sport 547 counter drop`, `udp dport 546 counter drop`,
		`icmpv6 type { nd-router-advert, nd-redirect, 138 } counter drop`,
		`exthdr frag exists frag frag-off 0 counter jump a_` + dev + `_ff`,
		`exthdr frag exists ip6 daddr { fe80::/10, ff00::/8 } counter drop`,
		`arp saddr ether != 02:11:22:33:44:55 counter drop`,
		`policy drop;`, `hook ingress device "` + dev + `" priority -500`,
		`add rule netdev vrtg a_` + dev + ` counter drop comment "other-ethertypes"`,
	}
	strictOnly := []string{
		`arp saddr ip != 0.0.0.0 arp saddr ip != @a_` + dev + `_v4 counter drop`,
		`meta protocol ip ip saddr @a_` + dev + `_v4 counter accept`,
		`meta protocol ip counter drop`,
		`exthdr frag exists icmpv6 type { nd-router-solicit, nd-neighbor-solicit, nd-neighbor-advert } counter drop`,
		`icmpv6 type nd-neighbor-advert icmpv6 taddr != fe80::11:22ff:fe33:4455 icmpv6 taddr != @a_` + dev + `_v6 counter drop`,
		`ip6 saddr :: icmpv6 type nd-neighbor-solicit icmpv6 taddr != fe80::11:22ff:fe33:4455 icmpv6 taddr != @a_` + dev + `_v6 counter drop`,
		`ip6 saddr fe80::11:22ff:fe33:4455 counter accept`,
		`ip6 saddr @a_` + dev + `_v6 counter accept`,
		`meta protocol ip6 counter drop`,
		`add element netdev vrtg a_` + dev + `_v4 { 10.20.0.10 }`,
		`add element netdev vrtg a_` + dev + `_v6 { 2001:db8:20::10 }`,
	}
	macOnly := []string{`meta protocol ip counter accept`, `meta protocol ip6 counter accept`}
	s, err := netfilter.Apply(strict(true))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range append(append([]string{}, common...), strictOnly...) {
		if !strings.Contains(s, want) {
			t.Errorf("strict: missing %q", want)
		}
	}
	for _, no := range macOnly {
		if strings.Contains(s, no) {
			t.Errorf("strict: has MACOnly rule %q", no)
		}
	}
	m, err := netfilter.Apply(netfilter.Spec{Device: dev, Mode: netfilter.ModeMACOnly, Active: true, MAC: mac})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range append(append([]string{}, common...), macOnly...) {
		if !strings.Contains(m, want) {
			t.Errorf("MACOnly: missing %q", want)
		}
	}
	for _, no := range strictOnly {
		if strings.Contains(m, no) {
			t.Errorf("MACOnly: has strict rule %q", no)
		}
	}
	d, err := netfilter.Apply(strict(false))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(d, "accept") || strings.Contains(d, "add element") || !strings.Contains(d, `counter drop comment "deny-all"`) {
		t.Errorf("deny-all renders an accept, an address or no drop:\n%s", d)
	}
	// One transaction: the chain is added and flushed before it is filled,
	// so a re-apply replaces it whole.
	if strings.Index(s, "flush chain netdev vrtg a_"+dev+"\n") > strings.Index(s, "add rule netdev vrtg a_"+dev+" ") {
		t.Error("the base chain is filled before it is flushed")
	}
}

func TestReadBackRoundTrip(t *testing.T) {
	for _, v := range versions {
		t.Run(v, func(t *testing.T) { testReadBackRoundTrip(t, v) })
	}
}

func testReadBackRoundTrip(t *testing.T, version string) {
	for _, s := range []netfilter.Spec{strict(true), strict(false),
		{Device: dev, Mode: netfilter.ModeMACOnly, Active: true, MAC: mac}} {
		f := nfttest.New()
		f.Version = version
		f.Devices[dev] = true
		apply(t, f, s)
		in, orphans := readBack(t, f)
		got := in[dev]
		want := s
		if !s.Active {
			want.IPv4, want.IPv6 = nil, nil
		}
		if !got.Intact || !got.Spec.Equal(want) || len(orphans) != 0 {
			t.Errorf("%s active=%v: read back %+v (orphans %v)", s.Mode, s.Active, got, orphans)
		}
		// Applying again is idempotent.
		apply(t, f, s)
		if in2, _ := readBack(t, f); !in2[dev].Intact || !in2[dev].Spec.Equal(want) {
			t.Errorf("re-apply changed the filter: %+v", in2[dev])
		}
	}
}

// TestReadBackDrift: every change an external actor can make to the
// endpoint's objects is seen as drift: not intact, or intact but another
// filter than the desired one (the helper's comparison), or, without the
// base chain, an orphan.
func TestReadBackDrift(t *testing.T) {
	for _, v := range versions {
		t.Run(v, func(t *testing.T) { testReadBackDrift(t, v) })
	}
}

func testReadBackDrift(t *testing.T, version string) {
	base := "a_" + dev
	for name, mut := range map[string]func(ts map[string]*nfttest.Table){
		"rule deleted": func(ts map[string]*nfttest.Table) {
			c := ts["netdev vrtg"].Chains[base]
			c.Rules = append(c.Rules[:3], c.Rules[4:]...)
		},
		"chain flushed": func(ts map[string]*nfttest.Table) { ts["netdev vrtg"].Chains[base].Rules = nil },
		"rule added": func(ts map[string]*nfttest.Table) {
			c := ts["netdev vrtg"].Chains[base]
			c.Rules = append([]nfttest.Rule{c.Rules[0], {Text: "accept", Comment: "x"}}, c.Rules[1:]...)
		},
		"policy accept": func(ts map[string]*nfttest.Table) { ts["netdev vrtg"].Chains[base].Policy = "accept" },
		"priority":      func(ts map[string]*nfttest.Table) { ts["netdev vrtg"].Chains[base].Prio = 0 },
		"other device":  func(ts map[string]*nfttest.Table) { ts["netdev vrtg"].Chains[base].Dev = "eth0" },
		"set element added": func(ts map[string]*nfttest.Table) {
			ts["netdev vrtg"].Sets[base+"_v4"].Elems = []string{"10.20.0.10", "10.20.0.11"}
		},
		"set deleted":      func(ts map[string]*nfttest.Table) { delete(ts["netdev vrtg"].Sets, base+"_v6") },
		"ff chain flushed": func(ts map[string]*nfttest.Table) { ts["netdev vrtg"].Chains[base+"_ff"].Rules = nil },
		"header forged active": func(ts map[string]*nfttest.Table) {
			ts["netdev vrtg"].Chains[base].Rules[0].Comment = "vrtg1 maconly active " + mac.String()
		},
	} {
		f := nfttest.New()
		f.Version = version
		f.Devices[dev] = true
		apply(t, f, strict(true))
		f.Mutate(mut)
		in, _ := readBack(t, f)
		if in[dev].Intact && in[dev].Spec.Equal(strict(true)) {
			t.Errorf("%s: read back as the desired filter", name)
		}
	}
	// The kernel deletes the base chain with its device: an orphan.
	f := nfttest.New()
	f.Devices[dev] = true
	apply(t, f, strict(true))
	f.DeleteDevice(dev)
	in, orphans := readBack(t, f)
	if _, ok := in[dev]; ok || len(orphans) != 1 || orphans[0] != dev {
		t.Errorf("a deleted device: installed %v, orphans %v", in, orphans)
	}
	// A chain can only be made for an existing device: the transaction
	// fails whole and leaves nothing.
	g := nfttest.New()
	script, _ := netfilter.Apply(strict(true))
	if err := g.Run(script, false); err == nil {
		t.Fatal("a filter for an absent device was applied")
	}
	if len(g.Tables) != 0 {
		t.Errorf("a failed transaction left objects: %v", g.Tables)
	}
}

func TestRemove(t *testing.T) {
	f := nfttest.New()
	f.Devices[dev] = true
	apply(t, f, strict(true))
	l, _ := f.List(netfilter.Family, netfilter.Table)
	p, err := netfilter.Objects(l)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Run(netfilter.Remove(dev, p[dev]), false); err != nil {
		t.Fatal(err)
	}
	if in, orphans := readBack(t, f); len(in) != 0 || len(orphans) != 0 {
		t.Errorf("objects left: %v %v", in, orphans)
	}
	// After the kernel removed the base chain, the rest is removed.
	apply(t, f, strict(true))
	f.DeleteDevice(dev)
	l, _ = f.List(netfilter.Family, netfilter.Table)
	p, _ = netfilter.Objects(l)
	if p[dev].Base || !p[dev].FF {
		t.Fatalf("present after device delete: %+v", p[dev])
	}
	if err := f.Run(netfilter.Remove(dev, p[dev]), false); err != nil {
		t.Fatal(err)
	}
	if in, orphans := readBack(t, f); len(in) != 0 || len(orphans) != 0 {
		t.Errorf("objects left: %v %v", in, orphans)
	}
	if netfilter.Remove("eth0", netfilter.Present{Base: true}) != "" {
		t.Error("Remove renders for a device that is not an agent TAP")
	}
}

func TestReadBackIgnoresForeignObjects(t *testing.T) {
	f := nfttest.New()
	f.Devices[dev] = true
	apply(t, f, strict(true))
	f.Mutate(func(ts map[string]*nfttest.Table) {
		ts["netdev vrtg"].Chains["foreign"] = &nfttest.Chain{Rules: []nfttest.Rule{{Text: "accept", Comment: ""}}}
	})
	in, orphans := readBack(t, f)
	if len(in) != 1 || !in[dev].Intact || len(orphans) != 0 {
		t.Errorf("a foreign chain changed the read-back: %v %v", in, orphans)
	}
}

func TestProbeIsCheckOnly(t *testing.T) {
	f := nfttest.New()
	if err := f.Run(netfilter.Probe(), true); err != nil {
		t.Fatalf("the probe does not load in the fake: %v", err)
	}
	if len(f.Tables) != 0 {
		t.Error("a check-mode run changed the tables")
	}
}

// TestReadBackComparesExpressions: a rule changed with its comment kept is
// seen: its verdict, a match added to a rule that has none, a verdict
// placed before its own; a dormant table holds no intact filter; a changed
// match (whose text depends on nft's version) changes the digest, and the
// counters' values do not. (Comparing the comments only, as before, took
// every one of these for the desired filter.)
func TestReadBackComparesExpressions(t *testing.T) {
	base := "a_" + dev
	last := func(c *nfttest.Chain) *nfttest.Rule { return &c.Rules[len(c.Rules)-1] }
	for name, mut := range map[string]func(ts map[string]*nfttest.Table){
		"final drop made accept": func(ts map[string]*nfttest.Table) {
			last(ts["netdev vrtg"].Chains[base]).Text = "counter accept"
		},
		"mac drop made accept": func(ts map[string]*nfttest.Table) {
			c := ts["netdev vrtg"].Chains[base]
			c.Rules[1].Text = strings.Replace(c.Rules[1].Text, "drop", "accept", 1)
		},
		"match added to the final drop": func(ts map[string]*nfttest.Table) {
			last(ts["netdev vrtg"].Chains[base]).Text = "ip saddr 192.0.2.1 counter drop"
		},
		"early accept in a rule": func(ts map[string]*nfttest.Table) {
			c := ts["netdev vrtg"].Chains[base]
			c.Rules[1].Expr = []any{map[string]any{"accept": nil}, map[string]any{"counter": nil}, map[string]any{"drop": nil}}
		},
		"ff truncated drop made return": func(ts map[string]*nfttest.Table) {
			last(ts["netdev vrtg"].Chains[base+"_ff"]).Text = "counter return"
		},
		"jump elsewhere": func(ts map[string]*nfttest.Table) {
			for i, r := range ts["netdev vrtg"].Chains[base].Rules {
				if strings.Contains(r.Text, "jump") {
					ts["netdev vrtg"].Chains[base].Rules[i].Text = strings.Replace(r.Text, "jump "+base+"_ff", "jump other", 1)
				}
			}
		},
		"table dormant": func(ts map[string]*nfttest.Table) { ts["netdev vrtg"].Flags = []string{"dormant"} },
	} {
		f := nfttest.New()
		f.Devices[dev] = true
		apply(t, f, strict(true))
		f.Mutate(mut)
		if in, _ := readBack(t, f); in[dev].Intact {
			t.Errorf("%s: read back intact", name)
		}
	}
	// A match changed with its verdict kept: the digest changes; the
	// counters (which grow at every listing) do not change it.
	f := nfttest.New()
	f.Devices[dev] = true
	apply(t, f, strict(true))
	a, _ := readBack(t, f)
	b, _ := readBack(t, f)
	if !a[dev].Intact || a[dev].Digest == "" || a[dev].Digest != b[dev].Digest {
		t.Fatalf("two listings of one filter: %q %q", a[dev].Digest, b[dev].Digest)
	}
	f.Mutate(func(ts map[string]*nfttest.Table) {
		c := ts["netdev vrtg"].Chains[base]
		c.Rules[1].Text = "ether saddr != 02:00:00:00:00:99 counter drop"
	})
	if c, _ := readBack(t, f); c[dev].Digest == a[dev].Digest {
		t.Error("a changed match left the digest as it was")
	}
}

// TestLiveOrphansChainsOfDeletedDevices: on a kernel that keeps a base
// chain after its device is deleted, the chain is no live endpoint's.
func TestLiveOrphansChainsOfDeletedDevices(t *testing.T) {
	f := nfttest.New()
	f.KeepBaseChains = true
	f.Devices[dev] = true
	apply(t, f, strict(true))
	f.DeleteDevice(dev)
	in, orphans := readBack(t, f)
	if !in[dev].Intact || len(orphans) != 0 {
		t.Fatalf("the kept chain reads %+v %v", in[dev], orphans)
	}
	orphans = netfilter.Live(in, orphans, func(d string) bool { return f.Devices[d] })
	if _, ok := in[dev]; ok || len(orphans) != 1 || orphans[0] != dev {
		t.Fatalf("live: %v orphans %v", in, orphans)
	}
}
