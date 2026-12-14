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

package netcatalog

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	infrav1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/netclaim"
	"github.com/projectbeskar/virtrigaud/internal/netmac"
)

// A NIC wants its MAC on its physical network (tenant MAC, or the derived
// one under "net<i>" and the alternate) and each configured address on its
// segment; a refused or legacy decision wants nothing.
func TestClaimWants(t *testing.T) {
	const uid = "6f1c2d3e-0000-4000-8000-000000000001"
	e := grantedEntry("macs", 140)
	e.MACPolicy = &infrav1beta1.CatalogMACPolicy{TenantSupplied: infrav1beta1.MACPolicyAllow}
	n0 := nic("eth0", "macs")
	n0.Ref.MACAddress = "02:ab:00:00:00:01"
	n0.Ref.IPAddress, n0.Ref.Prefix = "192.0.2.10", 24
	d := Resolve(Request{Networks: []infrav1beta1.PoolNetworkRef{e}, Grant: tenantGrant(map[string]string{"team": "a"}),
		NICs: []NIC{n0, nic("eth1", "macs")}, ClaimsAvailable: true})
	require.True(t, d.Authorized(), d.Message)

	w, err := d.ClaimWants(uid, []int{0, 2})
	require.NoError(t, err)
	mac0, _ := netclaim.MACKey("datacenter", "02:ab:00:00:00:01")
	ip0, _ := netclaim.IPKey("datacenter", 140, "192.0.2.10")
	mac1, _ := netclaim.MACKey("datacenter", netmac.Derive(uid, "net1", 2).String())
	assert.Equal(t, []netclaim.Want{{Key: mac0, Interface: "eth0"}, {Key: ip0, Interface: "eth0"}, {Key: mac1, Interface: "eth1"}}, w)

	w, err = d.ClaimWants(uid, nil)
	require.NoError(t, err)
	mac1, _ = netclaim.MACKey("datacenter", netmac.Derive(uid, "net1", 0).String())
	assert.Equal(t, mac1, w[2].Key, "alternate 0: the MAC the agent derives")
	_, err = d.ClaimWants(uid, []int{0, netmac.MaxAlternate + 1})
	assert.Error(t, err)

	refused := Decision{Catalogue: true, Reason: "NotGranted"}
	w, err = refused.ClaimWants(uid, nil)
	assert.NoError(t, err)
	assert.Empty(t, w)
	w, err = Decision{}.ClaimWants(uid, nil)
	assert.NoError(t, err)
	assert.Empty(t, w, "legacy mode")
}
