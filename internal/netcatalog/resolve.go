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

package netcatalog

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"net/netip"
	"strconv"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"

	infrav1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/k8s"
	"github.com/projectbeskar/virtrigaud/internal/netclaim"
	"github.com/projectbeskar/virtrigaud/internal/netmac"
)

// Identity is what a catalogue entry is on the wire: the part of its
// definition a NIC realised on it depends on. Two definitions with the same
// Identity put a NIC on the same segment with the same MTU and protection.
type Identity struct {
	// PhysicalNetwork is the entry's physicalNetwork.
	PhysicalNetwork string
	// Mode is the segmentation mode (Access or Untagged).
	Mode string
	// VLANID is the access VLAN (0 for Untagged).
	VLANID int32
	// MTU is the entry's MTU.
	MTU int32
	// AntiSpoof is the entry's anti-spoofing mode.
	AntiSpoof string
}

// IdentityOf returns the identity of catalogue entry e. e must have passed
// ValidateEntry.
func IdentityOf(e *infrav1beta1.PoolNetworkRef) Identity {
	id := Identity{PhysicalNetwork: e.PhysicalNetwork, AntiSpoof: e.AntiSpoof}
	if e.Segmentation != nil {
		id.Mode = e.Segmentation.Mode
		if e.Segmentation.VLANID != nil {
			id.VLANID = *e.Segmentation.VLANID
		}
	}
	if e.MTU != nil {
		id.MTU = *e.MTU
	}
	return id
}

// entryIdentityDomain separates the entry digest from every other SHA-256
// use.
const entryIdentityDomain = "virtrigaud-entry-identity/1"

// EntryIdentityVersion prefixes every Digest: a future change of the
// canonical form gets another version, so a recorded value of an older
// version is never mistaken for one of the current form.
const EntryIdentityVersion = "v1:"

// Digest is the record of id kept in VM status
// (status.networks[].entryIdentity): EntryIdentityVersion followed by the
// first 32 hexadecimal characters of an unkeyed SHA-256 of id's canonical
// form (the domain, physical network, mode, VLAN, MTU and anti-spoofing mode,
// each NUL-terminated). It is stable: the same definition gives the same
// value on every manager and across a re-created Provider. It only detects a
// change of the entry's definition; it is NOT confidential: anyone who can
// read the VM's status can test guesses of the physical network, VLAN and
// MTU against it.
func (id Identity) Digest() string {
	h := sha256.New()
	for _, part := range []string{entryIdentityDomain, id.PhysicalNetwork, id.Mode,
		strconv.FormatInt(int64(id.VLANID), 10), strconv.FormatInt(int64(id.MTU), 10), id.AntiSpoof} {
		h.Write([]byte(part))
		h.Write([]byte{0})
	}
	return EntryIdentityVersion + hex.EncodeToString(h.Sum(nil))[:32]
}

// Entry returns the catalogue entry named name in networks (an item with
// physicalNetwork set), or nil.
func Entry(networks []infrav1beta1.PoolNetworkRef, name string) *infrav1beta1.PoolNetworkRef {
	for i := range networks {
		if networks[i].IsNetworkCatalogEntry() && networks[i].Name == name {
			return &networks[i]
		}
	}
	return nil
}

// HasCatalogue reports whether networks hold at least one catalogue entry
// (valid or not): the HostPool is then in catalogue mode.
func HasCatalogue(networks []infrav1beta1.PoolNetworkRef) bool {
	for i := range networks {
		if networks[i].IsNetworkCatalogEntry() {
			return true
		}
	}
	return false
}

// Grant is what decides whether a namespace may use an entry: the
// namespace and the labels of its Namespace object.
type Grant struct {
	// PoolNamespace is the HostPool's namespace (always granted).
	PoolNamespace string
	// Namespace is the consumer (the VM's) namespace.
	Namespace string
	// Labels are the consumer Namespace's labels.
	Labels map[string]string
	// NamespaceFound is false when the Namespace object does not exist
	// (refused whatever the selector).
	NamespaceFound bool
}

// Granted reports whether g's namespace may use entry e of networks (its
// HostPool's spec.networks), with exactly the semantics of a Provider's
// spec.consumerNamespaceSelector (SelectorGrants), except that an entry of
// a segment whose entries may not be shared (infrav1beta1.UnsharableSegment:
// a Strict entry with IPv6 prefixes on it, or entries of more than one
// antiSpoof mode) grants only the HostPool's own namespace, whatever
// selector it carries: an older host does not bind IPv6 link-local addresses to the
// NIC and MACOnly binds no IP address, so a VM on such a segment could claim
// an address of another namespace's VM or of the gateway (fail closed for a
// selector stored before the HostPool admission rules refused it).
func Granted(networks []infrav1beta1.PoolNetworkRef, e *infrav1beta1.PoolNetworkRef, g Grant) bool {
	if ownNamespace(g) {
		return true
	}
	return infrav1beta1.UnsharableSegment(networks, e) == infrav1beta1.SegmentSharable && SelectorGrants(e, g)
}

// SelectorGrants reports whether entry e's grant selects g's namespace,
// with exactly the semantics of a Provider's spec.consumerNamespaceSelector:
// the HostPool's own namespace always; otherwise an unset selector refuses,
// a selector that does not parse refuses, an empty selector grants every
// existing namespace, and any other selector grants the namespaces whose
// labels match. It ignores the per-segment single-namespace rule
// (infrav1beta1.UnsharableSegment): Granted is the grant.
func SelectorGrants(e *infrav1beta1.PoolNetworkRef, g Grant) bool {
	if ownNamespace(g) {
		return true
	}
	if e.ConsumerNamespaceSelector == nil || g.Namespace == "" || !g.NamespaceFound {
		return false
	}
	sel, err := metav1.LabelSelectorAsSelector(e.ConsumerNamespaceSelector)
	if err != nil {
		return false
	}
	return sel.Empty() || sel.Matches(labels.Set(g.Labels))
}

// ownNamespace reports whether g's namespace is the HostPool's.
func ownNamespace(g Grant) bool {
	return g.Namespace != "" && g.Namespace == g.PoolNamespace
}

// NIC is one spec.networks item of a VM and its resolved
// VMNetworkAttachment (nil when it has no networkRef).
type NIC struct {
	// Ref is the spec.networks item.
	Ref infrav1beta1.VMNetworkRef
	// Attachment is the VMNetworkAttachment it references, or nil.
	Attachment *infrav1beta1.VMNetworkAttachment
}

// Request is the input of Resolve.
type Request struct {
	// Networks are the HostPool's spec.networks (nil: no HostPool).
	Networks []infrav1beta1.PoolNetworkRef
	// Grant decides the entry grants.
	Grant Grant
	// NICs are the VM's NICs, in spec order.
	NICs []NIC
	// Placed is true once the VM was placed on a host (a pending or bound
	// host, or a provider id): from then on its NICs never move and a
	// refused grant is GrantRevoked.
	Placed bool
	// Recorded is the VM's status.networks.
	Recorded []infrav1beta1.VMNetworkInterfaceStatus
	// ClaimsAvailable is true when the caller claims every resolved MAC
	// and address before anything carrying them is sent. Without it a
	// tenant-supplied MAC is refused (ClaimStoreUnavailable): it is never
	// used unclaimed.
	ClaimsAvailable bool
}

// Address is one configured static address of a NIC, canonical.
type Address struct {
	// Addr is the canonical address (netclaim.ParseIP).
	Addr netip.Addr
	// Prefix is its prefix length.
	Prefix int32
}

// ResolvedNIC is one authorised NIC.
type ResolvedNIC struct {
	// Name is spec.networks[].name.
	Name string
	// Entry is the catalogue entry's name.
	Entry string
	// Identity is the entry's identity.
	Identity Identity
	// GuestMTU is the MTU to configure in the guest.
	GuestMTU int32
	// MAC is the tenant-supplied MAC, canonical (an Allow entry, with
	// Request.ClaimsAvailable); empty: the MAC is derived from the VM.
	MAC string
	// Addresses are the NIC's configured static addresses, canonical, in
	// spec order.
	Addresses []Address
}

// Decision is the outcome of Resolve.
type Decision struct {
	// Catalogue is true when the HostPool is in catalogue mode.
	Catalogue bool
	// Reason is a k8s.ReasonNetwork* reason: ReasonNetworkAuthorized when
	// every NIC is authorised in catalogue mode, a refusal otherwise, and
	// empty in legacy mode with nothing refused (no condition applies).
	Reason string
	// Message explains Reason. It names only the VM's own NICs and
	// catalogue entry names, never another namespace or owner.
	Message string
	// NICs are the authorised NICs, in spec order (catalogue mode,
	// authorised only).
	NICs []ResolvedNIC
	// Record is the status.networks to keep for the VM (catalogue mode,
	// authorised only).
	Record []infrav1beta1.VMNetworkInterfaceStatus
}

// Authorized reports whether the VM may be realised: legacy mode with
// nothing refused, or catalogue mode with every NIC authorised.
func (d Decision) Authorized() bool {
	return d.Reason == "" || d.Reason == k8s.ReasonNetworkAuthorized
}

func refuse(catalogue bool, reason, format string, args ...any) Decision {
	return Decision{Catalogue: catalogue, Reason: reason, Message: fmt.Sprintf(format, args...)}
}

// Resolve decides whether a VM of a cloudhypervisor Provider may be
// realised (created, started, restarted) with its NICs, from its HostPool's
// catalogue (manager side; the host checks again):
//
//   - legacy mode (no catalogue entry): a NIC whose attachment names a
//     catalogue entry is refused (EntryNotFound); otherwise nothing applies;
//   - catalogue mode: every NIC must reference an attachment naming an
//     entry (CatalogEntryRequired) that exists (EntryNotFound) and is valid
//     (EntryInvalid); a placed VM's NICs must be the ones recorded (same
//     names, order and entries: NetworkChangeNeedsRecreate) on entries with
//     the recorded identity (EntryChanged); the VM's namespace must be
//     granted each entry (NotGranted, or GrantRevoked once placed; an entry
//     of an unsharable segment that its selector would share with another
//     namespace is SegmentSingleNamespace, see Granted); a
//     tenant MAC is refused unless the entry allows it (MACNotPermitted);
//     every configured address must parse canonically and be permitted by
//     the entry's address policy, and the guest MTU must not exceed the
//     entry's (AddressOutsidePolicy); a tenant MAC or a configured address
//     needs an address claim, so without Request.ClaimsAvailable it is
//     refused (ClaimStoreUnavailable).
//
// In both modes a VM that sets a gateway on more than one NIC is refused
// (MultipleGateways): the guest gets one default route, and a second
// gateway is never silently dropped.
//
// A placed VM with no record (placed before the catalogue existed) is
// authorised against the current entries and recorded then; a placed VM
// with a record is refused when the catalogue is gone (EntryNotFound).
func Resolve(req Request) Decision {
	catalogue := HasCatalogue(req.Networks)
	if d, refused := checkGateways(req, catalogue); refused {
		return d
	}
	if !catalogue {
		// A VM placed on catalogue entries never falls back to the legacy
		// (host-configured) network when the catalogue is removed.
		if req.Placed && len(req.Recorded) > 0 {
			return refuse(false, k8s.ReasonNetworkEntryNotFound,
				"the catalogue entries the VM's NICs were placed on no longer exist (the Provider's HostPool has no "+
					"network catalogue); a NIC is never moved: restore the entries or recreate the VM")
		}
		for i, n := range req.NICs {
			if chBlock(n) != nil {
				return refuse(false, k8s.ReasonNetworkEntryNotFound,
					"spec.networks[%d] (%s) names catalogue entry %q, and the Provider's HostPool has no network catalogue",
					i, n.Ref.Name, chBlock(n).CatalogEntry)
			}
		}
		return Decision{}
	}
	record := req.Placed && len(req.Recorded) > 0
	if record && len(req.Recorded) != len(req.NICs) {
		return refuse(true, k8s.ReasonNetworkChangeNeedsRecreate,
			"the VM's NICs changed since it was placed (%d recorded, %d now); a NIC is never moved: recreate the VM",
			len(req.Recorded), len(req.NICs))
	}
	d := Decision{Catalogue: true}
	seen := map[string]bool{}
	for i, n := range req.NICs {
		ch := chBlock(n)
		if ch == nil {
			return refuse(true, k8s.ReasonNetworkCatalogEntryRequired,
				"spec.networks[%d] (%s) must reference a VMNetworkAttachment with spec.network.cloudHypervisor.catalogEntry: "+
					"the Provider's HostPool has a network catalogue", i, n.Ref.Name)
		}
		if record {
			rec := req.Recorded[i]
			if rec.Name != n.Ref.Name || rec.CatalogEntry != ch.CatalogEntry {
				return refuse(true, k8s.ReasonNetworkChangeNeedsRecreate,
					"spec.networks[%d] (%s) is not the NIC the VM was placed with (or names another catalogue entry); "+
						"a NIC is never moved: recreate the VM", i, n.Ref.Name)
			}
		}
		e := Entry(req.Networks, ch.CatalogEntry)
		if e == nil {
			return refuse(true, k8s.ReasonNetworkEntryNotFound,
				"spec.networks[%d] (%s) names catalogue entry %q, which does not exist", i, n.Ref.Name, ch.CatalogEntry)
		}
		if len(ValidateEntry(nil, e)) != 0 {
			return refuse(true, k8s.ReasonNetworkEntryInvalid,
				"catalogue entry %q (spec.networks[%d], %s) is invalid; the administrator must correct it", e.Name, i, n.Ref.Name)
		}
		id := IdentityOf(e)
		digest := id.Digest()
		if record && req.Recorded[i].EntryIdentity != digest {
			return refuse(true, k8s.ReasonNetworkEntryChanged,
				"catalogue entry %q (spec.networks[%d], %s) changed since the NIC was placed on it; the NIC is never "+
					"moved to the new definition: recreate the VM, or restore the entry", e.Name, i, n.Ref.Name)
		}
		if !Granted(req.Networks, e, req.Grant) {
			if why := infrav1beta1.UnsharableSegment(req.Networks, e); why != infrav1beta1.SegmentSharable &&
				SelectorGrants(e, req.Grant) {
				// Selected, but no entry of an unsharable segment is shared
				// between namespaces (Granted).
				return refuseSegmentShared(e, n, i, req.Placed, why)
			}
			if req.Placed {
				return refuse(true, k8s.ReasonNetworkGrantRevoked,
					"the namespace is no longer granted catalogue entry %q (spec.networks[%d], %s); the VM keeps running "+
						"and is not started again until the grant is restored", e.Name, i, n.Ref.Name)
			}
			return refuse(true, k8s.ReasonNetworkNotGranted,
				"the namespace is not granted catalogue entry %q (spec.networks[%d], %s): the entry's "+
					"consumerNamespaceSelector must select it", e.Name, i, n.Ref.Name)
		}
		mac, r := checkMAC(e, n, i, req.ClaimsAvailable)
		if r.Reason != "" {
			return r
		}
		guestMTU := id.MTU
		if ch.MTU != nil {
			if *ch.MTU > id.MTU {
				return refuse(true, k8s.ReasonNetworkAddressOutsidePolicy,
					"spec.networks[%d] (%s): the guest MTU %d exceeds catalogue entry %q's MTU %d",
					i, n.Ref.Name, *ch.MTU, e.Name, id.MTU)
			}
			guestMTU = *ch.MTU
		}
		addrs, r := checkAddresses(e, id, n, i, seen)
		if r.Reason != "" {
			return r
		}
		if len(addrs) > 0 && !req.ClaimsAvailable {
			return refuse(true, k8s.ReasonNetworkClaimStoreUnavailable,
				"spec.networks[%d] (%s): a configured address must be claimed before use, and address claims are not "+
					"available; remove the address or enable address claims", i, n.Ref.Name)
		}
		d.NICs = append(d.NICs, ResolvedNIC{Name: n.Ref.Name, Entry: e.Name, Identity: id, GuestMTU: guestMTU, MAC: mac,
			Addresses: addrs})
		rec := infrav1beta1.VMNetworkInterfaceStatus{Name: n.Ref.Name, CatalogEntry: e.Name, EntryIdentity: digest}
		if record {
			// The recorded NIC is this very one (same name, entry and
			// identity): what was observed of it is kept.
			req.Recorded[i].DeepCopyInto(&rec)
		}
		d.Record = append(d.Record, rec)
	}
	d.Reason = k8s.ReasonNetworkAuthorized
	d.Message = authorizedMessage(d.NICs)
	return d
}

// refuseSegmentShared is the refusal of NIC i (n) of a VM of another
// namespace than the HostPool's on entry e, which its
// consumerNamespaceSelector selects, of a segment whose entries may not be
// shared (why): every entry of such a segment is usable only by the
// HostPool's namespace. The message names only e, never another entry. A
// placed VM keeps running (a refusal never stops a VM) and is not started
// again on it.
func refuseSegmentShared(e *infrav1beta1.PoolNetworkRef, n NIC, i int, placed bool, why infrav1beta1.SegmentSharing) Decision {
	cause := "it is on a network segment that carries an antiSpoof Strict entry with IPv6 prefixes, and an older host does " +
		"not bind IPv6 link-local addresses to the NIC"
	if why == infrav1beta1.SegmentMixedModes {
		cause = "it is on a network segment that holds entries of more than one antiSpoof mode, and a MACOnly NIC is " +
			"checked for no IP address, so it can claim the addresses of a Strict NIC or of the gateway"
	}
	const rule = "every entry of such a segment is usable only by VMs of the HostPool's own namespace"
	if placed {
		return refuse(true, k8s.ReasonNetworkSegmentSingleNamespace,
			"catalogue entry %q (spec.networks[%d], %s) may not be shared with this namespace: %s, so %s; the VM keeps "+
				"running and is not started again until the administrator gives it an entry on a segment of its own",
			e.Name, i, n.Ref.Name, cause, rule)
	}
	return refuse(true, k8s.ReasonNetworkSegmentSingleNamespace,
		"catalogue entry %q (spec.networks[%d], %s) may not be shared with this namespace: %s, so %s; use an entry on "+
			"another segment", e.Name, i, n.Ref.Name, cause, rule)
}

// authorizedMessage is the NetworkAuthorized message of an authorised
// decision. A NIC on an entry with antiSpoof None is named as having no
// anti-spoofing and no isolation: it is never presented as isolated.
func authorizedMessage(nics []ResolvedNIC) string {
	var none []string
	for _, n := range nics {
		if n.Identity.AntiSpoof == infrav1beta1.NetworkAntiSpoofNone {
			none = append(none, n.Name)
		}
	}
	if len(none) == 0 {
		return msgAuthorized
	}
	return fmt.Sprintf("%s; %s on an entry with antiSpoof None: no anti-spoofing and no isolation (the VM can send "+
		"with any source MAC or IP address on the segment)", msgAuthorized, nicList(none))
}

// msgAuthorized is the NetworkAuthorized message of an authorised decision.
const msgAuthorized = "every NIC is authorised on its catalogue entry"

// nicList names NICs for a message ("NIC a", "NICs a, b").
func nicList(names []string) string {
	if len(names) == 1 {
		return "NIC " + names[0] + " is"
	}
	return "NICs " + strings.Join(names, ", ") + " are"
}

// chBlock is the NIC attachment's cloudHypervisor block, or nil.
func chBlock(n NIC) *infrav1beta1.CloudHypervisorNetworkConfig {
	if n.Attachment == nil {
		return nil
	}
	return n.Attachment.Spec.Network.CloudHypervisor
}

// checkMAC applies entry e's MAC policy to NIC n (index i) and returns the
// canonical tenant MAC ("" when none is set: the MAC is derived from the
// VM). An allowed tenant MAC must be claimed on the physical network before
// it is used: without claims it is refused before anything is sent.
func checkMAC(e *infrav1beta1.PoolNetworkRef, n NIC, i int, claims bool) (string, Decision) {
	if n.Ref.MACAddress == "" {
		return "", Decision{}
	}
	if e.MACPolicy == nil || e.MACPolicy.TenantSupplied != infrav1beta1.MACPolicyAllow {
		return "", refuse(true, k8s.ReasonNetworkMACNotPermitted,
			"spec.networks[%d] (%s) sets macAddress, and catalogue entry %q does not allow tenant MACs; remove it",
			i, n.Ref.Name, e.Name)
	}
	mac, hw, err := netclaim.ParseMAC(n.Ref.MACAddress)
	if err != nil || !netclaim.LocallyAdministered(hw) {
		return "", refuse(true, k8s.ReasonNetworkMACNotPermitted,
			"spec.networks[%d] (%s): macAddress must be a locally administered unicast MAC", i, n.Ref.Name)
	}
	// Tenant MACs never overlap the derived range (the first octet of every
	// derived MAC, netmac), so a tenant cannot name another VM's derived MAC,
	// nor the host side of a NIC's TAP (first octet 0xfe).
	if hw[0] == netmac.DerivedFirstOctet || hw[0] == netmac.HostSideFirstOctet {
		return "", refuse(true, k8s.ReasonNetworkMACNotPermitted,
			"spec.networks[%d] (%s): macAddress must not start with %02x: or %02x: (reserved for derived guest MACs and "+
				"host-side TAP MACs)", i, n.Ref.Name, netmac.DerivedFirstOctet, netmac.HostSideFirstOctet)
	}
	if !claims {
		return "", refuse(true, k8s.ReasonNetworkClaimStoreUnavailable,
			"spec.networks[%d] (%s): a tenant-supplied MAC must be claimed before use, and address claims are not "+
				"available; remove macAddress", i, n.Ref.Name)
	}
	return mac, Decision{}
}

// configuredAddress is one static address of a NIC as the tenant wrote it.
type configuredAddress struct {
	text   string
	prefix int32
}

// configuredAddresses are NIC n's static addresses: ipAddress/prefix and
// addresses[].
func configuredAddresses(n NIC) []configuredAddress {
	var out []configuredAddress
	if n.Ref.IPAddress != "" {
		out = append(out, configuredAddress{text: n.Ref.IPAddress, prefix: n.Ref.Prefix})
	}
	for _, a := range n.Ref.Addresses {
		out = append(out, configuredAddress{text: a.Address, prefix: a.Prefix})
	}
	return out
}

// checkAddresses parses and canonicalises NIC n's configured addresses
// (index i) and checks each against entry e's policy for its family: inside
// one of the family's prefixes, not reserved, not an IPv4 prefix's network
// or broadcast address, and not configured twice on one segment within the
// VM (seen, keyed by segment and canonical address).
func checkAddresses(e *infrav1beta1.PoolNetworkRef, id Identity, n NIC, i int, seen map[string]bool) ([]Address, Decision) {
	var out []Address
	for _, ca := range configuredAddresses(n) {
		a, err := netclaim.ParseIP(ca.text)
		if err != nil {
			return nil, refuse(true, k8s.ReasonNetworkAddressOutsidePolicy,
				"spec.networks[%d] (%s): a configured address %s", i, n.Ref.Name, err.Error())
		}
		policy := e.IPv4
		if a.Is6() {
			policy = e.IPv6
		}
		if !permitted(policy, a) {
			return nil, refuse(true, k8s.ReasonNetworkAddressOutsidePolicy,
				"spec.networks[%d] (%s): address %s is not permitted by catalogue entry %q", i, n.Ref.Name, a, e.Name)
		}
		max := int32(32)
		if a.Is6() {
			max = 128
		}
		if ca.prefix < 1 || ca.prefix > max {
			return nil, refuse(true, k8s.ReasonNetworkAddressOutsidePolicy,
				"spec.networks[%d] (%s): address %s needs a prefix length between 1 and %d", i, n.Ref.Name, a, max)
		}
		key := fmt.Sprintf("%s/%d/%s", id.PhysicalNetwork, id.VLANID, a)
		if seen[key] {
			return nil, refuse(true, k8s.ReasonNetworkAddressOutsidePolicy,
				"spec.networks[%d] (%s): address %s is configured twice on one network segment", i, n.Ref.Name, a)
		}
		seen[key] = true
		out = append(out, Address{Addr: a, Prefix: ca.prefix})
	}
	return out, Decision{}
}

// permitted reports whether address a is inside one of policy's prefixes,
// is not reserved, and is not the network or broadcast address of an IPv4
// prefix that contains it. A nil policy permits nothing. Entries are
// validated before this is called; an item that does not parse is skipped
// for containment (it cannot make an address permitted) and refuses for
// reservation (fail closed).
func permitted(policy *infrav1beta1.CatalogAddressPolicy, a netip.Addr) bool {
	if policy == nil {
		return false
	}
	inside := false
	for _, s := range policy.Prefixes {
		p, err := netip.ParsePrefix(s)
		if err != nil || !p.Contains(a) {
			continue
		}
		if a.Is4() && p.Bits() < 31 && (a == p.Masked().Addr() || a == lastAddr(p)) {
			return false
		}
		inside = true
	}
	if !inside {
		return false
	}
	for _, s := range policy.Reserved {
		if p, err := netip.ParsePrefix(s); err == nil {
			if p.Contains(a) {
				return false
			}
			continue
		}
		r, err := netip.ParseAddr(s)
		if err != nil || r == a {
			return false
		}
	}
	return true
}

// lastAddr is the last address of IPv4 prefix p (its broadcast address).
func lastAddr(p netip.Prefix) netip.Addr {
	b := p.Masked().Addr().As4()
	host := 32 - p.Bits()
	if host < 0 || host > 32 {
		return p.Addr()
	}
	v := binary.BigEndian.Uint32(b[:])
	v |= uint32((uint64(1) << host) - 1)
	var out [4]byte
	binary.BigEndian.PutUint32(out[:], v)
	return netip.AddrFrom4(out)
}

// checkGateways refuses req's VM when more than one of its NICs sets a
// gateway (spec.networks[].gateway).
func checkGateways(req Request, catalogue bool) (Decision, bool) {
	refs := make([]infrav1beta1.VMNetworkRef, len(req.NICs))
	for i := range req.NICs {
		refs[i] = req.NICs[i].Ref
	}
	gws := infrav1beta1.NICsWithGateway(refs)
	if len(gws) < 2 {
		return Decision{}, false
	}
	return refuse(catalogue, k8s.ReasonNetworkMultipleGateways,
		"spec.networks[%d] (%s) and spec.networks[%d] (%s) both set a gateway: the guest gets one default route, so "+
			"set the gateway on one NIC only", gws[0], req.NICs[gws[0]].Ref.Name, gws[1], req.NICs[gws[1]].Ref.Name), true
}
