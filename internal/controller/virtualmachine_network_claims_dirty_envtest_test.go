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
	"sigs.k8s.io/controller-runtime/pkg/client"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/k8s"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// Through a real manager on envtest and the operation-identity fake: a VM
// whose Create its host signed FailedDirty. With the not_performed reason
// the host admits the VM's Delete (the per-host agent's releasedDirty), so
// the hold guides to a plain delete, which sends the host's Delete and
// releases the address claims with the host's signed DELETED answer.
// orphan-on-delete never reaches the host: the claims stay Orphaned.
var _ = Describe("Network address claims of a VM whose Create failed dirty (envtest, development build)", func() {
	ctx := context.Background()

	// dirtyVM creates an addressed VM whose Create ends FailedDirty with
	// reason, and waits for the hold.
	dirtyVM := func(e *netEnv, name, address, reason string) (client.ObjectKey, *infravirtrigaudiov1beta1.VirtualMachine, string) {
		Expect(e.target.ScriptOutcome("host-a", providerv1.TaskOutcome_TASK_OUTCOME_FAILED_DIRTY, reason)).To(Succeed())
		key := e.createAddressedVM(ctx, name, address)
		var msg string
		Eventually(func(g Gomega) {
			g.Expect(e.target.FinishTasks()).To(Succeed())
			c := readyOf(ctx, g, key)
			g.Expect(c.Reason).To(Equal(k8s.ReasonOperationFailedDirty), c.Message)
			msg = c.Message
		}, "30s", "100ms").Should(Succeed())
		vm := getIdentityVM(ctx, Default, key)
		Expect(vm.Status.ID).To(BeEmpty())
		expectClaims(ctx, vm.UID, infravirtrigaudiov1beta1.NetworkClaimPhaseInUse, nil, keysOf(vm.UID, 0, address)...)
		return key, vm, msg
	}

	It("guides a not_performed dirty Create to a plain delete, which runs the host's Delete and releases the claims with proof", func() {
		e := newClaimsEnv(ctx)
		e.startManager(ctx, nil)
		key, vm, msg := dirtyVM(e, "dirty-np", "192.0.2.86", "not_performed")
		Expect(msg).To(Equal(msgCreateFailedDirtyNotPerformed))
		Consistently(func(g Gomega) {
			g.Expect(e.target.FinishTasks()).To(Succeed())
			g.Expect(e.target.AcceptedOperations(providerv1.OperationKind_OPERATION_KIND_CREATE)).To(Equal(1), "no new Create")
		}, time.Second, 100*time.Millisecond).Should(Succeed())

		Expect(k8sClient.Delete(ctx, vm)).To(Succeed())
		Eventually(func(g Gomega) {
			g.Expect(e.target.FinishTasks()).To(Succeed())
			g.Expect(k8sClient.Get(ctx, key, &infravirtrigaudiov1beta1.VirtualMachine{})).NotTo(Succeed())
		}, "60s", "100ms").Should(Succeed())
		Expect(e.target.AcceptedOperations(providerv1.OperationKind_OPERATION_KIND_DELETE)).To(Equal(1), "the host's Delete ran")
		expectNoClaims(ctx, vm.UID)
	})

	It("keeps the operator recovery for a dirty Create whose effect was in doubt", func() {
		e := newClaimsEnv(ctx)
		e.startManager(ctx, nil)
		_, vm, msg := dirtyVM(e, "dirty-doubt", "192.0.2.87", "effect_error")
		Expect(msg).To(Equal(msgOperationFailedDirty))
		expectClaims(ctx, vm.UID, infravirtrigaudiov1beta1.NetworkClaimPhaseInUse, nil, keysOf(vm.UID, 0, "192.0.2.87")...)
	})

	It("leaves the claims of a not_performed dirty Create Orphaned on orphan-on-delete, which never reaches the host", func() {
		e := newClaimsEnv(ctx)
		e.allowConsumerRelease(ctx)
		e.startManager(ctx, nil)
		key, vm, _ := dirtyVM(e, "dirty-orphan", "192.0.2.88", "not_performed")
		e.patchVM(ctx, key, func(vm *infravirtrigaudiov1beta1.VirtualMachine) {
			vm.Annotations = map[string]string{infravirtrigaudiov1beta1.VirtualMachineOrphanOnDeleteAnnotation: "true"}
		})
		Expect(k8sClient.Delete(ctx, vm)).To(Succeed())
		Eventually(func() error {
			return k8sClient.Get(ctx, key, &infravirtrigaudiov1beta1.VirtualMachine{})
		}, "30s", "100ms").Should(HaveOccurred())
		Expect(e.target.AcceptedOperations(providerv1.OperationKind_OPERATION_KIND_DELETE)).To(BeZero(), "nothing is sent")
		expectClaims(ctx, vm.UID, infravirtrigaudiov1beta1.NetworkClaimPhaseOrphaned, nil, keysOf(vm.UID, 0, "192.0.2.88")...)
	})
})
