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
	"fmt"
	"net"
	"net/netip"
	"os"

	"golang.org/x/sys/unix"

	pb "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/hostsuppb"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/wire"
	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/netfilter"
	"github.com/projectbeskar/virtrigaud/internal/agent/netlife"
)

// TapInfo is a TAP as the net role read it back.
type TapInfo struct {
	// Name is the TAP's name.
	Name string
	// Stamp is its raw stamp ("" for none).
	Stamp string
	// OwnerUID is its tun owner (netlife.TapOwnerUID; the VM's uid is in
	// the stamp).
	OwnerUID uint32
	// Master is the bridge it is enslaved to ("" for none).
	Master string
	// Up reports an administratively up TAP.
	Up bool
	// MAC is its host-side MAC.
	MAC net.HardwareAddr
	// MTU is its MTU.
	MTU uint32
	// Index is its interface index.
	Index int32
	// AddrGenMode is its IPv6 address generation mode plus one (2: none);
	// 0 when it reports no IPv6.
	AddrGenMode uint32
	// VLANs are its bridge VLANs as the kernel reports them (they act only
	// while the bridge filters VLANs).
	VLANs []TapVLAN
	// Filter is its anti-spoofing filter as read back (nil: none). Only
	// TAP_LIST reports it.
	Filter *FilterState
}

// TapFilter is a TAP's anti-spoofing filter, as asked for.
type TapFilter struct {
	// Mode is netfilter.ModeMACOnly or netfilter.ModeStrict.
	Mode netfilter.Mode
	// GuestMAC is the guest's MAC.
	GuestMAC net.HardwareAddr
	// Addresses are the authorised source addresses (Strict only).
	Addresses []netip.Addr
}

// FilterState is a TAP's filter as the helper read it back.
type FilterState struct {
	// Mode is its mode (netfilter.ModeUnknown when it cannot be read).
	Mode netfilter.Mode
	// Active: the authorised traffic passes; false: deny-all.
	Active bool
	// Intact: every object is present and exactly what its mode, MAC and
	// addresses render.
	Intact bool
	// GuestMAC is the guest MAC it lets through.
	GuestMAC net.HardwareAddr
	// Addresses are the installed authorised addresses.
	Addresses []netip.Addr
}

// wire is f as the protocol carries it.
func (f *TapFilter) wire() *pb.TapFilter {
	if f == nil {
		return nil
	}
	w := &pb.TapFilter{GuestMac: append([]byte(nil), f.GuestMAC...)}
	switch f.Mode {
	case netfilter.ModeMACOnly:
		w.Mode = pb.FilterMode_FILTER_MODE_MAC_ONLY
	case netfilter.ModeStrict:
		w.Mode = pb.FilterMode_FILTER_MODE_STRICT
	}
	for _, a := range f.Addresses {
		w.Addresses = append(w.Addresses, a.AsSlice())
	}
	return w
}

// filterState is a read-back filter state (nil: none).
func filterState(st *pb.TapFilterState) *FilterState {
	if st == nil {
		return nil
	}
	out := &FilterState{Active: st.GetActive(), Intact: st.GetIntact(), GuestMAC: append(net.HardwareAddr(nil), st.GetGuestMac()...)}
	switch st.GetMode() {
	case pb.FilterMode_FILTER_MODE_MAC_ONLY:
		out.Mode = netfilter.ModeMACOnly
	case pb.FilterMode_FILTER_MODE_STRICT:
		out.Mode = netfilter.ModeStrict
	}
	for _, raw := range st.GetAddresses() {
		a, ok := netip.AddrFromSlice(raw)
		if !ok {
			// An address that does not decode makes the state unusable.
			out.Intact = false
			continue
		}
		if len(raw) == net.IPv4len {
			a = a.Unmap()
		}
		out.Addresses = append(out.Addresses, a)
	}
	return out
}

// TapVLAN is one bridge VLAN of a TAP.
type TapVLAN struct {
	// VID is the VLAN ID.
	VID uint32
	// PVID: untagged ingress frames are classified into VID.
	PVID bool
	// Untagged: egress frames of VID leave the TAP untagged.
	Untagged bool
}

// AccessVLAN returns the TAP's VLAN when it is exactly an access port of one
// VLAN (that VLAN only, its PVID, egress untagged), else 0.
func (t TapInfo) AccessVLAN() uint32 {
	if len(t.VLANs) == 1 && t.VLANs[0].PVID && t.VLANs[0].Untagged {
		return t.VLANs[0].VID
	}
	return 0
}

// TapSegment is the segment TAP_ENSURE puts a TAP on.
type TapSegment struct {
	// AccessVLAN is the one VLAN the TAP is an access port of (0: none, on
	// a bridge that does not filter VLANs).
	AccessVLAN uint16
	// MTU is the physical network's MTU, which must be the bridge's (0: the
	// bridge's, whatever it is).
	MTU uint32
	// Filter, when set, makes the TAP a filtered one: its filter is
	// installed deny-all before it is enslaved (its Addresses are not read
	// here).
	Filter *TapFilter
}

func tapInfo(ti *pb.TapInfo) TapInfo {
	out := TapInfo{Name: ti.GetName(), Stamp: ti.GetStamp(), OwnerUID: ti.GetOwnerUid(), Master: ti.GetMaster(), Up: ti.GetUp(),
		MAC: append(net.HardwareAddr(nil), ti.GetMac()...), MTU: ti.GetMtu(), Index: ti.GetIfindex(), AddrGenMode: ti.GetAddrGenMode()}
	for _, v := range ti.GetVlans() {
		out.VLANs = append(out.VLANs, TapVLAN{VID: v.GetVid(), PVID: v.GetPvid(), Untagged: v.GetUntagged()})
	}
	out.Filter = filterState(ti.GetFilter())
	return out
}

// checkTap refuses an answer about another TAP than name, or one whose stamp
// does not own the request's.
func checkTap(ti *pb.TapInfo, name, stamp string) error {
	if ti == nil || ti.GetName() != name {
		return fmt.Errorf("host helper net: an answer about another TAP: %w", ErrProtocol)
	}
	want, err := netlife.ParseStamp(stamp)
	if err != nil {
		return err
	}
	have, err := netlife.ParseStamp(ti.GetStamp())
	if err != nil || !have.Owns(want) {
		return fmt.Errorf("host helper net: the TAP read back is not the attachment's: %w", ErrProtocol)
	}
	return nil
}

// EnsureTap asks the net role to make or re-assert the attachment's TAP:
// persistent, owned by root (netlife.TapOwnerUID), stamped with stamp (which
// names owner, the VM's uid), the host side of guestMAC,
// enslaved to bridge, on seg (an access port of seg.AccessVLAN, the MTU
// seg.MTU, both checked in the answer). A new TAP is down; an existing one
// keeps its state.
func (c *Client) EnsureTap(ctx context.Context, name, stamp string, owner uint32, bridge string, guestMAC net.HardwareAddr, seg TapSegment) (TapInfo, error) {
	if seg.Filter != nil {
		if err := c.checkFilters(); err != nil {
			return TapInfo{}, err
		}
	}
	resp, err := c.call(ctx, role.Net, &pb.Request{Verb: &pb.Request_TapEnsure{TapEnsure: &pb.TapEnsure{
		Name: name, Stamp: stamp, OwnerUid: owner, Bridge: bridge, GuestMac: guestMAC, AccessVlan: uint32(seg.AccessVLAN), Mtu: seg.MTU,
		Filter: seg.Filter.wire(),
	}}})
	if err != nil {
		return TapInfo{}, err
	}
	if err := checkTap(resp.GetTap(), name, stamp); err != nil {
		return TapInfo{}, err
	}
	ti := resp.GetTap()
	have, _ := netlife.ParseStamp(ti.GetStamp())
	if ti.GetOwnerUid() != netlife.TapOwnerUID || have.OwnerUID != owner || ti.GetMaster() != bridge {
		return TapInfo{}, fmt.Errorf("host helper net: the TAP's owner, stamped uid or bridge read back are not the requested: %w", ErrProtocol)
	}
	out := tapInfo(ti)
	// The segment read back must be the requested one: a TAP on another
	// VLAN, or with another MTU, is never used.
	if !guard.Off(guard.NetSegmentReadBack) &&
		((seg.AccessVLAN != 0 && out.AccessVLAN() != uint32(seg.AccessVLAN)) || (seg.MTU != 0 && out.MTU != seg.MTU)) {
		return TapInfo{}, fmt.Errorf("host helper net: the TAP's VLAN or MTU read back are not the requested: %w", ErrProtocol)
	}
	if seg.Filter != nil && !seg.Filter.echoed(out.Filter, false) {
		return TapInfo{}, c.unfiltered(ctx, name, stamp, out.Up)
	}
	return out, nil
}

// ErrNoTapFilters is returned for a filtered request to a net role that did
// not identify as one that understands TAP filters.
var ErrNoTapFilters = errors.New("host helper net: the helper does not say it filters TAPs")

// checkFilters refuses a filtered request before the net role identified
// as one that understands TAP filters: an older helper ignores the filter
// and would set the TAP up unfiltered.
func (c *Client) checkFilters() error {
	if c.tapFilters.Load() || guard.Off(guard.HelperNetFilterEcho) {
		return nil
	}
	return ErrNoTapFilters
}

// echoed reports the filter read back (have) as the one f asks for: intact,
// of f's mode and guest MAC and, when active is set, active with exactly
// f's addresses (otherwise deny-all, or an intact active filter that a
// TAP_ENSURE keeps).
func (f *TapFilter) echoed(have *FilterState, active bool) bool {
	if guard.Off(guard.HelperNetFilterEcho) {
		return true
	}
	if have == nil || !have.Intact || have.Mode != f.Mode || !bytes.Equal(have.GuestMAC, f.GuestMAC) {
		return false
	}
	if !active {
		return true
	}
	if !have.Active || len(have.Addresses) != len(f.Addresses) {
		return false
	}
	want := map[netip.Addr]bool{}
	for _, a := range f.Addresses {
		want[a.Unmap()] = true
	}
	for _, a := range have.Addresses {
		if !want[a.Unmap()] {
			return false
		}
	}
	return len(want) == len(f.Addresses)
}

// unfiltered answers a filtered request whose answer did not carry the
// filter asked for: the TAP is set down when it was up (best effort), and
// the answer is a protocol error.
func (c *Client) unfiltered(ctx context.Context, name, stamp string, up bool) error {
	err := fmt.Errorf("host helper net: the TAP's filter read back is not the one asked for: %w", ErrProtocol)
	if up {
		if _, derr := c.SetTapState(ctx, name, stamp, false); derr != nil {
			err = errors.Join(err, fmt.Errorf("set the TAP down: %w", derr))
		}
	}
	return err
}

// tunMajor and tunMinor are the tun clone device's numbers (misc 10, 200).
const (
	tunMajor = 10
	tunMinor = 200
)

// tapQueueFlags are the TUNGETIFF flags of a queue of an agent TAP: tap
// mode, no packet information, a virtio-net header, persistent, never
// multi-queue.
const tapQueueFlags = unix.IFF_TAP | unix.IFF_NO_PI | unix.IFF_VNET_HDR | unix.IFF_PERSIST

// tunGetIff runs TUNGETIFF on fd: the name and flags of the TAP the queue is
// attached to. A queue attached to no device answers EBADFD.
var tunGetIff = func(fd int) (string, uint16, error) {
	ifr, err := unix.NewIfreq("")
	if err != nil {
		return "", 0, err
	}
	if err := unix.IoctlIfreq(fd, unix.TUNGETIFF, ifr); err != nil {
		return "", 0, err
	}
	return ifr.Name(), ifr.Uint16(), nil
}

// checkTapQueue proves that fd is a queue attached to the TAP name: a
// character device of the tun driver (10:200) whose TUNGETIFF answers that
// name and exactly the flags of an agent TAP. A descriptor of another
// device, a queue attached to nothing (EBADFD) or to another TAP, or one
// of other flags is refused.
func checkTapQueue(fd int, name string) error {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFCHR || unix.Major(st.Rdev) != tunMajor || unix.Minor(st.Rdev) != tunMinor {
		return errors.New("not a tun descriptor")
	}
	got, flags, err := tunGetIff(fd)
	if errors.Is(err, unix.EBADFD) {
		return errors.New("the queue is attached to no TAP")
	}
	if err != nil {
		return fmt.Errorf("TUNGETIFF: %w", err)
	}
	if got != name {
		return errors.New("the queue is attached to another TAP")
	}
	if flags != tapQueueFlags {
		return fmt.Errorf("the TAP's flags %#x are not an agent TAP's", flags)
	}
	return nil
}

// OpenTap asks the net role for one queue of the attachment's TAP. The
// caller owns the file; it passes it to the VMM and closes its copy. The
// descriptor must be a tun queue attached to that very TAP, with an agent
// TAP's flags (checkTapQueue), or it is closed and refused.
func (c *Client) OpenTap(ctx context.Context, name, stamp string) (*os.File, error) {
	resp, fds, err := c.callFDs(ctx, role.Net, &pb.Request{Verb: &pb.Request_TapOpen{TapOpen: &pb.TapOpen{Name: name, Stamp: stamp}}},
		nil, role.MaxTapResponseFDs)
	if err != nil {
		return nil, err
	}
	if err := checkTap(resp.GetTap(), name, stamp); err != nil {
		wire.CloseFDs(fds)
		return nil, err
	}
	if len(fds) != 1 {
		wire.CloseFDs(fds)
		return nil, fmt.Errorf("host helper net: TAP_OPEN answered %d descriptors: %w", len(fds), ErrProtocol)
	}
	if err := checkTapQueue(fds[0], name); err != nil && !guard.Off(guard.NetTapFDChecked) {
		wire.CloseFDs(fds)
		return nil, fmt.Errorf("host helper net: the descriptor is not a queue of TAP %s (%v): %w", name, err, ErrProtocol)
	}
	return os.NewFile(uintptr(fds[0]), "tap:"+name), nil // #nosec G115 -- a descriptor
}

// SetTapState sets the attachment's TAP up (forwarding) or down.
func (c *Client) SetTapState(ctx context.Context, name, stamp string, up bool) (TapInfo, error) {
	resp, err := c.call(ctx, role.Net, &pb.Request{Verb: &pb.Request_TapSetState{TapSetState: &pb.TapSetState{Name: name, Stamp: stamp, Up: up}}})
	if err != nil {
		return TapInfo{}, err
	}
	if err := checkTap(resp.GetTap(), name, stamp); err != nil {
		return TapInfo{}, err
	}
	if resp.GetTap().GetUp() != up {
		return TapInfo{}, fmt.Errorf("host helper net: the TAP's state read back is not the requested: %w", ErrProtocol)
	}
	return tapInfo(resp.GetTap()), nil
}

// ActivateTap makes the attachment's filtered TAP's filter f active and
// sets the TAP up. The helper installs f, reads it back and sets the TAP up
// only when it is intact and the one asked for; on any failure the TAP is
// left or set down.
func (c *Client) ActivateTap(ctx context.Context, name, stamp string, f TapFilter) (TapInfo, error) {
	if err := c.checkFilters(); err != nil {
		return TapInfo{}, err
	}
	resp, err := c.call(ctx, role.Net, &pb.Request{Verb: &pb.Request_TapSetState{TapSetState: &pb.TapSetState{Name: name, Stamp: stamp,
		Up: true, Filter: f.wire()}}})
	if err != nil {
		return TapInfo{}, err
	}
	if err := checkTap(resp.GetTap(), name, stamp); err != nil {
		return TapInfo{}, err
	}
	out := tapInfo(resp.GetTap())
	if !f.echoed(out.Filter, true) {
		return TapInfo{}, c.unfiltered(ctx, name, stamp, out.Up)
	}
	if !out.Up {
		return TapInfo{}, fmt.Errorf("host helper net: the TAP's state read back is not up: %w", ErrProtocol)
	}
	return out, nil
}

// DeleteTap deletes the attachment's TAP; an absent TAP is deleted.
func (c *Client) DeleteTap(ctx context.Context, name, stamp string) error {
	_, err := c.call(ctx, role.Net, &pb.Request{Verb: &pb.Request_TapDelete{TapDelete: &pb.TapDelete{Name: name, Stamp: stamp}}})
	return err
}

// ErrTapListOverflow is a TAP list larger than the net helper lists: more
// than role.MaxTapList TAPs of the agent's shape on the host, or, from a
// helper that does not page, more than one answer holds. A TAP missing from
// it is unknown, never absent.
var ErrTapListOverflow = errors.New("host helper net: more TAPs than the helper lists")

// ErrTapListUnstable is a TAP list that changed while it was read, on every
// one of the client's attempts: no consistent list was obtained, and a TAP
// missing from the pages read is unknown, never absent.
var ErrTapListUnstable = errors.New("host helper net: the TAP list kept changing while it was read")

// tapListAttempts is how many times a list that changes while it is read is
// started again.
const tapListAttempts = 4

// maxTapListPages bounds the pages of one list: the pages of the host
// maximum of TAPs, each holding one at least, and the last.
const maxTapListPages = role.MaxTapList + 1

// ListTaps lists every TAP of the agent's shape.
func (c *Client) ListTaps(ctx context.Context) ([]TapInfo, error) {
	out, _, err := c.ListTapsFiltering(ctx)
	return out, err
}

// ListTapsFiltering lists every TAP of the agent's shape with its filter,
// and reports whether the helper enforces TAP filters now; both come from
// one consistent list. The list is read in pages of a helper that pages (up
// to role.MaxTapList TAPs); a helper that does not is read as before, one
// answer, and refuses a list over it with ErrTapListOverflow. A list that
// changes while it is read is read again, and refused with
// ErrTapListUnstable when it never holds still.
func (c *Client) ListTapsFiltering(ctx context.Context) ([]TapInfo, bool, error) {
	out, err := c.listTaps(ctx)
	if err != nil {
		return nil, false, err
	}
	return out.taps, out.filtering, nil
}

type tapList struct {
	taps      []TapInfo
	filtering bool
}

func (c *Client) listTaps(ctx context.Context) (tapList, error) {
	if c.tapListUnpaged.Load() {
		return c.listTapsUnpaged(ctx)
	}
	for attempt := 0; attempt < tapListAttempts; attempt++ {
		out, restart, err := c.listTapsPaged(ctx)
		switch {
		case err != nil && attempt == 0 && IsStatus(err, pb.Status_BAD_REQUEST, role.ReasonDecode):
			// A helper of the first protocol refuses the page fields it
			// does not know (strict decoding): it lists as before, until
			// the next Identify.
			c.tapListUnpaged.Store(true)
			return c.listTapsUnpaged(ctx)
		case err != nil:
			return tapList{}, err
		case !restart:
			return out, nil
		}
	}
	return tapList{}, ErrTapListUnstable
}

// listTapsUnpaged is the first protocol's TAP_LIST: one answer.
func (c *Client) listTapsUnpaged(ctx context.Context) (tapList, error) {
	resp, err := c.call(ctx, role.Net, &pb.Request{Verb: &pb.Request_TapList{TapList: &pb.TapList{}}})
	if err != nil {
		return tapList{}, err
	}
	res := resp.GetTaps()
	if res == nil {
		return tapList{}, fmt.Errorf("host helper net: TAP_LIST answered no list: %w", ErrProtocol)
	}
	if res.GetOverflow() {
		return tapList{}, ErrTapListOverflow
	}
	out := make([]TapInfo, 0, len(res.GetTaps()))
	for _, ti := range res.GetTaps() {
		if !netlife.ValidTapName(ti.GetName()) {
			return tapList{}, fmt.Errorf("host helper net: a listed TAP of another shape: %w", ErrProtocol)
		}
		out = append(out, tapInfo(ti))
	}
	return tapList{taps: out, filtering: res.GetFiltering()}, nil
}

// listTapsPaged reads the pages of one list. restart is true when the list
// changed between two of its pages (a page of another epoch, another word on
// the helper's filtering, or the helper's own "changed"): what was read is
// dropped, never mixed with the next attempt's.
func (c *Client) listTapsPaged(ctx context.Context) (out tapList, restart bool, err error) {
	var (
		epoch, after string
		total        uint32
		firstPage    = true
	)
	for pages := 0; ; pages++ {
		if pages >= maxTapListPages && !guard.Off(guard.ClientTapListPageBound) {
			return tapList{}, false, fmt.Errorf("host helper net: TAP_LIST has more pages than the host maximum of TAPs: %w", ErrProtocol)
		}
		resp, cerr := c.call(ctx, role.Net, &pb.Request{Verb: &pb.Request_TapList{TapList: &pb.TapList{
			PageSize: role.MaxTapPage, After: after, Epoch: []byte(epoch)}}})
		if cerr != nil {
			return tapList{}, false, cerr
		}
		res := resp.GetTaps()
		switch {
		case res == nil:
			return tapList{}, false, fmt.Errorf("host helper net: TAP_LIST answered no list: %w", ErrProtocol)
		case res.GetOverflow():
			return tapList{}, false, ErrTapListOverflow
		case len(res.GetEpoch()) != role.TapListEpochLen:
			return tapList{}, false, fmt.Errorf("host helper net: a TAP_LIST page without an epoch: %w", ErrProtocol)
		case res.GetChanged():
			if firstPage {
				return tapList{}, false, fmt.Errorf("host helper net: TAP_LIST says the list changed on its first page: %w", ErrProtocol)
			}
			return tapList{}, true, nil
		}
		if firstPage {
			epoch, total, out.filtering = string(res.GetEpoch()), res.GetTotal(), res.GetFiltering()
			if total > role.MaxTapList && !guard.Off(guard.ClientTapListTotal) {
				return tapList{}, false, fmt.Errorf("host helper net: TAP_LIST says %d TAPs, over the host maximum: %w", total, ErrProtocol)
			}
		} else {
			if string(res.GetEpoch()) != epoch && !guard.Off(guard.ClientTapListEpoch) {
				return tapList{}, true, nil
			}
			if res.GetFiltering() != out.filtering && !guard.Off(guard.ClientTapListFiltering) {
				return tapList{}, true, nil
			}
		}
		firstPage = false
		if len(res.GetTaps()) > role.MaxTapPage {
			return tapList{}, false, fmt.Errorf("host helper net: a TAP_LIST page over the page bound: %w", ErrProtocol)
		}
		last := after
		for _, ti := range res.GetTaps() {
			if !netlife.ValidTapName(ti.GetName()) {
				return tapList{}, false, fmt.Errorf("host helper net: a listed TAP of another shape: %w", ErrProtocol)
			}
			if ti.GetName() <= last && !guard.Off(guard.ClientTapListProgress) {
				return tapList{}, false, fmt.Errorf("host helper net: TAP_LIST page out of order: %w", ErrProtocol)
			}
			last = ti.GetName()
			out.taps = append(out.taps, tapInfo(ti))
		}
		if len(out.taps) > role.MaxTapList && !guard.Off(guard.ClientTapListTotal) {
			return tapList{}, false, fmt.Errorf("host helper net: TAP_LIST holds more TAPs than the host maximum: %w", ErrProtocol)
		}
		if res.GetNext() == "" {
			break
		}
		if (len(res.GetTaps()) == 0 || res.GetNext() != last) && !guard.Off(guard.ClientTapListProgress) {
			return tapList{}, false, fmt.Errorf("host helper net: TAP_LIST continues without progress: %w", ErrProtocol)
		}
		after = res.GetNext()
	}
	if uint32(len(out.taps)) != total && !guard.Off(guard.ClientTapListTotal) { // #nosec G115 -- at most role.MaxTapList, checked above
		return tapList{}, false, fmt.Errorf("host helper net: TAP_LIST read %d TAPs of %d: %w", len(out.taps), total, ErrProtocol)
	}
	return out, false, nil
}
