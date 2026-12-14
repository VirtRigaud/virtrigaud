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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/k8s"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// addReadyHost adds a second Ready Host (host-b, a host of the fake) to the
// env's pool, schedulable or cordoned.
func (e *identityEnv) addReadyHost(ctx context.Context, name string, schedulable bool) {
	host := &infravirtrigaudiov1beta1.Host{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: e.ns},
		Spec: infravirtrigaudiov1beta1.HostSpec{ProviderRef: infravirtrigaudiov1beta1.LocalObjectReference{Name: e.provider.Name},
			PoolRef: infravirtrigaudiov1beta1.LocalObjectReference{Name: "pool"}, Endpoint: "qemu+ssh://virt@" + name + "/system",
			Schedulable: schedulable},
	}
	Expect(k8sClient.Create(ctx, host)).To(Succeed())
	cpu, mem := int32(16), int64(1<<20)
	heartbeat := metav1.Now()
	host.Status = infravirtrigaudiov1beta1.HostStatus{Health: infravirtrigaudiov1beta1.HostHealthReady, AllocatableCPU: &cpu,
		AllocatableMemoryMiB: &mem, LastHeartbeatTime: &heartbeat, Conditions: []metav1.Condition{{Type: k8s.ConditionReady,
			Status: metav1.ConditionTrue, Reason: reasonHostReady, Message: "host is reachable and schedulable",
			ObservedGeneration: host.Generation, LastTransitionTime: heartbeat}}}
	Expect(k8sClient.Status().Update(ctx, host)).To(Succeed())
}

var _ = Describe("Operation identity: a Create refused for capacity is re-placed (envtest, development build)", func() {
	ctx := context.Background()

	It("keeps the host while no other host can take the VM, then re-places it onto one with room", func() {
		e := newIdentityEnv(ctx)
		e.addReadyHost(ctx, "host-b", false)
		// host-a's agent refuses the first Create for capacity: signed,
		// FailedClean, nothing done.
		Expect(e.target.ScriptOutcome("host-a", providerv1.TaskOutcome_TASK_OUTCOME_FAILED_CLEAN, operationOutcomeHostCapacity)).To(Succeed())
		e.startManager(ctx, nil)
		key := e.createVM(ctx, "cap")

		Eventually(func(g Gomega) {
			g.Expect(e.target.FinishTasks()).To(Succeed())
			vm := getIdentityVM(ctx, g, key)
			a := findAttempt(vm, contracts.OperationKindCreate)
			g.Expect(a).NotTo(BeNil())
			g.Expect(a.Outcome).To(Equal(infravirtrigaudiov1beta1.OperationAttemptOutcomeFailedClean))
			g.Expect(a.OutcomeReason).To(Equal(operationOutcomeHostCapacity))
			g.Expect(a.HostID).To(Equal("host-a"))
		}, "30s", "100ms").Should(Succeed())
		// host-b is cordoned: the VM keeps host-a (re-placing it would only
		// choose host-a again).
		Consistently(func(g Gomega) {
			vm := getIdentityVM(ctx, g, key)
			g.Expect(vm.Status.Placement).NotTo(BeNil())
			g.Expect(vm.Status.Placement.PendingHost).To(Equal("host-a"))
		}, 2*time.Second, 100*time.Millisecond).Should(Succeed())

		// host-b has room: the VM's pending host is released and it is
		// created on host-b, its next attempt (after the backoff) with the
		// same binding.
		Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
			h := &infravirtrigaudiov1beta1.Host{}
			if err := k8sClient.Get(ctx, client.ObjectKey{Namespace: e.ns, Name: "host-b"}, h); err != nil {
				return err
			}
			h.Spec.Schedulable = true
			if err := k8sClient.Update(ctx, h); err != nil {
				return err
			}
			// Ready for the new generation, as the Host controller writes it.
			h.Status.Conditions[0].ObservedGeneration = h.Generation
			return k8sClient.Status().Update(ctx, h)
		})).To(Succeed())
		Eventually(func(g Gomega) {
			g.Expect(e.target.FinishTasks()).To(Succeed())
			vm := getIdentityVM(ctx, g, key)
			a := findAttempt(vm, contracts.OperationKindCreate)
			g.Expect(a).NotTo(BeNil())
			g.Expect(a.Outcome).To(Equal(infravirtrigaudiov1beta1.OperationAttemptOutcomeSucceeded))
			g.Expect(a.Attempt).To(Equal(int64(2)))
			g.Expect(a.HostID).To(Equal("host-b"))
			g.Expect(vm.Status.ID).NotTo(BeEmpty())
			g.Expect(vm.Status.Placement.Host).To(Equal("host-b"))
			g.Expect(vm.Status.Placement.PendingHost).To(BeEmpty())
			g.Expect(vm.Status.Placement.ExcludedHosts).To(BeEmpty(), "the capacity exclusion is never recorded")
		}, "60s", "200ms").Should(Succeed())
		Expect(e.target.AcceptedOperations(providerv1.OperationKind_OPERATION_KIND_CREATE)).To(Equal(2))
	})
})
