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

package netfilter

// The nftables realisation. The agent's helper owns exactly one table,
// "netdev vrtg", and never lists, changes or flushes another (nor the
// ruleset). Each endpoint has, in that table:
//
//   - a base chain "a_<device>" on the endpoint's netdev ingress hook
//     (priority -500, policy drop): it runs before the bridge sees the
//     frame, so a dropped frame is never learned or forwarded;
//   - a regular chain "a_<device>_ff" (the IPv6 first-fragment check);
//   - two sets "a_<device>_v4" and "a_<device>_v6" (the authorised
//     addresses).
//
// Every change of an endpoint is one nft transaction that adds (idempotent)
// and flushes each object and fills it again: it applies whole or not at
// all, and the endpoint never forwards on a half-written filter. The first
// rule of the base chain is a counter whose comment records the Spec's
// header ("vrtg1 <mode> <active|deny> <mac>"); with the sets' elements it
// lets a read-back of the table rebuild the Spec and compare every object
// against what that Spec renders (ReadBack): the chains' hook, device,
// priority and policy, the rules' comments in order, each rule's verdict
// and, for a rule without a match, that it has none (as nft prints the
// rule's expression), and the sets' types and elements. A table that is
// dormant (its chains not attached) holds no intact filter. The rules'
// match expressions are as nft prints them, which depends on its version:
// ReadBack gives a digest of every rule's expression (counter values left
// out), which the helper records when it installs a filter and compares at
// every later read-back, so a rule changed after it was installed (its
// comment kept) is seen. A base chain's device comes from the JSON listing
// or, for an nft that leaves it out there (1.0.9), from the text listing,
// tied to the JSON one by the table's and chain's handles (text.go); a
// device neither establishes leaves the filter not intact.
//
// A netdev base chain can only be made for an existing device, and the
// kernel deletes it with its device (the sets and the regular chain stay):
// the helper makes a TAP's chain right after the TAP and before it is
// enslaved, and deletes the rest after the TAP.

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"
)

// The table the helper owns.
const (
	// Family is the table's family.
	Family = "netdev"
	// Table is the table's name.
	Table = "vrtg"
	// Priority is the base chains' ingress priority: before anything else.
	Priority = -500
	// headerVersion starts every header comment.
	headerVersion = "vrtg1"
	// chainPrefix starts every object name of an endpoint.
	chainPrefix = "a_"
)

// ChainName is the base chain of device.
func ChainName(device string) string { return chainPrefix + device }

func ffChain(device string) string { return ChainName(device) + "_ff" }
func v4Set(device string) string   { return ChainName(device) + "_v4" }
func v6Set(device string) string   { return ChainName(device) + "_v6" }

// rule is one rule: its match, its verdict (empty: none) and its comment.
// A counter is placed between the match and the verdict, so it counts the
// frames the rule decided.
type rule struct {
	match, verdict, tag string
}

// text is the rule's nft text, without its comment.
func (r rule) text() string {
	switch {
	case r.verdict == "":
		return "counter"
	case r.match == "":
		return "counter " + r.verdict
	}
	return r.match + " counter " + r.verdict
}

// header is the comment of a Spec's first rule.
func header(s Spec) string {
	state := "deny"
	if s.Active {
		state = "active"
	}
	return fmt.Sprintf("%s %s %s %s", headerVersion, strings.ToLower(s.Mode.String()), state, s.MAC.String())
}

// parseHeader parses a header comment back into a Spec (without its device
// and addresses).
func parseHeader(c string) (Spec, bool) {
	f := strings.Fields(c)
	if len(f) != 4 || f[0] != headerVersion {
		return Spec{}, false
	}
	var s Spec
	switch f[1] {
	case "maconly":
		s.Mode = ModeMACOnly
	case "strict":
		s.Mode = ModeStrict
	default:
		return Spec{}, false
	}
	switch f[2] {
	case "active":
		s.Active = true
	case "deny":
	default:
		return Spec{}, false
	}
	mac, err := net.ParseMAC(f[3])
	if err != nil || !guestMAC(mac) {
		return Spec{}, false
	}
	s.MAC = mac
	return s, true
}

// ffRules are the IPv6 first-fragment check: a first fragment must carry its
// layer 4 classifier (ports, ICMPv6 type), or it is dropped. An
// out-of-bounds load does not match, so a fragment whose layer 4 header is
// in a later fragment falls to the drop.
var ffRules = []rule{
	{"meta l4proto udp udp dport 0-65535", "return", "ff-udp"},
	{"meta l4proto tcp tcp dport 0-65535", "return", "ff-tcp"},
	{"meta l4proto ipv6-icmp icmpv6 type 0-255", "return", "ff-icmpv6"},
	{"meta l4proto { esp, ah, sctp }", "return", "ff-other"},
	{"", "drop", "ff-l4-truncated"},
}

// rules are the base chain rules of s, its header first; ff, v4 and v6
// name its fragment chain and sets.
func rules(s Spec, ff, v4, v6 string) []rule {
	out := []rule{{"", "", header(s)}}
	add := func(expr, tag string) {
		i := strings.LastIndex(expr, " ")
		switch {
		case strings.HasSuffix(expr, " jump "+ff):
			i = len(expr) - len(" jump "+ff)
		case i < 0:
			out = append(out, rule{"", expr, tag})
			return
		}
		out = append(out, rule{expr[:i], strings.TrimSpace(expr[i+1:]), tag})
	}
	if !s.Active {
		add("drop", "deny-all")
		return out
	}
	mac := s.MAC.String()
	strict := s.Mode == ModeStrict
	// Source MAC.
	add("ether saddr != "+mac+" drop", "mac")
	// Access port: no tag of any kind.
	add("ether type { 8021q, 8021ad, 0x9100, 0x88e7 } drop", "tagged")
	// Server messages (every mode). nft follows IPv6 extension headers for
	// these matches.
	add("udp sport 67 drop", "dhcp4-server")
	add("udp dport 68 drop", "dhcp4-to-client")
	add("udp sport 547 drop", "dhcp6-server")
	add("udp dport 546 drop", "dhcp6-to-client")
	add("icmpv6 type { nd-router-advert, nd-redirect, 138 } drop", "ra-redirect")
	// IPv6 fragments: a first fragment must carry its layer 4 header, and
	// link-scoped IPv6 is never fragmented (a split header chain would hide
	// a server message from the matches above).
	add("meta protocol ip6 exthdr frag exists frag frag-off 0 jump "+ff, "frag-first")
	add("exthdr frag exists ip6 daddr { fe80::/10, ff00::/8 } drop", "frag-linkscope-dst")
	add("exthdr frag exists ip6 saddr fe80::/10 drop", "frag-linklocal-src")
	// ARP: sender MAC, Ethernet only.
	add("arp saddr ether != "+mac+" drop", "arp-sha")
	add("arp htype != 1 drop", "arp-htype")
	if strict {
		add("arp saddr ip != 0.0.0.0 arp saddr ip != @"+v4+" drop", "arp-spa")
	}
	add("meta protocol arp accept", "arp")
	// IPv4.
	if strict {
		add("meta protocol ip ip saddr 0.0.0.0 ip daddr 255.255.255.255 udp sport 68 udp dport 67 accept", "dhcp4-client")
		add("meta protocol ip ip saddr @"+v4+" accept", "ip4")
		add("meta protocol ip drop", "ip4-other")
	} else {
		add("meta protocol ip accept", "ip4-any")
	}
	// IPv6.
	switch {
	case strict && len(s.IPv6) == 0:
		// No IPv6 address is authorised: no IPv6 at all, link-local,
		// neighbour discovery, router solicitation, duplicate address
		// detection and multicast listener reports included.
		add("meta protocol ip6 drop", "ip6-other")
	case strict:
		// The one link-local address of the NIC is the one its MAC gives.
		// A read-back compares the rules' comments, not their matches, so
		// these comments differ from those of the helpers that accepted any
		// link-local address ("na-target", "link-local"): a filter such a
		// helper installed is not intact and is installed again. Give a
		// rule another comment whenever its match changes.
		ll := LinkLocal(s.MAC).String()
		// A first fragment may end before the target, which the two target
		// rules below then cannot read: neighbour discovery is never
		// fragmented (RFC 6980).
		add("exthdr frag exists icmpv6 type { nd-router-solicit, nd-neighbor-solicit, nd-neighbor-advert } drop", "nd-fragment")
		add("icmpv6 type nd-neighbor-advert icmpv6 taddr != "+ll+" icmpv6 taddr != @"+v6+" drop", "na-target-own")
		add("ip6 saddr :: icmpv6 type nd-neighbor-solicit icmpv6 taddr != "+ll+" icmpv6 taddr != @"+v6+" drop", "dad-target-own")
		add("ip6 saddr :: icmpv6 type { nd-neighbor-solicit, mld2-listener-report, mld-listener-report } accept", "dad-mld")
		add("ip6 saddr "+ll+" accept", "link-local-own")
		add("ip6 saddr @"+v6+" accept", "ip6")
		add("meta protocol ip6 drop", "ip6-other")
	default:
		add("meta protocol ip6 accept", "ip6-any")
	}
	// Every other ethertype.
	add("drop", "other-ethertypes")
	return out
}

// tags are the comments of rs, in order.
func tags(rs []rule) []string {
	out := make([]string, len(rs))
	for i, r := range rs {
		out[i] = r.tag
	}
	return out
}

func addrList(as []netip.Addr) string {
	ss := make([]string, len(as))
	for i, a := range as {
		ss[i] = a.String()
	}
	return strings.Join(ss, ", ")
}

// Apply is the transaction that sets the endpoint's filter to s (valid).
// The caller validates s first; Apply refuses an invalid one.
func Apply(s Spec) (string, error) {
	if err := s.Validate(); err != nil {
		return "", err
	}
	var b strings.Builder
	w := func(format string, args ...any) { fmt.Fprintf(&b, format+"\n", args...) }
	d := s.Device
	c, ff, v4, v6 := ChainName(d), ffChain(d), v4Set(d), v6Set(d)
	w("add table %s %s", Family, Table)
	var e4, e6 []netip.Addr
	if s.Active {
		e4, e6 = s.IPv4, s.IPv6
	}
	for _, st := range []struct {
		name, typ string
		elems     []netip.Addr
	}{{v4, "ipv4_addr", e4}, {v6, "ipv6_addr", e6}} {
		w("add set %s %s %s { type %s; }", Family, Table, st.name, st.typ)
		w("flush set %s %s %s", Family, Table, st.name)
		if len(st.elems) != 0 {
			w("add element %s %s %s { %s }", Family, Table, st.name, addrList(st.elems))
		}
	}
	w("add chain %s %s %s", Family, Table, ff)
	w("flush chain %s %s %s", Family, Table, ff)
	for _, r := range ffRules {
		w("add rule %s %s %s %s comment %q", Family, Table, ff, r.text(), r.tag)
	}
	w("add chain %s %s %s { type filter hook ingress device %q priority %d; policy drop; }", Family, Table, c, d, Priority)
	w("flush chain %s %s %s", Family, Table, c)
	for _, r := range rules(s, ff, v4, v6) {
		w("add rule %s %s %s %s comment %q", Family, Table, c, r.text(), r.tag)
	}
	return b.String(), nil
}

// Probe is a transaction, for check mode only (nft -c), that exercises every
// expression a Strict filter uses in a table of its own on a regular chain
// (a base chain needs a device): a kernel or nft that cannot load one of
// them refuses it.
func Probe() string {
	const t = "vrtg_probe"
	var b strings.Builder
	w := func(format string, args ...any) { fmt.Fprintf(&b, format+"\n", args...) }
	w("add table %s %s", Family, t)
	w("add set %s %s p_v4 { type ipv4_addr; }", Family, t)
	w("add element %s %s p_v4 { 192.0.2.1 }", Family, t)
	w("add set %s %s p_v6 { type ipv6_addr; }", Family, t)
	w("add element %s %s p_v6 { 2001:db8::1 }", Family, t)
	w("add chain %s %s p_ff", Family, t)
	for _, r := range ffRules {
		w("add rule %s %s p_ff %s comment %q", Family, t, r.text(), r.tag)
	}
	w("add chain %s %s p", Family, t)
	// With an IPv6 address: the rules of a Strict filter that may send
	// IPv6 (one without drops all IPv6 with an expression these include).
	s := Spec{Mode: ModeStrict, Active: true, MAC: net.HardwareAddr{0x02, 0, 0, 0, 0, 1},
		IPv4: []netip.Addr{netip.MustParseAddr("192.0.2.1")}, IPv6: []netip.Addr{netip.MustParseAddr("2001:db8::1")}}
	for _, r := range rules(s, "p_ff", "p_v4", "p_v6") {
		w("add rule %s %s p %s comment %q", Family, t, r.text(), r.tag)
	}
	w("delete table %s %s", Family, t)
	return b.String()
}

// ProbeDevice is the name of the throwaway TAP the helper's start check
// makes, filters and reads back (of the agent's TAP shape, so that Apply
// accepts it; the agent never derives it in practice, and the helper never
// reports it).
const ProbeDevice = "vrfilterprobe22"

// ProbeSpecs are the filters the start check installs on ProbeDevice, in
// order, each read back with ReadBack: what the helper installs on a TAP
// (deny-all, an active Strict filter with addresses of both families, an
// active IPv4-only Strict one, which drops all IPv6, and an active MACOnly
// one), so that an nft or kernel whose listing the read-back cannot judge
// fails the check rather than every later filter.
func ProbeSpecs() []Spec {
	m := net.HardwareAddr{0x02, 0, 0, 0, 0, 1}
	return []Spec{
		{Device: ProbeDevice, Mode: ModeStrict, MAC: m},
		{Device: ProbeDevice, Mode: ModeStrict, Active: true, MAC: m,
			IPv4: []netip.Addr{netip.MustParseAddr("192.0.2.1")}, IPv6: []netip.Addr{netip.MustParseAddr("2001:db8::1")}},
		{Device: ProbeDevice, Mode: ModeStrict, Active: true, MAC: m, IPv4: []netip.Addr{netip.MustParseAddr("192.0.2.1")}},
		{Device: ProbeDevice, Mode: ModeMACOnly, Active: true, MAC: m},
	}
}

// Installed is what the table holds for one endpoint.
type Installed struct {
	// Spec is the filter the objects were made for (from the header and
	// the sets); its Device is the endpoint.
	Spec Spec
	// Intact: every object of the endpoint is present and what Spec
	// renders (chain hook, device, priority, policy, the rules' comments
	// in order, each rule's verdict and counter, no match on a rule that
	// has none, the sets' types and elements) in a table that is not
	// dormant. The rules' matches are compared through Digest, against the
	// digest read when the filter was installed. False: the filter is not
	// to be relied on (Detail says why) and is applied again.
	Intact bool
	// Detail explains a filter that is not intact (no address).
	Detail string
	// Digest is a digest of every rule's expression as nft printed it, the
	// base chain's then the fragment chain's, with the counters' values left
	// out: equal digests read at two times mean no rule changed in between.
	// Empty when a rule's expression cannot be read.
	Digest string
}

// The read-back's JSON shapes (nft -j list table netdev vrtg).
type (
	nftDump struct {
		Objects []map[string]json.RawMessage `json:"nftables"`
	}
	nftChain struct {
		Table  string          `json:"table"`
		Name   string          `json:"name"`
		Handle *int64          `json:"handle"`
		Type   string          `json:"type"`
		Hook   string          `json:"hook"`
		Prio   *int            `json:"prio"`
		Policy string          `json:"policy"`
		Dev    json.RawMessage `json:"dev"`
	}
	nftSet struct {
		Table string            `json:"table"`
		Name  string            `json:"name"`
		Type  string            `json:"type"`
		Elem  []json.RawMessage `json:"elem"`
	}
	nftRule struct {
		Table   string            `json:"table"`
		Chain   string            `json:"chain"`
		Comment string            `json:"comment"`
		Expr    []json.RawMessage `json:"expr"`
	}
	nftTable struct {
		Family string          `json:"family"`
		Name   string          `json:"name"`
		Handle *int64          `json:"handle"`
		Flags  json.RawMessage `json:"flags"`
	}
)

// objects are one endpoint's objects as read.
type objects struct {
	base, ff  *nftChain
	baseRules []string
	ffRules   []string
	// baseExprs and ffExprs are the rules' expressions, in order.
	baseExprs [][]json.RawMessage
	ffExprs   [][]json.RawMessage
	sets      map[string]*nftSet
	device    string
	// baseDev is the base chain's device, from the JSON listing or, when
	// it names none, the text listing; devKnown is false when neither
	// establishes it.
	baseDev  string
	devKnown bool
	// dormant: the table is dormant (no chain of it is attached).
	dormant bool
}

// ReadBack parses a listing of the table (nft -j list table netdev vrtg)
// into what it holds per endpoint, by device; orphans are the devices whose
// objects are incomplete without a base chain (the kernel deleted it with
// its device): their sets and fragment chain remain, to be deleted. An
// object of another table, or one whose name is not an endpoint's, is
// ignored (never touched). A base chain whose listing names no device (nft
// 1.0.9) is not intact: ReadBackWithText reads its device from the text
// listing.
func ReadBack(listing []byte) (map[string]Installed, []string, error) {
	return ReadBackWithText(listing, nil)
}

// NeedsText reports a JSON listing of the table with a base chain that
// names no device (nft 1.0.9 prints none): its read-back needs the text
// listing (nft -a list table netdev vrtg) too.
func NeedsText(listing []byte) (bool, error) {
	var d nftDump
	if err := json.Unmarshal(listing, &d); err != nil {
		return false, fmt.Errorf("netfilter: the table listing does not decode: %w", err)
	}
	for _, obj := range d.Objects {
		if obj["chain"] == nil {
			continue
		}
		var c nftChain
		if err := json.Unmarshal(obj["chain"], &c); err != nil {
			return false, fmt.Errorf("netfilter: a chain does not decode: %w", err)
		}
		if c.Table == Table && c.Hook != "" && !hasDev(c.Dev) {
			return true, nil
		}
	}
	return false, nil
}

// Version is the nft version a JSON listing names in its metainfo ("" when
// it names none or does not decode); for logs only.
func Version(listing []byte) string {
	var d nftDump
	if json.Unmarshal(listing, &d) != nil {
		return ""
	}
	for _, obj := range d.Objects {
		if obj["metainfo"] == nil {
			continue
		}
		var m struct {
			Version string `json:"version"`
		}
		if json.Unmarshal(obj["metainfo"], &m) == nil && validVersion(m.Version) {
			return m.Version
		}
	}
	return ""
}

// validVersion reports a short version string of digits and dots.
func validVersion(v string) bool {
	if v == "" || len(v) > 16 {
		return false
	}
	for _, r := range v {
		if (r < '0' || r > '9') && r != '.' {
			return false
		}
	}
	return true
}

// ReadBackWithText is ReadBack with the table's text listing with handles
// (nft -a list table netdev vrtg), read right after the JSON one, from
// which the device of a base chain the JSON listing names none of is taken
// (text.go): only when the text listing holds the same table and a chain of
// the same name and handle with exactly one device. text may be nil.
func ReadBackWithText(listing, text []byte) (map[string]Installed, []string, error) {
	var d nftDump
	if err := json.Unmarshal(listing, &d); err != nil {
		return nil, nil, fmt.Errorf("netfilter: the table listing does not decode: %w", err)
	}
	byDev := map[string]*objects{}
	dormant := false
	tableHandle := int64(-1)
	get := func(name string) (*objects, string) {
		dev, suffix, ok := splitName(name)
		if !ok {
			return nil, ""
		}
		o := byDev[dev]
		if o == nil {
			o = &objects{device: dev, sets: map[string]*nftSet{}}
			byDev[dev] = o
		}
		return o, suffix
	}
	for _, obj := range d.Objects {
		switch {
		case obj["table"] != nil:
			var t nftTable
			if err := json.Unmarshal(obj["table"], &t); err != nil {
				return nil, nil, fmt.Errorf("netfilter: a table does not decode: %w", err)
			}
			if t.Family != Family || t.Name != Table {
				continue
			}
			if hasFlag(t.Flags, "dormant") {
				dormant = true
			}
			if t.Handle != nil {
				tableHandle = *t.Handle
			}
		case obj["chain"] != nil:
			var c nftChain
			if err := json.Unmarshal(obj["chain"], &c); err != nil {
				return nil, nil, fmt.Errorf("netfilter: a chain does not decode: %w", err)
			}
			if c.Table != Table {
				continue
			}
			if o, sfx := get(c.Name); o != nil {
				switch sfx {
				case "":
					o.base = &c
				case "_ff":
					o.ff = &c
				}
			}
		case obj["set"] != nil:
			var s nftSet
			if err := json.Unmarshal(obj["set"], &s); err != nil {
				return nil, nil, fmt.Errorf("netfilter: a set does not decode: %w", err)
			}
			if s.Table != Table {
				continue
			}
			if o, sfx := get(s.Name); o != nil && (sfx == "_v4" || sfx == "_v6") {
				o.sets[sfx] = &s
			}
		case obj["rule"] != nil:
			var r nftRule
			if err := json.Unmarshal(obj["rule"], &r); err != nil {
				return nil, nil, fmt.Errorf("netfilter: a rule does not decode: %w", err)
			}
			if r.Table != Table {
				continue
			}
			if o, sfx := get(r.Chain); o != nil {
				switch sfx {
				case "":
					o.baseRules = append(o.baseRules, r.Comment)
					o.baseExprs = append(o.baseExprs, r.Expr)
				case "_ff":
					o.ffRules = append(o.ffRules, r.Comment)
					o.ffExprs = append(o.ffExprs, r.Expr)
				}
			}
		}
	}
	out := map[string]Installed{}
	var orphans []string
	var txt *textListing
	parsed := false
	for dev, o := range byDev {
		if o.base == nil {
			orphans = append(orphans, dev)
			continue
		}
		o.dormant = dormant
		switch b := o.base; {
		case hasDev(b.Dev):
			o.baseDev, o.devKnown = devName(b.Dev), true
		case b.Handle != nil && tableHandle >= 0:
			if !parsed {
				txt, parsed = parseText(text), true
			}
			o.baseDev = txt.device(tableHandle, b.Name, *b.Handle)
			o.devKnown = o.baseDev != ""
		}
		out[dev] = o.judge()
	}
	slices.Sort(orphans)
	return out, orphans, nil
}

// Live moves the endpoints of devices that do not exist (exists reports
// false) from in to orphans: a kernel that keeps a netdev base chain after
// its device is deleted (and attaches it again to a new device of the same
// name) leaves a filter no endpoint has, which is never a live endpoint's
// and is to be deleted. in is changed in place; the orphans are sorted.
func Live(in map[string]Installed, orphans []string, exists func(device string) bool) []string {
	for dev := range in {
		if !exists(dev) {
			delete(in, dev)
			orphans = append(orphans, dev)
		}
	}
	slices.Sort(orphans)
	return slices.Compact(orphans)
}

// hasFlag reports a table's flags (a string, or a list of them) naming
// flag.
func hasFlag(raw json.RawMessage, flag string) bool {
	if len(raw) == 0 {
		return false
	}
	var one string
	if json.Unmarshal(raw, &one) == nil {
		return one == flag
	}
	var many []string
	return json.Unmarshal(raw, &many) == nil && slices.Contains(many, flag)
}

// verdictOf is a rule's verdict statement as nft prints it ("" for none):
// "drop", "accept", "return" or "jump <chain>".
func verdictOf(stmt json.RawMessage) string {
	var m map[string]json.RawMessage
	if json.Unmarshal(stmt, &m) != nil || len(m) != 1 {
		return ""
	}
	for k, v := range m {
		switch k {
		case "drop", "accept", "return":
			return k
		case "jump":
			var j struct {
				Target string `json:"target"`
			}
			if json.Unmarshal(v, &j) == nil && j.Target != "" {
				return "jump " + j.Target
			}
		}
	}
	return ""
}

// isCounter reports a counter statement.
func isCounter(stmt json.RawMessage) bool {
	var m map[string]json.RawMessage
	return json.Unmarshal(stmt, &m) == nil && len(m) == 1 && m["counter"] != nil
}

// checkExprs compares the rules' expressions with what rs render: each rule
// ends with its verdict (none for a counter only), after its counter, and a
// rule without a match is its counter and verdict only.
func checkExprs(exprs [][]json.RawMessage, rs []rule) bool {
	if len(exprs) != len(rs) {
		return false
	}
	for i, r := range rs {
		e := exprs[i]
		want := 1
		if r.verdict != "" {
			want = 2
		}
		switch {
		case r.match == "" && len(e) != want:
			return false
		case r.match != "" && len(e) <= want:
			return false
		case r.verdict == "" && !isCounter(e[len(e)-1]):
			return false
		case r.verdict != "" && (verdictOf(e[len(e)-1]) != r.verdict || !isCounter(e[len(e)-2])):
			return false
		}
		for _, st := range e[:len(e)-want] {
			if verdictOf(st) != "" {
				// A verdict before the rule's own (an early accept).
				return false
			}
		}
	}
	return true
}

// digest is the digest of the rules' expressions with the counters' values
// left out ("" when one cannot be read).
func digest(chains ...[][]json.RawMessage) string {
	h := sha256.New()
	for _, rs := range chains {
		h.Write([]byte{0xff})
		for _, e := range rs {
			h.Write([]byte{0xfe})
			for _, st := range e {
				if isCounter(st) {
					h.Write([]byte(`{"counter":null}`))
					continue
				}
				var v any
				if json.Unmarshal(st, &v) != nil {
					return ""
				}
				b, err := json.Marshal(v)
				if err != nil {
					return ""
				}
				h.Write(b)
				h.Write([]byte{0})
			}
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

// splitName splits an object name into its device and suffix ("", "_ff",
// "_v4", "_v6"); ok is false for a name that is no endpoint's.
func splitName(name string) (dev, suffix string, ok bool) {
	rest, found := strings.CutPrefix(name, chainPrefix)
	if !found {
		return "", "", false
	}
	for _, sfx := range []string{"_ff", "_v4", "_v6"} {
		if d, cut := strings.CutSuffix(rest, sfx); cut && ValidDevice(d) {
			return d, sfx, true
		}
	}
	if ValidDevice(rest) {
		return rest, "", true
	}
	return "", "", false
}

// hasDev reports a chain listed with a "dev" member (not null).
func hasDev(raw json.RawMessage) bool {
	t := bytes.TrimSpace(raw)
	return len(t) != 0 && !bytes.Equal(t, []byte("null"))
}

// devName reads a chain's device: a string, or a list of one.
func devName(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var l []string
	if json.Unmarshal(raw, &l) == nil && len(l) == 1 {
		return l[0]
	}
	return ""
}

// parseElems reads a set's elements: plain addresses only.
func parseElems(raw []json.RawMessage, v4 bool) ([]netip.Addr, bool) {
	var out []netip.Addr
	for _, e := range raw {
		var s string
		if json.Unmarshal(e, &s) != nil {
			return nil, false
		}
		a, err := netip.ParseAddr(s)
		if err != nil || a.Is4() != v4 {
			return nil, false
		}
		out = append(out, a)
	}
	slices.SortFunc(out, netip.Addr.Compare)
	return out, true
}

// judge rebuilds the endpoint's Spec and compares every object with what
// that Spec renders.
func (o *objects) judge() Installed {
	notIntact := func(why string) Installed {
		in := Installed{Spec: Spec{Device: o.device}, Detail: why}
		if len(o.baseRules) > 0 {
			if s, ok := parseHeader(o.baseRules[0]); ok {
				s.Device = o.device
				in.Spec = s
			}
		}
		return in
	}
	b := o.base
	switch {
	case o.dormant:
		return notIntact("the table is dormant")
	case b.Type != "filter" || b.Hook != "ingress" || b.Prio == nil || *b.Prio != Priority || b.Policy != "drop":
		return notIntact("the base chain's type, hook, priority or policy changed")
	case !o.devKnown:
		return notIntact("the base chain's device is not established by the listings")
	case o.baseDev != o.device:
		return notIntact("the base chain is on another device")
	case len(o.baseRules) == 0:
		return notIntact("the base chain has no rules")
	}
	s, ok := parseHeader(o.baseRules[0])
	if !ok {
		return notIntact("the base chain's header is not readable")
	}
	s.Device = o.device
	sv4, sv6 := o.sets["_v4"], o.sets["_v6"]
	if o.ff == nil || o.ff.Type != "" || o.ff.Hook != "" || sv4 == nil || sv6 == nil || sv4.Type != "ipv4_addr" || sv6.Type != "ipv6_addr" {
		return Installed{Spec: s, Detail: "the fragment chain or a set is missing or changed"}
	}
	v4, ok4 := parseElems(sv4.Elem, true)
	v6, ok6 := parseElems(sv6.Elem, false)
	if !ok4 || !ok6 {
		return Installed{Spec: s, Detail: "a set holds an element that is not an address of its family"}
	}
	s.IPv4, s.IPv6 = v4, v6
	if err := s.Validate(); err != nil || (!s.Active && len(v4)+len(v6) != 0) {
		return Installed{Spec: s, Detail: "the filter read back is not a valid one"}
	}
	d := s.Device
	want := rules(s, ffChain(d), v4Set(d), v6Set(d))
	if !slices.Equal(o.baseRules, tags(want)) || !checkExprs(o.baseExprs, want) {
		return Installed{Spec: s, Detail: "the base chain's rules are not the ones its filter renders"}
	}
	if !slices.Equal(o.ffRules, tags(ffRules)) || !checkExprs(o.ffExprs, ffRules) {
		return Installed{Spec: s, Detail: "the fragment chain's rules are not the ones the filter renders"}
	}
	dg := digest(o.baseExprs, o.ffExprs)
	if dg == "" {
		return Installed{Spec: s, Detail: "a rule's expression cannot be read"}
	}
	return Installed{Spec: s, Intact: true, Digest: dg}
}

// Remove is the transaction that deletes the objects of device that the
// read-back in found (base chain first, as it refers to the rest); empty
// when there is nothing to delete. present names which objects exist.
func Remove(device string, present Present) string {
	if !ValidDevice(device) {
		return ""
	}
	var b strings.Builder
	w := func(format string, args ...any) { fmt.Fprintf(&b, format+"\n", args...) }
	if present.Base {
		w("delete chain %s %s %s", Family, Table, ChainName(device))
	}
	if present.FF {
		w("delete chain %s %s %s", Family, Table, ffChain(device))
	}
	if present.V4 {
		w("delete set %s %s %s", Family, Table, v4Set(device))
	}
	if present.V6 {
		w("delete set %s %s %s", Family, Table, v6Set(device))
	}
	return b.String()
}

// Present says which objects of one endpoint a listing holds.
type Present struct {
	Base, FF, V4, V6 bool
}

// Any reports any object present.
func (p Present) Any() bool { return p.Base || p.FF || p.V4 || p.V6 }

// Objects parses a listing into the objects present per device.
func Objects(listing []byte) (map[string]Present, error) {
	var d nftDump
	if err := json.Unmarshal(listing, &d); err != nil {
		return nil, fmt.Errorf("netfilter: the table listing does not decode: %w", err)
	}
	out := map[string]Present{}
	for _, obj := range d.Objects {
		var kind string
		var raw json.RawMessage
		switch {
		case obj["chain"] != nil:
			kind, raw = "chain", obj["chain"]
		case obj["set"] != nil:
			kind, raw = "set", obj["set"]
		default:
			continue
		}
		var n struct {
			Table string `json:"table"`
			Name  string `json:"name"`
		}
		if err := json.Unmarshal(raw, &n); err != nil {
			return nil, fmt.Errorf("netfilter: a %s does not decode: %w", kind, err)
		}
		if n.Table != Table {
			continue
		}
		dev, sfx, ok := splitName(n.Name)
		if !ok {
			continue
		}
		p := out[dev]
		switch {
		case kind == "chain" && sfx == "":
			p.Base = true
		case kind == "chain" && sfx == "_ff":
			p.FF = true
		case kind == "set" && sfx == "_v4":
			p.V4 = true
		case kind == "set" && sfx == "_v6":
			p.V6 = true
		}
		out[dev] = p
	}
	return out, nil
}
