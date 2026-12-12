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
// This backend enforces no VLAN, no MAC or IP filtering and no anti-spoofing
// yet: a TAP forwards whatever the guest sends once it is up. Activate
// therefore refuses any allow-set (netlife.ErrNotSupported) rather than
// accept one it would not enforce.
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
	EnsureTap(ctx context.Context, name, stamp string, owner uint32, bridge string, guestMAC net.HardwareAddr) (client.TapInfo, error)
	OpenTap(ctx context.Context, name, stamp string) (*os.File, error)
	SetTapState(ctx context.Context, name, stamp string, up bool) (client.TapInfo, error)
	DeleteTap(ctx context.Context, name, stamp string) error
	ListTaps(ctx context.Context) ([]client.TapInfo, error)
}

// Backend is the Linux bridge backend.
type Backend struct {
	h Helper
	// physnets maps each physical network to its bridge.
	physnets map[string]string
}

var (
	_ netlife.Backend        = (*Backend)(nil)
	_ netlife.EndpointOpener = (*Backend)(nil)
)

// New returns the backend over helper h; physnets maps each physical network
// the host realises to its preconfigured bridge.
func New(h Helper, physnets map[string]string) (*Backend, error) {
	if h == nil || len(physnets) == 0 {
		return nil, errors.New("linuxbridge: a helper and at least one physical network are required")
	}
	m := map[string]string{}
	for p, br := range physnets {
		if !netlife.ValidPhysnet(p) || br == "" || netlife.ValidTapName(br) {
			return nil, fmt.Errorf("linuxbridge: physical network %q or its bridge is invalid", p)
		}
		m[p] = br
	}
	return &Backend{h: h, physnets: m}, nil
}

// Name implements netlife.Backend.
func (b *Backend) Name() string { return Name }

// Capabilities implements netlife.Backend: untagged access, one queue, tap-fd
// endpoints, no anti-spoofing.
func (b *Backend) Capabilities() netlife.Capabilities {
	return netlife.Capabilities{EndpointKinds: []netlife.EndpointKind{netlife.EndpointTapFD}}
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
	bridge, ok := b.physnets[a.Physnet]
	if !ok {
		return client.TapInfo{}, fmt.Errorf("%w: physical network %q is not configured on this host", netlife.ErrInvalid, a.Physnet)
	}
	name, err := a.TapName()
	if err != nil {
		return client.TapInfo{}, err
	}
	ti, err := b.h.EnsureTap(ctx, name, a.Stamp().String(), a.OwnerUID, bridge, a.MAC)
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
		out = append(out, netlife.Observed{TapName: t.Name, Stamp: t.Stamp, OwnerUID: t.OwnerUID, Master: t.Master, Up: t.Up, MAC: t.MAC})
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
	for p, br := range b.physnets {
		ps = append(ps, p+"="+br)
	}
	sort.Strings(ps)
	return Name + "(" + strings.Join(ps, ",") + ")"
}
