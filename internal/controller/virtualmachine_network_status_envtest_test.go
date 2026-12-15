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
	"encoding/json"
	"net/netip"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/k8s"
	"github.com/projectbeskar/virtrigaud/internal/netmac"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
	"github.com/projectbeskar/virtrigaud/test/conformance/clustered/fake"
)

// statusNICs is what the fake host signs about a VM's NIC, switchable
// during a test, counting the signed answers that carried it.
type statusNICs struct {
	enforced atomic.Int32
	ips      atomic.Pointer[[]string]
	// broken makes the host sign a NIC state the manager's verifier
	// refuses (a 5-byte MAC): unverified data that must never be shown.
	broken  atomic.Bool
	answers atomic.Int64
}

func (s *statusNICs) report(uid string, running bool) []*providerv1.NICState {
	s.answers.Add(1)
	// On the entry's access VLAN (120), as the host reads it back.
	n := &providerv1.NICState{Name: "net0", Mac: netmac.Derive(uid, "net0", 0), Active: running,
		Enforced: providerv1.EnforcedAntiSpoof(s.enforced.Load()), AccessVlan: 120}
	if s.broken.Load() {
		n.Mac = n.Mac[:5]
	}
	if n.Enforced == providerv1.EnforcedAntiSpoof_ENFORCED_ANTI_SPOOF_STRICT {
		if p := s.ips.Load(); p != nil {
			for _, a := range *p {
				n.AuthorizedIps = append(n.AuthorizedIps, netip.MustParseAddr(a).AsSlice())
			}
		}
	}
	return []*providerv1.NICState{n}
}

// strictEntry is the claims catalogue entry with Strict anti-spoofing.
func strictEntry() infravirtrigaudiov1beta1.PoolNetworkRef {
	e := claimEntry()
	e.AntiSpoof = infravirtrigaudiov1beta1.NetworkAntiSpoofStrict
	return e
}

// newStatusEnv is a granted claims netEnv on entry, whose host is an agent
// of the VM network API reporting nics, and whose managers refresh the
// network status on every reconcile.
func newStatusEnv(ctx context.Context, entry infravirtrigaudiov1beta1.PoolNetworkRef, nics *statusNICs) *netEnv {
	e := newNetEnvWith(ctx, true, true, fake.WithVMNetwork(nics.report))
	e.claims = claimsPolicy()
	e.netStatusInterval = -1
	// Per-name immutability: the entry is replaced by removing it first.
	e.setCatalogue(ctx, infravirtrigaudiov1beta1.PoolNetworkRef{Name: "descriptive"})
	e.setCatalogue(ctx, entry)
	DeferCleanup(func() { cleanupTenantClaims(ctx, e.tenant) })
	return e
}

// nudgeWith re-drives the Provider's VMs (a HostPool spec change that
// leaves entry as it is).
func (e *netEnv) nudgeWith(ctx context.Context, entry infravirtrigaudiov1beta1.PoolNetworkRef) {
	e.setCatalogue(ctx, entry, infravirtrigaudiov1beta1.PoolNetworkRef{Name: "nudge-" + string(uuid.NewUUID())[:8]})
}

// nicStatus is the VM's status.networks[0] (it must exist).
func nicStatus(ctx context.Context, g Gomega, key client.ObjectKey) infravirtrigaudiov1beta1.VMNetworkInterfaceStatus {
	vm := getIdentityVM(ctx, g, key)
	g.Expect(vm.Status.Networks).To(HaveLen(1))
	return vm.Status.Networks[0]
}

// runningAddressedVM creates an addressed VM in e's tenant and starts it.
func (e *netEnv) runningAddressedVM(ctx context.Context, name, address string) (client.ObjectKey,
	*infravirtrigaudiov1beta1.VirtualMachine) {
	key := e.createAddressedVM(ctx, name, address)
	vm := e.waitCreated(ctx, key)
	e.patchVM(ctx, key, func(vm *infravirtrigaudiov1beta1.VirtualMachine) {
		vm.Spec.PowerState = infravirtrigaudiov1beta1.PowerStateOn
	})
	e.waitPowerState(ctx, key, infravirtrigaudiov1beta1.ObservedPowerStateOn)
	return key, vm
}

var _ = Describe("Network status of Cloud Hypervisor VMs (envtest, development build)", func() {
	ctx := context.Background()

	It("shows the NIC's enforcement and addresses from the host's verified answer, and writes nothing when nothing changes", func() {
		nics := &statusNICs{}
		nics.enforced.Store(int32(providerv1.EnforcedAntiSpoof_ENFORCED_ANTI_SPOOF_STRICT))
		nics.ips.Store(&[]string{"192.0.2.90"})
		e := newStatusEnv(ctx, strictEntry(), nics)
		e.startManager(ctx, nil)
		key, vm := e.runningAddressedVM(ctx, "status", "192.0.2.90")

		Eventually(func(g Gomega) {
			n := nicStatus(ctx, g, key)
			g.Expect(n.MAC).To(Equal(netmac.Derive(string(vm.UID), "net0", 0).String()))
			g.Expect(n.MTU).To(Equal(int32(1500)))
			g.Expect(n.AntiSpoof).To(Equal(infravirtrigaudiov1beta1.NetworkAntiSpoofStrict))
			g.Expect(n.Enforcement).To(Equal(infravirtrigaudiov1beta1.NICEnforcementCurrent))
			g.Expect(n.Addresses).To(Equal([]infravirtrigaudiov1beta1.VMNetworkInterfaceAddress{{Address: "192.0.2.90",
				Prefix: 24, Source: infravirtrigaudiov1beta1.NICAddressSourceConfigured,
				State: infravirtrigaudiov1beta1.NICAddressAuthorized}}))
		}, "30s", "100ms").Should(Succeed())

		// N reconciles that each ask the host again, and find the same: the
		// VM's resourceVersion does not move.
		rv := getIdentityVM(ctx, Default, key).ResourceVersion
		for i := 0; i < 5; i++ {
			asked := nics.answers.Load()
			e.nudgeWith(ctx, strictEntry())
			Eventually(func() int64 { return nics.answers.Load() }, "30s", "50ms").Should(BeNumerically(">", asked))
		}
		Consistently(func(g Gomega) {
			g.Expect(getIdentityVM(ctx, g, key).ResourceVersion).To(Equal(rv), "no status write when nothing changed")
		}, "2s", "100ms").Should(Succeed())

		// The host's filter is no longer intact (it reads back None): the
		// NIC is Degraded, once, with a Warning event.
		nics.enforced.Store(int32(providerv1.EnforcedAntiSpoof_ENFORCED_ANTI_SPOOF_NONE))
		e.nudgeWith(ctx, strictEntry())
		Eventually(func(g Gomega) {
			n := nicStatus(ctx, g, key)
			g.Expect(n.AntiSpoof).To(Equal(infravirtrigaudiov1beta1.NetworkAntiSpoofNone))
			g.Expect(n.Enforcement).To(Equal(infravirtrigaudiov1beta1.NICEnforcementDegraded))
			g.Expect(n.Addresses[0].State).To(Equal(infravirtrigaudiov1beta1.NICAddressClaimed))
		}, "30s", "100ms").Should(Succeed())
		Eventually(func() int { return e.eventsOf(eventReasonNICEnforcementDegraded) }, "10s", "100ms").Should(Equal(1))
		e.nudgeWith(ctx, strictEntry())
		Consistently(func() int { return e.eventsOf(eventReasonNICEnforcementDegraded) }, "2s", "200ms").Should(Equal(1))
	})

	It("shows enforcement as Stale when the host's answer does not verify, and never shows the unverified data", func() {
		nics := &statusNICs{}
		nics.enforced.Store(int32(providerv1.EnforcedAntiSpoof_ENFORCED_ANTI_SPOOF_STRICT))
		nics.ips.Store(&[]string{"192.0.2.91"})
		e := newStatusEnv(ctx, strictEntry(), nics)
		e.startManager(ctx, nil)
		key, vm := e.runningAddressedVM(ctx, "stale", "192.0.2.91")
		Eventually(func(g Gomega) {
			g.Expect(nicStatus(ctx, g, key).Enforcement).To(Equal(infravirtrigaudiov1beta1.NICEnforcementCurrent))
		}, "30s", "100ms").Should(Succeed())

		// The host now signs a NIC state that does not verify (and claims a
		// weaker mode in it): nothing of it is shown.
		nics.broken.Store(true)
		nics.enforced.Store(int32(providerv1.EnforcedAntiSpoof_ENFORCED_ANTI_SPOOF_MAC_ONLY))
		e.nudgeWith(ctx, strictEntry())
		Eventually(func(g Gomega) {
			n := nicStatus(ctx, g, key)
			g.Expect(n.Enforcement).To(Equal(infravirtrigaudiov1beta1.NICEnforcementStale))
			g.Expect(n.AntiSpoof).To(Equal(infravirtrigaudiov1beta1.NetworkAntiSpoofStrict), "the last verified value")
			g.Expect(n.MAC).To(Equal(netmac.Derive(string(vm.UID), "net0", 0).String()))
			g.Expect(n.Addresses[0].State).To(Equal(infravirtrigaudiov1beta1.NICAddressClaimed), "not shown enforced")
		}, "30s", "100ms").Should(Succeed())

		// A verified answer again: current.
		nics.broken.Store(false)
		nics.enforced.Store(int32(providerv1.EnforcedAntiSpoof_ENFORCED_ANTI_SPOOF_STRICT))
		e.nudgeWith(ctx, strictEntry())
		Eventually(func(g Gomega) {
			n := nicStatus(ctx, g, key)
			g.Expect(n.Enforcement).To(Equal(infravirtrigaudiov1beta1.NICEnforcementCurrent))
			g.Expect(n.Addresses[0].State).To(Equal(infravirtrigaudiov1beta1.NICAddressAuthorized))
		}, "30s", "100ms").Should(Succeed())
	})

	It("shows enforcement as Unknown while the host's agent does not report it", func() {
		e := newNetEnv(ctx, true)
		e.netStatusInterval = -1
		e.startManager(ctx, nil)
		key := e.createTenantVM(ctx, "unknown", infravirtrigaudiov1beta1.PowerStateOn)
		e.waitPowerState(ctx, key, infravirtrigaudiov1beta1.ObservedPowerStateOn)
		Eventually(func(g Gomega) {
			n := nicStatus(ctx, g, key)
			g.Expect(n.Enforcement).To(Equal(infravirtrigaudiov1beta1.NICEnforcementUnknown))
			g.Expect(n.AntiSpoof).To(BeEmpty(), "never inferred from the entry")
			g.Expect(n.MTU).To(Equal(int32(1500)))
		}, "30s", "100ms").Should(Succeed())
	})

	It("shows an address another tenant's VM holds as Conflict, naming nothing of that tenant", func() {
		nics := &statusNICs{}
		nics.enforced.Store(int32(providerv1.EnforcedAntiSpoof_ENFORCED_ANTI_SPOOF_MAC_ONLY))
		e := newStatusEnv(ctx, claimEntry(), nics)
		e.startManager(ctx, nil)
		key, _ := e.runningAddressedVM(ctx, "owner-a", "192.0.2.92")

		// Another granted tenant's VM holds 192.0.2.93.
		other := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "secret-tenant-",
			Labels: map[string]string{netEnvTenantLabel: "yes", netEnvGrantLabel: "yes"}}}
		Expect(k8sClient.Create(ctx, other)).To(Succeed())
		DeferCleanup(func() { cleanupTenantClaims(ctx, other.Name) })
		Expect(k8sClient.Create(ctx, &infravirtrigaudiov1beta1.VMNetworkAttachment{
			ObjectMeta: metav1.ObjectMeta{Name: "prod-net", Namespace: other.Name},
			Spec: infravirtrigaudiov1beta1.VMNetworkAttachmentSpec{Network: infravirtrigaudiov1beta1.NetworkConfig{
				CloudHypervisor: &infravirtrigaudiov1beta1.CloudHypervisorNetworkConfig{CatalogEntry: netEnvEntry}}},
		})).To(Succeed())
		Expect(k8sClient.Create(ctx, envtestClass(other.Name, "small", nil))).To(Succeed())
		Expect(k8sClient.Create(ctx, minimalVMImage(other.Name))).To(Succeed())
		otherVM := &infravirtrigaudiov1beta1.VirtualMachine{
			ObjectMeta: metav1.ObjectMeta{Name: "hidden-holder", Namespace: other.Name},
			Spec: infravirtrigaudiov1beta1.VirtualMachineSpec{
				ProviderRef: infravirtrigaudiov1beta1.ObjectRef{Name: e.provider.Name, Namespace: e.ns},
				ClassRef:    infravirtrigaudiov1beta1.ObjectRef{Name: "small"},
				ImageRef:    &infravirtrigaudiov1beta1.ObjectRef{Name: "test-image"},
				PowerState:  infravirtrigaudiov1beta1.PowerStateOff,
				Networks: []infravirtrigaudiov1beta1.VMNetworkRef{{Name: "eth0", IPAddress: "192.0.2.93", Prefix: 24,
					NetworkRef: &infravirtrigaudiov1beta1.ObjectRef{Name: "prod-net"}}},
			},
		}
		Expect(k8sClient.Create(ctx, otherVM)).To(Succeed())
		DeferCleanup(func() { forceRemoveVM(ctx, client.ObjectKeyFromObject(otherVM)) })
		e.waitCreated(ctx, client.ObjectKeyFromObject(otherVM))

		// The first VM adds that address: its status shows it Conflict.
		e.patchVM(ctx, key, func(vm *infravirtrigaudiov1beta1.VirtualMachine) {
			vm.Spec.Networks[0].IPAddress, vm.Spec.Networks[0].Prefix = "", 0
			vm.Spec.Networks[0].Addresses = []infravirtrigaudiov1beta1.VMNetworkAddress{{Address: "192.0.2.92", Prefix: 24},
				{Address: "192.0.2.93", Prefix: 24}}
		})
		Eventually(func(g Gomega) {
			n := nicStatus(ctx, g, key)
			g.Expect(n.Addresses).To(Equal([]infravirtrigaudiov1beta1.VMNetworkInterfaceAddress{
				{Address: "192.0.2.92", Prefix: 24, Source: infravirtrigaudiov1beta1.NICAddressSourceConfigured,
					State: infravirtrigaudiov1beta1.NICAddressClaimed},
				{Address: "192.0.2.93", Prefix: 24, Source: infravirtrigaudiov1beta1.NICAddressSourceConfigured,
					State: infravirtrigaudiov1beta1.NICAddressConflict},
			}))
		}, "30s", "100ms").Should(Succeed())
		raw, err := json.Marshal(getIdentityVM(ctx, Default, key).Status)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(raw)).NotTo(ContainSubstring(other.Name), "no other tenant's namespace")
		Expect(string(raw)).NotTo(ContainSubstring(otherVM.Name), "no other tenant's VM")
		Expect(string(raw)).NotTo(ContainSubstring(string(getIdentityVM(ctx, Default, client.ObjectKeyFromObject(otherVM)).UID)))
		Expect(string(raw)).NotTo(ContainSubstring(netEnvPhysnet), "no physical network")
	})

	It("refuses an entry deleted and re-added with another VLAN (EntryChanged), sends nothing and keeps the NIC's record", func() {
		nics := &statusNICs{}
		nics.enforced.Store(int32(providerv1.EnforcedAntiSpoof_ENFORCED_ANTI_SPOOF_MAC_ONLY))
		e := newStatusEnv(ctx, claimEntry(), nics)
		e.startManager(ctx, nil)
		key, _ := e.runningAddressedVM(ctx, "rewire", "192.0.2.94")
		Eventually(func(g Gomega) {
			g.Expect(nicStatus(ctx, g, key).Enforcement).To(Equal(infravirtrigaudiov1beta1.NICEnforcementCurrent))
		}, "30s", "100ms").Should(Succeed())
		e.patchVM(ctx, key, func(vm *infravirtrigaudiov1beta1.VirtualMachine) {
			vm.Spec.PowerState = infravirtrigaudiov1beta1.PowerStateOff
		})
		e.waitPowerState(ctx, key, infravirtrigaudiov1beta1.ObservedPowerStateOff)
		before := nicStatus(ctx, Default, key)

		e.setCatalogue(ctx, infravirtrigaudiov1beta1.PoolNetworkRef{Name: "descriptive"})
		expectNetworkReason(ctx, key, k8s.ReasonNetworkEntryNotFound)
		moved := claimEntry()
		moved.Segmentation.VLANID = ptr.To[int32](121)
		e.setCatalogue(ctx, moved)
		expectNetworkReason(ctx, key, k8s.ReasonNetworkEntryChanged)

		powerCalls := e.delivered(providerv1.Provider_Power_FullMethodName)
		e.patchVM(ctx, key, func(vm *infravirtrigaudiov1beta1.VirtualMachine) {
			vm.Spec.PowerState = infravirtrigaudiov1beta1.PowerStateOn
		})
		Consistently(func(g Gomega) {
			g.Expect(e.delivered(providerv1.Provider_Power_FullMethodName)).To(Equal(powerCalls), "nothing is sent")
			n := nicStatus(ctx, g, key)
			g.Expect(n.CatalogEntry).To(Equal(before.CatalogEntry))
			g.Expect(n.EntryIdentity).To(Equal(before.EntryIdentity), "the NIC's recorded identity is never rewired")
			c := networkCondition(ctx, g, key)
			g.Expect(c.Reason).To(Equal(k8s.ReasonNetworkEntryChanged))
			g.Expect(c.Message).NotTo(ContainSubstring(netEnvPhysnet))
		}, "3s", "200ms").Should(Succeed())
	})

	It("shows a running VM's enforcement as Stale while its Provider is unreachable, never Current or Authorized", func() {
		nics := &statusNICs{}
		nics.enforced.Store(int32(providerv1.EnforcedAntiSpoof_ENFORCED_ANTI_SPOOF_STRICT))
		nics.ips.Store(&[]string{"192.0.2.95"})
		e := newStatusEnv(ctx, strictEntry(), nics)
		e.startManager(ctx, nil)
		e.vmReconciler.networkStatus.setTiming(-1, 2*time.Second)
		key, _ := e.runningAddressedVM(ctx, "unreachable", "192.0.2.95")
		Eventually(func(g Gomega) {
			n := nicStatus(ctx, g, key)
			g.Expect(n.Enforcement).To(Equal(infravirtrigaudiov1beta1.NICEnforcementCurrent))
			g.Expect(n.Addresses[0].State).To(Equal(infravirtrigaudiov1beta1.NICAddressAuthorized))
		}, "30s", "100ms").Should(Succeed())

		// The Provider becomes unreachable: no reconcile reaches the host,
		// and once nothing fresh was verified for the window the NIC is
		// Stale (the last verified value kept), its address Claimed.
		e.providerDown.Store(true)
		e.nudgeWith(ctx, strictEntry())
		Eventually(func(g Gomega) {
			n := nicStatus(ctx, g, key)
			g.Expect(n.Enforcement).To(Equal(infravirtrigaudiov1beta1.NICEnforcementStale))
			g.Expect(n.AntiSpoof).To(Equal(infravirtrigaudiov1beta1.NetworkAntiSpoofStrict))
			g.Expect(n.Addresses[0].State).To(Equal(infravirtrigaudiov1beta1.NICAddressClaimed))
		}, "60s", "200ms").Should(Succeed())
		Consistently(func(g Gomega) {
			n := nicStatus(ctx, g, key)
			g.Expect(n.Enforcement).NotTo(Equal(infravirtrigaudiov1beta1.NICEnforcementCurrent))
			g.Expect(n.Addresses[0].State).NotTo(Equal(infravirtrigaudiov1beta1.NICAddressAuthorized))
		}, "3s", "200ms").Should(Succeed())

		// Back: Current again.
		e.providerDown.Store(false)
		e.nudgeWith(ctx, strictEntry())
		Eventually(func(g Gomega) {
			g.Expect(nicStatus(ctx, g, key).Enforcement).To(Equal(infravirtrigaudiov1beta1.NICEnforcementCurrent))
		}, "60s", "200ms").Should(Succeed())
	})

	It("shows a vanished VM's NICs as Stale while it is held missing on its host, never Current or Authorized", func() {
		nics := &statusNICs{}
		nics.enforced.Store(int32(providerv1.EnforcedAntiSpoof_ENFORCED_ANTI_SPOOF_STRICT))
		nics.ips.Store(&[]string{"192.0.2.96"})
		e := newStatusEnv(ctx, strictEntry(), nics)
		e.startManager(ctx, nil)
		key, _ := e.runningAddressedVM(ctx, "vanished", "192.0.2.96")
		Eventually(func(g Gomega) {
			n := nicStatus(ctx, g, key)
			g.Expect(n.Enforcement).To(Equal(infravirtrigaudiov1beta1.NICEnforcementCurrent))
			g.Expect(n.Addresses[0].State).To(Equal(infravirtrigaudiov1beta1.NICAddressAuthorized))
		}, "30s", "100ms").Should(Succeed())

		// The host is no longer asked (paced for an hour; an answer counts as
		// fresh for 2s), and the hypervisor VM vanishes from its host: a
		// clustered VM is never re-created, it is held missing on its host.
		e.vmReconciler.networkStatus.setTiming(time.Hour, 2*time.Second)
		id := getIdentityVM(ctx, Default, key).Status.ID
		Expect(e.target.RemoveVM("host-a", id)).To(Succeed())
		e.nudgeWith(ctx, strictEntry())
		Eventually(func(g Gomega) {
			n := nicStatus(ctx, g, key)
			g.Expect(n.Enforcement).To(Equal(infravirtrigaudiov1beta1.NICEnforcementStale))
			g.Expect(n.Addresses[0].State).To(Equal(infravirtrigaudiov1beta1.NICAddressClaimed))
		}, "60s", "200ms").Should(Succeed())
		Consistently(func(g Gomega) {
			n := nicStatus(ctx, g, key)
			g.Expect(n.Enforcement).NotTo(Equal(infravirtrigaudiov1beta1.NICEnforcementCurrent))
			g.Expect(n.Addresses[0].State).NotTo(Equal(infravirtrigaudiov1beta1.NICAddressAuthorized))
		}, "3s", "200ms").Should(Succeed())
	})

	It("says an antiSpoof None NIC has no isolation, in its condition and its status", func() {
		nics := &statusNICs{}
		nics.enforced.Store(int32(providerv1.EnforcedAntiSpoof_ENFORCED_ANTI_SPOOF_NONE))
		e := newNetEnvWith(ctx, true, true, fake.WithVMNetwork(nics.report))
		e.netStatusInterval = -1
		none := catalogueEntry(120)
		none.AntiSpoof = infravirtrigaudiov1beta1.NetworkAntiSpoofNone
		none.ConsumerNamespaceSelector = nil
		e.setCatalogue(ctx, infravirtrigaudiov1beta1.PoolNetworkRef{Name: "descriptive"})
		e.setCatalogue(ctx, none)
		Expect(k8sClient.Create(ctx, &infravirtrigaudiov1beta1.VMNetworkAttachment{
			ObjectMeta: metav1.ObjectMeta{Name: "infra-net", Namespace: e.ns},
			Spec: infravirtrigaudiov1beta1.VMNetworkAttachmentSpec{Network: infravirtrigaudiov1beta1.NetworkConfig{
				CloudHypervisor: &infravirtrigaudiov1beta1.CloudHypervisorNetworkConfig{CatalogEntry: netEnvEntry}}},
		})).To(Succeed())
		e.startManager(ctx, nil)
		vm := &infravirtrigaudiov1beta1.VirtualMachine{
			ObjectMeta: metav1.ObjectMeta{Name: "infra-vm", Namespace: e.ns},
			Spec: infravirtrigaudiov1beta1.VirtualMachineSpec{
				ProviderRef: infravirtrigaudiov1beta1.ObjectRef{Name: e.provider.Name},
				ClassRef:    infravirtrigaudiov1beta1.ObjectRef{Name: "small"},
				ImageRef:    &infravirtrigaudiov1beta1.ObjectRef{Name: "test-image"},
				PowerState:  infravirtrigaudiov1beta1.PowerStateOn,
				Networks: []infravirtrigaudiov1beta1.VMNetworkRef{{Name: "eth0",
					NetworkRef: &infravirtrigaudiov1beta1.ObjectRef{Name: "infra-net"}}},
			},
		}
		Expect(k8sClient.Create(ctx, vm)).To(Succeed())
		key := client.ObjectKeyFromObject(vm)
		DeferCleanup(func() { forceRemoveVM(ctx, key) })
		e.waitPowerState(ctx, key, infravirtrigaudiov1beta1.ObservedPowerStateOn)
		Eventually(func(g Gomega) {
			c := networkCondition(ctx, g, key)
			g.Expect(c).NotTo(BeNil())
			g.Expect(c.Reason).To(Equal(k8s.ReasonNetworkAuthorized))
			g.Expect(c.Message).To(ContainSubstring("antiSpoof None: no anti-spoofing and no isolation"))
			n := nicStatus(ctx, g, key)
			g.Expect(n.AntiSpoof).To(Equal(infravirtrigaudiov1beta1.NetworkAntiSpoofNone))
			g.Expect(n.Enforcement).To(Equal(infravirtrigaudiov1beta1.NICEnforcementCurrent))
		}, "30s", "100ms").Should(Succeed())
	})
})

// forceRemoveVM removes a VM, finalizers and all.
func forceRemoveVM(ctx context.Context, key client.ObjectKey) {
	vm := &infravirtrigaudiov1beta1.VirtualMachine{}
	if err := k8sClient.Get(ctx, key, vm); err != nil {
		return
	}
	vm.Finalizers = nil
	_ = k8sClient.Update(ctx, vm)
	_ = client.IgnoreNotFound(k8sClient.Delete(ctx, vm))
}
