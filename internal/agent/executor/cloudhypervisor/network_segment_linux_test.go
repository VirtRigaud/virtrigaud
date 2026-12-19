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

	"github.com/projectbeskar/virtrigaud/internal/agent/executor"
	ch "github.com/projectbeskar/virtrigaud/internal/agent/executor/cloudhypervisor"
	"github.com/projectbeskar/virtrigaud/internal/agent/netlife"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// labSegment is the segment of the tests' VLAN physical network.
var labSegment = netlife.Segment{AccessVLAN: 120, MTU: 9000}

// newSegHx is the harness with a network backend on physical network dev
// configured with seg (the backend refuses another recorded segment).
func newSegHx(t *testing.T, seg netlife.Segment) (*hx, *fakeNetwork) {
	x := newHx(t)
	n := newFakeNetwork()
	n.seg = &seg
	require.NoError(t, x.exec.AttachNetwork(n, "dev", seg))
	// The agent's network report of dev: ready, filtering VLANs when seg
	// has an access VLAN.
	x.exec.SetPhysnetState(func() *providerv1.PhysnetState {
		st := &providerv1.PhysnetState{Name: "dev", Ready: true, Mtu: seg.MTU, Untagged: seg.AccessVLAN == 0}
		if seg.AccessVLAN != 0 {
			st.AccessVlans = []*providerv1.VLANRange{{First: uint32(seg.AccessVLAN), Last: uint32(seg.AccessVLAN)}}
		}
		return st
	})
	return x, n
}

// recordedSegment reads the segment vm's record holds for its NIC.
func (x *hx) recordedSegment(vm string) netlife.Segment {
	b, err := os.ReadFile(filepath.Join(x.opts.StateDir, "vms", vm+".json"))
	require.NoError(x.t, err)
	var rec struct {
		NICs []struct {
			Segment netlife.Segment `json:"segment"`
		} `json:"nics"`
	}
	require.NoError(x.t, json.Unmarshal(b, &rec))
	require.Len(x.t, rec.NICs, 1)
	return rec.NICs[0].Segment
}

// A Create on a physical network with an access VLAN and an MTU records
// them with the NIC and prepares its TAP on them; a power-on prepares it on
// the recorded ones again; the VMM is given no MTU (its NIC configuration
// has none).
func TestNetworkSegmentRecorded(t *testing.T) {
	x, n := newSegHx(t, labSegment)
	vm, b := "vm-a", rid()
	v := x.run(vm, b, kCreate, netPayload(t, oneNetwork))
	require.Equal(t, opstore.StateCompleted, v.State, "reason %s", v.Reason)
	assert.Equal(t, labSegment, x.recordedSegment(vm))
	require.NotNil(t, n.tap(vm))
	assert.Equal(t, labSegment, n.tap(vm).seg)
	assert.True(t, n.tap(vm).up)
	p := x.vmm.proc(vm)
	require.Len(t, p.nets, 1)
	assert.Equal(t, ch.NetConfig{ID: netlife.FirstNIC, MAC: p.nets[0].cfg.MAC, NumQueues: 2, QueueSize: 256}, p.nets[0].cfg,
		"the VMM is given no MTU")

	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kPowerOff, nil).State)
	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kPowerOn, nil).State)
	assert.Equal(t, labSegment, n.tap(vm).seg)
	assert.True(t, n.tap(vm).up)

	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kDelete, nil).State)
	assert.Nil(t, n.tap(vm), "the TAP is released with its VLAN membership")
	x.nothingLeft(vm)
}

// After an agent restart (and a host reboot that removed the TAPs) the
// reconcile makes each recorded TAP again on its recorded VLAN and MTU, not
// forwarding; a running VM's existing TAP has its segment re-asserted and
// keeps forwarding.
func TestNetworkSegmentReconcile(t *testing.T) {
	x, n := newSegHx(t, labSegment)
	running, stopped := "vm-a", "vm-b"
	require.Equal(t, opstore.StateCompleted, x.run(running, rid(), kCreate, netPayload(t, oneNetwork)).State)
	sb := rid()
	require.Equal(t, opstore.StateCompleted, x.run(stopped, sb, kCreate, netPayload(t, oneNetwork)).State)
	require.Equal(t, opstore.StateCompleted, x.run(stopped, sb, kPowerOff, nil).State)
	sn, _ := netlife.TapName(netlife.AttachmentID{VMUID: stopped, NIC: netlife.FirstNIC})
	rn, _ := netlife.TapName(netlife.AttachmentID{VMUID: running, NIC: netlife.FirstNIC})
	n.set(func(n *fakeNetwork) {
		delete(n.taps, sn)                 // gone with a host reboot
		n.taps[rn].seg = netlife.Segment{} // drifted
	})

	x.restart()
	require.NoError(t, x.exec.AttachNetwork(n, "dev", labSegment))
	rep, err := x.exec.ReconcileNetwork(context.Background())
	require.NoError(t, err)
	require.NotNil(t, n.tap(stopped), "the stopped VM's TAP is made again")
	assert.Equal(t, labSegment, n.tap(stopped).seg, "with its recorded VLAN and MTU")
	assert.False(t, n.tap(stopped).up)
	assert.Equal(t, labSegment, n.tap(running).seg, "the running VM's TAP has its segment re-asserted")
	assert.True(t, n.tap(running).up)
	assert.Len(t, rep.Recreated, 1)
	assert.Len(t, rep.Adopted, 1)
	// The drifted TAP had no MTU: flagged as not its entry's, and
	// re-asserted (nothing else is drift).
	require.Len(t, rep.Drift, 1)
	assert.Contains(t, rep.Drift[0].Detail, "MTU")
}

// A NIC's entry MTU goes with every activation (a power-on and the network
// reconcile), so the backend can check the TAP it set up against it; the
// guest's own MTU is the seed's, rendered per NIC.
func TestNetworkActivationCarriesTheEntryMTU(t *testing.T) {
	x, n := newSegHx(t, labSegment)
	vm := "vm-mtu"
	b := rid()
	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kCreate, netPayload(t, oneNetwork)).State)
	assert.EqualValues(t, labSegment.MTU, n.tap(vm).allow.ExpectMTU, "the boot's activation")
	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kPowerOff, nil).State)
	n.tap(vm).allow = netlife.AllowSet{}
	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kPowerOn, nil).State)
	assert.EqualValues(t, labSegment.MTU, n.tap(vm).allow.ExpectMTU, "the power-on's activation")
}

// When the host's physical network is reconfigured with another VLAN or MTU,
// a recorded NIC is never moved: the reconcile sets its TAP down, reports it
// as drift and never re-asserts it, and a power-on is refused (not
// performed). A new launch releases the earlier TAP and makes the NIC on the
// new segment.
func TestNetworkSegmentChangedRefused(t *testing.T) {
	x, n := newSegHx(t, labSegment)
	vm, b := "vm-a", rid()
	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kCreate, netPayload(t, oneNetwork)).State)
	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kPowerOff, nil).State)

	moved := netlife.Segment{AccessVLAN: 130, MTU: 9000}
	x.restart()
	n.set(func(n *fakeNetwork) { n.seg = &moved })
	require.NoError(t, x.exec.AttachNetwork(n, "dev", moved))
	// Its TAP forwards (as a running VM's would): it is set down.
	tapName, _ := netlife.TapName(netlife.AttachmentID{VMUID: vm, NIC: netlife.FirstNIC})
	n.set(func(n *fakeNetwork) { n.taps[tapName].up = true })
	rep, err := x.exec.ReconcileNetwork(context.Background())
	require.NoError(t, err)
	assert.Len(t, rep.Drift, 1)
	assert.Len(t, rep.Deactivated, 1)
	assert.False(t, n.tap(vm).up, "the TAP is set down")
	assert.Equal(t, labSegment, n.tap(vm).seg, "the TAP is left on its recorded VLAN")
	assert.Equal(t, labSegment, x.recordedSegment(vm))

	v := x.run(vm, b, kPowerOn, nil)
	assert.Equal(t, opstore.StateFailedClean, v.State, "a power-on on a reconfigured physical network is not performed")
	assert.False(t, n.tap(vm).up)

	op := executor.Operation{OpID: rid(), VMUID: vm, BindingID: b, Kind: kCreate, Payload: netPayload(t, oneNetwork)}
	require.NoError(t, x.exec.Run(context.Background(), op, executor.Step{Name: ch.StepLaunch}))
	assert.Equal(t, moved, x.recordedSegment(vm), "a new launch records the new segment")
	assert.Equal(t, moved, n.tap(vm).seg, "and makes the TAP on it")
	assert.Contains(t, n.calls, "release", "after releasing the earlier TAP")
}

// A request field never selects the VLAN: a network naming one is refused
// on a VLAN physical network too.
func TestNetworkSegmentNotRequested(t *testing.T) {
	x, n := newSegHx(t, labSegment)
	v := x.run("vm-a", rid(), kCreate, netPayload(t, `[{"Name":"dev","VLAN":130}]`))
	assert.NotEqual(t, opstore.StateCompleted, v.State)
	assert.Empty(t, n.calls)
}
