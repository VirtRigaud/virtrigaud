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
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/agent/config"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// fakeBridge writes a bridge's sysfs attributes under dir.
func fakeBridge(t *testing.T, dir, name, mtu, filtering string) {
	t.Helper()
	b := filepath.Join(dir, name, "bridge")
	if err := os.MkdirAll(b, 0o755); err != nil {
		t.Fatal(err)
	}
	if mtu != "" {
		if err := os.WriteFile(filepath.Join(dir, name, "mtu"), []byte(mtu+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if filtering != "" {
		if err := os.WriteFile(filepath.Join(b, "vlan_filtering"), []byte(filtering+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(dir, name, "brif"), 0o755); err != nil {
		t.Fatal(err)
	}
}

// fakePort adds port (with mtu; a TAP when tap) to bridge's ports under dir.
// An empty mtu leaves it unreadable.
func fakePort(t *testing.T, dir, bridge, port, mtu string, tap bool) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, bridge, "brif", port), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, port), 0o755); err != nil {
		t.Fatal(err)
	}
	if mtu != "" {
		if err := os.WriteFile(filepath.Join(dir, port, "mtu"), []byte(mtu+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if tap {
		if err := os.WriteFile(filepath.Join(dir, port, "tun_flags"), []byte("0x1002\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestNetReporter_Check(t *testing.T) {
	n := &config.CloudHypervisorNetwork{Physnet: "datacenter", Bridge: "br0"}
	for name, tc := range map[string]struct {
		setup func(dir string)
		want  *providerv1.PhysnetState
	}{
		"ready untagged": {func(dir string) { fakeBridge(t, dir, "br0", "9000", "0") },
			&providerv1.PhysnetState{Name: "datacenter", Ready: true, Mtu: 9000, Untagged: true}},
		"missing": {func(string) {}, &providerv1.PhysnetState{Name: "datacenter", Reason: hostidentity.PhysnetBridgeMissing}},
		"not a bridge": {func(dir string) {
			if err := os.MkdirAll(filepath.Join(dir, "br0"), 0o755); err != nil {
				t.Fatal(err)
			}
		}, &providerv1.PhysnetState{Name: "datacenter", Reason: hostidentity.PhysnetBridgeMissing}},
		"filtering": {func(dir string) { fakeBridge(t, dir, "br0", "1500", "1") },
			&providerv1.PhysnetState{Name: "datacenter", Reason: hostidentity.PhysnetFiltering}},
		"MTU too small": {func(dir string) { fakeBridge(t, dir, "br0", "1000", "0") },
			&providerv1.PhysnetState{Name: "datacenter", Reason: hostidentity.PhysnetMTUMismatch}},
		"MTU unreadable": {func(dir string) { fakeBridge(t, dir, "br0", "", "0") },
			&providerv1.PhysnetState{Name: "datacenter", Reason: hostidentity.PhysnetCheckerFailed}},
		"MTU garbage": {func(dir string) { fakeBridge(t, dir, "br0", "lots", "0") },
			&providerv1.PhysnetState{Name: "datacenter", Reason: hostidentity.PhysnetCheckerFailed}},
		"uplink at the bridge MTU": {func(dir string) {
			fakeBridge(t, dir, "br0", "9000", "0")
			fakePort(t, dir, "br0", "eno1", "9000", false)
			fakePort(t, dir, "br0", "vtap0", "1500", true)
		}, &providerv1.PhysnetState{Name: "datacenter", Ready: true, Mtu: 9000, Untagged: true}},
		"uplink below the bridge MTU": {func(dir string) {
			fakeBridge(t, dir, "br0", "9000", "0")
			fakePort(t, dir, "br0", "eno1", "1500", false)
		}, &providerv1.PhysnetState{Name: "datacenter", Reason: hostidentity.PhysnetMTUMismatch}},
		"port MTU unreadable": {func(dir string) {
			fakeBridge(t, dir, "br0", "1500", "0")
			fakePort(t, dir, "br0", "eno1", "", false)
		}, &providerv1.PhysnetState{Name: "datacenter", Reason: hostidentity.PhysnetCheckerFailed}},
		"port list unreadable": {func(dir string) {
			fakeBridge(t, dir, "br0", "1500", "0")
			if err := os.Remove(filepath.Join(dir, "br0", "brif")); err != nil {
				t.Fatal(err)
			}
		}, &providerv1.PhysnetState{Name: "datacenter", Reason: hostidentity.PhysnetCheckerFailed}},
		"filtering unreadable": {func(dir string) { fakeBridge(t, dir, "br0", "1500", "") },
			&providerv1.PhysnetState{Name: "datacenter", Reason: hostidentity.PhysnetCheckerFailed}},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			tc.setup(dir)
			r := newNetReporter(n, dir, time.Now, nil)
			if got := r.check(); !proto.Equal(got, tc.want) {
				t.Fatalf("check = %v, want %v", got, tc.want)
			}
			// Every state the reporter makes passes the contract.
			nw := &providerv1.HostNetwork{RequestedVersion: 1, Version: 1, Physnets: []*providerv1.PhysnetState{r.check()}}
			if err := hostidentity.VerifyNetwork(nw, 1, hostidentity.NetworkAgentAPIVersion); err != nil {
				t.Fatalf("the report breaks the contract: %v", err)
			}
		})
	}
}

// TestNetReporter_CheckAccessVLANs: a physical network with access VLANs
// is ready only while its bridge filters VLANs with 802.1Q (NOT_FILTERING
// otherwise), is not untagged, and lists exactly the configured VLANs the
// net helper's configuration allows on the bridge, as ranges; without an
// allow-list it lists none.
func TestNetReporter_CheckAccessVLANs(t *testing.T) {
	n := &config.CloudHypervisorNetwork{Physnet: "lab", Bridge: "br0", AccessVLAN: 120, AccessVLANs: []uint16{121, 122, 130, 200}}
	allows := func(bridge string, v uint16) bool { return bridge == "br0" && v != 200 }
	vlanBridge := func(dir, filtering, proto string) {
		fakeBridge(t, dir, "br0", "1500", filtering)
		if proto != "" {
			if err := os.WriteFile(filepath.Join(dir, "br0", "bridge", "vlan_protocol"), []byte(proto+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	for name, tc := range map[string]struct {
		setup  func(dir string)
		allows func(string, uint16) bool
		want   *providerv1.PhysnetState
	}{
		"filtering 802.1Q": {func(dir string) { vlanBridge(dir, "1", "0x8100") }, allows,
			&providerv1.PhysnetState{Name: "lab", Ready: true, Mtu: 1500, AccessVlans: []*providerv1.VLANRange{
				{First: 120, Last: 122}, {First: 130, Last: 130}}}},
		"no allow-list": {func(dir string) { vlanBridge(dir, "1", "0x8100") }, nil,
			&providerv1.PhysnetState{Name: "lab", Ready: true, Mtu: 1500}},
		"not filtering": {func(dir string) { vlanBridge(dir, "0", "0x8100") }, allows,
			&providerv1.PhysnetState{Name: "lab", Reason: hostidentity.PhysnetNotFiltering}},
		"802.1ad": {func(dir string) { vlanBridge(dir, "1", "0x88a8") }, allows,
			&providerv1.PhysnetState{Name: "lab", Reason: hostidentity.PhysnetNotFiltering}},
		"protocol unreadable": {func(dir string) { vlanBridge(dir, "1", "") }, allows,
			&providerv1.PhysnetState{Name: "lab", Reason: hostidentity.PhysnetCheckerFailed}},
		"protocol garbage": {func(dir string) { vlanBridge(dir, "1", "8100") }, allows,
			&providerv1.PhysnetState{Name: "lab", Reason: hostidentity.PhysnetCheckerFailed}},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			tc.setup(dir)
			r := newNetReporter(n, dir, time.Now, nil)
			r.allows = tc.allows
			got := r.check()
			if !proto.Equal(got, tc.want) {
				t.Fatalf("check = %v, want %v", got, tc.want)
			}
			nw := &providerv1.HostNetwork{RequestedVersion: 1, Version: 1, Physnets: []*providerv1.PhysnetState{got}}
			if err := hostidentity.VerifyNetwork(nw, 1, hostidentity.NetworkAgentAPIVersion); err != nil {
				t.Fatalf("the report breaks the contract: %v", err)
			}
		})
	}
	// The reports of several physical networks get the allow-list.
	dir := t.TempDir()
	vlanBridge(dir, "1", "0x8100")
	rs := newNetReports([]config.CloudHypervisorNetwork{*n}, dir, time.Now, nil, nil)
	rs.setAllows(allows)
	rs.refresh()
	if st := rs.states(); len(st) != 1 || len(st[0].GetAccessVlans()) != 2 {
		t.Fatalf("states %v", st)
	}
}

// TestNetReporter_Stale: no snapshot, or one older than netReportMaxAge, is
// reported not ready.
func TestNetReporter_Stale(t *testing.T) {
	dir := t.TempDir()
	fakeBridge(t, dir, "br0", "1500", "0")
	now := time.Unix(1_800_000_000, 0)
	r := newNetReporter(&config.CloudHypervisorNetwork{Physnet: "datacenter", Bridge: "br0"}, dir, func() time.Time { return now }, nil)
	if got := r.state(); got.GetReady() || got.GetReason() != hostidentity.PhysnetCheckerFailed {
		t.Fatalf("no snapshot: %v", got)
	}
	r.refresh()
	if !r.state().GetReady() {
		t.Fatal("a fresh snapshot is not ready")
	}
	now = now.Add(netReportMaxAge + time.Second)
	if got := r.state(); got.GetReady() || got.GetReason() != hostidentity.PhysnetCheckerFailed {
		t.Fatalf("stale snapshot: %v", got)
	}
}

// TestNetworkState_NotAttached: before the network is attached the
// configured physical network is reported not ready; without a network
// section there is no source.
func TestNetworkState_NotAttached(t *testing.T) {
	sc := &config.StorageConfig{CloudHypervisor: &config.CloudHypervisorConfig{
		Network: &config.CloudHypervisorNetwork{Physnet: "datacenter", Bridge: "br0"}}}
	s := &agentStorage{sc: sc}
	got := s.netSource().NetworkState(context.Background())
	if len(got) != 1 || got[0].GetName() != "datacenter" || got[0].GetReason() != hostidentity.PhysnetHelperUnavailable {
		t.Fatalf("not attached: %v", got)
	}
	if (&agentStorage{sc: &config.StorageConfig{}}).netSource() != nil {
		t.Fatal("a source without a network section")
	}
	var none *agentStorage
	if none.netSource() != nil {
		t.Fatal("a source without storage")
	}
}

// TestNetReporter_Capabilities: a ready physical network reports the
// anti-spoofing capabilities exactly while the net helper says it enforces
// TAP filters; a physical network that is not ready reports none; every
// such report passes the contract.
func TestNetReporter_Capabilities(t *testing.T) {
	n := &config.CloudHypervisorNetwork{Physnet: "datacenter", Bridge: "br0"}
	all := []string{"antispoof-mac", "antispoof-ipv4", "antispoof-ipv6"}
	for name, tc := range map[string]struct {
		filtering bool
		ready     bool
		want      []string
	}{
		"filtering":           {true, true, all},
		"not filtering":       {false, true, nil},
		"filtering not ready": {true, false, nil},
	} {
		dir := t.TempDir()
		if tc.ready {
			fakeBridge(t, dir, "br0", "1500", "0")
		}
		caps := func(context.Context) []string {
			if tc.filtering {
				return all
			}
			return nil
		}
		r := newNetReporter(n, dir, time.Now, caps)
		got := r.check()
		if !slices.Equal(got.GetCapabilities(), tc.want) {
			t.Errorf("%s: capabilities %v, want %v", name, got.GetCapabilities(), tc.want)
		}
		nw := &providerv1.HostNetwork{RequestedVersion: 1, Version: 1, Physnets: []*providerv1.PhysnetState{got}}
		if err := hostidentity.VerifyNetwork(nw, 1, hostidentity.NetworkAgentAPIVersion); err != nil {
			t.Errorf("%s: the report breaks the contract: %v", name, err)
		}
	}
}

// TestNetReporter_LiveCapabilities: with a live source, the reported
// capabilities follow the helper's latest answer between refreshes, both
// ways (the lab saw them lag the helper by one report in each direction);
// a physical network that is not ready (or a stale snapshot) still reports
// none.
func TestNetReporter_LiveCapabilities(t *testing.T) {
	n := &config.CloudHypervisorNetwork{Physnet: "datacenter", Bridge: "br0"}
	all := []string{"antispoof-mac", "antispoof-ipv4", "antispoof-ipv6"}
	dir := t.TempDir()
	fakeBridge(t, dir, "br0", "1500", "0")
	now := time.Unix(1_800_000_000, 0)
	filtering := true
	live := func() []string {
		if filtering {
			return all
		}
		return nil
	}
	r := newNetReporter(n, dir, func() time.Time { return now }, func(context.Context) []string { return live() })
	r.live = live
	r.refresh()
	if got := r.state().GetCapabilities(); !slices.Equal(got, all) {
		t.Fatalf("filtering: %v", got)
	}
	// The helper stops filtering after the refresh: withdrawn at once.
	filtering = false
	if got := r.state().GetCapabilities(); got != nil {
		t.Errorf("withdrawn one refresh late: %v", got)
	}
	// It filters again: given back at once.
	r.refresh()
	filtering = true
	if got := r.state().GetCapabilities(); !slices.Equal(got, all) {
		t.Errorf("given back one refresh late: %v", got)
	}
	// Not ready: none, whatever the helper says.
	if err := os.WriteFile(filepath.Join(dir, "br0", "bridge", "vlan_filtering"), []byte("1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r.refresh()
	if got := r.state(); got.GetReady() || got.GetCapabilities() != nil {
		t.Errorf("not ready: %v", got)
	}
	now = now.Add(netReportMaxAge + time.Second)
	if got := r.state(); got.GetReady() || got.GetCapabilities() != nil {
		t.Errorf("stale: %v", got)
	}
}

// TestNetReportReconcilesPeriodically: every refresh of the running report
// is preceded by the network reconcile (before, it ran at the agent's start
// only, so a TAP the net helper set down stayed down, and one it did not
// know stayed up unfiltered, until the next start).
func TestNetReportReconcilesPeriodically(t *testing.T) {
	dir := t.TempDir()
	fakeBridge(t, dir, "br0", "1500", "0")
	r := newNetReports([]config.CloudHypervisorNetwork{{Physnet: "datacenter", Bridge: "br0"}}, dir, time.Now, nil, nil)
	r.every = time.Millisecond
	repaired := make(chan struct{}, 8)
	r.repair = func(context.Context) {
		select {
		case repaired <- struct{}{}:
		default:
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); r.run(ctx) }()
	for range 3 {
		select {
		case <-repaired:
		case <-time.After(5 * time.Second):
			cancel()
			<-done
			t.Fatal("the running report does not reconcile the network")
		}
	}
	cancel()
	<-done
}

// TestNetworkState_SeveralPhysnets: every configured physical network is
// reported, sorted by name, each from its own bridge: a missing bridge or an
// MTU mismatch on one leaves the others ready.
func TestNetworkState_SeveralPhysnets(t *testing.T) {
	sc := &config.StorageConfig{CloudHypervisor: &config.CloudHypervisorConfig{Networks: []config.CloudHypervisorNetwork{
		{Physnet: "san", Bridge: "br1"}, {Physnet: "dev", Bridge: "br0"}, {Physnet: "gone", Bridge: "br9"}}}}
	s := &agentStorage{sc: sc}
	got := s.netSource().NetworkState(context.Background())
	if len(got) != 3 || got[0].GetName() != "dev" || got[1].GetName() != "gone" || got[2].GetName() != "san" {
		t.Fatalf("not attached: %v", got)
	}
	for _, st := range got {
		if st.GetReady() || st.GetReason() != hostidentity.PhysnetHelperUnavailable {
			t.Fatalf("not attached: %v", st)
		}
	}

	dir := t.TempDir()
	fakeBridge(t, dir, "br0", "1500", "0")
	fakeBridge(t, dir, "br1", "9000", "0")
	fakePort(t, dir, "br1", "uplink1", "1500", false) // an uplink smaller than the bridge
	r := newNetReports(sc.CloudHypervisor.PhysicalNetworks(), dir, time.Now, nil, nil)
	r.refresh()
	s.netReport.Store(r)
	got = s.NetworkState(context.Background())
	if len(got) != 3 {
		t.Fatalf("%v", got)
	}
	if !got[0].GetReady() || got[0].GetMtu() != 1500 || !got[0].GetUntagged() {
		t.Errorf("dev: %v", got[0])
	}
	if got[1].GetReady() || got[1].GetReason() != hostidentity.PhysnetBridgeMissing {
		t.Errorf("gone: %v", got[1])
	}
	if got[2].GetReady() || got[2].GetReason() != hostidentity.PhysnetMTUMismatch {
		t.Errorf("san: %v", got[2])
	}
	if states := s.physnetStates(); len(states) != 3 || !states[0].GetReady() {
		t.Errorf("the executor's view: %v", states)
	}
}
