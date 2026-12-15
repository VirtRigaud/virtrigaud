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
	"net"
	"net/netip"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/projectbeskar/virtrigaud/internal/agent/netlife"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

var allAntiSpoofCaps = []string{"antispoof-mac", "antispoof-ipv4", "antispoof-ipv6"}

func capsPhysnet(caps ...string) func() *providerv1.PhysnetState {
	return func() *providerv1.PhysnetState {
		st := devPhysnet()
		st.Capabilities = caps
		return st
	}
}

func modeAuth(m providerv1.AntiSpoofMode, addrs ...*providerv1.AuthorizedAddress) *providerv1.NetworkAuthorization {
	a := claimedAuth(claimedMAC, addrs...)
	a.Nics[0].AntiSpoof = m
	return a
}

const strictMode, macOnlyMode = providerv1.AntiSpoofMode_ANTI_SPOOF_MODE_STRICT, providerv1.AntiSpoofMode_ANTI_SPOOF_MODE_MAC_ONLY

// A Strict NIC's TAP is prepared filtered in Strict and activated with
// exactly its claimed MAC and addresses; a MACOnly NIC's with its MAC and no
// address.
func TestNetworkAntiSpoofActivation(t *testing.T) {
	a10 := addr4(192, 0, 2, 10, 24)
	for name, tc := range map[string]struct {
		auth  *providerv1.NetworkAuthorization
		mode  netlife.AntiSpoof
		addrs []netip.Addr
	}{
		"strict":   {modeAuth(strictMode, a10), netlife.AntiSpoofStrict, []netip.Addr{netip.MustParseAddr("192.0.2.10")}},
		"MACOnly":  {modeAuth(macOnlyMode), netlife.AntiSpoofMACOnly, nil},
		"no mode":  {claimedAuth(claimedMAC, a10), netlife.AntiSpoofNone, nil},
		"strict 0": {modeAuth(strictMode), netlife.AntiSpoofStrict, nil},
	} {
		t.Run(name, func(t *testing.T) {
			x, n := newNetHx(t)
			x.exec.SetPhysnetState(capsPhysnet(allAntiSpoofCaps...))
			vm, b := "vm-a", rid()
			require.Equal(t, opstore.StateCompleted, x.run(vm, b, kCreate, authPayload(t, `[{"Name":"eth0"}]`, tc.auth)).State)
			require.Equal(t, opstore.StateCompleted, x.run(vm, b, kPowerOff, nil).State)
			v := x.run(vm, b, kPowerOn, powerPayload(t, providerv1.PowerOp_POWER_OP_ON, tc.auth))
			require.Equal(t, opstore.StateCompleted, v.State, "reason %s", v.Reason)
			tap := n.tap(vm)
			require.True(t, tap.up)
			assert.Equal(t, tc.mode, tap.mode)
			assert.Equal(t, tc.mode, tap.allow.Mode)
			if tc.mode == netlife.AntiSpoofNone {
				assert.True(t, tap.allow.Empty())
				return
			}
			require.Len(t, tap.allow.MACs, 1)
			assert.Equal(t, net.HardwareAddr(claimedMAC), tap.allow.MACs[0])
			got, ok := tap.allow.Addrs()
			require.True(t, ok)
			assert.Equal(t, tc.addrs, got)
		})
	}
}

// A mode is realised only while the physical network reports its
// capabilities: at Create, and again at every power-on.
func TestNetworkAntiSpoofNeedsCapabilities(t *testing.T) {
	for name, tc := range map[string]struct {
		auth *providerv1.NetworkAuthorization
		caps []string
	}{
		"strict without capabilities":  {modeAuth(strictMode), nil},
		"strict with MAC only":         {modeAuth(strictMode), []string{"antispoof-mac"}},
		"MACOnly without capabilities": {modeAuth(macOnlyMode), nil},
	} {
		t.Run(name, func(t *testing.T) {
			x, n := newNetHx(t)
			x.exec.SetPhysnetState(capsPhysnet(tc.caps...))
			vm, b := "vm-a", rid()
			v := x.run(vm, b, kCreate, authPayload(t, `[{"Name":"eth0"}]`, tc.auth))
			assert.Equal(t, opstore.ReasonNotPerformed, v.Reason)
			assert.Nil(t, n.tap(vm), "nothing was made")
		})
	}
	// The capability is gone by the power-on (the helper's nft broke).
	x, n := newNetHx(t)
	x.exec.SetPhysnetState(capsPhysnet(allAntiSpoofCaps...))
	vm, b := "vm-a", rid()
	auth := modeAuth(strictMode, addr4(192, 0, 2, 10, 24))
	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kCreate, authPayload(t, `[{"Name":"eth0"}]`, auth)).State)
	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kPowerOff, nil).State)
	x.exec.SetPhysnetState(capsPhysnet())
	v := x.run(vm, b, kPowerOn, powerPayload(t, providerv1.PowerOp_POWER_OP_ON, auth))
	assert.Equal(t, opstore.ReasonNotPerformed, v.Reason)
	assert.False(t, n.tap(vm).up, "the VM was not started")
}

// A power-on never changes a NIC's mode; a reboot (the VM runs) never
// changes its addresses, while a power-on of the stopped VM replaces them
// and activates the new set.
func TestNetworkAntiSpoofPowerChanges(t *testing.T) {
	a10, a11 := addr4(192, 0, 2, 10, 24), addr4(192, 0, 2, 11, 24)
	start := func(t *testing.T) (*hx, *fakeNetwork, string, []byte) {
		x, n := newNetHx(t)
		x.exec.SetPhysnetState(capsPhysnet(allAntiSpoofCaps...))
		vm, b := "vm-a", rid()
		require.Equal(t, opstore.StateCompleted, x.run(vm, b, kCreate, authPayload(t, `[{"Name":"eth0"}]`, modeAuth(strictMode, a10))).State)
		return x, n, vm, b
	}
	t.Run("mode change refused", func(t *testing.T) {
		x, n, vm, b := start(t)
		require.Equal(t, opstore.StateCompleted, x.run(vm, b, kPowerOff, nil).State)
		v := x.run(vm, b, kPowerOn, powerPayload(t, providerv1.PowerOp_POWER_OP_ON, modeAuth(macOnlyMode)))
		assert.Equal(t, opstore.ReasonNotPerformed, v.Reason)
		assert.False(t, n.tap(vm).up)
	})
	t.Run("reboot keeps addresses", func(t *testing.T) {
		x, n, vm, b := start(t)
		require.True(t, n.tap(vm).up)
		v := x.run(vm, b, kReboot, powerPayload(t, providerv1.PowerOp_POWER_OP_REBOOT, modeAuth(strictMode, a11)))
		assert.Equal(t, opstore.ReasonNotPerformed, v.Reason)
		got, _ := n.tap(vm).allow.Addrs()
		assert.Equal(t, []netip.Addr{netip.MustParseAddr("192.0.2.10")}, got, "the running NIC's allow-set is unchanged")
	})
	t.Run("power-on replaces addresses", func(t *testing.T) {
		x, n, vm, b := start(t)
		require.Equal(t, opstore.StateCompleted, x.run(vm, b, kPowerOff, nil).State)
		v := x.run(vm, b, kPowerOn, powerPayload(t, providerv1.PowerOp_POWER_OP_ON, modeAuth(strictMode, a11)))
		require.Equal(t, opstore.StateCompleted, v.State, "reason %s", v.Reason)
		got, _ := n.tap(vm).allow.Addrs()
		assert.Equal(t, []netip.Addr{netip.MustParseAddr("192.0.2.11")}, got)
	})
}

// The VM answer's NIC state is what the host reads back: a running Strict
// NIC is active with its filter's addresses; a stopped one is not active;
// a NIC whose filter is not intact enforces nothing; and the addresses
// are the filter's, not the record's.
func TestNetworkVMNetworkState(t *testing.T) {
	ctx := context.Background()
	x, n := newNetHx(t)
	x.exec.SetPhysnetState(capsPhysnet(allAntiSpoofCaps...))
	vm, b := "vm-a", rid()
	require.Equal(t, opstore.StateCompleted,
		x.run(vm, b, kCreate, authPayload(t, `[{"Name":"eth0"}]`, modeAuth(strictMode, addr4(192, 0, 2, 10, 24)))).State)
	st, err := x.exec.VMNetworkState(ctx, vm, b)
	require.NoError(t, err)
	require.Len(t, st, 1)
	assert.Equal(t, "net0", st[0].GetName())
	assert.Equal(t, claimedMAC, st[0].GetMac())
	assert.True(t, st[0].GetActive())
	assert.Equal(t, providerv1.EnforcedAntiSpoof_ENFORCED_ANTI_SPOOF_STRICT, st[0].GetEnforced())
	assert.Equal(t, [][]byte{{192, 0, 2, 10}}, st[0].GetAuthorizedIps())

	// The host's filter holds another set than the record (narrowed by the
	// host): the answer says what the host enforces.
	n.set(func(n *fakeNetwork) {
		for _, tp := range n.taps {
			tp.allow.Prefixes = nil
		}
	})
	st, err = x.exec.VMNetworkState(ctx, vm, b)
	require.NoError(t, err)
	assert.Empty(t, st[0].GetAuthorizedIps(), "the answer reports the read-back allow-set, not the record's")

	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kPowerOff, nil).State)
	st, err = x.exec.VMNetworkState(ctx, vm, b)
	require.NoError(t, err)
	assert.False(t, st[0].GetActive(), "a stopped VM's NIC is not active")

	none, err := x.exec.VMNetworkState(ctx, "vm-unknown", b)
	require.NoError(t, err)
	assert.Empty(t, none)
}

// A power-on resumed without its request never starts a Strict NIC from its
// recorded addresses (they may have been released while it was stopped); a
// reboot resumed without its request (the VM runs: its addresses are held)
// is performed.
func TestNetworkAntiSpoofResumedPowerOn(t *testing.T) {
	x, n := newNetHx(t)
	x.exec.SetPhysnetState(capsPhysnet(allAntiSpoofCaps...))
	vm, b := "vm-a", rid()
	auth := modeAuth(strictMode, addr4(192, 0, 2, 10, 24))
	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kCreate, authPayload(t, `[{"Name":"eth0"}]`, auth)).State)
	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kReboot, nil).State, "a resumed reboot of the running VM")
	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kPowerOff, nil).State)
	v := x.run(vm, b, kPowerOn, nil)
	assert.Equal(t, opstore.ReasonNotPerformed, v.Reason)
	assert.False(t, n.tap(vm).up)
}

// The network reconcile runs at every network report, not only at the
// agent's start: a running VM's filtered TAP that the net helper set down
// (it restarted without its table, or could not read it) is attached and
// activated again with its allow-set; a VM with a step running is left to
// its operation, and its TAP is not reported as an orphan.
func TestNetworkPeriodicReconcileRepairs(t *testing.T) {
	x, n := newNetHx(t)
	x.exec.SetPhysnetState(capsPhysnet(allAntiSpoofCaps...))
	vm, b := "vm-a", rid()
	require.Equal(t, opstore.StateCompleted,
		x.run(vm, b, kCreate, authPayload(t, `[{"Name":"eth0"}]`, modeAuth(strictMode, addr4(192, 0, 2, 10, 24)))).State)
	down := func() {
		n.set(func(n *fakeNetwork) {
			for _, tp := range n.taps {
				tp.up, tp.allow = false, netlife.AllowSet{}
			}
		})
	}
	down()
	release := x.exec.HoldVMForTest(vm)
	rep, err := x.exec.ReconcileNetwork(context.Background())
	require.NoError(t, err)
	assert.False(t, n.tap(vm).up, "a VM with a step running is left to its operation")
	assert.Empty(t, rep.Orphans, "the TAP of a VM left out is not an orphan")
	assert.NotEmpty(t, rep.Drift)
	release()
	rep, err = x.exec.ReconcileNetwork(context.Background())
	require.NoError(t, err)
	tap := n.tap(vm)
	require.True(t, tap.up, "the running VM's TAP is activated again")
	assert.Equal(t, netlife.AntiSpoofStrict, tap.allow.Mode)
	got, _ := tap.allow.Addrs()
	assert.Equal(t, []netip.Addr{netip.MustParseAddr("192.0.2.10")}, got)
	assert.Len(t, rep.Activated, 1)
}

// A NIC is reported not active only when its TAP is down or behind an
// intact deny-all filter: an up TAP whose filter is not intact may forward
// (reported active, enforcing nothing), so the manager never releases its
// addresses on it (before, it was reported not active).
func TestNetworkVMNetworkStateActiveUnlessDenied(t *testing.T) {
	ctx := context.Background()
	x, n := newNetHx(t)
	x.exec.SetPhysnetState(capsPhysnet(allAntiSpoofCaps...))
	vm, b := "vm-a", rid()
	require.Equal(t, opstore.StateCompleted,
		x.run(vm, b, kCreate, authPayload(t, `[{"Name":"eth0"}]`, modeAuth(strictMode, addr4(192, 0, 2, 10, 24)))).State)
	for name, tc := range map[string]struct {
		notIntact, deny, active bool
		enforced                providerv1.EnforcedAntiSpoof
	}{
		"not intact, active":   {notIntact: true, active: true, enforced: providerv1.EnforcedAntiSpoof_ENFORCED_ANTI_SPOOF_NONE},
		"not intact, deny-all": {notIntact: true, deny: true, active: true, enforced: providerv1.EnforcedAntiSpoof_ENFORCED_ANTI_SPOOF_NONE},
		"intact deny-all":      {deny: true, active: false, enforced: providerv1.EnforcedAntiSpoof_ENFORCED_ANTI_SPOOF_STRICT},
		"intact active":        {active: true, enforced: providerv1.EnforcedAntiSpoof_ENFORCED_ANTI_SPOOF_STRICT},
	} {
		n.set(func(n *fakeNetwork) {
			for _, tp := range n.taps {
				tp.notIntact, tp.deny = tc.notIntact, tc.deny
			}
		})
		st, err := x.exec.VMNetworkState(ctx, vm, b)
		require.NoError(t, err, name)
		require.Len(t, st, 1, name)
		assert.Equal(t, tc.active, st[0].GetActive(), name)
		assert.Equal(t, tc.enforced, st[0].GetEnforced(), name)
	}
}

// A VM's NIC state is no answer while the host has a TAP of the asked
// placement that the VM's record does not name (the record was lost): that
// TAP may forward (before, a VM without a record was answered with no NIC).
// A TAP of another placement of the VM does not count.
func TestNetworkVMNetworkStateUnrecordedTap(t *testing.T) {
	ctx := context.Background()
	x, n := newNetHx(t)
	vm, b, other := "vm-x", rid(), rid()
	stamp := netlife.Stamp{VMUID: vm, NIC: netlife.FirstNIC, BindingID: other, OpID: rid()}
	name, _ := netlife.TapName(stamp.ID())
	n.set(func(n *fakeNetwork) { n.taps[name] = &fakeTap{stamp: stamp, owner: 4242, up: true} })
	st, err := x.exec.VMNetworkState(ctx, vm, b)
	require.NoError(t, err, "a TAP of another placement")
	assert.Empty(t, st)
	stamp.BindingID = b
	n.set(func(n *fakeNetwork) { n.taps[name].stamp = stamp })
	_, err = x.exec.VMNetworkState(ctx, vm, b)
	assert.Error(t, err, "a TAP of the placement and no record")

	// A recorded VM with a TAP its record does not name.
	y, m := newNetHx(t)
	vm2, b2 := "vm-a", rid()
	require.Equal(t, opstore.StateCompleted, y.run(vm2, b2, kCreate, netPayload(t, oneNetwork)).State)
	extra := netlife.Stamp{VMUID: vm2, NIC: "net1", BindingID: b2, OpID: rid()}
	en, _ := netlife.TapName(extra.ID())
	m.set(func(n *fakeNetwork) { n.taps[en] = &fakeTap{stamp: extra, owner: 4242} })
	_, err = y.exec.VMNetworkState(ctx, vm2, b2)
	assert.Error(t, err, "a TAP of the placement its record does not name")
}

// Once StopAll began (its power buttons pressed, the VMs not yet killed),
// the network reconcile activates no TAP again: a concurrent reconcile
// would otherwise bring up the TAP of a VM being killed.
func TestNetworkReconcileStopsWithStopAll(t *testing.T) {
	x, n := newNetHx(t)
	x.exec.SetPhysnetState(capsPhysnet(allAntiSpoofCaps...))
	vm, b := "vm-a", rid()
	require.Equal(t, opstore.StateCompleted,
		x.run(vm, b, kCreate, authPayload(t, `[{"Name":"eth0"}]`, modeAuth(strictMode, addr4(192, 0, 2, 10, 24)))).State)
	n.set(func(n *fakeNetwork) {
		for _, tp := range n.taps {
			tp.up = false
		}
	})
	x.exec.BeginStopForTest()
	rep, err := x.exec.ReconcileNetwork(context.Background())
	require.NoError(t, err)
	assert.Empty(t, rep.Activated)
	assert.False(t, n.tap(vm).up, "the TAP of a VM being stopped was activated again")
}
