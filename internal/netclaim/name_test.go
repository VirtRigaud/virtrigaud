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

package netclaim

import (
	"errors"
	"regexp"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	infrav1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
)

// The golden names were computed outside Go:
//
//	printf 'virtrigaud-claim/1\0%s\0%s\0%s\0%s' TYPE PHYSNET VLAN ADDR | sha256sum | cut -c1-32
//
// A change here changes every claim name: claims made by an older manager
// would no longer be found (two owners of one address).
func TestName_Golden(t *testing.T) {
	cases := []struct {
		key  func() (Key, error)
		name string
	}{
		{func() (Key, error) { return IPKey("physnet-a", 120, "192.0.2.10") }, "ip4-0b961f76f8adead3c19f1145125efba2"},
		{func() (Key, error) { return IPKey("physnet-a", 0, "192.0.2.10") }, "ip4-add25b6ac08124048687728d076d3228"},
		{func() (Key, error) { return IPKey("physnet-a", 120, "2001:DB8:0::10") }, "ip6-787cf5d857322ed0edf1d3d9e40be630"},
		{func() (Key, error) { return MACKey("physnet-a", "02:00:00:00:00:01") }, "mac-b417d183926281892f0eabee3aeaa974"},
		{func() (Key, error) { return MACKey("physnet-a", "02-00-00-00-00-01") }, "mac-b417d183926281892f0eabee3aeaa974"},
	}
	dns := regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)
	for _, c := range cases {
		k, err := c.key()
		require.NoError(t, err)
		n := Name(k)
		assert.Equal(t, c.name, n)
		assert.Len(t, n, 36)
		assert.Regexp(t, dns, n)
	}
}

// Every component of the key changes the name; the untagged segment is not
// VLAN 0's string, and a field boundary cannot be moved.
func TestName_Distinct(t *testing.T) {
	keys := []Key{
		{Type: infrav1beta1.NetworkClaimTypeIPv4, PhysicalNetwork: "a", VLAN: 0, Address: "192.0.2.1"},
		{Type: infrav1beta1.NetworkClaimTypeIPv4, PhysicalNetwork: "a", VLAN: 1, Address: "192.0.2.1"},
		{Type: infrav1beta1.NetworkClaimTypeIPv4, PhysicalNetwork: "b", VLAN: 0, Address: "192.0.2.1"},
		{Type: infrav1beta1.NetworkClaimTypeIPv4, PhysicalNetwork: "a", VLAN: 0, Address: "192.0.2.2"},
		{Type: infrav1beta1.NetworkClaimTypeIPv4, PhysicalNetwork: "a1", VLAN: 2, Address: "192.0.2.1"},
		{Type: infrav1beta1.NetworkClaimTypeIPv4, PhysicalNetwork: "a", VLAN: 12, Address: "192.0.2.1"},
		{Type: infrav1beta1.NetworkClaimTypeMAC, PhysicalNetwork: "a", Address: "02:00:00:00:00:01"},
		{Type: infrav1beta1.NetworkClaimTypeMAC, PhysicalNetwork: "b", Address: "02:00:00:00:00:01"},
	}
	seen := map[string]bool{}
	for _, k := range keys {
		require.NoError(t, k.Validate(), k)
		n := Name(k)
		assert.False(t, seen[n], k)
		seen[n] = true
	}
}

func TestKey_Refusals(t *testing.T) {
	_, err := IPKey("physnet-a", 0, "ff")
	assert.ErrorIs(t, err, ErrKey)
	assert.ErrorIs(t, err, ErrUnparsable, "the shape-checked pattern accepts ff; the claim code does not")
	_, err = IPKey("physnet-a", 0, "::ffff:192.0.2.1")
	assert.ErrorIs(t, err, ErrMapped)
	_, err = IPKey("physnet-a", 0, "fe80::1")
	assert.ErrorIs(t, err, ErrSpecial)
	_, err = IPKey("Physnet", 0, "192.0.2.1")
	assert.ErrorIs(t, err, ErrKey)
	_, err = IPKey("physnet-a", 4095, "192.0.2.1")
	assert.ErrorIs(t, err, ErrKey)
	_, err = MACKey("physnet-a", "01:00:5e:00:00:01")
	assert.ErrorIs(t, err, ErrMACNotUnicast)
	for _, k := range []Key{
		{Type: infrav1beta1.NetworkClaimTypeIPv4, PhysicalNetwork: "a", Address: "2001:db8::1"},
		{Type: infrav1beta1.NetworkClaimTypeIPv6, PhysicalNetwork: "a", Address: "2001:DB8::1"},
		{Type: infrav1beta1.NetworkClaimTypeMAC, PhysicalNetwork: "a", Address: "02:00:00:00:00:0A"},
		{Type: infrav1beta1.NetworkClaimTypeMAC, PhysicalNetwork: "a", VLAN: 5, Address: "02:00:00:00:00:0a"},
		{Type: "IPX", PhysicalNetwork: "a", Address: "192.0.2.1"},
	} {
		assert.ErrorIs(t, k.Validate(), ErrKey, k)
	}
}

// Check accepts only an object named after its own key: a hand-made object
// or a digest collision is ErrCollision.
func TestCheck(t *testing.T) {
	k, err := IPKey("physnet-a", 120, "192.0.2.10")
	require.NoError(t, err)
	h := Holder{UID: "u1", Namespace: "ns", Name: "vm", Binding: testBinding("h1")}
	c := newClaim(h, Want{Key: k, Interface: "net0"}, Name(k))
	got, err := Check(c)
	require.NoError(t, err)
	assert.Equal(t, k, got)

	other := c.DeepCopy()
	other.Name = "ip4-00000000000000000000000000000000"
	_, err = Check(other)
	assert.ErrorIs(t, err, ErrCollision)

	noncanon := c.DeepCopy()
	noncanon.Spec.Address = "192.0.2.010"
	_, err = Check(noncanon)
	assert.ErrorIs(t, err, ErrCollision)

	zero := c.DeepCopy()
	v := int32(0)
	zero.Spec.Segment.VLANID = &v
	_, err = Check(zero)
	assert.True(t, errors.Is(err, ErrCollision))
}

// testBinding is a binding on host with a fixed id.
func testBinding(host string) infrav1beta1.NetworkClaimBinding {
	return infrav1beta1.NetworkClaimBinding{Host: host, ID: "0123456789abcdef0123456789abcdef"}
}
