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
	"fmt"
	"strconv"

	infrav1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/netclaim"
	"github.com/projectbeskar/virtrigaud/internal/netmac"
)

// DerivedNICName is the name the host agent derives the MAC of the VM's
// NIC i from (its "net<i>"): the manager claims the same value.
func DerivedNICName(i int) string { return "net" + strconv.Itoa(i) }

// ClaimWants returns the address claims an authorised catalogue-mode
// decision needs for the VM with uid: for NIC i one MAC claim on its
// physical network (its tenant MAC, or netmac.Derive(uid, "net<i>",
// alternates[i]); a missing alternate is 0) and one IP claim per configured
// address on its segment (physical network and access VLAN, or untagged).
// Observed addresses never enter it. The order is the decision's; the claim
// store sorts by claim name.
func (d Decision) ClaimWants(uid string, alternates []int) ([]netclaim.Want, error) {
	if !d.Catalogue || !d.Authorized() {
		return nil, nil
	}
	var out []netclaim.Want
	for i, n := range d.NICs {
		mac := n.MAC
		if mac == "" {
			alt := 0
			if i < len(alternates) {
				alt = alternates[i]
			}
			if alt < 0 || alt > netmac.MaxAlternate {
				return nil, fmt.Errorf("NIC %s: MAC alternate %d out of range", n.Name, alt)
			}
			mac = netmac.Derive(uid, DerivedNICName(i), alt).String()
		}
		k, err := netclaim.MACKey(n.Identity.PhysicalNetwork, mac)
		if err != nil {
			return nil, fmt.Errorf("NIC %s: %w", n.Name, err)
		}
		out = append(out, netclaim.Want{Key: k, Interface: n.Name})
		vlan := int32(0)
		if n.Identity.Mode == infrav1beta1.NetworkSegmentationAccess {
			vlan = n.Identity.VLANID
		}
		for _, a := range n.Addresses {
			k, err := netclaim.IPKey(n.Identity.PhysicalNetwork, vlan, a.Addr.String())
			if err != nil {
				return nil, fmt.Errorf("NIC %s: %w", n.Name, err)
			}
			out = append(out, netclaim.Want{Key: k, Interface: n.Name})
		}
	}
	return out, nil
}
