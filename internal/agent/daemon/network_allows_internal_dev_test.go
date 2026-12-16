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
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-logr/logr"

	"github.com/projectbeskar/virtrigaud/internal/agent/config"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/client"
	hsconfig "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/config"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// digestNetHelper is a net helper that answers IDENTIFY with the digest of
// the configuration it runs, as the real client does (a digest that is not
// the agent's own reading is ErrConfig, with the identity).
type digestNetHelper struct {
	fakeNetHelper
	running *hsconfig.Config
	down    bool
}

func (f *digestNetHelper) Identify(_ context.Context, r role.Role) (*client.Identity, error) {
	if f.down {
		return nil, errors.New("helper down")
	}
	return &client.Identity{Role: r.String(), ConfigDigest: f.running.Digest()}, client.ErrConfig
}

func allowsCfg(vlans ...uint16) *hsconfig.Config {
	return &hsconfig.Config{Network: &hsconfig.Network{Bridges: []string{"br0"}, AccessVLANs: map[string][]uint16{"br0": vlans}}}
}

func listedVLANs(t *testing.T, r *netReports) map[uint32]bool {
	t.Helper()
	st := r.states()
	if len(st) != 1 || !st[0].GetReady() {
		t.Fatalf("the physical network is not ready: %v", st)
	}
	out := map[uint32]bool{}
	for _, rg := range st[0].GetAccessVlans() {
		for v := rg.GetFirst(); v <= rg.GetLast(); v++ {
			out[v] = true
		}
	}
	return out
}

// TestNetReportAllowsFollowHelper: when the net helper runs another
// configuration than the one the allow-list was read from, the report
// follows the helper's: a VLAN it no longer allows is dropped within one
// report period, one it allows again is listed again, and a configuration
// the agent cannot read (or a helper that does not answer) lists none.
func TestNetReportAllowsFollowHelper(t *testing.T) {
	dir := t.TempDir()
	fakeBridge(t, dir, "br0", "1500", "1")
	if err := os.WriteFile(filepath.Join(dir, "br0", "bridge", "vlan_protocol"), []byte("0x8100\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	both, only10, other := allowsCfg(10, 20), allowsCfg(10), allowsCfg(30)
	h := &digestNetHelper{running: both}
	disk := both
	s := &agentStorage{helpers: &hostHelpers{cfg: both, net: h, log: logr.Discard(),
		reloadCfg: func() (*hsconfig.Config, error) { return disk, nil }}}
	s.adoptNetAllows(both)
	n := config.CloudHypervisorNetwork{Physnet: "lab", Bridge: "br0", AccessVLANs: []uint16{10, 20}}
	r := newNetReports([]config.CloudHypervisorNetwork{n}, dir, time.Now, nil, nil)
	r.setAllows(s.netAllows)
	r.prepare = func(ctx context.Context) { s.refreshNetAllows(ctx, logr.Discard()) }
	ctx := context.Background()
	period := func() map[uint32]bool { r.cycle(ctx); return listedVLANs(t, r) }
	want := func(step string, got map[uint32]bool, vlans ...uint32) {
		t.Helper()
		if len(got) != len(vlans) {
			t.Fatalf("%s: listed %v, want %v", step, got, vlans)
		}
		for _, v := range vlans {
			if !got[v] {
				t.Fatalf("%s: listed %v, want %v", step, got, vlans)
			}
		}
	}

	want("unchanged", period(), 10, 20)

	// The helper restarts with a smaller allow-list, the file says so.
	h.running, disk = only10, only10
	want("shrunk", period(), 10)

	// The helper runs a configuration that is not the file's: nothing.
	h.running = other
	want("unreadable", period())

	// The file catches up with the helper (30 is not permitted by the
	// agent's own configuration, so none is listed either).
	disk = other
	want("other config", period())

	// The helper's wider configuration is back.
	h.running, disk = both, both
	want("restored", period(), 10, 20)

	// A helper that does not answer lists none.
	h.down = true
	want("down", period())
	h.down = false
	want("answers again", period(), 10, 20)
}

// TestNetCycleRefreshesBeforeRepair: the network reconcile of a report
// period sees the report as it is after that period's refresh (a bridge
// that filters again is seen at once), and never one that a refresh that
// could not read the bridge turned not ready.
func TestNetCycleRefreshesBeforeRepair(t *testing.T) {
	dir := t.TempDir()
	fakeBridge(t, dir, "br0", "1500", "0")
	n := config.CloudHypervisorNetwork{Physnet: "lab", Bridge: "br0"}
	r := newNetReports([]config.CloudHypervisorNetwork{n}, dir, time.Now, nil, nil)
	r.refresh()
	var seen []*providerv1.PhysnetState
	r.repair = func(context.Context) { seen = r.states() }
	ctx := context.Background()

	// The bridge filters again (no access VLANs are configured: it must not).
	fakeBridge(t, dir, "br0", "1500", "0")
	r.cycle(ctx)
	if len(seen) != 1 || !seen[0].GetReady() {
		t.Fatalf("the reconcile did not see the fresh report: %v", seen)
	}

	// The bridge goes away: the reconcile of the same period sees it not
	// ready (it sets down, it never activates).
	if err := os.RemoveAll(filepath.Join(dir, "br0")); err != nil {
		t.Fatal(err)
	}
	r.cycle(ctx)
	if len(seen) != 1 || seen[0].GetReady() {
		t.Fatalf("the reconcile saw a stale ready report: %v", seen)
	}
}
