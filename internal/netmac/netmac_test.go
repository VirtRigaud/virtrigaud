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

package netmac

import (
	"crypto/sha256"
	"net"
	"testing"
)

// Alternate 0 is the derivation every existing Cloud Hypervisor VM's MAC was
// made with; it must never change.
func TestDerive(t *testing.T) {
	uid, nic := "6f1c2d3e-0000-4000-8000-000000000001", "net0"
	sum := sha256.Sum256([]byte("virtrigaud-mac/1\x00" + uid + "\x00" + nic))
	want := net.HardwareAddr{0x02, sum[0], sum[1], sum[2], sum[3], sum[4]}
	if got := Derive(uid, nic, 0); got.String() != want.String() {
		t.Fatalf("Derive(.., 0) = %s, want %s", got, want)
	}
	seen := map[string]bool{}
	for a := 0; a <= MaxAlternate; a++ {
		m := Derive(uid, nic, a)
		if m[0] != 0x02 || seen[m.String()] {
			t.Fatalf("alternate %d: %s (locally administered unicast, distinct)", a, m)
		}
		seen[m.String()] = true
	}
	if Derive(uid, "net1", 0).String() == Derive(uid, nic, 0).String() {
		t.Fatal("the NIC is part of the derivation")
	}
}
