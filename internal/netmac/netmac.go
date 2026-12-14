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

// Package netmac derives the guest MAC of a Cloud Hypervisor NIC. The
// manager (which claims the MAC before anything is sent) and the host agent
// (which realises it) compute the same value from the VM UID and the NIC
// name. It has no dependencies beyond the standard library, so the agent
// can use it.
package netmac

import (
	"crypto/sha256"
	"net"
	"strconv"
)

// DerivedFirstOctet is the first octet of every derived guest MAC. Tenant
// MACs never start with it, so tenant and derived MACs are disjoint.
const DerivedFirstOctet = 0x02

// HostSideFirstOctet is the first octet of the host side of a NIC's TAP;
// no guest MAC starts with it.
const HostSideFirstOctet = 0xfe

// MaxAlternate is the largest alternate derivation the manager tries when
// a derived MAC is already claimed by another VM.
const MaxAlternate = 3

// Derive returns the derived guest MAC of NIC nic of the VM with uid:
// locally administered, unicast (first octet 0x02), the other 40 bits from
// a SHA-256. Alternate 0 is the original derivation (every existing VM
// keeps its MAC); alternates 1..MaxAlternate add the alternate number to
// the hashed input, for a MAC already claimed by another VM.
func Derive(uid, nic string, alternate int) net.HardwareAddr {
	in := "virtrigaud-mac/1\x00" + uid + "\x00" + nic
	if alternate != 0 {
		in += "\x00" + strconv.Itoa(alternate)
	}
	sum := sha256.Sum256([]byte(in))
	return net.HardwareAddr{DerivedFirstOctet, sum[0], sum[1], sum[2], sum[3], sum[4]}
}
