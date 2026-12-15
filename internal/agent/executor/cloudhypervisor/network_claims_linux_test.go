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
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/projectbeskar/virtrigaud/internal/agent/netlife"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

var claimedMAC = []byte{0x02, 0xaa, 0xbb, 0xcc, 0xdd, 0x01}

const claimedMACText = "02:aa:bb:cc:dd:01"

// claimedAuth is devAuth("eth0") with a claimed MAC and addresses.
func claimedAuth(mac []byte, addrs ...*providerv1.AuthorizedAddress) *providerv1.NetworkAuthorization {
	a := devAuth("eth0")
	a.Nics[0].Mac = mac
	a.Nics[0].Addresses = addrs
	return a
}

func addr4(a, b, c, d byte, prefix uint32) *providerv1.AuthorizedAddress {
	return &providerv1.AuthorizedAddress{Ip: []byte{a, b, c, d}, PrefixLen: prefix}
}

// nicsOf is the NIC records of vm's VM record.
func nicsOf(t *testing.T, x *hx, vm string) []map[string]any {
	raw, err := os.ReadFile(filepath.Join(x.opts.StateDir, "vms", vm+".json"))
	require.NoError(t, err)
	var rec struct {
		NICs []map[string]any `json:"nics"`
	}
	require.NoError(t, json.Unmarshal(raw, &rec))
	return rec.NICs
}

// A Create that claims a MAC and addresses realises its NIC with that MAC
// (the TAP, the VMM's NIC and the record), not the derived one; a Create
// without a claimed MAC keeps the derived MAC.
func TestNetworkClaimedMACIsTheNICsMAC(t *testing.T) {
	derived := netlife.DeriveMAC(netlife.AttachmentID{VMUID: "vm-a", NIC: netlife.FirstNIC}).String()
	for name, tc := range map[string]struct {
		auth *providerv1.NetworkAuthorization
		want string
	}{
		"claimed MAC":     {claimedAuth(claimedMAC), claimedMACText},
		"claimed + addrs": {claimedAuth(claimedMAC, addr4(192, 0, 2, 10, 24)), claimedMACText},
		"no MAC claimed":  {devAuth("eth0"), derived},
	} {
		t.Run(name, func(t *testing.T) {
			x, _ := newNetHx(t)
			v := x.run("vm-a", rid(), kCreate, authPayload(t, `[{"Name":"eth0"}]`, tc.auth))
			require.Equal(t, opstore.StateCompleted, v.State, "reason %s", v.Reason)
			p := x.vmm.proc("vm-a")
			require.NotNil(t, p)
			require.Len(t, p.nets, 1)
			assert.Equal(t, tc.want, p.nets[0].cfg.MAC)
			nics := nicsOf(t, x, "vm-a")
			require.Len(t, nics, 1)
			assert.Equal(t, tc.want, nics[0]["mac"])
		})
	}
}

// A record written before claims (an authorisation without MAC or
// addresses) carries neither member, and a power-on without claims is still
// accepted against it.
func TestNetworkOldRecordWithoutClaims(t *testing.T) {
	x, n := newNetHx(t)
	vm, b := "vm-a", rid()
	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kCreate, authPayload(t, `[{"Name":"eth0"}]`, devAuth("eth0"))).State)
	nics := nicsOf(t, x, vm)
	auth, ok := nics[0]["authorized"].(map[string]any)
	require.True(t, ok)
	assert.NotContains(t, auth, "mac")
	assert.NotContains(t, auth, "addresses")
	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kPowerOff, nil).State)
	v := x.run(vm, b, kPowerOn, powerPayload(t, providerv1.PowerOp_POWER_OP_ON, devAuth("eth0")))
	require.Equal(t, opstore.StateCompleted, v.State, "reason %s", v.Reason)
	assert.True(t, n.tap(vm).up)
}

// A power-on or reboot's claims must be the NIC's: the same MAC and
// addresses are accepted; another MAC, a MAC on a NIC created with its
// derived one that is not the derived one, and other addresses are a
// definite refusal and the VM stays off.
func TestNetworkPowerOnClaims(t *testing.T) {
	other := []byte{0x02, 0xaa, 0xbb, 0xcc, 0xdd, 0x02}
	derived := netlife.DeriveMAC(netlife.AttachmentID{VMUID: "vm-a", NIC: netlife.FirstNIC})
	a10, a11 := addr4(192, 0, 2, 10, 24), addr4(192, 0, 2, 11, 24)
	for name, tc := range map[string]struct {
		create  *providerv1.NetworkAuthorization
		power   *providerv1.NetworkAuthorization
		refused bool
	}{
		"same MAC":                     {claimedAuth(claimedMAC), claimedAuth(claimedMAC), false},
		"same MAC and addresses":       {claimedAuth(claimedMAC, a10), claimedAuth(claimedMAC, a10), false},
		"different MAC":                {claimedAuth(claimedMAC), claimedAuth(other), true},
		"MAC dropped, addresses kept":  {claimedAuth(claimedMAC, a10), claimedAuth(nil, a10), false},
		"derived NIC, other MAC":       {devAuth("eth0"), claimedAuth(claimedMAC), true},
		"derived NIC, its derived MAC": {devAuth("eth0"), claimedAuth(derived), false},
		// A stopped VM's power-on replaces its addresses (nothing forwards
		// under the old set); a reboot never does (TestNetworkRebootKeepsAddresses).
		"other address":              {claimedAuth(claimedMAC, a10), claimedAuth(claimedMAC, a11), false},
		"address added":              {claimedAuth(claimedMAC), claimedAuth(claimedMAC, a10), false},
		"address removed":            {claimedAuth(claimedMAC, a10), claimedAuth(claimedMAC), false},
		"addresses in another order": {claimedAuth(claimedMAC, a10, a11), claimedAuth(claimedMAC, a11, a10), false},
		"prefix changed":             {claimedAuth(claimedMAC, a10), claimedAuth(claimedMAC, addr4(192, 0, 2, 10, 25)), false},
	} {
		t.Run(name, func(t *testing.T) {
			x, n := newNetHx(t)
			vm, b := "vm-a", rid()
			require.Equal(t, opstore.StateCompleted, x.run(vm, b, kCreate, authPayload(t, `[{"Name":"eth0"}]`, tc.create)).State)
			require.Equal(t, opstore.StateCompleted, x.run(vm, b, kPowerOff, nil).State)
			v := x.run(vm, b, kPowerOn, powerPayload(t, providerv1.PowerOp_POWER_OP_ON, tc.power))
			if tc.refused {
				assert.Equal(t, opstore.ReasonNotPerformed, v.Reason)
				assert.False(t, n.tap(vm).up, "the VM was not started")
				return
			}
			require.Equal(t, opstore.StateCompleted, v.State, "reason %s", v.Reason)
			assert.True(t, n.tap(vm).up)
		})
	}
}

// A power-on resumed without its request is checked against the recorded
// authorisation, which carries the claims: it is performed.
func TestNetworkPowerOnWithoutRequestKeepsClaims(t *testing.T) {
	x, n := newNetHx(t)
	vm, b := "vm-a", rid()
	auth := claimedAuth(claimedMAC, addr4(192, 0, 2, 10, 24))
	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kCreate, authPayload(t, `[{"Name":"eth0"}]`, auth)).State)
	nics := nicsOf(t, x, vm)
	rec, ok := nics[0]["authorized"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, claimedMACText, rec["mac"])
	assert.NotEmpty(t, rec["addresses"])
	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kPowerOff, nil).State)
	v := x.run(vm, b, kPowerOn, nil)
	require.Equal(t, opstore.StateCompleted, v.State, "reason %s", v.Reason)
	assert.True(t, n.tap(vm).up)
}

// A networks_json static IP must be one of the NIC's authorised addresses; a
// NIC without addresses may name none once an authorisation is present.
func TestNetworkStaticIPMustBeAuthorised(t *testing.T) {
	a10 := addr4(192, 0, 2, 10, 24)
	for name, tc := range map[string]struct {
		nets    string
		auth    *providerv1.NetworkAuthorization
		refused bool
	}{
		"authorised":                  {`[{"Name":"eth0","StaticIP":"192.0.2.10","Prefix":24}]`, claimedAuth(claimedMAC, a10), false},
		"authorised, no prefix given": {`[{"Name":"eth0","StaticIP":"192.0.2.10"}]`, claimedAuth(claimedMAC, a10), false},
		"another address":             {`[{"Name":"eth0","StaticIP":"192.0.2.99","Prefix":24}]`, claimedAuth(claimedMAC, a10), true},
		"another prefix":              {`[{"Name":"eth0","StaticIP":"192.0.2.10","Prefix":16}]`, claimedAuth(claimedMAC, a10), true},
		"not an IP":                   {`[{"Name":"eth0","StaticIP":"nope"}]`, claimedAuth(claimedMAC, a10), true},
		"NIC without addresses":       {`[{"Name":"eth0","StaticIP":"192.0.2.10","Prefix":24}]`, claimedAuth(claimedMAC), true},
		"no static IP asked":          {`[{"Name":"eth0"}]`, claimedAuth(claimedMAC, a10), false},
	} {
		t.Run(name, func(t *testing.T) {
			x, _ := newNetHx(t)
			v := x.run("vm-a", rid(), kCreate, authPayload(t, tc.nets, tc.auth))
			if tc.refused {
				assert.Equal(t, opstore.ReasonNotPerformed, v.Reason)
				assert.Nil(t, x.vmm.proc("vm-a"))
				return
			}
			require.Equal(t, opstore.StateCompleted, v.State, "reason %s", v.Reason)
		})
	}
}

// Without an authorisation a Create with a static IP behaves as before
// (the request is accepted), and its seed has no network-config; with one,
// the seed carries the rendered network-config.
func TestNetworkSeedNetworkConfig(t *testing.T) {
	x, _ := newNetHx(t)
	require.Equal(t, opstore.StateCompleted, x.run("vm-a", rid(), kCreate,
		authPayload(t, `[{"Name":"dev","StaticIP":"192.0.2.10","Prefix":24}]`, nil)).State)
	require.NotNil(t, x.stor.seedOf("vm-a"))
	assert.Empty(t, x.stor.seedOf("vm-a").NetworkConfig)

	auth := claimedAuth(claimedMAC, addr4(192, 0, 2, 10, 24))
	v := x.run("vm-b", rid(), kCreate, authPayload(t,
		`[{"Name":"eth0","StaticIP":"192.0.2.10","Prefix":24,"Gateway":"192.0.2.1","DNS":"192.0.2.53"}]`, auth))
	require.Equal(t, opstore.StateCompleted, v.State, "reason %s", v.Reason)
	seed := x.stor.seedOf("vm-b")
	require.NotNil(t, seed)
	assert.Equal(t, `version: 2
ethernets:
  "eth0":
    match:
      macaddress: "02:aa:bb:cc:dd:01"
    mtu: 1500
    dhcp4: false
    dhcp6: false
    addresses:
      - "192.0.2.10/24"
    routes:
      - to: default
        via: "192.0.2.1"
    nameservers:
      addresses:
        - "192.0.2.53"
`, string(seed.NetworkConfig))

	// A gateway outside the NIC's prefixes is refused before anything is made.
	v = x.run("vm-c", rid(), kCreate, authPayload(t,
		`[{"Name":"eth0","StaticIP":"192.0.2.10","Prefix":24,"Gateway":"198.51.100.1"}]`, auth))
	assert.Equal(t, opstore.ReasonNotPerformed, v.Reason)
}
