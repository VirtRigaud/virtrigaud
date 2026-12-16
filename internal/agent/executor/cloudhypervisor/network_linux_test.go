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

package cloudhypervisor_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/agent/executor"
	ch "github.com/projectbeskar/virtrigaud/internal/agent/executor/cloudhypervisor"
	"github.com/projectbeskar/virtrigaud/internal/agent/netlife"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// fakeTap is one TAP of the fake network.
type fakeTap struct {
	stamp netlife.Stamp
	// physnet is the physical network it was last prepared on.
	physnet string
	owner   uint32
	up      bool
	opened  int
	// seg is the segment it was last prepared on.
	seg netlife.Segment
	// mode is the anti-spoofing mode it was prepared with, allow the
	// allow-set it was last activated with.
	mode  netlife.AntiSpoof
	allow netlife.AllowSet
	// notIntact lists its filter as not intact (changed by somebody else);
	// deny lists it as deny-all while the TAP is up.
	notIntact, deny bool
}

// fakeNetwork is a network backend over in-memory TAPs with the lifecycle's
// ownership rule.
type fakeNetwork struct {
	mu         sync.Mutex
	taps       map[string]*fakeTap
	calls      []string
	releaseErr error
	activeErr  error
	// prepareErr, when set, is every Prepare's error (a net helper that
	// stopped answering).
	prepareErr error
	// onRelease runs at every successful release, with the TAP's name.
	onRelease func(name string)
	// seg, when set, is the physical network's configured segment: an
	// attachment recorded with another is refused, as the Linux bridge
	// backend refuses it.
	seg *netlife.Segment
	// notFiltering is a net helper that does not filter now: it answers
	// ProbeFilterCapabilities with none and refuses a filtered TAP (as the
	// net helper's TAP_ENSURE refuses it, UNSUPPORTED_HOST filter).
	notFiltering bool
	// probeErr, when set, is ProbeFilterCapabilities' error.
	probeErr error
	// afterProbe, when set, runs after each ProbeFilterCapabilities answer,
	// with the number of questions so far (under the lock).
	afterProbe func(n *fakeNetwork, probes int)
	// probes counts the ProbeFilterCapabilities questions.
	probes int
	// segs, when set, are the host's physical networks with their
	// configured segments: an attachment on another physical network, or
	// recorded with another segment, is refused (as the Linux bridge
	// backend refuses it).
	segs map[string]netlife.Segment
	// vlans, when set, are each physical network's further access VLANs
	// (the catalogue's): an attachment recorded with one of them, at the
	// physical network's MTU, is realised.
	vlans map[string][]uint16
	// failNIC, when set, fails the named stage ("prepare" or "open") of
	// the NIC with the given agent name, of any VM.
	failNIC map[string]string
	// refuseFilter, when set, refuses a filtered TAP of the named NIC (the
	// net helper's UNSUPPORTED_HOST filter answer for that one TAP).
	refuseFilter map[string]bool
	// listErr, when set, is every List's error (netlife.ErrListOverflow: a
	// host with more TAPs than one answer holds).
	listErr error
}

func newFakeNetwork() *fakeNetwork { return &fakeNetwork{taps: map[string]*fakeTap{}} }

var (
	_ ch.Network      = (*fakeNetwork)(nil)
	_ ch.FilterProber = (*fakeNetwork)(nil)
)

// ProbeFilterCapabilities answers, as the net helper does now, every
// capability unless it does not filter (or probeErr).
func (n *fakeNetwork) ProbeFilterCapabilities(context.Context) ([]string, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.probes++
	var caps []string
	err := n.probeErr
	if !n.notFiltering && err == nil {
		caps = []string{"antispoof-mac", "antispoof-ipv4", "antispoof-ipv6"}
	}
	if n.afterProbe != nil {
		n.afterProbe(n, n.probes)
	}
	return caps, err
}

func (n *fakeNetwork) call(s string) { n.calls = append(n.calls, s) }

func (n *fakeNetwork) Name() string                                              { return "fake" }
func (n *fakeNetwork) Capabilities() netlife.Capabilities                        { return netlife.Capabilities{} }
func (n *fakeNetwork) CheckReadiness(context.Context) []netlife.PhysnetReadiness { return nil }

func (n *fakeNetwork) owned(id netlife.AttachmentID, binding []byte) (*fakeTap, string, error) {
	name, err := netlife.TapName(id)
	if err != nil {
		return nil, "", err
	}
	t := n.taps[name]
	if t != nil && !t.stamp.Owns(netlife.Stamp{VMUID: id.VMUID, NIC: id.NIC, BindingID: binding}) {
		return nil, name, netlife.ErrConflict
	}
	return t, name, nil
}

func (n *fakeNetwork) Prepare(_ context.Context, a netlife.Attachment) (netlife.Endpoint, error) {
	n.mu.Lock()
	err := n.prepareErr
	n.mu.Unlock()
	if err != nil {
		return netlife.Endpoint{}, err
	}
	return n.ensure(a, true)
}

// ensure makes or re-asserts a's TAP; down sets it not forwarding (Prepare),
// else its state is kept (Attach).
func (n *fakeNetwork) ensure(a netlife.Attachment, down bool) (netlife.Endpoint, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.call("prepare")
	if err := a.Validate(); err != nil {
		return netlife.Endpoint{}, err
	}
	// As the Linux bridge backend: the physical network's own segment, or
	// one of its further access VLANs at its MTU.
	further := func(seg netlife.Segment) bool {
		return a.Segment.AccessVLAN != 0 && a.Segment.MTU == seg.MTU && slices.Contains(n.vlans[a.Physnet], a.Segment.AccessVLAN)
	}
	if a.Segment.AccessVLAN == 0 && len(n.vlans[a.Physnet]) != 0 {
		return netlife.Endpoint{}, netlife.ErrSegment // untagged on a bridge that filters VLANs
	}
	if n.seg != nil && a.Segment != *n.seg && !further(*n.seg) {
		return netlife.Endpoint{}, netlife.ErrSegment
	}
	if n.segs != nil {
		seg, ok := n.segs[a.Physnet]
		if !ok {
			return netlife.Endpoint{}, fmt.Errorf("%w: physical network %q is not configured", netlife.ErrInvalid, a.Physnet)
		}
		if a.Segment != seg && !further(seg) {
			return netlife.Endpoint{}, netlife.ErrSegment
		}
	}
	if down && n.failNIC[a.ID.NIC] == "prepare" {
		return netlife.Endpoint{}, errors.New("fake: TAP_ENSURE failed for " + a.ID.NIC)
	}
	if n.refuseFilter[a.ID.NIC] && a.AntiSpoof != netlife.AntiSpoofNone {
		return netlife.Endpoint{}, errors.New("fake: UNSUPPORTED_HOST filter on " + a.ID.NIC)
	}
	if n.notFiltering && a.AntiSpoof != netlife.AntiSpoofNone {
		return netlife.Endpoint{}, errors.New("fake: UNSUPPORTED_HOST filter: the net helper does not filter")
	}
	t, name, err := n.owned(a.ID, a.BindingID)
	if err != nil {
		return netlife.Endpoint{}, err
	}
	if t == nil {
		t = &fakeTap{stamp: a.Stamp(), owner: a.OwnerUID}
		n.taps[name] = t
	}
	t.seg, t.physnet = a.Segment, a.Physnet
	t.mode = a.AntiSpoof
	if down {
		t.up = false
	}
	return netlife.Endpoint{Kind: netlife.EndpointTapFD, TapName: name, Queues: 1}, nil
}

func (n *fakeNetwork) Attach(_ context.Context, a netlife.Attachment) error {
	_, err := n.ensure(a, false)
	return err
}

func (n *fakeNetwork) OpenEndpoint(_ context.Context, a netlife.Attachment) ([]*os.File, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.call("open")
	if n.failNIC[a.ID.NIC] == "open" {
		return nil, errors.New("fake: TAP_OPEN failed for " + a.ID.NIC)
	}
	t, _, err := n.owned(a.ID, a.BindingID)
	if err != nil {
		return nil, err
	}
	if t == nil {
		return nil, errors.New("fake: no TAP")
	}
	t.opened++
	f, err := os.Open(os.DevNull)
	if err != nil {
		return nil, err
	}
	return []*os.File{f}, nil
}

func (n *fakeNetwork) setUp(id netlife.AttachmentID, binding []byte, up bool) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.call("up=" + map[bool]string{true: "true", false: "false"}[up])
	if up && n.activeErr != nil {
		return n.activeErr
	}
	t, _, err := n.owned(id, binding)
	if err != nil || t == nil {
		if up && err == nil {
			return errors.New("fake: no TAP")
		}
		return err
	}
	t.up = up
	return nil
}

func (n *fakeNetwork) Activate(_ context.Context, id netlife.AttachmentID, binding []byte, allow netlife.AllowSet) error {
	n.mu.Lock()
	t, _, err := n.owned(id, binding)
	if err == nil && t != nil {
		// As the net helper: a filtered TAP is activated only with an
		// allow-set of its mode, an unfiltered one only without.
		if t.mode != allow.Mode {
			n.mu.Unlock()
			return errors.New("fake: the allow-set's mode is not the TAP's")
		}
		t.allow = allow
	}
	n.mu.Unlock()
	return n.setUp(id, binding, true)
}

func (n *fakeNetwork) Deactivate(_ context.Context, id netlife.AttachmentID, binding []byte) error {
	return n.setUp(id, binding, false)
}

func (n *fakeNetwork) Release(_ context.Context, id netlife.AttachmentID, binding []byte) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.call("release")
	if n.releaseErr != nil {
		return n.releaseErr
	}
	t, name, err := n.owned(id, binding)
	if err != nil || t == nil {
		return err
	}
	delete(n.taps, name)
	if n.onRelease != nil {
		n.onRelease(name)
	}
	return nil
}

func (n *fakeNetwork) List(context.Context) ([]netlife.Observed, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.listErr != nil {
		return nil, n.listErr
	}
	var out []netlife.Observed
	for name, t := range n.taps {
		o := netlife.Observed{TapName: name, Stamp: t.stamp.String(), OwnerUID: t.owner, Up: t.up, AccessVLAN: t.seg.AccessVLAN,
			MTU: t.seg.MTU}
		if t.mode != netlife.AntiSpoofNone {
			o.Filter = &netlife.ObservedFilter{Mode: t.mode, Intact: !t.notIntact, Active: t.up && !t.deny}
			if t.up && len(t.allow.MACs) == 1 {
				o.Filter.MAC = t.allow.MACs[0]
				o.Filter.Addresses, _ = t.allow.Addrs()
			}
		}
		out = append(out, o)
	}
	return out, nil
}

func (n *fakeNetwork) Reconcile(ctx context.Context, desired []netlife.Desired) (netlife.Report, error) {
	obs, err := n.List(ctx)
	if err != nil {
		return netlife.Report{}, err
	}
	return netlife.RunPlan(ctx, n, netlife.Plan(desired, obs))
}

func (n *fakeNetwork) tap(vm string) *fakeTap { return n.tapN(vm, 0) }

// tapN is a copy of vm's i-th NIC's TAP (nil: none).
func (n *fakeNetwork) tapN(vm string, i int) *fakeTap {
	n.mu.Lock()
	defer n.mu.Unlock()
	name, _ := netlife.TapName(netlife.AttachmentID{VMUID: vm, NIC: netlife.NICName(i)})
	t := n.taps[name]
	if t == nil {
		return nil
	}
	c := *t
	return &c
}

func (n *fakeNetwork) set(fn func(n *fakeNetwork)) {
	n.mu.Lock()
	defer n.mu.Unlock()
	fn(n)
}

// netPayload is a Create request with networks_json.
func netPayload(t *testing.T, networks string) []byte {
	d := sha256.Sum256([]byte("image"))
	img := `{"URL":"https://images.example.com/base.raw","Format":"raw","Checksum":"` + hexs(d[:]) + `","ChecksumType":"sha256"}`
	b, err := proto.Marshal(&providerv1.CreateRequest{Name: "vm", ImageJson: img, ClassJson: smallClass, NetworksJson: networks,
		UserData: []byte("#cloud-config\n")})
	require.NoError(t, err)
	return b
}

const oneNetwork = `[{"Name":"dev","StaticIP":"10.0.0.5","Prefix":24,"Gateway":"10.0.0.1","DNS":"10.0.0.1","IPPolicy":"static"}]`

// newNetHx is the harness with a network backend on physical network dev.
func newNetHx(t *testing.T) (*hx, *fakeNetwork) {
	x := newHx(t)
	n := newFakeNetwork()
	require.NoError(t, x.exec.AttachNetwork(n, "dev", netlife.Segment{}))
	// The agent's network report of dev: ready, untagged (a start resumed
	// without its request is checked against it).
	x.exec.SetPhysnetState(devPhysnet)
	return x, n
}

func (x *hx) uidOf(vm string) uint32 {
	entries, err := os.ReadDir(filepath.Join(x.opts.StateDir, "uids"))
	require.NoError(x.t, err)
	for _, e := range entries {
		b, err := os.ReadFile(filepath.Join(x.opts.StateDir, "uids", e.Name()))
		require.NoError(x.t, err)
		if strings.Contains(string(b), `"`+vm+`"`) {
			var uid uint32
			for _, c := range e.Name() {
				uid = uid*10 + uint32(c-'0')
			}
			return uid
		}
	}
	return 0
}

// A Create with one network records the NIC, makes its TAP stamped with
// the VM, the NIC and the placement and owned by the VM's uid, passes one
// queue to the VMM with vm.add-net (the derived MAC, one queue pair) before
// vm.boot, and sets the TAP forwarding at the boot. A power-off stops it
// forwarding, a power-on passes a new queue to the new VMM, a Delete
// releases the TAP before the uid claim.
func TestNetworkCreatePowerDelete(t *testing.T) {
	x, n := newNetHx(t)
	vm, b := "vm-a", rid()
	v := x.run(vm, b, kCreate, netPayload(t, oneNetwork))
	require.Equal(t, opstore.StateCompleted, v.State, "reason %s", v.Reason)
	id := netlife.AttachmentID{VMUID: vm, NIC: netlife.FirstNIC}
	tap := n.tap(vm)
	require.NotNil(t, tap)
	assert.True(t, tap.up, "the TAP forwards once the VM booted")
	assert.Equal(t, x.vmm.lastSpawn.UnixUID, tap.stamp.OwnerUID, "the TAP is stamped with the VM's uid")
	assert.Equal(t, b, tap.stamp.BindingID)
	assert.Equal(t, vm, tap.stamp.VMUID)
	p := x.vmm.proc(vm)
	require.NotNil(t, p)
	require.Len(t, p.nets, 1)
	assert.Equal(t, ch.NetConfig{ID: netlife.FirstNIC, MAC: netlife.DeriveMAC(id).String(), NumQueues: 2, QueueSize: 256}, p.nets[0].cfg)
	require.Len(t, p.nets[0].fds, 1, "one queue descriptor travelled with vm.add-net")
	var got, want unix.Stat_t
	require.NoError(t, unix.Fstat(int(p.nets[0].fds[0].Fd()), &got))
	require.NoError(t, unix.Stat(os.DevNull, &want))
	assert.Equal(t, want.Rdev, got.Rdev, "the descriptor is the backend's endpoint")
	var cfg ch.VMConfig
	require.NoError(t, jsonUnmarshal(p.cfg, &cfg))
	require.Len(t, cfg.Net, 1)

	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kPowerOff, nil).State)
	assert.False(t, n.tap(vm).up, "a powered-off VM's TAP does not forward")

	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kPowerOn, nil).State)
	assert.True(t, n.tap(vm).up)
	assert.Equal(t, 2, n.tap(vm).opened, "the new VMM got a queue of its own")
	assert.Len(t, x.vmm.proc(vm).nets, 1)

	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kShutdown, nil).State)
	assert.False(t, n.tap(vm).up, "a shut-down VM's TAP does not forward")

	v = x.run(vm, b, kDelete, nil)
	require.Equal(t, opstore.StateCompleted, v.State, "reason %s", v.Reason)
	assert.Nil(t, n.tap(vm), "the TAP is released")
	x.nothingLeft(vm)
}

// A Shutdown step whose guest stops only after the step's wait (the step
// fails: ErrShutdownTimeout) is resolved by inspection, which finds the VM
// stopped: its TAP stops forwarding before the step counts as done. (A slow
// runner hit this: the operation Completed with the TAP still up.)
func TestNetworkShutdownResolvedByInspectionStopsTAP(t *testing.T) {
	x, n := newNetHx(t)
	vm, b := "vm-a", rid()
	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kCreate, netPayload(t, oneNetwork)).State)
	require.True(t, n.tap(vm).up)
	x.vmm.knobs(func(f *fakeVMM) { f.ignoreButton = true })
	inspected := 0
	x.wrap.mu.Lock()
	x.wrap.beforeInspect = func(step string) {
		if step != ch.StepShutdown {
			return
		}
		inspected++
		// The guest powers off after the step's wait, before the
		// inspection.
		if p := x.vmm.proc(vm); p != nil {
			x.vmm.exit(p)
		}
	}
	x.wrap.mu.Unlock()
	v := x.run(vm, b, kShutdown, nil)
	require.Equal(t, opstore.StateCompleted, v.State, "reason %s", v.Reason)
	assert.Equal(t, 1, inspected, "the step was resolved by inspection")
	assert.False(t, n.tap(vm).up, "a VM found stopped by inspection does not forward")
}

// A Shutdown of a VM whose guest powered itself off (the TAP still up)
// stops the TAP forwarding although the step has nothing to press.
func TestNetworkShutdownOfStoppedVMStopsTAP(t *testing.T) {
	x, n := newNetHx(t)
	vm, b := "vm-a", rid()
	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kCreate, netPayload(t, oneNetwork)).State)
	x.vmm.exit(x.vmm.proc(vm))
	require.True(t, n.tap(vm).up)
	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kShutdown, nil).State)
	assert.False(t, n.tap(vm).up)
}

// A kill's goal check (a kill step that failed, its VMM found gone after)
// stops the TAP forwarding before the kill counts as reached.
func TestNetworkKillGoalStopsTAP(t *testing.T) {
	x, n := newNetHx(t)
	vm, b := "vm-a", rid()
	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kCreate, netPayload(t, oneNetwork)).State)
	op := executor.Operation{OpID: rid(), VMUID: vm, BindingID: b, Kind: kDelete}
	reached, err := x.exec.Goal(context.Background(), op, executor.Step{Name: ch.StepKill})
	require.NoError(t, err)
	require.False(t, reached, "a running VMM is no kill reached")
	require.True(t, n.tap(vm).up)
	x.vmm.exit(x.vmm.proc(vm))
	reached, err = x.exec.Goal(context.Background(), op, executor.Step{Name: ch.StepKill})
	require.NoError(t, err)
	assert.True(t, reached)
	assert.False(t, n.tap(vm).up)
}

// A Create without networks makes no NIC and asks the backend nothing.
func TestNetworkNoneRequested(t *testing.T) {
	x, n := newNetHx(t)
	for _, nets := range []string{"", "[]", "null"} {
		vm := "vm-" + map[string]string{"": "a", "[]": "b", "null": "c"}[nets]
		v := x.run(vm, rid(), kCreate, netPayload(t, nets))
		require.Equal(t, opstore.StateCompleted, v.State, "reason %s", v.Reason)
		assert.Empty(t, x.vmm.proc(vm).nets)
	}
	assert.Empty(t, n.calls)
}

// A network that names a MAC, a bridge, a network, a VLAN, a slot or a
// non-virtio model, more than MaxNICs networks, or a network on a host without one is
// refused: the launch is not performed and no TAP is made.
func TestNetworkRequestRefusals(t *testing.T) {
	for name, nets := range map[string]string{
		"mac":          `[{"Name":"a","MacAddress":"02:00:00:00:00:01"}]`,
		"bridge":       `[{"Name":"a","Bridge":"br0"}]`,
		"network name": `[{"Name":"a","NetworkName":"default"}]`,
		"portgroup":    `[{"Name":"a","Portgroup":"pg"}]`,
		"vlan":         `[{"Name":"a","VLAN":120}]`,
		"slot":         `[{"Name":"a","PCISlotNumber":3}]`,
		"model":        `[{"Name":"a","Model":"e1000"}]`,
		"eleven":       "[" + strings.Repeat(`{"Name":"dev"},`, 10) + `{"Name":"dev"}]`,
		"malformed":    `{`,
		"an object":    `{"Name":"dev"}`,
		"other name":   `[{"Name":"prod"}]`,
		"unknown":      `[{"Name":"dev","Trunk":true}]`,
		"twice":        `[{"Name":"dev","Bridge":"","Bridge":"br0"}]`,
		"twice case":   `[{"Name":"dev","bridge":"br0","Bridge":""}]`,
		"name twice":   `[{"Name":"dev","name":"prod"}]`,
		"folded twice": `[{"Name":"dev","MacAddress":"02:00:00:00:00:01","MacAddreſſ":""}]`,
		"kelvin name":  `[{"Name":"dev","Kind":""}]`,
		"trailing":     `[{"Name":"dev"}] []`,
	} {
		t.Run(name, func(t *testing.T) {
			x, n := newNetHx(t)
			v := x.run("vm-a", rid(), kCreate, netPayload(t, nets))
			assert.Equal(t, opstore.ReasonNotPerformed, v.Reason)
			assert.Nil(t, x.vmm.proc("vm-a"))
			assert.Empty(t, n.calls)
		})
	}
	x := newHx(t)
	v := x.run("vm-a", rid(), kCreate, netPayload(t, oneNetwork))
	assert.Equal(t, opstore.ReasonNotPerformed, v.Reason, "a network on a host without one")
	assert.Nil(t, x.vmm.proc("vm-a"))
	// A model "virtio" is the NIC's own.
	x, _ = newNetHx(t)
	v = x.run("vm-b", rid(), kCreate, netPayload(t, `[{"Name":"dev","Model":"virtio"}]`))
	assert.Equal(t, opstore.StateCompleted, v.State, "reason %s", v.Reason)
	// So is an unnamed network.
	v = x.run("vm-c", rid(), kCreate, netPayload(t, `[{"StaticIP":"10.0.0.6"}]`))
	assert.Equal(t, opstore.StateCompleted, v.State, "reason %s", v.Reason)
}

// A VMM whose configuration does not show the added NIC is discarded, the
// launch is not performed and its TAP is released.
func TestNetworkAddNetVerified(t *testing.T) {
	for name, knob := range map[string]func(f *fakeVMM){
		"dropped": func(f *fakeVMM) { f.addNetDrop = true },
		"refused": func(f *fakeVMM) { f.addNetFail = true },
	} {
		t.Run(name, func(t *testing.T) {
			x, n := newNetHx(t)
			x.vmm.knobs(knob)
			v := x.run("vm-a", rid(), kCreate, netPayload(t, oneNetwork))
			assert.Equal(t, opstore.StateFailedDirty, v.State)
			assert.Equal(t, opstore.ReasonNotPerformed, v.Reason)
			assert.Nil(t, x.vmm.proc("vm-a"), "the VMM is discarded")
			assert.Nil(t, n.tap("vm-a"), "the launch's TAP is released")
		})
	}
}

// A launch that did not happen and whose TAP cannot be released is in
// doubt, never "not performed": a TAP of it remains. It is never counted
// done either: the Create holds the VM OutcomeUnknown and the VM is never
// booted without its NIC.
func TestNetworkLaunchReleaseFailureInDoubt(t *testing.T) {
	x, n := newNetHx(t)
	x.vmm.knobs(func(f *fakeVMM) { f.addNetFail = true })
	n.set(func(n *fakeNetwork) { n.releaseErr = errors.New("helper down") })
	v := x.run("vm-a", rid(), kCreate, netPayload(t, oneNetwork))
	assert.Equal(t, opstore.StateOutcomeUnknown, v.State)
	assert.NotEqual(t, opstore.ReasonNotPerformed, v.Reason)
	assert.NotNil(t, n.tap("vm-a"))
	assert.Nil(t, x.vmm.proc("vm-a"), "the VM is not running")
}

// A Delete whose TAP cannot be released keeps the VM's record and uid
// claim (the uid owns the TAP) and fails; once the TAP is released a
// Delete completes and nothing is left.
func TestNetworkForgetReleasesBeforeUID(t *testing.T) {
	x, n := newNetHx(t)
	vm, b := "vm-a", rid()
	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kCreate, netPayload(t, oneNetwork)).State)
	uid := x.uidOf(vm)
	require.NotZero(t, uid)
	n.set(func(n *fakeNetwork) { n.releaseErr = errors.New("helper down") })
	v := x.run(vm, b, kDelete, nil)
	assert.NotEqual(t, opstore.StateCompleted, v.State)
	assert.NotNil(t, n.tap(vm))
	assert.Equal(t, uid, x.uidOf(vm), "the uid claim is kept while its TAP exists")
	assert.FileExists(t, filepath.Join(x.opts.StateDir, "vms", vm+".json"))

	n.set(func(n *fakeNetwork) { n.releaseErr = nil })
	op := executor.Operation{OpID: rid(), VMUID: vm, BindingID: b, Kind: kDelete}
	require.NoError(t, x.exec.Run(context.Background(), op, executor.Step{Name: ch.StepForget}))
	assert.Nil(t, n.tap(vm))
	assert.Zero(t, x.uidOf(vm))
}

// A boot whose TAP cannot be set forwarding is discarded.
func TestNetworkActivateFailureDiscards(t *testing.T) {
	x, n := newNetHx(t)
	n.set(func(n *fakeNetwork) { n.activeErr = errors.New("helper down") })
	v := x.run("vm-a", rid(), kCreate, netPayload(t, oneNetwork))
	assert.NotEqual(t, opstore.StateCompleted, v.State)
	assert.Nil(t, x.vmm.proc("vm-a"))
}

// After an agent restart the network is reconciled from the VM records: a
// running VM's TAP is set forwarding, a stopped VM's TAP made again (a host
// reboot removed it) and left down, a TAP of another placement and an
// orphan are reported and kept.
func TestNetworkReconcileAfterRestart(t *testing.T) {
	x, n := newNetHx(t)
	running, stopped := "vm-a", "vm-b"
	require.Equal(t, opstore.StateCompleted, x.run(running, rid(), kCreate, netPayload(t, oneNetwork)).State)
	sb := rid()
	require.Equal(t, opstore.StateCompleted, x.run(stopped, sb, kCreate, netPayload(t, oneNetwork)).State)
	require.Equal(t, opstore.StateCompleted, x.run(stopped, sb, kPowerOff, nil).State)
	rn, _ := netlife.TapName(netlife.AttachmentID{VMUID: running, NIC: netlife.FirstNIC})
	sn, _ := netlife.TapName(netlife.AttachmentID{VMUID: stopped, NIC: netlife.FirstNIC})
	orphan := netlife.Stamp{VMUID: "vm-z", NIC: netlife.FirstNIC, BindingID: rid(), OpID: rid()}
	on, _ := netlife.TapName(orphan.ID())
	n.set(func(n *fakeNetwork) {
		n.taps[rn].up = false // left down by a crash
		delete(n.taps, sn)    // gone with a host reboot
		n.taps[on] = &fakeTap{stamp: orphan, owner: 4242}
	})

	x.restart()
	require.NoError(t, x.exec.AttachNetwork(n, "dev", netlife.Segment{}))
	rep, err := x.exec.ReconcileNetwork(context.Background())
	require.NoError(t, err)
	assert.True(t, n.tap(running).up)
	require.NotNil(t, n.tap(stopped), "the stopped VM's TAP is made again")
	assert.False(t, n.tap(stopped).up)
	assert.Len(t, rep.Orphans, 1)
	assert.NotNil(t, n.tap("vm-z"), "the orphan is kept")
	assert.Len(t, rep.Adopted, 1)
	assert.Len(t, rep.Recreated, 1)
	assert.Len(t, rep.Activated, 1)
}

// A begun release (the forget step stopped after marking it) is finished by
// the reconcile at the next start and leaves the record.
func TestNetworkReconcileFinishesRelease(t *testing.T) {
	x, n := newNetHx(t)
	vm, b := "vm-a", rid()
	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kCreate, netPayload(t, oneNetwork)).State)
	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kPowerOff, nil).State)
	n.set(func(n *fakeNetwork) { n.releaseErr = errors.New("helper down") })
	op := executor.Operation{OpID: rid(), VMUID: vm, BindingID: b, Kind: kDelete}
	require.Error(t, x.exec.Run(context.Background(), op, executor.Step{Name: ch.StepForget}))
	rec, err := os.ReadFile(filepath.Join(x.opts.StateDir, "vms", vm+".json"))
	require.NoError(t, err)
	assert.Contains(t, string(rec), `"releasing":true`)

	n.set(func(n *fakeNetwork) { n.releaseErr = nil })
	rep, err := x.exec.ReconcileNetwork(context.Background())
	require.NoError(t, err)
	assert.Len(t, rep.Released, 1)
	assert.Nil(t, n.tap(vm))
	rec, err = os.ReadFile(filepath.Join(x.opts.StateDir, "vms", vm+".json"))
	require.NoError(t, err)
	assert.NotContains(t, string(rec), "nics")
}

// AttachNetwork refuses a nil backend or an invalid physical network.
func TestAttachNetworkChecked(t *testing.T) {
	e, err := ch.New(testOptions(t))
	require.NoError(t, err)
	assert.Error(t, e.AttachNetwork(nil, "dev", netlife.Segment{}))
	assert.Error(t, e.AttachNetwork(newFakeNetwork(), "Dev Net", netlife.Segment{}))
	assert.Error(t, e.AttachNetwork(newFakeNetwork(), "dev", netlife.Segment{AccessVLAN: 4095}))
	assert.Error(t, e.AttachNetwork(newFakeNetwork(), "dev", netlife.Segment{MTU: 576}))
	assert.NoError(t, e.AttachNetwork(newFakeNetwork(), "dev", netlife.Segment{}))
	rep, err := e.ReconcileNetwork(context.Background())
	assert.Error(t, err, "no VMM attached")
	assert.Empty(t, rep.Adopted)
}

func jsonUnmarshal(b []byte, v any) error { return json.Unmarshal(b, v) }

// A launch that does not ask for an earlier launch's NIC releases it before
// it records its own NICs, and is refused (in doubt, spawning nothing) while
// the release fails: the TAP is deleted before the VM's uid claim is
// released at the forget.
func TestNetworkRelaunchReleasesEarlierNIC(t *testing.T) {
	x, n := newNetHx(t)
	vm, b := "vm-a", rid()
	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kCreate, netPayload(t, oneNetwork)).State)
	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kPowerOff, nil).State)
	require.NotNil(t, n.tap(vm))
	uid := x.uidOf(vm)
	require.NotZero(t, uid)
	claimedAtRelease := map[string]bool{}
	n.set(func(n *fakeNetwork) {
		n.releaseErr = errors.New("helper down")
		n.onRelease = func(name string) { claimedAtRelease[name] = x.uidOf(vm) == uid }
	})
	spawns, _, _, _ := x.vmm.counts()
	launch := func() error {
		op := executor.Operation{OpID: rid(), VMUID: vm, BindingID: b, Kind: kCreate, Payload: netPayload(t, "")}
		return x.exec.Run(context.Background(), op, executor.Step{Name: ch.StepLaunch})
	}
	err := launch()
	require.Error(t, err)
	assert.NotErrorIs(t, err, executor.ErrNotPerformed, "a NIC that may remain is never 'not performed'")
	after, _, _, _ := x.vmm.counts()
	assert.Equal(t, spawns, after, "nothing is spawned while an earlier NIC is not released")
	require.NotNil(t, n.tap(vm))
	rec, err := os.ReadFile(filepath.Join(x.opts.StateDir, "vms", vm+".json"))
	require.NoError(t, err)
	assert.Contains(t, string(rec), `"releasing":true`, "the record keeps the NIC")

	n.set(func(n *fakeNetwork) { n.releaseErr = nil })
	require.NoError(t, launch())
	assert.Nil(t, n.tap(vm), "the earlier NIC's TAP is released")
	rec, err = os.ReadFile(filepath.Join(x.opts.StateDir, "vms", vm+".json"))
	require.NoError(t, err)
	assert.NotContains(t, string(rec), "nics")

	v := x.run(vm, b, kDelete, nil)
	require.Equal(t, opstore.StateCompleted, v.State, "reason %s", v.Reason)
	x.nothingLeft(vm)
	require.Len(t, claimedAtRelease, 1)
	for name, claimed := range claimedAtRelease {
		assert.True(t, claimed, "TAP %s was released while the VM's uid was still claimed", name)
	}
}

// A step waits for its VM's lock (held by the network reconcile) only until
// its context ends.
func TestStepLockHonoursContext(t *testing.T) {
	x, _ := newNetHx(t)
	vm := "vm-a"
	release := x.exec.HoldVMForTest(vm)
	defer release()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	op := executor.Operation{OpID: rid(), VMUID: vm, BindingID: rid(), Kind: kPowerOff}
	err := x.exec.Run(ctx, op, executor.Step{Name: ch.StepPowerOff})
	require.ErrorIs(t, err, context.Canceled)
}
