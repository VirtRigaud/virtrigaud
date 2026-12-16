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
	"bytes"
	"fmt"
	"sort"
	"testing"

	pb "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/hostsuppb"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/wire"
	"github.com/projectbeskar/virtrigaud/internal/agent/netlife"
)

// pagedTapName is the i-th TAP name of the agent's shape.
func pagedTapName(i int) string {
	const alphabet = "abcdefghijklmnopqrstuvwxyz234567"
	b := []byte("aaaaaaaaaaaaa")
	for p := len(b) - 1; i > 0 && p >= 0; p-- {
		b[p] = alphabet[i%32]
		i /= 32
	}
	return netlife.TapPrefix + string(b)
}

// pagedHost is a host with n TAPs of the agent's shape (stamped, enslaved to
// the bridge) and the net backend over it.
func pagedHost(t *testing.T, n int) (*netBackend, *fakeNet) {
	t.Helper()
	f := newFakeNet()
	stamp := testAttachment(1).Stamp().String()
	for i := 0; i < n; i++ {
		name := pagedTapName(i)
		f.ls[name] = &link{Index: int32(100 + i), Name: name, Kind: iflaInfoKindTun, MTU: 1450, Master: 2, Alias: stamp, //nolint:gosec // test indexes are small
			MAC: []byte{0x52, 0, 0, 0, byte(i >> 8), byte(i)}, //nolint:gosec // test
			Tun: tunInfo{HasOwner: true, Owner: netlife.TapOwnerUID, Type: tunTypeTap, VnetHdr: true, Persist: true}}
	}
	return &netBackend{cfg: netCfg(t), ops: f}, f
}

// readPages reads a whole list as an agent does: pages of size, each
// continuing the previous with its epoch. It returns the TAPs, the pages and
// the epoch.
func readPages(t *testing.T, b *netBackend, size uint32) (taps []*pb.TapInfo, pages []*pb.TapListResult) {
	t.Helper()
	req := &pb.TapList{PageSize: size}
	for len(pages) < 2*role.MaxTapList {
		o := b.listRequest(req)
		if o.status != pb.Status_OK {
			t.Fatalf("page %d: %v %s %v", len(pages), o.status, o.reason, o.err)
		}
		res := o.list
		// Every page is an answer the wire carries.
		if _, err := wire.EncodeResponse(&pb.Response{Status: pb.Status_OK, Result: &pb.Response_Taps{Taps: res}}); err != nil {
			t.Fatalf("page %d does not encode: %v", len(pages), err)
		}
		if res.GetChanged() || res.GetOverflow() {
			t.Fatalf("page %d: changed %v overflow %v", len(pages), res.GetChanged(), res.GetOverflow())
		}
		if len(res.GetTaps()) == 0 && res.GetNext() != "" {
			t.Fatalf("page %d: a cursor without a TAP", len(pages))
		}
		pages = append(pages, res)
		taps = append(taps, res.GetTaps()...)
		if res.GetNext() == "" {
			return taps, pages
		}
		req = &pb.TapList{PageSize: size, After: res.GetNext(), Epoch: res.GetEpoch()}
	}
	t.Fatal("the pages never ended")
	return nil, nil
}

// TestTapListPaging: any number of TAPs up to the host maximum is listed,
// name-ordered, each exactly once, in pages bounded in count and in bytes
// (every page encodes), all of one epoch; 0, 1, around the old bound of 256,
// and 1000 and more.
func TestTapListPaging(t *testing.T) {
	if role.MaxTapPage != wire.MaxResponseList {
		t.Fatalf("the page bound %d is not the response list bound %d", role.MaxTapPage, wire.MaxResponseList)
	}
	for _, n := range []int{0, 1, 255, 256, 257, 1000, 2500, role.MaxTapList} {
		b, _ := pagedHost(t, n)
		taps, pages := readPages(t, b, role.MaxTapPage)
		if len(taps) != n {
			t.Fatalf("%d TAPs: listed %d", n, len(taps))
		}
		names := make([]string, 0, len(taps))
		for _, ti := range taps {
			names = append(names, ti.GetName())
		}
		if !sort.StringsAreSorted(names) {
			t.Fatalf("%d TAPs: not in name order", n)
		}
		for i := 1; i < len(names); i++ {
			if names[i] == names[i-1] {
				t.Fatalf("%d TAPs: %s listed twice", n, names[i])
			}
		}
		for i, p := range pages {
			if len(p.GetTaps()) > role.MaxTapPage || p.GetTotal() != uint32(n) || !bytes.Equal(p.GetEpoch(), pages[0].GetEpoch()) { //nolint:gosec // test
				t.Fatalf("%d TAPs: page %d: %d TAPs, total %d", n, i, len(p.GetTaps()), p.GetTotal())
			}
		}
		if n > 256 && len(pages) < 2 {
			t.Fatalf("%d TAPs in %d page", n, len(pages))
		}
		if len(pages) > 1 && len(pages[0].GetTaps()) >= role.MaxTapPage && n > 400 {
			// A page ends at the response size bound before the count
			// bound: the stamped TAPs of this host are ~100 bytes each.
			t.Logf("%d TAPs: first page holds %d", n, len(pages[0].GetTaps()))
		}
	}
}

// TestTapListPageEndsAtResponseBound: a page of the largest size asked, over
// TAPs whose answers together exceed the response bound, is cut short (and
// the list continues), where, without the cut, the answer would not encode.
func TestTapListPageEndsAtResponseBound(t *testing.T) {
	b, _ := pagedHost(t, role.MaxTapPage)
	o := b.listRequest(&pb.TapList{PageSize: role.MaxTapPage})
	if o.status != pb.Status_OK || len(o.list.GetTaps()) == 0 || len(o.list.GetTaps()) >= role.MaxTapPage || o.list.GetNext() == "" {
		t.Fatalf("a full-size page: %v, %d TAPs, next %q", o.status, len(o.list.GetTaps()), o.list.GetNext())
	}
	if _, err := wire.EncodeResponse(&pb.Response{Status: pb.Status_OK, Result: &pb.Response_Taps{Taps: o.list}}); err != nil {
		t.Fatalf("the page does not encode: %v", err)
	}
}

// TestTapListOverflowBeyondHostMaximum: a host with more TAPs than the host
// maximum is answered overflow and no TAP, on a paged request; the maximum
// itself is listed.
func TestTapListOverflowBeyondHostMaximum(t *testing.T) {
	b, _ := pagedHost(t, role.MaxTapList+1)
	o := b.listRequest(&pb.TapList{PageSize: role.MaxTapPage})
	if o.status != pb.Status_OK || !o.list.GetOverflow() || len(o.list.GetTaps()) != 0 || o.list.GetNext() != "" {
		t.Fatalf("overflow: %v %+v", o.status, o.list)
	}
}

// TestTapListChangedBetweenPages: a page requested with the epoch of a list
// that is no longer the current one is answered "changed", with no TAP and
// the new epoch, whatever changed: a TAP added, removed, or one of them
// set up.
func TestTapListChangedBetweenPages(t *testing.T) {
	for name, change := range map[string]func(*fakeNet){
		"added":   func(f *fakeNet) { f.ls[pagedTapName(5000)] = f.ls[pagedTapName(0)].clone(5000) },
		"removed": func(f *fakeNet) { delete(f.ls, pagedTapName(700)) },
		"up":      func(f *fakeNet) { f.ls[pagedTapName(700)].Up = true },
		"master":  func(f *fakeNet) { f.ls[pagedTapName(700)].Master = 0 },
	} {
		b, f := pagedHost(t, 800)
		first := b.listRequest(&pb.TapList{PageSize: 100})
		if first.list.GetNext() == "" {
			t.Fatal("no second page")
		}
		change(f)
		next := b.listRequest(&pb.TapList{PageSize: 100, After: first.list.GetNext(), Epoch: first.list.GetEpoch()})
		if next.status != pb.Status_OK || !next.list.GetChanged() || len(next.list.GetTaps()) != 0 || next.list.GetNext() != "" ||
			bytes.Equal(next.list.GetEpoch(), first.list.GetEpoch()) || len(next.list.GetEpoch()) != role.TapListEpochLen {
			t.Errorf("%s: %v %+v", name, next.status, next.list)
		}
	}
}

// clone is a copy of the TAP link l as the i-th TAP.
func (l *link) clone(i int) *link {
	c := *l
	c.Name, c.Index = pagedTapName(i), int32(100+i) //nolint:gosec // test
	return &c
}

// TestTapListUnchangedIsContinued: a continuation with the epoch of the
// current list is a page, not "changed".
func TestTapListUnchangedIsContinued(t *testing.T) {
	b, _ := pagedHost(t, 600)
	first := b.listRequest(&pb.TapList{PageSize: 100})
	next := b.listRequest(&pb.TapList{PageSize: 100, After: first.list.GetNext(), Epoch: first.list.GetEpoch()})
	if next.list.GetChanged() || len(next.list.GetTaps()) == 0 || next.list.GetTaps()[0].GetName() <= first.list.GetNext() {
		t.Fatalf("%+v", next.list)
	}
}

// TestTapListRequestBounds: the page size, the cursor and the epoch of a
// request are bounded before anything is read: a refusal, never an
// allocation or a page.
func TestTapListRequestBounds(t *testing.T) {
	b, f := pagedHost(t, 3)
	epoch := bytes.Repeat([]byte{1}, role.TapListEpochLen)
	name := pagedTapName(1)
	for what, r := range map[string]*pb.TapList{
		"page size over the bound":     {PageSize: role.MaxTapPage + 1},
		"huge page size":               {PageSize: 1 << 31},
		"cursor not a TAP name":        {PageSize: 10, After: "eth0", Epoch: epoch},
		"cursor of another shape":      {PageSize: 10, After: name + "x", Epoch: epoch},
		"short epoch":                  {PageSize: 10, After: name, Epoch: epoch[:31]},
		"long epoch":                   {PageSize: 10, After: name, Epoch: append(bytes.Clone(epoch), 1)},
		"cursor without an epoch":      {PageSize: 10, After: name},
		"epoch without a cursor":       {PageSize: 10, Epoch: epoch},
		"cursor on an unpaged request": {After: name, Epoch: epoch},
		"epoch on an unpaged request":  {Epoch: epoch},
		"only a cursor, unpaged":       {After: name},
	} {
		f.writes = nil
		o := b.listRequest(r)
		if o.status != pb.Status_BAD_REQUEST || o.reason != role.ReasonInvalid || o.list != nil {
			t.Errorf("%s: %v %s", what, o.status, o.reason)
		}
	}
	// The same through the server, strictly decoded: the helper answers a
	// refusal and nothing else.
	c := netCfg(t)
	h := start(t, role.Net, func(o *Options) { o.Config, o.netOps = c, newFakeNet() })
	resp, _ := h.netCall(t, &pb.Request{Verb: &pb.Request_TapList{TapList: &pb.TapList{PageSize: role.MaxTapPage + 1}}})
	if resp.GetStatus() != pb.Status_BAD_REQUEST || resp.GetReason() != role.ReasonInvalid || resp.GetTaps() != nil {
		t.Errorf("through the server: %v %s", resp.GetStatus(), resp.GetReason())
	}
}

// TestTapListUnpagedUnchanged: an agent of the first protocol (an empty
// TAP_LIST) is answered as before by a helper that pages: the first answer
// of at most 256 TAPs with overflow when there are more, none of the new
// fields, so a first-protocol agent's strict decoder accepts it.
func TestTapListUnpagedUnchanged(t *testing.T) {
	for _, n := range []int{0, 5, 256, 257, 1000} {
		b, _ := pagedHost(t, n)
		o := b.listRequest(&pb.TapList{})
		res := o.list
		if o.status != pb.Status_OK || len(res.GetTaps()) != min(n, 256) || res.GetOverflow() != (n > 256) {
			t.Fatalf("%d TAPs: %v, %d listed, overflow %v", n, o.status, len(res.GetTaps()), res.GetOverflow())
		}
		if res.GetNext() != "" || len(res.GetEpoch()) != 0 || res.GetChanged() || res.GetTotal() != 0 {
			t.Fatalf("%d TAPs: the unpaged answer carries paging fields: %+v", n, res)
		}
	}
}

// TestTapListPagedThroughServer: a paged request through the server, strictly
// decoded both ways, over 300 TAPs: its pages read the whole list.
func TestTapListPagedThroughServer(t *testing.T) {
	_, f := pagedHost(t, 300)
	c := netCfg(t)
	h := start(t, role.Net, func(o *Options) { o.Config, o.netOps = c, f })
	var got int
	req := &pb.TapList{PageSize: role.MaxTapPage}
	for pages := 0; pages < 10; pages++ {
		resp, _ := h.netCall(t, &pb.Request{Verb: &pb.Request_TapList{TapList: req}})
		res := resp.GetTaps()
		if resp.GetStatus() != pb.Status_OK || res == nil || len(res.GetEpoch()) != role.TapListEpochLen {
			t.Fatalf("page %d: %v %s", pages, resp.GetStatus(), resp.GetReason())
		}
		got += len(res.GetTaps())
		if res.GetNext() == "" {
			if got != 300 {
				t.Fatalf("listed %d of 300", got)
			}
			return
		}
		req = &pb.TapList{PageSize: role.MaxTapPage, After: res.GetNext(), Epoch: res.GetEpoch()}
	}
	t.Fatal("never ended")
}

// addOtherLinks adds n links that are not TAPs of the agent's shape.
func addOtherLinks(f *fakeNet, n int) {
	for i := 0; i < n; i++ {
		name := fmt.Sprintf("veth%d", i)
		f.ls[name] = &link{Index: int32(100000 + i), Name: name, Kind: "veth", MTU: 1500, Up: true} //nolint:gosec // test indexes are small
	}
}

// TestTapListManyOtherLinks: the link dump counts every link, not only the
// agent's TAPs. A host with the TAP maximum and many other links is listed
// fully; one with more TAPs than the maximum, and many other links, is
// answered overflow.
func TestTapListManyOtherLinks(t *testing.T) {
	if rtnlMaxMessages < role.MaxTapList+role.MaxTapList/2 {
		t.Fatalf("the dump bound %d leaves no room above %d TAPs", rtnlMaxMessages, role.MaxTapList)
	}
	b, f := pagedHost(t, role.MaxTapList)
	addOtherLinks(f, 3*role.MaxTapList)
	taps, _ := readPages(t, b, role.MaxTapPage)
	if len(taps) != role.MaxTapList {
		t.Fatalf("listed %d TAPs, want %d", len(taps), role.MaxTapList)
	}
	b, f = pagedHost(t, role.MaxTapList+1)
	addOtherLinks(f, 3*role.MaxTapList)
	o := b.listRequest(&pb.TapList{PageSize: role.MaxTapPage})
	if o.status != pb.Status_OK || !o.list.GetOverflow() || len(o.list.GetTaps()) != 0 {
		t.Fatalf("overflow: %v %+v", o.status, o.list)
	}
}

// TestTapListLinkDumpTooLarge: a host whose link dump is past the dump bound
// is answered overflow and no TAP (the incomplete list callers fail closed
// on), never an internal error.
func TestTapListLinkDumpTooLarge(t *testing.T) {
	b, f := pagedHost(t, 10)
	addOtherLinks(f, rtnlMaxMessages)
	o := b.listRequest(&pb.TapList{PageSize: role.MaxTapPage})
	if o.status != pb.Status_OK || !o.list.GetOverflow() || len(o.list.GetTaps()) != 0 || o.list.GetNext() != "" {
		t.Fatalf("a dump past the bound: %v %s %v %+v", o.status, o.reason, o.err, o.list)
	}
	// The VLAN dump is bounded alike.
	b, f = pagedHost(t, 10)
	f.fail["portvlans"] = errRtnlTooMany
	o = b.listRequest(&pb.TapList{PageSize: role.MaxTapPage})
	if o.status != pb.Status_OK || !o.list.GetOverflow() {
		t.Fatalf("a VLAN dump past the bound: %v %s %v %+v", o.status, o.reason, o.err, o.list)
	}
}
