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
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"sort"
	"time"

	"github.com/go-logr/logr"

	"github.com/projectbeskar/virtrigaud/internal/agent/config"
	chexec "github.com/projectbeskar/virtrigaud/internal/agent/executor/cloudhypervisor"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/client"
	hsconfig "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/config"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/netlife"
	"github.com/projectbeskar/virtrigaud/internal/agent/netlife/linuxbridge"
)

// netHelper is the net role the Linux bridge backend asks, and its
// identification.
type netHelper interface {
	linuxbridge.Helper
	Identify(ctx context.Context, r role.Role) (*client.Identity, error)
}

var _ netHelper = (*client.Client)(nil)

// The executor asks the Linux bridge backend, at a Create's admission and
// before a power-on, whether the net helper filters now; a backend it cannot
// ask is taken for one that does not.
var _ chexec.FilterProber = (*linuxbridge.Backend)(nil)

// The residue collector's loop reads the executor's uid claims in full at
// every look, so the host-level claim state is reported.
var _ claimStateChecker = (*chexec.Executor)(nil)

// networkExecutor is an executor with VM networking (the cloudhypervisor
// executor).
type networkExecutor interface {
	AttachNetworks(b chexec.Network, physnets []chexec.Physnet) error
	ReconcileNetwork(ctx context.Context) (netlife.Report, error)
	SetRequireNetworkAuthorization(require bool)
	UnauthorizedNICVMs() (int, error)
}

// newNetBackend returns the Linux bridge backend of the storage
// configuration's physical networks (its network or networks section) over
// the net helper, after it identified (the net role is identified only by
// an agent configured with a network), with each physical network's name
// and segment, sorted by name, or nil when there is no section. The helper
// configuration (the agent's own reading of it) must name every bridge
// too, and allow each access VLAN (the host's own and the catalogue's) on
// its bridge: one physical network that does not fit refuses them all.
func (h *hostHelpers) newNetBackend(ctx context.Context, sc *config.StorageConfig) (*linuxbridge.Backend, []chexec.Physnet, error) {
	if sc == nil || sc.CloudHypervisor == nil || len(sc.CloudHypervisor.PhysicalNetworks()) == 0 {
		return nil, nil, nil
	}
	if h == nil || h.net == nil {
		return nil, nil, errors.New("the VM network needs the host helpers")
	}
	m := map[string]linuxbridge.Physnet{}
	var out []chexec.Physnet
	for _, n := range sc.CloudHypervisor.PhysicalNetworks() {
		seg := netlife.Segment{AccessVLAN: n.AccessVLAN, MTU: n.MTU}
		switch {
		case !h.cfg.Network.HasBridge(n.Bridge):
			return nil, nil, fmt.Errorf("the helper configuration does not name bridge %q in network.bridges", n.Bridge)
		case seg.AccessVLAN != 0 && !h.cfg.Network.AllowsVLAN(n.Bridge, seg.AccessVLAN):
			return nil, nil, fmt.Errorf("the helper configuration does not allow VLAN %d on bridge %q in network.accessVLANs", seg.AccessVLAN, n.Bridge)
		}
		for _, v := range n.AccessVLANs {
			if !h.cfg.Network.AllowsVLAN(n.Bridge, v) {
				return nil, nil, fmt.Errorf("the helper configuration does not allow VLAN %d on bridge %q in network.accessVLANs", v, n.Bridge)
			}
		}
		m[n.Physnet] = linuxbridge.Physnet{Bridge: n.Bridge, Segment: seg, AccessVLANs: n.AccessVLANs}
		out = append(out, chexec.Physnet{Name: n.Physnet, Segment: seg, AccessVLANs: n.AccessVLANs})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	id, err := h.net.Identify(ctx, role.Net)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: host helper %s: %w", client.Reason(err), role.Net, err)
	}
	h.log.Info("host helper identified", "role", id.Role, "version", id.HelperVersion, "protocol", id.ProtocolVersion,
		"seccomp_filters", id.SeccompFilters)
	b, err := linuxbridge.New(h.net, m)
	if err != nil {
		return nil, nil, err
	}
	return b, out, nil
}

// attachNetwork gives a network executor its backend (none without a network
// section).
func (s *agentStorage) attachNetwork(ctx context.Context, log logr.Logger) error {
	nx, ok := s.exec.(networkExecutor)
	if !ok {
		return nil
	}
	b, physnets, err := s.helpers.newNetBackend(ctx, s.sc)
	if err != nil || b == nil {
		return err
	}
	// Each bridge's interface index is recorded as the agent attaches (a
	// bridge that cannot be read yet is recorded at the first report that
	// reads it): the name alone is not the bridge.
	ids := newBridgeIdentities(sysClassNet)
	for _, n := range s.physnets() {
		if err := ids.check(n.Bridge); err != nil && !errors.Is(err, fs.ErrNotExist) {
			log.Info("the bridge's interface index cannot be recorded now", "physnet", n.Physnet, "error", err.Error())
		}
	}
	b.SetBridgeVerifier(ids.verify)
	s.netIDs = ids
	nx.SetRequireNetworkAuthorization(s.requireNetworkAuth())
	if err := nx.AttachNetworks(b, physnets); err != nil {
		return err
	}
	s.netAttached = true
	s.warnUnauthorizedNICs(nx, log)
	// The network report lists an access VLAN only when the helper's
	// configuration (the agent's reading of it) allows it on the bridge.
	s.adoptNetAllows(s.helpers.cfg)
	s.netCaps = b.FilterCapabilities
	s.netLiveCaps = func() []string { return b.LiveFilterCapabilities(netReportMaxAge) }
	log.Info("VM network attached", "backend", b.String())
	return nil
}

// warnUnauthorizedNICs logs, when the agent requires network
// authorisations, how many VMs of this host already have a NIC without one.
// Requiring them does not stop those VMs (adoption and the network reconcile
// keep their TAPs up): an operator must stop or recreate them.
func (s *agentStorage) warnUnauthorizedNICs(nx networkExecutor, log logr.Logger) {
	if !s.requireNetworkAuth() {
		return
	}
	n, err := nx.UnauthorizedNICVMs()
	switch {
	case err != nil:
		log.Error(err, "the VMs with a NIC realised without a network authorisation could not be counted")
	case n > 0:
		log.Info("WARNING: VMs with a NIC realised without a network authorisation keep running; this agent requires one for any new "+
			"Create, power-on or reboot, so stop or recreate them", "vms", n)
	}
}

// reconcileNetwork is the network's recovery at start: it re-asserts every
// recorded NIC and reports what it found. Its failures are logged; it
// never removes a TAP no record names. It runs again at every network
// report (repairNetwork).
func (s *agentStorage) reconcileNetwork(ctx context.Context, log logr.Logger) {
	nx, ok := s.exec.(networkExecutor)
	if !ok || !s.netAttached {
		return
	}
	rep, err := nx.ReconcileNetwork(ctx)
	log.Info("VM network reconciled", "adopted", len(rep.Adopted), "recreated", len(rep.Recreated), "released", len(rep.Released),
		"activated", len(rep.Activated), "deactivated", len(rep.Deactivated), "conflicts", len(rep.Conflicts),
		"orphans", len(rep.Orphans), "drift", len(rep.Drift))
	for _, f := range append(append(append([]netlife.Finding(nil), rep.Conflicts...), rep.Orphans...), rep.Drift...) {
		log.Info("VM network finding", "tap", f.TapName, "detail", f.Detail)
	}
	if err != nil {
		log.Error(err, "the VM network reconcile did not finish; it runs again at the next network report")
	}
}

// repairTimeout bounds one periodic network reconcile.
const repairTimeout = 20 * time.Second

// repairNetwork is the network reconcile of every network report: what the
// start's reconcile does, for the VMs with no step running. It logs only
// what it changed and the drift it found; the rest at V(1).
func (s *agentStorage) repairNetwork(ctx context.Context, log logr.Logger) {
	nx, ok := s.exec.(networkExecutor)
	if !ok || !s.netAttached {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, repairTimeout)
	defer cancel()
	rep, err := nx.ReconcileNetwork(ctx)
	changed := len(rep.Recreated)+len(rep.Released)+len(rep.Activated)+len(rep.Deactivated) != 0
	l := log.V(1)
	if changed || err != nil {
		l = log
	}
	l.Info("VM network reconciled", "recreated", len(rep.Recreated), "released", len(rep.Released),
		"activated", len(rep.Activated), "deactivated", len(rep.Deactivated), "conflicts", len(rep.Conflicts),
		"orphans", len(rep.Orphans), "drift", len(rep.Drift))
	for _, f := range rep.Drift {
		l.Info("VM network finding", "tap", f.TapName, "detail", f.Detail)
	}
	if err != nil {
		log.Error(err, "the VM network reconcile did not finish; it runs again at the next network report")
	}
}

// adoptNetAllows makes hc the helper configuration the report's VLAN
// allow-list is read from.
func (s *agentStorage) adoptNetAllows(hc *hsconfig.Config) {
	s.netAllowNet.Store(hc.Network)
	s.netAllowDigest = hc.Digest()
	if s.netAllows == nil {
		s.netAllows = func(bridge string, vlan uint16) bool { return s.netAllowNet.Load().AllowsVLAN(bridge, vlan) }
	}
}

// netAllowTimeout bounds one IDENTIFY of the net helper for the allow-list.
const netAllowTimeout = 10 * time.Second

// refreshNetAllows keeps the report's VLAN allow-list that of the net
// helper's running configuration. The helper's IDENTIFY carries the digest
// of the configuration it runs: when it is the one the allow-list was read
// from, nothing changes; when it differs (the helper was restarted with a
// changed file) the file is read again and adopted only if its digest is
// the helper's; otherwise no access VLAN is listed until the helper's
// configuration is one the agent can read, never a stale list. A helper that
// does not answer lists none either (its network is not ready then anyway).
// It runs from the network report's goroutine, before each refresh.
func (s *agentStorage) refreshNetAllows(ctx context.Context, log logr.Logger) {
	if s.helpers == nil || s.helpers.net == nil || guard.Off(guard.NetReportAllowsFollowHelper) {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, netAllowTimeout)
	defer cancel()
	// A digest that is not the agent's own reading is an error of IDENTIFY
	// that still carries the helper's digest.
	id, err := s.helpers.net.Identify(ctx, role.Net)
	if id == nil || len(id.ConfigDigest) == 0 {
		s.netAllowNet.Store(&hsconfig.Network{})
		s.netAllowDigest = nil
		log.Info("the net helper did not identify: no access VLAN is reported", "error", fmt.Sprint(err))
		return
	}
	if bytes.Equal(id.ConfigDigest, s.netAllowDigest) {
		return
	}
	if s.helpers.reloadCfg != nil {
		if hc, lerr := s.helpers.reloadCfg(); lerr == nil && hc != nil && bytes.Equal(hc.Digest(), id.ConfigDigest) {
			s.adoptNetAllows(hc)
			log.Info("the net helper runs a changed configuration: its access VLANs are read again")
			return
		}
	}
	s.netAllowNet.Store(&hsconfig.Network{})
	s.netAllowDigest = nil
	log.Info("the net helper's configuration is not one the agent can read: no access VLAN is reported")
}
