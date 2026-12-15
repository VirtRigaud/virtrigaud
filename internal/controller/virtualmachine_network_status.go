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

package controller

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	"github.com/projectbeskar/virtrigaud/internal/netcatalog"
	"github.com/projectbeskar/virtrigaud/internal/netclaim"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// The observed state of the NICs of a created VM of a cloudhypervisor
// Provider whose NICs are on catalogue entries (status.networks, development
// builds). The VirtualMachine reconciler is its only writer. Its sources are
// authoritative only:
//   - MAC: the VM's own MAC claim for the NIC (the claim store, read
//     uncached), or, without the claim store, the MAC the host signed it
//     configured;
//   - MTU: the guest MTU the NIC was authorised with, once the VM exists;
//   - AntiSpoof and Enforcement: the NIC's enforcement the host read back
//     from its filter, from a fresh signed answer the manager verified
//     (VMAnswer.network, for the VM's current binding); when none can be had
//     the last verified value is shown Stale (or the NIC Unknown), never
//     carried as current and never inferred from the entry's definition;
//   - Addresses: the VM's own address claims for the NIC's binding; an
//     address another VM holds is shown Conflict with no name.
// The host is asked again at most every networkStatusRefreshInterval per VM
// (sooner when its spec or binding changes), and the status is written only
// when it changes.
//
// Every reconcile of a VM with observed NIC state ends with
// expireNetworkStatus, whatever path it took (a hold, an unreachable
// Provider, an attempt in flight, a re-create): once this manager has seen
// no fresh verified answer for the VM's current binding for longer than the
// refresh interval, what was observed is shown Stale; for a VM with no
// hypervisor VM (status.id empty, as for a re-create) or another binding,
// Unknown. An address is then never shown Authorized.

// networkStatusRefreshInterval is how often, at most, the NIC state of one
// VM is refreshed from its host, and how long a verified answer counts as
// fresh.
const networkStatusRefreshInterval = 2 * time.Minute

// networkStatusPacerPrune is the number of VMs the pacer remembers before it
// forgets those not refreshed for a while.
const networkStatusPacerPrune = 4096

// eventReasonNICEnforcementDegraded is the Warning event of a NIC whose host
// enforces less than its catalogue entry asks.
const eventReasonNICEnforcementDegraded = "NICEnforcementDegraded"

// networkStatusPacer remembers, per VM, when its NIC state was last
// refreshed and for what (networkStatusKey), and, separately, when a fresh
// verified answer was last had and for which binding.
type networkStatusPacer struct {
	mu sync.Mutex
	// interval replaces networkStatusRefreshInterval when non-zero; a
	// negative interval refreshes on every reconcile (tests).
	interval time.Duration
	// staleAfter replaces the freshness of a verified answer (the refresh
	// interval, networkStatusRefreshInterval when that is not positive)
	// when positive (tests).
	staleAfter time.Duration
	last       map[types.UID]networkStatusMark
	fresh      map[types.UID]networkStatusMark
}

// networkStatusMark is one VM's last refresh (key: networkStatusKey) or
// last fresh answer (key: networkBindingKey).
type networkStatusMark struct {
	at  time.Time
	key string
}

func (p *networkStatusPacer) every() time.Duration {
	if p.interval != 0 {
		return p.interval
	}
	return networkStatusRefreshInterval
}

// freshFor is how long a verified answer counts as fresh.
func (p *networkStatusPacer) freshFor() time.Duration {
	switch {
	case p.staleAfter > 0:
		return p.staleAfter
	case p.interval > 0:
		return p.interval
	}
	return networkStatusRefreshInterval
}

// setTiming replaces the refresh interval and the freshness (tests).
func (p *networkStatusPacer) setTiming(interval, staleAfter time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.interval, p.staleAfter = interval, staleAfter
}

// noteFresh records that a fresh verified answer for binding was had at now
// and that the VM's stored status.networks shows it (the caller wrote it, or
// it was already so).
func (p *networkStatusPacer) noteFresh(uid types.UID, binding string, now time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.fresh == nil {
		p.fresh = map[types.UID]networkStatusMark{}
	}
	p.pruneLocked(now)
	p.fresh[uid] = networkStatusMark{at: now, key: binding}
}

// freshness reports whether the VM uid had a fresh verified answer for
// binding within freshFor of now (fresh), and whether its last one was for
// another binding (otherBinding). left is how long the answer stays fresh
// (zero unless fresh).
func (p *networkStatusPacer) freshness(uid types.UID, binding string, now time.Time) (fresh, otherBinding bool, left time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	m, ok := p.fresh[uid]
	if !ok {
		return false, false, 0
	}
	if m.key != binding {
		return false, true, 0
	}
	age := now.Sub(m.at)
	if age > p.freshFor() {
		return false, false, 0
	}
	return true, false, p.freshFor() - age
}

// pruneLocked forgets, once either map holds networkStatusPacerPrune VMs,
// every refresh and fresh answer older than twice the longer of the refresh
// interval and the freshness (p.mu held). Each map is pruned on its own: a
// VM may have a fresh answer and no refresh mark (forget) or the reverse.
func (p *networkStatusPacer) pruneLocked(now time.Time) {
	if len(p.last) < networkStatusPacerPrune && len(p.fresh) < networkStatusPacerPrune {
		return
	}
	keep := 2 * max(p.every(), p.freshFor())
	for k, m := range p.last {
		if now.Sub(m.at) >= keep {
			delete(p.last, k)
		}
	}
	for k, m := range p.fresh {
		if now.Sub(m.at) >= keep {
			delete(p.fresh, k)
		}
	}
}

// networkBindingKey is the binding a VM's NIC state is observed for.
func networkBindingKey(vm *infravirtrigaudiov1beta1.VirtualMachine) string {
	return boundHost(vm) + "/" + claimBindingID(vm)
}

// due reports whether the VM uid, whose state is now key, is to be
// refreshed at now.
func (p *networkStatusPacer) due(uid types.UID, key string, now time.Time) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	m, ok := p.last[uid]
	return !ok || m.key != key || p.every() < 0 || now.Sub(m.at) >= p.every()
}

// done records that the VM uid was refreshed for key at now.
func (p *networkStatusPacer) done(uid types.UID, key string, now time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.last == nil {
		p.last = map[types.UID]networkStatusMark{}
	}
	p.pruneLocked(now)
	p.last[uid] = networkStatusMark{at: now, key: key}
}

// forget makes the VM uid due at its next reconcile and drops its fresh
// answer: what its stored status shows is no longer known to be confirmed.
func (p *networkStatusPacer) forget(uid types.UID) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.last, uid)
	delete(p.fresh, uid)
}

// networkStatusKey is what a refresh of vm's NIC state is for: its spec
// generation and its binding. A change of either refreshes at once.
func networkStatusKey(vm *infravirtrigaudiov1beta1.VirtualMachine) string {
	return strconv.FormatInt(vm.Generation, 10) + "/" + boundHost(vm) + "/" + claimBindingID(vm)
}

// observeNetworkStatus refreshes vm's status.networks (see above) and writes
// it when it changed. It runs for a created VM of a cloudhypervisor
// Provider with recorded catalogue NICs, not being deleted, with no attempt
// in flight (reconcileIdentityGate). Failures are logged and leave the
// status as it is; a NIC whose host enforces less than its entry asks is
// marked by a Warning event when it becomes so.
func (r *VirtualMachineReconciler) observeNetworkStatus(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine,
	ia identityAttempt, networks []*infravirtrigaudiov1beta1.VMNetworkAttachment) {
	if !netcatalog.ActsOnCatalogue || len(vm.Status.Networks) == 0 || vm.Status.ID == "" || !vm.DeletionTimestamp.IsZero() ||
		boundHost(vm) == "" || providerType(ia.providerCR) != infravirtrigaudiov1beta1.ProviderTypeCloudHypervisor {
		return
	}
	logger := log.FromContext(ctx)
	key, now := networkStatusKey(vm), r.now()
	if !r.networkStatus.due(vm.UID, key, now) {
		return
	}
	g, err := r.resolveNetworkGate(ctx, vm, ia.providerCR, networks)
	if err != nil {
		logger.Info("The VM's network status is not refreshed: its networks could not be resolved", "error", err.Error())
		return
	}
	var o nicObservation
	if g.applies && g.decision.Catalogue && g.decision.Authorized() {
		o.resolved = g.decision.NICs
	}
	if binding := claimBindingID(vm); binding != "" {
		// A display-only read: nothing is acted on, so the host's store
		// position is not persisted for it (it is verified all the same).
		o.state = r.placementNetworkState(ctx, vm, ia, boundHost(vm), binding, false)
	}
	if r.NetworkClaims != nil {
		view, err := r.nicClaims(ctx, vm, o.resolved)
		if err != nil {
			logger.Info("The VM's address claims could not be read; their status is kept", "error", err.Error())
		} else {
			o.claims = view
		}
	}
	next := observedNetworks(vm.Spec.Networks, vm.Status.Networks, o)
	r.networkStatus.done(vm.UID, key, now)
	r.commitObservedNetworks(ctx, vm, next, o.state != nil, now)
}

// commitObservedNetworks writes next as vm's status.networks when it
// changed. A fresh verified answer (fresh) is noted only once the stored
// status shows it: after a successful write, or when nothing changed. A
// failed write forgets the VM (due at once, no fresh answer), so the stored
// status, which the answer did not reach, is expired as usual.
func (r *VirtualMachineReconciler) commitObservedNetworks(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine,
	next []infravirtrigaudiov1beta1.VMNetworkInterfaceStatus, fresh bool, now time.Time) {
	if fresh && mutationOff(guardNICFreshAfterWrite) {
		// The mutation: noted before the write, and kept when it fails.
		r.networkStatus.noteFresh(vm.UID, networkBindingKey(vm), now)
		fresh = false
		defer r.networkStatus.noteFresh(vm.UID, networkBindingKey(vm), now)
	}
	if equality.Semantic.DeepEqual(vm.Status.Networks, next) {
		if fresh {
			r.networkStatus.noteFresh(vm.UID, networkBindingKey(vm), now)
		}
		return
	}
	degraded := newlyDegraded(vm.Status.Networks, next)
	vm.Status.Networks = next
	if err := r.writeStatus(ctx, vm); err != nil {
		log.FromContext(ctx).Info("The VM's network status was not written", "error", err.Error())
		r.networkStatus.forget(vm.UID)
		return
	}
	if fresh {
		r.networkStatus.noteFresh(vm.UID, networkBindingKey(vm), now)
	}
	for _, name := range degraded {
		r.recordEvent(vm, corev1.EventTypeWarning, eventReasonNICEnforcementDegraded, fmt.Sprintf(
			"the host of NIC %s reports, in a verified answer, weaker anti-spoofing than its catalogue entry asks, "+
				"or the NIC on another VLAN than its entry's: "+
				"treat the NIC as unprotected", name))
	}
}

// nicObservation is what observedNetworks derives a VM's NIC state from.
type nicObservation struct {
	// resolved are the VM's NICs as its catalogue authorises them now, in
	// spec order; nil when they do not resolve (the NetworkAuthorized
	// condition says why).
	resolved []netcatalog.ResolvedNIC
	// state is the NICs' state from a fresh, verified signed answer of the
	// VM's host for its current binding; nil when none was had.
	state *providerv1.VMNetworkState
	// claims are the VM's address claims; nil when they are not known (no
	// claim store, or it could not be read): MAC and addresses are kept.
	claims *nicClaimView
}

// nicClaimView is the claim state of a VM's NICs, by NIC name.
type nicClaimView struct {
	// macs is the MAC each NIC holds a claim on.
	macs map[string]string
	// ips is the phase of each address claim each NIC holds.
	ips map[string]map[netip.Addr]string
	// conflicts are the configured addresses of each NIC whose claim another
	// VM holds.
	conflicts map[string]map[netip.Addr]bool
}

// nicClaims reads vm's claims for its current binding (uncached), and, for
// each configured address of a resolved NIC that vm does not hold, whether
// another VM holds it (its claim exists for another owner).
func (r *VirtualMachineReconciler) nicClaims(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine,
	resolved []netcatalog.ResolvedNIC) (*nicClaimView, error) {
	owned, err := r.ownedClaims(ctx, vm)
	if err != nil {
		return nil, fmt.Errorf("list the VM's address claims: %w", err)
	}
	v := &nicClaimView{macs: map[string]string{}, ips: map[string]map[netip.Addr]string{},
		conflicts: map[string]map[netip.Addr]bool{}}
	binding := infravirtrigaudiov1beta1.NetworkClaimBinding{Host: boundHost(vm), ID: claimBindingID(vm)}
	for i := range owned {
		c := &owned[i]
		if _, err := netclaim.Check(c); err != nil || !c.DeletionTimestamp.IsZero() || c.Spec.Owner.Binding != binding ||
			c.Spec.Owner.Namespace != vm.Namespace || c.Spec.Owner.Name != vm.Name {
			continue
		}
		nic := c.Spec.Owner.Interface
		phase := c.Status.Phase
		if phase == "" {
			phase = infravirtrigaudiov1beta1.NetworkClaimPhaseReserved
		}
		if c.Spec.Type == infravirtrigaudiov1beta1.NetworkClaimTypeMAC {
			if phase == infravirtrigaudiov1beta1.NetworkClaimPhaseInUse || v.macs[nic] == "" {
				v.macs[nic] = c.Spec.Address
			}
			continue
		}
		a, err := netip.ParseAddr(c.Spec.Address)
		if err != nil {
			continue
		}
		if v.ips[nic] == nil {
			v.ips[nic] = map[netip.Addr]string{}
		}
		v.ips[nic][a.Unmap()] = phase
	}
	for _, n := range resolved {
		vlan := int32(0)
		if n.Identity.Mode == infravirtrigaudiov1beta1.NetworkSegmentationAccess {
			vlan = n.Identity.VLANID
		}
		for _, a := range n.Addresses {
			if _, ok := v.ips[n.Name][a.Addr]; ok {
				continue
			}
			k, err := netclaim.IPKey(n.Identity.PhysicalNetwork, vlan, a.Addr.String())
			if err != nil {
				continue
			}
			c, err := r.NetworkClaims.Get(ctx, netclaim.Name(k))
			switch {
			case apierrors.IsNotFound(err):
				continue
			case err != nil:
				return nil, fmt.Errorf("read an address claim of NIC %s: %w", n.Name, err)
			}
			if got, err := netclaim.Check(c); err != nil || got != k || c.Spec.Owner.UID == string(vm.UID) {
				continue
			}
			if v.conflicts[n.Name] == nil {
				v.conflicts[n.Name] = map[netip.Addr]bool{}
			}
			v.conflicts[n.Name][a.Addr] = true
		}
	}
	return v, nil
}

// observedNetworks is prev (status.networks, the NICs as recorded, in spec
// order) with each NIC's observed fields derived from o. The recorded
// fields (name, catalogue entry, entry identity) are never changed here.
func observedNetworks(spec []infravirtrigaudiov1beta1.VMNetworkRef, prev []infravirtrigaudiov1beta1.VMNetworkInterfaceStatus,
	o nicObservation) []infravirtrigaudiov1beta1.VMNetworkInterfaceStatus {
	out := make([]infravirtrigaudiov1beta1.VMNetworkInterfaceStatus, len(prev))
	for i := range prev {
		n := prev[i].DeepCopy()
		var res *netcatalog.ResolvedNIC
		if i < len(o.resolved) && o.resolved[i].Name == n.Name {
			res = &o.resolved[i]
		}
		var ns *providerv1.NICState
		if o.state != nil {
			for _, s := range o.state.GetNics() {
				if s.GetName() == netcatalog.DerivedNICName(i) {
					ns = s
				}
			}
		}
		if res != nil && n.MTU == 0 {
			n.MTU = res.GuestMTU
		}
		observeMAC(n, ns, o.claims)
		observeEnforcement(n, res, ns, o.state != nil)
		if offSegment(res, ns) {
			// The host signs the NIC active on another access VLAN than
			// its entry's (or not exactly an access port of it): whatever
			// its filter enforces, the NIC is not where its entry puts it.
			// It is treated as unprotected, and none of its addresses is
			// shown Authorized.
			n.Enforcement = infravirtrigaudiov1beta1.NICEnforcementDegraded
			ns = nil
		}
		if o.claims != nil {
			var ref *infravirtrigaudiov1beta1.VMNetworkRef
			if i < len(spec) && spec[i].Name == n.Name {
				ref = &spec[i]
			}
			n.Addresses = observedAddresses(n.Name, ref, ns, o.claims)
		} else {
			// The claims are not known: an address stays Authorized only
			// while a fresh verified answer shows it enforced.
			for j := range n.Addresses {
				a := &n.Addresses[j]
				if a.State != infravirtrigaudiov1beta1.NICAddressAuthorized {
					continue
				}
				if addr, err := netip.ParseAddr(a.Address); err != nil || !strictAllows(ns, addr) {
					a.State = infravirtrigaudiov1beta1.NICAddressClaimed
				}
			}
		}
		out[i] = *n
	}
	return out
}

// observeMAC sets n's MAC from its MAC claim, or, without one, from the
// MAC its host signed (ns); otherwise it is kept.
func observeMAC(n *infravirtrigaudiov1beta1.VMNetworkInterfaceStatus, ns *providerv1.NICState, claims *nicClaimView) {
	if claims != nil && claims.macs[n.Name] != "" {
		n.MAC = claims.macs[n.Name]
		return
	}
	if ns != nil && len(ns.GetMac()) == 6 {
		n.MAC = net.HardwareAddr(ns.GetMac()).String()
	}
}

// observeEnforcement sets n's AntiSpoof and Enforcement from ns, the NIC's
// state in a fresh verified answer (fresh: an answer was had; ns nil then
// means the host has no such NIC of the placement). Without a fresh answer
// a value seen before is Stale, none Unknown.
func observeEnforcement(n *infravirtrigaudiov1beta1.VMNetworkInterfaceStatus, res *netcatalog.ResolvedNIC,
	ns *providerv1.NICState, fresh bool) {
	switch {
	case !fresh && n.AntiSpoof != "":
		n.Enforcement = infravirtrigaudiov1beta1.NICEnforcementStale
	case !fresh:
		n.Enforcement = infravirtrigaudiov1beta1.NICEnforcementUnknown
	case ns == nil:
		n.AntiSpoof, n.Enforcement = "", infravirtrigaudiov1beta1.NICEnforcementInactive
	default:
		n.AntiSpoof = enforcedMode(ns.GetEnforced())
		switch {
		case n.AntiSpoof == "":
			n.Enforcement = infravirtrigaudiov1beta1.NICEnforcementUnknown
		case !ns.GetActive():
			n.Enforcement = infravirtrigaudiov1beta1.NICEnforcementInactive
		case res == nil:
			// The entry does not resolve now (EntryChanged, GrantRevoked,
			// EntryInvalid, ...): what the host enforces cannot be compared
			// with what the entry asks, so it is never Current.
			n.Enforcement = infravirtrigaudiov1beta1.NICEnforcementUnknown
		case antiSpoofRank(n.AntiSpoof) < antiSpoofRank(res.Identity.AntiSpoof):
			n.Enforcement = infravirtrigaudiov1beta1.NICEnforcementDegraded
		default:
			n.Enforcement = infravirtrigaudiov1beta1.NICEnforcementCurrent
		}
	}
}

// offSegment reports whether ns (a NIC's state in a fresh verified answer)
// shows the NIC active on another access VLAN than its resolved entry res
// puts it on: an Access entry's VLAN must be the one the host read the
// NIC's endpoint back on; an Untagged entry's NIC reports none. Without an
// entry that resolves, or a state, there is nothing to compare.
func offSegment(res *netcatalog.ResolvedNIC, ns *providerv1.NICState) bool {
	if res == nil || ns == nil || !ns.GetActive() || mutationOff(guardNICSegmentVerified) {
		return false
	}
	want := uint32(0)
	if res.Identity.Mode == infravirtrigaudiov1beta1.NetworkSegmentationAccess && res.Identity.VLANID > 0 {
		want = uint32(res.Identity.VLANID)
	}
	return ns.GetAccessVlan() != want
}

// enforcedMode is the status name of a verified enforcement ("" for any
// other value; the verifier refuses those).
func enforcedMode(e providerv1.EnforcedAntiSpoof) string {
	switch e {
	case providerv1.EnforcedAntiSpoof_ENFORCED_ANTI_SPOOF_NONE:
		return infravirtrigaudiov1beta1.NetworkAntiSpoofNone
	case providerv1.EnforcedAntiSpoof_ENFORCED_ANTI_SPOOF_MAC_ONLY:
		return infravirtrigaudiov1beta1.NetworkAntiSpoofMACOnly
	case providerv1.EnforcedAntiSpoof_ENFORCED_ANTI_SPOOF_STRICT:
		return infravirtrigaudiov1beta1.NetworkAntiSpoofStrict
	}
	return ""
}

// antiSpoofRank orders the anti-spoofing modes by strength.
func antiSpoofRank(mode string) int {
	switch mode {
	case infravirtrigaudiov1beta1.NetworkAntiSpoofMACOnly:
		return 1
	case infravirtrigaudiov1beta1.NetworkAntiSpoofStrict:
		return 2
	}
	return 0
}

// observedAddresses are NIC name's addresses: each configured address (ref,
// canonical; one that does not parse is never claimed and not shown) with
// its claim's state, and each address the NIC still holds a claim on that is
// no longer configured (Releasing); sorted by address, at most
// maxNICStatusAddresses.
func observedAddresses(name string, ref *infravirtrigaudiov1beta1.VMNetworkRef, ns *providerv1.NICState,
	claims *nicClaimView) []infravirtrigaudiov1beta1.VMNetworkInterfaceAddress {
	var out []infravirtrigaudiov1beta1.VMNetworkInterfaceAddress
	configured := map[netip.Addr]bool{}
	for _, ca := range specAddresses(ref) {
		configured[ca.Addr] = true
		a := infravirtrigaudiov1beta1.VMNetworkInterfaceAddress{Address: ca.Addr.String(), Prefix: ca.Prefix,
			Source: infravirtrigaudiov1beta1.NICAddressSourceConfigured}
		phase, held := claims.ips[name][ca.Addr]
		switch {
		case held && phase == infravirtrigaudiov1beta1.NetworkClaimPhaseReleasing:
			a.State = infravirtrigaudiov1beta1.NICAddressReleasing
		case held && phase == infravirtrigaudiov1beta1.NetworkClaimPhaseInUse && strictAllows(ns, ca.Addr):
			a.State = infravirtrigaudiov1beta1.NICAddressAuthorized
		case held && (phase == infravirtrigaudiov1beta1.NetworkClaimPhaseInUse ||
			phase == infravirtrigaudiov1beta1.NetworkClaimPhaseReserved):
			a.State = infravirtrigaudiov1beta1.NICAddressClaimed
		case claims.conflicts[name][ca.Addr]:
			a.State = infravirtrigaudiov1beta1.NICAddressConflict
		default:
			continue
		}
		out = append(out, a)
	}
	for addr, phase := range claims.ips[name] {
		if configured[addr] || (phase != infravirtrigaudiov1beta1.NetworkClaimPhaseInUse &&
			phase != infravirtrigaudiov1beta1.NetworkClaimPhaseReleasing) {
			continue
		}
		out = append(out, infravirtrigaudiov1beta1.VMNetworkInterfaceAddress{Address: addr.String(),
			Source: infravirtrigaudiov1beta1.NICAddressSourceConfigured, State: infravirtrigaudiov1beta1.NICAddressReleasing})
	}
	sort.Slice(out, func(i, j int) bool {
		return netip.MustParseAddr(out[i].Address).Less(netip.MustParseAddr(out[j].Address))
	})
	if len(out) > maxNICStatusAddresses {
		out = out[:maxNICStatusAddresses]
	}
	return out
}

// maxNICStatusAddresses bounds a NIC's status addresses (the CRD's MaxItems).
const maxNICStatusAddresses = 16

// specAddresses are ref's configured addresses (ipAddress/prefix and
// addresses[]), canonical; one that does not parse is left out.
func specAddresses(ref *infravirtrigaudiov1beta1.VMNetworkRef) []netcatalog.Address {
	if ref == nil {
		return nil
	}
	var out []netcatalog.Address
	add := func(text string, prefix int32) {
		if a, err := netclaim.ParseIP(strings.TrimSpace(text)); err == nil {
			out = append(out, netcatalog.Address{Addr: a, Prefix: prefix})
		}
	}
	if ref.IPAddress != "" {
		add(ref.IPAddress, ref.Prefix)
	}
	for _, a := range ref.Addresses {
		add(a.Address, a.Prefix)
	}
	return out
}

// strictAllows reports whether ns (a fresh verified NIC state) shows the NIC
// active, enforcing Strict, with addr in its allow-set.
func strictAllows(ns *providerv1.NICState, addr netip.Addr) bool {
	if ns == nil || !ns.GetActive() || ns.GetEnforced() != providerv1.EnforcedAntiSpoof_ENFORCED_ANTI_SPOOF_STRICT {
		return false
	}
	for _, raw := range ns.GetAuthorizedIps() {
		if a, ok := hostidentity.AuthorizedIP(raw); ok && a == addr {
			return true
		}
	}
	return false
}

// newlyDegraded names the NICs that are Degraded in next and were not in
// prev.
func newlyDegraded(prev, next []infravirtrigaudiov1beta1.VMNetworkInterfaceStatus) []string {
	was := map[string]bool{}
	for _, n := range prev {
		was[n.Name] = n.Enforcement == infravirtrigaudiov1beta1.NICEnforcementDegraded
	}
	var out []string
	for _, n := range next {
		if n.Enforcement == infravirtrigaudiov1beta1.NICEnforcementDegraded && !was[n.Name] {
			out = append(out, n.Name)
		}
	}
	return out
}

// expireNetworkStatus ends every reconcile of a VM, the deletion path
// included (a VM being deleted can stay blocked a long time, and its NICs
// are never refreshed then): when its status.networks shows observed NIC
// state this manager has not confirmed recently, it is downgraded
// (expiredNetworks) and only status.networks is written, on the latest
// stored VM with its resourceVersion as precondition (a conflict waits for
// the next reconcile). It is unknown for a VM with no hypervisor VM
// (status.id empty in vm as reconciled or as stored) or whose binding
// changed since the last fresh answer; stale when no fresh verified answer
// was had for its binding within the freshness window (none at all since
// this manager started counts as none). A VM that is gone is forgotten.
//
// It returns how long the shown state stays fresh (zero when nothing
// observed is shown fresh): the reconcile is requeued no later than that,
// so the state is expired on time even when nothing else happens.
func (r *VirtualMachineReconciler) expireNetworkStatus(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine) time.Duration {
	if vm == nil || len(vm.Status.Networks) == 0 || (!vm.DeletionTimestamp.IsZero() && mutationOff(guardNICExpiryOnDeletion)) {
		return 0
	}
	stored := &infravirtrigaudiov1beta1.VirtualMachine{}
	err := r.Get(ctx, client.ObjectKeyFromObject(vm), stored)
	if apierrors.IsNotFound(err) || (err == nil && stored.UID != vm.UID) {
		r.networkStatus.forget(vm.UID)
		return 0
	}
	if err != nil || !hasObservedNICState(stored.Status.Networks) {
		return 0
	}
	fresh, otherBinding, left := r.networkStatus.freshness(vm.UID, networkBindingKey(vm), r.now())
	unknown := vm.Status.ID == "" || stored.Status.ID == "" || boundHost(vm) == "" || otherBinding ||
		networkBindingKey(stored) != networkBindingKey(vm)
	if fresh && !unknown {
		return left
	}
	next := expiredNetworks(stored.Status.Networks, unknown)
	if equality.Semantic.DeepEqual(stored.Status.Networks, next) {
		return 0
	}
	stored.Status.Networks = next
	if err := r.Status().Update(ctx, stored); err != nil {
		log.FromContext(ctx).Info("The VM's expired network status was not written; retried at the next reconcile",
			"error", err.Error())
	}
	return 0
}

// networkStatusExpiryMargin is added to the remaining fresh window when a
// reconcile is requeued for expiry, so the requeue lands past the window.
const networkStatusExpiryMargin = time.Second

// capForNetworkExpiry returns res requeued no later than left (plus
// networkStatusExpiryMargin) when left is positive and res would wait
// longer or not requeue at all. It never lengthens a requeue: an immediate
// one (Requeue with no RequeueAfter, which a RequeueAfter would override)
// and a shorter one are returned as they are, and so is an error result
// (it is retried with backoff anyway).
func capForNetworkExpiry(res ctrl.Result, err error, left time.Duration) ctrl.Result {
	//nolint:staticcheck // Requeue is still honoured by controller-runtime; a RequeueAfter would replace it.
	immediate := res.Requeue && res.RequeueAfter == 0
	if err != nil || left <= 0 || (immediate && !mutationOff(guardNICExpiryKeepsImmediate)) {
		return res
	}
	limit := left + networkStatusExpiryMargin
	if res.RequeueAfter > 0 && res.RequeueAfter <= limit {
		return res
	}
	res.RequeueAfter = limit
	return res
}

// hasObservedNICState reports whether nics show an AntiSpoof, an observed
// enforcement that is not Stale or Unknown, or an Authorized address.
func hasObservedNICState(nics []infravirtrigaudiov1beta1.VMNetworkInterfaceStatus) bool {
	for _, n := range nics {
		if n.AntiSpoof != "" {
			return true
		}
		switch n.Enforcement {
		case infravirtrigaudiov1beta1.NICEnforcementCurrent, infravirtrigaudiov1beta1.NICEnforcementDegraded,
			infravirtrigaudiov1beta1.NICEnforcementInactive:
			return true
		}
		for _, a := range n.Addresses {
			if a.State == infravirtrigaudiov1beta1.NICAddressAuthorized {
				return true
			}
		}
	}
	return false
}

// expiredNetworks is prev with what no fresh verified answer confirms any
// more downgraded: with unknown, every observed enforcement is Unknown with
// no AntiSpoof; otherwise a NIC with an AntiSpoof is Stale (the value kept,
// marked not current) and one without is Unknown. No address stays
// Authorized. The recorded fields, the MAC, the MTU and the claim states
// are kept.
func expiredNetworks(prev []infravirtrigaudiov1beta1.VMNetworkInterfaceStatus,
	unknown bool) []infravirtrigaudiov1beta1.VMNetworkInterfaceStatus {
	out := make([]infravirtrigaudiov1beta1.VMNetworkInterfaceStatus, len(prev))
	for i := range prev {
		n := prev[i].DeepCopy()
		switch {
		case unknown && (n.AntiSpoof != "" || n.Enforcement != ""):
			n.AntiSpoof, n.Enforcement = "", infravirtrigaudiov1beta1.NICEnforcementUnknown
		case n.AntiSpoof != "":
			n.Enforcement = infravirtrigaudiov1beta1.NICEnforcementStale
		case n.Enforcement != "":
			n.Enforcement = infravirtrigaudiov1beta1.NICEnforcementUnknown
		}
		for j := range n.Addresses {
			if n.Addresses[j].State == infravirtrigaudiov1beta1.NICAddressAuthorized {
				n.Addresses[j].State = infravirtrigaudiov1beta1.NICAddressClaimed
			}
		}
		out[i] = *n
	}
	return out
}
