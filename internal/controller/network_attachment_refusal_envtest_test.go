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
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/k8s"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// Through a real manager on envtest and the operation-identity fake (so the
// reconcile gets past the operation-identity gate): a VM on a clustered
// cloudhypervisor Provider whose network attachment asks for a VLAN is not
// created, no image prepare or Create reaches the Provider, and the VM's
// Ready condition says why.
var _ = Describe("Cloud Hypervisor network attachment refusal (envtest, development build)", func() {
	ctx := context.Background()

	It("sends nothing for a VM whose attachment asks for a VLAN", func() {
		e := newIdentityEnv(ctx)
		lan := &infravirtrigaudiov1beta1.VMNetworkAttachment{
			ObjectMeta: metav1.ObjectMeta{Name: "lan", Namespace: e.ns},
			Spec: infravirtrigaudiov1beta1.VMNetworkAttachmentSpec{Network: infravirtrigaudiov1beta1.NetworkConfig{
				Proxmox: &infravirtrigaudiov1beta1.ProxmoxNetworkConfig{Bridge: "vmbr0", VLANTag: i32(120)}}},
		}
		Expect(k8sClient.Create(ctx, lan)).To(Succeed())
		vm := &infravirtrigaudiov1beta1.VirtualMachine{
			ObjectMeta: metav1.ObjectMeta{Name: "vlan-vm", Namespace: e.ns},
			Spec: infravirtrigaudiov1beta1.VirtualMachineSpec{
				ProviderRef: infravirtrigaudiov1beta1.ObjectRef{Name: e.provider.Name},
				ClassRef:    infravirtrigaudiov1beta1.ObjectRef{Name: "small"},
				ImageRef:    &infravirtrigaudiov1beta1.ObjectRef{Name: "test-image"},
				PowerState:  infravirtrigaudiov1beta1.PowerStateOff,
				Networks:    []infravirtrigaudiov1beta1.VMNetworkRef{{Name: "lan", NetworkRef: &infravirtrigaudiov1beta1.ObjectRef{Name: "lan"}}},
			},
		}
		Expect(k8sClient.Create(ctx, vm)).To(Succeed())
		e.startManager(ctx, nil)

		Eventually(func(g Gomega) {
			got := getIdentityVM(ctx, g, client.ObjectKeyFromObject(vm))
			c := meta.FindStatusCondition(got.Status.Conditions, k8s.ConditionReady)
			g.Expect(c).NotTo(BeNil())
			g.Expect(c.Reason).To(Equal(k8s.ReasonNetworkNotSupported), c.Message)
			g.Expect(c.Message).To(ContainSubstring("VMNetworkAttachment lan sets spec.network.proxmox.vlanTag"))
		}, "30s", "100ms").Should(Succeed())
		Consistently(func(g Gomega) {
			g.Expect(e.called(providerv1.Provider_Create_FullMethodName)).To(BeZero())
			g.Expect(e.called(providerv1.Provider_ImagePrepare_FullMethodName)).To(BeZero())
			got := getIdentityVM(ctx, g, client.ObjectKeyFromObject(vm))
			g.Expect(got.Status.ID).To(BeEmpty())
			g.Expect(pendingHost(got)).To(BeEmpty(), "no placement is made")
		}, 2*time.Second, 100*time.Millisecond).Should(Succeed())
	})
})
