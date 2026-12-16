//go:build virtrigaud_dev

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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/k8s"
	"github.com/projectbeskar/virtrigaud/internal/netcatalog"
	"github.com/projectbeskar/virtrigaud/internal/netclaim"
	"github.com/projectbeskar/virtrigaud/internal/netmac"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
	"github.com/projectbeskar/virtrigaud/test/conformance/clustered/fake"
)

// These specs run a Cloud Hypervisor VM with two NICs on two catalogue
// entries of two physical networks end to end (development build): the
// netEnv world plus a second entry, "storage", on its own physical network
// (untagged, MTU 9000), referenced by a second attachment of the tenant.

const (
	multiNICEntry   = "storage"
	multiNICPhysnet = "storage-net"
	// multiNICGrantLabel grants the tenant the storage entry (a label of
	// its own, so one NIC's grant can be withheld alone).
	multiNICGrantLabel = "virtrigaud.io/test-storage"
)

// storageEntry is the second catalogue entry: untagged, MTU 9000, MACOnly,
// granted to namespaces labelled multiNICGrantLabel=yes.
func storageEntry() infravirtrigaudiov1beta1.PoolNetworkRef {
	return infravirtrigaudiov1beta1.PoolNetworkRef{Name: multiNICEntry, PhysicalNetwork: multiNICPhysnet,
		Segmentation: &infravirtrigaudiov1beta1.NetworkSegmentation{Mode: infravirtrigaudiov1beta1.NetworkSegmentationUntagged},
		MTU:          ptr.To[int32](9000), AntiSpoof: infravirtrigaudiov1beta1.NetworkAntiSpoofMACOnly,
		ConsumerNamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{multiNICGrantLabel: "yes"}}}
}

// newMultiNICEnv is a netEnv whose HostPool has the prod and storage
// entries, whose tenant has the storage-net attachment and is granted prod
// (and storage when storageGranted), and whose host reports both entries.
func newMultiNICEnv(ctx context.Context, storageGranted bool, extra ...fake.Option) *netEnv {
	e := newNetEnvWith(ctx, true, true, extra...)
	e.setCatalogue(ctx, catalogueEntry(120), storageEntry())
	Expect(k8sClient.Create(ctx, &infravirtrigaudiov1beta1.VMNetworkAttachment{
		ObjectMeta: metav1.ObjectMeta{Name: "storage-net", Namespace: e.tenant},
		Spec: infravirtrigaudiov1beta1.VMNetworkAttachmentSpec{Network: infravirtrigaudiov1beta1.NetworkConfig{
			CloudHypervisor: &infravirtrigaudiov1beta1.CloudHypervisorNetworkConfig{CatalogEntry: multiNICEntry}}},
	})).To(Succeed())
	if storageGranted {
		e.setNamespaceLabel(ctx, multiNICGrantLabel, true)
	}
	e.setReportedEntries(ctx, netEnvEntry, multiNICEntry)
	return e
}

// setNamespaceLabel sets or removes label=yes on the tenant namespace.
func (e *netEnv) setNamespaceLabel(ctx context.Context, label string, set bool) {
	Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
		ns := &corev1.Namespace{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: e.tenant}, ns)).To(Succeed())
		if set {
			ns.Labels[label] = "yes"
		} else {
			delete(ns.Labels, label)
		}
		return k8sClient.Update(ctx, ns)
	})).To(Succeed())
}

// setReportedEntries sets host-a's verified reportedLabels to exactly the
// entry labels of entries, as an agent that realises several NICs reports
// them.
func (e *netEnv) setReportedEntries(ctx context.Context, entries ...string) {
	e.setReportedLabels(ctx, true, entries...)
}

// setReportedLabels sets host-a's verified reportedLabels to exactly the
// entry labels of entries, and the multi-NIC label when multiNIC.
func (e *netEnv) setReportedLabels(ctx context.Context, multiNIC bool, entries ...string) {
	Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
		h := &infravirtrigaudiov1beta1.Host{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: e.ns, Name: "host-a"}, h)).To(Succeed())
		h.Status.ReportedLabels = map[string]string{}
		if multiNIC {
			h.Status.ReportedLabels[netcatalog.LabelMultiNIC] = netcatalog.LabelValueTrue
		}
		for _, en := range entries {
			h.Status.ReportedLabels[netcatalog.EntryLabel(en)] = netcatalog.LabelValueTrue
		}
		meta.SetStatusCondition(&h.Status.Conditions, metav1.Condition{Type: HostConditionAgentAnswer,
			Status: metav1.ConditionTrue, Reason: "Verified", Message: "verified"})
		return k8sClient.Status().Update(ctx, h)
	})).To(Succeed())
}

// createTwoNICVM creates a tenant VM with eth0 on prod and eth1 on storage.
func (e *netEnv) createTwoNICVM(ctx context.Context, name string, power infravirtrigaudiov1beta1.PowerState) client.ObjectKey {
	vm := &infravirtrigaudiov1beta1.VirtualMachine{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: e.tenant},
		Spec: infravirtrigaudiov1beta1.VirtualMachineSpec{
			ProviderRef: infravirtrigaudiov1beta1.ObjectRef{Name: e.provider.Name, Namespace: e.ns},
			ClassRef:    infravirtrigaudiov1beta1.ObjectRef{Name: "small"},
			ImageRef:    &infravirtrigaudiov1beta1.ObjectRef{Name: "test-image"},
			PowerState:  power,
			Networks: []infravirtrigaudiov1beta1.VMNetworkRef{
				{Name: "eth0", NetworkRef: &infravirtrigaudiov1beta1.ObjectRef{Name: "prod-net"}},
				{Name: "eth1", NetworkRef: &infravirtrigaudiov1beta1.ObjectRef{Name: "storage-net"}},
			},
		},
	}
	Expect(k8sClient.Create(ctx, vm)).To(Succeed())
	return client.ObjectKeyFromObject(vm)
}

// twoNICReport is what the fake host signs about a two-NIC VM: both NICs
// active (while running) and enforcing MACOnly, with their derived MACs.
func twoNICReport(uid string, running bool) []*providerv1.NICState {
	var out []*providerv1.NICState
	for i := range 2 {
		name := netcatalog.DerivedNICName(i)
		n := &providerv1.NICState{Name: name, Mac: netmac.Derive(uid, name, 0), Active: running,
			Enforced: providerv1.EnforcedAntiSpoof_ENFORCED_ANTI_SPOOF_MAC_ONLY}
		if i == 0 {
			n.AccessVlan = 120 // the first NIC's entry is on access VLAN 120, the second's untagged
		}
		out = append(out, n)
	}
	return out
}

var _ = Describe("Cloud Hypervisor VMs with several NICs (envtest, development build)", func() {
	ctx := context.Background()

	It("places a two-NIC VM only on a host that reports both entries, and authorises both NICs in order", func() {
		e := newMultiNICEnv(ctx, true)
		e.setReportedEntries(ctx, netEnvEntry) // the host can realise prod only
		e.startManager(ctx, nil)
		key := e.createTwoNICVM(ctx, "two-nics", infravirtrigaudiov1beta1.PowerStateOff)
		Consistently(func(g Gomega) {
			g.Expect(e.called(providerv1.Provider_Create_FullMethodName)).To(BeZero(), "nothing is sent")
			vm := getIdentityVM(ctx, g, key)
			g.Expect(vm.Status.Placement == nil || (vm.Status.Placement.PendingHost == "" && vm.Status.Placement.Host == "")).
				To(BeTrue(), "not placed on a host that lacks one NIC's entry")
		}, "3s", "200ms").Should(Succeed())

		e.setReportedEntries(ctx, netEnvEntry, multiNICEntry)
		vm := e.waitCreated(ctx, key)
		Expect(meta.FindStatusCondition(vm.Status.Conditions, k8s.ConditionNetworkAuthorized).Reason).
			To(Equal(k8s.ReasonNetworkAuthorized))
		Expect(vm.Status.Networks).To(HaveLen(2))
		Expect(vm.Status.Networks[0].Name).To(Equal("eth0"))
		Expect(vm.Status.Networks[0].CatalogEntry).To(Equal(netEnvEntry))
		Expect(vm.Status.Networks[1].Name).To(Equal("eth1"))
		Expect(vm.Status.Networks[1].CatalogEntry).To(Equal(multiNICEntry))
		Expect(vm.Status.Networks[0].EntryIdentity).NotTo(Equal(vm.Status.Networks[1].EntryIdentity))

		auths := e.netAuthsOf(providerv1.Provider_Create_FullMethodName)
		Expect(auths).To(HaveLen(1))
		nics := auths[0].GetNics()
		Expect(nics).To(HaveLen(2))
		Expect(nics[0].GetName()).To(Equal("eth0"))
		Expect(nics[0].GetPhysicalNetwork()).To(Equal(netEnvPhysnet))
		Expect(nics[0].GetAccessVlan()).To(Equal(uint32(120)))
		Expect(nics[0].GetMtu()).To(Equal(uint32(1500)))
		Expect(nics[1].GetName()).To(Equal("eth1"))
		Expect(nics[1].GetCatalogEntry()).To(Equal(multiNICEntry))
		Expect(nics[1].GetPhysicalNetwork()).To(Equal(multiNICPhysnet))
		Expect(nics[1].GetAccessVlan()).To(BeZero())
		Expect(nics[1].GetMtu()).To(Equal(uint32(9000)))
		Expect(nics[1].GetAntiSpoof()).To(Equal(providerv1.AntiSpoofMode_ANTI_SPOOF_MODE_MAC_ONLY))
	})

	It("does not place a two-NIC VM on a host whose agent does not realise several NICs", func() {
		e := newMultiNICEnv(ctx, true)
		e.setReportedLabels(ctx, false, netEnvEntry, multiNICEntry) // an older agent: both entries, one NIC per VM
		e.startManager(ctx, nil)
		key := e.createTwoNICVM(ctx, "older-agent", infravirtrigaudiov1beta1.PowerStateOff)
		Consistently(func(g Gomega) {
			g.Expect(e.called(providerv1.Provider_Create_FullMethodName)).To(BeZero(), "nothing is sent")
			vm := getIdentityVM(ctx, g, key)
			g.Expect(vm.Status.Placement == nil || (vm.Status.Placement.PendingHost == "" && vm.Status.Placement.Host == "")).
				To(BeTrue(), "not placed on a host whose agent refuses a second NIC")
		}, "3s", "200ms").Should(Succeed())

		e.setReportedEntries(ctx, netEnvEntry, multiNICEntry)
		e.waitCreated(ctx, key)
		Expect(e.netAuthsOf(providerv1.Provider_Create_FullMethodName)[0].GetNics()).To(HaveLen(2))
	})

	It("refuses the whole VM, sending nothing, when one NIC's entry is not granted", func() {
		e := newMultiNICEnv(ctx, false)
		e.startManager(ctx, nil)
		key := e.createTwoNICVM(ctx, "one-refused", infravirtrigaudiov1beta1.PowerStateOn)
		expectNetworkReason(ctx, key, k8s.ReasonNetworkNotGranted)
		Consistently(func(g Gomega) {
			g.Expect(e.called(providerv1.Provider_Create_FullMethodName)).To(BeZero(), "nothing is sent, not even eth0")
			vm := getIdentityVM(ctx, g, key)
			g.Expect(vm.Status.Networks).To(BeEmpty())
			g.Expect(vm.Status.Placement == nil || vm.Status.Placement.PendingHost == "").To(BeTrue(), "nothing is placed")
			c := networkCondition(ctx, g, key)
			g.Expect(c.Message).To(ContainSubstring("eth1"))
			g.Expect(c.Message).NotTo(ContainSubstring(multiNICPhysnet))
		}, "3s", "200ms").Should(Succeed())

		e.setNamespaceLabel(ctx, multiNICGrantLabel, true)
		e.waitPowerState(ctx, key, infravirtrigaudiov1beta1.ObservedPowerStateOn)
		Expect(e.netAuthsOf(providerv1.Provider_Create_FullMethodName)[0].GetNics()).To(HaveLen(2))
	})

	It("refuses a VM whose two NICs both set a gateway (MultipleGateways), sending nothing", func() {
		e := newMultiNICEnv(ctx, true)
		e.startManager(ctx, nil)
		vm := &infravirtrigaudiov1beta1.VirtualMachine{
			ObjectMeta: metav1.ObjectMeta{Name: "two-gateways", Namespace: e.tenant},
			Spec: infravirtrigaudiov1beta1.VirtualMachineSpec{
				ProviderRef: infravirtrigaudiov1beta1.ObjectRef{Name: e.provider.Name, Namespace: e.ns},
				ClassRef:    infravirtrigaudiov1beta1.ObjectRef{Name: "small"},
				ImageRef:    &infravirtrigaudiov1beta1.ObjectRef{Name: "test-image"},
				PowerState:  infravirtrigaudiov1beta1.PowerStateOn,
				Networks: []infravirtrigaudiov1beta1.VMNetworkRef{
					{Name: "eth0", Gateway: "192.0.2.1", NetworkRef: &infravirtrigaudiov1beta1.ObjectRef{Name: "prod-net"}},
					{Name: "eth1", Gateway: "198.51.100.1", NetworkRef: &infravirtrigaudiov1beta1.ObjectRef{Name: "storage-net"}},
				},
			},
		}
		Expect(k8sClient.Create(ctx, vm)).To(Succeed())
		key := client.ObjectKeyFromObject(vm)
		expectNetworkReason(ctx, key, k8s.ReasonNetworkMultipleGateways)
		Consistently(func(g Gomega) {
			g.Expect(e.called(providerv1.Provider_Create_FullMethodName)).To(BeZero(), "nothing is sent")
			c := networkCondition(ctx, g, key)
			g.Expect(c.Message).To(ContainSubstring("eth0"))
			g.Expect(c.Message).To(ContainSubstring("eth1"))
		}, "3s", "200ms").Should(Succeed())

		// One gateway: created with both NICs.
		e.patchVM(ctx, key, func(vm *infravirtrigaudiov1beta1.VirtualMachine) { vm.Spec.Networks[1].Gateway = "" })
		e.waitPowerState(ctx, key, infravirtrigaudiov1beta1.ObservedPowerStateOn)
		Expect(e.netAuthsOf(providerv1.Provider_Create_FullMethodName)[0].GetNics()).To(HaveLen(2))
	})

	It("claims one MAC per NIC, each on its own physical network", func() {
		e := newMultiNICEnv(ctx, true)
		e.claims = claimsPolicy()
		DeferCleanup(func() { cleanupTenantClaims(ctx, e.tenant) })
		e.startManager(ctx, nil)
		key := e.createTwoNICVM(ctx, "two-claims", infravirtrigaudiov1beta1.PowerStateOff)
		vm := e.waitCreated(ctx, key)
		want := map[string]string{}
		for i, physnet := range []string{netEnvPhysnet, multiNICPhysnet} {
			k, err := netclaim.MACKey(physnet, netmac.Derive(string(vm.UID), netcatalog.DerivedNICName(i), 0).String())
			Expect(err).NotTo(HaveOccurred())
			want[netclaim.Name(k)] = []string{"eth0", "eth1"}[i]
		}
		Eventually(func(g Gomega) {
			cs := claimsOf(ctx, g, vm.UID)
			got := map[string]string{}
			for i := range cs {
				g.Expect(cs[i].Spec.Type).To(Equal(infravirtrigaudiov1beta1.NetworkClaimTypeMAC))
				g.Expect(cs[i].Status.Phase).To(Equal(infravirtrigaudiov1beta1.NetworkClaimPhaseInUse))
				got[cs[i].Name] = cs[i].Spec.Owner.Interface
			}
			g.Expect(got).To(Equal(want))
		}, "30s", "100ms").Should(Succeed())
		auth := e.netAuthsOf(providerv1.Provider_Create_FullMethodName)[0]
		for i, n := range auth.GetNics() {
			Expect(n.GetMac()).To(Equal([]byte(netmac.Derive(string(vm.UID), netcatalog.DerivedNICName(i), 0))))
		}
	})

	It("shows each NIC's status from the host's verified answer", func() {
		e := newMultiNICEnv(ctx, true, fake.WithVMNetwork(twoNICReport))
		e.netStatusInterval = -1
		e.startManager(ctx, nil)
		key := e.createTwoNICVM(ctx, "two-status", infravirtrigaudiov1beta1.PowerStateOn)
		e.waitPowerState(ctx, key, infravirtrigaudiov1beta1.ObservedPowerStateOn)
		Eventually(func(g Gomega) {
			vm := getIdentityVM(ctx, g, key)
			g.Expect(vm.Status.Networks).To(HaveLen(2))
			for i, n := range vm.Status.Networks {
				g.Expect(n.Name).To(Equal([]string{"eth0", "eth1"}[i]))
				g.Expect(n.AntiSpoof).To(Equal(infravirtrigaudiov1beta1.NetworkAntiSpoofMACOnly))
				g.Expect(n.Enforcement).To(Equal(infravirtrigaudiov1beta1.NICEnforcementCurrent))
				g.Expect(n.MAC).To(Equal(netmac.Derive(string(vm.UID), netcatalog.DerivedNICName(i), 0).String()))
			}
			g.Expect(vm.Status.Networks[0].MTU).To(Equal(int32(1500)))
			g.Expect(vm.Status.Networks[1].MTU).To(Equal(int32(9000)))
		}, "30s", "100ms").Should(Succeed())
	})

	It("refuses a reorder of a placed VM's NICs (NetworkChangeNeedsRecreate) and sends nothing", func() {
		e := newMultiNICEnv(ctx, true)
		e.startManager(ctx, nil)
		key := e.createTwoNICVM(ctx, "reorder", infravirtrigaudiov1beta1.PowerStateOff)
		e.waitCreated(ctx, key)
		e.patchVM(ctx, key, func(vm *infravirtrigaudiov1beta1.VirtualMachine) {
			vm.Spec.Networks[0], vm.Spec.Networks[1] = vm.Spec.Networks[1], vm.Spec.Networks[0]
			vm.Spec.PowerState = infravirtrigaudiov1beta1.PowerStateOn
		})
		expectNetworkReason(ctx, key, k8s.ReasonNetworkChangeNeedsRecreate)
		powerCalls := e.delivered(providerv1.Provider_Power_FullMethodName)
		Consistently(func(g Gomega) {
			g.Expect(e.delivered(providerv1.Provider_Power_FullMethodName)).To(Equal(powerCalls), "nothing is sent")
			vm := getIdentityVM(ctx, g, key)
			g.Expect(vm.Status.Networks[0].Name).To(Equal("eth0"), "the record keeps the placed order")
		}, "3s", "200ms").Should(Succeed())

		// Dropping a NIC is refused the same way.
		e.patchVM(ctx, key, func(vm *infravirtrigaudiov1beta1.VirtualMachine) {
			vm.Spec.Networks = vm.Spec.Networks[:1]
		})
		Eventually(func(g Gomega) {
			c := networkCondition(ctx, g, key)
			g.Expect(c.Reason).To(Equal(k8s.ReasonNetworkChangeNeedsRecreate))
			g.Expect(c.Message).To(ContainSubstring("2 recorded, 1 now"))
		}, "30s", "100ms").Should(Succeed())
	})
})
