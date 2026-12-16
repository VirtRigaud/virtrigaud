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
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	ch "github.com/projectbeskar/virtrigaud/internal/agent/executor/cloudhypervisor"
	"github.com/projectbeskar/virtrigaud/internal/agent/netlife"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// The access VLAN harness: a host with two physical networks, lab (its
// bridge filters VLANs; catalogue access VLANs 120 and 121, no VLAN of its
// own; MTU 1500) and dev (untagged, MTU 1500). The network report lists the
// VLANs the net helper allows on lab (vlanReport, 120 and 121 unless a test
// changes it).
type vlanHx struct {
	*hx
	n *fakeNetwork
	// labVLANs are the VLANs the agent's configuration permits on lab.
	labVLANs []uint16
	// report is lab's reported access VLANs.
	report []*providerv1.VLANRange
	// notFiltering reports lab not ready, its bridge no longer filtering
	// VLANs (NOT_FILTERING).
	notFiltering bool
}

func newVLANHx(t *testing.T) *vlanHx {
	v := &vlanHx{hx: newHx(t), n: newFakeNetwork(), labVLANs: []uint16{120, 121},
		report: []*providerv1.VLANRange{{First: 120, Last: 121}}}
	v.n.segs = map[string]netlife.Segment{"lab": {MTU: 1500}, "dev": {}}
	v.attach()
	return v
}

// attach gives the executor its backend, configuration and report (again
// after a restart).
func (v *vlanHx) attach() {
	v.n.set(func(n *fakeNetwork) { n.vlans = map[string][]uint16{"lab": v.labVLANs} })
	require.NoError(v.t, v.exec.AttachNetworks(v.n, []ch.Physnet{{Name: "dev"},
		{Name: "lab", Segment: netlife.Segment{MTU: 1500}, AccessVLANs: v.labVLANs}}))
	v.exec.SetPhysnetStates(func() []*providerv1.PhysnetState {
		return []*providerv1.PhysnetState{
			{Name: "dev", Ready: true, Mtu: 1500, Untagged: true, Capabilities: allAntiSpoofCaps},
			v.labState(),
		}
	})
}

// labState is lab's reported state.
func (v *vlanHx) labState() *providerv1.PhysnetState {
	if v.notFiltering {
		return &providerv1.PhysnetState{Name: "lab", Reason: "NOT_FILTERING"}
	}
	return &providerv1.PhysnetState{Name: "lab", Ready: true, Mtu: 1500, AccessVlans: v.report, Capabilities: allAntiSpoofCaps}
}

// vlanNIC is an authorised NIC on physnet with access VLAN vlan (0:
// untagged), MTU 1500.
func vlanNIC(name, physnet string, vlan uint32, mode providerv1.AntiSpoofMode) *providerv1.NICAuthorization {
	return &providerv1.NICAuthorization{Name: name, CatalogEntry: "e-" + physnet, PhysicalNetwork: physnet, AccessVlan: vlan,
		Mtu: 1500, GuestMtu: 1500, AntiSpoof: mode}
}

// editNIC rewrites NIC i of vm's VM record with f (a record edited on disk:
// a record of an earlier agent, or a damaged one).
func (v *vlanHx) editNIC(vm string, i int, f func(nic map[string]any)) {
	path := filepath.Join(v.opts.StateDir, "vms", vm+".json")
	raw, err := os.ReadFile(path)
	require.NoError(v.t, err)
	var rec map[string]any
	require.NoError(v.t, json.Unmarshal(raw, &rec))
	nics, _ := rec["nics"].([]any)
	nic, _ := nics[i].(map[string]any)
	f(nic)
	raw, err = json.Marshal(rec)
	require.NoError(v.t, err)
	require.NoError(v.t, os.WriteFile(path, raw, 0o600))
}

// A Create whose NIC is authorised on access VLAN 120 of lab records the
// VLAN with the NIC and makes its TAP exactly an access port of 120 at lab's
// MTU; the signed NIC state reports the VLAN the TAP is read back on (not
// the recorded one); a power cycle with the same authorisation keeps it.
func TestVLANNICRealisedAsAccessPort(t *testing.T) {
	v := newVLANHx(t)
	vm, b := "vm-a", rid()
	auth := multiAuth(vlanNIC("eth0", "lab", 120, macOnlyMode))
	r := v.run(vm, b, kCreate, authPayload(t, netsFor(auth), auth))
	require.Equal(t, opstore.StateCompleted, r.State, "reason %s", r.Reason)
	tp := v.n.tap(vm)
	require.NotNil(t, tp)
	assert.Equal(t, netlife.Segment{AccessVLAN: 120, MTU: 1500}, tp.seg)
	assert.Equal(t, "lab", tp.physnet)
	assert.True(t, tp.up)
	assert.Equal(t, netlife.Segment{AccessVLAN: 120, MTU: 1500}, v.recordedSegment(vm))

	st, err := v.exec.VMNetworkState(context.Background(), vm, b)
	require.NoError(t, err)
	require.Len(t, st, 1)
	assert.Equal(t, uint32(120), st[0].GetAccessVlan())
	// A TAP read back on another VLAN is reported as it is.
	name, _ := netlife.TapName(netlife.AttachmentID{VMUID: vm, NIC: netlife.FirstNIC})
	v.n.set(func(n *fakeNetwork) { n.taps[name].seg.AccessVLAN = 130 })
	st, err = v.exec.VMNetworkState(context.Background(), vm, b)
	require.NoError(t, err)
	assert.Equal(t, uint32(130), st[0].GetAccessVlan(), "the VLAN read back, not the recorded one")
	v.n.set(func(n *fakeNetwork) { n.taps[name].seg.AccessVLAN = 120 })

	require.Equal(t, opstore.StateCompleted, v.run(vm, b, kPowerOff, nil).State)
	r = v.run(vm, b, kPowerOn, powerPayload(t, providerv1.PowerOp_POWER_OP_ON, auth))
	require.Equal(t, opstore.StateCompleted, r.State, "reason %s", r.Reason)
	assert.Equal(t, netlife.Segment{AccessVLAN: 120, MTU: 1500}, v.n.tap(vm).seg)
	assert.True(t, v.n.tap(vm).up)

	require.Equal(t, opstore.StateCompleted, v.run(vm, b, kDelete, nil).State)
	assert.Nil(t, v.n.tap(vm))
}

// An untagged NIC reports no access VLAN, whatever its TAP's bridge VLANs
// (a bridge that does not filter VLANs gives every port its default PVID).
func TestVLANUntaggedNICStateHasNoVLAN(t *testing.T) {
	v := newVLANHx(t)
	vm, b := "vm-a", rid()
	auth := multiAuth(vlanNIC("eth0", "dev", 0, noneMode))
	require.Equal(t, opstore.StateCompleted, v.run(vm, b, kCreate, authPayload(t, netsFor(auth), auth)).State)
	name, _ := netlife.TapName(netlife.AttachmentID{VMUID: vm, NIC: netlife.FirstNIC})
	v.n.set(func(n *fakeNetwork) { n.taps[name].seg.AccessVLAN = 1 })
	st, err := v.exec.VMNetworkState(context.Background(), vm, b)
	require.NoError(t, err)
	assert.Zero(t, st[0].GetAccessVlan())
}

// An access VLAN the host cannot realise exactly is refused before anything
// is made (not performed): one the agent's configuration does not permit on
// the physical network (even when its report lists it), one its report does
// not list (the net helper does not allow it, even when the configuration
// permits it), any VLAN on an untagged physical network, and an untagged NIC
// on a physical network whose bridge filters VLANs.
func TestVLANNotRealisableRefused(t *testing.T) {
	for name, tc := range map[string]struct {
		nic      *providerv1.NICAuthorization
		labVLANs []uint16
		report   []*providerv1.VLANRange
	}{
		"not configured, reported": {vlanNIC("eth0", "lab", 122, noneMode), []uint16{120, 121},
			[]*providerv1.VLANRange{{First: 120, Last: 122}}},
		"configured, not reported": {vlanNIC("eth0", "lab", 121, noneMode), []uint16{120, 121},
			[]*providerv1.VLANRange{{First: 120, Last: 120}}},
		"configured, none reported": {vlanNIC("eth0", "lab", 120, noneMode), []uint16{120, 121}, nil},
		"VLAN on an untagged physnet": {vlanNIC("eth0", "dev", 120, noneMode), []uint16{120, 121},
			[]*providerv1.VLANRange{{First: 120, Last: 121}}},
		"untagged on a VLAN physnet": {vlanNIC("eth0", "lab", 0, noneMode), []uint16{120, 121},
			[]*providerv1.VLANRange{{First: 120, Last: 121}}},
		"VLAN 4095": {vlanNIC("eth0", "lab", 4095, noneMode), []uint16{120, 121},
			[]*providerv1.VLANRange{{First: 120, Last: 121}}},
	} {
		t.Run(name, func(t *testing.T) {
			v := newVLANHx(t)
			v.labVLANs, v.report = tc.labVLANs, tc.report
			v.attach()
			auth := multiAuth(tc.nic)
			r := v.run("vm-a", rid(), kCreate, authPayload(t, netsFor(auth), auth))
			assert.Equal(t, opstore.StateFailedClean, r.State)
			assert.Equal(t, opstore.ReasonNotPerformed, r.Reason)
			assert.Nil(t, v.vmm.proc("vm-a"))
			assert.Empty(t, v.n.calls, "nothing is made")
		})
	}
}

// Several NICs of one VM, on two VLANs of one physical network and on an
// untagged one, are each an access port of their own VLAN (or untagged),
// with their own anti-spoofing mode.
func TestVLANSeveralNICs(t *testing.T) {
	v := newVLANHx(t)
	vm, b := "vm-a", rid()
	auth := multiAuth(vlanNIC("eth0", "lab", 120, macOnlyMode), vlanNIC("eth1", "lab", 121, noneMode),
		vlanNIC("eth2", "dev", 0, macOnlyMode))
	r := v.run(vm, b, kCreate, authPayload(t, netsFor(auth), auth))
	require.Equal(t, opstore.StateCompleted, r.State, "reason %s", r.Reason)
	want := []struct {
		physnet string
		seg     netlife.Segment
		mode    netlife.AntiSpoof
	}{{"lab", netlife.Segment{AccessVLAN: 120, MTU: 1500}, netlife.AntiSpoofMACOnly},
		{"lab", netlife.Segment{AccessVLAN: 121, MTU: 1500}, netlife.AntiSpoofNone},
		{"dev", netlife.Segment{}, netlife.AntiSpoofMACOnly}}
	for i, w := range want {
		tp := v.n.tapN(vm, i)
		require.NotNil(t, tp, "NIC %d", i)
		assert.Equal(t, w.physnet, tp.physnet, "NIC %d", i)
		assert.Equal(t, w.seg, tp.seg, "NIC %d", i)
		assert.Equal(t, w.mode, tp.mode, "NIC %d", i)
		assert.True(t, tp.up, "NIC %d", i)
	}
	st, err := v.exec.VMNetworkState(context.Background(), vm, b)
	require.NoError(t, err)
	require.Len(t, st, 3)
	assert.Equal(t, []uint32{120, 121, 0}, []uint32{st[0].GetAccessVlan(), st[1].GetAccessVlan(), st[2].GetAccessVlan()})
}

// A NIC is never moved to another VLAN: a power-on or reboot whose
// authorisation names another VLAN than the one the NIC was realised with
// (a catalogue entry changed under the VM) is not performed, and the NIC
// stays recorded, and its TAP made, on its VLAN; the same authorisation as
// at Create is performed.
func TestVLANNeverMoved(t *testing.T) {
	v := newVLANHx(t)
	vm, b := "vm-a", rid()
	at := func(vlan uint32) *providerv1.NetworkAuthorization {
		return multiAuth(vlanNIC("eth0", "lab", vlan, noneMode))
	}
	require.Equal(t, opstore.StateCompleted, v.run(vm, b, kCreate, authPayload(t, netsFor(at(120)), at(120))).State)

	r := v.run(vm, b, kReboot, powerPayload(t, providerv1.PowerOp_POWER_OP_REBOOT, at(121)))
	assert.Equal(t, opstore.ReasonNotPerformed, r.Reason, "a reboot onto another VLAN")
	require.Equal(t, opstore.StateCompleted, v.run(vm, b, kPowerOff, nil).State)
	for _, other := range []uint32{121, 0} {
		r = v.run(vm, b, kPowerOn, powerPayload(t, providerv1.PowerOp_POWER_OP_ON, at(other)))
		assert.Equal(t, opstore.ReasonNotPerformed, r.Reason, "a power-on onto VLAN %d", other)
		assert.False(t, v.n.tap(vm).up)
	}
	assert.Equal(t, netlife.Segment{AccessVLAN: 120, MTU: 1500}, v.n.tap(vm).seg)
	assert.Equal(t, netlife.Segment{AccessVLAN: 120, MTU: 1500}, v.recordedSegment(vm))
	r = v.run(vm, b, kPowerOn, powerPayload(t, providerv1.PowerOp_POWER_OP_ON, at(120)))
	require.Equal(t, opstore.StateCompleted, r.State, "reason %s", r.Reason)
	assert.True(t, v.n.tap(vm).up)
}

// After an agent restart and a host reboot (the TAPs are gone) the network
// reconcile makes each recorded TAP again exactly on its recorded VLAN, not
// forwarding; a running VM's TAP found on another VLAN has its recorded VLAN
// re-asserted and keeps forwarding; a power-on resumed without its request
// is checked against the recorded VLAN and performed.
func TestVLANRecoveryReasserts(t *testing.T) {
	v := newVLANHx(t)
	running, stopped := "vm-a", "vm-b"
	ra, sb := rid(), rid()
	a120 := multiAuth(vlanNIC("eth0", "lab", 120, macOnlyMode))
	a121 := multiAuth(vlanNIC("eth0", "lab", 121, noneMode))
	require.Equal(t, opstore.StateCompleted, v.run(running, ra, kCreate, authPayload(t, netsFor(a120), a120)).State)
	require.Equal(t, opstore.StateCompleted, v.run(stopped, sb, kCreate, authPayload(t, netsFor(a121), a121)).State)
	require.Equal(t, opstore.StateCompleted, v.run(stopped, sb, kPowerOff, nil).State)
	rn, _ := netlife.TapName(netlife.AttachmentID{VMUID: running, NIC: netlife.FirstNIC})
	sn, _ := netlife.TapName(netlife.AttachmentID{VMUID: stopped, NIC: netlife.FirstNIC})
	v.n.set(func(n *fakeNetwork) {
		delete(n.taps, sn)              // gone with a host reboot
		n.taps[rn].seg.AccessVLAN = 130 // drifted
	})

	v.restart()
	v.attach()
	rep, err := v.exec.ReconcileNetwork(context.Background())
	require.NoError(t, err)
	assert.Empty(t, rep.Drift)
	require.NotNil(t, v.n.tap(stopped))
	assert.Equal(t, netlife.Segment{AccessVLAN: 121, MTU: 1500}, v.n.tap(stopped).seg, "made again on its recorded VLAN")
	assert.False(t, v.n.tap(stopped).up)
	assert.Equal(t, netlife.Segment{AccessVLAN: 120, MTU: 1500}, v.n.tap(running).seg, "its recorded VLAN re-asserted")
	assert.True(t, v.n.tap(running).up)

	r := v.run(stopped, sb, kPowerOn, nil)
	require.Equal(t, opstore.StateCompleted, r.State, "reason %s", r.Reason)
	assert.Equal(t, netlife.Segment{AccessVLAN: 121, MTU: 1500}, v.n.tap(stopped).seg)
	assert.True(t, v.n.tap(stopped).up)
}

// The network reconcile fails an authorised NIC closed when its recorded
// VLAN is no longer permitted on its physical network (withdrawn from the
// agent's configuration) or is not its recorded authorisation's: its TAP is
// set down and never re-asserted on any VLAN, and a power-on (with or
// without its request) is not performed.
func TestVLANRecoveryFailClosed(t *testing.T) {
	for name, tc := range map[string]struct {
		labVLANs []uint16
		edit     func(nic map[string]any)
	}{
		"VLAN withdrawn": {labVLANs: []uint16{120}},
		"record mismatch": {labVLANs: []uint16{120, 121}, edit: func(nic map[string]any) {
			auth, _ := nic["authorized"].(map[string]any)
			auth["accessVLAN"] = 120
		}},
	} {
		t.Run(name, func(t *testing.T) {
			v := newVLANHx(t)
			vm, b := "vm-a", rid()
			auth := multiAuth(vlanNIC("eth0", "lab", 121, noneMode))
			require.Equal(t, opstore.StateCompleted, v.run(vm, b, kCreate, authPayload(t, netsFor(auth), auth)).State)
			require.True(t, v.n.tap(vm).up)

			v.restart()
			if tc.edit != nil {
				v.editNIC(vm, 0, tc.edit)
			}
			v.labVLANs = tc.labVLANs
			v.attach()
			v.n.set(func(n *fakeNetwork) { n.calls = nil })
			rep, err := v.exec.ReconcileNetwork(context.Background())
			require.NoError(t, err)
			assert.False(t, v.n.tap(vm).up, "the TAP is set down")
			assert.Equal(t, netlife.Segment{AccessVLAN: 121, MTU: 1500}, v.n.tap(vm).seg, "and not moved")
			assert.NotContains(t, v.n.calls, "prepare", "nor re-asserted")
			assert.Len(t, rep.Deactivated, 1)
			assert.NotEmpty(t, rep.Drift)
			assert.Empty(t, rep.Orphans)

			require.Equal(t, opstore.StateCompleted, v.run(vm, b, kPowerOff, nil).State)
			assert.Equal(t, opstore.ReasonNotPerformed, v.run(vm, b, kPowerOn, nil).Reason)
			r := v.run(vm, b, kPowerOn, powerPayload(t, providerv1.PowerOp_POWER_OP_ON, auth))
			assert.Equal(t, opstore.ReasonNotPerformed, r.Reason)
			assert.False(t, v.n.tap(vm).up)
		})
	}
}

// A NIC without an authorisation is refused, before anything is made, on a
// physical network whose bridge filters VLANs and that has no access VLAN
// of its own (only catalogue VLANs).
func TestVLANUnauthorizedOnCatalogueOnlyPhysnet(t *testing.T) {
	x := newHx(t)
	n := newFakeNetwork()
	n.segs = map[string]netlife.Segment{"lab": {}}
	n.vlans = map[string][]uint16{"lab": {120}}
	require.NoError(t, x.exec.AttachNetworks(n, []ch.Physnet{{Name: "lab", AccessVLANs: []uint16{120}}}))
	x.exec.SetPhysnetStates(func() []*providerv1.PhysnetState {
		return []*providerv1.PhysnetState{{Name: "lab", Ready: true, Mtu: 1500,
			AccessVlans: []*providerv1.VLANRange{{First: 120, Last: 120}}}}
	})
	r := x.run("vm-a", rid(), kCreate, netPayload(t, `[{"Name":"lab"}]`))
	assert.Equal(t, opstore.StateFailedClean, r.State)
	assert.Equal(t, opstore.ReasonNotPerformed, r.Reason)
	assert.Empty(t, n.calls)
	assert.Nil(t, x.vmm.proc("vm-a"))
}

// The executor refuses physical networks whose access VLANs are invalid.
func TestVLANAttachRefusesInvalidVLANs(t *testing.T) {
	x := newHx(t)
	for _, vs := range [][]uint16{{0}, {4095}, {120, 120}} {
		assert.Error(t, x.exec.AttachNetworks(newFakeNetwork(), []ch.Physnet{{Name: "lab", AccessVLANs: vs}}), "%v", vs)
	}
}

// When the bridge of running VMs' access VLAN NICs stops filtering VLANs
// (the report says NOT_FILTERING), the signed NIC state stops naming their
// VLAN at once, and the next network reconcile sets their TAPs down without
// re-asserting them (the signed state then shows them not active); once the
// bridge filters again, the reconcile re-asserts each on its recorded VLAN
// only and they forward again.
func TestVLANBridgeStopsFiltering(t *testing.T) {
	v := newVLANHx(t)
	a, b := "vm-a", "vm-b"
	ab, bb := rid(), rid()
	a120 := multiAuth(vlanNIC("eth0", "lab", 120, macOnlyMode))
	b121 := multiAuth(vlanNIC("eth0", "lab", 121, noneMode))
	require.Equal(t, opstore.StateCompleted, v.run(a, ab, kCreate, authPayload(t, netsFor(a120), a120)).State)
	require.Equal(t, opstore.StateCompleted, v.run(b, bb, kCreate, authPayload(t, netsFor(b121), b121)).State)
	ctx := context.Background()
	st, err := v.exec.VMNetworkState(ctx, a, ab)
	require.NoError(t, err)
	require.Equal(t, uint32(120), st[0].GetAccessVlan())

	v.notFiltering = true
	st, err = v.exec.VMNetworkState(ctx, a, ab)
	require.NoError(t, err)
	assert.Zero(t, st[0].GetAccessVlan(), "no VLAN is signed while the bridge does not filter")

	v.n.set(func(n *fakeNetwork) { n.calls = nil })
	rep, err := v.exec.ReconcileNetwork(ctx)
	require.NoError(t, err)
	assert.Len(t, rep.Deactivated, 2)
	assert.Empty(t, rep.Orphans)
	assert.NotContains(t, v.n.calls, "prepare", "never re-asserted while the bridge does not filter")
	for _, vm := range []string{a, b} {
		assert.False(t, v.n.tap(vm).up, "%s is set down", vm)
	}
	st, err = v.exec.VMNetworkState(ctx, a, ab)
	require.NoError(t, err)
	assert.False(t, st[0].GetActive())
	assert.Zero(t, st[0].GetAccessVlan())

	v.notFiltering = false
	rep, err = v.exec.ReconcileNetwork(ctx)
	require.NoError(t, err)
	assert.Empty(t, rep.Drift)
	assert.Equal(t, netlife.Segment{AccessVLAN: 120, MTU: 1500}, v.n.tap(a).seg)
	assert.Equal(t, netlife.Segment{AccessVLAN: 121, MTU: 1500}, v.n.tap(b).seg)
	assert.True(t, v.n.tap(a).up)
	assert.True(t, v.n.tap(b).up)
}

// A NIC without an authorisation on the host's own access VLAN is set down
// the same way when its bridge stops filtering VLANs, and forwards again on
// its recorded VLAN once it filters again.
func TestVLANHostVLANBridgeStopsFiltering(t *testing.T) {
	x, n := newSegHx(t, labSegment)
	vm := "vm-a"
	require.Equal(t, opstore.StateCompleted, x.run(vm, rid(), kCreate, netPayload(t, oneNetwork)).State)
	filtering := true
	x.exec.SetPhysnetState(func() *providerv1.PhysnetState {
		if !filtering {
			return &providerv1.PhysnetState{Name: "dev", Reason: "NOT_FILTERING"}
		}
		return &providerv1.PhysnetState{Name: "dev", Ready: true, Mtu: labSegment.MTU,
			AccessVlans: []*providerv1.VLANRange{{First: 120, Last: 120}}}
	})
	filtering = false
	rep, err := x.exec.ReconcileNetwork(context.Background())
	require.NoError(t, err)
	assert.Len(t, rep.Deactivated, 1)
	assert.False(t, n.tap(vm).up)
	filtering = true
	_, err = x.exec.ReconcileNetwork(context.Background())
	require.NoError(t, err)
	assert.True(t, n.tap(vm).up)
	assert.Equal(t, labSegment, n.tap(vm).seg)
}
