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
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/projectbeskar/virtrigaud/internal/agent/config"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
)

// setIfindex writes bridge's interface index under dir.
func setIfindex(t *testing.T, dir, bridge, idx string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, bridge, "ifindex"), []byte(idx+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestBridgeIdentities: the first index seen is recorded, the same one
// passes, another is a replaced bridge, a missing bridge says so and an
// index that cannot be read or parsed is a failure (nothing is guessed).
func TestBridgeIdentities(t *testing.T) {
	dir := t.TempDir()
	fakeBridge(t, dir, "br0", "1500", "0")
	ids := newBridgeIdentities(dir)
	if err := ids.check("br0"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a bridge with no index file: %v", err)
	}
	setIfindex(t, dir, "br0", "7")
	if err := ids.check("br0"); err != nil {
		t.Fatalf("first sight: %v", err)
	}
	if err := ids.check("br0"); err != nil {
		t.Fatalf("same index: %v", err)
	}
	setIfindex(t, dir, "br0", "12")
	if err := ids.check("br0"); !errors.Is(err, errBridgeReplaced) {
		t.Fatalf("another index: %v", err)
	}
	if err := ids.verify("br0"); !errors.Is(err, errBridgeReplaced) {
		t.Fatalf("verify of a replaced bridge: %v", err)
	}
	setIfindex(t, dir, "br0", "7")
	if err := ids.check("br0"); err != nil {
		t.Fatalf("the recorded index again: %v", err)
	}
	setIfindex(t, dir, "br0", "lots")
	if err := ids.check("br0"); err == nil || errors.Is(err, errBridgeReplaced) || errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("an unparsable index: %v", err)
	}
	if err := ids.verify("br0"); err == nil {
		t.Fatal("verify passed an unreadable index")
	}
	// A bridge that does not exist passes verify (the helper refuses it).
	if err := ids.verify("nobridge"); err != nil {
		t.Fatalf("verify of a missing bridge: %v", err)
	}
	// An agent that restarts records the bridge as it is then.
	setIfindex(t, dir, "br0", "12")
	if err := newBridgeIdentities(dir).check("br0"); err != nil {
		t.Fatalf("after a restart: %v", err)
	}
}

// TestNetReporterBridgeIdentity: a physical network whose bridge was deleted
// and made again under its name (another interface index) is reported not
// ready (BRIDGE_MISSING) from the next report, and ready again only when the
// attached bridge is back or the agent attaches again.
func TestNetReporterBridgeIdentity(t *testing.T) {
	dir := t.TempDir()
	fakeBridge(t, dir, "br0", "1500", "0")
	setIfindex(t, dir, "br0", "7")
	n := &config.CloudHypervisorNetwork{Physnet: "datacenter", Bridge: "br0"}
	rs := newNetReports([]config.CloudHypervisorNetwork{*n}, dir, time.Now, nil, nil)
	ids := newBridgeIdentities(dir)
	if err := ids.check("br0"); err != nil {
		t.Fatal(err)
	}
	rs.setIdentities(ids)
	rs.refresh()
	if st := rs.states()[0]; !st.GetReady() {
		t.Fatalf("the attached bridge: %v", st)
	}
	setIfindex(t, dir, "br0", "9")
	rs.refresh()
	if st := rs.states()[0]; st.GetReady() || st.GetReason() != hostidentity.PhysnetBridgeMissing {
		t.Fatalf("a replaced bridge: %v", st)
	}
	// Reports keep saying so: nothing adopts the new bridge by itself.
	rs.refresh()
	if st := rs.states()[0]; st.GetReady() {
		t.Fatalf("a replaced bridge, again: %v", st)
	}
	// An index that cannot be read is a checker failure, not ready.
	setIfindex(t, dir, "br0", "lots")
	rs.refresh()
	if st := rs.states()[0]; st.GetReady() || st.GetReason() != hostidentity.PhysnetCheckerFailed {
		t.Fatalf("an unreadable index: %v", st)
	}
	// The agent attaches again (a restart): the bridge as it is then.
	setIfindex(t, dir, "br0", "9")
	rs2 := newNetReports([]config.CloudHypervisorNetwork{*n}, dir, time.Now, nil, nil)
	rs2.setIdentities(newBridgeIdentities(dir))
	rs2.refresh()
	if st := rs2.states()[0]; !st.GetReady() {
		t.Fatalf("after the agent attached again: %v", st)
	}
	// A bridge first readable after the attach is recorded by its first
	// report.
	rs3 := newNetReports([]config.CloudHypervisorNetwork{*n}, dir, time.Now, nil, nil)
	late := newBridgeIdentities(dir)
	rs3.setIdentities(late)
	rs3.refresh()
	setIfindex(t, dir, "br0", "10")
	rs3.refresh()
	if st := rs3.states()[0]; st.GetReady() {
		t.Fatalf("a bridge replaced after the first report: %v", st)
	}
}
