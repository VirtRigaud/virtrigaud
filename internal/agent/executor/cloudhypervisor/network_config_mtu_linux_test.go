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
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// TestNetworkConfigMTUPerNIC: the seed's network-config gives each NIC the
// guest MTU its own authorisation carries (not the first NIC's, not the
// physical network's), matched by the NIC's MAC, whether the NIC has
// addresses or uses DHCP. This is what the guest is told; the guest's
// resulting MTU is verified in the lab from inside the guest (the agent
// cannot read it).
func TestNetworkConfigMTUPerNIC(t *testing.T) {
	auth := &providerv1.NetworkAuthorization{Version: 1, Nics: []*providerv1.NICAuthorization{
		{Name: "eth0", PhysicalNetwork: "dev", Mtu: 1500, GuestMtu: 1450, Addresses: []*providerv1.AuthorizedAddress{cfgAddr("192.0.2.10", 24)}},
		{Name: "eth1", PhysicalNetwork: "storage", Mtu: 9000, GuestMtu: 8950},
		{Name: "eth2", PhysicalNetwork: "mgmt", Mtu: 1500, GuestMtu: 1500},
	}}
	macs := []string{"02:AA:BB:CC:DD:01", "02:AA:BB:CC:DD:02", "02:AA:BB:CC:DD:03"}
	out, err := networkConfigFor(auth, []networkJSON{{}, {}, {}}, macs)
	require.NoError(t, err)
	text := string(out)
	for i, want := range []struct{ name, mac, mtu string }{
		{"eth0", macs[0], "1450"}, {"eth1", macs[1], "8950"}, {"eth2", macs[2], "1500"},
	} {
		// Each NIC's block: its entry, its MAC and its own MTU.
		start := strings.Index(text, `  "`+want.name+`":`)
		require.GreaterOrEqual(t, start, 0, "NIC %d", i)
		block := text[start:]
		if next := strings.Index(block[1:], "\n  \""); next >= 0 {
			block = block[:next+1]
		}
		assert.Contains(t, block, `macaddress: "`+strings.ToLower(want.mac)+`"`, want.name)
		assert.Contains(t, block, "    mtu: "+want.mtu+"\n", want.name)
		assert.Equal(t, 1, strings.Count(block, "mtu:"), want.name)
	}
	// The same request renders the same bytes.
	again, err := networkConfigFor(auth, []networkJSON{{}, {}, {}}, macs)
	require.NoError(t, err)
	assert.Equal(t, out, again)
}
