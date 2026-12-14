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
// VLAN and an MTU. With a VLAN the helper makes each TAP exactly an access
// port of it on a VLAN-filtering bridge (its PVID, egress untagged, and no
// other VLAN: the bridge's default PVID is removed) and refuses a bridge
// that does not filter VLANs; without one it refuses a bridge that does.
// A TAP's MTU is always the bridge's; a configured MTU must be the bridge's
// and no smaller than any of its ports'. An attachment recorded with another
// segment than its physical network's is refused (netlife.ErrSegment), never
// moved.
//
// This backend enforces no MAC or IP filtering and no anti-spoofing yet: a
// TAP forwards whatever the guest sends once it is up, on its VLAN.
// Activate therefore refuses any allow-set (netlife.ErrNotSupported) rather
// than accept one it would not enforce. VLAN membership isolates guests of
// different VLANs from one another at layer 2 only; it does not stop a
// guest of a VLAN from spoofing another guest of that VLAN.
package linuxbridge

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"sort"
	"strings"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/client"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/hostsuppb"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/netlife"
)

// Name is the backend's name.
const Name = "linuxbridge"

// Helper is the net host helper's TAP verbs (client.Client).
type Helper interface {
	EnsureTap(ctx context.Context, name, stamp string, owner uint32, bridge string, guestMAC net.HardwareAddr, seg client.TapSegment) (client.TapInfo, error)
	OpenTap(ctx context.Context, name, stamp string) (*os.File, error)
	SetTapState(ctx context.Context, name, stamp string, up bool) (client.TapInfo, error)
	DeleteTap(ctx context.Context, name, stamp string) error
	ListTaps(ctx context.Context) ([]client.TapInfo, error)
}

// Physnet is one physical network of the host: a preconfigured bridge and
// the segment every attachment on it gets.
type Physnet struct {
	// Bridge is the bridge's name.
	Bridge string
	// Segment is the access VLAN (or none) and the MTU (or the bridge's).
	Segment netlife.Segment
}

// Backend is the Linux bridge backend.
type Backend struct {
	h Helper
	// physnets maps each physical network to its bridge and segment.
	physnets map[string]Physnet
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
		m[p] = pn
	}
	return &Backend{h: h, physnets: m}, nil
}

// Name implements netlife.Backend.
func (b *Backend) Name() string { return Name }

// Capabilities implements netlife.Backend: access segmentation when a
// physical network has a VLAN (else untagged only), the largest configured
// MTU, one queue, tap-fd endpoints, no anti-spoofing.
func (b *Backend) Capabilities() netlife.Capabilities {
	c := netlife.Capabilities{EndpointKinds: []netlife.EndpointKind{netlife.EndpointTapFD}}
	for _, pn := range b.physnets {
		if pn.Segment.AccessVLAN != 0 && len(c.Segmentation) == 0 {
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
	_, err := b.h.ListTaps(ctx)
	var out []netlife.PhysnetReadiness
	for p := range b.physnets {
		r := netlife.PhysnetReadiness{Physnet: p, Ready: err == nil}
		if err != nil {
			r.Reason = "the net host helper does not answer"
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
	seg := pn.Segment
	if a.Segment != seg {
		if !guard.Off(guard.NetSegmentMatch) {
			return client.TapInfo{}, fmt.Errorf("%w: recorded VLAN %d MTU %d, configured VLAN %d MTU %d", netlife.ErrSegment,
				a.Segment.AccessVLAN, a.Segment.MTU, seg.AccessVLAN, seg.MTU)
		}
		seg = a.Segment
	}
	name, err := a.TapName()
	if err != nil {
		return client.TapInfo{}, err
	}
	ti, err := b.h.EnsureTap(ctx, name, a.Stamp().String(), a.OwnerUID, pn.Bridge, a.MAC,
		client.TapSegment{AccessVLAN: seg.AccessVLAN, MTU: seg.MTU})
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

// Activate implements netlife.Backend. No allow-set is enforced by this
// backend, so a non-empty one is refused.
func (b *Backend) Activate(ctx context.Context, id netlife.AttachmentID, binding []byte, allow netlife.AllowSet) error {
	if !allow.Empty() && !guard.Off(guard.NetActivateEmptyAllow) {
		return fmt.Errorf("%w: the Linux bridge backend enforces no allow-set yet", netlife.ErrNotSupported)
	}
	name, stamp, err := selector(id, binding)
	if err != nil {
		return err
	}
	_, err = b.h.SetTapState(ctx, name, stamp, true)
	return mapErr(err)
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
	taps, err := b.h.ListTaps(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]netlife.Observed, 0, len(taps))
	for _, t := range taps {
		out = append(out, netlife.Observed{TapName: t.Name, Stamp: t.Stamp, OwnerUID: t.OwnerUID, Master: t.Master, Up: t.Up, MAC: t.MAC,
			AccessVLAN: uint16(min(t.AccessVLAN(), netlife.MaxVLAN)), MTU: t.MTU}) // #nosec G115 -- bounded by netlife.MaxVLAN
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
		if pn.Segment.MTU != 0 {
			s += fmt.Sprintf(" mtu %d", pn.Segment.MTU)
		}
		ps = append(ps, s)
	}
	sort.Strings(ps)
	return Name + "(" + strings.Join(ps, ",") + ")"
}
