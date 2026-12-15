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
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	ch "github.com/projectbeskar/virtrigaud/internal/agent/executor/cloudhypervisor"
	"github.com/projectbeskar/virtrigaud/internal/agent/netlife"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// The multi-NIC harness: a host with two physical networks, dev (untagged,
// MTU 1500) and san (untagged, MTU 9000), each with its own bridge.
var multiSegs = map[string]netlife.Segment{"dev": {}, "san": {MTU: 9000}}

// multiPhysnets is the agent's network report of dev and san; a filtering
// net helper (every anti-spoofing capability).
func multiPhysnets() []*providerv1.PhysnetState {
	return []*providerv1.PhysnetState{
		{Name: "dev", Ready: true, Mtu: 1500, Untagged: true, Capabilities: allAntiSpoofCaps},
		{Name: "san", Ready: true, Mtu: 9000, Untagged: true, Capabilities: allAntiSpoofCaps},
	}
}

func newMultiHx(t *testing.T) (*hx, *fakeNetwork) {
	x := newHx(t)
	n := newFakeNetwork()
	n.segs = multiSegs
	require.NoError(t, x.exec.AttachNetworks(n, []ch.Physnet{{Name: "dev", Segment: multiSegs["dev"]},
		{Name: "san", Segment: multiSegs["san"]}}))
	x.exec.SetPhysnetStates(multiPhysnets)
	return x, n
}

// nicOn is an authorised NIC on physnet (MTU per the harness).
func nicOn(name, physnet string, mode providerv1.AntiSpoofMode) *providerv1.NICAuthorization {
	mtu := uint32(1500)
	if physnet == "san" {
		mtu = 9000
	}
	return &providerv1.NICAuthorization{Name: name, CatalogEntry: "e-" + physnet, PhysicalNetwork: physnet, Mtu: mtu, GuestMtu: mtu,
		AntiSpoof: mode}
}

// multiAuth authorises nics, in order.
func multiAuth(nics ...*providerv1.NICAuthorization) *providerv1.NetworkAuthorization {
	return &providerv1.NetworkAuthorization{Version: 1, Nics: nics}
}

// netsFor is the networks_json of auth's NICs.
func netsFor(auth *providerv1.NetworkAuthorization) string {
	var parts []string
	for _, n := range auth.GetNics() {
		parts = append(parts, fmt.Sprintf(`{"Name":%q}`, n.GetName()))
	}
	return "[" + strings.Join(parts, ",") + "]"
}

const noneMode = providerv1.AntiSpoofMode_ANTI_SPOOF_MODE_NONE

// threeNICs: eth0 on dev (MACOnly), eth1 on san (None), eth2 on dev (None).
func threeNICs() *providerv1.NetworkAuthorization {
	return multiAuth(nicOn("eth0", "dev", macOnlyMode), nicOn("eth1", "san", noneMode), nicOn("eth2", "dev", noneMode))
}

// A Create with three authorised NICs on two physical networks realises
// each NIC on its own physical network with that network's segment, in
// order (net0, net1, net2), adds them to the VMM in that order with their
// derived MACs, and starts the VM with all three forwarding. A power cycle
// keeps the names, MACs and order; a Delete releases every TAP.
func TestMultiNICCreateOnTwoPhysnets(t *testing.T) {
	x, n := newMultiHx(t)
	vm, b := "vm-a", rid()
	auth := threeNICs()
	v := x.run(vm, b, kCreate, authPayload(t, netsFor(auth), auth))
	require.Equal(t, opstore.StateCompleted, v.State, "reason %s", v.Reason)

	want := []struct {
		physnet string
		seg     netlife.Segment
		mode    netlife.AntiSpoof
	}{{"dev", netlife.Segment{}, netlife.AntiSpoofMACOnly}, {"san", netlife.Segment{MTU: 9000}, netlife.AntiSpoofNone},
		{"dev", netlife.Segment{}, netlife.AntiSpoofNone}}
	nets := x.vmm.proc(vm).nets
	require.Len(t, nets, 3)
	for i, w := range want {
		tp := n.tapN(vm, i)
		require.NotNil(t, tp, "NIC %d", i)
		assert.Equal(t, w.physnet, tp.physnet, "NIC %d", i)
		assert.Equal(t, w.seg, tp.seg, "NIC %d", i)
		assert.Equal(t, w.mode, tp.mode, "NIC %d", i)
		assert.True(t, tp.up, "NIC %d forwards", i)
		assert.Equal(t, fmt.Sprintf("net%d", i), nets[i].cfg.ID)
		assert.Equal(t, netlife.DeriveMAC(netlife.AttachmentID{VMUID: vm, NIC: netlife.NICName(i)}).String(), nets[i].cfg.MAC)
	}
	st, err := x.exec.VMNetworkState(context.Background(), vm, b)
	require.NoError(t, err)
	require.Len(t, st, 3)
	for i := range st {
		assert.Equal(t, netlife.NICName(i), st[i].GetName())
		assert.True(t, st[i].GetActive())
	}
	assert.Equal(t, providerv1.EnforcedAntiSpoof_ENFORCED_ANTI_SPOOF_MAC_ONLY, st[0].GetEnforced())

	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kPowerOff, nil).State)
	for i := range 3 {
		assert.False(t, n.tapN(vm, i).up, "NIC %d stopped", i)
	}
	v = x.run(vm, b, kPowerOn, powerPayload(t, providerv1.PowerOp_POWER_OP_ON, threeNICs()))
	require.Equal(t, opstore.StateCompleted, v.State, "reason %s", v.Reason)
	again := x.vmm.proc(vm).nets
	require.Len(t, again, 3)
	for i := range 3 {
		assert.Equal(t, nets[i].cfg, again[i].cfg, "NIC %d keeps its name and MAC", i)
		assert.True(t, n.tapN(vm, i).up)
	}

	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kDelete, nil).State)
	for i := range 3 {
		assert.Nil(t, n.tapN(vm, i), "NIC %d released", i)
	}
}

// Two to four NICs, mixed physical networks: every NIC is realised.
func TestMultiNICCounts(t *testing.T) {
	for count := 2; count <= 4; count++ {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			x, n := newMultiHx(t)
			var nics []*providerv1.NICAuthorization
			for i := range count {
				nics = append(nics, nicOn(fmt.Sprintf("eth%d", i), []string{"dev", "san"}[i%2], noneMode))
			}
			auth := multiAuth(nics...)
			v := x.run("vm-a", rid(), kCreate, authPayload(t, netsFor(auth), auth))
			require.Equal(t, opstore.StateCompleted, v.State, "reason %s", v.Reason)
			assert.Len(t, x.vmm.proc("vm-a").nets, count)
			for i := range count {
				require.NotNil(t, n.tapN("vm-a", i))
				assert.Equal(t, []string{"dev", "san"}[i%2], n.tapN("vm-a", i).physnet)
			}
		})
	}
}

// MaxNICs NICs are realised; one more is refused before anything is made.
func TestMultiNICMax(t *testing.T) {
	x, n := newNetHx(t)
	nets := "[" + strings.Repeat(`{"Name":"dev"},`, ch.MaxNICs-1) + `{"Name":"dev"}]`
	v := x.run("vm-a", rid(), kCreate, netPayload(t, nets))
	require.Equal(t, opstore.StateCompleted, v.State, "reason %s", v.Reason)
	assert.Len(t, x.vmm.proc("vm-a").nets, ch.MaxNICs)
	for i := range ch.MaxNICs {
		assert.NotNil(t, n.tapN("vm-a", i), "NIC %d", i)
	}

	x, n = newNetHx(t)
	v = x.run("vm-a", rid(), kCreate, netPayload(t, "["+strings.Repeat(`{"Name":"dev"},`, ch.MaxNICs)+`{"Name":"dev"}]`))
	assert.Equal(t, opstore.ReasonNotPerformed, v.Reason)
	assert.Empty(t, n.calls)
}

// Two NICs that both set a gateway are refused before anything is made,
// with or without an authorisation; one gateway is realised.
func TestMultiNICOneGateway(t *testing.T) {
	auth := multiAuth(nicOn("eth0", "dev", noneMode), nicOn("eth1", "san", noneMode))
	for name, pl := range map[string]func(t *testing.T) []byte{
		"authorised": func(t *testing.T) []byte {
			return authPayload(t, `[{"Name":"eth0","Gateway":"10.0.0.1"},{"Name":"eth1","Gateway":"10.1.0.1"}]`, auth)
		},
	} {
		t.Run(name, func(t *testing.T) {
			x, n := newMultiHx(t)
			v := x.run("vm-a", rid(), kCreate, pl(t))
			assert.Equal(t, opstore.ReasonNotPerformed, v.Reason)
			assert.Nil(t, x.vmm.proc("vm-a"))
			assert.Empty(t, n.calls)
		})
	}
	x, n := newNetHx(t)
	v := x.run("vm-a", rid(), kCreate, netPayload(t, `[{"Name":"dev","Gateway":"10.0.0.1"},{"Name":"dev","Gateway":"10.0.0.2"}]`))
	assert.Equal(t, opstore.ReasonNotPerformed, v.Reason, "without an authorisation")
	assert.Empty(t, n.calls)

	x, _ = newMultiHx(t)
	v = x.run("vm-a", rid(), kCreate, authPayload(t, `[{"Name":"eth0","Gateway":"10.0.0.1"},{"Name":"eth1"}]`, auth))
	require.Equal(t, opstore.StateCompleted, v.State, "reason %s", v.Reason)
	assert.Len(t, x.vmm.proc("vm-a").nets, 2)
}

// A Create without an authorisation asks for several NICs on the host's one
// physical network: realised. On a host with several physical networks, a
// NIC without an authorisation is refused, whatever it names: a request's
// name never chooses the physical network.
func TestMultiNICUnauthorized(t *testing.T) {
	x, n := newNetHx(t)
	v := x.run("vm-a", rid(), kCreate, netPayload(t, `[{"Name":"dev"},{"Name":"dev"}]`))
	require.Equal(t, opstore.StateCompleted, v.State, "reason %s", v.Reason)
	assert.Len(t, x.vmm.proc("vm-a").nets, 2)
	require.NotNil(t, n.tapN("vm-a", 1))
	assert.Equal(t, "dev", n.tapN("vm-a", 1).physnet)

	for _, nets := range []string{`[{"Name":"san"}]`, `[{"Name":"dev"}]`, `[{}]`, `[{"Name":"dev"},{"Name":"san"}]`} {
		t.Run(nets, func(t *testing.T) {
			x, n := newMultiHx(t)
			v := x.run("vm-a", rid(), kCreate, netPayload(t, nets))
			assert.Equal(t, opstore.ReasonNotPerformed, v.Reason)
			assert.Nil(t, x.vmm.proc("vm-a"))
			assert.Empty(t, n.calls)
		})
	}
}

// One NIC that cannot be realised on its own physical network refuses the
// whole Create before anything is made: the other NICs' networks being fine
// never lets a VM be created with a subset.
func TestMultiNICOneNotRealisable(t *testing.T) {
	sanDown := func() []*providerv1.PhysnetState {
		s := multiPhysnets()
		s[1] = &providerv1.PhysnetState{Name: "san", Reason: "BRIDGE_MISSING"}
		return s
	}
	sanNoCaps := func() []*providerv1.PhysnetState {
		s := multiPhysnets()
		s[1].Capabilities = nil
		return s
	}
	sanFilters := func() []*providerv1.PhysnetState {
		s := multiPhysnets()
		s[1].Untagged = false
		return s
	}
	wrongMTU := multiAuth(nicOn("eth0", "dev", noneMode), nicOn("eth1", "san", noneMode))
	wrongMTU.Nics[1].Mtu, wrongMTU.Nics[1].GuestMtu = 1500, 1500
	for name, tc := range map[string]struct {
		auth  *providerv1.NetworkAuthorization
		state func() []*providerv1.PhysnetState
	}{
		"second physnet not ready": {multiAuth(nicOn("eth0", "dev", noneMode), nicOn("eth1", "san", noneMode)), sanDown},
		"second physnet unknown": {multiAuth(nicOn("eth0", "dev", noneMode), nicOn("eth1", "san", noneMode),
			nicOn("eth2", "prod", noneMode)), multiPhysnets},
		"second NIC's mode not enforced there": {multiAuth(nicOn("eth0", "dev", noneMode), nicOn("eth1", "san", macOnlyMode)),
			sanNoCaps},
		"second physnet filters VLANs":          {multiAuth(nicOn("eth0", "dev", noneMode), nicOn("eth1", "san", noneMode)), sanFilters},
		"second NIC's MTU is not its physnet's": {wrongMTU, multiPhysnets},
	} {
		t.Run(name, func(t *testing.T) {
			x, n := newMultiHx(t)
			x.exec.SetPhysnetStates(tc.state)
			v := x.run("vm-a", rid(), kCreate, authPayload(t, netsFor(tc.auth), tc.auth))
			assert.Equal(t, opstore.ReasonNotPerformed, v.Reason)
			assert.Nil(t, x.vmm.proc("vm-a"))
			assert.Empty(t, n.calls, "nothing is made")
		})
	}
}

// A failure at NIC k (prepare, open, vm.add-net refused, vm.add-net
// dropped so the read-back misses it) after NICs 0..k-1 succeeded fails
// the launch: the VMM is discarded, every TAP of the launch is released,
// and the Create is not performed. It is never a running VM with fewer
// NICs.
func TestMultiNICPartialFailure(t *testing.T) {
	stages := map[string]func(x *hx, n *fakeNetwork, nic string){
		"prepare": func(_ *hx, n *fakeNetwork, nic string) {
			n.set(func(n *fakeNetwork) { n.failNIC = map[string]string{nic: "prepare"} })
		},
		"open": func(_ *hx, n *fakeNetwork, nic string) {
			n.set(func(n *fakeNetwork) { n.failNIC = map[string]string{nic: "open"} })
		},
		"add-net refused": func(x *hx, _ *fakeNetwork, nic string) {
			x.vmm.knobs(func(f *fakeVMM) { f.addNetFailID = nic })
		},
		"add-net dropped (read-back)": func(x *hx, _ *fakeNetwork, nic string) {
			x.vmm.knobs(func(f *fakeVMM) { f.addNetDropID = nic })
		},
		"filter refused on that NIC": func(_ *hx, n *fakeNetwork, nic string) {
			n.set(func(n *fakeNetwork) { n.refuseFilter = map[string]bool{nic: true} })
		},
	}
	for stage, inject := range stages {
		for k := range 3 {
			t.Run(fmt.Sprintf("%s at NIC %d", stage, k), func(t *testing.T) {
				x, n := newMultiHx(t)
				auth := multiAuth(nicOn("eth0", "dev", macOnlyMode), nicOn("eth1", "san", macOnlyMode),
					nicOn("eth2", "dev", macOnlyMode))
				inject(x, n, netlife.NICName(k))
				v := x.run("vm-a", rid(), kCreate, authPayload(t, netsFor(auth), auth))
				assert.NotEqual(t, opstore.StateCompleted, v.State)
				assert.Equal(t, opstore.ReasonNotPerformed, v.Reason)
				assert.Nil(t, x.vmm.proc("vm-a"), "the VMM is discarded")
				for i := range 3 {
					assert.Nil(t, n.tapN("vm-a", i), "NIC %d's TAP is released", i)
				}
			})
		}
	}
}

// A failure at NIC k whose release then fails leaves the launch in doubt
// (its TAPs held in the record), never not performed and never running.
func TestMultiNICPartialFailureReleaseFails(t *testing.T) {
	x, n := newMultiHx(t)
	auth := threeNICs()
	x.vmm.knobs(func(f *fakeVMM) { f.addNetFailID = "net2" })
	n.set(func(n *fakeNetwork) { n.releaseErr = errors.New("helper down") })
	v := x.run("vm-a", rid(), kCreate, authPayload(t, netsFor(auth), auth))
	assert.Equal(t, opstore.StateOutcomeUnknown, v.State)
	assert.NotEqual(t, opstore.ReasonNotPerformed, v.Reason)
	assert.Nil(t, x.vmm.proc("vm-a"), "the VM is not running")
	rec, err := os.ReadFile(filepath.Join(x.opts.StateDir, "vms", "vm-a.json"))
	require.NoError(t, err)
	for i := range 3 {
		assert.NotNil(t, n.tapN("vm-a", i), "NIC %d's TAP is held", i)
		assert.Contains(t, string(rec), `"name":"net`+fmt.Sprint(i)+`"`, "NIC %d stays recorded", i)
	}
}

// After an agent restart every NIC of a VM is re-asserted on its own
// physical network with its segment and filter mode: a running VM's TAPs,
// left down by a crash, are activated again; a stopped VM's TAPs, gone with
// a host reboot, are made again and left down.
func TestMultiNICRecoveryAfterRestart(t *testing.T) {
	x, n := newMultiHx(t)
	running, stopped := "vm-a", "vm-b"
	auth := threeNICs()
	require.Equal(t, opstore.StateCompleted, x.run(running, rid(), kCreate, authPayload(t, netsFor(auth), auth)).State)
	sb := rid()
	require.Equal(t, opstore.StateCompleted, x.run(stopped, sb, kCreate, authPayload(t, netsFor(auth), threeNICs())).State)
	require.Equal(t, opstore.StateCompleted, x.run(stopped, sb, kPowerOff, nil).State)
	n.set(func(n *fakeNetwork) {
		for i := range 3 {
			rn, _ := netlife.TapName(netlife.AttachmentID{VMUID: running, NIC: netlife.NICName(i)})
			sn, _ := netlife.TapName(netlife.AttachmentID{VMUID: stopped, NIC: netlife.NICName(i)})
			n.taps[rn].up = false // left down by a crash
			delete(n.taps, sn)    // gone with a host reboot
		}
	})

	x.restart()
	require.NoError(t, x.exec.AttachNetworks(n, []ch.Physnet{{Name: "dev", Segment: multiSegs["dev"]},
		{Name: "san", Segment: multiSegs["san"]}}))
	x.exec.SetPhysnetStates(multiPhysnets)
	rep, err := x.exec.ReconcileNetwork(context.Background())
	require.NoError(t, err)
	assert.Len(t, rep.Recreated, 3)
	assert.Len(t, rep.Adopted, 3)
	for i, physnet := range []string{"dev", "san", "dev"} {
		for _, vm := range []string{running, stopped} {
			tp := n.tapN(vm, i)
			require.NotNil(t, tp, "%s NIC %d made again", vm, i)
			assert.Equal(t, physnet, tp.physnet)
			assert.Equal(t, multiSegs[physnet], tp.seg)
			assert.Equal(t, vm == running, tp.up, "%s NIC %d forwarding follows the VM", vm, i)
		}
	}
	assert.Equal(t, netlife.AntiSpoofMACOnly, n.tapN(running, 0).mode, "the filter mode is re-applied")
	assert.Len(t, rep.Activated, 3)
}

// The agent stops after a three-NIC launch, in the middle of the NICs'
// vm.add-net (NIC 1 refused, so the VMM holds NIC 0 only) or before a host
// reboot: after the restart the launch's inspection counts it done (all
// three NICs recorded), and the boot runs the VM with all three NICs, in
// order, each on its own physical network; never with fewer.
func TestMultiNICLaunchInDoubtRecovered(t *testing.T) {
	for name, tc := range map[string]struct {
		knobs, after func(f *fakeVMM)
		vmmGone      bool
	}{
		"host reboot": {vmmGone: true},
		"in the middle of add-net": {knobs: func(f *fakeVMM) { f.addNetFailID, f.killNoop = "net1", true },
			after: func(f *fakeVMM) { f.addNetFailID, f.killNoop = "", false }},
	} {
		t.Run(name, func(t *testing.T) {
			x, n := newMultiHx(t)
			x.onNewExec = func(e *ch.Executor) {
				require.NoError(t, e.AttachNetworks(n, []ch.Physnet{{Name: "dev", Segment: multiSegs["dev"]},
					{Name: "san", Segment: multiSegs["san"]}}))
				e.SetPhysnetStates(multiPhysnets)
			}
			vm, b := "vm-a", rid()
			auth := threeNICs()
			ref := x.crashedLaunch(vm, b, authPayload(t, netsFor(auth), auth), tc.knobs, tc.after)
			p := x.vmm.proc(vm)
			require.NotNil(t, p, "a VMM of the launch is there")
			if tc.vmmGone {
				x.vmm.exit(p)
			}
			x.restart()
			v := x.view(ref)
			require.Equal(t, opstore.StateCompleted, v.State, "reason %s", v.Reason)
			require.NotNil(t, x.vmm.proc(vm))
			nets := x.vmm.proc(vm).nets
			require.Len(t, nets, 3, "the VM runs with every NIC")
			for i, physnet := range []string{"dev", "san", "dev"} {
				assert.Equal(t, netlife.NICName(i), nets[i].cfg.ID)
				assert.Equal(t, physnet, n.tapN(vm, i).physnet)
				assert.True(t, n.tapN(vm, i).up)
			}
		})
	}
}
