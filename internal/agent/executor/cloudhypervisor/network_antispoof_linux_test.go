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
