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
	"fmt"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/validation/field"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

// The HostPool validating webhook checks the network catalogue entries of
// spec.networks (items with physicalNetwork set) at the parse level the CRD
// cannot express portably: CIDR syntax and canonical form, IP family,
// overlapping prefixes and reserved items outside every prefix
// (ValidateNetworkCatalogEntry). It also repeats the CRD's entry shape rules,
// the namespace grant rules (ValidateNetworkCatalogSharing: no
// consumerNamespaceSelector on an entry of a segment that carries a Strict
// entry with ipv6 prefixes or entries of more than one antiSpoof mode) and
// the immutability of an entry's
// physicalNetwork, segmentation, mtu and antiSpoof
// (ValidateNetworkCatalogImmutable) so the refusal names the entry.
//
// It ratchets: on an update only the entries that are new or changed are
// checked (and, for the namespace grant rule, which depends on an entry's
// siblings, every entry whose violation the update would make new), so a
// HostPool stored before the webhook existed (or while it was
// not installed) can still have its finalizers, labels and status written,
// and can be deleted. Descriptive items (no physicalNetwork) are never
// checked. Its failurePolicy is Fail: a catalogue entry is never admitted
// unchecked.

// +kubebuilder:webhook:path=/validate-infra-virtrigaud-io-v1beta1-hostpool,mutating=false,failurePolicy=fail,sideEffects=None,groups=infra.virtrigaud.io,resources=hostpools,verbs=create;update,versions=v1beta1,name=vhostpool.kb.io,admissionReviewVersions=v1

// HostPoolValidator is the HostPool validating webhook. It never mutates the
// object.
// +kubebuilder:object:generate=false
type HostPoolValidator struct{}

// Compile-time assertion that HostPoolValidator satisfies the
// controller-runtime Validator contract.
var _ admission.Validator[*HostPool] = &HostPoolValidator{}

// SetupHostPoolWebhookWithManager registers the HostPool validating webhook.
// Callers register it whenever webhook serving is configured (see
// cmd/manager/main.go).
func SetupHostPoolWebhookWithManager(mgr ctrl.Manager) error {
	if err := ctrl.NewWebhookManagedBy(mgr, &HostPool{}).
		WithValidator(&HostPoolValidator{}).
		Complete(); err != nil {
		return fmt.Errorf("register the HostPool webhook: %w", err)
	}
	return nil
}

// ValidateCreate checks every catalogue entry of the new HostPool.
func (v *HostPoolValidator) ValidateCreate(_ context.Context, pool *HostPool) (admission.Warnings, error) {
	return nil, hostPoolInvalid(pool, ValidateHostPoolNetworks(nil, pool.Spec.Networks))
}

// ValidateUpdate checks the catalogue entries the update adds or changes, and
// refuses a change to an existing entry's physicalNetwork, segmentation, mtu
// or antiSpoof. An update that leaves spec.networks as it was is admitted.
func (v *HostPoolValidator) ValidateUpdate(_ context.Context, old, pool *HostPool) (admission.Warnings, error) {
	return nil, hostPoolInvalid(pool, ValidateHostPoolNetworks(old.Spec.Networks, pool.Spec.Networks))
}

// ValidateDelete always admits.
func (v *HostPoolValidator) ValidateDelete(_ context.Context, _ *HostPool) (admission.Warnings, error) {
	return nil, nil
}

// ValidateHostPoolNetworks checks the catalogue entries of a HostPool's
// spec.networks. oldNetworks is nil on create. On an update only items that
// are not present, unchanged, in oldNetworks are checked (ratcheting), and an
// existing entry's identity must not change. Catalogue entry names must be
// unique.
func ValidateHostPoolNetworks(oldNetworks, newNetworks []PoolNetworkRef) field.ErrorList {
	path := field.NewPath("spec", "networks")
	if oldNetworks != nil && equality.Semantic.DeepEqual(oldNetworks, newNetworks) {
		return nil
	}
	var errs field.ErrorList
	seen := make(map[string]int, len(newNetworks))
	for i := range newNetworks {
		n := &newNetworks[i]
		if !n.IsNetworkCatalogEntry() {
			continue
		}
		if j, dup := seen[n.Name]; dup {
			errs = append(errs, field.Duplicate(path.Index(i).Child("name"),
				fmt.Sprintf("%s (also spec.networks[%d]); catalogue entry names must be unique in spec.networks", n.Name, j)))
		} else {
			seen[n.Name] = i
		}
		if sharing := ValidateNetworkCatalogSharing(path.Index(i), newNetworks, n); len(sharing) != 0 &&
			!sharingRefusedBefore(oldNetworks, n) {
			errs = append(errs, sharing...)
		}
		if unchangedIn(oldNetworks, n) {
			continue
		}
		errs = append(errs, ValidateNetworkCatalogEntry(path.Index(i), n)...)
	}
	// A descriptive item that reuses a catalogue entry's name is a
	// duplicate too (the CRD rule counts every item of that name).
	for i := range newNetworks {
		n := &newNetworks[i]
		if j, isEntry := seen[n.Name]; isEntry && !n.IsNetworkCatalogEntry() {
			errs = append(errs, field.Duplicate(path.Index(i).Child("name"),
				fmt.Sprintf("%s (a catalogue entry, spec.networks[%d]); catalogue entry names must be unique in spec.networks", n.Name, j)))
		}
	}
	errs = append(errs, ValidateNetworkCatalogImmutable(path, oldNetworks, newNetworks)...)
	return errs
}

// sharingRefusedBefore reports whether n is unchanged in old and old
// already broke the namespace grant rule for it
// (ValidateNetworkCatalogSharing): a stored violation is ratcheted, but an
// update that makes one, by changing n or a sibling entry of its segment
// (adding ipv6 prefixes to a Strict entry, adding a Strict entry with ipv6
// prefixes or an entry of another antiSpoof mode, or moving an entry onto
// its segment), is refused.
func sharingRefusedBefore(old []PoolNetworkRef, n *PoolNetworkRef) bool {
	for i := range old {
		if equality.Semantic.DeepEqual(&old[i], n) {
			return len(ValidateNetworkCatalogSharing(nil, old, &old[i])) != 0
		}
	}
	return false
}

// unchangedIn reports whether old holds an item equal to n.
func unchangedIn(old []PoolNetworkRef, n *PoolNetworkRef) bool {
	for i := range old {
		if equality.Semantic.DeepEqual(&old[i], n) {
			return true
		}
	}
	return false
}

// hostPoolInvalid wraps errs as an Invalid error on pool, or returns nil.
func hostPoolInvalid(pool *HostPool, errs field.ErrorList) error {
	if len(errs) == 0 {
		return nil
	}
	return apierrors.NewInvalid(GroupVersion.WithKind("HostPool").GroupKind(), pool.Name, errs)
}
