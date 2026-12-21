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
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/k8s"
	"github.com/projectbeskar/virtrigaud/internal/netcatalog"
)

// strictGateWorld is a cloudhypervisor Provider in "infra" whose HostPool's
// catalogue entry "prod" is Strict with the given IPv6 prefixes (and an IPv4
// prefix), granted by its selector to namespaces labelled team=a, as stored
// before the HostPool admission rules refused such a selector (the fake
// client runs no CRD rule). Entry "sib" (MACOnly, granted to every
// namespace) is on the same segment (physical network and VLAN), and entry
// "other" (MACOnly, granted to every namespace) on another VLAN. Namespace
// "tenant" is labelled team=a.
func strictGateWorld(t *testing.T, v6 []string) (*VirtualMachineReconciler, *infravirtrigaudiov1beta1.Provider) {
	t.Helper()
	prov := &infravirtrigaudiov1beta1.Provider{ObjectMeta: metav1.ObjectMeta{Name: "ch", Namespace: "infra", UID: "prov-uid"},
		Spec: infravirtrigaudiov1beta1.ProviderSpec{Type: infravirtrigaudiov1beta1.ProviderTypeCloudHypervisor}}
	entry := infravirtrigaudiov1beta1.PoolNetworkRef{Name: "prod", PhysicalNetwork: "datacenter",
		Segmentation: &infravirtrigaudiov1beta1.NetworkSegmentation{Mode: infravirtrigaudiov1beta1.NetworkSegmentationAccess, VLANID: ptr.To[int32](120)},
		MTU:          ptr.To[int32](9000), AntiSpoof: infravirtrigaudiov1beta1.NetworkAntiSpoofStrict,
		IPv4:                      &infravirtrigaudiov1beta1.CatalogAddressPolicy{Prefixes: []string{"192.0.2.0/24"}},
		ConsumerNamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"team": "a"}}}
	if len(v6) > 0 {
		entry.IPv6 = &infravirtrigaudiov1beta1.CatalogAddressPolicy{Prefixes: v6}
	}
	macOnly := func(name string, vlan int32) infravirtrigaudiov1beta1.PoolNetworkRef {
		return infravirtrigaudiov1beta1.PoolNetworkRef{Name: name, PhysicalNetwork: "datacenter",
			Segmentation: &infravirtrigaudiov1beta1.NetworkSegmentation{Mode: infravirtrigaudiov1beta1.NetworkSegmentationAccess, VLANID: ptr.To(vlan)},
			MTU:          ptr.To[int32](1500), AntiSpoof: infravirtrigaudiov1beta1.NetworkAntiSpoofMACOnly,
			ConsumerNamespaceSelector: &metav1.LabelSelector{}}
	}
	pool := &infravirtrigaudiov1beta1.HostPool{ObjectMeta: metav1.ObjectMeta{Name: "pool", Namespace: "infra"},
		Spec: infravirtrigaudiov1beta1.HostPoolSpec{ProviderRef: infravirtrigaudiov1beta1.LocalObjectReference{Name: "ch"},
			Networks: []infravirtrigaudiov1beta1.PoolNetworkRef{entry, macOnly("sib", 120), macOnly("other", 121)}}}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "tenant", Labels: map[string]string{"team": "a"}}}
	c := fake.NewClientBuilder().WithScheme(coverageTestScheme(t)).WithObjects(prov, pool, ns).Build()
	return &VirtualMachineReconciler{Client: c}, prov
}

// TestResolveNetworkGate_SegmentSingleNamespace: on a stored HostPool whose
// selectors select a second namespace, that namespace's VM is refused
// (NetworkAuthorized False, SegmentSingleNamespace) and gets no
// authorisation, before and after it was placed, on an entry of a segment
// that carries a Strict entry with IPv6 prefixes (the Strict entry or its
// MACOnly sibling) or that mixes Strict and MACOnly (gratuitous ARP); a VM
// of the HostPool's namespace is authorised; a MACOnly entry alone on its
// segment is still shared.
func TestResolveNetworkGate_SegmentSingleNamespace(t *testing.T) {
	if !netcatalog.ActsOnCatalogue {
		t.Skip("release builds refuse every catalogue VM (DevelopmentBuildRequired)")
	}
	ctx := context.Background()
	for _, tc := range []struct {
		name   string
		v6     []string
		entry  string
		ns     string
		placed bool
		want   string
	}{
		{"second namespace", []string{"2001:db8::/64"}, "prod", "tenant", false, k8s.ReasonNetworkSegmentSingleNamespace},
		{"second namespace, already placed", []string{"2001:db8::/64"}, "prod", "tenant", true, k8s.ReasonNetworkSegmentSingleNamespace},
		{"second namespace, MACOnly sibling", []string{"2001:db8::/64"}, "sib", "tenant", false, k8s.ReasonNetworkSegmentSingleNamespace},
		{"second namespace, MACOnly sibling, already placed", []string{"2001:db8::/64"}, "sib", "tenant", true,
			k8s.ReasonNetworkSegmentSingleNamespace},
		{"second namespace, MACOnly on another VLAN", []string{"2001:db8::/64"}, "other", "tenant", false, k8s.ReasonNetworkAuthorized},
		{"the HostPool's namespace", []string{"2001:db8::/64"}, "prod", "infra", false, k8s.ReasonNetworkAuthorized},
		{"the HostPool's namespace, already placed", []string{"2001:db8::/64"}, "prod", "infra", true, k8s.ReasonNetworkAuthorized},
		{"the HostPool's namespace, MACOnly sibling", []string{"2001:db8::/64"}, "sib", "infra", false, k8s.ReasonNetworkAuthorized},
		// Gratuitous ARP: a MACOnly sibling of an IPv4-only Strict entry,
		// and the Strict entry itself (the segment mixes modes).
		{"second namespace, MACOnly sibling of an IPv4-only Strict entry", nil, "sib", "tenant", false,
			k8s.ReasonNetworkSegmentSingleNamespace},
		{"second namespace, IPv4-only Strict entry with a MACOnly sibling", nil, "prod", "tenant", false,
			k8s.ReasonNetworkSegmentSingleNamespace},
		{"second namespace, MACOnly alone on its segment", nil, "other", "tenant", false, k8s.ReasonNetworkAuthorized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, prov := strictGateWorld(t, tc.v6)
			vm, atts := netGateVM()
			vm.Namespace = tc.ns
			atts[0].Spec.Network.CloudHypervisor.CatalogEntry = tc.entry
			if tc.placed {
				vm.Status.ID = "vm-id"
			}
			g, err := r.resolveNetworkGate(ctx, vm, prov, atts)
			if err != nil {
				t.Fatal(err)
			}
			if g.decision.Reason != tc.want {
				t.Fatalf("reason = %q (%s), want %q", g.decision.Reason, g.decision.Message, tc.want)
			}
			refused := tc.want != k8s.ReasonNetworkAuthorized
			if g.authorized() == refused {
				t.Fatalf("authorized() = %v", g.authorized())
			}
			// Nothing is sent to a host for a refused VM.
			if auth := networkAuthorizationFor(g); (auth != nil) == refused {
				t.Fatalf("authorisation = %v for reason %q", auth, tc.want)
			}
			applyNetworkCondition(vm, g)
			c := meta.FindStatusCondition(vm.Status.Conditions, k8s.ConditionNetworkAuthorized)
			wantStatus := metav1.ConditionTrue
			if refused {
				wantStatus = metav1.ConditionFalse
			}
			if c == nil || c.Status != wantStatus || c.Reason != tc.want {
				t.Fatalf("condition = %+v", c)
			}
		})
	}
}
