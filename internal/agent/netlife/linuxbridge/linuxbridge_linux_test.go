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

package linuxbridge

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/client"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/hostsuppb"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
	"github.com/projectbeskar/virtrigaud/internal/agent/netfilter"
	"github.com/projectbeskar/virtrigaud/internal/agent/netlife"
)

// fakeHelper is an in-memory net helper with the role's ownership rule.
type fakeHelper struct {
	taps  map[string]*client.TapInfo
	calls []string
	// segs are the segments TAP_ENSURE was asked for, by TAP.
	segs map[string]client.TapSegment
	// filtering is what TAP_LIST says about the helper's filters.
	filtering bool
	// activateErr fails ActivateTap.
	activateErr error
	// listErr fails TAP_LIST.
	listErr error
}

func newFakeHelper() *fakeHelper {
	return &fakeHelper{taps: map[string]*client.TapInfo{}, segs: map[string]client.TapSegment{}}
}

func (f *fakeHelper) owned(name, stamp string) (*client.TapInfo, error) {
	t := f.taps[name]
	if t == nil {
		return nil, nil
	}
	want, _ := netlife.ParseStamp(stamp)
	have, err := netlife.ParseStamp(t.Stamp)
	if err != nil || !have.Owns(want) {
		return nil, &client.StatusError{Status: pb.Status_TARGET_MISMATCH, Reason: role.ReasonStamp}
	}
	return t, nil
}

func (f *fakeHelper) EnsureTap(_ context.Context, name, stamp string, owner uint32, bridge string, mac net.HardwareAddr,
	seg client.TapSegment) (client.TapInfo, error) {
	f.calls = append(f.calls, "ensure "+name)
	t, err := f.owned(name, stamp)
	if err != nil {
		return client.TapInfo{}, err
	}
	if t == nil {
		t = &client.TapInfo{Name: name, Stamp: stamp, OwnerUID: owner}
		f.taps[name] = t
	}
	t.Master, t.MAC, t.MTU, t.VLANs = bridge, netlife.HostMAC(mac), seg.MTU, nil
	if seg.AccessVLAN != 0 {
		t.VLANs = []client.TapVLAN{{VID: uint32(seg.AccessVLAN), PVID: true, Untagged: true}}
	}
	f.segs[name] = seg
	if seg.Filter != nil {
		if t.Filter == nil || !t.Filter.Active || t.Filter.Mode != seg.Filter.Mode {
			t.Filter = &client.FilterState{Mode: seg.Filter.Mode, Intact: true, GuestMAC: mac}
		}
	}
	return *t, nil
}

func (f *fakeHelper) ActivateTap(_ context.Context, name, stamp string, fl client.TapFilter) (client.TapInfo, error) {
	f.calls = append(f.calls, "activate "+name)
	t, err := f.owned(name, stamp)
	if err != nil {
		return client.TapInfo{}, err
	}
	if t == nil {
		return client.TapInfo{}, &client.StatusError{Status: pb.Status_LEAF_UNKNOWN, Reason: role.ReasonTapMissing}
	}
	if t.Filter == nil {
		return client.TapInfo{}, &client.StatusError{Status: pb.Status_TARGET_MISMATCH, Reason: role.ReasonFilter}
	}
	if f.activateErr != nil {
		t.Up = false
		return client.TapInfo{}, f.activateErr
	}
	t.Filter = &client.FilterState{Mode: fl.Mode, Active: true, Intact: true, GuestMAC: fl.GuestMAC, Addresses: fl.Addresses}
	t.Up = true
	return *t, nil
}

func (f *fakeHelper) ListTapsFiltering(ctx context.Context) ([]client.TapInfo, bool, error) {
	if f.listErr != nil {
		return nil, false, f.listErr
	}
	l, err := f.ListTaps(ctx)
	return l, f.filtering, err
}

func (f *fakeHelper) OpenTap(_ context.Context, name, stamp string) (*os.File, error) {
	f.calls = append(f.calls, "open "+name)
	t, err := f.owned(name, stamp)
	if err != nil {
		return nil, err
	}
	if t == nil {
		return nil, &client.StatusError{Status: pb.Status_LEAF_UNKNOWN, Reason: role.ReasonTapMissing}
	}
	return os.Open(os.DevNull)
}

func (f *fakeHelper) SetTapState(_ context.Context, name, stamp string, up bool) (client.TapInfo, error) {
	f.calls = append(f.calls, "state "+name)
	t, err := f.owned(name, stamp)
	if err != nil {
		return client.TapInfo{}, err
	}
	if t == nil {
		return client.TapInfo{}, &client.StatusError{Status: pb.Status_LEAF_UNKNOWN, Reason: role.ReasonTapMissing}
	}
	if up && t.Filter != nil {
		return client.TapInfo{}, &client.StatusError{Status: pb.Status_TARGET_MISMATCH, Reason: role.ReasonFilter}
	}
	t.Up = up
	if !up && t.Filter != nil {
		t.Filter.Active, t.Filter.Addresses = false, nil
	}
	return *t, nil
}

func (f *fakeHelper) DeleteTap(_ context.Context, name, stamp string) error {
	f.calls = append(f.calls, "delete "+name)
	t, err := f.owned(name, stamp)
	if err != nil || t == nil {
		return err
	}
	delete(f.taps, name)
	return nil
}

func (f *fakeHelper) ListTaps(context.Context) ([]client.TapInfo, error) {
	var out []client.TapInfo
	for _, t := range f.taps {
		out = append(out, *t)
	}
	return out, nil
}

func att(vm string, binding byte) netlife.Attachment {
	id := netlife.AttachmentID{VMUID: vm, NIC: netlife.FirstNIC}
	return netlife.Attachment{ID: id, BindingID: bytes.Repeat([]byte{binding}, 16), OpID: bytes.Repeat([]byte{0xa0}, 16),
		MAC: netlife.DeriveMAC(id), Physnet: "dev", OwnerUID: 1000001}
}

const vm1 = "0f1e2d3c-4b5a-6978-8796-a5b4c3d2e1f0"

func newBackend(t *testing.T, f *fakeHelper) *Backend {
	t.Helper()
	b, err := New(f, map[string]Physnet{"dev": {Bridge: "vrtgbr0"}})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestNewRefuses(t *testing.T) {
	for _, m := range []map[string]Physnet{nil, {"Dev": {Bridge: "br0"}}, {"dev": {}}, {"dev": {Bridge: "vrabcdefghijklm"}},
		{"dev": {Bridge: "br0", Segment: netlife.Segment{AccessVLAN: 4095}}}, {"dev": {Bridge: "br0", Segment: netlife.Segment{MTU: 1000}}},
		{"dev": {Bridge: "br0", Segment: netlife.Segment{MTU: 9217}}}} {
		if _, err := New(newFakeHelper(), m); err == nil {
			t.Errorf("New(%v) accepted", m)
		}
	}
	if _, err := New(nil, map[string]Physnet{"dev": {Bridge: "br0"}}); err == nil {
		t.Error("New without a helper")
	}
}

func TestLifecycle(t *testing.T) {
	f := newFakeHelper()
	b := newBackend(t, f)
	ctx := context.Background()
	a := att(vm1, 1)
	ep, err := b.Prepare(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	name, _ := a.TapName()
	if ep.Kind != netlife.EndpointTapFD || ep.TapName != name || ep.Queues != 1 || f.taps[name].Up || f.taps[name].Master != "vrtgbr0" {
		t.Fatalf("endpoint %+v tap %+v", ep, f.taps[name])
	}
	files, err := b.OpenEndpoint(ctx, a)
	if err != nil || len(files) != 1 {
		t.Fatalf("open: %v %v", files, err)
	}
	_ = files[0].Close()
	if err := b.Activate(ctx, a.ID, a.BindingID, netlife.AllowSet{}); err != nil || !f.taps[name].Up {
		t.Fatalf("activate: %v", err)
	}
	// A re-prepare (a relaunch) leaves the TAP not forwarding.
	if _, err := b.Prepare(ctx, a); err != nil || f.taps[name].Up {
		t.Fatalf("re-prepare: %v up=%v", err, f.taps[name].Up)
	}
	if err := b.Deactivate(ctx, a.ID, a.BindingID); err != nil {
		t.Fatal(err)
	}
	if err := b.Release(ctx, a.ID, a.BindingID); err != nil || f.taps[name] != nil {
		t.Fatalf("release: %v", err)
	}
	// Absent: released and not forwarding.
	if err := b.Release(ctx, a.ID, a.BindingID); err != nil {
		t.Fatal(err)
	}
	if err := b.Deactivate(ctx, a.ID, a.BindingID); err != nil {
		t.Fatal(err)
	}
	if err := b.Activate(ctx, a.ID, a.BindingID, netlife.AllowSet{}); err == nil {
		t.Fatal("activating an absent TAP")
	}
}

func TestActivateRefusesAllowSet(t *testing.T) {
	f := newFakeHelper()
	b := newBackend(t, f)
	a := att(vm1, 1)
	if _, err := b.Prepare(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	err := b.Activate(context.Background(), a.ID, a.BindingID, netlife.AllowSet{MACs: []net.HardwareAddr{a.MAC}})
	if !errors.Is(err, netlife.ErrNotSupported) {
		t.Fatalf("activate with an allow-set: %v", err)
	}
	name, _ := a.TapName()
	if f.taps[name].Up {
		t.Fatal("a TAP was activated with an allow-set nothing enforces")
	}
}

func TestConflictsAndUnknownPhysnet(t *testing.T) {
	f := newFakeHelper()
	b := newBackend(t, f)
	ctx := context.Background()
	if _, err := b.Prepare(ctx, att(vm1, 1)); err != nil {
		t.Fatal(err)
	}
	other := att(vm1, 2)
	if _, err := b.Prepare(ctx, other); !errors.Is(err, netlife.ErrConflict) {
		t.Errorf("prepare: %v", err)
	}
	if err := b.Release(ctx, other.ID, other.BindingID); !errors.Is(err, netlife.ErrConflict) {
		t.Errorf("release: %v", err)
	}
	if _, err := b.OpenEndpoint(ctx, other); !errors.Is(err, netlife.ErrConflict) {
		t.Errorf("open: %v", err)
	}
	x := att("11111111-2222-3333-4444-555555555555", 1)
	x.Physnet = "prod"
	if _, err := b.Prepare(ctx, x); !errors.Is(err, netlife.ErrInvalid) {
		t.Errorf("an unknown physical network: %v", err)
	}
}

func TestReconcile(t *testing.T) {
	f := newFakeHelper()
	b := newBackend(t, f)
	ctx := context.Background()
	running, stopped, gone := att(vm1, 1), att("22222222-2222-2222-2222-222222222222", 1), att("33333333-3333-3333-3333-333333333333", 1)
	for _, a := range []netlife.Attachment{running, stopped} {
		if _, err := b.Prepare(ctx, a); err != nil {
			t.Fatal(err)
		}
	}
	sn, _ := stopped.TapName()
	f.taps[sn].Up = true // left forwarding by a stop the agent did not finish
	orphan := att("44444444-4444-4444-4444-444444444444", 9)
	if _, err := b.Prepare(ctx, orphan); err != nil {
		t.Fatal(err)
	}
	rep, err := b.Reconcile(ctx, []netlife.Desired{{Attachment: running, Active: true}, {Attachment: stopped}, {Attachment: gone}})
	if err != nil {
		t.Fatal(err)
	}
	rn, _ := running.TapName()
	gn, _ := gone.TapName()
	on, _ := orphan.TapName()
	if !f.taps[rn].Up || f.taps[sn].Up || f.taps[gn] == nil || f.taps[gn].Up || f.taps[on] == nil {
		t.Fatalf("taps after reconcile: %+v", f.taps)
	}
	if len(rep.Adopted) != 2 || len(rep.Recreated) != 1 || len(rep.Orphans) != 1 || len(rep.Activated) != 1 || len(rep.Deactivated) != 1 {
		t.Fatalf("report %+v", rep)
	}
	if r := b.CheckReadiness(ctx); len(r) != 1 || !r[0].Ready || r[0].Physnet != "dev" {
		t.Errorf("readiness %+v", r)
	}
}

// TestSegment: an attachment on a physical network with an access VLAN and
// an MTU asks the helper for exactly them (at Prepare and at a reconcile's
// re-assertion and re-creation); one recorded with another segment is
// refused (netlife.ErrSegment) and the helper is never asked; the
// capabilities report access segmentation and the MTU.
func TestSegment(t *testing.T) {
	f := newFakeHelper()
	seg := netlife.Segment{AccessVLAN: 120, MTU: 9000}
	b, err := New(f, map[string]Physnet{"dev": {Bridge: "vrtgbr0", Segment: seg}})
	if err != nil {
		t.Fatal(err)
	}
	if c := b.Capabilities(); len(c.Segmentation) != 1 || c.Segmentation[0] != netlife.SegmentationAccess || c.MTUMax != 9000 {
		t.Errorf("capabilities %+v", c)
	}
	if got, ok := b.Segment("dev"); !ok || got != seg {
		t.Errorf("Segment = %+v %v", got, ok)
	}
	ctx := context.Background()
	a := att(vm1, 1)
	a.Segment = seg
	name, _ := a.TapName()
	if _, err := b.Prepare(ctx, a); err != nil || f.segs[name] != (client.TapSegment{AccessVLAN: 120, MTU: 9000}) {
		t.Fatalf("prepare: %v %+v", err, f.segs[name])
	}
	if obs, err := b.List(ctx); err != nil || len(obs) != 1 || obs[0].AccessVLAN != 120 || obs[0].MTU != 9000 {
		t.Fatalf("list: %+v %v", obs, err)
	}
	// Recovery: a missing TAP is made again on the same segment; an
	// existing one has it re-asserted.
	delete(f.taps, name)
	f.segs = map[string]client.TapSegment{}
	rep, err := b.Reconcile(ctx, []netlife.Desired{{Attachment: a}})
	if err != nil || len(rep.Recreated) != 1 || f.segs[name] != (client.TapSegment{AccessVLAN: 120, MTU: 9000}) {
		t.Fatalf("recreate: %v %+v %+v", err, rep, f.segs)
	}
	f.segs = map[string]client.TapSegment{}
	if rep, err := b.Reconcile(ctx, []netlife.Desired{{Attachment: a}}); err != nil || len(rep.Adopted) != 1 || f.segs[name].AccessVLAN != 120 {
		t.Fatalf("adopt: %v %+v %+v", err, rep, f.segs)
	}
	// Another recorded segment: refused before the helper is asked.
	for _, other := range []netlife.Segment{{}, {AccessVLAN: 130, MTU: 9000}, {AccessVLAN: 120, MTU: 1500}} {
		x := a
		x.Segment = other
		f.calls = nil
		if _, err := b.Prepare(ctx, x); !errors.Is(err, netlife.ErrSegment) || len(f.calls) != 0 {
			t.Errorf("segment %+v: %v, calls %v", other, err, f.calls)
		}
		rep, err := b.Reconcile(ctx, []netlife.Desired{{Attachment: x, Active: true}})
		if err == nil || len(rep.Drift) != 1 || len(rep.Activated) != 0 {
			t.Errorf("reconcile of segment %+v: %v %+v", other, err, rep)
		}
	}
	// The untagged default reports no segmentation.
	if c := newBackend(t, newFakeHelper()).Capabilities(); len(c.Segmentation) != 0 || c.MTUMax != 0 {
		t.Errorf("untagged capabilities %+v", c)
	}
}

// TestFurtherAccessVLANs: a physical network with further access VLANs (the
// catalogue's) realises an attachment recorded with any of them, at its
// MTU, as exactly that VLAN's access port (at Prepare and at a reconcile's
// re-assertion and re-creation), several attachments on several VLANs at
// once; an attachment recorded with a VLAN it does not carry, with another
// MTU, or untagged (its bridge filters VLANs) is refused before the helper
// is asked.
func TestFurtherAccessVLANs(t *testing.T) {
	f := newFakeHelper()
	b, err := New(f, map[string]Physnet{"dev": {Bridge: "vrtgbr0", Segment: netlife.Segment{MTU: 9000}, AccessVLANs: []uint16{120, 121}}})
	if err != nil {
		t.Fatal(err)
	}
	if c := b.Capabilities(); len(c.Segmentation) != 1 || c.Segmentation[0] != netlife.SegmentationAccess {
		t.Errorf("capabilities %+v", c)
	}
	ctx := context.Background()
	a, c := att(vm1, 1), att("1f1e2d3c-4b5a-6978-8796-a5b4c3d2e1f0", 2)
	a.Segment, c.Segment = netlife.Segment{AccessVLAN: 120, MTU: 9000}, netlife.Segment{AccessVLAN: 121, MTU: 9000}
	an, _ := a.TapName()
	cn, _ := c.TapName()
	for _, x := range []netlife.Attachment{a, c} {
		if _, err := b.Prepare(ctx, x); err != nil {
			t.Fatalf("prepare %+v: %v", x.Segment, err)
		}
	}
	if f.segs[an] != (client.TapSegment{AccessVLAN: 120, MTU: 9000}) || f.segs[cn] != (client.TapSegment{AccessVLAN: 121, MTU: 9000}) {
		t.Fatalf("segments asked: %+v", f.segs)
	}
	delete(f.taps, an)
	f.segs = map[string]client.TapSegment{}
	rep, err := b.Reconcile(ctx, []netlife.Desired{{Attachment: a}, {Attachment: c}})
	if err != nil || len(rep.Recreated) != 1 || len(rep.Adopted) != 1 || f.segs[an].AccessVLAN != 120 || f.segs[cn].AccessVLAN != 121 {
		t.Fatalf("reconcile: %v %+v %+v", err, rep, f.segs)
	}
	for _, other := range []netlife.Segment{{MTU: 9000}, {AccessVLAN: 130, MTU: 9000}, {AccessVLAN: 120, MTU: 1500}, {AccessVLAN: 120}} {
		x := a
		x.Segment = other
		f.calls = nil
		if _, err := b.Prepare(ctx, x); !errors.Is(err, netlife.ErrSegment) || len(f.calls) != 0 {
			t.Errorf("segment %+v: %v, calls %v", other, err, f.calls)
		}
	}
	// A physical network's own VLAN stays realised next to further ones.
	own, err := New(newFakeHelper(), map[string]Physnet{"dev": {Bridge: "vrtgbr0", Segment: netlife.Segment{AccessVLAN: 110}, AccessVLANs: []uint16{120}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range []uint16{110, 120} {
		x := a
		x.Segment = netlife.Segment{AccessVLAN: v}
		if _, err := own.Prepare(ctx, x); err != nil {
			t.Errorf("VLAN %d: %v", v, err)
		}
	}
	for _, m := range []map[string]Physnet{{"dev": {Bridge: "br0", AccessVLANs: []uint16{0}}}, {"dev": {Bridge: "br0", AccessVLANs: []uint16{4095}}},
		{"dev": {Bridge: "br0", AccessVLANs: []uint16{5, 5}}}} {
		if _, err := New(newFakeHelper(), m); err == nil {
			t.Errorf("New(%v) accepted", m)
		}
	}
}

// TestAntiSpoof: a filtered attachment's TAP is ensured with its filter's
// mode and guest MAC, activated through its filter (never a plain set up),
// with exactly its allow-set; a malformed allow-set is refused; the
// capabilities follow the helper's filtering; List reads the filters back.
func TestAntiSpoof(t *testing.T) {
	ctx := context.Background()
	f := newFakeHelper()
	b := newBackend(t, f)
	a := att(vm1, 1)
	a.AntiSpoof = netlife.AntiSpoofStrict
	name, _ := a.TapName()
	if _, err := b.Prepare(ctx, a); err != nil {
		t.Fatal(err)
	}
	if fl := f.segs[name].Filter; fl == nil || fl.Mode != netfilter.ModeStrict || !bytes.Equal(fl.GuestMAC, a.MAC) {
		t.Fatalf("ensure filter %+v", fl)
	}
	ip := netip.MustParseAddr("10.20.0.10")
	allow := netlife.AllowSet{Mode: netlife.AntiSpoofStrict, MACs: []net.HardwareAddr{a.MAC}, Prefixes: []netip.Prefix{netip.PrefixFrom(ip, 32)}}
	for name, bad := range map[string]netlife.AllowSet{
		"two MACs":           {Mode: netlife.AntiSpoofStrict, MACs: []net.HardwareAddr{a.MAC, a.MAC}},
		"no MAC":             {Mode: netlife.AntiSpoofStrict},
		"a prefix":           {Mode: netlife.AntiSpoofStrict, MACs: []net.HardwareAddr{a.MAC}, Prefixes: []netip.Prefix{netip.MustParsePrefix("10.20.0.0/24")}},
		"MACOnly addresses":  {Mode: netlife.AntiSpoofMACOnly, MACs: []net.HardwareAddr{a.MAC}, Prefixes: allow.Prefixes},
		"no mode with a MAC": {MACs: []net.HardwareAddr{a.MAC}},
	} {
		if err := b.Activate(ctx, a.ID, a.BindingID, bad); err == nil {
			t.Errorf("%s: activated", name)
		}
	}
	if f.taps[name].Up {
		t.Fatal("a refused allow-set set the TAP up")
	}
	if err := b.Activate(ctx, a.ID, a.BindingID, allow); err != nil {
		t.Fatal(err)
	}
	tap := f.taps[name]
	if !tap.Up || tap.Filter == nil || !tap.Filter.Active || len(tap.Filter.Addresses) != 1 || tap.Filter.Addresses[0] != ip {
		t.Fatalf("activated TAP %+v filter %+v", tap, tap.Filter)
	}
	obs, err := b.List(ctx)
	if err != nil || len(obs) != 1 || !obs[0].Filter.Enforces(allow) {
		t.Fatalf("list: %+v %v", obs, err)
	}
	// The filter's activation failing leaves the TAP down.
	f.activateErr = &client.StatusError{Status: pb.Status_UNSUPPORTED_HOST, Reason: role.ReasonFilter}
	if err := b.Activate(ctx, a.ID, a.BindingID, allow); err == nil || f.taps[name].Up {
		t.Errorf("a failed activation: %v, up %v", err, f.taps[name].Up)
	}
	if c := b.FilterCapabilities(ctx); len(c) != 0 {
		t.Errorf("capabilities without helper filtering: %v", c)
	}
	f.filtering = true
	if c := b.FilterCapabilities(ctx); !slices.Equal(c, []string{"antispoof-mac", "antispoof-ipv4", "antispoof-ipv6"}) {
		t.Errorf("capabilities: %v", c)
	}
}

// TestProbeFilterCapabilities: the probe says why there are none: no error
// for a helper that does not filter, the list's error otherwise, marked
// netlife.ErrListOverflow for an overflowed list.
func TestProbeFilterCapabilities(t *testing.T) {
	ctx := context.Background()
	f := newFakeHelper()
	b := newBackend(t, f)
	if c, err := b.ProbeFilterCapabilities(ctx); err != nil || len(c) != 0 {
		t.Errorf("not filtering: %v %v", c, err)
	}
	f.filtering = true
	if c, err := b.ProbeFilterCapabilities(ctx); err != nil || !slices.Equal(c, netfilter.Capabilities) {
		t.Errorf("filtering: %v %v", c, err)
	}
	f.listErr = client.ErrTapListOverflow
	if c, err := b.ProbeFilterCapabilities(ctx); !errors.Is(err, netlife.ErrListOverflow) || len(c) != 0 {
		t.Errorf("overflow: %v %v", c, err)
	}
	f.listErr = client.ErrTapListUnstable
	if c, err := b.ProbeFilterCapabilities(ctx); !errors.Is(err, netlife.ErrListUnstable) || errors.Is(err, netlife.ErrListOverflow) || len(c) != 0 {
		t.Errorf("unstable: %v %v", c, err)
	}
	f.listErr = errors.New("gone")
	if c, err := b.ProbeFilterCapabilities(ctx); err == nil || netlife.ListIncomplete(err) || len(c) != 0 {
		t.Errorf("failed list: %v %v", c, err)
	}
}

// TestManyTapsAreNotAnOverflow: a host with more TAPs than the first
// protocol's one answer held (257, and a thousand) is listed, filters are
// probed and readiness is reported; the callers that refused at 257 do not.
func TestManyTapsAreNotAnOverflow(t *testing.T) {
	ctx := context.Background()
	for _, n := range []int{257, 1000} {
		f := newFakeHelper()
		f.filtering = true
		for i := 0; i < n; i++ {
			name := fmt.Sprintf("vr%013d", i)
			f.taps[name] = &client.TapInfo{Name: name}
		}
		b := newBackend(t, f)
		if obs, err := b.List(ctx); err != nil || len(obs) != n {
			t.Fatalf("%d TAPs: List: %d %v", n, len(obs), err)
		}
		if c, err := b.ProbeFilterCapabilities(ctx); err != nil || !slices.Equal(c, netfilter.Capabilities) {
			t.Fatalf("%d TAPs: probe: %v %v", n, c, err)
		}
		for _, r := range b.CheckReadiness(ctx) {
			if !r.Ready {
				t.Fatalf("%d TAPs: readiness %+v", n, r)
			}
		}
	}
}

// TestListIncompleteErrors: every way of listing the TAPs that gives no
// complete, consistent list is marked for every caller (List, the probe, the
// readiness check), not only for the filter probe; the readiness says why.
func TestListIncompleteErrors(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		err      error
		is       error
		reason   string
		complete bool
	}{
		{client.ErrTapListOverflow, netlife.ErrListOverflow, "the net host helper's TAP list is incomplete", false},
		{client.ErrTapListUnstable, netlife.ErrListUnstable, "the net host helper's TAP list is incomplete", false},
		{errors.New("gone"), nil, "the net host helper does not answer", true},
	} {
		f := newFakeHelper()
		f.listErr = tc.err
		b := newBackend(t, f)
		obs, err := b.List(ctx)
		if obs != nil || !errors.Is(err, tc.err) || (tc.is != nil && !errors.Is(err, tc.is)) || netlife.ListIncomplete(err) == tc.complete {
			t.Errorf("%v: List: %v %v", tc.err, obs, err)
		}
		if _, err := b.Reconcile(ctx, nil); err == nil || netlife.ListIncomplete(err) == tc.complete {
			t.Errorf("%v: Reconcile: %v", tc.err, err)
		}
		for _, r := range b.CheckReadiness(ctx) {
			if r.Ready || r.Reason != tc.reason {
				t.Errorf("%v: readiness %+v", tc.err, r)
			}
		}
		if got := b.FilterCapabilities(ctx); len(got) != 0 {
			t.Errorf("%v: capabilities %v", tc.err, got)
		}
	}
}

// TestLiveFilterCapabilities: the live capabilities follow the helper's
// latest TAP_LIST answer, whichever call asked for it (List, as the network
// reconcile does; CheckReadiness): withdrawn by the first answer that says
// the helper does not filter, or by a list that fails, and given back by
// the first that says it does; none before any answer or after maxAge.
func TestLiveFilterCapabilities(t *testing.T) {
	ctx := context.Background()
	f := newFakeHelper()
	b := newBackend(t, f)
	now := time.Unix(1_800_000_000, 0)
	b.now = func() time.Time { return now }
	const maxAge = 2 * time.Minute
	all := []string{"antispoof-mac", "antispoof-ipv4", "antispoof-ipv6"}
	if c := b.LiveFilterCapabilities(maxAge); c != nil {
		t.Fatalf("capabilities before any answer: %v", c)
	}
	f.filtering = true
	if _, err := b.List(ctx); err != nil {
		t.Fatal(err)
	}
	if c := b.LiveFilterCapabilities(maxAge); !slices.Equal(c, all) {
		t.Fatalf("after a filtering answer: %v", c)
	}
	// The helper stops filtering: the next answer, from any call,
	// withdraws them.
	f.filtering = false
	b.CheckReadiness(ctx)
	if c := b.LiveFilterCapabilities(maxAge); c != nil {
		t.Errorf("after a not-filtering answer: %v", c)
	}
	f.filtering = true
	if _, err := b.List(ctx); err != nil {
		t.Fatal(err)
	}
	if c := b.LiveFilterCapabilities(maxAge); !slices.Equal(c, all) {
		t.Errorf("given back: %v", c)
	}
	// A list that fails withdraws them.
	f.listErr = errors.New("the helper does not answer")
	if _, err := b.List(ctx); err == nil {
		t.Fatal("a failed list succeeded")
	}
	if c := b.LiveFilterCapabilities(maxAge); c != nil {
		t.Errorf("after a failed list: %v", c)
	}
	// An answer older than maxAge counts for nothing.
	f.listErr = nil
	if _, err := b.List(ctx); err != nil {
		t.Fatal(err)
	}
	now = now.Add(maxAge + time.Second)
	if c := b.LiveFilterCapabilities(maxAge); c != nil {
		t.Errorf("from a stale answer: %v", c)
	}
}

// gatedHelper answers each TAP_LIST call with what is sent on the gate the
// call hands out when it starts: two calls can be made to overlap and end
// in either order.
type gatedHelper struct {
	*fakeHelper
	started chan chan bool
}

func (g *gatedHelper) ListTapsFiltering(context.Context) ([]client.TapInfo, bool, error) {
	gate := make(chan bool)
	g.started <- gate
	return nil, <-gate, nil
}

// TestLiveFilterCapabilitiesOverlap: of two overlapping TAP_LIST calls,
// the later one's answer is kept even when the earlier one ends last: an
// older "filtering" never replaces a newer "not filtering".
func TestLiveFilterCapabilitiesOverlap(t *testing.T) {
	g := &gatedHelper{fakeHelper: newFakeHelper(), started: make(chan chan bool)}
	b, err := New(g, map[string]Physnet{"dev": {Bridge: "vrtgbr0"}})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	older := make(chan struct{})
	go func() {
		defer close(older)
		b.FilterCapabilities(ctx)
	}()
	olderGate := <-g.started // the older call has its place in the order
	newer := make(chan struct{})
	go func() {
		defer close(newer)
		b.FilterCapabilities(ctx)
	}()
	newerGate := <-g.started
	newerGate <- false // the newer call: not filtering, ends first
	<-newer
	olderGate <- true // the older call: filtering, ends last
	<-older
	if c := b.LiveFilterCapabilities(time.Minute); c != nil {
		t.Errorf("an older answer replaced a newer one: %v", c)
	}
}
