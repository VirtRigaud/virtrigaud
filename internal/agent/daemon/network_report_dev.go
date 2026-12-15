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
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/agent/config"
	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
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

// netReporter keeps the network report's snapshot of one physical network
// of the storage configuration.
type netReporter struct {
	physnet string
	bridge  string
	// sysfs is the interface directory (sysClassNet; tests use a temporary
	// directory).
	sysfs string
	now   func() time.Time
	snap  atomic.Pointer[netSnapshot]
	// caps reports the anti-spoofing capabilities the net helper enforces
	// now (nil: none).
	caps func(context.Context) []string
	// live, when set, reports the anti-spoofing capabilities from the net
	// helper's latest TAP_LIST answer, without waiting; state() reports
	// them in place of the snapshot's, so they follow the helper's
	// filtering at once rather than one refresh late.
	live func() []string
}

// netCapsTimeout bounds the net helper's answer about its filters.
const netCapsTimeout = 5 * time.Second

// netSnapshot is one refresh of the report.
type netSnapshot struct {
	at    time.Time
	state *providerv1.PhysnetState
}

// newNetReporter returns the reporter of physical network n; caps (nil:
// none) reports the anti-spoofing capabilities the net helper enforces.
func newNetReporter(n *config.CloudHypervisorNetwork, sysfs string, now func() time.Time, caps func(context.Context) []string) *netReporter {
	return &netReporter{physnet: n.Physnet, bridge: n.Bridge, sysfs: sysfs, now: now, caps: caps}
}

// refresh takes a new snapshot.
func (r *netReporter) refresh() {
	r.snap.Store(&netSnapshot{at: r.now(), state: r.check()})
}

// notReady is the state of the physical network, not ready for reason.
func (r *netReporter) notReady(reason string) *providerv1.PhysnetState {
	return &providerv1.PhysnetState{Name: r.physnet, Reason: reason}
}

// check reads the bridge's state: it must exist and be a Linux bridge
// (BRIDGE_MISSING), have an MTU within the contract's bounds (MTU_MISMATCH),
// not filter VLANs (FILTERING: this agent puts VM NICs on the untagged
// segment only), and have no port other than a TAP with a smaller MTU than
// its own (MTU_MISMATCH: an uplink at 1500 under a bridge set to 9000 would
// carry 1500). A read that fails otherwise is CHECKER_FAILED. A ready
// physical network reports the anti-spoofing capabilities only while the
// net helper says it enforces TAP filters (its nft passed its start check
// and its table was read now); otherwise none.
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
	if reason := r.checkPorts(dir, mtu); reason != "" {
		return r.notReady(reason)
	}
	st := &providerv1.PhysnetState{Name: r.physnet, Ready: true, Mtu: uint32(mtu), Untagged: true}
	if r.caps != nil {
		ctx, cancel := context.WithTimeout(context.Background(), netCapsTimeout)
		defer cancel()
		st.Capabilities = r.caps(ctx)
	}
	return st
}

// checkPorts checks the ports of the bridge at dir (its brif directory)
// against the bridge's MTU: any port that is not a TAP (a TAP has a
// tun_flags attribute; the VMs' TAPs take the bridge's MTU) with a smaller
// MTU is MTU_MISMATCH; a port list or port MTU that cannot be read is
// CHECKER_FAILED. It returns "" when every port fits.
func (r *netReporter) checkPorts(dir string, mtu uint64) string {
	ports, err := os.ReadDir(filepath.Join(dir, "brif"))
	if err != nil {
		return hostidentity.PhysnetCheckerFailed
	}
	for _, p := range ports {
		port := filepath.Join(r.sysfs, p.Name())
		if _, err := os.Stat(filepath.Join(port, "tun_flags")); err == nil {
			continue
		} else if !errors.Is(err, fs.ErrNotExist) {
			return hostidentity.PhysnetCheckerFailed
		}
		pm, err := readSysUint(filepath.Join(port, "mtu"))
		if err != nil {
			return hostidentity.PhysnetCheckerFailed
		}
		if pm < mtu {
			return hostidentity.PhysnetMTUMismatch
		}
	}
	return ""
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
// A ready physical network's anti-spoofing capabilities are the live ones
// (the net helper's latest TAP_LIST answer: the network reconcile's, the
// refresh's or any other) when there is a live source: a helper that stops
// filtering loses them with the first answer that says so, and gets them
// back the same way.
func (r *netReporter) state() *providerv1.PhysnetState {
	sn := r.snap.Load()
	if sn == nil || r.now().Sub(sn.at) > netReportMaxAge {
		return r.notReady(hostidentity.PhysnetCheckerFailed)
	}
	st := proto.CloneOf(sn.state)
	if st.GetReady() && r.live != nil && !guard.Off(guard.NetFilterLiveCapabilities) {
		st.Capabilities = r.live()
	}
	return st
}

// netReports are the network reports of every configured physical network,
// sorted by name, refreshed together.
type netReports struct {
	reps []*netReporter
	// repair, when set, reconciles the VM network before each refresh of
	// run (the network reconcile), once for all physical networks.
	repair func(context.Context)
	// every is run's period (netReportEvery; tests set their own).
	every time.Duration
}

// newNetReports returns the reports of physnets (sorted by name), each
// read from sysfs at now, with caps.
func newNetReports(physnets []config.CloudHypervisorNetwork, sysfs string, now func() time.Time,
	caps func(context.Context) []string, live func() []string) *netReports {
	ps := slices.Clone(physnets)
	sort.Slice(ps, func(i, j int) bool { return ps[i].Physnet < ps[j].Physnet })
	out := &netReports{every: netReportEvery}
	for i := range ps {
		r := newNetReporter(&ps[i], sysfs, now, caps)
		r.live = live
		out.reps = append(out.reps, r)
	}
	return out
}

// refresh takes a new snapshot of every physical network.
func (s *netReports) refresh() {
	for _, r := range s.reps {
		r.refresh()
	}
}

// states is every physical network's state from its snapshot, sorted by
// name: each one truthful on its own (a bridge missing on one does not
// change another's).
func (s *netReports) states() []*providerv1.PhysnetState {
	out := make([]*providerv1.PhysnetState, 0, len(s.reps))
	for _, r := range s.reps {
		out = append(out, r.state())
	}
	return out
}

// run refreshes the snapshots every s.every until ctx ends, after the
// network reconcile (repair) when there is one.
func (s *netReports) run(ctx context.Context) {
	t := time.NewTicker(s.every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if s.repair != nil && !guard.Off(guard.NetFilterPeriodicReconcile) {
				s.repair(ctx)
			}
			s.refresh()
		}
	}
}

// physnets is the storage configuration's physical networks (none without
// a network section).
func (s *agentStorage) physnets() []config.CloudHypervisorNetwork {
	if s == nil || s.sc == nil || s.sc.CloudHypervisor == nil {
		return nil
	}
	return s.sc.CloudHypervisor.PhysicalNetworks()
}

// netSource is the agent's network report as the server's NetworkSource;
// nil when the storage configuration has no network section (the server
// then answers with no physical networks).
func (s *agentStorage) netSource() server.NetworkSource {
	if len(s.physnets()) == 0 {
		return nil
	}
	return s
}

// vmNetSource is the executor's VM NIC state as the server's
// VMNetworkSource; nil without a network section or an executor that
// reports NICs (the answers then carry no NIC state, which proves nothing).
func (s *agentStorage) vmNetSource() server.VMNetworkSource {
	if s.netSource() == nil {
		return nil
	}
	return vmNetAdapter{s}
}

// vmNetAdapter asks the executor at each call (it may be set after the
// server is made).
type vmNetAdapter struct{ s *agentStorage }

// VMNetworkState implements server.VMNetworkSource: an executor that
// reports no NICs refuses (no answer), never answers "no NIC".
func (a vmNetAdapter) VMNetworkState(ctx context.Context, vm string, binding []byte) ([]*providerv1.NICState, error) {
	v, ok := a.s.exec.(server.VMNetworkSource)
	if !ok {
		return nil, errors.New("the executor reports no VM NIC state")
	}
	return v.VMNetworkState(ctx, vm, binding)
}

// NetworkState implements server.NetworkSource from the snapshots, without
// waiting for anything: one state per configured physical network, sorted
// by name. Before the network is attached (or when attaching it failed: the
// cause is in the agent log) and after the storage is closed, every
// physical network is reported not ready (HELPER_UNAVAILABLE).
func (s *agentStorage) NetworkState(context.Context) []*providerv1.PhysnetState {
	r := s.netReport.Load()
	if r == nil {
		var out []*providerv1.PhysnetState
		for _, n := range s.physnets() {
			out = append(out, &providerv1.PhysnetState{Name: n.Physnet, Reason: hostidentity.PhysnetHelperUnavailable})
		}
		sort.Slice(out, func(i, j int) bool { return out[i].GetName() < out[j].GetName() })
		return out
	}
	return r.states()
}

// startNetReport starts the network report once the network is attached;
// it does nothing without one. The goroutine ends with ctx. Before each
// refresh it reconciles the VM network (repairNetwork): a running VM's
// filtered TAP that the net helper set down (its filter was lost, the
// helper restarted without its table) or whose filter is not its desired
// one is attached and activated again, within one report period.
func (s *agentStorage) startNetReport(ctx context.Context, log logr.Logger) {
	if !s.netAttached || s.netSource() == nil {
		return
	}
	r := newNetReports(s.physnets(), sysClassNet, time.Now, s.netCaps, s.netLiveCaps)
	r.repair = func(ctx context.Context) { s.repairNetwork(ctx, log) }
	r.refresh()
	s.netReport.Store(r)
	// The executor realises a network authorisation only against the
	// physical networks' current reported state (none once the storage is
	// closed).
	if px, ok := s.exec.(physnetStateSetter); ok {
		px.SetPhysnetStates(s.physnetStates)
	}
	s.netReportDone = make(chan struct{})
	go func() {
		defer close(s.netReportDone)
		r.run(ctx)
	}()
}

// physnetStateSetter is an executor that realises network authorisations
// against the physical networks' state (the cloudhypervisor executor).
type physnetStateSetter interface {
	SetPhysnetStates(f func() []*providerv1.PhysnetState)
}

// physnetStates is the physical networks' state from the reports' snapshots
// (nil: no report).
func (s *agentStorage) physnetStates() []*providerv1.PhysnetState {
	r := s.netReport.Load()
	if r == nil {
		return nil
	}
	return r.states()
}
