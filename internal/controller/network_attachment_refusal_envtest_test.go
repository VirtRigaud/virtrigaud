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
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/k8s"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// networkVM creates, in e's namespace, VMNetworkAttachment "lan" with spec
// and a VM "name" on e's cloudhypervisor Provider whose one network
// references it, in power state.
func (e *identityEnv) networkVM(ctx context.Context, name string, spec infravirtrigaudiov1beta1.VMNetworkAttachmentSpec,
	power infravirtrigaudiov1beta1.PowerState) client.ObjectKey {
	Expect(k8sClient.Create(ctx, &infravirtrigaudiov1beta1.VMNetworkAttachment{
		ObjectMeta: metav1.ObjectMeta{Name: "lan", Namespace: e.ns}, Spec: spec})).To(Succeed())
	vm := &infravirtrigaudiov1beta1.VirtualMachine{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: e.ns},
		Spec: infravirtrigaudiov1beta1.VirtualMachineSpec{
			ProviderRef: infravirtrigaudiov1beta1.ObjectRef{Name: e.provider.Name},
			ClassRef:    infravirtrigaudiov1beta1.ObjectRef{Name: "small"},
			ImageRef:    &infravirtrigaudiov1beta1.ObjectRef{Name: "test-image"},
			PowerState:  power,
			Networks:    []infravirtrigaudiov1beta1.VMNetworkRef{{Name: "lan", NetworkRef: &infravirtrigaudiov1beta1.ObjectRef{Name: "lan"}}},
		},
	}
	Expect(k8sClient.Create(ctx, vm)).To(Succeed())
	return client.ObjectKeyFromObject(vm)
}

// askVLAN edits e's attachment "lan" to ask for VLAN 120 (a security
// control a cloudhypervisor Provider does not enforce).
func (e *identityEnv) askVLAN(ctx context.Context) {
	Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
		lan := &infravirtrigaudiov1beta1.VMNetworkAttachment{}
		if err := k8sClient.Get(ctx, client.ObjectKey{Namespace: e.ns, Name: "lan"}, lan); err != nil {
			return err
		}
		lan.Spec.Network.Proxmox = &infravirtrigaudiov1beta1.ProxmoxNetworkConfig{VLANTag: i32(120)}
		return k8sClient.Update(ctx, lan)
	})).To(Succeed())
}

// vlanSpec asks for VLAN 120.
var vlanSpec = infravirtrigaudiov1beta1.VMNetworkAttachmentSpec{Network: infravirtrigaudiov1beta1.NetworkConfig{
	Proxmox: &infravirtrigaudiov1beta1.ProxmoxNetworkConfig{VLANTag: i32(120)}}}

// readyOf is the VM's Ready condition (it must exist).
func readyOf(ctx context.Context, g Gomega, key client.ObjectKey) *metav1.Condition {
	c := meta.FindStatusCondition(getIdentityVM(ctx, g, key).Status.Conditions, k8s.ConditionReady)
	g.Expect(c).NotTo(BeNil())
	return c
}

// Through a real manager on envtest and the operation-identity fake (so the
// reconcile gets past the operation-identity gate), a cloudhypervisor VM
// whose network attachment asks for a security control the Provider does
// not enforce is never run without it, and an in-flight Create is never
// sent again.
var _ = Describe("Cloud Hypervisor network attachment refusal (envtest, development build)", func() {
	ctx := context.Background()

	It("sends nothing for a VM whose attachment asks for a VLAN", func() {
		e := newIdentityEnv(ctx)
		key := e.networkVM(ctx, "vlan-vm", vlanSpec, infravirtrigaudiov1beta1.PowerStateOn)
		e.startManager(ctx, nil)

		Eventually(func(g Gomega) {
			c := readyOf(ctx, g, key)
			g.Expect(c.Reason).To(Equal(k8s.ReasonNetworkNotSupported), c.Message)
			g.Expect(c.Message).To(ContainSubstring(networkRefusalCreatePrefix))
			g.Expect(c.Message).To(ContainSubstring("VMNetworkAttachment lan sets spec.network.proxmox.vlanTag"))
		}, "30s", "100ms").Should(Succeed())
		Consistently(func(g Gomega) {
			g.Expect(e.called(providerv1.Provider_Create_FullMethodName)).To(BeZero())
			g.Expect(e.called(providerv1.Provider_ImagePrepare_FullMethodName)).To(BeZero())
			got := getIdentityVM(ctx, g, key)
			g.Expect(got.Status.ID).To(BeEmpty())
			g.Expect(pendingHost(got)).To(BeEmpty(), "no placement is made")
			g.Expect(got.Status.OperationAttempts).To(BeEmpty())
		}, 2*time.Second, 100*time.Millisecond).Should(Succeed())
	})

	It("holds an in-flight Create the host has no record of, and never sends it", func() {
		e := newIdentityEnv(ctx)
		crashed := make(chan struct{})
		stop := e.startManager(ctx, crashAt(crashAfterPrepared, contracts.OperationKindCreate, crashed))
		key := e.networkVM(ctx, "norecord", infravirtrigaudiov1beta1.VMNetworkAttachmentSpec{}, infravirtrigaudiov1beta1.PowerStateOn)
		Eventually(crashed, "30s").Should(BeClosed())
		stop()
		e.askVLAN(ctx)

		e.startManager(ctx, nil)
		Eventually(func(g Gomega) {
			got := getIdentityVM(ctx, g, key)
			a := findAttempt(got, contracts.OperationKindCreate)
			g.Expect(a).NotTo(BeNil())
			g.Expect(a.Phase).NotTo(Equal(infravirtrigaudiov1beta1.OperationAttemptPhaseTerminal),
				"a bare NO_RECORD never closes it (no host ledger here to sign a retirement)")
			c := readyOf(ctx, g, key)
			g.Expect(c.Reason).To(Equal(k8s.ReasonNetworkNotSupported), c.Message)
			g.Expect(c.Message).To(ContainSubstring("held and never delivered again"))
			g.Expect(c.Message).To(ContainSubstring("spec.network.proxmox.vlanTag"))
		}, "30s", "100ms").Should(Succeed())
		Consistently(func(g Gomega) {
			g.Expect(e.delivered(providerv1.Provider_Create_FullMethodName)).To(BeZero(), "never delivered")
			g.Expect(e.target.AcceptedOperations(providerv1.OperationKind_OPERATION_KIND_CREATE)).To(BeZero())
			g.Expect(getIdentityVM(ctx, g, key).Status.ID).To(BeEmpty())
		}, 2*time.Second, 100*time.Millisecond).Should(Succeed())
	})

	It("records an in-flight Create the host completed, powers the VM off and keeps it off", func() {
		e := newIdentityEnv(ctx)
		crashed := make(chan struct{})
		stop := e.startManager(ctx, crashAt(crashAfterSend, contracts.OperationKindCreate, crashed))
		key := e.networkVM(ctx, "completed", infravirtrigaudiov1beta1.VMNetworkAttachmentSpec{}, infravirtrigaudiov1beta1.PowerStateOn)
		Eventually(crashed, "30s").Should(BeClosed())
		stop()
		e.askVLAN(ctx)

		e.startManager(ctx, nil)
		Eventually(func(g Gomega) {
			g.Expect(e.target.FinishTasks()).To(Succeed())
			got := getIdentityVM(ctx, g, key)
			g.Expect(got.Status.ID).NotTo(BeEmpty(), "the VM the Create made is recorded")
			g.Expect(got.Status.Placement).NotTo(BeNil())
			g.Expect(got.Status.Placement.Host).To(Equal("host-a"))
			g.Expect(got.Status.PowerState).To(Equal(infravirtrigaudiov1beta1.ObservedPowerStateOff))
			c := readyOf(ctx, g, key)
			g.Expect(c.Reason).To(Equal(k8s.ReasonNetworkNotSupported), c.Message)
			g.Expect(c.Message).To(ContainSubstring(networkRefusalExistingPrefix))
			g.Expect(c.Message).NotTo(ContainSubstring(networkRefusalCreatePrefix), "not reported as never created")
		}, "30s", "100ms").Should(Succeed())
		Expect(e.target.AcceptedOperations(providerv1.OperationKind_OPERATION_KIND_CREATE)).To(Equal(1), "executed once, never again")
		Consistently(func(g Gomega) {
			g.Expect(e.target.FinishTasks()).To(Succeed())
			g.Expect(e.target.AcceptedOperations(providerv1.OperationKind_OPERATION_KIND_POWER_ON)).To(BeZero(), "never powered on")
			g.Expect(getIdentityVM(ctx, g, key).Status.PowerState).To(Equal(infravirtrigaudiov1beta1.ObservedPowerStateOff))
		}, 2*time.Second, 100*time.Millisecond).Should(Succeed())
	})

	It("keeps an in-flight Create whose outcome is unknown in its hold, with the security reason visible", func() {
		e := newIdentityEnv(ctx)
		Expect(e.target.ScriptOutcome("host-a", providerv1.TaskOutcome_TASK_OUTCOME_UNKNOWN, "lost")).To(Succeed())
		stop := e.startManager(ctx, nil)
		key := e.networkVM(ctx, "unknown", infravirtrigaudiov1beta1.VMNetworkAttachmentSpec{}, infravirtrigaudiov1beta1.PowerStateOn)
		Eventually(func(g Gomega) {
			g.Expect(e.target.FinishTasks()).To(Succeed())
			g.Expect(readyOf(ctx, g, key).Reason).To(Equal(k8s.ReasonOperationOutcomeUnknown))
		}, "30s", "100ms").Should(Succeed())
		stop()
		e.askVLAN(ctx)
		sent := e.delivered(providerv1.Provider_Create_FullMethodName)

		e.startManager(ctx, nil)
		Eventually(func(g Gomega) {
			c := readyOf(ctx, g, key)
			g.Expect(c.Reason).To(Equal(k8s.ReasonOperationOutcomeUnknown), "the operator recovery hold is kept")
			g.Expect(c.Message).To(ContainSubstring(networkRefusalDetail))
		}, "30s", "100ms").Should(Succeed())
		Consistently(func(g Gomega) {
			g.Expect(e.delivered(providerv1.Provider_Create_FullMethodName)).To(Equal(sent), "nothing is sent again")
			g.Expect(getIdentityVM(ctx, g, key).Status.ID).To(BeEmpty())
		}, 2*time.Second, 100*time.Millisecond).Should(Succeed())
	})

	It("creates a VM whose attachment carries only hints, and says they are ignored", func() {
		e := newIdentityEnv(ctx)
		limit := int64(1000)
		e.startManager(ctx, nil)
		key := e.networkVM(ctx, "hints", infravirtrigaudiov1beta1.VMNetworkAttachmentSpec{
			Network: infravirtrigaudiov1beta1.NetworkConfig{MTU: i32(9000)},
			QoS:     &infravirtrigaudiov1beta1.NetworkQoSConfig{EgressLimit: &limit}}, infravirtrigaudiov1beta1.PowerStateOff)
		e.waitCreated(ctx, key)
		Eventually(func(g Gomega) {
			c := meta.FindStatusCondition(getIdentityVM(ctx, g, key).Status.Conditions, k8s.ConditionNetworkSettingsApplied)
			g.Expect(c).NotTo(BeNil())
			g.Expect(c.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(c.Reason).To(Equal(k8s.ReasonIgnoredByProvider))
			g.Expect(c.Message).To(ContainSubstring("spec.network.mtu"))
			g.Expect(c.Message).To(ContainSubstring("spec.qos"))
		}, "30s", "100ms").Should(Succeed())
		Expect(e.target.AcceptedOperations(providerv1.OperationKind_OPERATION_KIND_CREATE)).To(Equal(1))
	})
	It("closes an in-flight power-on the host has no record of, never sends it, and keeps the VM off", func() {
		e := newIdentityEnv(ctx)
		stop := e.startManager(ctx, nil)
		key := e.networkVM(ctx, "poweron", infravirtrigaudiov1beta1.VMNetworkAttachmentSpec{}, infravirtrigaudiov1beta1.PowerStateOff)
		e.waitCreated(ctx, key)
		stop()
		crashed := make(chan struct{})
		stop = e.startManager(ctx, crashAt(crashAfterPrepared, contracts.OperationKindPowerOn, crashed))
		Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
			vm := getIdentityVM(ctx, Default, key)
			vm.Spec.PowerState = infravirtrigaudiov1beta1.PowerStateOn
			return k8sClient.Update(ctx, vm)
		})).To(Succeed())
		Eventually(crashed, "30s").Should(BeClosed())
		stop()
		e.askVLAN(ctx)

		e.startManager(ctx, nil)
		Eventually(func(g Gomega) {
			g.Expect(e.target.FinishTasks()).To(Succeed())
			got := getIdentityVM(ctx, g, key)
			a := findAttempt(got, contracts.OperationKindPowerOn)
			g.Expect(a).NotTo(BeNil())
			g.Expect(a.Phase).To(Equal(infravirtrigaudiov1beta1.OperationAttemptPhaseTerminal))
			g.Expect(a.Outcome).To(Equal(infravirtrigaudiov1beta1.OperationAttemptOutcomeCancelled))
			c := readyOf(ctx, g, key)
			g.Expect(c.Reason).To(Equal(k8s.ReasonNetworkNotSupported), c.Message)
			g.Expect(c.Message).To(ContainSubstring(networkRefusalExistingPrefix))
		}, "30s", "100ms").Should(Succeed())
		Consistently(func(g Gomega) {
			g.Expect(e.target.FinishTasks()).To(Succeed())
			g.Expect(e.delivered(providerv1.Provider_Power_FullMethodName)).To(BeZero(), "the power-on is never delivered")
			g.Expect(e.target.AcceptedOperations(providerv1.OperationKind_OPERATION_KIND_POWER_ON)).To(BeZero())
			g.Expect(getIdentityVM(ctx, g, key).Status.PowerState).To(Equal(infravirtrigaudiov1beta1.ObservedPowerStateOff))
		}, 2*time.Second, 100*time.Millisecond).Should(Succeed())
	})
})
