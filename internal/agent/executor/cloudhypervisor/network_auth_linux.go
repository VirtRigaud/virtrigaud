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

package cloudhypervisor

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"sort"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/agent/executor"
	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/netfilter"
	"github.com/projectbeskar/virtrigaud/internal/agent/netlife"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// The network authorisation of a Create, power-on or reboot
// (NetworkAuthorization, in the signed request) is realised exactly or not
// at all. The agent's admission already refused one it cannot realise in
// kind (an anti-spoofing mode, a malformed MAC or address); the executor
// checks it against this host: every NIC is on the host's physical network,
// which must be ready and at exactly the authorised MTU; an untagged NIC's
// bridge must not filter VLANs, and an access VLAN NIC's VLAN must be one
// the agent's configuration permits on that physical network and its
// current report lists (the bridge filters VLANs and the net helper allows
// it); its anti-spoofing mode must be enforced there now (the network
// report's live capabilities, and the net helper asked at that moment), and
// a power-on's or reboot's NICs are the ones the VM was created with, on the
// access VLAN they were created with (never moved). A
// mismatch is a definite refusal, before anything is made or started: a
// Create's at its prepare-storage step (admitNetwork), before its uid is
// claimed, so it fails clean; a power-on's or reboot's at its first step.

// SetPhysnetState gives the executor the current state of a host's one
// physical network (SetPhysnetStates).
func (e *Executor) SetPhysnetState(f func() *providerv1.PhysnetState) {
	if f == nil {
		e.SetPhysnetStates(nil)
		return
	}
	e.SetPhysnetStates(func() []*providerv1.PhysnetState {
		if st := f(); st != nil {
			return []*providerv1.PhysnetState{st}
		}
		return nil
	})
}

// SetPhysnetStates gives the executor the physical networks' current state
// (the agent's network report). Without it no network authorisation is
// realised.
func (e *Executor) SetPhysnetStates(f func() []*providerv1.PhysnetState) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.physnetStates = f
}

// currentPhysnet is physical network name's current state, or nil (no
// report, or none for it).
func (e *Executor) currentPhysnet(name string) *providerv1.PhysnetState {
	e.mu.Lock()
	f := e.physnetStates
	e.mu.Unlock()
	if f == nil {
		return nil
	}
	for _, st := range f() {
		if st.GetName() == name {
			return st
		}
	}
	return nil
}

// checkNoAuthorizedNICs refuses an authorisation of NICs for a Create that
// asks for none. An authorisation that names no NICs is the manager's
// statement that the VM has none, and is accepted; an absent one is too (the
// request asks for no network, so there is nothing to authorise). It is not
// the only gate on the NIC count: for a Create that does ask for networks,
// checkAuthorizedNICs requires the authorisation to name exactly as many NICs
// (a zero-NIC authorisation is refused there), and a power-on or reboot is
// checked against the NICs recorded on the VM.
func checkNoAuthorizedNICs(auth *providerv1.NetworkAuthorization) error {
	if len(auth.GetNics()) != 0 || (auth != nil && guard.Off(guard.CHNetZeroNICAuthExact)) {
		return fmt.Errorf("%w: a network authorisation names NICs the request does not ask for", errRequest)
	}
	return nil
}

// authorizedVLAN is NIC authorisation n's access VLAN (0: untagged),
// refused outside 0 to netlife.MaxVLAN.
func authorizedVLAN(n *providerv1.NICAuthorization) (uint16, error) {
	v := n.GetAccessVlan()
	if v > netlife.MaxVLAN {
		return 0, fmt.Errorf("access VLAN %d is outside 1 to %d", v, netlife.MaxVLAN)
	}
	return uint16(v), nil // #nosec G115 -- at most netlife.MaxVLAN, checked above
}

// checkSegment checks that every NIC of auth can be realised exactly on
// this host, each on the physical network its authorisation names: one this
// host configures, reported ready, at the authorised MTU and enforcing the
// NIC's anti-spoofing mode now; untagged (the bridge does not filter VLANs)
// for an untagged NIC; for an access VLAN NIC, a VLAN the agent's
// configuration permits on the physical network and its current report
// lists (the bridge filters VLANs with 802.1Q and the net helper allows the
// VLAN). One NIC that cannot be is a refusal of all of them.
func (e *Executor) checkSegment(auth *providerv1.NetworkAuthorization) error {
	for i, n := range auth.GetNics() {
		p, configured := e.physnet(n.GetPhysicalNetwork())
		st := e.currentPhysnet(n.GetPhysicalNetwork())
		if guard.Off(guard.CHNetPhysnetPerNIC) {
			// The mutation: every NIC checked against the first NIC's
			// physical network.
			p, configured = e.physnet(auth.GetNics()[0].GetPhysicalNetwork())
			st = e.currentPhysnet(auth.GetNics()[0].GetPhysicalNetwork())
		}
		vlan, verr := authorizedVLAN(n)
		switch {
		case !configured:
			return fmt.Errorf("%w: authorised NIC %d is on a physical network this host does not have", errRequest, i)
		case verr != nil:
			return fmt.Errorf("%w: authorised NIC %d: %w", errRequest, i, verr)
		case st == nil || !st.GetReady():
			return fmt.Errorf("%w: authorised NIC %d's physical network is not ready", errRequest, i)
		case vlan == 0 && !st.GetUntagged():
			return fmt.Errorf("%w: authorised NIC %d's physical network's bridge filters VLANs; the untagged segment is not realised",
				errRequest, i)
		case vlan != 0 && !p.permitsVLAN(vlan) && !guard.Off(guard.CHNetVLANConfigured):
			return fmt.Errorf("%w: authorised NIC %d's access VLAN is not one this host's configuration permits on its physical network",
				errRequest, i)
		case vlan != 0 && (st.GetUntagged() || !hostidentity.PhysnetAllowsVLAN(st, uint32(vlan))) && !guard.Off(guard.CHNetVLANReported):
			return fmt.Errorf("%w: authorised NIC %d's access VLAN is not reported on its physical network now (its bridge does not "+
				"filter VLANs, or the net helper does not allow the VLAN)", errRequest, i)
		case st.GetMtu() != n.GetMtu():
			return fmt.Errorf("%w: authorised NIC %d's MTU is not the physical network's", errRequest, i)
		case !enforces(st, n.GetAntiSpoof()):
			return fmt.Errorf("%w: authorised NIC %d's anti-spoofing mode %s is not enforced on the physical network now",
				errRequest, i, n.GetAntiSpoof())
		}
	}
	return nil
}

// enforces reports whether the physical network st enforces mode m now:
// NONE always; MAC_ONLY with the antispoof-mac capability; STRICT with all
// three (MAC, IPv4, IPv6). The capabilities come from the network report,
// which sets them only while the net helper filters TAPs.
func enforces(st *providerv1.PhysnetState, m providerv1.AntiSpoofMode) bool {
	var need []string
	switch m {
	case providerv1.AntiSpoofMode_ANTI_SPOOF_MODE_NONE:
		return true
	case providerv1.AntiSpoofMode_ANTI_SPOOF_MODE_MAC_ONLY:
		need = []string{netfilter.CapabilityMAC}
	case providerv1.AntiSpoofMode_ANTI_SPOOF_MODE_STRICT:
		need = netfilter.Capabilities
	default:
		return false
	}
	if guard.Off(guard.CHNetAntiSpoofCapability) {
		return true
	}
	for _, c := range need {
		if !slices.Contains(st.GetCapabilities(), c) {
			return false
		}
	}
	return true
}

// FilterProber is a network backend that asks the host's net helper, when
// called, which anti-spoofing capabilities it enforces (the Linux bridge
// backend's ProbeFilterCapabilities): none and no error when it answered
// that it does not filter; an error when it could not be asked, wrapping
// netlife.ErrListOverflow when its list overflowed (more TAPs on the host than
// the helper lists) or netlife.ErrListUnstable when it never held still.
type FilterProber interface {
	ProbeFilterCapabilities(ctx context.Context) ([]string, error)
}

// filterProbeTimeout bounds the net helper's answer to checkFilteringNow.
const filterProbeTimeout = 5 * time.Second

// checkFilteringNow refuses NICs whose anti-spoofing mode (modes, in NIC
// order) the host's net helper does not enforce at this moment. It asks the
// helper now (FilterProber), not the network report's last answer, which
// may be up to a report period old: a helper that stopped filtering since
// is refused here, before anything of the operation is made or started,
// rather than by the TAP's own refusal after the VMM was spawned. A backend
// that cannot be asked, an answer that does not come in time and an answer
// without a capability the mode needs are all "not enforced" (fail
// closed). NICs without a mode ask nothing. Each refusal is logged with
// its cause, one line per cause: the helper does not filter, it could not
// be asked, its TAP list overflowed (more TAPs on the host than the helper
// lists, role.MaxTapList: until that is fixed, every filtered Create,
// power-on and reboot is refused) or it kept changing while it was read.
func (e *Executor) checkFilteringNow(ctx context.Context, modes []providerv1.AntiSpoofMode) error {
	if guard.Off(guard.CHNetFilterAskedNow) {
		return nil
	}
	filtered := false
	for _, m := range modes {
		if m != providerv1.AntiSpoofMode_ANTI_SPOOF_MODE_NONE {
			filtered = true
		}
	}
	if !filtered {
		return nil
	}
	var caps []string
	var perr error
	b := e.network()
	if p, ok := b.(FilterProber); ok {
		pctx, cancel := context.WithTimeout(ctx, filterProbeTimeout)
		caps, perr = p.ProbeFilterCapabilities(pctx)
		cancel()
	} else {
		perr = errors.New("the network backend cannot be asked whether it filters")
	}
	now := &providerv1.PhysnetState{Capabilities: caps}
	for i, m := range modes {
		if enforces(now, m) {
			continue
		}
		switch {
		case errors.Is(perr, netlife.ErrListOverflow):
			e.log.Info("anti-spoofing refused: the net helper's TAP list overflowed (more TAPs on the host than the "+
				"helper lists), so whether it filters is unknown", "nic", i, "mode", m.String())
		case errors.Is(perr, netlife.ErrListUnstable):
			e.log.Info("anti-spoofing refused: the net helper's TAP list kept changing while it was read, "+
				"so whether it filters is unknown", "nic", i, "mode", m.String())
		case perr != nil:
			e.log.Info("anti-spoofing refused: the net helper could not be asked whether it filters", "nic", i,
				"mode", m.String(), "error", perr.Error())
		default:
			e.log.Info("anti-spoofing refused: the net helper does not filter now", "nic", i, "mode", m.String())
		}
		if perr != nil {
			return fmt.Errorf("%w: NIC %d's anti-spoofing mode %s is not known to be enforced by the host's net helper now: %w",
				errRequest, i, m, perr)
		}
		return fmt.Errorf("%w: NIC %d's anti-spoofing mode %s is not enforced by the host's net helper now", errRequest, i, m)
	}
	return nil
}

// authorizedModes is the anti-spoofing mode of every NIC auth names, in
// order.
func authorizedModes(auth *providerv1.NetworkAuthorization) []providerv1.AntiSpoofMode {
	out := make([]providerv1.AntiSpoofMode, 0, len(auth.GetNics()))
	for _, n := range auth.GetNics() {
		out = append(out, n.GetAntiSpoof())
	}
	return out
}

// recordedModes is the authorised anti-spoofing mode of every NIC of nics
// (NONE for a NIC realised without an authorisation), in order.
func recordedModes(nics []nicRecord) []providerv1.AntiSpoofMode {
	out := make([]providerv1.AntiSpoofMode, 0, len(nics))
	for _, n := range nics {
		m := providerv1.AntiSpoofMode_ANTI_SPOOF_MODE_NONE
		if n.Authorized != nil {
			m = providerv1.AntiSpoofMode(n.Authorized.AntiSpoof)
		}
		out = append(out, m)
	}
	return out
}

// admitNetwork is a Create's network admission, run by its prepare-storage
// step before anything is claimed, made or started (no uid claim, VM leaf,
// binding, record, TAP or VMM): the NICs the request asks for must be
// realisable on this host now, exactly as its launch will check them
// (nicIntent: the authorisation, the physical network's reported state and
// its live anti-spoofing capabilities), and the net helper must enforce
// every NIC's mode when asked now (checkFilteringNow). A refusal here is a
// clean failure (not performed, before any once-only step): the manager
// sends a new attempt after its backoff. It runs only for a first run of
// the step, with nothing of the VM on the host (runPrepare); a run that
// finds an earlier run's uid claim leaves the host checks to the launch,
// whose refusal is a dirty one that a Delete cleans up. The launch checks
// both again; the TAP's own refusal (the net helper's) stays the last one.
func (e *Executor) admitNetwork(ctx context.Context, op executor.Operation) error {
	nics, err := e.nicIntent(op, true)
	if err != nil {
		return err
	}
	return e.checkFilteringNow(ctx, recordedModes(nics))
}

// checkAuthorizedNICs checks a Create's networks against its authorisation:
// one authorised NIC per network, in order and by name, and, with host,
// each realisable here (checkSegment: the host's current state).
func (e *Executor) checkAuthorizedNICs(auth *providerv1.NetworkAuthorization, nets []networkJSON, host bool) error {
	if len(auth.GetNics()) != len(nets) {
		return fmt.Errorf("%w: the network authorisation names %d NICs, the request %d", errRequest, len(auth.GetNics()), len(nets))
	}
	for i, n := range auth.GetNics() {
		if n.GetName() != nets[i].Name {
			return fmt.Errorf("%w: network %d is not the authorised NIC %d", errRequest, i, i)
		}
	}
	if err := checkStaticIPs(auth, nets); err != nil {
		return err
	}
	if !host {
		return nil
	}
	return e.checkSegment(auth)
}

// nicAuthorization is the part of a NIC's network authorisation the VM
// record keeps: what a power-on or reboot resumed without its request is
// checked against.
type nicAuthorization struct {
	// PhysicalNetwork is the authorised physical network.
	PhysicalNetwork string `json:"physicalNetwork"`
	// AccessVLAN is the authorised access VLAN (0: untagged).
	AccessVLAN uint32 `json:"accessVLAN,omitempty"`
	// MTU and GuestMTU are the authorised MTUs.
	MTU      uint32 `json:"mtu"`
	GuestMTU uint32 `json:"guestMTU"`
	// AntiSpoof is the authorised anti-spoofing mode (wire enum number).
	AntiSpoof int32 `json:"antiSpoof"`
	// MAC is the claimed MAC the NIC was created with, in canonical text
	// (empty: the NIC uses the agent's derived MAC; a record written before
	// claims has none).
	MAC string `json:"mac,omitempty"`
	// Addresses are the claimed addresses, in canonical text and sorted
	// (empty: none; a record written before claims has none).
	Addresses []authorizedAddress `json:"addresses,omitempty"`
}

// authorizedAddress is one claimed address of a NIC in the VM record.
type authorizedAddress struct {
	// IP is the address in canonical text.
	IP string `json:"ip"`
	// Prefix is the prefix length.
	Prefix uint32 `json:"prefix"`
}

// recordedAddresses is addrs in canonical text, sorted. An address that does
// not parse (admission has refused it) is dropped.
func recordedAddresses(addrs []*providerv1.AuthorizedAddress) []authorizedAddress {
	var out []authorizedAddress
	for _, a := range addrs {
		ip, ok := netip.AddrFromSlice(a.GetIp())
		if !ok {
			continue
		}
		out = append(out, authorizedAddress{IP: ip.Unmap().String(), Prefix: a.GetPrefixLen()})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].IP != out[j].IP {
			return out[i].IP < out[j].IP
		}
		return out[i].Prefix < out[j].Prefix
	})
	return out
}

// canonicalMAC is mac in canonical text, or "" when it is not six bytes.
func canonicalMAC(mac []byte) string {
	if len(mac) != 6 {
		return ""
	}
	return net.HardwareAddr(mac).String()
}

// recordedAuthorization is the record of the authorisation of one NIC.
func recordedAuthorization(n *providerv1.NICAuthorization) *nicAuthorization {
	return &nicAuthorization{PhysicalNetwork: n.GetPhysicalNetwork(), AccessVLAN: n.GetAccessVlan(), MTU: n.GetMtu(),
		GuestMTU: n.GetGuestMtu(), AntiSpoof: int32(n.GetAntiSpoof()), MAC: canonicalMAC(n.GetMac()),
		Addresses: recordedAddresses(n.GetAddresses())}
}

// wire is the recorded authorisation as the wire NIC authorisation of NIC
// name.
func (a *nicAuthorization) wire(name string) *providerv1.NICAuthorization {
	w := &providerv1.NICAuthorization{Name: name, PhysicalNetwork: a.PhysicalNetwork, AccessVlan: a.AccessVLAN, Mtu: a.MTU,
		GuestMtu: a.GuestMTU, AntiSpoof: providerv1.AntiSpoofMode(a.AntiSpoof)}
	if mac, err := net.ParseMAC(a.MAC); err == nil {
		w.Mac = mac
	}
	for _, ad := range a.Addresses {
		if ip, err := netip.ParseAddr(ad.IP); err == nil {
			w.Addresses = append(w.Addresses, &providerv1.AuthorizedAddress{Ip: ip.AsSlice(), PrefixLen: ad.Prefix})
		}
	}
	return w
}

// checkClaims checks the claims of a power-on's or reboot's authorisation a
// of NIC i against the NIC n of the VM record. The MAC must be the one the
// NIC has (a claimed MAC cannot change under a running VM's NIC, and a NIC
// created without one keeps its derived MAC); the anti-spoofing mode must be
// the recorded one (its TAP is filtered in it). The addresses may differ
// from the recorded ones only for a power-on (replace true: the VM does not
// run, so its NIC forwards nothing and the new set replaces the recorded one
// before it is activated); a reboot's must equal them (a running NIC's
// allow-set is never narrowed or widened in place). A NIC created without
// an authorisation records what it is first started under.
func checkClaims(i int, n nicRecord, a *providerv1.NICAuthorization, replace bool) (changed bool, err error) {
	if len(a.GetMac()) != 0 && !strings.EqualFold(canonicalMAC(a.GetMac()), n.MAC) {
		return false, fmt.Errorf("%w: %w: NIC %d is authorised with another MAC than the one it was created with",
			executor.ErrNotPerformed, errRequest, i)
	}
	if n.Authorized == nil {
		return false, nil
	}
	if int32(a.GetAntiSpoof()) != n.Authorized.AntiSpoof {
		return false, fmt.Errorf("%w: %w: NIC %d is authorised with another anti-spoofing mode than the one it was realised with",
			executor.ErrNotPerformed, errRequest, i)
	}
	if !slices.Equal(recordedAddresses(a.GetAddresses()), n.Authorized.Addresses) {
		if !replace {
			return false, fmt.Errorf("%w: %w: NIC %d is authorised with other addresses than the ones it runs with",
				executor.ErrNotPerformed, errRequest, i)
		}
		return true, nil
	}
	return false, nil
}

// checkPowerAuthorization checks the authorisation a power-on or reboot
// carries (none: nothing to check) against the NICs the VM was created
// with and this host, and records it on a NIC that has none yet. A step run
// without its request (resumed after an agent restart, the request being
// held in memory only) is checked against the authorisation recorded on the
// VM's NICs (checkRecordedAuthorization): it never skips the check.
func (e *Executor) checkPowerAuthorization(ctx context.Context, op executor.Operation) error {
	if op.Kind != providerv1.OperationKind_OPERATION_KIND_POWER_ON && op.Kind != providerv1.OperationKind_OPERATION_KIND_REBOOT {
		return nil
	}
	if len(op.Payload) == 0 {
		return e.checkRecordedAuthorization(ctx, op)
	}
	var req providerv1.PowerRequest
	if err := proto.Unmarshal(op.Payload, &req); err != nil {
		return fmt.Errorf("%w: %w: does not decode", executor.ErrNotPerformed, errRequest)
	}
	auth := req.GetNetworkAuthorization()
	rec, err := e.record(op)
	if err != nil {
		return err
	}
	if auth == nil {
		if len(rec.NICs) != 0 && e.requiresNetworkAuth() && !guard.Off(guard.CHNetRequireAuthPower) {
			return fmt.Errorf("%w: %w: the VM has %d NICs and the request carries no network authorisation, which this host requires",
				executor.ErrNotPerformed, errRequest, len(rec.NICs))
		}
		// A VM whose NICs were realised under an authorisation is never
		// started without one.
		for i, n := range rec.NICs {
			if n.Authorized != nil {
				return fmt.Errorf("%w: %w: NIC %d was realised under a network authorisation and the request carries none",
					executor.ErrNotPerformed, errRequest, i)
			}
		}
		return nil
	}
	if len(rec.NICs) != len(auth.GetNics()) {
		return fmt.Errorf("%w: %w: the network authorisation names %d NICs, the VM has %d", executor.ErrNotPerformed, errRequest,
			len(auth.GetNics()), len(rec.NICs))
	}
	recordNew := false
	replace := op.Kind == providerv1.OperationKind_OPERATION_KIND_POWER_ON && !e.mayRun(ctx, op.VMUID)
	for i, n := range rec.NICs {
		if n.Physnet != auth.GetNics()[i].GetPhysicalNetwork() {
			return fmt.Errorf("%w: %w: NIC %d is on another physical network than authorised", executor.ErrNotPerformed, errRequest, i)
		}
		if err := checkVLANKept(i, n, auth.GetNics()[i]); err != nil {
			return err
		}
		changed, err := checkClaims(i, n, auth.GetNics()[i], replace)
		if err != nil {
			return err
		}
		if n.Authorized == nil || changed {
			recordNew = true
		}
	}
	if err := e.checkSegment(auth); err != nil {
		return fmt.Errorf("%w: %w", executor.ErrNotPerformed, err)
	}
	if err := e.checkFilteringNow(ctx, authorizedModes(auth)); err != nil {
		return fmt.Errorf("%w: %w", executor.ErrNotPerformed, err)
	}
	if !recordNew {
		return nil
	}
	// A VM created without an authorisation (before its catalogue) keeps
	// the first one it is started under, so a later resumed start is
	// checked too; a power-on's new addresses replace the recorded ones
	// (the VM does not run: nothing forwards under the old set).
	for i := range rec.NICs {
		rec.NICs[i].Authorized = recordedAuthorization(auth.GetNics()[i])
	}
	if err := e.rec.write(op.VMUID, rec); err != nil {
		return fmt.Errorf("%w: record the NICs' network authorisation: %w", executor.ErrNotPerformed, err)
	}
	return nil
}

// checkVLANKept checks the access VLAN of a power-on's or reboot's
// authorisation a of NIC i against the VLAN the NIC n was realised with
// (its recorded segment, and its recorded authorisation's): a NIC is never
// moved to another VLAN, nor from a VLAN to the untagged segment or back,
// whether its VM runs or not. A catalogue entry whose VLAN changed under a
// placed VM is the manager's EntryChanged; an authorisation that still names
// another VLAN is refused here, not performed.
func checkVLANKept(i int, n nicRecord, a *providerv1.NICAuthorization) error {
	if guard.Off(guard.CHNetVLANNeverMoved) {
		return nil
	}
	if a.GetAccessVlan() != uint32(n.Segment.AccessVLAN) || (n.Authorized != nil && a.GetAccessVlan() != n.Authorized.AccessVLAN) {
		return fmt.Errorf("%w: %w: NIC %d is authorised on another access VLAN than the one it was realised with",
			executor.ErrNotPerformed, errRequest, i)
	}
	return nil
}

// mayRun reports whether vm may be running: true unless its VMM answers
// that it does not run.
func (e *Executor) mayRun(ctx context.Context, vm string) bool {
	v, err := e.vmmOnly()
	if err != nil {
		return true
	}
	st, err := e.read(ctx, v, vm)
	return err != nil || st.running()
}

// checkRecordedAuthorization checks a power-on or reboot step run without
// its request against the VM's NICs: a NIC with a recorded authorisation
// must still be realisable exactly on this host (its physical network ready
// and at the recorded MTU; untagged for an untagged NIC, or filtering VLANs
// with the NIC's recorded access VLAN permitted and listed, on the VLAN its
// authorisation names); a NIC realised without one (a VM
// created before authorisations, whose first authorised start was not
// recorded before the agent restarted) is checked against the host's
// current physical network: it must be the NIC's, reported ready, and
// untagged (VLAN-filtering for a NIC recorded on an access VLAN of the
// host's configuration). Anything else is not performed.
func (e *Executor) checkRecordedAuthorization(ctx context.Context, op executor.Operation) error {
	rec, err := e.record(op)
	if err != nil {
		return err
	}
	if err := e.checkRecordedNICsAuthorized(&rec); err != nil {
		return err
	}
	auth := &providerv1.NetworkAuthorization{Version: 1}
	for i, n := range rec.NICs {
		if n.Authorized == nil {
			_, configured := e.physnetSegment(n.Physnet)
			st := e.currentPhysnet(n.Physnet)
			switch {
			case !configured || st == nil || !st.GetReady():
				return fmt.Errorf("%w: %w: NIC %d's physical network is not this host's, or not reported ready (checked without "+
					"the request: it was not kept)", executor.ErrNotPerformed, errRequest, i)
			case n.Segment.AccessVLAN == 0 && !st.GetUntagged():
				// A NIC on an access VLAN (realised without an
				// authorisation, from the host's own configuration) is on
				// a bridge that filters VLANs; every other is untagged.
				return fmt.Errorf("%w: %w: NIC %d's physical network filters VLANs (checked without the request: it was not kept)",
					executor.ErrNotPerformed, errRequest, i)
			case n.Segment.AccessVLAN != 0 && st.GetUntagged():
				return fmt.Errorf("%w: %w: NIC %d's access VLAN is not on a bridge that filters VLANs (checked without the request: "+
					"it was not kept)", executor.ErrNotPerformed, errRequest, i)
			}
			continue
		}
		if n.Physnet != n.Authorized.PhysicalNetwork {
			return fmt.Errorf("%w: %w: NIC %d is on another physical network than authorised", executor.ErrNotPerformed, errRequest, i)
		}
		if err := checkVLANKept(i, n, n.Authorized.wire(n.Name)); err != nil {
			return fmt.Errorf("%w (checked against the NIC's recorded authorisation: the request was not kept)", err)
		}
		// A stopped VM's Strict NIC is never activated from its recorded
		// addresses: while it was stopped the manager may have released
		// an address the record still names (its NIC was not active), and
		// another VM may hold it now. Only a power-on that carries its
		// authorisation starts it.
		if op.Kind == providerv1.OperationKind_OPERATION_KIND_POWER_ON && !guard.Off(guard.CHNetResumedPowerOnStrict) &&
			providerv1.AntiSpoofMode(n.Authorized.AntiSpoof) == providerv1.AntiSpoofMode_ANTI_SPOOF_MODE_STRICT {
			return fmt.Errorf("%w: %w: NIC %d is Strict and the power-on's authorisation was not kept: its recorded addresses "+
				"may have been released since", executor.ErrNotPerformed, errRequest, i)
		}
		auth.Nics = append(auth.Nics, n.Authorized.wire(n.Name))
	}
	if len(auth.GetNics()) == 0 {
		return nil
	}
	if err := e.checkSegment(auth); err != nil {
		return fmt.Errorf("%w: %w (checked against the NICs' recorded authorisation: the request was not kept)", executor.ErrNotPerformed, err)
	}
	if err := e.checkFilteringNow(ctx, authorizedModes(auth)); err != nil {
		return fmt.Errorf("%w: %w (checked against the NICs' recorded authorisation: the request was not kept)", executor.ErrNotPerformed, err)
	}
	return nil
}
