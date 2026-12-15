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
	"strings"
	"testing"
	"time"

	pb "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/hostsuppb"
	"github.com/projectbeskar/virtrigaud/internal/agent/netfilter"
	"github.com/projectbeskar/virtrigaud/internal/agent/netfilter/nfttest"
	"github.com/projectbeskar/virtrigaud/internal/agent/netlife"
)

// runningFiltered makes attachment i's TAP filtered (Strict), up and active.
func runningFiltered(t *testing.T, b *netBackend, i byte) (netlife.Attachment, string) {
	t.Helper()
	a := testAttachment(i)
	name, _ := a.TapName()
	if o := b.ensure(filteredEnsure(b, a)); o.status != pb.Status_OK {
		t.Fatal(o.err)
	}
	if o := b.setState(filterUpReq(a, strictFilter(a))); o.status != pb.Status_OK {
		t.Fatal(o.err)
	}
	return a, name
}

// listed is the TAP name as TAP_LIST answers it, and the answer's filtering.
func listed(t *testing.T, b *netBackend, name string) (*pb.TapInfo, bool) {
	t.Helper()
	o := b.list()
	if o.status != pb.Status_OK {
		t.Fatalf("list: %v %v", o.status, o.err)
	}
	for _, x := range o.list.GetTaps() {
		if x.GetName() == name {
			return x, o.list.GetFiltering()
		}
	}
	t.Fatalf("%s is not listed", name)
	return nil, false
}

// restarted is a new helper over the same host and nft.
func restarted(b *netBackend, f *fakeNet, nft *fakeNft) *netBackend {
	b2 := &netBackend{cfg: b.cfg, ops: f}
	b2.initFilters(nft)
	return b2
}

// TestFilterRestartWithoutTable: the table is flushed while the helper is
// down (nft flush ruleset at a combined restart). The restarted helper
// knows the TAP is filtered by its mark and sets it down at its start (it
// stayed up unfiltered, listed with no filter, before the mark); the agent's
// reconcile (Attach then Activate) brings it back with its filter; it is
// never set up unfiltered.
func TestFilterRestartWithoutTable(t *testing.T) {
	b, f, nft := filterBackend(t)
	a, name := runningFiltered(t, b, 1)
	f.mu.Lock()
	alias := f.ls[name].Alias
	f.mu.Unlock()
	if !strings.HasSuffix(alias, filterMarkSep+markStrict) {
		t.Errorf("the filtered TAP's alias carries no mark: %q", alias)
	}
	if ti, _ := listed(t, b, name); ti.GetStamp() != a.Stamp().String() {
		t.Fatalf("the stamp is answered with the mark: %q", ti.GetStamp())
	}
	nft.nf.Mutate(func(ts map[string]*nfttest.Table) { delete(ts, "netdev vrtg") })
	b2 := restarted(b, f, nft)
	if tapUp(f, name) {
		t.Fatal("after a restart without the table, the filtered TAP is still up unfiltered")
	}
	ti, filtering := listed(t, b2, name)
	if ti.GetUp() || ti.GetFilter() != nil || !filtering {
		t.Fatalf("listed %+v filtering=%v", ti, filtering)
	}
	if o := b2.setState(filterUpReq(a, nil)); o.status != pb.Status_TARGET_MISMATCH || tapUp(f, name) {
		t.Fatalf("a marked TAP set up without its filter: %v", o.status)
	}
	// The agent's reconcile: Attach (deny-all), then Activate.
	if o := b2.ensure(filteredEnsure(b2, a)); o.status != pb.Status_OK {
		t.Fatal(o.err)
	}
	if in := installed(t, nft, name); !in.Intact || in.Spec.Active {
		t.Fatalf("attach after the restart: %+v", in)
	}
	if o := b2.setState(filterUpReq(a, strictFilter(a))); o.status != pb.Status_OK || !tapUp(f, name) {
		t.Fatalf("activate after the restart: %v %v", o.status, o.err)
	}
	if in := installed(t, nft, name); !in.Intact || !in.Spec.Active || len(in.Spec.IPv4) != 1 {
		t.Fatalf("filter after the restart: %+v", in)
	}
	// Activate alone (the TAP known by its mark only) works too, and only
	// for the MAC the TAP was made for.
	nft.nf.Mutate(func(ts map[string]*nfttest.Table) { delete(ts, "netdev vrtg") })
	b3 := restarted(b, f, nft)
	other := strictFilter(a)
	other.GuestMac = []byte{0x02, 0x99, 0x99, 0x99, 0x99, 0x99}
	if o := b3.setState(filterUpReq(a, other)); o.status != pb.Status_TARGET_MISMATCH || tapUp(f, name) {
		t.Fatalf("activate with another MAC: %v", o.status)
	}
	if o := b3.setState(filterUpReq(a, strictFilter(a))); o.status != pb.Status_OK || !tapUp(f, name) {
		t.Fatalf("activate alone after the restart: %v %v", o.status, o.err)
	}
}

// TestFilterStartReadFailureRetries: a start whose table read fails does
// not filter (it did before), refuses to set a marked TAP up, and passes
// at a paced retry.
func TestFilterStartReadFailureRetries(t *testing.T) {
	b, f, nft := filterBackend(t)
	a, name := runningFiltered(t, b, 1)
	if o := b.setState(&pb.TapSetState{Name: name, Stamp: a.Stamp().String()}); o.status != pb.Status_OK {
		t.Fatal(o.err)
	}
	now := time.Unix(1_000_000, 0)
	nft.listFails = 2 // the read and its retry after the table is made again
	b2 := &netBackend{cfg: b.cfg, ops: f}
	b2.f.now = func() time.Time { return now }
	b2.initFilters(nft)
	if b2.filtering() {
		t.Fatal("a helper whose start read failed filters")
	}
	if o := b2.setState(filterUpReq(a, nil)); o.status != pb.Status_TARGET_MISMATCH || tapUp(f, name) {
		t.Fatalf("a marked TAP set up without its filter while the helper does not filter: %v", o.status)
	}
	nft.listFails = 2
	if _, filtering := listed(t, b2, name); filtering {
		t.Fatal("listed filtering before the retry")
	}
	if nft.listFails != 2 {
		t.Fatal("the check was retried before its delay")
	}
	nft.listFails = 0
	now = now.Add(filterRetryMax)
	if _, filtering := listed(t, b2, name); !filtering {
		t.Fatal("not filtering after a retry that passes")
	}
	if o := b2.setState(filterUpReq(a, strictFilter(a))); o.status != pb.Status_OK || !tapUp(f, name) {
		t.Fatalf("activate after the retry: %v %v", o.status, o.err)
	}
}

// TestFilterTransientReadFailure: one failed read is tried again before a
// TAP is set down (it set every filtered up TAP down before); a table
// deleted while the helper runs is made again and the filters installed
// again (ensure and activate failed until a restart before).
func TestFilterTransientReadFailure(t *testing.T) {
	b, f, nft := filterBackend(t)
	a, name := runningFiltered(t, b, 1)
	nft.listFails = 1
	if ti, filtering := listed(t, b, name); !ti.GetUp() || !filtering || !tapUp(f, name) {
		t.Fatalf("after one failed read: %+v filtering=%v", ti, filtering)
	}
	// A read that keeps failing sets the TAP down: fail closed.
	nft.listFails = 2
	if _, filtering := listed(t, b, name); filtering || tapUp(f, name) {
		t.Fatalf("a table that cannot be read: filtering=%v up=%v", filtering, tapUp(f, name))
	}
	// ... and the agent's reconcile brings it back once it reads.
	if o := b.ensure(filteredEnsure(b, a)); o.status != pb.Status_OK {
		t.Fatal(o.err)
	}
	if o := b.setState(filterUpReq(a, strictFilter(a))); o.status != pb.Status_OK || !tapUp(f, name) {
		t.Fatalf("reactivate: %v %v", o.status, o.err)
	}
	nft.nf.Mutate(func(ts map[string]*nfttest.Table) { delete(ts, "netdev vrtg") })
	ti, filtering := listed(t, b, name)
	if !filtering || !ti.GetUp() || !ti.GetFilter().GetIntact() || !ti.GetFilter().GetActive() || !tapUp(f, name) {
		t.Fatalf("after the table was deleted: %+v filtering=%v", ti, filtering)
	}
	if o := b.ensure(filteredEnsure(b, a)); o.status != pb.Status_OK {
		t.Fatalf("ensure after the table was deleted: %v %v", o.status, o.err)
	}
}

// TestFilterDigestRepairs: a rule changed with its comment and verdict
// kept (its match narrowed) is seen at the next list and installed again.
func TestFilterDigestRepairs(t *testing.T) {
	b, f, nft := filterBackend(t)
	_, name := runningFiltered(t, b, 1)
	nft.nf.Mutate(func(ts map[string]*nfttest.Table) {
		c := ts["netdev vrtg"].Chains[netfilter.ChainName(name)]
		for i, r := range c.Rules {
			if r.Comment == "mac" {
				c.Rules[i].Text = "ether saddr != 02:00:00:00:00:99 counter drop"
			}
		}
	})
	listed(t, b, name)
	c := nft.nf.Chain("netdev", "vrtg", netfilter.ChainName(name))
	for _, r := range c.Rules {
		if r.Comment == "mac" && strings.Contains(r.Text, "02:00:00:00:00:99") {
			t.Fatal("a rule changed after it was installed is kept")
		}
	}
	if !tapUp(f, name) {
		t.Fatal("the repaired TAP is down")
	}
}

// TestFilterOrphanChainOfDeletedTap: on a kernel that keeps a base chain
// after its device is deleted, the chain is deleted at the next list and a
// new TAP of the name gets deny-all, never the earlier TAP's active filter.
func TestFilterOrphanChainOfDeletedTap(t *testing.T) {
	b, f, nft := filterBackend(t)
	nft.nf.KeepBaseChains = true
	a, name := runningFiltered(t, b, 1)
	// The TAP goes behind the helper's back (or the helper stopped between
	// deleting it and its filter).
	f.mu.Lock()
	delete(f.ls, name)
	f.mu.Unlock()
	b.list()
	if c := nft.nf.Chain("netdev", "vrtg", netfilter.ChainName(name)); c != nil {
		t.Fatal("the base chain of a deleted TAP is kept")
	}
	if _, ok := b.f.filtered[name]; ok {
		t.Fatal("a deleted TAP is still known as filtered")
	}
	// A new TAP of the name while an earlier active chain is still there.
	_, _ = runningFiltered(t, b, 1)
	f.mu.Lock()
	delete(f.ls, name)
	f.mu.Unlock()
	if o := b.ensure(filteredEnsure(b, a)); o.status != pb.Status_OK {
		t.Fatal(o.err)
	}
	if in := installed(t, nft, name); in.Spec.Active {
		t.Fatalf("a new TAP got the earlier TAP's active filter: %+v", in)
	}
}

// TestFilterMarkFailure: a TAP whose mark cannot be written gets no filter
// and is not enslaved.
func TestFilterMarkFailure(t *testing.T) {
	b, f, nft := filterBackend(t)
	a := testAttachment(1)
	name, _ := a.TapName()
	f.fail["alias"] = errors.New("netlink: EPERM")
	if o := b.ensure(filteredEnsure(b, a)); o.status == pb.Status_OK {
		t.Fatal("ensured without the mark")
	}
	if c := nft.nf.Chain("netdev", "vrtg", netfilter.ChainName(name)); c != nil {
		t.Fatal("a filter was installed on an unmarked TAP")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if l := f.ls[name]; l != nil && l.Master != 0 {
		t.Fatal("an unmarked filtered TAP was enslaved")
	}
}

// TestFilterRestartCheckFailsSetsDown: the table is lost while the helper is
// down and its start check then fails (the probe, or the table read): a
// marked TAP that is up is set down at once (it stayed up unfiltered, and
// the list answered nothing about it, before), and stays down while the
// helper does not filter.
func TestFilterRestartCheckFailsSetsDown(t *testing.T) {
	for name, breakNft := range map[string]func(nft *fakeNft){
		"probe fails": func(nft *fakeNft) { nft.nf.FailNext = errors.New("nft: unknown expression") },
		"read fails":  func(nft *fakeNft) { nft.listFails = 2 },
	} {
		t.Run(name, func(t *testing.T) {
			b, f, nft := filterBackend(t)
			_, tap := runningFiltered(t, b, 1)
			nft.nf.Mutate(func(ts map[string]*nfttest.Table) { delete(ts, "netdev vrtg") })
			breakNft(nft)
			b2 := restarted(b, f, nft)
			if b2.filtering() {
				t.Fatal("the helper filters after a failed start check")
			}
			if tapUp(f, tap) {
				t.Fatal("a marked TAP is up unfiltered after a failed start check")
			}
			f.mu.Lock()
			f.ls[tap].Up = true // somebody sets it up by hand
			f.mu.Unlock()
			if ti, filtering := listed(t, b2, tap); ti.GetUp() || filtering || tapUp(f, tap) {
				t.Fatalf("while the helper does not filter: listed %+v filtering=%v", ti, filtering)
			}
		})
	}
}

// TestFilterModeMustMatchMark: after a restart, a TAP marked Strict whose
// table holds an intact active MACOnly filter (written by somebody else)
// is set down: that filter enforces less than the TAP was made for (it was
// accepted before).
func TestFilterModeMustMatchMark(t *testing.T) {
	b, f, nft := filterBackend(t)
	a, tap := runningFiltered(t, b, 1)
	script, err := netfilter.Apply(netfilter.Spec{Device: tap, Mode: netfilter.ModeMACOnly, Active: true, MAC: a.MAC})
	if err != nil {
		t.Fatal(err)
	}
	if err := nft.nf.Run(script, false); err != nil {
		t.Fatal(err)
	}
	restarted(b, f, nft)
	if tapUp(f, tap) {
		t.Fatal("a TAP marked Strict is up behind a MACOnly filter")
	}
}
