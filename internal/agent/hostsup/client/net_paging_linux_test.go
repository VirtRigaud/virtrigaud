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

package client

import (
	"bytes"
	"context"
	"errors"
	"sort"
	"sync"
	"testing"

	pb "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/hostsuppb"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
	"github.com/projectbeskar/virtrigaud/internal/agent/netlife"
)

// listName is the i-th TAP name of the agent's shape.
func listName(i int) string {
	const alphabet = "abcdefghijklmnopqrstuvwxyz234567"
	b := []byte("aaaaaaaaaaaaa")
	for p := len(b) - 1; i > 0 && p >= 0; p-- {
		b[p] = alphabet[i%32]
		i /= 32
	}
	return netlife.TapPrefix + string(b)
}

// fakeList is a net helper that lists TAPs.
type fakeList struct {
	mu        sync.Mutex
	names     []string
	filtering bool
	// epoch is the byte the list's epoch is made of; a test changes the list
	// by changing it.
	epoch byte
	// perPage is the most TAPs a page holds (the helper's own bound).
	perPage int
	// legacy: a helper of the first protocol, which refuses the page fields
	// it does not know and answers at most 256 TAPs, with overflow.
	legacy bool
	// overflow: the helper answers overflow to a paged request.
	overflow bool
	// ignoreEpoch: the helper never answers "changed" (it pages whatever the
	// request's epoch is).
	ignoreEpoch bool
	// onPage runs before each paged answer with the number of paged
	// requests so far; it may change the list.
	onPage func(n int, f *fakeList)
	// tamper edits a page before it is answered.
	tamper func(n int, res *pb.TapListResult)
	// refuse answers every paged request with this status and reason.
	refuse *pb.Response

	pages, unpaged int
}

// counts returns the paged and unpaged requests so far.
func (f *fakeList) counts() (pages, unpaged int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.pages, f.unpaged
}

func newFakeList(n int) *fakeList {
	f := &fakeList{perPage: role.MaxTapPage, epoch: 1}
	for i := 0; i < n; i++ {
		f.names = append(f.names, listName(i))
	}
	sort.Strings(f.names)
	return f
}

// current returns the list's names and epoch now.
func (f *fakeList) current() ([]string, []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.names...), f.epochBytes()
}

func (f *fakeList) epochBytes() []byte { return bytes.Repeat([]byte{f.epoch}, role.TapListEpochLen) }

func tapOf(name string) *pb.TapInfo {
	return &pb.TapInfo{Name: name, OwnerUid: netlife.TapOwnerUID, Master: "vrtgbr0", Up: true}
}

func (f *fakeList) resp(r role.Role, req *pb.Request) *pb.Response {
	if req.GetIdentify() != nil {
		return filteringHelper(r, req)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	tl := req.GetTapList()
	if tl == nil {
		return &pb.Response{Status: pb.Status_NOT_IMPLEMENTED, Reason: role.ReasonNotImplemented}
	}
	ok := func(res *pb.TapListResult) *pb.Response {
		return &pb.Response{Status: pb.Status_OK, Result: &pb.Response_Taps{Taps: res}}
	}
	if tl.GetPageSize() == 0 {
		f.unpaged++
		res := &pb.TapListResult{Filtering: f.filtering}
		for i, n := range f.names {
			if i == 256 {
				res.Overflow = true
				break
			}
			res.Taps = append(res.Taps, tapOf(n))
		}
		return ok(res)
	}
	f.pages++
	if f.legacy {
		return &pb.Response{Status: pb.Status_BAD_REQUEST, Reason: role.ReasonDecode}
	}
	if f.refuse != nil {
		return f.refuse
	}
	if f.onPage != nil {
		f.onPage(f.pages, f)
	}
	res := &pb.TapListResult{Filtering: f.filtering, Epoch: f.epochBytes(), Total: uint32(len(f.names))} //nolint:gosec // test
	switch {
	case f.overflow:
		res.Overflow = true
		return ok(res)
	case len(tl.GetEpoch()) != 0 && !bytes.Equal(tl.GetEpoch(), res.Epoch) && !f.ignoreEpoch:
		res.Changed = true
		return ok(res)
	}
	start := sort.SearchStrings(f.names, tl.GetAfter())
	if start < len(f.names) && f.names[start] == tl.GetAfter() {
		start++
	}
	n := min(int(tl.GetPageSize()), f.perPage)
	end := min(start+n, len(f.names))
	for _, name := range f.names[start:end] {
		res.Taps = append(res.Taps, tapOf(name))
	}
	if end < len(f.names) {
		res.Next = f.names[end-1]
	}
	if f.tamper != nil {
		f.tamper(f.pages, res)
	}
	return ok(res)
}

func listClient(t *testing.T, f *fakeList) (*Client, *recorder) {
	t.Helper()
	rc := &recorder{resp: f.resp}
	c := vmClient(t, rc)
	if _, err := c.Identify(context.Background(), role.Net); err != nil {
		t.Fatal(err)
	}
	return c, rc
}

// TestClientTapListPaged: the client reads a list of any size up to the
// host maximum, in pages, every TAP once and in order, filtering taken from
// the one list; the first request asks a page and later ones carry the
// cursor and the epoch of the first answer.
func TestClientTapListPaged(t *testing.T) {
	for _, n := range []int{0, 1, 255, 256, 257, 1000, 2049, role.MaxTapList} {
		f := newFakeList(n)
		f.filtering = true
		f.perPage = 100
		c, rc := listClient(t, f)
		taps, filtering, err := c.ListTapsFiltering(context.Background())
		names, epoch := f.current()
		if err != nil || len(taps) != n || !filtering {
			t.Fatalf("%d TAPs: %d listed, filtering %v, %v", n, len(taps), filtering, err)
		}
		for i, ti := range taps {
			if ti.Name != names[i] {
				t.Fatalf("%d TAPs: TAP %d is %s, want %s", n, i, ti.Name, f.names[i])
			}
		}
		wantPages := max(1, (n+99)/100)
		if pg, up := f.counts(); pg != wantPages || up != 0 {
			t.Fatalf("%d TAPs: %d pages (want %d), %d unpaged", n, pg, wantPages, up)
		}
		rc.mu.Lock()
		reqs := rc.reqs[role.Net][1:] // the first is IDENTIFY
		rc.mu.Unlock()
		if first := reqs[0].GetTapList(); first.GetPageSize() != role.MaxTapPage || first.GetAfter() != "" || len(first.GetEpoch()) != 0 {
			t.Fatalf("%d TAPs: first request %+v", n, first)
		}
		for _, r := range reqs[1:] {
			if tl := r.GetTapList(); tl.GetAfter() == "" || !bytes.Equal(tl.GetEpoch(), epoch) {
				t.Fatalf("%d TAPs: a later request %+v", n, tl)
			}
		}
	}
}

// TestClientTapListNoLongerRefusedAt257: a host with 257 TAPs, which the
// first protocol refused as an overflow, is listed.
func TestClientTapListNoLongerRefusedAt257(t *testing.T) {
	c, _ := listClient(t, newFakeList(257))
	if taps, err := c.ListTaps(context.Background()); err != nil || len(taps) != 257 {
		t.Fatalf("%d, %v", len(taps), err)
	}
}

// TestClientTapListOverflow: a helper that has more TAPs than it lists
// answers overflow, and the client refuses the list (never a partial one).
func TestClientTapListOverflow(t *testing.T) {
	f := newFakeList(10)
	f.overflow = true
	c, _ := listClient(t, f)
	if taps, _, err := c.ListTapsFiltering(context.Background()); !errors.Is(err, ErrTapListOverflow) || taps != nil {
		t.Fatalf("%v %v", taps, err)
	}
}

// TestClientTapListChangesBetweenPages: a list that changes while it is read
// (the helper says so, or a page of another epoch comes) is read again from
// the start, and what the client returns is one list, never pages of two; one
// that never holds still is refused.
func TestClientTapListChangesBetweenPages(t *testing.T) {
	for what, ignore := range map[string]bool{"the helper says changed": false, "a page of another epoch": true} {
		f := newFakeList(500)
		f.perPage = 100
		f.ignoreEpoch = ignore
		f.onPage = func(n int, f *fakeList) {
			if n == 3 {
				// A TAP goes and another comes between two pages.
				f.names = append(f.names[:10], f.names[11:]...)
				f.names = append(f.names, listName(600))
				sort.Strings(f.names)
				f.epoch = 2
			}
		}
		c, _ := listClient(t, f)
		taps, _, err := c.ListTapsFiltering(context.Background())
		names, _ := f.current()
		if err != nil || len(taps) != 500 {
			t.Fatalf("%s: %d listed, %v", what, len(taps), err)
		}
		for i, ti := range taps {
			if ti.Name != names[i] {
				t.Fatalf("%s: TAP %d is %s: pages of two lists were mixed", what, i, ti.Name)
			}
		}

		// Never still: the epoch moves at every page.
		g := newFakeList(500)
		g.perPage = 100
		g.ignoreEpoch = ignore
		g.onPage = func(n int, f *fakeList) {
			if n > 1 {
				f.epoch = byte(n)
			}
		}
		c, _ = listClient(t, g)
		if taps, _, err := c.ListTapsFiltering(context.Background()); !errors.Is(err, ErrTapListUnstable) || taps != nil {
			t.Fatalf("%s, never still: %d listed, %v", what, len(taps), err)
		}
	}
}

// TestClientTapListFilteringFromOneList: what the helper says about its
// filtering is taken from one consistent list: a page that says another
// restarts the list, and a helper that never agrees with itself is refused.
func TestClientTapListFilteringFromOneList(t *testing.T) {
	f := newFakeList(500)
	f.perPage = 100
	f.filtering = true
	f.tamper = func(n int, res *pb.TapListResult) {
		if n == 2 {
			res.Filtering = false
		}
	}
	c, _ := listClient(t, f)
	taps, filtering, err := c.ListTapsFiltering(context.Background())
	// The first attempt's third page says "not filtering", the second
	// attempt's pages (numbered on) say what the helper does.
	if err != nil || len(taps) != 500 || !filtering {
		t.Fatalf("%d listed, filtering %v, %v", len(taps), filtering, err)
	}
	g := newFakeList(500)
	g.perPage = 100
	g.filtering = true
	g.tamper = func(n int, res *pb.TapListResult) { res.Filtering = n%2 == 1 }
	c, _ = listClient(t, g)
	if _, filtering, err := c.ListTapsFiltering(context.Background()); !errors.Is(err, ErrTapListUnstable) || filtering {
		t.Fatalf("a helper that disagrees with itself: %v %v", filtering, err)
	}
}

// TestClientTapListRefusesBadPages: pages that are not one list are refused
// as protocol errors: a TAP twice, a cursor that does not follow the page, a
// total that is not what was read, a total over the host maximum, a page
// without an epoch, a TAP of another shape, a page over the page bound.
func TestClientTapListRefusesBadPages(t *testing.T) {
	for what, tamper := range map[string]func(n int, res *pb.TapListResult){
		"a TAP twice": func(n int, res *pb.TapListResult) {
			// The total counts the repeated TAP: only its order is wrong.
			res.Total++
			if n == 2 {
				res.Taps = append([]*pb.TapInfo{res.Taps[0], res.Taps[0]}, res.Taps[1:]...)
			}
		},
		"a cursor that is not the last TAP": func(n int, res *pb.TapListResult) {
			if n == 1 {
				res.Next = res.Taps[0].GetName()
			}
		},
		"a cursor without a TAP": func(n int, res *pb.TapListResult) {
			if n == 2 {
				res.Taps = nil
			}
		},
		"fewer TAPs than the total": func(n int, res *pb.TapListResult) { res.Total += 5 },
		"more TAPs than the total":  func(n int, res *pb.TapListResult) { res.Total -= 5 },
		"a total over the maximum":  func(n int, res *pb.TapListResult) { res.Total = role.MaxTapList + 1 },
		"no epoch":                  func(n int, res *pb.TapListResult) { res.Epoch = nil },
		"a TAP of another shape": func(n int, res *pb.TapListResult) {
			if n == 2 {
				res.Taps[0].Name = "eth0"
			}
		},
	} {
		f := newFakeList(300)
		f.perPage = 100
		f.tamper = tamper
		c, _ := listClient(t, f)
		if taps, _, err := c.ListTapsFiltering(context.Background()); !errors.Is(err, ErrProtocol) || taps != nil {
			t.Errorf("%s: %d listed, %v", what, len(taps), err)
		}
	}
}

// TestClientTapListTotalFromTheFirstPage: a helper whose later pages say
// another total than its first is not believed (the total is part of the
// list the epoch names, and the TAPs read must be as many as the first
// page said).
func TestClientTapListTotalFromTheFirstPage(t *testing.T) {
	f := newFakeList(300)
	f.perPage = 100
	f.tamper = func(n int, res *pb.TapListResult) {
		if n == 3 {
			res.Total = 299
			res.Taps = res.Taps[:len(res.Taps)-1]
		}
	}
	c, _ := listClient(t, f)
	if _, err := c.ListTaps(context.Background()); !errors.Is(err, ErrProtocol) {
		t.Fatalf("%v", err)
	}
}

// TestClientTapListOlderHelper: a helper of the first protocol refuses the
// page fields it does not know; the client then lists as before, one answer,
// and remembers it until the next Identify; a list over its one answer is
// still an overflow there. A different refusal is not read as an older helper.
func TestClientTapListOlderHelper(t *testing.T) {
	f := newFakeList(40)
	f.legacy = true
	c, _ := listClient(t, f)
	for i := 0; i < 3; i++ {
		if taps, err := c.ListTaps(context.Background()); err != nil || len(taps) != 40 {
			t.Fatalf("older helper: %d, %v", len(taps), err)
		}
	}
	if pg, up := f.counts(); pg != 1 || up != 3 {
		t.Fatalf("%d paged requests, %d unpaged: the older helper was asked again", pg, up)
	}
	// A list over its one answer is an overflow, as before.
	f.mu.Lock()
	f.names = newFakeList(257).names
	f.mu.Unlock()
	if _, err := c.ListTaps(context.Background()); !errors.Is(err, ErrTapListOverflow) {
		t.Fatalf("an older helper's overflow: %v", err)
	}
	// After a new Identify the helper has been replaced: pages are asked again.
	f.mu.Lock()
	f.legacy = false
	f.mu.Unlock()
	if _, err := c.Identify(context.Background(), role.Net); err != nil {
		t.Fatal(err)
	}
	taps, err := c.ListTaps(context.Background())
	if pg, _ := f.counts(); err != nil || len(taps) != 257 || pg != 3 {
		t.Fatalf("after Identify: %d, %v, %d pages", len(taps), err, pg)
	}

	// Another refusal is an error, never a reason to list without pages.
	for _, refuse := range []*pb.Response{
		{Status: pb.Status_INTERNAL, Reason: role.ReasonInternal},
		{Status: pb.Status_BAD_REQUEST, Reason: role.ReasonInvalid},
		{Status: pb.Status_BUSY, Reason: role.ReasonRateLimited},
	} {
		g := newFakeList(5)
		g.refuse = refuse
		c, _ := listClient(t, g)
		if _, err := c.ListTaps(context.Background()); !IsStatus(err, refuse.Status, refuse.Reason) || unpagedOf(g) != 0 {
			t.Fatalf("%v: %v, %d unpaged", refuse.Status, err, unpagedOf(g))
		}
	}
}

func unpagedOf(f *fakeList) int { _, up := f.counts(); return up }
