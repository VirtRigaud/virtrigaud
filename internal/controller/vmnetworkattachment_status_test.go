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
	"encoding/json"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	fakeclient "sigs.k8s.io/controller-runtime/pkg/client/fake"

	infrav1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/netcatalog"
)

// attachmentWorld is a cloudhypervisor Provider "ch" in "infra" granting
// namespaces labelled tenant=yes, its HostPool with entry "prod" (physnet
// "secret-wire", VLAN 3999), a tenant namespace "team-a" (granted the
// entry when grant=yes) with attachment "prod-net" and a VM using it.
func attachmentWorld(t *testing.T, grantEntry bool, extra ...client.Object) (*VMNetworkAttachmentReconciler, client.Client) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := infrav1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	labels := map[string]string{"tenant": "yes"}
	if grantEntry {
		labels["grant"] = "yes"
	}
	entry := infrav1.PoolNetworkRef{Name: "prod", PhysicalNetwork: "secret-wire",
		Segmentation: &infrav1.NetworkSegmentation{Mode: infrav1.NetworkSegmentationAccess, VLANID: ptr.To[int32](3999)},
		MTU:          ptr.To[int32](1500), AntiSpoof: infrav1.NetworkAntiSpoofMACOnly,
		ConsumerNamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"grant": "yes"}}}
	objs := []client.Object{
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "team-a", Labels: labels}},
		&infrav1.Provider{ObjectMeta: metav1.ObjectMeta{Name: "ch", Namespace: "infra"},
			Spec: infrav1.ProviderSpec{Type: infrav1.ProviderTypeCloudHypervisor,
				ConsumerNamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"tenant": "yes"}}}},
		&infrav1.HostPool{ObjectMeta: metav1.ObjectMeta{Name: "pool", Namespace: "infra"},
			Spec: infrav1.HostPoolSpec{ProviderRef: infrav1.LocalObjectReference{Name: "ch"},
				Networks: []infrav1.PoolNetworkRef{entry}}},
		&infrav1.VMNetworkAttachment{ObjectMeta: metav1.ObjectMeta{Name: "prod-net", Namespace: "team-a", Generation: 3},
			Spec: infrav1.VMNetworkAttachmentSpec{Network: infrav1.NetworkConfig{
				CloudHypervisor: &infrav1.CloudHypervisorNetworkConfig{CatalogEntry: "prod"}}}},
		&infrav1.VirtualMachine{ObjectMeta: metav1.ObjectMeta{Name: "vm", Namespace: "team-a"},
			Spec: infrav1.VirtualMachineSpec{ProviderRef: infrav1.ObjectRef{Name: "ch", Namespace: "infra"},
				Networks: []infrav1.VMNetworkRef{{Name: "eth0", NetworkRef: &infrav1.ObjectRef{Name: "prod-net"}}}}},
	}
	objs = append(objs, extra...)
	c := fakeclient.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).
		WithStatusSubresource(&infrav1.VMNetworkAttachment{}).
		WithIndex(&infrav1.VirtualMachine{}, vmAttachmentIndex, vmAttachmentIndexValues).
		WithIndex(&infrav1.VirtualMachine{}, vmAttachmentProviderIndex, vmAttachmentProviderIndexValues).Build()
	return &VMNetworkAttachmentReconciler{Client: c, Scheme: scheme}, c
}

func reconcileAttachment(t *testing.T, r *VMNetworkAttachmentReconciler, c client.Client,
	name string) *infrav1.VMNetworkAttachment {
	t.Helper()
	key := types.NamespacedName{Namespace: "team-a", Name: name}
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatal(err)
	}
	att := &infrav1.VMNetworkAttachment{}
	if err := c.Get(context.Background(), key, att); err != nil {
		t.Fatal(err)
	}
	return att
}

// A granted entry: Ready, Granted on the Provider; a second reconcile
// writes nothing; nothing of the entry's wire is shown. A release build
// marks the attachment DevelopmentBuildRequired instead.
func TestAttachmentStatus_Granted(t *testing.T) {
	r, c := attachmentWorld(t, true)
	att := reconcileAttachment(t, r, c, "prod-net")
	cond := meta.FindStatusCondition(att.Status.Conditions, infrav1.VMNetworkAttachmentConditionValidated)
	if cond == nil || cond.ObservedGeneration != 3 || att.Status.ObservedGeneration != 3 {
		t.Fatalf("status = %+v", att.Status)
	}
	if !netcatalog.ActsOnCatalogue {
		if att.Status.Ready || att.Status.Phase != infrav1.NetworkAttachmentPhaseFailed ||
			cond.Reason != attachmentReasonDevelopmentOnly || att.Status.ProviderStatus != nil {
			t.Fatalf("release build status = %+v", att.Status)
		}
		return
	}
	want := infrav1.ProviderNetworkStatus{Available: true, ID: "prod", State: infrav1.AttachmentEntryGranted,
		Message: msgAttachmentGranted}
	if !att.Status.Ready || att.Status.Phase != infrav1.NetworkAttachmentPhaseReady ||
		att.Status.ProviderStatus["infra/ch"] != want || cond.Status != metav1.ConditionTrue {
		t.Fatalf("status = %+v", att.Status)
	}
	raw, _ := json.Marshal(att.Status)
	if strings.Contains(string(raw), "secret-wire") || strings.Contains(string(raw), "3999") {
		t.Fatalf("the status shows the entry's wire: %s", raw)
	}
	rv := att.ResourceVersion
	if again := reconcileAttachment(t, r, c, "prod-net"); again.ResourceVersion != rv {
		t.Fatal("a reconcile with nothing changed wrote the status")
	}
}

// States: not granted (entry or Provider), entry not found, entry invalid;
// an attachment no VM uses is Pending; one without a cloudHypervisor block
// is never written.
func TestAttachmentStatus_States(t *testing.T) {
	if !netcatalog.ActsOnCatalogue {
		t.Skip("a release build does not decide entry states")
	}
	r, c := attachmentWorld(t, false)
	att := reconcileAttachment(t, r, c, "prod-net")
	ps := att.Status.ProviderStatus["infra/ch"]
	if att.Status.Ready || att.Status.Phase != infrav1.NetworkAttachmentPhaseFailed || ps.Available ||
		ps.State != infrav1.AttachmentEntryNotGranted || ps.Message != msgAttachmentNotGranted {
		t.Fatalf("not granted = %+v", att.Status)
	}
	cond := meta.FindStatusCondition(att.Status.Conditions, infrav1.VMNetworkAttachmentConditionValidated)
	if cond.Reason != infrav1.AttachmentEntryNotGranted || strings.Contains(cond.Message, "secret-wire") {
		t.Fatalf("condition = %+v", cond)
	}

	// The Provider itself does not grant the namespace: NotGranted, never
	// a word about its catalogue.
	ns := &corev1.Namespace{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: "team-a"}, ns); err != nil {
		t.Fatal(err)
	}
	ns.Labels = map[string]string{"grant": "yes"}
	if err := c.Update(context.Background(), ns); err != nil {
		t.Fatal(err)
	}
	pool := &infrav1.HostPool{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "infra", Name: "pool"}, pool); err != nil {
		t.Fatal(err)
	}
	pool.Spec.Networks = nil
	if err := c.Update(context.Background(), pool); err != nil {
		t.Fatal(err)
	}
	att = reconcileAttachment(t, r, c, "prod-net")
	if s := att.Status.ProviderStatus["infra/ch"].State; s != infrav1.AttachmentEntryNotGranted {
		t.Fatalf("ungranted Provider: state %q", s)
	}
	ns.Labels = map[string]string{"grant": "yes", "tenant": "yes"}
	if err := c.Update(context.Background(), ns); err != nil {
		t.Fatal(err)
	}
	att = reconcileAttachment(t, r, c, "prod-net")
	if s := att.Status.ProviderStatus["infra/ch"].State; s != infrav1.AttachmentEntryNotFound {
		t.Fatalf("no entry: state %q", s)
	}
	pool.Spec.Networks = []infrav1.PoolNetworkRef{{Name: "prod", PhysicalNetwork: "secret-wire"}}
	if err := c.Update(context.Background(), pool); err != nil {
		t.Fatal(err)
	}
	att = reconcileAttachment(t, r, c, "prod-net")
	if s := att.Status.ProviderStatus["infra/ch"].State; s != infrav1.AttachmentEntryInvalid {
		t.Fatalf("invalid entry: state %q", s)
	}

	// Not used by any VM: Pending; no providerStatus.
	unused := &infrav1.VMNetworkAttachment{ObjectMeta: metav1.ObjectMeta{Name: "unused", Namespace: "team-a"},
		Spec: infrav1.VMNetworkAttachmentSpec{Network: infrav1.NetworkConfig{
			CloudHypervisor: &infrav1.CloudHypervisorNetworkConfig{CatalogEntry: "prod"}}}}
	plain := &infrav1.VMNetworkAttachment{ObjectMeta: metav1.ObjectMeta{Name: "plain", Namespace: "team-a"}}
	for _, o := range []client.Object{unused, plain} {
		if err := c.Create(context.Background(), o); err != nil {
			t.Fatal(err)
		}
	}
	att = reconcileAttachment(t, r, c, "unused")
	if att.Status.Phase != infrav1.NetworkAttachmentPhasePending || att.Status.ProviderStatus != nil {
		t.Fatalf("unused = %+v", att.Status)
	}
	att = reconcileAttachment(t, r, c, "plain")
	if !equality.Semantic.DeepEqual(att.Status, infrav1.VMNetworkAttachmentStatus{}) {
		t.Fatalf("an attachment without a cloudHypervisor block was written: %+v", att.Status)
	}
}

// An entry with antiSpoof None is never presented as isolation.
func TestAttachmentStatus_NoneSaysNoIsolation(t *testing.T) {
	st := &infrav1.VMNetworkAttachmentStatus{}
	applyAttachmentStatus(st, 1, "infra-only", []attachmentProviderState{{key: "infra/ch",
		state: infrav1.AttachmentEntryGranted, none: true}}, false, true)
	cond := meta.FindStatusCondition(st.Conditions, infrav1.VMNetworkAttachmentConditionValidated)
	for _, msg := range []string{st.ProviderStatus["infra/ch"].Message, cond.Message} {
		if !strings.Contains(msg, "antiSpoof is None: no anti-spoofing and no isolation") {
			t.Fatalf("message %q", msg)
		}
	}
}

// A namespace learns nothing of a Provider that does not grant it, not even
// its type: a non-granting Provider is NotGranted whatever its type (or
// whether it exists); a granting Provider of another type is left out.
func TestAttachmentStatus_ProviderTypeNotLeaked(t *testing.T) {
	if !netcatalog.ActsOnCatalogue {
		t.Skip("a release build does not decide entry states")
	}
	vmOn := func(name, ns, provider string) *infrav1.VirtualMachine {
		return &infrav1.VirtualMachine{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "team-a"},
			Spec: infrav1.VirtualMachineSpec{ProviderRef: infrav1.ObjectRef{Name: provider, Namespace: ns},
				Networks: []infrav1.VMNetworkRef{{Name: "eth0", NetworkRef: &infrav1.ObjectRef{Name: "prod-net"}}}}}
	}
	r, c := attachmentWorld(t, true,
		&infrav1.Provider{ObjectMeta: metav1.ObjectMeta{Name: "vs-private", Namespace: "other"},
			Spec: infrav1.ProviderSpec{Type: infrav1.ProviderTypeVSphere}},
		&infrav1.Provider{ObjectMeta: metav1.ObjectMeta{Name: "vs-shared", Namespace: "infra"},
			Spec: infrav1.ProviderSpec{Type: infrav1.ProviderTypeVSphere,
				ConsumerNamespaceSelector: &metav1.LabelSelector{}}},
		vmOn("vm-private", "other", "vs-private"), vmOn("vm-shared", "infra", "vs-shared"),
		vmOn("vm-missing", "other", "nope"))
	att := reconcileAttachment(t, r, c, "prod-net")
	ps := att.Status.ProviderStatus
	for _, k := range []string{"other/vs-private", "other/nope"} {
		if ps[k].State != infrav1.AttachmentEntryNotGranted || ps[k].Message != msgAttachmentNotGranted {
			t.Fatalf("%s = %+v", k, ps[k])
		}
	}
	if _, ok := ps["infra/vs-shared"]; ok || ps["infra/ch"].State != infrav1.AttachmentEntryGranted {
		t.Fatalf("providerStatus = %+v", ps)
	}
}

// A truncated Provider list is never Ready.
func TestAttachmentStatus_TruncatedNotReady(t *testing.T) {
	st := &infrav1.VMNetworkAttachmentStatus{}
	applyAttachmentStatus(st, 1, "prod", []attachmentProviderState{{key: "infra/ch",
		state: infrav1.AttachmentEntryGranted}}, true, true)
	cond := meta.FindStatusCondition(st.Conditions, infrav1.VMNetworkAttachmentConditionValidated)
	if st.Ready || st.Phase != infrav1.NetworkAttachmentPhasePending || cond.Status != metav1.ConditionUnknown ||
		cond.Reason != attachmentReasonTooManyProviders {
		t.Fatalf("status = %+v", st)
	}
}
