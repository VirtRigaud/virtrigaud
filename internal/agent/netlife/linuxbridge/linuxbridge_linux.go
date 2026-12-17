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

// Package linuxbridge is the Linux bridge backend of the agent's network
// attachment lifecycle (development builds only): one TAP per attachment,
// made, opened, set up or down and deleted by the net host helper, enslaved
// to the preconfigured bridge of its physical network.
//
// Prepare and Attach are one helper verb (TAP_ENSURE: make or re-assert the
// stamped TAP on its bridge); a prepared TAP is down. Activate sets it up,
// Deactivate down, Release deletes it. The endpoint is tap-fd: the agent
// opens the TAP's one queue through the helper (OpenEndpoint) and passes it
// to the VMM, which needs no network privilege.
//
// Segmentation: a physical network is a bridge, optionally with one access
// VLAN (for attachments without a network authorisation), further access
// VLANs an authorised attachment may be recorded with (the catalogue's), and
// an MTU. With a VLAN the helper makes each TAP exactly an access
// port of it on a VLAN-filtering bridge (its PVID, egress untagged, and no
// other VLAN: the bridge's default PVID is removed) and refuses a bridge
// that does not filter VLANs; without one it refuses a bridge that does.
// A TAP's MTU is always the bridge's; a configured MTU must be the bridge's
// and no smaller than any of its ports'. An attachment recorded with a
// segment its physical network does not permit (another MTU, a VLAN it does
// not carry, no VLAN on a bridge with VLANs) is refused (netlife.ErrSegment),
// never moved.
//
// Anti-spoofing: an attachment with a mode (MACOnly, Strict) gets a TAP the
// net helper filters with nftables (package netfilter documents the rules):
// deny-all from before it is enslaved, its allow-set made active (and read
// back) before it is set up, deny-all again once it is set down. The
// helper enforces filters only with a working nft; without one it refuses
// a filtered TAP, and FilterCapabilities reports nothing. An attachment
// without a mode is not filtered: its TAP forwards whatever the guest
// sends, on its VLAN, and Activate refuses a non-empty allow-set without a
// mode. VLAN membership isolates guests of different VLANs from one
// another at layer 2 only.
package linuxbridge

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/client"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/hostsuppb"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/netfilter"
	"github.com/projectbeskar/virtrigaud/internal/agent/netlife"
)

// Name is the backend's name.
const Name = "linuxbridge"

// Helper is the net host helper's TAP verbs (client.Client).
type Helper interface {
	EnsureTap(ctx context.Context, name, stamp string, owner uint32, bridge string, guestMAC net.HardwareAddr, seg client.TapSegment) (client.TapInfo, error)
	OpenTap(ctx context.Context, name, stamp string) (*os.File, error)
	SetTapState(ctx context.Context, name, stamp string, up bool) (client.TapInfo, error)
	ActivateTap(ctx context.Context, name, stamp string, f client.TapFilter) (client.TapInfo, error)
	DeleteTap(ctx context.Context, name, stamp string) error
	ListTaps(ctx context.Context) ([]client.TapInfo, error)
	ListTapsFiltering(ctx context.Context) ([]client.TapInfo, bool, error)
}

// filterMode maps an anti-spoofing mode to the helper's (ModeUnknown:
// none).
func filterMode(m netlife.AntiSpoof) netfilter.Mode {
	switch m {
	case netlife.AntiSpoofMACOnly:
		return netfilter.ModeMACOnly
	case netlife.AntiSpoofStrict:
		return netfilter.ModeStrict
	}
	return netfilter.ModeUnknown
}

// antiSpoof maps the helper's mode back.
func antiSpoof(m netfilter.Mode) netlife.AntiSpoof {
	switch m {
	case netfilter.ModeMACOnly:
		return netlife.AntiSpoofMACOnly
	case netfilter.ModeStrict:
		return netlife.AntiSpoofStrict
	}
	return netlife.AntiSpoofNone
}

// FilterCapabilities reports the anti-spoofing capabilities the host's net
// helper enforces now (netfilter.Capabilities, or none): it asks the helper,
// which says whether its nft passed its start check and its table can be
// read.
func (b *Backend) FilterCapabilities(ctx context.Context) []string {
	_, filtering, err := b.listTaps(ctx)
	if err != nil || !filtering {
		return nil
	}
	return append([]string(nil), netfilter.Capabilities...)
}

// ProbeFilterCapabilities is FilterCapabilities with the reason when there
// are none: nil error and no capabilities when the helper answered that it
// does not filter; an error when the list failed (wrapping
// netlife.ErrListOverflow when the helper has more TAPs than it lists, or
// netlife.ErrListUnstable when the list never held still: either leaves its
// filtering unknown).
func (b *Backend) ProbeFilterCapabilities(ctx context.Context) ([]string, error) {
	_, filtering, err := b.listTaps(ctx)
	if err != nil {
		return nil, err
	}
	if !filtering {
		return nil, nil
	}
	return append([]string(nil), netfilter.Capabilities...), nil
}

// filterObservation is what the helper's latest TAP_LIST answer said about
// its filters.
type filterObservation struct {
	filtering bool
	// at is when the call that got the answer started.
	at time.Time
	// seq orders the calls by their start.
	seq uint64
}

// listTaps lists the TAPs and keeps what the answer says about the
// helper's filters (a list that fails: not filtering; one that overflows or
// never holds still is wrapped as netlife.ErrListOverflow or
// netlife.ErrListUnstable), whichever call asked
// (List, the network reconcile, CheckReadiness, FilterCapabilities). Of two
// calls that overlap, the answer of the one that started later is kept
// whatever order they end in: an older "filtering" never replaces a newer
// "not filtering".
func (b *Backend) listTaps(ctx context.Context) ([]client.TapInfo, bool, error) {
	o := &filterObservation{at: b.now(), seq: b.listSeq.Add(1)}
	taps, filtering, err := b.h.ListTapsFiltering(ctx)
	switch {
	case errors.Is(err, client.ErrTapListOverflow):
		err = fmt.Errorf("%w: %w", netlife.ErrListOverflow, err)
	case errors.Is(err, client.ErrTapListUnstable):
		err = fmt.Errorf("%w: %w", netlife.ErrListUnstable, err)
	}
	o.filtering = filtering && err == nil
	for {
		held := b.filter.Load()
		if held != nil && held.seq > o.seq && !guard.Off(guard.NetFilterLiveOrdered) {
			break
		}
		if b.filter.CompareAndSwap(held, o) {
			break
		}
	}
	return taps, o.filtering, err
}

// LiveFilterCapabilities reports the anti-spoofing capabilities from the
// helper's latest TAP_LIST answer, without asking it (it never waits):
// netfilter.Capabilities when that answer, no older than maxAge, said the
// helper filters; none otherwise (no answer yet, an older one, a failed
// list). A capability is thus withdrawn, or given back, by the first TAP_LIST
// answer that says so, not by the next network report.
func (b *Backend) LiveFilterCapabilities(maxAge time.Duration) []string {
	o := b.filter.Load()
	if o == nil || !o.filtering || b.now().Sub(o.at) > maxAge {
		return nil
	}
	return append([]string(nil), netfilter.Capabilities...)
}

// Physnet is one physical network of the host: a preconfigured bridge, the
// segment an attachment without a network authorisation gets, and the
// other access VLANs an authorised attachment may be recorded with.
type Physnet struct {
	// Bridge is the bridge's name.
	Bridge string
	// Segment is the access VLAN (or none) and the MTU (or the bridge's).
	Segment netlife.Segment
	// AccessVLANs are the further VLANs (1 to netlife.MaxVLAN) an
	// attachment may be an access port of, at the segment's MTU: the
	// VLANs of the catalogue entries the host carries on this physical
	// network. Its bridge filters VLANs.
	AccessVLANs []uint16
}

// filters reports whether the physical network's bridge filters VLANs (it
// has an access VLAN of any kind).
func (pn Physnet) filters() bool {
	return pn.Segment.AccessVLAN != 0 || len(pn.AccessVLANs) != 0
}

// permits reports whether the physical network realises an attachment
// recorded with seg: its configured segment, or one of its further access
// VLANs at its MTU. An untagged segment is never realised on a bridge that
// filters VLANs, nor a VLAN on one that does not.
func (pn Physnet) permits(seg netlife.Segment) bool {
	if seg == pn.Segment {
		return seg.AccessVLAN != 0 || !pn.filters()
	}
	if guard.Off(guard.NetAccessVLANPermitted) {
		// The mutation: any VLAN at the physical network's MTU.
		return seg.MTU == pn.Segment.MTU
	}
	return seg.MTU == pn.Segment.MTU && seg.AccessVLAN != 0 && slices.Contains(pn.AccessVLANs, seg.AccessVLAN)
}

// Backend is the Linux bridge backend.
type Backend struct {
	h Helper
	// physnets maps each physical network to its bridge and segment.
	physnets map[string]Physnet
	// filter is the helper's latest TAP_LIST answer about its filters.
	filter atomic.Pointer[filterObservation]
	// listSeq numbers the TAP_LIST calls as they start.
	listSeq atomic.Uint64
	// now is the clock (time.Now; tests set their own).
	now func() time.Time
	// verify, when set, checks that a bridge is the one the agent attached
	// to (nil error), or says why not.
	verify atomic.Pointer[BridgeVerifier]
}

// BridgeVerifier checks that the bridge named is the one the agent attached
// to: nil when it is (or does not exist at all, which the helper refuses),
// an error when it is another bridge under the same name or cannot be read.
type BridgeVerifier func(bridge string) error

// SetBridgeVerifier makes the backend check every bridge with f before it
// makes or re-asserts a TAP on it, and report a physical network not ready
// while its bridge fails the check. A nil f removes the check.
func (b *Backend) SetBridgeVerifier(f BridgeVerifier) {
	if f == nil {
		b.verify.Store(nil)
		return
	}
	b.verify.Store(&f)
}

// checkBridge runs the bridge verifier, if any.
func (b *Backend) checkBridge(bridge string) error {
	f := b.verify.Load()
	if f == nil || guard.Off(guard.NetBridgeIdentityAttach) {
		return nil
	}
	if err := (*f)(bridge); err != nil {
		return fmt.Errorf("%w: %w", netlife.ErrBridgeChanged, err)
	}
	return nil
}

var (
	_ netlife.Backend        = (*Backend)(nil)
	_ netlife.EndpointOpener = (*Backend)(nil)
)

// New returns the backend over helper h; physnets maps each physical network
// the host realises to its preconfigured bridge and segment.
func New(h Helper, physnets map[string]Physnet) (*Backend, error) {
	if h == nil || len(physnets) == 0 {
		return nil, errors.New("linuxbridge: a helper and at least one physical network are required")
	}
	m := map[string]Physnet{}
	for p, pn := range physnets {
		if !netlife.ValidPhysnet(p) || pn.Bridge == "" || netlife.ValidTapName(pn.Bridge) {
			return nil, fmt.Errorf("linuxbridge: physical network %q or its bridge is invalid", p)
		}
		if err := pn.Segment.Validate(); err != nil {
			return nil, fmt.Errorf("linuxbridge: physical network %q: %w", p, err)
		}
		seen := map[uint16]bool{}
		for _, v := range pn.AccessVLANs {
			if v < 1 || v > netlife.MaxVLAN || seen[v] {
				return nil, fmt.Errorf("linuxbridge: physical network %q: access VLAN %d is outside 1 to %d or repeated", p, v, netlife.MaxVLAN)
			}
			seen[v] = true
		}
		pn.AccessVLANs = slices.Clone(pn.AccessVLANs)
		m[p] = pn
	}
	return &Backend{h: h, physnets: m, now: time.Now}, nil
}

// Name implements netlife.Backend.
func (b *Backend) Name() string { return Name }

// Capabilities implements netlife.Backend: access segmentation when a
// physical network has a VLAN (else untagged only), the largest configured
// MTU, one queue, tap-fd endpoints, no anti-spoofing.
func (b *Backend) Capabilities() netlife.Capabilities {
	c := netlife.Capabilities{EndpointKinds: []netlife.EndpointKind{netlife.EndpointTapFD}}
	for _, pn := range b.physnets {
		if pn.filters() && len(c.Segmentation) == 0 {
			c.Segmentation = []string{netlife.SegmentationAccess}
		}
		c.MTUMax = max(c.MTUMax, pn.Segment.MTU)
	}
	return c
}

// Segment returns the configured segment of physical network physnet.
func (b *Backend) Segment(physnet string) (netlife.Segment, bool) {
	pn, ok := b.physnets[physnet]
	return pn.Segment, ok
}

// CheckReadiness implements netlife.Backend: every physical network is ready
// while the net helper answers. (Each bridge is checked by the helper at
// every TAP_ENSURE.)
func (b *Backend) CheckReadiness(ctx context.Context) []netlife.PhysnetReadiness {
	_, _, err := b.listTaps(ctx)
	var out []netlife.PhysnetReadiness
	for p, pn := range b.physnets {
		r := netlife.PhysnetReadiness{Physnet: p, Ready: err == nil}
		switch {
		case netlife.ListIncomplete(err):
			r.Reason = "the net host helper's TAP list is incomplete"
		case err != nil:
			r.Reason = "the net host helper does not answer"
		case b.checkBridge(pn.Bridge) != nil:
			r.Ready, r.Reason = false, "the bridge is not the one the agent attached to"
		}
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Physnet < out[j].Physnet })
	return out
}

// selector is the stamp of a call that names an attachment by its VM, NIC
// and binding only: the helper compares those, never the operation, so the
// operation is left zero.
func selector(id netlife.AttachmentID, binding []byte) (name, stamp string, err error) {
	name, err = netlife.TapName(id)
	if err != nil {
		return "", "", err
	}
	if len(binding) != netlife.IDLen {
		return "", "", fmt.Errorf("%w: binding identifier", netlife.ErrInvalid)
	}
	s := netlife.Stamp{VMUID: id.VMUID, NIC: id.NIC, BindingID: binding, OpID: make([]byte, netlife.IDLen)}
	return name, s.String(), nil
}

// mapErr turns a helper refusal into the lifecycle's errors.
func mapErr(err error) error {
	switch {
	case err == nil:
		return nil
	case client.IsStatus(err, pb.Status_TARGET_MISMATCH, role.ReasonStamp):
		return fmt.Errorf("%w: %w", netlife.ErrConflict, err)
	}
	return err
}

// ensure makes or re-asserts a's TAP on its bridge.
func (b *Backend) ensure(ctx context.Context, a netlife.Attachment) (client.TapInfo, error) {
	if err := a.Validate(); err != nil {
		return client.TapInfo{}, err
	}
	pn, ok := b.physnets[a.Physnet]
	if !ok {
		return client.TapInfo{}, fmt.Errorf("%w: physical network %q is not configured on this host", netlife.ErrInvalid, a.Physnet)
	}
	// The attachment's recorded segment, only when its physical network
	// permits it: never moved to another VLAN or MTU.
	seg := a.Segment
	if !pn.permits(seg) && !guard.Off(guard.NetSegmentMatch) {
		return client.TapInfo{}, fmt.Errorf("%w: recorded VLAN %d MTU %d, configured VLAN %d MTU %d and %d further access VLANs",
			netlife.ErrSegment, a.Segment.AccessVLAN, a.Segment.MTU, pn.Segment.AccessVLAN, pn.Segment.MTU, len(pn.AccessVLANs))
	}
	name, err := a.TapName()
	if err != nil {
		return client.TapInfo{}, err
	}
	// Never made or re-asserted on a bridge that is not the one attached
	// to: the helper enslaves by name.
	if err := b.checkBridge(pn.Bridge); err != nil {
		return client.TapInfo{}, err
	}
	ts := client.TapSegment{AccessVLAN: seg.AccessVLAN, MTU: seg.MTU}
	if a.AntiSpoof != netlife.AntiSpoofNone {
		ts.Filter = &client.TapFilter{Mode: filterMode(a.AntiSpoof), GuestMAC: a.MAC}
	}
	ti, err := b.h.EnsureTap(ctx, name, a.Stamp().String(), a.OwnerUID, pn.Bridge, a.MAC, ts)
	return ti, mapErr(err)
}

// Prepare implements netlife.Backend: the TAP is made (or found) stamped,
// owned by the VM's uid, on its bridge, and down.
func (b *Backend) Prepare(ctx context.Context, a netlife.Attachment) (netlife.Endpoint, error) {
	ti, err := b.ensure(ctx, a)
	if err != nil {
		return netlife.Endpoint{}, err
	}
	if ti.Up {
		if err := b.Deactivate(ctx, a.ID, a.BindingID); err != nil {
			return netlife.Endpoint{}, err
		}
	}
	return netlife.Endpoint{Kind: netlife.EndpointTapFD, TapName: ti.Name, Queues: 1}, nil
}

// Attach implements netlife.Backend: the TAP is re-asserted on its bridge.
func (b *Backend) Attach(ctx context.Context, a netlife.Attachment) error {
	_, err := b.ensure(ctx, a)
	return err
}

// OpenEndpoint implements netlife.EndpointOpener: one queue of a's TAP.
func (b *Backend) OpenEndpoint(ctx context.Context, a netlife.Attachment) ([]*os.File, error) {
	name, err := a.TapName()
	if err != nil {
		return nil, err
	}
	f, err := b.h.OpenTap(ctx, name, a.Stamp().String())
	if err != nil {
		return nil, mapErr(err)
	}
	return []*os.File{f}, nil
}

// Activate implements netlife.Backend. Without a mode the allow-set must
// be empty (nothing is enforced) and the TAP is set up. With a mode the
// helper makes the TAP's filter active with the allow-set (exactly one
// MAC, single addresses, Strict only) and sets it up only once the filter
// is read back as asked; a TAP whose filter cannot be made active is not
// set up.
func (b *Backend) Activate(ctx context.Context, id netlife.AttachmentID, binding []byte, allow netlife.AllowSet) error {
	name, stamp, err := selector(id, binding)
	if err != nil {
		return err
	}
	if allow.Mode == netlife.AntiSpoofNone || guard.Off(guard.NetFilterActivated) {
		if !allow.Empty() && !guard.Off(guard.NetActivateEmptyAllow) {
			return fmt.Errorf("%w: an allow-set without an anti-spoofing mode", netlife.ErrNotSupported)
		}
		ti, serr := b.h.SetTapState(ctx, name, stamp, true)
		if serr != nil {
			return mapErr(serr)
		}
		return b.checkMTU(ctx, name, stamp, ti, allow.ExpectMTU)
	}
	addrs, ok := allow.Addrs()
	switch {
	case len(allow.MACs) != 1 || !ok:
		return fmt.Errorf("%w: an allow-set needs exactly one MAC and single addresses", netlife.ErrInvalid)
	case allow.Mode == netlife.AntiSpoofMACOnly && len(addrs) != 0:
		return fmt.Errorf("%w: addresses in an allow-set of mode MACOnly", netlife.ErrInvalid)
	}
	ti, err := b.h.ActivateTap(ctx, name, stamp, client.TapFilter{Mode: filterMode(allow.Mode), GuestMAC: allow.MACs[0], Addresses: addrs})
	if err != nil {
		return mapErr(err)
	}
	return b.checkMTU(ctx, name, stamp, ti, allow.ExpectMTU)
}

// checkMTU checks the MTU read back from a TAP just set up against the
// entry's (want; 0: none recorded): a TAP that has another is set down again
// and refused (netlife.ErrSegment), so a guest never gets a link whose MTU
// differs from the one its seed and its entry say. The helper itself sets a
// TAP up only with its bridge's MTU; this is the entry's.
func (b *Backend) checkMTU(ctx context.Context, name, stamp string, ti client.TapInfo, want uint32) error {
	if want == 0 || ti.MTU == want || guard.Off(guard.NetActivateMTUChecked) {
		return nil
	}
	cause := fmt.Errorf("%w: the TAP's MTU is %d, the entry's is %d", netlife.ErrSegment, ti.MTU, want)
	if _, err := b.h.SetTapState(ctx, name, stamp, false); err != nil {
		return errors.Join(cause, fmt.Errorf("set the TAP down: %w", mapErr(err)))
	}
	return cause
}

// Deactivate implements netlife.Backend: an absent TAP forwards nothing.
func (b *Backend) Deactivate(ctx context.Context, id netlife.AttachmentID, binding []byte) error {
	name, stamp, err := selector(id, binding)
	if err != nil {
		return err
	}
	_, err = b.h.SetTapState(ctx, name, stamp, false)
	if client.IsStatus(err, pb.Status_LEAF_UNKNOWN, role.ReasonTapMissing) {
		return nil
	}
	return mapErr(err)
}

// Release implements netlife.Backend: an absent TAP is released.
func (b *Backend) Release(ctx context.Context, id netlife.AttachmentID, binding []byte) error {
	name, stamp, err := selector(id, binding)
	if err != nil {
		return err
	}
	return mapErr(b.h.DeleteTap(ctx, name, stamp))
}

// List implements netlife.Backend.
func (b *Backend) List(ctx context.Context) ([]netlife.Observed, error) {
	taps, _, err := b.listTaps(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]netlife.Observed, 0, len(taps))
	for _, t := range taps {
		o := netlife.Observed{TapName: t.Name, Stamp: t.Stamp, OwnerUID: t.OwnerUID, Master: t.Master, Up: t.Up, MAC: t.MAC,
			AccessVLAN: uint16(min(t.AccessVLAN(), netlife.MaxVLAN)), MTU: t.MTU} // #nosec G115 -- bounded by netlife.MaxVLAN
		if f := t.Filter; f != nil {
			o.Filter = &netlife.ObservedFilter{Mode: antiSpoof(f.Mode), Active: f.Active, Intact: f.Intact && f.Mode != netfilter.ModeUnknown,
				MAC: f.GuestMAC, Addresses: f.Addresses}
		}
		out = append(out, o)
	}
	return out, nil
}

// Reconcile implements netlife.Backend: List, Plan, RunPlan.
func (b *Backend) Reconcile(ctx context.Context, desired []netlife.Desired) (netlife.Report, error) {
	obs, err := b.List(ctx)
	if err != nil {
		return netlife.Report{}, fmt.Errorf("linuxbridge: list the TAPs: %w", err)
	}
	return netlife.RunPlan(ctx, b, netlife.Plan(desired, obs))
}

// String names the backend and its physical networks for logs.
func (b *Backend) String() string {
	var ps []string
	for p, pn := range b.physnets {
		s := p + "=" + pn.Bridge
		if pn.Segment.AccessVLAN != 0 {
			s += fmt.Sprintf(" vlan %d", pn.Segment.AccessVLAN)
		}
		if len(pn.AccessVLANs) != 0 {
			s += fmt.Sprintf(" +%d access vlans", len(pn.AccessVLANs))
		}
		if pn.Segment.MTU != 0 {
			s += fmt.Sprintf(" mtu %d", pn.Segment.MTU)
		}
		ps = append(ps, s)
	}
	sort.Strings(ps)
	return Name + "(" + strings.Join(ps, ",") + ")"
}
