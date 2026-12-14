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
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/agent/config"
	"github.com/projectbeskar/virtrigaud/internal/agent/server"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// The network report is a snapshot of the host's physical network for VM
// NICs, refreshed off the request path from the bridge's sysfs attributes
// (read-only; the agent changes nothing).
const (
	// netReportEvery is how often the snapshot is refreshed.
	netReportEvery = 30 * time.Second
	// netReportMaxAge is the age above which the snapshot is not trusted:
	// the physical network is then reported not ready (CHECKER_FAILED).
	netReportMaxAge = 2 * time.Minute
	// sysClassNet is where the kernel lists network interfaces.
	sysClassNet = "/sys/class/net"
)

// netReporter keeps the network report's snapshot for the storage
// configuration's one physical network.
type netReporter struct {
	physnet string
	bridge  string
	// sysfs is the interface directory (sysClassNet; tests use a temporary
	// directory).
	sysfs string
	now   func() time.Time
	snap  atomic.Pointer[netSnapshot]
}

// netSnapshot is one refresh of the report.
type netSnapshot struct {
	at    time.Time
	state *providerv1.PhysnetState
}

// newNetReporter returns the reporter of the network section n.
func newNetReporter(n *config.CloudHypervisorNetwork, sysfs string, now func() time.Time) *netReporter {
	return &netReporter{physnet: n.Physnet, bridge: n.Bridge, sysfs: sysfs, now: now}
}

// refresh takes a new snapshot.
func (r *netReporter) refresh() {
	r.snap.Store(&netSnapshot{at: r.now(), state: r.check()})
}

// run refreshes the snapshot every netReportEvery until ctx ends.
func (r *netReporter) run(ctx context.Context) {
	t := time.NewTicker(netReportEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			r.refresh()
		}
	}
}

// notReady is the state of the physical network, not ready for reason.
func (r *netReporter) notReady(reason string) *providerv1.PhysnetState {
	return &providerv1.PhysnetState{Name: r.physnet, Reason: reason}
}

// check reads the bridge's state: it must exist and be a Linux bridge
// (BRIDGE_MISSING), have an MTU within the contract's bounds (MTU_MISMATCH)
// and not filter VLANs (FILTERING: this agent puts VM NICs on the untagged
// segment only). A read that fails otherwise is CHECKER_FAILED. A ready
// physical network reports no capability: this agent enforces no
// anti-spoofing yet.
func (r *netReporter) check() *providerv1.PhysnetState {
	dir := filepath.Join(r.sysfs, r.bridge)
	if _, err := os.Stat(filepath.Join(dir, "bridge")); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return r.notReady(hostidentity.PhysnetBridgeMissing)
		}
		return r.notReady(hostidentity.PhysnetCheckerFailed)
	}
	mtu, err := readSysUint(filepath.Join(dir, "mtu"))
	if err != nil {
		return r.notReady(hostidentity.PhysnetCheckerFailed)
	}
	if mtu < hostidentity.PhysnetMinMTU || mtu > hostidentity.PhysnetMaxMTU {
		return r.notReady(hostidentity.PhysnetMTUMismatch)
	}
	filtering, err := readSysUint(filepath.Join(dir, "bridge", "vlan_filtering"))
	if err != nil {
		return r.notReady(hostidentity.PhysnetCheckerFailed)
	}
	if filtering != 0 {
		return r.notReady(hostidentity.PhysnetFiltering)
	}
	return &providerv1.PhysnetState{Name: r.physnet, Ready: true, Mtu: uint32(mtu), Untagged: true}
}

// readSysUint reads a sysfs attribute holding one unsigned decimal number.
func readSysUint(path string) (uint64, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	return strconv.ParseUint(strings.TrimSpace(string(b)), 10, 32)
}

// state returns the physical network's state from the snapshot: not ready
// (CHECKER_FAILED) when there is none or it is older than netReportMaxAge.
func (r *netReporter) state() *providerv1.PhysnetState {
	sn := r.snap.Load()
	if sn == nil || r.now().Sub(sn.at) > netReportMaxAge {
		return r.notReady(hostidentity.PhysnetCheckerFailed)
	}
	return proto.CloneOf(sn.state)
}

// netSource is the agent's network report as the server's NetworkSource;
// nil when the storage configuration has no network section (the server
// then answers with no physical networks).
func (s *agentStorage) netSource() server.NetworkSource {
	if s == nil || s.sc == nil || s.sc.CloudHypervisor == nil || s.sc.CloudHypervisor.Network == nil {
		return nil
	}
	return s
}

// NetworkState implements server.NetworkSource from the snapshot, without
// waiting for anything. Before the network is attached (or when attaching
// it failed: the cause is in the agent log) and after the storage is
// closed, the physical network is reported not ready (HELPER_UNAVAILABLE).
func (s *agentStorage) NetworkState(context.Context) []*providerv1.PhysnetState {
	r := s.netReport.Load()
	if r == nil {
		return []*providerv1.PhysnetState{{Name: s.sc.CloudHypervisor.Network.Physnet, Reason: hostidentity.PhysnetHelperUnavailable}}
	}
	return []*providerv1.PhysnetState{r.state()}
}

// startNetReport starts the network report once the network is attached;
// it does nothing without one. The goroutine ends with ctx.
func (s *agentStorage) startNetReport(ctx context.Context) {
	if !s.netAttached || s.netSource() == nil {
		return
	}
	r := newNetReporter(s.sc.CloudHypervisor.Network, sysClassNet, time.Now)
	r.refresh()
	s.netReport.Store(r)
	s.netReportDone = make(chan struct{})
	go func() {
		defer close(s.netReportDone)
		r.run(ctx)
	}()
}
