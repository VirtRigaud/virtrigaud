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
	"time"

	"google.golang.org/protobuf/proto"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/k8s"
	"github.com/projectbeskar/virtrigaud/internal/netcatalog"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
	"github.com/projectbeskar/virtrigaud/internal/scheduler"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// netGateWorld is a cloudhypervisor Provider in "infra" with a HostPool
// whose catalogue has entry "prod" (Access VLAN 120, MACOnly) granted to
// namespaces labelled team=a, and a tenant namespace "tenant" labelled
// labels.
func netGateWorld(t *testing.T, labels map[string]string, providerType infravirtrigaudiov1beta1.ProviderType) (*VirtualMachineReconciler, *infravirtrigaudiov1beta1.Provider) {
	t.Helper()
	prov := &infravirtrigaudiov1beta1.Provider{ObjectMeta: metav1.ObjectMeta{Name: "ch", Namespace: "infra", UID: "prov-uid"},
		Spec: infravirtrigaudiov1beta1.ProviderSpec{Type: providerType}}
	pool := &infravirtrigaudiov1beta1.HostPool{ObjectMeta: metav1.ObjectMeta{Name: "pool", Namespace: "infra"},
		Spec: infravirtrigaudiov1beta1.HostPoolSpec{ProviderRef: infravirtrigaudiov1beta1.LocalObjectReference{Name: "ch"},
			Networks: []infravirtrigaudiov1beta1.PoolNetworkRef{{Name: "prod", PhysicalNetwork: "datacenter",
				Segmentation: &infravirtrigaudiov1beta1.NetworkSegmentation{Mode: infravirtrigaudiov1beta1.NetworkSegmentationAccess, VLANID: ptr.To[int32](120)},
				MTU:          ptr.To[int32](9000), AntiSpoof: infravirtrigaudiov1beta1.NetworkAntiSpoofMACOnly,
				ConsumerNamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"team": "a"}}}}}}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "tenant", Labels: labels}}
	c := fake.NewClientBuilder().WithScheme(coverageTestScheme(t)).WithObjects(prov, pool, ns).Build()
	return &VirtualMachineReconciler{Client: c}, prov
}

func netGateVM() (*infravirtrigaudiov1beta1.VirtualMachine, []*infravirtrigaudiov1beta1.VMNetworkAttachment) {
	vm := &infravirtrigaudiov1beta1.VirtualMachine{ObjectMeta: metav1.ObjectMeta{Name: "vm", Namespace: "tenant"},
		Spec: infravirtrigaudiov1beta1.VirtualMachineSpec{Networks: []infravirtrigaudiov1beta1.VMNetworkRef{{Name: "eth0",
			NetworkRef: &infravirtrigaudiov1beta1.ObjectRef{Name: "prod-net"}}}}}
	att := &infravirtrigaudiov1beta1.VMNetworkAttachment{Spec: infravirtrigaudiov1beta1.VMNetworkAttachmentSpec{
		Network: infravirtrigaudiov1beta1.NetworkConfig{CloudHypervisor: &infravirtrigaudiov1beta1.CloudHypervisorNetworkConfig{
			CatalogEntry: "prod", MTU: ptr.To[int32](1500)}}}}
	return vm, []*infravirtrigaudiov1beta1.VMNetworkAttachment{att}
}

// TestResolveNetworkGate: a granted VM is authorised in a development build
// and refused (DevelopmentBuildRequired) in a release build; an ungranted
// one is refused in both; another Provider type is not gated at all.
func TestResolveNetworkGate(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name   string
		labels map[string]string
		typ    infravirtrigaudiov1beta1.ProviderType
		dev    string
		rel    string
	}{
		{"granted", map[string]string{"team": "a"}, infravirtrigaudiov1beta1.ProviderTypeCloudHypervisor,
			k8s.ReasonNetworkAuthorized, k8s.ReasonNetworkDevelopmentOnly},
		{"not granted", map[string]string{"team": "b"}, infravirtrigaudiov1beta1.ProviderTypeCloudHypervisor,
			k8s.ReasonNetworkNotGranted, k8s.ReasonNetworkDevelopmentOnly},
		{"libvirt Provider", map[string]string{"team": "a"}, infravirtrigaudiov1beta1.ProviderTypeLibvirt, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, prov := netGateWorld(t, tc.labels, tc.typ)
			vm, atts := netGateVM()
			g, err := r.resolveNetworkGate(ctx, vm, prov, atts)
			if err != nil {
				t.Fatal(err)
			}
			want := tc.rel
			if netcatalog.ActsOnCatalogue {
				want = tc.dev
			}
			if g.decision.Reason != want {
				t.Fatalf("reason = %q (%s), want %q", g.decision.Reason, g.decision.Message, want)
			}
			if g.authorized() != (want == "" || want == k8s.ReasonNetworkAuthorized) {
				t.Fatalf("authorized() = %v", g.authorized())
			}
			applyNetworkCondition(vm, g)
			c := meta.FindStatusCondition(vm.Status.Conditions, k8s.ConditionNetworkAuthorized)
			if (c == nil) != (want == "") {
				t.Fatalf("condition = %+v for reason %q", c, want)
			}
			auth := networkAuthorizationFor(g)
			if (auth != nil) != (want == k8s.ReasonNetworkAuthorized) {
				t.Fatalf("authorisation = %v for reason %q", auth, want)
			}
			if auth == nil {
				return
			}
			n := auth.GetNics()[0]
			if n.GetName() != "eth0" || n.GetPhysicalNetwork() != "datacenter" || n.GetAccessVlan() != 120 || n.GetMtu() != 9000 ||
				n.GetGuestMtu() != 1500 || n.GetAntiSpoof() != providerv1.AntiSpoofMode_ANTI_SPOOF_MODE_MAC_ONLY || len(n.GetMac()) != 0 {
				t.Fatalf("NIC authorisation = %v", n)
			}
			if got := requiredEntryLabels(auth); len(got) != 1 || got[0] != "entry.net.virtrigaud.io/prod" {
				t.Fatalf("required labels = %v", got)
			}
		})
	}
}

func TestAntiSpoofModeOf(t *testing.T) {
	for in, want := range map[string]providerv1.AntiSpoofMode{
		infravirtrigaudiov1beta1.NetworkAntiSpoofNone:    providerv1.AntiSpoofMode_ANTI_SPOOF_MODE_NONE,
		infravirtrigaudiov1beta1.NetworkAntiSpoofMACOnly: providerv1.AntiSpoofMode_ANTI_SPOOF_MODE_MAC_ONLY,
		infravirtrigaudiov1beta1.NetworkAntiSpoofStrict:  providerv1.AntiSpoofMode_ANTI_SPOOF_MODE_STRICT,
		"":      providerv1.AntiSpoofMode_ANTI_SPOOF_MODE_UNSPECIFIED,
		"Bogus": providerv1.AntiSpoofMode_ANTI_SPOOF_MODE_UNSPECIFIED,
	} {
		if got := antiSpoofModeOf(in); got != want {
			t.Errorf("antiSpoofModeOf(%q) = %v, want %v", in, got, want)
		}
	}
	if requiredEntryLabels(nil) != nil {
		t.Error("no authorisation requires labels")
	}
}

// TestAgentAnswerConditionMirrored: the scheduler matches entry labels only
// on a Host whose answer condition (its own copy of the name) is True.
func TestAgentAnswerConditionMirrored(t *testing.T) {
	if scheduler.ConditionAgentAnswerVerified != HostConditionAgentAnswer {
		t.Fatalf("scheduler condition %q, Host controller condition %q", scheduler.ConditionAgentAnswerVerified, HostConditionAgentAnswer)
	}
}

// TestResolveNetworkGate_StableAcrossProviderRecreate: the entry identity a
// placed VM records does not depend on the Provider object, so a Provider
// deleted and re-created under the same name (another UID) still authorises
// its placed VMs instead of making every one EntryChanged.
func TestResolveNetworkGate_StableAcrossProviderRecreate(t *testing.T) {
	if !netcatalog.ActsOnCatalogue {
		t.Skip("a release build does not act on the catalogue")
	}
	ctx := context.Background()
	r, prov := netGateWorld(t, map[string]string{"team": "a"}, infravirtrigaudiov1beta1.ProviderTypeCloudHypervisor)
	vm, atts := netGateVM()
	g, err := r.resolveNetworkGate(ctx, vm, prov, atts)
	if err != nil || !g.authorized() || len(g.decision.Record) != 1 {
		t.Fatalf("first resolution: %+v, %v", g.decision, err)
	}
	vm.Status.Networks = g.decision.Record
	vm.Status.ID = "placed"
	recreated := prov.DeepCopy()
	recreated.UID = "another-uid"
	g2, err := r.resolveNetworkGate(ctx, vm, recreated, atts)
	if err != nil {
		t.Fatal(err)
	}
	if g2.decision.Reason != k8s.ReasonNetworkAuthorized {
		t.Fatalf("after the Provider was re-created: %s (%s), want Authorized", g2.decision.Reason, g2.decision.Message)
	}
}

// TestStoredNetworkAuthorization: the redelivery gate reads the
// authorisation back from a stored Create or power request byte for byte.
func TestStoredNetworkAuthorization(t *testing.T) {
	auth := &providerv1.NetworkAuthorization{Version: 1, Nics: []*providerv1.NICAuthorization{{Name: "eth0", CatalogEntry: "prod",
		PhysicalNetwork: "datacenter", Mtu: 1500, GuestMtu: 1500, AntiSpoof: providerv1.AntiSpoofMode_ANTI_SPOOF_MODE_NONE}}}
	for kind, msg := range map[contracts.OperationKind]proto.Message{
		contracts.OperationKindCreate:  &providerv1.CreateRequest{Name: "vm", NetworkAuthorization: auth},
		contracts.OperationKindPowerOn: &providerv1.PowerRequest{Id: "vm", Op: providerv1.PowerOp_POWER_OP_ON, NetworkAuthorization: auth},
		contracts.OperationKindReboot:  &providerv1.PowerRequest{Id: "vm", Op: providerv1.PowerOp_POWER_OP_REBOOT},
	} {
		b, err := proto.MarshalOptions{Deterministic: true}.Marshal(msg)
		if err != nil {
			t.Fatal(err)
		}
		got, err := storedNetworkAuthorization(contracts.PreparedOperation{Kind: kind, RequestBytes: b})
		if err != nil {
			t.Fatalf("%s: %v", kind, err)
		}
		want := auth
		if kind == contracts.OperationKindReboot {
			want = nil
		}
		if !proto.Equal(got, want) {
			t.Fatalf("%s: stored authorisation %v, want %v", kind, got, want)
		}
	}
	if _, err := storedNetworkAuthorization(contracts.PreparedOperation{Kind: contracts.OperationKindPowerOn,
		RequestBytes: []byte{0xff, 0xff}}); err == nil {
		t.Fatal("undecodable request bytes are not an error")
	}
}

// TestHostNetworkRefusals: an agent's refusal holds that authorisation, for
// that VM on that host, for networkAgentRefusalHold; another authorisation,
// host or VM is not held.
func TestHostNetworkRefusals(t *testing.T) {
	var n hostNetworkRefusals
	prov := &infravirtrigaudiov1beta1.Provider{ObjectMeta: metav1.ObjectMeta{UID: "p"}}
	vm := &infravirtrigaudiov1beta1.VirtualMachine{ObjectMeta: metav1.ObjectMeta{UID: "v"}}
	other := &infravirtrigaudiov1beta1.VirtualMachine{ObjectMeta: metav1.ObjectMeta{UID: "w"}}
	auth := &providerv1.NetworkAuthorization{Version: 1, Nics: []*providerv1.NICAuthorization{{Name: "eth0", Mtu: 1500}}}
	changed := proto.CloneOf(auth)
	changed.Nics[0].Mtu = 9000
	labels := map[string]string{"entry.net.virtrigaud.io/e": "true"}
	now := time.Unix(1_000_000, 0)
	held := func(host string, vm *infravirtrigaudiov1beta1.VirtualMachine, auth *providerv1.NetworkAuthorization,
		at time.Time) bool {
		_, _, ok, _ := n.refused(prov, host, vm, auth, labels, at)
		return ok
	}
	if held("h", vm, auth, now) {
		t.Fatal("the zero value holds something")
	}
	n.remember(prov, "h", vm, auth, "not realisable", labels, true, now)
	why, until, ok, woke := n.refused(prov, "h", vm, auth, labels, now.Add(time.Minute))
	if !ok || woke || why != "not realisable" || !until.Equal(now.Add(networkAgentRefusalHold)) {
		t.Fatalf("refused = %q, %s, %v, %v", why, until, ok, woke)
	}
	for name, ok := range map[string]bool{
		"changed": held("h", vm, changed, now),
		"host":    held("h2", vm, auth, now),
		"vm":      held("h", other, auth, now),
		"expired": held("h", vm, auth, now.Add(networkAgentRefusalHold)),
	} {
		if ok {
			t.Errorf("%s: still held", name)
		}
	}
	// A refusal of an authorisation carrying the claimed MAC and addresses
	// is remembered for what was resolved: the gate asks with the resolved
	// authorisation (no claims).
	claimed := proto.CloneOf(auth)
	claimed.Nics[0].Mac = []byte{2, 1, 2, 3, 4, 5}
	claimed.Nics[0].Addresses = []*providerv1.AuthorizedAddress{{Ip: []byte{192, 0, 2, 10}, PrefixLen: 24}}
	n.remember(prov, "h3", vm, claimed, "refused", labels, true, now)
	if !held("h3", vm, auth, now) {
		t.Error("a refusal of the claimed authorisation is not found for the resolved one")
	}
	if len(claimed.Nics[0].Mac) == 0 {
		t.Error("remember changed the caller's authorisation")
	}
}

// TestHoldNetworkUnauthorized_ReplacesStaleBackoffReady: a Create held by
// the network gate after an attempt that was not performed does not leave
// Ready promising the next attempt after the backoff; another Ready is left
// as it is.
func TestHoldNetworkUnauthorized_ReplacesStaleBackoffReady(t *testing.T) {
	for _, tc := range []struct {
		reason      string
		wantReplace bool
	}{
		{k8s.ReasonOperationRetryBackoff, true},
		{k8s.ReasonOperationHostAtCapacity, true},
		{k8s.ReasonOperationOutcomeUnknown, false},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			vm := &infravirtrigaudiov1beta1.VirtualMachine{ObjectMeta: metav1.ObjectMeta{Name: "vm", Namespace: "tenant"}}
			k8s.SetReadyCondition(&vm.Status.Conditions, metav1.ConditionFalse, tc.reason,
				"Create attempt 1 was not performed (FailedClean); attempt 2 is sent in 30s", vm.Generation)
			c := fake.NewClientBuilder().WithScheme(coverageTestScheme(t)).WithObjects(vm).WithStatusSubresource(vm).Build()
			r := &VirtualMachineReconciler{Client: c}
			r.holdNetworkUnauthorized(t.Context(), vm, hostCannotEnforce("the agent of host h refused it"), false)
			ready := meta.FindStatusCondition(vm.Status.Conditions, k8s.ConditionReady)
			if tc.wantReplace {
				if ready.Reason != k8s.ReasonNetworkHostCannotEnforce || ready.Message != "Networks not authorised: the agent of host h refused it" {
					t.Fatalf("Ready = %s: %q", ready.Reason, ready.Message)
				}
				return
			}
			if ready.Reason != tc.reason {
				t.Fatalf("Ready reason %s was replaced by %s", tc.reason, ready.Reason)
			}
		})
	}
}

// TestHostNetworkRefusals_WakeOnReport:a remembered refusal is lifted
// before networkAgentRefusalHold when the host's verified report changes
// since the refusal, or stops covering the VM's entries and covers them
// again (the host may enforce now); the same report keeps it, and a refusal
// whose report was not read is lifted only by such a lapse.
func TestHostNetworkRefusals_WakeOnReport(t *testing.T) {
	prov := &infravirtrigaudiov1beta1.Provider{ObjectMeta: metav1.ObjectMeta{UID: "p"}}
	vm := &infravirtrigaudiov1beta1.VirtualMachine{ObjectMeta: metav1.ObjectMeta{UID: "v"}}
	auth := &providerv1.NetworkAuthorization{Version: 1, Nics: []*providerv1.NICAuthorization{{Name: "eth0", CatalogEntry: "e"}}}
	labels := map[string]string{"entry.net.virtrigaud.io/e": "true"}
	more := map[string]string{"entry.net.virtrigaud.io/e": "true", "cap.net.virtrigaud.io/phys.antispoof-ipv4": "true"}
	now := time.Unix(1_000_000, 0)
	at := now.Add(time.Minute)

	var n hostNetworkRefusals
	n.remember(prov, "h", vm, auth, "refused", labels, true, now)
	if _, _, ok, _ := n.refused(prov, "h", vm, auth, labels, at); !ok {
		t.Fatal("the same report lifts the refusal")
	}
	if _, _, ok, woke := n.refused(prov, "h", vm, auth, more, at); ok || !woke {
		t.Fatalf("a changed report keeps the refusal (ok %v, woke %v)", ok, woke)
	}
	if _, _, ok, woke := n.refused(prov, "h", vm, auth, labels, at); ok || woke {
		t.Fatalf("a lifted refusal is held again (ok %v, woke %v)", ok, woke)
	}

	// The report stops covering the entry, then covers it again with the
	// same labels as at the refusal.
	n.remember(prov, "h", vm, auth, "refused", labels, true, now)
	n.lapse(prov, "h", vm)
	if _, _, ok, woke := n.refused(prov, "h", vm, auth, labels, at); ok || !woke {
		t.Fatalf("a report that lapsed and came back keeps the refusal (ok %v, woke %v)", ok, woke)
	}

	// Unknown labels at the refusal: any report keeps it, a lapse lifts it.
	n.remember(prov, "h", vm, auth, "refused", nil, false, now)
	if _, _, ok, _ := n.refused(prov, "h", vm, auth, more, at); !ok {
		t.Fatal("a refusal whose report was not read is lifted by a report")
	}
	n.lapse(prov, "h", vm)
	if _, _, ok, _ := n.refused(prov, "h", vm, auth, labels, at); ok {
		t.Fatal("a lapse does not lift a refusal whose report was not read")
	}
	// A lapse of another VM or host lifts nothing.
	n.remember(prov, "h", vm, auth, "refused", labels, true, now)
	n.lapse(prov, "h2", vm)
	if _, _, ok, _ := n.refused(prov, "h", vm, auth, labels, at); !ok {
		t.Fatal("another host's lapse lifts the refusal")
	}
}

// TestApplyNetworkCondition_ReportsChange: a change of an existing
// condition is reported (one Warning event per transition depends on it),
// and the same decision again is not.
func TestApplyNetworkCondition_ReportsChange(t *testing.T) {
	vm := &infravirtrigaudiov1beta1.VirtualMachine{}
	authorized := networkGate{applies: true, decision: netcatalog.Decision{Catalogue: true, Reason: k8s.ReasonNetworkAuthorized}}
	if !applyNetworkCondition(vm, authorized) {
		t.Fatal("a new condition is not reported")
	}
	if applyNetworkCondition(vm, authorized) {
		t.Fatal("the same decision again is reported")
	}
	if !applyNetworkCondition(vm, hostCannotEnforce("no")) {
		t.Fatal("Authorized to HostCannotEnforce is not reported")
	}
	if applyNetworkCondition(vm, hostCannotEnforce("no")) {
		t.Fatal("the same refusal again is reported")
	}
}
