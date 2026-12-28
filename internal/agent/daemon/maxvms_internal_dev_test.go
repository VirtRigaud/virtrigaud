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

package daemon

import (
	"context"
	"testing"

	"github.com/go-logr/logr"

	"github.com/projectbeskar/virtrigaud/internal/agent/config"
	hsconfig "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/config"
	"github.com/projectbeskar/virtrigaud/internal/agent/inventory"
)

// vmLeafConfig is a helper configuration with VM leaves capped at maxLeaves.
func vmLeafConfig(maxLeaves uint32) *hsconfig.Config {
	return &hsconfig.Config{
		VMUIDs:   hsconfig.Range{Base: 200000, Count: 64},
		KVMGID:   36,
		VMLeaves: &hsconfig.VMLeaves{MaxVMLeaves: maxLeaves, MemoryMaxBytes: 1 << 30, PidsMax: 64, HostMemoryBytes: 64 << 30},
	}
}

// TestAgentStorageMaxVMs: the inventory's VM limit is the helper
// configuration's VM leaf capacity, and 0 without host helpers or VM leaves.
func TestAgentStorageMaxVMs(t *testing.T) {
	var none *agentStorage
	if got := none.maxVMs(); got != 0 {
		t.Fatalf("no storage: maxVMs = %d, want 0", got)
	}
	if got := (&agentStorage{}).maxVMs(); got != 0 {
		t.Fatalf("no host helpers: maxVMs = %d, want 0", got)
	}
	noLeaves := vmLeafConfig(2)
	noLeaves.VMLeaves = nil
	if got := (&agentStorage{helpers: &hostHelpers{cfg: noLeaves}}).maxVMs(); got != 0 {
		t.Fatalf("no VM leaves: maxVMs = %d, want 0", got)
	}
	if got := (&agentStorage{helpers: &hostHelpers{cfg: vmLeafConfig(2)}}).maxVMs(); got != 2 {
		t.Fatalf("maxVMs = %d, want 2", got)
	}
	if got := (&agentStorage{helpers: &hostHelpers{cfg: vmLeafConfig(hsconfig.MaxVMLeavesLimit)}}).maxVMs(); got != inventory.MaxVMsLimit {
		t.Fatalf("maxVMs = %d, want %d", got, inventory.MaxVMsLimit)
	}
}

// TestNewInventoryReportsMaxVMs: the agent's inventory collector reports the
// helper configuration's VM limit in an inventory of version 2.
func TestNewInventoryReportsMaxVMs(t *testing.T) {
	d := &daemon{o: Options{Config: &config.Config{}, InventoryRoot: t.TempDir()}, log: logr.Discard(),
		stor: &agentStorage{helpers: &hostHelpers{cfg: vmLeafConfig(3)}}}
	c, err := d.newInventory()
	if err != nil {
		t.Fatal(err)
	}
	if got := c.Inventory(inventory.MaxVMsVersion).GetMaxVms(); got != 3 {
		t.Fatalf("max_vms = %d, want 3", got)
	}
	if got := c.Inventory(1).GetMaxVms(); got != 0 {
		t.Fatalf("version 1: max_vms = %d, want 0", got)
	}
	d.stor = nil
	c, err = d.newInventory()
	if err != nil {
		t.Fatal(err)
	}
	if got := c.Inventory(inventory.MaxVMsVersion).GetMaxVms(); got != 0 {
		t.Fatalf("no storage: max_vms = %d, want 0", got)
	}
}

// The inventory asks whether a host shutdown would stop the VMs.
func TestInventoryAsksForTheVMStop(t *testing.T) {
	asked := 0
	d := &daemon{o: Options{Config: &config.Config{}, InventoryRoot: t.TempDir(),
		VMStop: func(context.Context) bool { asked++; return false }}, log: logr.Discard()}
	c, err := d.newInventory()
	if err != nil {
		t.Fatal(err)
	}
	c.CollectNow(context.Background())
	if asked != 1 {
		t.Errorf("asked %d times", asked)
	}
}
