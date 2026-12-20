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
)

// strictShared is a Strict entry with the given policies, granted to the
// namespaces labelled team=a.
func strictShared(name string, v4, v6 *CatalogAddressPolicy) PoolNetworkRef {
	e := catalogEntry(name, v4, v6)
	e.AntiSpoof = NetworkAntiSpoofStrict
	e.ConsumerNamespaceSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"team": "a"}}
	return e
}

// A Strict entry with ipv6 prefixes may not carry a
// consumerNamespaceSelector (Strict does not bind IPv6 link-local addresses
// to the NIC); an IPv4-only Strict entry, a Strict IPv6 entry without a
// selector and a shared MACOnly IPv6 entry are unaffected.
func TestValidateNetworkCatalogSharing(t *testing.T) {
	v4 := v4Policy([]string{"192.0.2.0/24"})
	v6 := v6Policy([]string{"2001:db8::/64"})
	cases := []struct {
		name    string
		entry   PoolNetworkRef
		refused bool
	}{
		{"strict dual stack, shared", strictShared("a", v4, v6), true},
		{"strict ipv6 only, shared with every namespace", func() PoolNetworkRef {
			e := strictShared("a", nil, v6)
			e.ConsumerNamespaceSelector = &metav1.LabelSelector{}
			return e
		}(), true},
		{"strict ipv4 only, shared", strictShared("a", v4, nil), false},
		{"strict ipv4, empty ipv6 policy, shared", strictShared("a", v4, &CatalogAddressPolicy{}), false},
		{"strict dual stack, own namespace only", func() PoolNetworkRef {
			e := strictShared("a", v4, v6)
			e.ConsumerNamespaceSelector = nil
			return e
		}(), false},
		{"macOnly ipv6, shared", func() PoolNetworkRef {
			e := catalogEntry("a", nil, v6)
			e.ConsumerNamespaceSelector = &metav1.LabelSelector{}
			return e
		}(), false},
		{"descriptive item", PoolNetworkRef{Name: "br0"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			errs := ValidateNetworkCatalogSharing(field.NewPath("e"), &tc.entry)
			if tc.refused != errorsMention(errs, "e.consumerNamespaceSelector", "may not be granted to other namespaces") {
				t.Fatalf("refused = %v, got %v", tc.refused, errs)
			}
			if !tc.refused && len(errs) != 0 {
				t.Fatalf("unexpected errors %v", errs)
			}
		})
	}
}

// The webhook refuses a new or changed shared Strict IPv6 entry, and
// ratchets a stored one: an update that leaves it unchanged is admitted, so
// the HostPool's finalizers and status can still be written.
func TestHostPoolWebhook_StrictIPv6Sharing(t *testing.T) {
	ctx := context.Background()
	v := &HostPoolValidator{}
	pool := func(networks ...PoolNetworkRef) *HostPool {
		return &HostPool{ObjectMeta: metav1.ObjectMeta{Name: "pool", Namespace: "ns"}, Spec: HostPoolSpec{Networks: networks}}
	}
	v4 := v4Policy([]string{"192.0.2.0/24"})
	v6 := v6Policy([]string{"2001:db8::/64"})
	shared := strictShared("dual", v4, v6)

	_, err := v.ValidateCreate(ctx, pool(shared))
	if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "spec.networks[0].consumerNamespaceSelector") {
		t.Fatalf("create with a shared Strict IPv6 entry: want Invalid naming the selector, got %v", err)
	}
	if _, err := v.ValidateCreate(ctx, pool(strictShared("v4", v4, nil))); err != nil {
		t.Fatalf("create with a shared IPv4-only Strict entry: %v", err)
	}
	own := shared
	own.ConsumerNamespaceSelector = nil
	if _, err := v.ValidateCreate(ctx, pool(own)); err != nil {
		t.Fatalf("create with a Strict IPv6 entry of the HostPool's namespace: %v", err)
	}

	// Adding ipv6 prefixes to a shared IPv4-only Strict entry, or a
	// selector to a Strict IPv6 entry, is refused.
	if _, err := v.ValidateUpdate(ctx, pool(strictShared("dual", v4, nil)), pool(shared)); !apierrors.IsInvalid(err) {
		t.Fatalf("adding ipv6 prefixes to a shared Strict entry: want Invalid, got %v", err)
	}
	if _, err := v.ValidateUpdate(ctx, pool(own), pool(shared)); !apierrors.IsInvalid(err) {
		t.Fatalf("sharing a Strict IPv6 entry: want Invalid, got %v", err)
	}

	// Ratcheting: a stored shared entry does not block an unrelated update,
	// and removing its selector is admitted.
	stored := pool(shared)
	updated := stored.DeepCopy()
	updated.Finalizers = []string{"x"}
	if _, err := v.ValidateUpdate(ctx, stored, updated); err != nil {
		t.Fatalf("metadata-only update of a stored shared entry: %v", err)
	}
	if _, err := v.ValidateUpdate(ctx, stored, pool(own)); err != nil {
		t.Fatalf("removing the selector of a stored shared entry: %v", err)
	}
}
