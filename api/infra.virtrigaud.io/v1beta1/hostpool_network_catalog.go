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

package v1beta1

import (
	"fmt"
	"net/netip"
	"strings"

	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
)

// Network catalogue bounds, shared by the CRD markers on PoolNetworkRef and
// the parse-level validator below.
const (
	// NetworkCatalogMinMTU is the smallest catalogue entry and guest MTU.
	NetworkCatalogMinMTU = 1280
	// NetworkCatalogMaxMTU is the largest catalogue entry and guest MTU.
	NetworkCatalogMaxMTU = 9216
	// NetworkCatalogMinVLANID is the smallest access VLAN.
	NetworkCatalogMinVLANID = 1
	// NetworkCatalogMaxVLANID is the largest access VLAN.
	NetworkCatalogMaxVLANID = 4094
)

// IP families of a catalogue address policy (field names under a catalogue
// entry).
const (
	networkFamilyIPv4 = "ipv4"
	networkFamilyIPv6 = "ipv6"
)

// Field names under a catalogue entry, used in validation paths.
const (
	fieldPrefixes                  = "prefixes"
	fieldReserved                  = "reserved"
	fieldSegmentation              = "segmentation"
	fieldConsumerNamespaceSelector = "consumerNamespaceSelector"
)

// IsNetworkCatalogEntry reports whether the item is a network catalogue entry
// (physicalNetwork set) rather than a descriptive network name.
func (r *PoolNetworkRef) IsNetworkCatalogEntry() bool {
	return r != nil && r.PhysicalNetwork != ""
}

// IsStrictIPv6 reports whether the item is a catalogue entry with antiSpoof
// Strict and at least one ipv6 prefix.
func (r *PoolNetworkRef) IsStrictIPv6() bool {
	return r.IsNetworkCatalogEntry() && r.AntiSpoof == NetworkAntiSpoofStrict && hasPrefixes(r.IPv6)
}

// SameNetworkSegment reports whether catalogue entries a and b put their
// NICs on the same layer 2 segment of their HostPool: the same
// physicalNetwork and segmentation (mode and access VLAN).
func SameNetworkSegment(a, b *PoolNetworkRef) bool {
	return a.IsNetworkCatalogEntry() && b.IsNetworkCatalogEntry() && a.PhysicalNetwork == b.PhysicalNetwork &&
		equality.Semantic.DeepEqual(a.Segmentation, b.Segmentation)
}

// SegmentSharing is why the entries of a catalogue segment may not be
// shared between namespaces ("" when they may).
type SegmentSharing string

// The reasons a segment's entries may not be shared.
const (
	// SegmentSharable: every entry of the segment is Strict without ipv6
	// prefixes; the segment's entries may be shared.
	SegmentSharable SegmentSharing = ""
	// SegmentStrictIPv6: an entry of the segment is Strict with ipv6
	// prefixes. An older host does not bind IPv6 link-local addresses to the NIC.
	SegmentStrictIPv6 SegmentSharing = "StrictIPv6"
	// SegmentMixedModes: the segment holds entries of more than one
	// antiSpoof mode. A NIC of a MACOnly (or None) entry is checked for no IP
	// address, so it can claim (by gratuitous ARP, or IPv6 neighbour
	// advertisement) an address of a NIC of a Strict entry, or the
	// gateway's.
	SegmentMixedModes SegmentSharing = "MixedModes"
)

// UnsharableSegment reports why catalogue entry e of networks (a HostPool's
// spec.networks) is on a segment (SameNetworkSegment) whose entries may not
// be granted to other namespaces, or SegmentSharable when they may:
//
//   - SegmentStrictIPv6: an entry of the segment (e itself included) is
//     Strict with ipv6 prefixes;
//   - SegmentMixedModes: otherwise, the segment holds entries of more than
//     one antiSpoof mode.
//
// So entries are shared between namespaces only on a segment whose entries
// are all Strict without ipv6 prefixes (where Strict binds every IPv4
// source and ARP sender address and the NICs send no IPv6), or all MACOnly
// (where nothing binds an IP address: no inter-tenant anti-spoofing at
// all). ValidateNetworkCatalogSharing refuses a consumerNamespaceSelector
// on an entry of an unsharable segment, and the manager grants it to no
// other namespace even when one is stored.
func UnsharableSegment(networks []PoolNetworkRef, e *PoolNetworkRef) SegmentSharing {
	if !e.IsNetworkCatalogEntry() {
		return SegmentSharable
	}
	if e.IsStrictIPv6() {
		return SegmentStrictIPv6
	}
	why := SegmentSharable
	for i := range networks {
		y := &networks[i]
		if !SameNetworkSegment(y, e) {
			continue
		}
		if y.IsStrictIPv6() {
			return SegmentStrictIPv6
		}
		if y.AntiSpoof != e.AntiSpoof {
			why = SegmentMixedModes
		}
	}
	return why
}

// msgSegmentNotShared is the refusal of a consumerNamespaceSelector on an
// entry of an unsharable segment (the CRD rule has the same message).
const msgSegmentNotShared = "an entry on the same physicalNetwork and segmentation as an antiSpoof Strict entry " +
	"with ipv6 prefixes (that entry included), or as an entry of another antiSpoof mode, may not be granted to " +
	"other namespaces: an older host does not bind IPv6 link-local addresses to the NIC, and MACOnly binds no IP address, " +
	"so a VM could claim another namespace's addresses on the segment; remove consumerNamespaceSelector, or move " +
	"one of the entries to another segment"

// ValidateNetworkCatalogSharing checks the namespace grant of catalogue
// entry e of networks (a HostPool's spec.networks): an entry of an
// unsharable segment (UnsharableSegment) may not carry a
// consumerNamespaceSelector. It is kept apart from
// ValidateNetworkCatalogEntry so that an entry stored before the rule
// existed stays valid for the VMs of the HostPool's own namespace: the
// manager then ignores its selector rather than refusing the entry as a
// whole. fldPath is the path of the item.
func ValidateNetworkCatalogSharing(fldPath *field.Path, networks []PoolNetworkRef, e *PoolNetworkRef) field.ErrorList {
	if e.ConsumerNamespaceSelector != nil && UnsharableSegment(networks, e) != SegmentSharable {
		return field.ErrorList{field.Forbidden(fldPath.Child(fieldConsumerNamespaceSelector), msgSegmentNotShared)}
	}
	return nil
}

// ValidateNetworkCatalogEntry checks one HostPool spec.networks item. A
// descriptive item (no physicalNetwork) is always valid. For a catalogue entry
// it repeats the CRD's shape rules (so a caller that cannot rely on the API
// server's schema, such as a controller reading an object stored before the
// rules existed, fails closed) and adds the parse-level checks the CRD cannot
// express portably: every prefix parses, is canonical (host bits zero, in its
// canonical text form) and is of the policy's family (IPv4-mapped IPv6 and
// zones are refused); the prefixes of one family do not overlap; and every
// reserved item parses the same way and lies inside a prefix of its family.
// fldPath is the path of the item.
func ValidateNetworkCatalogEntry(fldPath *field.Path, entry *PoolNetworkRef) field.ErrorList {
	if !entry.IsNetworkCatalogEntry() {
		return nil
	}
	var errs field.ErrorList
	for _, msg := range validation.IsDNS1123Label(entry.Name) {
		errs = append(errs, field.Invalid(fldPath.Child("name"), entry.Name,
			"a catalogue entry's name must be a DNS label: "+msg))
	}
	errs = append(errs, validateSegmentation(fldPath.Child(fieldSegmentation), entry.Segmentation)...)
	switch {
	case entry.MTU == nil:
		errs = append(errs, field.Required(fldPath.Child("mtu"), "a catalogue entry needs an mtu"))
	case *entry.MTU < NetworkCatalogMinMTU || *entry.MTU > NetworkCatalogMaxMTU:
		errs = append(errs, field.Invalid(fldPath.Child("mtu"), *entry.MTU,
			fmt.Sprintf("must be between %d and %d", NetworkCatalogMinMTU, NetworkCatalogMaxMTU)))
	}
	switch entry.AntiSpoof {
	case "":
		errs = append(errs, field.Required(fldPath.Child("antiSpoof"), "a catalogue entry needs an antiSpoof mode"))
	case NetworkAntiSpoofNone:
		if entry.ConsumerNamespaceSelector != nil {
			errs = append(errs, field.Forbidden(fldPath.Child(fieldConsumerNamespaceSelector),
				"antiSpoof None may not be granted to other namespaces: remove consumerNamespaceSelector or use MACOnly or Strict"))
		}
	case NetworkAntiSpoofMACOnly:
	case NetworkAntiSpoofStrict:
		if !hasPrefixes(entry.IPv4) && !hasPrefixes(entry.IPv6) {
			errs = append(errs, field.Required(fldPath.Child("antiSpoof"),
				"antiSpoof Strict needs at least one ipv4 or ipv6 prefix"))
		}
	default:
		errs = append(errs, field.NotSupported(fldPath.Child("antiSpoof"), entry.AntiSpoof,
			[]string{NetworkAntiSpoofNone, NetworkAntiSpoofMACOnly, NetworkAntiSpoofStrict}))
	}
	if entry.MACPolicy != nil {
		switch entry.MACPolicy.TenantSupplied {
		case "", MACPolicyDeny, MACPolicyAllow:
		default:
			errs = append(errs, field.NotSupported(fldPath.Child("macPolicy", "tenantSupplied"),
				entry.MACPolicy.TenantSupplied, []string{MACPolicyDeny, MACPolicyAllow}))
		}
	}
	errs = append(errs, validateAddressPolicy(fldPath.Child(networkFamilyIPv4), networkFamilyIPv4, entry.IPv4)...)
	errs = append(errs, validateAddressPolicy(fldPath.Child(networkFamilyIPv6), networkFamilyIPv6, entry.IPv6)...)
	return errs
}

// ValidateNetworkCatalogImmutable checks that every catalogue entry of
// oldNetworks that is still named in newNetworks is still a catalogue entry
// with the same physicalNetwork, segmentation, mtu and antiSpoof. Removing an
// entry is allowed. fldPath is the path of the networks list.
func ValidateNetworkCatalogImmutable(fldPath *field.Path, oldNetworks, newNetworks []PoolNetworkRef) field.ErrorList {
	var errs field.ErrorList
	for i := range newNetworks {
		n := &newNetworks[i]
		for j := range oldNetworks {
			o := &oldNetworks[j]
			if o.Name != n.Name || !o.IsNetworkCatalogEntry() {
				continue
			}
			if !n.IsNetworkCatalogEntry() || !networkCatalogIdentityEqual(o, n) {
				errs = append(errs, field.Forbidden(fldPath.Index(i),
					fmt.Sprintf("catalogue entry %q: physicalNetwork, segmentation, mtu and antiSpoof are immutable; "+
						"add a new entry and move VMs to it", n.Name)))
			}
			break
		}
	}
	return errs
}

// networkCatalogIdentityEqual reports whether two catalogue entries have the
// same physicalNetwork, segmentation, mtu and antiSpoof.
func networkCatalogIdentityEqual(a, b *PoolNetworkRef) bool {
	return a.PhysicalNetwork == b.PhysicalNetwork &&
		a.AntiSpoof == b.AntiSpoof &&
		equality.Semantic.DeepEqual(a.Segmentation, b.Segmentation) &&
		equality.Semantic.DeepEqual(a.MTU, b.MTU)
}

// hasPrefixes reports whether p holds at least one prefix.
func hasPrefixes(p *CatalogAddressPolicy) bool {
	return p != nil && len(p.Prefixes) > 0
}

// validateSegmentation checks a catalogue entry's segmentation.
func validateSegmentation(fldPath *field.Path, seg *NetworkSegmentation) field.ErrorList {
	if seg == nil {
		return field.ErrorList{field.Required(fldPath, "a catalogue entry needs a segmentation")}
	}
	switch seg.Mode {
	case NetworkSegmentationAccess:
		if seg.VLANID == nil {
			return field.ErrorList{field.Required(fldPath.Child("vlanID"), "vlanID is required for mode Access")}
		}
		if *seg.VLANID < NetworkCatalogMinVLANID || *seg.VLANID > NetworkCatalogMaxVLANID {
			return field.ErrorList{field.Invalid(fldPath.Child("vlanID"), *seg.VLANID,
				fmt.Sprintf("must be between %d and %d", NetworkCatalogMinVLANID, NetworkCatalogMaxVLANID))}
		}
	case NetworkSegmentationUntagged:
		if seg.VLANID != nil {
			return field.ErrorList{field.Forbidden(fldPath.Child("vlanID"), "vlanID is forbidden for mode Untagged")}
		}
	default:
		return field.ErrorList{field.NotSupported(fldPath.Child("mode"), seg.Mode,
			[]string{NetworkSegmentationAccess, NetworkSegmentationUntagged})}
	}
	return nil
}

// familyMatches reports whether addr is of the given policy family. An
// IPv4-mapped IPv6 address matches neither.
func familyMatches(family string, addr netip.Addr) bool {
	if family == networkFamilyIPv4 {
		return addr.Is4()
	}
	return addr.Is6() && !addr.Is4In6()
}

// familyLabel is the human name of a policy family.
func familyLabel(family string) string {
	if family == networkFamilyIPv4 {
		return "IPv4"
	}
	return "IPv6"
}

// parseCatalogPrefix parses s as a canonical CIDR of family. The returned
// message is empty when s is valid.
func parseCatalogPrefix(family, s string) (netip.Prefix, string) {
	p, err := netip.ParsePrefix(s)
	if err != nil {
		return netip.Prefix{}, "must be a CIDR (address/length)"
	}
	if !familyMatches(family, p.Addr()) {
		if p.Addr().Is4In6() {
			return netip.Prefix{}, "an IPv4-mapped IPv6 prefix is not allowed; use the IPv4 form under ipv4"
		}
		return netip.Prefix{}, "must be an " + familyLabel(family) + " prefix"
	}
	if p.Masked() != p {
		return netip.Prefix{}, "host bits must be zero; use " + p.Masked().String()
	}
	if p.String() != s {
		return netip.Prefix{}, "must be in canonical form; use " + p.String()
	}
	return p, ""
}

// parseCatalogAddr parses s as a canonical address of family. The returned
// message is empty when s is valid.
func parseCatalogAddr(family, s string) (netip.Addr, string) {
	a, err := netip.ParseAddr(s)
	if err != nil {
		return netip.Addr{}, "must be an IP address or a CIDR"
	}
	if a.Zone() != "" {
		return netip.Addr{}, "an address zone is not allowed"
	}
	if !familyMatches(family, a) {
		if a.Is4In6() {
			return netip.Addr{}, "an IPv4-mapped IPv6 address is not allowed; use the IPv4 form under ipv4"
		}
		return netip.Addr{}, "must be an " + familyLabel(family) + " address"
	}
	if a.String() != s {
		return netip.Addr{}, "must be in canonical form; use " + a.String()
	}
	return a, ""
}

// validateAddressPolicy checks one family's prefixes and reserved items.
func validateAddressPolicy(fldPath *field.Path, family string, pol *CatalogAddressPolicy) field.ErrorList {
	if pol == nil {
		return nil
	}
	var errs field.ErrorList
	prefixes := make([]netip.Prefix, 0, len(pol.Prefixes))
	for i, s := range pol.Prefixes {
		p, msg := parseCatalogPrefix(family, s)
		if msg != "" {
			errs = append(errs, field.Invalid(fldPath.Child(fieldPrefixes).Index(i), s, msg))
			continue
		}
		for _, q := range prefixes {
			if p.Overlaps(q) {
				errs = append(errs, field.Invalid(fldPath.Child(fieldPrefixes).Index(i), s,
					fmt.Sprintf("overlaps prefix %s; the prefixes of an entry must not overlap", q)))
				break
			}
		}
		prefixes = append(prefixes, p)
	}
	for i, s := range pol.Reserved {
		path := fldPath.Child(fieldReserved).Index(i)
		if strings.Contains(s, "/") {
			r, msg := parseCatalogPrefix(family, s)
			if msg != "" {
				errs = append(errs, field.Invalid(path, s, msg))
				continue
			}
			if !prefixContainsPrefix(prefixes, r) {
				errs = append(errs, field.Invalid(path, s, "must lie inside one of the entry's "+familyLabel(family)+" prefixes"))
			}
			continue
		}
		a, msg := parseCatalogAddr(family, s)
		if msg != "" {
			errs = append(errs, field.Invalid(path, s, msg))
			continue
		}
		if !prefixContainsPrefix(prefixes, netip.PrefixFrom(a, a.BitLen())) {
			errs = append(errs, field.Invalid(path, s, "must lie inside one of the entry's "+familyLabel(family)+" prefixes"))
		}
	}
	return errs
}

// prefixContainsPrefix reports whether one of prefixes contains all of r.
func prefixContainsPrefix(prefixes []netip.Prefix, r netip.Prefix) bool {
	for _, p := range prefixes {
		if p.Bits() <= r.Bits() && p.Contains(r.Addr()) {
			return true
		}
	}
	return false
}
