//go:build virtrigaud_dev && linux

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
	"net/netip"
	"slices"
	"strings"
	"testing"

	pb "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/hostsuppb"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
	"github.com/projectbeskar/virtrigaud/internal/agent/netfilter"
	"github.com/projectbeskar/virtrigaud/internal/agent/netfilter/nfttest"
	"github.com/projectbeskar/virtrigaud/internal/agent/netlife"
)

// fakeNft runs the nft stand-in over the fake host's links: a base chain
// needs its TAP, and goes with it, as in the kernel. Every run is logged in
// the fake host's writes ("nft"), so the order against the link writes is
// visible.
type fakeNft struct {
	nf  *nfttest.Fake
	net *fakeNet
	// noop makes runs succeed without applying anything (a broken nft).
	noop bool
	// listFails makes that many next lists fail.
	listFails int
	// texts counts the text listings.
	texts int
}

func (a *fakeNft) sync() {
	a.net.mu.Lock()
	devs := map[string]bool{}
	for n := range a.net.ls {
		devs[n] = true
	}
	a.net.mu.Unlock()
	a.nf.Devices = devs
	for _, t := range a.nf.Tables {
		for _, c := range t.Chains {
			if c.Base && !devs[c.Dev] && !a.nf.KeepBaseChains {
				a.nf.DeleteDevice(c.Dev)
				a.nf.Devices = devs
			}
		}
	}
}

func (a *fakeNft) run(script string, check bool) error {
	a.sync()
	if !check {
		a.net.mu.Lock()
		a.net.writes = append(a.net.writes, "nft")
		a.net.mu.Unlock()
	}
	if a.noop && !check {
		return nil
	}
	return a.nf.Run(script, check)
}

func (a *fakeNft) list() ([]byte, error) {
	a.sync()
	if a.listFails > 0 {
		a.listFails--
		return nil, errors.New("nft: netlink timeout")
	}
	return a.nf.List(netfilter.Family, netfilter.Table)
}

func (a *fakeNft) listText() ([]byte, error) {
	a.sync()
	a.texts++
	return a.nf.ListText(netfilter.Family, netfilter.Table)
}

func filterBackend(t *testing.T) (*netBackend, *fakeNet, *fakeNft) {
	t.Helper()
	f := newFakeNet()
	nft := &fakeNft{nf: nfttest.New(), net: f}
	b := &netBackend{cfg: netCfg(t), ops: f}
	b.initFilters(nft)
	if !b.filtering() {
		t.Fatal("the helper does not filter with a working nft")
	}
	return b, f, nft
}

var (
	strictAddrs = [][]byte{netip.MustParseAddr("10.20.0.10").AsSlice(), netip.MustParseAddr("2001:db8:20::10").AsSlice()}
)

func filteredEnsure(b *netBackend, a netlife.Attachment) *pb.TapEnsure {
	r := ensureReq(b.cfg, a)
	r.Filter = &pb.TapFilter{Mode: pb.FilterMode_FILTER_MODE_STRICT, GuestMac: a.MAC}
	return r
}

func filterUpReq(a netlife.Attachment, f *pb.TapFilter) *pb.TapSetState {
	name, _ := a.TapName()
	return &pb.TapSetState{Name: name, Stamp: a.Stamp().String(), Up: true, Filter: f}
}

func strictFilter(a netlife.Attachment) *pb.TapFilter {
	return &pb.TapFilter{Mode: pb.FilterMode_FILTER_MODE_STRICT, GuestMac: a.MAC, Addresses: strictAddrs}
}

func installed(t *testing.T, nft *fakeNft, name string) netfilter.Installed {
	t.Helper()
	l, err := nft.list()
	if err != nil {
		t.Fatal(err)
	}
	text, err := nft.listText()
	if err != nil {
		t.Fatal(err)
	}
	in, _, err := netfilter.ReadBackWithText(l, text)
	if err != nil {
		t.Fatal(err)
	}
	return in[name]
}

func tapUp(f *fakeNet, name string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	l := f.ls[name]
	return l != nil && l.Up
}

// TestFilterEnsureBeforeEnslave: a filtered TAP gets its deny-all filter
// right after it is made and before it is enslaved.
func TestFilterEnsureBeforeEnslave(t *testing.T) {
	b, f, nft := filterBackend(t)
	a := testAttachment(1)
	name, _ := a.TapName()
	f.writes = nil
	if o := b.ensure(filteredEnsure(b, a)); o.status != pb.Status_OK {
		t.Fatalf("ensure: %v %s %v", o.status, o.reason, o.err)
	}
	ci, ni, si := slices.Index(f.writes, "create "+name), slices.Index(f.writes, "nft"), slices.Index(f.writes, "set "+name)
	if ci < 0 || ni < ci || si < ni {
		t.Fatalf("writes %v: the filter is not installed between making and enslaving the TAP", f.writes)
	}
	in := installed(t, nft, name)
	if !in.Intact || in.Spec.Active || in.Spec.Mode != netfilter.ModeStrict {
		t.Errorf("filter after ensure: %+v", in)
	}
	if tapUp(f, name) {
		t.Error("an ensured TAP is up")
	}
}

// TestFilterEnsureFailsClosed: a TAP whose filter cannot be installed is
// never enslaved; an existing up one is set down.
func TestFilterEnsureFailsClosed(t *testing.T) {
	b, f, nft := filterBackend(t)
	a := testAttachment(1)
	name, _ := a.TapName()
	nft.nf.FailNext = errors.New("nft: netlink error")
	f.writes = nil
	o := b.ensure(filteredEnsure(b, a))
	if o.status != pb.Status_UNSUPPORTED_HOST || o.reason != role.ReasonFilter {
		t.Fatalf("ensure with a failing nft: %v %s", o.status, o.reason)
	}
	if slices.Contains(f.writes, "set "+name) {
		t.Errorf("a TAP without its filter was enslaved: %v", f.writes)
	}
	// A helper without nft refuses a filter.
	plain := &netBackend{cfg: netCfg(t), ops: newFakeNet()}
	plain.initFilters(nil)
	if o := plain.ensure(filteredEnsure(plain, a)); o.status != pb.Status_UNSUPPORTED_HOST || o.reason != role.ReasonFilter {
		t.Errorf("ensure without nft: %v %s", o.status, o.reason)
	}
	// An existing running TAP whose filter re-assert fails is set down.
	b2, f2, nft2 := filterBackend(t)
	if o := b2.ensure(filteredEnsure(b2, a)); o.status != pb.Status_OK {
		t.Fatal(o.err)
	}
	if o := b2.setState(filterUpReq(a, strictFilter(a))); o.status != pb.Status_OK {
		t.Fatal(o.err)
	}
	// Somebody replaced the filter with one of another mode: the re-assert
	// must install deny-all, and that fails.
	nft2.nf.Mutate(func(ts map[string]*nfttest.Table) {
		ts["netdev vrtg"].Chains[netfilter.ChainName(name)].Rules[0].Comment = "vrtg1 maconly active " + a.MAC.String()
	})
	nft2.nf.FailNext = errors.New("nft: netlink error")
	if o := b2.ensure(filteredEnsure(b2, a)); o.status == pb.Status_OK {
		t.Fatal("a failed re-assert answered OK")
	}
	if tapUp(f2, name) {
		t.Error("a running TAP whose filter could not be re-asserted is still up")
	}
}

// TestFilterActivate: up installs the active filter, read back, then the
// TAP goes up; the filter's MAC must be the TAP's; a filtered TAP is never
// set up without its filter.
func TestFilterActivate(t *testing.T) {
	b, f, nft := filterBackend(t)
	a := testAttachment(1)
	name, _ := a.TapName()
	if o := b.ensure(filteredEnsure(b, a)); o.status != pb.Status_OK {
		t.Fatal(o.err)
	}
	if o := b.setState(filterUpReq(a, nil)); o.status != pb.Status_TARGET_MISMATCH || o.reason != role.ReasonFilter || tapUp(f, name) {
		t.Fatalf("a filtered TAP set up without its filter: %v %s", o.status, o.reason)
	}
	other := strictFilter(a)
	other.GuestMac = append([]byte{0x06}, a.MAC[1:]...)
	if o := b.setState(filterUpReq(a, other)); o.status != pb.Status_TARGET_MISMATCH || tapUp(f, name) {
		t.Fatalf("a filter for another guest MAC: %v %s", o.status, o.reason)
	}
	if o := b.setState(filterUpReq(a, strictFilter(a))); o.status != pb.Status_OK || !tapUp(f, name) {
		t.Fatalf("activate: %v %s %v", o.status, o.reason, o.err)
	}
	in := installed(t, nft, name)
	if !in.Intact || !in.Spec.Active || len(in.Spec.IPv4) != 1 || len(in.Spec.IPv6) != 1 {
		t.Fatalf("active filter: %+v", in)
	}
	// Idempotent: the same filter again writes nothing.
	runs := nft.nf.Runs
	if o := b.setState(filterUpReq(a, strictFilter(a))); o.status != pb.Status_OK || nft.nf.Runs != runs {
		t.Errorf("re-activating the same filter: %v, %d runs", o.status, nft.nf.Runs-runs)
	}
	// Down: the TAP goes down, then its filter deny-all.
	down := filterUpReq(a, nil)
	down.Up = false
	if o := b.setState(down); o.status != pb.Status_OK || tapUp(f, name) {
		t.Fatal("down")
	}
	if in := installed(t, nft, name); !in.Intact || in.Spec.Active || len(in.Spec.Addresses()) != 0 {
		t.Errorf("filter after down: %+v", in)
	}
	// A filter on a TAP that was not ensured as filtered is refused.
	b2, _, _ := filterBackend(t)
	if o := b2.ensure(ensureReq(b2.cfg, a)); o.status != pb.Status_OK {
		t.Fatal(o.err)
	}
	if o := b2.setState(filterUpReq(a, strictFilter(a))); o.status != pb.Status_TARGET_MISMATCH {
		t.Errorf("a filter for an unfiltered TAP: %v", o.status)
	}
	// An unfiltered TAP goes up without a filter.
	if o := b2.setState(filterUpReq(a, nil)); o.status != pb.Status_OK {
		t.Errorf("an unfiltered TAP: %v %v", o.status, o.err)
	}
}

// TestFilterActivateFailsClosed: a running TAP whose new filter cannot be
// installed, or is not read back as installed, is set down.
func TestFilterActivateFailsClosed(t *testing.T) {
	for _, tc := range []string{"run fails", "read back differs"} {
		b, f, nft := filterBackend(t)
		a := testAttachment(1)
		name, _ := a.TapName()
		if o := b.ensure(filteredEnsure(b, a)); o.status != pb.Status_OK {
			t.Fatal(o.err)
		}
		if o := b.setState(filterUpReq(a, strictFilter(a))); o.status != pb.Status_OK {
			t.Fatal(o.err)
		}
		narrowed := strictFilter(a)
		narrowed.Addresses = narrowed.Addresses[:1]
		if tc == "run fails" {
			nft.nf.FailNext = errors.New("nft: netlink error")
		} else {
			nft.noop = true
		}
		if o := b.setState(filterUpReq(a, narrowed)); o.status != pb.Status_UNSUPPORTED_HOST || o.reason != role.ReasonFilter {
			t.Errorf("%s: %v %s", tc, o.status, o.reason)
		}
		if tapUp(f, name) {
			t.Errorf("%s: the TAP is still up", tc)
		}
	}
}

// TestFilterRemove: delete removes the TAP, then every filter object.
func TestFilterRemove(t *testing.T) {
	b, f, nft := filterBackend(t)
	a := testAttachment(1)
	name, _ := a.TapName()
	if o := b.ensure(filteredEnsure(b, a)); o.status != pb.Status_OK {
		t.Fatal(o.err)
	}
	f.writes = nil
	if o := b.remove(&pb.TapDelete{Name: name, Stamp: a.Stamp().String()}); o.status != pb.Status_OK {
		t.Fatal(o.err)
	}
	if di, ni := slices.Index(f.writes, "del "+name), slices.Index(f.writes, "nft"); di < 0 || ni < di {
		t.Errorf("writes %v: the filter is not removed after the TAP", f.writes)
	}
	l, _ := nft.list()
	if p, _ := netfilter.Objects(l); p[name].Any() {
		t.Errorf("objects left: %+v", p[name])
	}
	// A release retried after the TAP is gone removes leftover objects.
	nft2 := &fakeNft{nf: nfttest.New(), net: f}
	b2 := &netBackend{cfg: netCfg(t), ops: f}
	b2.initFilters(nft2)
	if o := b2.ensure(filteredEnsure(b2, a)); o.status != pb.Status_OK {
		t.Fatal(o.err)
	}
	if err := f.del(f.ls[name].Index); err != nil {
		t.Fatal(err)
	}
	if o := b2.remove(&pb.TapDelete{Name: name, Stamp: a.Stamp().String()}); o.status != pb.Status_OK {
		t.Fatal(o.err)
	}
	l, _ = nft2.list()
	if p, _ := netfilter.Objects(l); p[name].Any() {
		t.Errorf("objects left after the TAP was already gone: %+v", p[name])
	}
}

// TestFilterDriftAndRestart: a filtered TAP whose filter is deleted by
// somebody else while it is up is set down at the next list (and the list
// says so); activating it again repairs the filter. A helper restarted over
// the same table still knows the TAP is filtered.
func TestFilterDriftAndRestart(t *testing.T) {
	b, f, nft := filterBackend(t)
	a := testAttachment(1)
	name, _ := a.TapName()
	if o := b.ensure(filteredEnsure(b, a)); o.status != pb.Status_OK {
		t.Fatal(o.err)
	}
	if o := b.setState(filterUpReq(a, strictFilter(a))); o.status != pb.Status_OK {
		t.Fatal(o.err)
	}
	o := b.list()
	if o.status != pb.Status_OK || !o.list.GetFiltering() {
		t.Fatalf("list: %v filtering=%v", o.status, o.list.GetFiltering())
	}
	var ti *pb.TapInfo
	for _, x := range o.list.GetTaps() {
		if x.GetName() == name {
			ti = x
		}
	}
	if ti == nil || !ti.GetUp() || ti.GetFilter() == nil || !ti.GetFilter().GetIntact() || !ti.GetFilter().GetActive() ||
		ti.GetFilter().GetMode() != pb.FilterMode_FILTER_MODE_STRICT || len(ti.GetFilter().GetAddresses()) != 2 {
		t.Fatalf("listed TAP: %+v", ti)
	}
	// Somebody deletes the base chain (nft delete chain, flush ruleset):
	// the next list installs the filter again.
	nft.nf.Mutate(func(ts map[string]*nfttest.Table) { delete(ts["netdev vrtg"].Chains, netfilter.ChainName(name)) })
	o = b.list()
	for _, x := range o.list.GetTaps() {
		if x.GetName() == name && (!x.GetUp() || !x.GetFilter().GetIntact() || len(x.GetFilter().GetAddresses()) != 2) {
			t.Errorf("a TAP whose filter was repaired is listed %+v", x)
		}
	}
	if in := installed(t, nft, name); !in.Intact || !in.Spec.Active || !tapUp(f, name) {
		t.Fatalf("repaired filter: %+v", in)
	}
	// Somebody widens the allow-set: installed again as it was.
	nft.nf.Mutate(func(ts map[string]*nfttest.Table) {
		s := ts["netdev vrtg"].Sets[netfilter.ChainName(name)+"_v4"]
		s.Elems = append(s.Elems, "10.20.0.99")
	})
	b.list()
	if in := installed(t, nft, name); len(in.Spec.IPv4) != 1 {
		t.Fatalf("a widened allow-set was not repaired: %+v", in)
	}
	// When the filter cannot be installed again, the TAP is set down.
	nft.nf.Mutate(func(ts map[string]*nfttest.Table) { delete(ts["netdev vrtg"].Chains, netfilter.ChainName(name)) })
	nft.nf.FailNext = errors.New("nft: netlink error")
	o = b.list()
	for _, x := range o.list.GetTaps() {
		if x.GetName() == name && (x.GetUp() || x.GetFilter() != nil) {
			t.Errorf("a TAP that lost its filter is listed up or filtered: %+v", x)
		}
	}
	if tapUp(f, name) {
		t.Fatal("a TAP that lost its filter is still up")
	}
	// The agent's reconcile activates it again: the filter is repaired.
	if o := b.setState(filterUpReq(a, strictFilter(a))); o.status != pb.Status_OK {
		t.Fatalf("repair: %v %v", o.status, o.err)
	}
	if in := installed(t, nft, name); !in.Intact || !in.Spec.Active {
		t.Errorf("repaired filter: %+v", in)
	}
	// Restart: a new backend over the same host and table.
	down := filterUpReq(a, nil)
	down.Up = false
	if o := b.setState(down); o.status != pb.Status_OK {
		t.Fatal(o.err)
	}
	b2 := &netBackend{cfg: b.cfg, ops: f}
	b2.initFilters(nft)
	if o := b2.setState(filterUpReq(a, nil)); o.status != pb.Status_TARGET_MISMATCH {
		t.Errorf("after a restart, a filtered TAP set up without its filter: %v", o.status)
	}
	if o := b2.setState(filterUpReq(a, strictFilter(a))); o.status != pb.Status_OK || !tapUp(f, name) {
		t.Errorf("after a restart, activate: %v %v", o.status, o.err)
	}
}

// TestFilterUpgradeBindsLinkLocal: a helper that starts on a host where one
// of an earlier version filtered a running dual-stack NIC (any link-local
// address accepted) installs the current filter on it, with the same
// allow-set, and the TAP stays up; when it cannot, the TAP is set down.
func TestFilterUpgradeBindsLinkLocal(t *testing.T) {
	for _, fail := range []bool{false, true} {
		b, f, nft := filterBackend(t)
		a := testAttachment(1)
		name, _ := a.TapName()
		if o := b.ensure(filteredEnsure(b, a)); o.status != pb.Status_OK {
			t.Fatal(o.err)
		}
		if o := b.setState(filterUpReq(a, strictFilter(a))); o.status != pb.Status_OK {
			t.Fatal(o.err)
		}
		own := netfilter.LinkLocal(a.MAC).String()
		changed := 0
		nft.nf.Mutate(func(ts map[string]*nfttest.Table) {
			c := ts["netdev vrtg"].Chains[netfilter.ChainName(name)]
			var rs []nfttest.Rule
			for _, r := range c.Rules {
				if r.Comment == "nd-fragment" {
					continue
				}
				if strings.Contains(r.Text, own) {
					changed++
					if r.Comment == "dad-target-own" {
						continue
					}
					r.Text = strings.Replace(r.Text, own, "fe80::/10", 1)
					r.Comment = strings.TrimSuffix(r.Comment, "-own")
				}
				rs = append(rs, r)
			}
			c.Rules = rs
		})
		if changed != 3 {
			t.Fatalf("changed %d rules, want 3", changed)
		}
		b2 := &netBackend{cfg: b.cfg, ops: f}
		if fail {
			b2.initFilters(&failInstall{fakeNft: nft, name: name})
			if tapUp(f, name) {
				t.Error("a TAP that keeps the earlier filter is still up")
			}
			continue
		}
		b2.initFilters(nft)
		in := installed(t, nft, name)
		if !in.Intact || !in.Spec.Active || len(in.Spec.IPv4) != 1 || len(in.Spec.IPv6) != 1 {
			t.Errorf("the filter after the upgrade: %+v", in)
		}
		bound := 0
		nft.nf.Mutate(func(ts map[string]*nfttest.Table) {
			for _, r := range ts["netdev vrtg"].Chains[netfilter.ChainName(name)].Rules {
				if strings.Contains(r.Text, own) {
					bound++
				}
				if strings.Contains(r.Text, "fe80::/10") && strings.HasSuffix(r.Text, "accept") {
					t.Errorf("a rule still accepts any link-local address: %s", r.Text)
				}
			}
		})
		if bound != 3 {
			t.Errorf("%d rules name the NIC's link-local address, want 3", bound)
		}
		if !tapUp(f, name) {
			t.Error("the running TAP is down after the upgrade")
		}
	}
}

// failInstall is an nft that cannot change the filter of TAP name.
type failInstall struct {
	*fakeNft
	name string
}

func (n *failInstall) run(script string, check bool) error {
	if strings.Contains(script, netfilter.ChainName(n.name)+" ") {
		return errors.New("nft: netlink error")
	}
	return n.fakeNft.run(script, check)
}

// TestFilterProbe: an nft that cannot load the filter expressions makes the
// helper filter nothing (and say so).
func TestFilterProbe(t *testing.T) {
	f := newFakeNet()
	nft := &fakeNft{nf: nfttest.New(), net: f}
	nft.nf.FailNext = errors.New("Error: syntax error, unexpected taddr")
	b := &netBackend{cfg: netCfg(t), ops: f}
	b.initFilters(nft)
	if b.filtering() || nft.nf.Checks != 1 {
		t.Fatalf("filtering %v after a failed probe (%d checks)", b.filtering(), nft.nf.Checks)
	}
	if o := b.list(); o.list.GetFiltering() {
		t.Error("the list says filtering after a failed probe")
	}
	a := testAttachment(1)
	if o := b.ensure(filteredEnsure(b, a)); o.reason != role.ReasonFilter {
		t.Errorf("a filter accepted after a failed probe: %v", o.status)
	}
}

// TestFilterRequestValidation: the helper validates the filter itself.
func TestFilterRequestValidation(t *testing.T) {
	b, _, _ := filterBackend(t)
	a := testAttachment(1)
	if o := b.ensure(filteredEnsure(b, a)); o.status != pb.Status_OK {
		t.Fatal(o.err)
	}
	for name, mut := range map[string]func(*pb.TapFilter){
		"no mode":         func(f *pb.TapFilter) { f.Mode = pb.FilterMode_FILTER_MODE_UNSPECIFIED },
		"short address":   func(f *pb.TapFilter) { f.Addresses = [][]byte{{10, 0, 0}} },
		"loopback":        func(f *pb.TapFilter) { f.Addresses = [][]byte{{127, 0, 0, 1}} },
		"repeated":        func(f *pb.TapFilter) { f.Addresses = [][]byte{{10, 0, 0, 1}, {10, 0, 0, 1}} },
		"MACOnly address": func(f *pb.TapFilter) { f.Mode = pb.FilterMode_FILTER_MODE_MAC_ONLY },
	} {
		fl := strictFilter(a)
		mut(fl)
		if o := b.setState(filterUpReq(a, fl)); o.status != pb.Status_BAD_REQUEST || !strings.Contains(o.reason, "filter") {
			t.Errorf("%s: %v %s", name, o.status, o.reason)
		}
	}
	// The filter's guest MAC must be the request's at ensure.
	r := filteredEnsure(b, a)
	r.Filter.GuestMac = append([]byte{0x06}, a.MAC[1:]...)
	if o := b.ensure(r); o.status != pb.Status_BAD_REQUEST {
		t.Errorf("ensure with another filter MAC: %v", o.status)
	}
}

// TestFilterServerVerbs: through the server, a filtered TAP is ensured and
// activated, the list says the helper filters and reads the filter back,
// and a malformed filter is refused BAD_REQUEST filter on the wire.
func TestFilterServerVerbs(t *testing.T) {
	f := newFakeNet()
	c := netCfg(t)
	nft := &fakeNft{nf: nfttest.New(), net: f}
	h := start(t, role.Net, func(o *Options) { o.Config, o.netOps, o.nftOps = c, f, nft })
	a := testAttachment(1)
	er := ensureReq(c, a)
	er.Filter = &pb.TapFilter{Mode: pb.FilterMode_FILTER_MODE_STRICT, GuestMac: a.MAC}
	// The net role says it understands TAP filters, and answers a filtered
	// TAP_ENSURE and TAP_SET_STATE with the filter read back.
	if resp, _ := h.netCall(t, &pb.Request{Verb: &pb.Request_Identify{Identify: &pb.Identify{}}}); !resp.GetIdentity().GetTapFilters() {
		t.Fatalf("identify: %+v", resp.GetIdentity())
	}
	if resp, _ := h.netCall(t, &pb.Request{Verb: &pb.Request_TapEnsure{TapEnsure: er}}); resp.GetStatus() != pb.Status_OK ||
		!resp.GetTap().GetFilter().GetIntact() || resp.GetTap().GetFilter().GetActive() {
		t.Fatalf("ensure: %v %s %+v", resp.GetStatus(), resp.GetReason(), resp.GetTap().GetFilter())
	}
	bad := strictFilter(a)
	bad.Addresses = [][]byte{{1, 2, 3}}
	resp, _ := h.netCall(t, &pb.Request{Verb: &pb.Request_TapSetState{TapSetState: filterUpReq(a, bad)}})
	if resp.GetStatus() != pb.Status_BAD_REQUEST || resp.GetReason() != role.ReasonFilter {
		t.Fatalf("malformed filter: %v %s", resp.GetStatus(), resp.GetReason())
	}
	if resp, _ := h.netCall(t, &pb.Request{Verb: &pb.Request_TapSetState{TapSetState: filterUpReq(a, strictFilter(a))}}); resp.GetStatus() != pb.Status_OK ||
		!resp.GetTap().GetUp() || !resp.GetTap().GetFilter().GetActive() || len(resp.GetTap().GetFilter().GetAddresses()) != 2 {
		t.Fatalf("activate: %v %s %+v", resp.GetStatus(), resp.GetReason(), resp.GetTap().GetFilter())
	}
	resp, _ = h.netCall(t, &pb.Request{Verb: &pb.Request_TapList{TapList: &pb.TapList{}}})
	if !resp.GetTaps().GetFiltering() || len(resp.GetTaps().GetTaps()) != 1 || !resp.GetTaps().GetTaps()[0].GetFilter().GetIntact() {
		t.Fatalf("list: %+v", resp.GetTaps())
	}
}
