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
	"context"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/utils/ptr"
)

// strictShared is a Strict entry on VLAN 120 of "datacenter" with the
// given policies, granted to the namespaces labelled team=a.
func strictShared(name string, v4, v6 *CatalogAddressPolicy) PoolNetworkRef {
	e := catalogEntry(name, v4, v6)
	e.AntiSpoof = NetworkAntiSpoofStrict
	e.ConsumerNamespaceSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"team": "a"}}
	return e
}

// unshared is e without its selector.
func unshared(e PoolNetworkRef) PoolNetworkRef {
	e.ConsumerNamespaceSelector = nil
	return e
}

// onVLAN is e moved to access VLAN vlan.
func onVLAN(e PoolNetworkRef, vlan int32) PoolNetworkRef {
	e.Segmentation = &NetworkSegmentation{Mode: NetworkSegmentationAccess, VLANID: ptr.To(vlan)}
	return e
}

// sharedMAC is a MACOnly entry on VLAN 120 of "datacenter" granted to every
// namespace.
func sharedMAC(name string) PoolNetworkRef {
	e := catalogEntry(name, nil, nil)
	e.ConsumerNamespaceSelector = &metav1.LabelSelector{}
	return e
}

// On a segment (physicalNetwork and segmentation) that carries a Strict
// entry with ipv6 prefixes, or that holds entries of more than one
// antiSpoof mode, no entry may carry a consumerNamespaceSelector. Entries
// on other segments, and segments whose entries are all IPv4-only Strict
// (or all MACOnly), are unaffected.
func TestValidateNetworkCatalogSharing(t *testing.T) {
	v4 := v4Policy([]string{"192.0.2.0/24"})
	v6 := v6Policy([]string{"2001:db8::/64"})
	infraV6 := unshared(strictShared("infra-v6", nil, v6))
	cases := []struct {
		name     string
		networks []PoolNetworkRef
		refused  bool
	}{
		{"strict dual stack, shared", []PoolNetworkRef{strictShared("a", v4, v6)}, true},
		{"strict ipv6 only, shared with every namespace", []PoolNetworkRef{func() PoolNetworkRef {
			e := strictShared("a", nil, v6)
			e.ConsumerNamespaceSelector = &metav1.LabelSelector{}
			return e
		}()}, true},
		{"ipv4-only strict sibling of a strict ipv6 entry", []PoolNetworkRef{strictShared("a", v4, nil), infraV6}, true},
		{"macOnly sibling of a strict ipv6 entry", []PoolNetworkRef{sharedMAC("a"), infraV6}, true},
		{"macOnly sibling with another mtu", []PoolNetworkRef{func() PoolNetworkRef {
			e := sharedMAC("a")
			e.MTU = ptr.To[int32](9000)
			return e
		}(), infraV6}, true},
		{"macOnly on another vlan of the physical network", []PoolNetworkRef{onVLAN(sharedMAC("a"), 121), infraV6}, false},
		{"macOnly on another physical network", []PoolNetworkRef{func() PoolNetworkRef {
			e := sharedMAC("a")
			e.PhysicalNetwork = "storage"
			return e
		}(), infraV6}, false},
		// Gratuitous ARP: MACOnly binds no IP address, so a MACOnly sibling
		// makes the segment unsharable, for both entries.
		{"strict ipv4 only next to a shared macOnly", []PoolNetworkRef{strictShared("a", v4, nil), sharedMAC("b")}, true},
		{"macOnly next to a strict ipv4-only entry", []PoolNetworkRef{sharedMAC("a"), strictShared("b", v4, nil)}, true},
		{"macOnly next to an unshared strict ipv4-only entry", []PoolNetworkRef{sharedMAC("a"), unshared(strictShared("b", v4, nil))}, true},
		{"two strict ipv4-only entries, shared", []PoolNetworkRef{strictShared("a", v4, nil),
			strictShared("b", v4Policy([]string{"198.51.100.0/24"}), nil)}, false},
		{"two macOnly entries, shared (no inter-tenant protection, not refused)", []PoolNetworkRef{sharedMAC("a"), sharedMAC("b")}, false},
		{"strict ipv4 only, shared, macOnly on another vlan", []PoolNetworkRef{strictShared("a", v4, nil), onVLAN(sharedMAC("b"), 121)}, false},
		{"strict ipv4, empty ipv6 policy, shared", []PoolNetworkRef{strictShared("a", v4, &CatalogAddressPolicy{})}, false},
		{"strict dual stack, own namespace only", []PoolNetworkRef{unshared(strictShared("a", v4, v6))}, false},
		{"macOnly ipv6 policy, shared", []PoolNetworkRef{func() PoolNetworkRef {
			e := catalogEntry("a", nil, v6)
			e.ConsumerNamespaceSelector = &metav1.LabelSelector{}
			return e
		}()}, false},
		{"descriptive item", []PoolNetworkRef{{Name: "br0"}, infraV6}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			errs := ValidateNetworkCatalogSharing(field.NewPath("e"), tc.networks, &tc.networks[0])
			if tc.refused != errorsMention(errs, "e.consumerNamespaceSelector", "may not be granted to other namespaces") {
				t.Fatalf("refused = %v, got %v", tc.refused, errs)
			}
			if !tc.refused && len(errs) != 0 {
				t.Fatalf("unexpected errors %v", errs)
			}
		})
	}
	// The Strict IPv6 entry without a selector is never refused itself.
	if errs := ValidateNetworkCatalogSharing(nil, []PoolNetworkRef{sharedMAC("a"), infraV6}, &infraV6); len(errs) != 0 {
		t.Fatalf("the Strict IPv6 entry without a selector: %v", errs)
	}
}

// The webhook refuses a new or changed sharing violation on a segment,
// including one an update makes on an unchanged sibling, and ratchets a
// stored one: an update that leaves it as it was is admitted, so the
// HostPool's finalizers and status (and other entries) can still be
// written.
func TestHostPoolWebhook_StrictIPv6Sharing(t *testing.T) {
	ctx := context.Background()
	v := &HostPoolValidator{}
	pool := func(networks ...PoolNetworkRef) *HostPool {
		return &HostPool{ObjectMeta: metav1.ObjectMeta{Name: "pool", Namespace: "ns"}, Spec: HostPoolSpec{Networks: networks}}
	}
	v4 := v4Policy([]string{"192.0.2.0/24"})
	v6 := v6Policy([]string{"2001:db8::/64"})
	shared := strictShared("dual", v4, v6)
	own := unshared(shared)
	tenantV4 := strictShared("tenant-v4", v4Policy([]string{"198.51.100.0/24"}), nil)
	mac := sharedMAC("tenant-mac")

	_, err := v.ValidateCreate(ctx, pool(shared))
	if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "spec.networks[0].consumerNamespaceSelector") {
		t.Fatalf("create with a shared Strict IPv6 entry: want Invalid naming the selector, got %v", err)
	}
	_, err = v.ValidateCreate(ctx, pool(own, tenantV4, mac))
	if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "spec.networks[1].consumerNamespaceSelector") ||
		!strings.Contains(err.Error(), "spec.networks[2].consumerNamespaceSelector") || strings.Contains(err.Error(), "spec.networks[0]") {
		t.Fatalf("create with shared siblings of a Strict IPv6 entry: want Invalid naming both siblings, got %v", err)
	}
	_, err = v.ValidateCreate(ctx, pool(tenantV4, mac))
	if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "spec.networks[0].consumerNamespaceSelector") ||
		!strings.Contains(err.Error(), "spec.networks[1].consumerNamespaceSelector") {
		t.Fatalf("create with a shared IPv4-only Strict and MACOnly entry on one segment: want Invalid naming both, got %v", err)
	}
	if _, err := v.ValidateCreate(ctx, pool(tenantV4, strictShared("tenant-v4b", v4Policy([]string{"203.0.113.0/24"}), nil))); err != nil {
		t.Fatalf("create with two shared IPv4-only Strict entries on one segment: %v", err)
	}
	if _, err := v.ValidateCreate(ctx, pool(mac, sharedMAC("tenant-mac-b"))); err != nil {
		t.Fatalf("create with two shared MACOnly entries on one segment: %v", err)
	}
	// Adding a MACOnly entry next to an unchanged shared IPv4-only Strict
	// one is refused.
	if _, err := v.ValidateUpdate(ctx, pool(tenantV4), pool(tenantV4, unshared(mac))); !apierrors.IsInvalid(err) ||
		!strings.Contains(err.Error(), "spec.networks[0].consumerNamespaceSelector") {
		t.Fatalf("adding a MACOnly entry next to a shared Strict one: want Invalid naming it, got %v", err)
	}
	if _, err := v.ValidateCreate(ctx, pool(own, onVLAN(tenantV4, 121), onVLAN(mac, 122))); err != nil {
		t.Fatalf("create with shared entries on other segments: %v", err)
	}

	// An update that makes a violation is refused, also when it changes
	// only the sibling: ipv6 prefixes added to a shared Strict entry, a
	// Strict IPv6 entry added next to shared ones, a selector added.
	if _, err := v.ValidateUpdate(ctx, pool(strictShared("dual", v4, nil)), pool(shared)); !apierrors.IsInvalid(err) {
		t.Fatalf("adding ipv6 prefixes to a shared Strict entry: want Invalid, got %v", err)
	}
	// The sibling is an IPv4-only Strict entry: the old segment (all
	// IPv4-only Strict) is sharable, so the violation is new. (A MACOnly
	// sibling would already break the rule before the update, next to a
	// Strict entry, and be ratcheted.)
	ownV4 := unshared(strictShared("dual", v4, nil))
	if _, err := v.ValidateUpdate(ctx, pool(ownV4, tenantV4), pool(own, tenantV4)); !apierrors.IsInvalid(err) ||
		!strings.Contains(err.Error(), "spec.networks[1].consumerNamespaceSelector") {
		t.Fatalf("adding ipv6 prefixes next to an unchanged shared Strict IPv4 sibling: want Invalid naming it, got %v", err)
	}
	if _, err := v.ValidateUpdate(ctx, pool(ownV4, mac), pool(own, mac)); err != nil {
		t.Fatalf("a stored mixed-mode violation is ratcheted across an update of its sibling: %v", err)
	}
	if _, err := v.ValidateUpdate(ctx, pool(mac), pool(mac, own)); !apierrors.IsInvalid(err) {
		t.Fatalf("adding a Strict IPv6 entry next to a shared MACOnly one: want Invalid, got %v", err)
	}
	if _, err := v.ValidateUpdate(ctx, pool(own), pool(shared)); !apierrors.IsInvalid(err) {
		t.Fatalf("sharing a Strict IPv6 entry: want Invalid, got %v", err)
	}

	// Ratcheting: a stored violation does not block an unrelated update,
	// and removing the selector is admitted.
	stored := pool(own, mac)
	updated := stored.DeepCopy()
	updated.Finalizers = []string{"x"}
	if _, err := v.ValidateUpdate(ctx, stored, updated); err != nil {
		t.Fatalf("metadata-only update of a stored violation: %v", err)
	}
	other := onVLAN(sharedMAC("other"), 130)
	if _, err := v.ValidateUpdate(ctx, stored, pool(own, mac, other)); err != nil {
		t.Fatalf("adding an unrelated entry next to a stored violation: %v", err)
	}
	if _, err := v.ValidateUpdate(ctx, stored, pool(own, unshared(mac))); err != nil {
		t.Fatalf("removing the sibling's selector: %v", err)
	}
	if _, err := v.ValidateUpdate(ctx, pool(shared), pool(own)); err != nil {
		t.Fatalf("removing the selector of a stored shared entry: %v", err)
	}
}
