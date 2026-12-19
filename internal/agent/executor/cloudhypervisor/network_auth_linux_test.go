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
	"crypto/sha256"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// devPhysnet is the harness's physical network dev as the agent reports it:
// ready, untagged, MTU 1500.
func devPhysnet() *providerv1.PhysnetState {
	return &providerv1.PhysnetState{Name: "dev", Ready: true, Mtu: 1500, Untagged: true}
}

func devAuth(names ...string) *providerv1.NetworkAuthorization {
	a := &providerv1.NetworkAuthorization{Version: 1}
	for _, n := range names {
		a.Nics = append(a.Nics, &providerv1.NICAuthorization{Name: n, CatalogEntry: "lab", PhysicalNetwork: "dev", Mtu: 1500,
			GuestMtu: 1500, AntiSpoof: providerv1.AntiSpoofMode_ANTI_SPOOF_MODE_NONE})
	}
	return a
}

// authPayload is a Create request with networks_json and auth.
func authPayload(t *testing.T, networks string, auth *providerv1.NetworkAuthorization) []byte {
	d := sha256.Sum256([]byte("image"))
	img := `{"URL":"https://images.example.com/base.raw","Format":"raw","Checksum":"` + hexs(d[:]) + `","ChecksumType":"sha256"}`
	b, err := proto.Marshal(&providerv1.CreateRequest{Name: "vm", ImageJson: img, ClassJson: smallClass, NetworksJson: networks,
		UserData: []byte("#cloud-config\n"), NetworkAuthorization: auth})
	require.NoError(t, err)
	return b
}

func powerPayload(t *testing.T, op providerv1.PowerOp, auth *providerv1.NetworkAuthorization) []byte {
	b, err := proto.Marshal(&providerv1.PowerRequest{Op: op, NetworkAuthorization: auth})
	require.NoError(t, err)
	return b
}

// A Create with a network authorisation realises its NIC on the host's
// physical network under the spec name (not the physnet name), and a
// power-on with the same authorisation starts it.
func TestNetworkAuthorizedCreateAndPowerOn(t *testing.T) {
	x, n := newNetHx(t)
	x.exec.SetPhysnetState(devPhysnet)
	vm, b := "vm-a", rid()
	v := x.run(vm, b, kCreate, authPayload(t, `[{"Name":"eth0"}]`, devAuth("eth0")))
	require.Equal(t, opstore.StateCompleted, v.State, "reason %s", v.Reason)
	require.NotNil(t, n.tap(vm))
	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kPowerOff, nil).State)
	v = x.run(vm, b, kPowerOn, powerPayload(t, providerv1.PowerOp_POWER_OP_ON, devAuth("eth0")))
	require.Equal(t, opstore.StateCompleted, v.State, "reason %s", v.Reason)
	assert.True(t, n.tap(vm).up)
}

// A Create whose authorisation does not match the request or this host is
// refused before anything is made.
func TestNetworkAuthorizedCreateRefusals(t *testing.T) {
	mtu9000 := devAuth("eth0")
	mtu9000.Nics[0].Mtu, mtu9000.Nics[0].GuestMtu = 9000, 9000
	otherPhysnet := devAuth("eth0")
	otherPhysnet.Nics[0].PhysicalNetwork = "prod"
	vlan := devAuth("eth0")
	vlan.Nics[0].AccessVlan = 120
	macOnly := devAuth("eth0")
	macOnly.Nics[0].AntiSpoof = providerv1.AntiSpoofMode_ANTI_SPOOF_MODE_MAC_ONLY
	for name, tc := range map[string]struct {
		nets  string
		auth  *providerv1.NetworkAuthorization
		state func() *providerv1.PhysnetState
	}{
		"other name":                  {`[{"Name":"eth1"}]`, devAuth("eth0"), devPhysnet},
		"no network asked":            {``, devAuth("eth0"), devPhysnet},
		"two authorised, one asked":   {`[{"Name":"eth0"}]`, devAuth("eth0", "eth1"), devPhysnet},
		"other physical network":      {`[{"Name":"eth0"}]`, otherPhysnet, devPhysnet},
		"MTU differs from the host's": {`[{"Name":"eth0"}]`, mtu9000, devPhysnet},
		"access VLAN":                 {`[{"Name":"eth0"}]`, vlan, devPhysnet},
		"MACOnly":                     {`[{"Name":"eth0"}]`, macOnly, devPhysnet},
		"no physnet state":            {`[{"Name":"eth0"}]`, devAuth("eth0"), nil},
		"physnet not ready": {`[{"Name":"eth0"}]`, devAuth("eth0"), func() *providerv1.PhysnetState {
			return &providerv1.PhysnetState{Name: "dev", Reason: "BRIDGE_MISSING"}
		}},
		"bridge filters VLANs": {`[{"Name":"eth0"}]`, devAuth("eth0"), func() *providerv1.PhysnetState {
			return &providerv1.PhysnetState{Name: "dev", Ready: true, Mtu: 1500}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			x, n := newNetHx(t)
			state := tc.state
			if state == nil {
				state = func() *providerv1.PhysnetState { return nil }
			}
			x.exec.SetPhysnetState(state)
			v := x.run("vm-a", rid(), kCreate, authPayload(t, tc.nets, tc.auth))
			assert.Equal(t, opstore.ReasonNotPerformed, v.Reason)
			assert.Nil(t, x.vmm.proc("vm-a"))
			assert.Empty(t, n.calls)
		})
	}
}

// A power-on whose authorisation names another physical network than the
// VM's NIC, or that the host no longer realises, is not performed: the VM
// stays off.
func TestNetworkAuthorizedPowerOnRefusals(t *testing.T) {
	otherPhysnet := devAuth("eth0")
	otherPhysnet.Nics[0].PhysicalNetwork = "prod"
	for name, auth := range map[string]*providerv1.NetworkAuthorization{
		"other physical network": otherPhysnet,
		"two NICs":               devAuth("eth0", "eth1"),
	} {
		t.Run(name, func(t *testing.T) {
			x, n := newNetHx(t)
			x.exec.SetPhysnetState(devPhysnet)
			vm, b := "vm-a", rid()
			require.Equal(t, opstore.StateCompleted, x.run(vm, b, kCreate, authPayload(t, `[{"Name":"eth0"}]`, devAuth("eth0"))).State)
			require.Equal(t, opstore.StateCompleted, x.run(vm, b, kPowerOff, nil).State)
			v := x.run(vm, b, kPowerOn, powerPayload(t, providerv1.PowerOp_POWER_OP_ON, auth))
			assert.Equal(t, opstore.ReasonNotPerformed, v.Reason)
			assert.False(t, n.tap(vm).up, "the VM was not started")
		})
	}
}

// A power-on run without its request (a step resumed after an agent
// restart: the request is held in memory only) is checked against the
// authorisation recorded on the VM's NIC at Create: refused when the host no
// longer realises it exactly, performed when it does.
func TestNetworkAuthorizedPowerOnWithoutRequest(t *testing.T) {
	x, n := newNetHx(t)
	state := devPhysnet()
	x.exec.SetPhysnetState(func() *providerv1.PhysnetState { return proto.CloneOf(state) })
	vm, b := "vm-a", rid()
	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kCreate, authPayload(t, `[{"Name":"eth0"}]`, devAuth("eth0"))).State)
	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kPowerOff, nil).State)

	for name, edit := range map[string]func(*providerv1.PhysnetState){
		"MTU changed":      func(s *providerv1.PhysnetState) { s.Mtu = 9000 },
		"not ready":        func(s *providerv1.PhysnetState) { s.Ready = false },
		"filters VLANs":    func(s *providerv1.PhysnetState) { s.Untagged = false },
		"another physnet":  func(s *providerv1.PhysnetState) { s.Name = "prod" },
		"no report at all": nil,
	} {
		t.Run(name, func(t *testing.T) {
			state = devPhysnet()
			if edit != nil {
				edit(state)
			} else {
				state = nil
			}
			v := x.run(vm, b, kPowerOn, nil)
			assert.Equal(t, opstore.ReasonNotPerformed, v.Reason)
			assert.False(t, n.tap(vm).up, "the VM was not started")
		})
	}
	state = devPhysnet()
	v := x.run(vm, b, kPowerOn, nil)
	require.Equal(t, opstore.StateCompleted, v.State, "reason %s", v.Reason)
	assert.True(t, n.tap(vm).up)
}

// A VM created without an authorisation keeps the first one it is started
// under, and a later start without its request is checked against it.
func TestNetworkAuthorizationRecordedAtFirstPowerOn(t *testing.T) {
	x, n := newNetHx(t)
	state := devPhysnet()
	x.exec.SetPhysnetState(func() *providerv1.PhysnetState { return proto.CloneOf(state) })
	vm, b := "vm-a", rid()
	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kCreate, authPayload(t, `[{"Name":"dev"}]`, nil)).State)
	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kPowerOff, nil).State)
	v := x.run(vm, b, kPowerOn, powerPayload(t, providerv1.PowerOp_POWER_OP_ON, devAuth("eth0")))
	require.Equal(t, opstore.StateCompleted, v.State, "reason %s", v.Reason)
	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kPowerOff, nil).State)
	state.Mtu = 9000
	v = x.run(vm, b, kPowerOn, nil)
	assert.Equal(t, opstore.ReasonNotPerformed, v.Reason)
	assert.False(t, n.tap(vm).up)
}

// A start without its request of a VM whose NIC was realised without an
// authorisation (created before authorisations, the agent restarted before
// a first authorised start was recorded) is checked against the host's
// current physical network: the NIC's, reported ready and untagged.
func TestUnauthorizedNICStartWithoutRequest(t *testing.T) {
	x, n := newNetHx(t)
	state := devPhysnet()
	x.exec.SetPhysnetState(func() *providerv1.PhysnetState { return proto.CloneOf(state) })
	vm, b := "vm-a", rid()
	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kCreate, authPayload(t, `[{"Name":"dev"}]`, nil)).State)
	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kPowerOff, nil).State)
	for name, edit := range map[string]func(*providerv1.PhysnetState){
		"not ready":       func(s *providerv1.PhysnetState) { s.Ready = false },
		"filters VLANs":   func(s *providerv1.PhysnetState) { s.Untagged = false },
		"another physnet": func(s *providerv1.PhysnetState) { s.Name = "prod" },
		"no report":       nil,
	} {
		t.Run(name, func(t *testing.T) {
			state = devPhysnet()
			if edit != nil {
				edit(state)
			} else {
				state = nil
			}
			v := x.run(vm, b, kPowerOn, nil)
			assert.Equal(t, opstore.ReasonNotPerformed, v.Reason)
			assert.False(t, n.tap(vm).up, "the VM was not started")
		})
	}
	state = devPhysnet()
	v := x.run(vm, b, kPowerOn, nil)
	require.Equal(t, opstore.StateCompleted, v.State, "reason %s", v.Reason)
	assert.True(t, n.tap(vm).up)
}

// A VM whose NIC was realised under an authorisation is never started by a
// power-on or reboot that carries none.
func TestAuthorizedNICStartWithoutAuthorization(t *testing.T) {
	x, n := newNetHx(t)
	vm, b := "vm-a", rid()
	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kCreate, authPayload(t, `[{"Name":"eth0"}]`, devAuth("eth0"))).State)
	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kPowerOff, nil).State)
	v := x.run(vm, b, kPowerOn, powerPayload(t, providerv1.PowerOp_POWER_OP_ON, nil))
	assert.Equal(t, opstore.ReasonNotPerformed, v.Reason)
	assert.False(t, n.tap(vm).up, "the VM was not started")
	v = x.run(vm, b, kPowerOn, powerPayload(t, providerv1.PowerOp_POWER_OP_ON, devAuth("eth0")))
	require.Equal(t, opstore.StateCompleted, v.State, "reason %s", v.Reason)
	assert.True(t, n.tap(vm).up)
}

// A Create that asks for no network is realised under an authorisation of no
// NICs (the manager's positive statement that the VM has none), and under
// none; a power-on with an authorisation of no NICs starts it. An
// authorisation that names NICs for it is refused, and so is a power-on
// whose authorisation names NICs the VM does not have.
func TestNetworkAuthorizedNoNICs(t *testing.T) {
	for name, nets := range map[string]string{"empty": ``, "null": `null`, "empty list": `[]`} {
		for aname, auth := range map[string]*providerv1.NetworkAuthorization{
			"zero-NIC authorisation": {Version: 1},
			"no authorisation":       nil,
		} {
			t.Run(name+"/"+aname, func(t *testing.T) {
				x, n := newNetHx(t)
				x.exec.SetPhysnetState(devPhysnet)
				vm, b := "vm-a", rid()
				v := x.run(vm, b, kCreate, authPayload(t, nets, auth))
				require.Equal(t, opstore.StateCompleted, v.State, "reason %s", v.Reason)
				assert.Nil(t, n.tap(vm), "no NIC is made")
				require.Equal(t, opstore.StateCompleted, x.run(vm, b, kPowerOff, nil).State)
				v = x.run(vm, b, kPowerOn, powerPayload(t, providerv1.PowerOp_POWER_OP_ON, &providerv1.NetworkAuthorization{Version: 1}))
				assert.Equal(t, opstore.StateCompleted, v.State, "reason %s", v.Reason)
			})
		}
	}

	t.Run("NICs authorised, none asked", func(t *testing.T) {
		x, n := newNetHx(t)
		x.exec.SetPhysnetState(devPhysnet)
		v := x.run("vm-a", rid(), kCreate, authPayload(t, ``, devAuth("eth0")))
		assert.Equal(t, opstore.ReasonNotPerformed, v.Reason)
		assert.Nil(t, x.vmm.proc("vm-a"))
		assert.Empty(t, n.calls)
	})

	t.Run("power-on authorises NICs the VM lacks", func(t *testing.T) {
		x, n := newNetHx(t)
		x.exec.SetPhysnetState(devPhysnet)
		vm, b := "vm-a", rid()
		require.Equal(t, opstore.StateCompleted, x.run(vm, b, kCreate, authPayload(t, ``, &providerv1.NetworkAuthorization{Version: 1})).State)
		require.Equal(t, opstore.StateCompleted, x.run(vm, b, kPowerOff, nil).State)
		v := x.run(vm, b, kPowerOn, powerPayload(t, providerv1.PowerOp_POWER_OP_ON, devAuth("eth0")))
		assert.Equal(t, opstore.ReasonNotPerformed, v.Reason)
		assert.Nil(t, n.tap(vm))
	})

	t.Run("power-on of a VM with a NIC under a zero-NIC authorisation", func(t *testing.T) {
		x, n := newNetHx(t)
		x.exec.SetPhysnetState(devPhysnet)
		vm, b := "vm-a", rid()
		require.Equal(t, opstore.StateCompleted, x.run(vm, b, kCreate, authPayload(t, `[{"Name":"eth0"}]`, devAuth("eth0"))).State)
		require.Equal(t, opstore.StateCompleted, x.run(vm, b, kPowerOff, nil).State)
		before := *n.tap(vm)
		v := x.run(vm, b, kPowerOn, powerPayload(t, providerv1.PowerOp_POWER_OP_ON, &providerv1.NetworkAuthorization{Version: 1}))
		assert.Equal(t, opstore.ReasonNotPerformed, v.Reason)
		require.NotNil(t, n.tap(vm), "the VM's NIC is kept")
		assert.Equal(t, before, *n.tap(vm), "the NIC record is unchanged and the TAP stays down")
		assert.False(t, n.tap(vm).up)
	})
}
