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
	"net/netip"
	"reflect"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/types"

	infrav1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/netcatalog"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// statusFixture is one recorded NIC eth0 on a Strict entry, with
// address 192.0.2.10/24 configured.
func statusFixture(mode string) ([]infrav1.VMNetworkRef, []infrav1.VMNetworkInterfaceStatus, []netcatalog.ResolvedNIC) {
	spec := []infrav1.VMNetworkRef{{Name: "eth0", IPAddress: "192.0.2.10", Prefix: 24}}
	prev := []infrav1.VMNetworkInterfaceStatus{{Name: "eth0", CatalogEntry: "prod", EntryIdentity: "v1:abc"}}
	resolved := []netcatalog.ResolvedNIC{{Name: "eth0", Entry: "prod", GuestMTU: 1400,
		Identity: netcatalog.Identity{PhysicalNetwork: "dc", Mode: infrav1.NetworkSegmentationAccess, VLANID: 120,
			MTU: 1500, AntiSpoof: mode},
		Addresses: []netcatalog.Address{{Addr: netip.MustParseAddr("192.0.2.10"), Prefix: 24}}}}
	return spec, prev, resolved
}

func nicState(enforced providerv1.EnforcedAntiSpoof, active bool, ips ...string) *providerv1.VMNetworkState {
	n := &providerv1.NICState{Name: "net0", Mac: []byte{6, 0, 0, 0, 0, 9}, Active: active, Enforced: enforced, AccessVlan: 120}
	for _, s := range ips {
		n.AuthorizedIps = append(n.AuthorizedIps, netip.MustParseAddr(s).AsSlice())
	}
	return &providerv1.VMNetworkState{RequestedVersion: 1, Version: 1, Nics: []*providerv1.NICState{n}}
}

func heldClaimView(phase string) *nicClaimView {
	return &nicClaimView{macs: map[string]string{"eth0": "06:00:00:00:00:01"},
		ips: map[string]map[netip.Addr]string{"eth0": {netip.MustParseAddr("192.0.2.10"): phase}}}
}

// A verified Strict answer with the address in the NIC's allow-set: the
// address is Authorized, the enforcement Current, the MAC the claimed one
// (not the one the host signed) and the MTU the authorised guest MTU.
func TestObservedNetworks_VerifiedStrict(t *testing.T) {
	spec, prev, resolved := statusFixture(infrav1.NetworkAntiSpoofStrict)
	got := observedNetworks(spec, prev, nicObservation{resolved: resolved,
		state:  nicState(providerv1.EnforcedAntiSpoof_ENFORCED_ANTI_SPOOF_STRICT, true, "192.0.2.10"),
		claims: heldClaimView(infrav1.NetworkClaimPhaseInUse)})
	want := infrav1.VMNetworkInterfaceStatus{Name: "eth0", CatalogEntry: "prod", EntryIdentity: "v1:abc",
		MAC: "06:00:00:00:00:01", MTU: 1400, AntiSpoof: infrav1.NetworkAntiSpoofStrict,
		Enforcement: infrav1.NICEnforcementCurrent,
		Addresses: []infrav1.VMNetworkInterfaceAddress{{Address: "192.0.2.10", Prefix: 24,
			Source: infrav1.NICAddressSourceConfigured, State: infrav1.NICAddressAuthorized}}}
	if len(got) != 1 || !reflect.DeepEqual(got[0], want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
	// The same observation again changes nothing (no status write).
	again := observedNetworks(spec, got, nicObservation{resolved: resolved,
		state:  nicState(providerv1.EnforcedAntiSpoof_ENFORCED_ANTI_SPOOF_STRICT, true, "192.0.2.10"),
		claims: heldClaimView(infrav1.NetworkClaimPhaseInUse)})
	if !reflect.DeepEqual(again, got) {
		t.Fatalf("not idempotent: %+v", again)
	}
	if prev[0].MAC != "" {
		t.Fatal("prev was modified")
	}
}

// Without a fresh verified answer, what was seen is shown Stale (kept, not
// current), an address is no longer shown Authorized, and a NIC never seen
// is Unknown with no AntiSpoof.
func TestObservedNetworks_StaleAndUnknown(t *testing.T) {
	spec, prev, resolved := statusFixture(infrav1.NetworkAntiSpoofStrict)
	seen := observedNetworks(spec, prev, nicObservation{resolved: resolved,
		state:  nicState(providerv1.EnforcedAntiSpoof_ENFORCED_ANTI_SPOOF_STRICT, true, "192.0.2.10"),
		claims: heldClaimView(infrav1.NetworkClaimPhaseInUse)})
	stale := observedNetworks(spec, seen, nicObservation{resolved: resolved,
		claims: heldClaimView(infrav1.NetworkClaimPhaseInUse)})
	if stale[0].Enforcement != infrav1.NICEnforcementStale || stale[0].AntiSpoof != infrav1.NetworkAntiSpoofStrict {
		t.Fatalf("stale = %+v", stale[0])
	}
	if stale[0].Addresses[0].State != infrav1.NICAddressClaimed {
		t.Fatalf("address = %+v", stale[0].Addresses[0])
	}
	// Claims unreadable too: the addresses are kept, none Authorized.
	keep := observedNetworks(spec, seen, nicObservation{resolved: resolved})
	if keep[0].Addresses[0].State != infrav1.NICAddressClaimed || keep[0].MAC != "06:00:00:00:00:01" {
		t.Fatalf("kept = %+v", keep[0])
	}

	unknown := observedNetworks(spec, prev, nicObservation{resolved: resolved})
	if unknown[0].Enforcement != infrav1.NICEnforcementUnknown || unknown[0].AntiSpoof != "" || unknown[0].MAC != "" {
		t.Fatalf("unknown = %+v", unknown[0])
	}
}

// A verified answer weaker than the entry asks is Degraded (and named once
// by newlyDegraded); a NIC not active is Inactive; a NIC the host does not
// have is Inactive with no AntiSpoof; the MAC comes from the signed answer
// without the claim store.
func TestObservedNetworks_DegradedAndInactive(t *testing.T) {
	spec, prev, resolved := statusFixture(infrav1.NetworkAntiSpoofMACOnly)
	deg := observedNetworks(spec, prev, nicObservation{resolved: resolved,
		state: nicState(providerv1.EnforcedAntiSpoof_ENFORCED_ANTI_SPOOF_NONE, true)})
	if deg[0].Enforcement != infrav1.NICEnforcementDegraded || deg[0].AntiSpoof != infrav1.NetworkAntiSpoofNone ||
		deg[0].MAC != "06:00:00:00:00:09" {
		t.Fatalf("degraded = %+v", deg[0])
	}
	if got := newlyDegraded(prev, deg); !reflect.DeepEqual(got, []string{"eth0"}) {
		t.Fatalf("newlyDegraded = %v", got)
	}
	if got := newlyDegraded(deg, deg); len(got) != 0 {
		t.Fatalf("newlyDegraded again = %v", got)
	}
	// Stronger than asked is not degraded.
	cur := observedNetworks(spec, prev, nicObservation{resolved: resolved,
		state: nicState(providerv1.EnforcedAntiSpoof_ENFORCED_ANTI_SPOOF_STRICT, true)})
	if cur[0].Enforcement != infrav1.NICEnforcementCurrent {
		t.Fatalf("stronger = %+v", cur[0])
	}
	// An entry that does not resolve now cannot be compared: never Current.
	unres := observedNetworks(spec, prev, nicObservation{
		state: nicState(providerv1.EnforcedAntiSpoof_ENFORCED_ANTI_SPOOF_NONE, true)})
	if unres[0].Enforcement != infrav1.NICEnforcementUnknown || unres[0].MTU != 0 {
		t.Fatalf("unresolved = %+v", unres[0])
	}
	inactive := observedNetworks(spec, prev, nicObservation{resolved: resolved,
		state: nicState(providerv1.EnforcedAntiSpoof_ENFORCED_ANTI_SPOOF_MAC_ONLY, false)})
	if inactive[0].Enforcement != infrav1.NICEnforcementInactive || inactive[0].AntiSpoof != infrav1.NetworkAntiSpoofMACOnly {
		t.Fatalf("inactive = %+v", inactive[0])
	}
	absent := observedNetworks(spec, cur, nicObservation{resolved: resolved,
		state: &providerv1.VMNetworkState{RequestedVersion: 1, Version: 1}})
	if absent[0].Enforcement != infrav1.NICEnforcementInactive || absent[0].AntiSpoof != "" {
		t.Fatalf("absent = %+v", absent[0])
	}
}

// TestObservedNetworks_SegmentVerified: a NIC its host signs active on
// another access VLAN than its entry's (or on none, for an Access entry; on
// one, for an Untagged entry) is Degraded and none of its addresses is
// Authorized, whatever its filter enforces; on its entry's VLAN it is
// Current; an inactive NIC is Inactive whatever VLAN it shows.
func TestObservedNetworks_SegmentVerified(t *testing.T) {
	spec, prev, resolved := statusFixture(infrav1.NetworkAntiSpoofStrict)
	observe := func(res []netcatalog.ResolvedNIC, vlan uint32, active bool) infrav1.VMNetworkInterfaceStatus {
		st := nicState(providerv1.EnforcedAntiSpoof_ENFORCED_ANTI_SPOOF_STRICT, active, "192.0.2.10")
		st.Nics[0].AccessVlan = vlan
		return observedNetworks(spec, prev, nicObservation{resolved: res, state: st,
			claims: heldClaimView(infrav1.NetworkClaimPhaseInUse)})[0]
	}
	if got := observe(resolved, 120, true); got.Enforcement != infrav1.NICEnforcementCurrent ||
		got.Addresses[0].State != infrav1.NICAddressAuthorized {
		t.Fatalf("on its VLAN = %+v", got)
	}
	for _, vlan := range []uint32{121, 0} {
		got := observe(resolved, vlan, true)
		if got.Enforcement != infrav1.NICEnforcementDegraded || got.Addresses[0].State != infrav1.NICAddressClaimed {
			t.Errorf("on VLAN %d = %+v", vlan, got)
		}
		if names := newlyDegraded(prev, []infrav1.VMNetworkInterfaceStatus{got}); len(names) != 1 {
			t.Errorf("on VLAN %d: not named degraded", vlan)
		}
	}
	if got := observe(resolved, 121, false); got.Enforcement != infrav1.NICEnforcementInactive {
		t.Errorf("inactive = %+v", got)
	}
	untagged := []netcatalog.ResolvedNIC{resolved[0]}
	untagged[0].Identity.Mode, untagged[0].Identity.VLANID = infrav1.NetworkSegmentationUntagged, 0
	if got := observe(untagged, 0, true); got.Enforcement != infrav1.NICEnforcementCurrent {
		t.Errorf("untagged = %+v", got)
	}
	if got := observe(untagged, 120, true); got.Enforcement != infrav1.NICEnforcementDegraded {
		t.Errorf("untagged entry, NIC on a VLAN = %+v", got)
	}
}

// Address states come from the claims only: another VM's claim is Conflict
// (with no name), a held claim no longer configured is Releasing, an
// address with no claim is not shown, an address under MACOnly is Claimed.
func TestObservedNetworks_AddressStates(t *testing.T) {
	spec, prev, resolved := statusFixture(infrav1.NetworkAntiSpoofMACOnly)
	spec[0].Addresses = nil
	spec[0].IPAddress, spec[0].Prefix = "", 0
	spec[0].Addresses = []infrav1.VMNetworkAddress{{Address: "192.0.2.10", Prefix: 24}, {Address: "192.0.2.11", Prefix: 24},
		{Address: "192.0.2.12", Prefix: 24}, {Address: "not-an-address", Prefix: 24}}
	claims := heldClaimView(infrav1.NetworkClaimPhaseInUse)
	claims.ips["eth0"][netip.MustParseAddr("192.0.2.5")] = infrav1.NetworkClaimPhaseReleasing
	claims.ips["eth0"][netip.MustParseAddr("192.0.2.6")] = infrav1.NetworkClaimPhaseOrphaned
	claims.conflicts = map[string]map[netip.Addr]bool{"eth0": {netip.MustParseAddr("192.0.2.11"): true}}
	got := observedNetworks(spec, prev, nicObservation{resolved: resolved,
		state:  nicState(providerv1.EnforcedAntiSpoof_ENFORCED_ANTI_SPOOF_MAC_ONLY, true),
		claims: claims})
	want := []infrav1.VMNetworkInterfaceAddress{
		{Address: "192.0.2.5", Source: infrav1.NICAddressSourceConfigured, State: infrav1.NICAddressReleasing},
		{Address: "192.0.2.10", Prefix: 24, Source: infrav1.NICAddressSourceConfigured, State: infrav1.NICAddressClaimed},
		{Address: "192.0.2.11", Prefix: 24, Source: infrav1.NICAddressSourceConfigured, State: infrav1.NICAddressConflict},
	}
	if !reflect.DeepEqual(got[0].Addresses, want) {
		t.Fatalf("addresses = %+v", got[0].Addresses)
	}
}

func TestNetworkStatusPacer(t *testing.T) {
	var p networkStatusPacer
	uid, now := types.UID("u"), time.Unix(1000, 0)
	if !p.due(uid, "k", now) {
		t.Fatal("a VM never refreshed is due")
	}
	p.done(uid, "k", now)
	if p.due(uid, "k", now.Add(time.Minute)) {
		t.Fatal("due within the interval")
	}
	if !p.due(uid, "k2", now.Add(time.Second)) {
		t.Fatal("a new key is due at once")
	}
	if !p.due(uid, "k", now.Add(networkStatusRefreshInterval)) {
		t.Fatal("due after the interval")
	}
	p.forget(uid)
	if !p.due(uid, "k", now) {
		t.Fatal("a forgotten VM is due")
	}
	every := networkStatusPacer{interval: -1}
	every.done(uid, "k", now)
	if !every.due(uid, "k", now) {
		t.Fatal("a negative interval refreshes every time")
	}
}

// Freshness is kept apart from refresh attempts: a VM never answered is not
// fresh, an answer counts for its binding only and for the window.
func TestNetworkStatusPacer_Freshness(t *testing.T) {
	var p networkStatusPacer
	uid, now := types.UID("u"), time.Unix(1000, 0)
	if fresh, other, _ := p.freshness(uid, "h/b", now); fresh || other {
		t.Fatal("never answered: not fresh")
	}
	p.done(uid, "k", now)
	if fresh, _, _ := p.freshness(uid, "h/b", now); fresh {
		t.Fatal("an attempt is not a fresh answer")
	}
	p.noteFresh(uid, "h/b", now)
	if fresh, _, _ := p.freshness(uid, "h/b", now.Add(networkStatusRefreshInterval)); !fresh {
		t.Fatal("fresh within the window")
	}
	if fresh, _, _ := p.freshness(uid, "h/b", now.Add(networkStatusRefreshInterval+time.Second)); fresh {
		t.Fatal("stale after the window")
	}
	if _, other, _ := p.freshness(uid, "h2/b2", now); !other {
		t.Fatal("another binding")
	}
	p.setTiming(-1, time.Second)
	if fresh, _, _ := p.freshness(uid, "h/b", now.Add(2*time.Second)); fresh {
		t.Fatal("staleAfter replaces the window")
	}
}

// Without the claims (read error) a fresh answer that no longer shows an
// address in a Strict allow-set downgrades a previous Authorized.
func TestObservedNetworks_UnknownClaimsFreshWeaker(t *testing.T) {
	spec, prev, resolved := statusFixture(infrav1.NetworkAntiSpoofStrict)
	seen := observedNetworks(spec, prev, nicObservation{resolved: resolved,
		state:  nicState(providerv1.EnforcedAntiSpoof_ENFORCED_ANTI_SPOOF_STRICT, true, "192.0.2.10"),
		claims: heldClaimView(infrav1.NetworkClaimPhaseInUse)})
	if seen[0].Addresses[0].State != infrav1.NICAddressAuthorized {
		t.Fatalf("seen = %+v", seen[0])
	}
	got := observedNetworks(spec, seen, nicObservation{resolved: resolved,
		state: nicState(providerv1.EnforcedAntiSpoof_ENFORCED_ANTI_SPOOF_MAC_ONLY, true)})
	if got[0].Addresses[0].State != infrav1.NICAddressClaimed {
		t.Fatalf("got = %+v", got[0])
	}
	still := observedNetworks(spec, seen, nicObservation{resolved: resolved,
		state: nicState(providerv1.EnforcedAntiSpoof_ENFORCED_ANTI_SPOOF_STRICT, true, "192.0.2.10")})
	if still[0].Addresses[0].State != infrav1.NICAddressAuthorized {
		t.Fatalf("still = %+v", still[0])
	}
}

// Expiry: Stale keeps the value, Unknown clears it; no address stays
// Authorized; claims, MAC and MTU are kept; nothing observed, nothing
// changes.
func TestExpiredNetworks(t *testing.T) {
	spec, prev, resolved := statusFixture(infrav1.NetworkAntiSpoofStrict)
	seen := observedNetworks(spec, prev, nicObservation{resolved: resolved,
		state:  nicState(providerv1.EnforcedAntiSpoof_ENFORCED_ANTI_SPOOF_STRICT, true, "192.0.2.10"),
		claims: heldClaimView(infrav1.NetworkClaimPhaseInUse)})
	stale := expiredNetworks(seen, false)
	if stale[0].Enforcement != infrav1.NICEnforcementStale || stale[0].AntiSpoof != infrav1.NetworkAntiSpoofStrict ||
		stale[0].Addresses[0].State != infrav1.NICAddressClaimed || stale[0].MAC != seen[0].MAC || stale[0].MTU != 1400 {
		t.Fatalf("stale = %+v", stale[0])
	}
	unknown := expiredNetworks(seen, true)
	if unknown[0].Enforcement != infrav1.NICEnforcementUnknown || unknown[0].AntiSpoof != "" ||
		unknown[0].Addresses[0].State != infrav1.NICAddressClaimed {
		t.Fatalf("unknown = %+v", unknown[0])
	}
	if seen[0].Enforcement != infrav1.NICEnforcementCurrent {
		t.Fatal("prev was modified")
	}
	if !reflect.DeepEqual(expiredNetworks(prev, true), prev) || hasObservedNICState(prev) || !hasObservedNICState(seen) {
		t.Fatal("a record with nothing observed changed")
	}
	if !reflect.DeepEqual(expiredNetworks(stale, false), stale) {
		t.Fatal("expiry is not idempotent")
	}
}
