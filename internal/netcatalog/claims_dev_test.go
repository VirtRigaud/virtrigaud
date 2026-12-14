//go:build virtrigaud_dev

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

	"github.com/projectbeskar/virtrigaud/internal/agent/netlife"
	"github.com/projectbeskar/virtrigaud/internal/netmac"
)

// The manager claims the MAC the agent derives: same NIC names, same
// derivation.
func TestDerivedNICName_IsTheAgents(t *testing.T) {
	for i := 0; i < 10; i++ {
		if DerivedNICName(i) != netlife.NICName(i) {
			t.Fatalf("NIC %d: manager %q, agent %q", i, DerivedNICName(i), netlife.NICName(i))
		}
		id := netlife.AttachmentID{VMUID: "6f1c2d3e-0000-4000-8000-000000000001", NIC: netlife.NICName(i)}
		if netlife.DeriveMAC(id).String() != netmac.Derive(id.VMUID, DerivedNICName(i), 0).String() {
			t.Fatalf("NIC %d: the derived MACs differ", i)
		}
	}
}
