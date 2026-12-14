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

package cloudhypervisor

import (
	"net/netip"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

func cfgAddr(s string, prefix uint32) *providerv1.AuthorizedAddress {
	return &providerv1.AuthorizedAddress{Ip: netip.MustParseAddr(s).AsSlice(), PrefixLen: prefix}
}

func cfgAuth(addrs ...*providerv1.AuthorizedAddress) *providerv1.NetworkAuthorization {
	return &providerv1.NetworkAuthorization{Version: 1, Nics: []*providerv1.NICAuthorization{{Name: "eth0", PhysicalNetwork: "dev",
		Mtu: 1500, GuestMtu: 1400, Addresses: addrs}}}
}

const cfgMAC = "02:AA:BB:CC:DD:01"

func TestNetworkConfigFor(t *testing.T) {
	for name, tc := range map[string]struct {
		auth *providerv1.NetworkAuthorization
		net  networkJSON
		want string
	}{
		"v4 and v6 with gateway and DNS": {
			// The addresses come out sorted (v4 before v6) whatever their order.
			cfgAuth(cfgAddr("2001:db8::10", 64), cfgAddr("192.0.2.10", 24)),
			networkJSON{Gateway: "192.0.2.1", DNS: "192.0.2.53, 2001:db8::53,not-an-ip,192.0.2.53"},
			`version: 2
ethernets:
  "eth0":
    match:
      macaddress: "02:aa:bb:cc:dd:01"
    mtu: 1400
    dhcp4: false
    dhcp6: false
    addresses:
      - "192.0.2.10/24"
      - "2001:db8::10/64"
    routes:
      - to: default
        via: "192.0.2.1"
    nameservers:
      addresses:
        - "192.0.2.53"
        - "2001:db8::53"
`},
		"addresses, no gateway or DNS": {
			cfgAuth(cfgAddr("192.0.2.10", 24)), networkJSON{},
			`version: 2
ethernets:
  "eth0":
    match:
      macaddress: "02:aa:bb:cc:dd:01"
    mtu: 1400
    dhcp4: false
    dhcp6: false
    addresses:
      - "192.0.2.10/24"
`},
		"no addresses: DHCP, and the entry's gateway and DNS are not used": {
			cfgAuth(), networkJSON{Gateway: "192.0.2.1", DNS: "192.0.2.53", StaticIP: ""},
			`version: 2
ethernets:
  "eth0":
    match:
      macaddress: "02:aa:bb:cc:dd:01"
    mtu: 1400
    dhcp4: true
`},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := networkConfigFor(tc.auth, []networkJSON{tc.net}, []string{cfgMAC})
			require.NoError(t, err)
			assert.Equal(t, tc.want, string(got))
			again, err := networkConfigFor(tc.auth, []networkJSON{tc.net}, []string{cfgMAC})
			require.NoError(t, err)
			assert.Equal(t, got, again, "the rendering is deterministic")
		})
	}
}

func TestNetworkConfigForRefusals(t *testing.T) {
	for name, tc := range map[string]struct {
		auth *providerv1.NetworkAuthorization
		net  networkJSON
		mac  string
	}{
		"gateway outside the prefixes":  {cfgAuth(cfgAddr("192.0.2.10", 24)), networkJSON{Gateway: "198.51.100.1"}, cfgMAC},
		"gateway is IPv6":               {cfgAuth(cfgAddr("2001:db8::10", 64)), networkJSON{Gateway: "2001:db8::1"}, cfgMAC},
		"gateway only inside a v6 net":  {cfgAuth(cfgAddr("2001:db8::10", 64)), networkJSON{Gateway: "192.0.2.1"}, cfgMAC},
		"gateway is not an IP":          {cfgAuth(cfgAddr("192.0.2.10", 24)), networkJSON{Gateway: "gw"}, cfgMAC},
		"gateway is the NIC's address":  {cfgAuth(cfgAddr("192.0.2.10", 24)), networkJSON{Gateway: "192.0.2.10"}, cfgMAC},
		"no valid MAC":                  {cfgAuth(), networkJSON{}, ""},
		"address that is not an IP":     {cfgAuth(&providerv1.AuthorizedAddress{Ip: []byte{1, 2}, PrefixLen: 8}), networkJSON{}, cfgMAC},
		"prefix longer than the family": {cfgAuth(cfgAddr("192.0.2.10", 40)), networkJSON{}, cfgMAC},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := networkConfigFor(tc.auth, []networkJSON{tc.net}, []string{tc.mac})
			require.ErrorIs(t, err, errRequest)
		})
	}
	_, err := networkConfigFor(cfgAuth(), nil, []string{cfgMAC})
	require.ErrorIs(t, err, errRequest, "NICs and networks differ in number")
}

func TestAuthorizedAddressRecord(t *testing.T) {
	n := &providerv1.NICAuthorization{Name: "eth0", PhysicalNetwork: "dev", Mtu: 1500, GuestMtu: 1500,
		Mac:       []byte{2, 0xaa, 0xbb, 0xcc, 0xdd, 1},
		Addresses: []*providerv1.AuthorizedAddress{cfgAddr("2001:db8::10", 64), cfgAddr("192.0.2.10", 24)}}
	rec := recordedAuthorization(n)
	assert.Equal(t, "02:aa:bb:cc:dd:01", rec.MAC)
	assert.Equal(t, []authorizedAddress{{IP: "192.0.2.10", Prefix: 24}, {IP: "2001:db8::10", Prefix: 64}}, rec.Addresses)
	back := rec.wire("eth0")
	assert.Equal(t, n.GetMac(), back.GetMac())
	assert.Equal(t, recordedAddresses(n.GetAddresses()), recordedAddresses(back.GetAddresses()))
	assert.Equal(t, uint32(64), back.GetAddresses()[1].GetPrefixLen())
}
