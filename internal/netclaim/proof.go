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
	"bytes"
	"net"
	"net/netip"

	infrav1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// NotAuthorised is the host part of proof P2 for key k: the host's signed,
// verified statement of the VM placement's NICs (st, nil: none) shows k in
// no active allow-set. It is conservative on every unknown:
//
//   - no statement proves nothing;
//   - a NIC that is not active (down, deny-all, absent) carries nothing;
//   - an active NIC carries an IP address unless its host enforces Strict
//     and the address is not among its authorised addresses (an active
//     NIC under MACOnly or nothing may send from any address, on any
//     segment);
//   - an active NIC carries a MAC when it is the NIC's MAC, or when its
//     host enforces nothing (it may send from any MAC).
//
// The caller adds the rest of P2: the answer is fresh and of the claim's
// binding, no operation of the VM is in flight and no create is pending.
func NotAuthorised(st *providerv1.VMNetworkState, k Key) bool {
	if st == nil {
		return false
	}
	var mac net.HardwareAddr
	var ip netip.Addr
	switch k.Type {
	case infrav1beta1.NetworkClaimTypeMAC:
		m, err := net.ParseMAC(k.Address)
		if err != nil {
			return false
		}
		mac = m
	case infrav1beta1.NetworkClaimTypeIPv4, infrav1beta1.NetworkClaimTypeIPv6:
		a, err := netip.ParseAddr(k.Address)
		if err != nil {
			return false
		}
		ip = a.Unmap()
	default:
		return false
	}
	for _, n := range st.GetNics() {
		if !n.GetActive() {
			continue
		}
		if mac != nil {
			if bytes.Equal(n.GetMac(), mac) || n.GetEnforced() == providerv1.EnforcedAntiSpoof_ENFORCED_ANTI_SPOOF_NONE {
				return false
			}
			continue
		}
		if n.GetEnforced() != providerv1.EnforcedAntiSpoof_ENFORCED_ANTI_SPOOF_STRICT {
			return false
		}
		for _, raw := range n.GetAuthorizedIps() {
			if a, ok := netip.AddrFromSlice(raw); ok && a.Unmap() == ip {
				return false
			}
		}
	}
	return true
}
