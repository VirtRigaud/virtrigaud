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
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"

	"golang.org/x/sys/unix"

	pb "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/hostsuppb"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
	"github.com/projectbeskar/virtrigaud/internal/agent/netfilter"
	"github.com/projectbeskar/virtrigaud/internal/agent/netlife"
)

func netAttachment(binding byte) netlife.Attachment {
	id := netlife.AttachmentID{VMUID: "0f1e2d3c-4b5a-6978-8796-a5b4c3d2e1f0", NIC: netlife.FirstNIC}
	return netlife.Attachment{ID: id, BindingID: bytes.Repeat([]byte{binding}, 16), OpID: bytes.Repeat([]byte{0xa0}, 16),
		MAC: netlife.DeriveMAC(id), Physnet: "dev", OwnerUID: 1000001}
}

// TestClientNetVerbs: every TAP verb goes to the net role; an answer about
// another TAP, or one stamped for another binding, is a protocol error.
func TestClientNetVerbs(t *testing.T) {
	a := netAttachment(1)
	name, _ := a.TapName()
	stamp := a.Stamp().String()
	var amu sync.Mutex
	answerStamp := stamp
	rc := &recorder{resp: func(r role.Role, req *pb.Request) *pb.Response {
		if r != role.Net {
			return &pb.Response{Status: pb.Status_VERB_NOT_IN_ROLE, Reason: role.ReasonVerbNotInRole}
		}
		amu.Lock()
		st := answerStamp
		amu.Unlock()
		ti := &pb.TapInfo{Name: name, Stamp: st, OwnerUid: netlife.TapOwnerUID, Master: "vrtgbr0", Up: req.GetTapSetState().GetUp()}
		switch {
		case req.GetTapList() != nil:
			return &pb.Response{Status: pb.Status_OK, Result: &pb.Response_Taps{Taps: onePage(req, ti, false)}}
		case req.GetTapDelete() != nil:
			return &pb.Response{Status: pb.Status_OK}
		}
		return &pb.Response{Status: pb.Status_OK, Result: &pb.Response_Tap{Tap: ti}}
	}}
	c := vmClient(t, rc)
	ctx := context.Background()
	ti, err := c.EnsureTap(ctx, name, stamp, a.OwnerUID, "vrtgbr0", a.MAC, TapSegment{})
	if err != nil || ti.Name != name || ti.Master != "vrtgbr0" {
		t.Fatalf("ensure: %+v %v", ti, err)
	}
	if got := rc.last(role.Net).GetTapEnsure(); got.GetBridge() != "vrtgbr0" || !bytes.Equal(got.GetGuestMac(), a.MAC) || got.GetOwnerUid() != a.OwnerUID {
		t.Errorf("request %+v", got)
	}
	if _, err := c.EnsureTap(ctx, name, stamp, a.OwnerUID, "br-other", a.MAC, TapSegment{}); !errors.Is(err, ErrProtocol) {
		t.Errorf("another bridge read back: %v", err)
	}
	if ti, err := c.SetTapState(ctx, name, stamp, true); err != nil || !ti.Up {
		t.Errorf("set: %+v %v", ti, err)
	}
	if err := c.DeleteTap(ctx, name, stamp); err != nil {
		t.Error(err)
	}
	if l, err := c.ListTaps(ctx); err != nil || len(l) != 1 {
		t.Errorf("list: %v %v", l, err)
	}
	amu.Lock()
	answerStamp = netAttachment(2).Stamp().String()
	amu.Unlock()
	if _, err := c.SetTapState(ctx, name, stamp, true); !errors.Is(err, ErrProtocol) {
		t.Errorf("an answer stamped for another binding: %v", err)
	}
}

// TestClientEnsureTapSegment: EnsureTap sends the access VLAN and the MTU,
// and refuses an answer whose TAP is not exactly an access port of that
// VLAN, or has another MTU.
func TestClientEnsureTapSegment(t *testing.T) {
	a := netAttachment(1)
	name, _ := a.TapName()
	stamp := a.Stamp().String()
	var mu sync.Mutex
	vlans, mtu := []*pb.TapVlan{{Vid: 120, Pvid: true, Untagged: true}}, uint32(9000)
	rc := &recorder{resp: func(_ role.Role, _ *pb.Request) *pb.Response {
		mu.Lock()
		defer mu.Unlock()
		return &pb.Response{Status: pb.Status_OK, Result: &pb.Response_Tap{Tap: &pb.TapInfo{Name: name, Stamp: stamp,
			OwnerUid: netlife.TapOwnerUID, Master: "vrtgbr0", Mtu: mtu, Vlans: vlans}}}
	}}
	c := vmClient(t, rc)
	ctx := context.Background()
	seg := TapSegment{AccessVLAN: 120, MTU: 9000}
	ti, err := c.EnsureTap(ctx, name, stamp, a.OwnerUID, "vrtgbr0", a.MAC, seg)
	if err != nil || ti.AccessVLAN() != 120 || ti.MTU != 9000 {
		t.Fatalf("ensure: %+v %v", ti, err)
	}
	if got := rc.last(role.Net).GetTapEnsure(); got.GetAccessVlan() != 120 || got.GetMtu() != 9000 {
		t.Errorf("request %+v", got)
	}
	for what, answer := range map[string]func(){
		"another VLAN":  func() { vlans = []*pb.TapVlan{{Vid: 130, Pvid: true, Untagged: true}} },
		"a second VLAN": func() { vlans = []*pb.TapVlan{{Vid: 120, Pvid: true, Untagged: true}, {Vid: 1}} },
		"tagged egress": func() { vlans = []*pb.TapVlan{{Vid: 120, Pvid: true}} },
		"no VLAN":       func() { vlans = nil },
		"another MTU":   func() { mtu = 1500 },
	} {
		mu.Lock()
		vlans, mtu = []*pb.TapVlan{{Vid: 120, Pvid: true, Untagged: true}}, 9000
		answer()
		mu.Unlock()
		if _, err := c.EnsureTap(ctx, name, stamp, a.OwnerUID, "vrtgbr0", a.MAC, seg); !errors.Is(err, ErrProtocol) {
			t.Errorf("%s read back: %v", what, err)
		}
	}
}

// TestClientOpenTapChecksDescriptor: a TAP_OPEN answer must carry exactly one
// tun queue; a pipe is refused and closed.
func TestClientOpenTapChecksDescriptor(t *testing.T) {
	a := netAttachment(1)
	name, _ := a.TapName()
	stamp := a.Stamp().String()
	var mu sync.Mutex
	var sendFn func() int
	setSend := func(fn func() int) { mu.Lock(); sendFn = fn; mu.Unlock() }
	send := func() int { mu.Lock(); defer mu.Unlock(); return sendFn() }
	f := startFakeFDs(t, func(r role.Role, req *pb.Request, fds []int) (*pb.Response, []int) {
		ti := &pb.TapInfo{Name: name, Stamp: stamp}
		return &pb.Response{RequestId: req.GetRequestId(), Status: pb.Status_OK, Result: &pb.Response_Tap{Tap: ti}}, []int{send()}
	})
	uid0, label := rootServer("")
	c := New(Options{Dir: f.dir, ExpectedDigest: digest, ServerUID: uid0, ServerLabel: label})
	setSend(func() int {
		var p [2]int
		if err := unix.Pipe2(p[:], unix.O_CLOEXEC); err != nil {
			t.Error(err)
			return -1
		}
		_ = unix.Close(p[1])
		return p[0]
	})
	if _, err := c.OpenTap(context.Background(), name, stamp); !errors.Is(err, ErrProtocol) {
		t.Fatalf("a pipe as a TAP queue: %v", err)
	}
	// /dev/net/tun opened without TUNSETIFF is a tun descriptor attached
	// to no TAP (TUNGETIFF answers EBADFD from the real kernel): refused.
	setSend(func() int {
		fd, err := unix.Open("/dev/net/tun", unix.O_RDWR|unix.O_CLOEXEC, 0)
		if err != nil {
			return -1
		}
		return fd
	})
	if fd := send(); fd < 0 {
		t.Skip("no /dev/net/tun here")
	} else {
		_ = unix.Close(fd)
	}
	if _, err := c.OpenTap(context.Background(), name, stamp); !errors.Is(err, ErrProtocol) {
		t.Fatalf("an unattached tun descriptor: %v", err)
	}
	// An attached queue (TUNGETIFF stubbed, as attaching needs
	// CAP_NET_ADMIN): accepted only for this TAP with an agent TAP's flags.
	orig := tunGetIff
	t.Cleanup(func() { tunGetIff = orig })
	for what, tc := range map[string]struct {
		name  string
		flags uint16
		ok    bool
	}{
		"this TAP":    {name, tapQueueFlags, true},
		"another TAP": {"vraaaaaaaaaaaaa", tapQueueFlags, false},
		"multi-queue": {name, tapQueueFlags | unix.IFF_MULTI_QUEUE, false},
		"no vnet hdr": {name, tapQueueFlags &^ unix.IFF_VNET_HDR, false},
		"tun mode":    {name, tapQueueFlags&^unix.IFF_TAP | unix.IFF_TUN, false},
		"not persist": {name, tapQueueFlags &^ unix.IFF_PERSIST, false},
	} {
		tunGetIff = func(int) (string, uint16, error) { return tc.name, tc.flags, nil }
		file, err := c.OpenTap(context.Background(), name, stamp)
		if tc.ok != (err == nil) {
			t.Errorf("%s: %v", what, err)
		}
		if file != nil {
			_ = file.Close()
		}
	}
}

// TestClientTapFilter: EnsureTap and ActivateTap carry the filter (mode,
// guest MAC, addresses) and ListTapsFiltering reports the helper's filter
// states and whether it filters.
func TestClientTapFilter(t *testing.T) {
	a := netAttachment(1)
	name, _ := a.TapName()
	stamp := a.Stamp().String()
	v4, v6 := netip.MustParseAddr("10.20.0.10"), netip.MustParseAddr("2001:db8::10")
	rc := &recorder{resp: func(r role.Role, req *pb.Request) *pb.Response {
		if req.GetIdentify() != nil {
			return filteringHelper(r, req)
		}
		ti := &pb.TapInfo{Name: name, Stamp: stamp, OwnerUid: netlife.TapOwnerUID, Master: "vrtgbr0", Up: req.GetTapSetState().GetUp()}
		active := &pb.TapFilterState{Mode: pb.FilterMode_FILTER_MODE_STRICT, Active: true, Intact: true, GuestMac: a.MAC,
			Addresses: [][]byte{v4.AsSlice(), v6.AsSlice()}}
		switch {
		case req.GetTapList() != nil:
			ti.Filter = active
			return &pb.Response{Status: pb.Status_OK, Result: &pb.Response_Taps{Taps: onePage(req, ti, true)}}
		case req.GetTapEnsure() != nil:
			ti.Filter = &pb.TapFilterState{Mode: pb.FilterMode_FILTER_MODE_STRICT, Intact: true, GuestMac: a.MAC}
		case req.GetTapSetState().GetUp():
			ti.Filter = active
		}
		return &pb.Response{Status: pb.Status_OK, Result: &pb.Response_Tap{Tap: ti}}
	}}
	c := vmClient(t, rc)
	ctx := context.Background()
	if _, err := c.Identify(ctx, role.Net); err != nil {
		t.Fatal(err)
	}
	f := &TapFilter{Mode: netfilter.ModeStrict, GuestMAC: a.MAC, Addresses: []netip.Addr{v4, v6}}
	if _, err := c.EnsureTap(ctx, name, stamp, a.OwnerUID, "vrtgbr0", a.MAC, TapSegment{Filter: f}); err != nil {
		t.Fatal(err)
	}
	if got := rc.last(role.Net).GetTapEnsure().GetFilter(); got.GetMode() != pb.FilterMode_FILTER_MODE_STRICT || !bytes.Equal(got.GetGuestMac(), a.MAC) {
		t.Errorf("ensure filter %+v", got)
	}
	if _, err := c.ActivateTap(ctx, name, stamp, *f); err != nil {
		t.Fatal(err)
	}
	got := rc.last(role.Net).GetTapSetState()
	if !got.GetUp() || len(got.GetFilter().GetAddresses()) != 2 || len(got.GetFilter().GetAddresses()[0]) != 4 {
		t.Errorf("activate request %+v", got)
	}
	l, filtering, err := c.ListTapsFiltering(ctx)
	if err != nil || !filtering || len(l) != 1 || l[0].Filter == nil || !l[0].Filter.Intact || l[0].Filter.Mode != netfilter.ModeStrict ||
		len(l[0].Filter.Addresses) != 2 || l[0].Filter.Addresses[0] != v4 {
		t.Errorf("list: %+v %v %v", l, filtering, err)
	}
}

// filteringHelper answers IDENTIFY as a net role that filters TAPs.
func filteringHelper(r role.Role, req *pb.Request) *pb.Response {
	resp := honest(r, req)
	resp.GetIdentity().TapFilters = true
	return resp
}

// TestClientTapFilterOlderHelper: a filtered request is never sent to a net
// role that did not identify as one that understands TAP filters (an older
// helper ignores the filter fields and would set the TAP up unfiltered);
// an answer without the filter asked for (an older helper swapped in after
// the agent identified it, or a filter that is not the one asked for) is
// refused and the TAP set down. Before, the client sent the filter to any
// helper and accepted any answer that was up.
func TestClientTapFilterOlderHelper(t *testing.T) {
	a := netAttachment(1)
	name, _ := a.TapName()
	stamp := a.Stamp().String()
	v4 := netip.MustParseAddr("10.20.0.10")
	// The fake helper answers on its own goroutine.
	var echo atomic.Pointer[pb.TapFilterState]
	var says atomic.Bool
	rc := &recorder{resp: func(r role.Role, req *pb.Request) *pb.Response {
		if req.GetIdentify() != nil {
			if says.Load() {
				return filteringHelper(r, req)
			}
			return honest(r, req)
		}
		ti := &pb.TapInfo{Name: name, Stamp: stamp, OwnerUid: netlife.TapOwnerUID, Master: "vrtgbr0", Up: req.GetTapSetState().GetUp(),
			Filter: echo.Load()}
		return &pb.Response{Status: pb.Status_OK, Result: &pb.Response_Tap{Tap: ti}}
	}}
	c := vmClient(t, rc)
	ctx := context.Background()
	f := TapFilter{Mode: netfilter.ModeStrict, GuestMAC: a.MAC, Addresses: []netip.Addr{v4}}
	sent := func() int {
		rc.mu.Lock()
		defer rc.mu.Unlock()
		return len(rc.reqs[role.Net])
	}
	// Not identified, then identified without the feature: nothing sent.
	if _, err := c.ActivateTap(ctx, name, stamp, f); !errors.Is(err, ErrNoTapFilters) || sent() != 0 {
		t.Fatalf("before Identify: %v, %d sent", err, sent())
	}
	if _, err := c.Identify(ctx, role.Net); err != nil {
		t.Fatal(err)
	}
	if _, err := c.EnsureTap(ctx, name, stamp, a.OwnerUID, "vrtgbr0", a.MAC, TapSegment{Filter: &f}); !errors.Is(err, ErrNoTapFilters) || sent() != 1 {
		t.Fatalf("an older helper: %v, %d sent", err, sent())
	}
	says.Store(true)
	if _, err := c.Identify(ctx, role.Net); err != nil {
		t.Fatal(err)
	}
	for what, st := range map[string]*pb.TapFilterState{
		"no filter answered": nil,
		"not intact":         {Mode: pb.FilterMode_FILTER_MODE_STRICT, Active: true, GuestMac: a.MAC, Addresses: [][]byte{v4.AsSlice()}},
		"deny-all":           {Mode: pb.FilterMode_FILTER_MODE_STRICT, Intact: true, GuestMac: a.MAC},
		"another mode":       {Mode: pb.FilterMode_FILTER_MODE_MAC_ONLY, Active: true, Intact: true, GuestMac: a.MAC},
		"another address": {Mode: pb.FilterMode_FILTER_MODE_STRICT, Active: true, Intact: true, GuestMac: a.MAC,
			Addresses: [][]byte{netip.MustParseAddr("10.20.0.11").AsSlice()}},
	} {
		echo.Store(st)
		before := sent()
		if _, err := c.ActivateTap(ctx, name, stamp, f); !errors.Is(err, ErrProtocol) {
			t.Errorf("%s: %v", what, err)
		}
		if sent() != before+2 || rc.last(role.Net).GetTapSetState().GetUp() || rc.last(role.Net).GetTapSetState() == nil {
			t.Errorf("%s: the TAP was not set down after the answer", what)
		}
	}
	echo.Store(&pb.TapFilterState{Mode: pb.FilterMode_FILTER_MODE_STRICT, Active: true, Intact: true, GuestMac: a.MAC, Addresses: [][]byte{v4.AsSlice()}})
	if _, err := c.ActivateTap(ctx, name, stamp, f); err != nil {
		t.Fatal(err)
	}
	echo.Store(nil)
	if _, err := c.EnsureTap(ctx, name, stamp, a.OwnerUID, "vrtgbr0", a.MAC, TapSegment{Filter: &f}); !errors.Is(err, ErrProtocol) {
		t.Fatalf("ensure without the filter answered: %v", err)
	}
}

// onePage answers a TAP_LIST with the one TAP ti: a paged request gets the
// one page of a one-TAP list, an unpaged one the first protocol's answer.
func onePage(req *pb.Request, ti *pb.TapInfo, filtering bool) *pb.TapListResult {
	if req.GetTapList().GetPageSize() == 0 {
		return &pb.TapListResult{Taps: []*pb.TapInfo{ti}, Filtering: filtering}
	}
	return &pb.TapListResult{Taps: []*pb.TapInfo{ti}, Filtering: filtering, Total: 1, Epoch: bytes.Repeat([]byte{9}, role.TapListEpochLen)}
}
