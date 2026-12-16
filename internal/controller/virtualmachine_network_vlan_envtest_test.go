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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/k8s"
	"github.com/projectbeskar/virtrigaud/internal/netcatalog"
	"github.com/projectbeskar/virtrigaud/internal/netclaim"
	"github.com/projectbeskar/virtrigaud/internal/netmac"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// vlanEntry is the claims entry (192.0.2.0/24) named name on access VLAN
// vlan of the same physical network.
func vlanEntry(name string, vlan int32) infravirtrigaudiov1beta1.PoolNetworkRef {
	e := claimEntry()
	e.Name = name
	e.Segmentation = &infravirtrigaudiov1beta1.NetworkSegmentation{Mode: infrav1Access, VLANID: ptr.To(vlan)}
	return e
}

// addAttachment creates the tenant's VMNetworkAttachment name on entry.
func (e *netEnv) addAttachment(ctx context.Context, name, entry string) {
	Expect(k8sClient.Create(ctx, &infravirtrigaudiov1beta1.VMNetworkAttachment{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: e.tenant},
		Spec: infravirtrigaudiov1beta1.VMNetworkAttachmentSpec{Network: infravirtrigaudiov1beta1.NetworkConfig{
			CloudHypervisor: &infravirtrigaudiov1beta1.CloudHypervisorNetworkConfig{CatalogEntry: entry}}},
	})).To(Succeed())
}

// createVMOn creates a tenant VM whose NIC eth0, on attachment, configures
// address (created on it, never moved to it: a placed NIC's attachment does
// not change).
func (e *netEnv) createVMOn(ctx context.Context, name, attachment, address string) client.ObjectKey {
	vm := &infravirtrigaudiov1beta1.VirtualMachine{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: e.tenant},
		Spec: infravirtrigaudiov1beta1.VirtualMachineSpec{
			ProviderRef: infravirtrigaudiov1beta1.ObjectRef{Name: e.provider.Name, Namespace: e.ns},
			ClassRef:    infravirtrigaudiov1beta1.ObjectRef{Name: "small"},
			ImageRef:    &infravirtrigaudiov1beta1.ObjectRef{Name: "test-image"},
			PowerState:  infravirtrigaudiov1beta1.PowerStateOff,
			Networks: []infravirtrigaudiov1beta1.VMNetworkRef{{Name: "eth0", IPAddress: address, Prefix: 24,
				NetworkRef: &infravirtrigaudiov1beta1.ObjectRef{Name: attachment}}},
		},
	}
	Expect(k8sClient.Create(ctx, vm)).To(Succeed())
	return client.ObjectKeyFromObject(vm)
}

var _ = Describe("Access VLAN catalogue entries of Cloud Hypervisor VMs (envtest, development build)", func() {
	ctx := context.Background()

	It("claims one address once per segment: the same address on two VLANs of one physical network is two claims, "+
		"each VM authorised on its own VLAN", func() {
		e := newClaimsEnv(ctx)
		e.setCatalogue(ctx, vlanEntry(netEnvEntry, 120), vlanEntry("prod-121", 121))
		e.setReportedEntries(ctx, netEnvEntry, "prod-121")
		e.addAttachment(ctx, "prod-net-121", "prod-121")
		e.startManager(ctx, nil)

		keyA := e.createAddressedVM(ctx, "on-120", "192.0.2.40")
		vmA := e.waitCreated(ctx, keyA)
		keyB := e.createVMOn(ctx, "on-121", "prod-net-121", "192.0.2.40")
		vmB := e.waitCreated(ctx, keyB)

		ipKey := func(vlan int32) netclaim.Key {
			k, err := netclaim.IPKey(netEnvPhysnet, vlan, "192.0.2.40")
			Expect(err).NotTo(HaveOccurred())
			return k
		}
		macKey := func(uid string) netclaim.Key {
			k, err := netclaim.MACKey(netEnvPhysnet, netmac.Derive(uid, netcatalog.DerivedNICName(0), 0).String())
			Expect(err).NotTo(HaveOccurred())
			return k
		}
		expectClaims(ctx, vmA.UID, infravirtrigaudiov1beta1.NetworkClaimPhaseInUse, nil, macKey(string(vmA.UID)), ipKey(120))
		expectClaims(ctx, vmB.UID, infravirtrigaudiov1beta1.NetworkClaimPhaseInUse, nil, macKey(string(vmB.UID)), ipKey(121))
		Expect(conditionReasonOf(vmB, k8s.ConditionNetworkAuthorized)).To(Equal(k8s.ReasonNetworkAuthorized))

		vlans := map[uint32]bool{}
		for _, a := range e.netAuthsOf(providerv1.Provider_Create_FullMethodName) {
			Expect(a.GetNics()).To(HaveLen(1))
			vlans[a.GetNics()[0].GetAccessVlan()] = true
		}
		Expect(vlans).To(Equal(map[uint32]bool{120: true, 121: true}), "each VM is sent its own entry's VLAN")

		// A third VM on VLAN 120 with the same address is refused: same
		// segment.
		keyC := e.createAddressedVM(ctx, "again-120", "192.0.2.40")
		expectNetworkReason(ctx, keyC, k8s.ReasonNetworkAddressInUse)
	})

	It("never sends a VM whose entry's VLAN the host does not report, and sends it once the host reports it", func() {
		e := newClaimsEnv(ctx)
		e.setCatalogue(ctx, vlanEntry(netEnvEntry, 120), vlanEntry("prod-130", 130))
		e.setReportedEntries(ctx, netEnvEntry)
		e.addAttachment(ctx, "prod-net-130", "prod-130")
		e.startManager(ctx, nil)

		key := e.createVMOn(ctx, "on-130", "prod-net-130", "192.0.2.50")
		// The scheduler finds no host whose verified report carries the
		// entry: nothing is placed or sent.
		Consistently(func(g Gomega) {
			g.Expect(e.called(providerv1.Provider_Create_FullMethodName)).To(BeZero(), "nothing is sent")
			g.Expect(getIdentityVM(ctx, g, key).Status.Placement).To(Or(BeNil(),
				WithTransform(func(p *infravirtrigaudiov1beta1.PlacementStatus) string { return p.Host }, BeEmpty())))
		}, "5s", "200ms").Should(Succeed())

		e.setReportedEntries(ctx, netEnvEntry, "prod-130")
		vm := e.waitCreated(ctx, key)
		auths := e.netAuthsOf(providerv1.Provider_Create_FullMethodName)
		Expect(auths).To(HaveLen(1))
		Expect(auths[0].GetNics()[0].GetAccessVlan()).To(Equal(uint32(130)))
		Expect(vm.Status.Placement.Host).To(Equal("host-a"))
	})
})
