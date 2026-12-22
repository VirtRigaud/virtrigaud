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
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/k8s"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
)

// dropRebootStatus rewrites e's status as a manager that does not know the
// reboot fields does: the whole status is replaced, without them.
func (e *rebootEnv) dropRebootStatus() {
	Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
		fresh := e.get()
		fresh.Status.LastRebootRequestedAt = nil
		fresh.Status.RebootInProgress = nil
		return k8sClient.Status().Update(ctx, fresh)
	})).To(Succeed())
}

// rebootAckAnnotation is e's VirtualMachineLastRebootRequestedAtAnnotation, or "".
func (e *rebootEnv) rebootAckAnnotation() string {
	return e.get().Annotations[infravirtrigaudiov1beta1.VirtualMachineLastRebootRequestedAtAnnotation]
}

var _ = Describe("VirtualMachine reboot request across a rollback (envtest)", func() {
	It("does not reboot again for a request whose status record was dropped, but reboots for a later one", func() {
		e := newRebootEnv(infravirtrigaudiov1beta1.PowerStateOn, contracts.PowerStateOn)
		first := e.request(1)
		e.reconcile(e.reconciler())
		Expect(e.rp.count(contracts.PowerOpReboot)).To(Equal(1))
		Expect(recordedAt(e.get(), first)).To(BeTrue())
		Expect(e.rebootAckAnnotation()).To(Equal(infravirtrigaudiov1beta1.FormatLastRebootRequestedAt(first)),
			"the request is also recorded as an annotation")

		// A rollback: the older manager rewrites the status without the
		// reboot fields; spec.rebootRequestedAt stays. The re-upgraded
		// manager (no request age limit) must not reboot again.
		e.dropRebootStatus()
		Expect(e.get().Status.LastRebootRequestedAt).To(BeNil())
		for range 3 {
			e.reconcile(e.reconciler())
		}
		Expect(e.rp.count(contracts.PowerOpReboot)).To(Equal(1), "the handled request is not replayed")
		Expect(recordedAt(e.get(), first)).To(BeTrue(), "the status record is restored from the annotation")
		Expect(rebootReason(e.get())).To(Equal(k8s.ReasonRebootCompleted), "the surviving final reason is kept")
		Expect(e.hasEvent(k8s.ReasonRebootRecordRestored)).To(BeTrue())

		// A request made later still reboots the VM, once.
		second := e.request(2)
		e.reconcile(e.reconciler())
		e.reconcile(e.reconciler())
		Expect(e.rp.count(contracts.PowerOpReboot)).To(Equal(2))
		Expect(recordedAt(e.get(), second)).To(BeTrue())
		Expect(e.rebootAckAnnotation()).To(Equal(infravirtrigaudiov1beta1.FormatLastRebootRequestedAt(second)))
	})

	It("does not reboot for a request the annotation records when the status has no record", func() {
		e := newRebootEnv(infravirtrigaudiov1beta1.PowerStateOn, contracts.PowerStateOn)
		at := metav1.NewTime(e.created.Add(time.Second))
		e.update(func(vm *infravirtrigaudiov1beta1.VirtualMachine) {
			vm.Spec.RebootRequestedAt = &at
			vm.Annotations = map[string]string{
				infravirtrigaudiov1beta1.VirtualMachineLastRebootRequestedAtAnnotation: infravirtrigaudiov1beta1.FormatLastRebootRequestedAt(at),
			}
		})
		Expect(e.get().Status.LastRebootRequestedAt).To(BeNil())
		e.reconcile(e.reconciler())
		e.reconcile(e.reconciler())
		Expect(e.rp.count(contracts.PowerOpReboot)).To(BeZero(), "the annotation records the request as acted on")
		Expect(recordedAt(e.get(), at)).To(BeTrue())
		Expect(rebootReason(e.get())).To(Equal(k8s.ReasonRebootOutcomeUnknown), "no surviving condition: the outcome is unknown")
		Expect(e.hasEvent(k8s.ReasonRebootRecordRestored)).To(BeTrue())
	})

	It("ignores and removes a far-future annotation that is not the request, with a Warning", func() {
		e := newRebootEnv(infravirtrigaudiov1beta1.PowerStateOn, contracts.PowerStateOn)
		at := metav1.NewTime(e.created.Add(time.Second))
		future := infravirtrigaudiov1beta1.FormatLastRebootRequestedAt(metav1.NewTime(time.Now().Add(time.Hour)))
		e.update(func(vm *infravirtrigaudiov1beta1.VirtualMachine) {
			vm.Spec.RebootRequestedAt = &at
			vm.Annotations = map[string]string{infravirtrigaudiov1beta1.VirtualMachineLastRebootRequestedAtAnnotation: future}
		})
		e.reconcile(e.reconciler())
		Expect(e.hasEvent(k8s.ReasonRebootRecordIgnored)).To(BeTrue())
		e.reconcile(e.reconciler())
		Expect(e.rp.count(contracts.PowerOpReboot)).To(Equal(1), "the far-future value suppresses nothing")
		Expect(recordedAt(e.get(), at)).To(BeTrue())
		Expect(e.rebootAckAnnotation()).To(Equal(infravirtrigaudiov1beta1.FormatLastRebootRequestedAt(at)))
	})

	It("follows an administrator who moves the status record back, so a far-future value can be recovered from", func() {
		e := newRebootEnv(infravirtrigaudiov1beta1.PowerStateOn, contracts.PowerStateOn)
		// A far-future value is recorded as not applied, in the status and
		// the annotation.
		future := metav1.NewTime(time.Now().Add(time.Hour).Truncate(time.Second))
		e.update(func(vm *infravirtrigaudiov1beta1.VirtualMachine) { vm.Spec.RebootRequestedAt = &future })
		e.reconcile(e.reconciler())
		Expect(recordedAt(e.get(), future)).To(BeTrue())
		Expect(e.rebootAckAnnotation()).To(Equal(infravirtrigaudiov1beta1.FormatLastRebootRequestedAt(future)))

		// A new request (later than the creation) asks for nothing yet.
		now := metav1.NewTime(e.created.Add(2 * time.Second))
		e.update(func(vm *infravirtrigaudiov1beta1.VirtualMachine) { vm.Spec.RebootRequestedAt = &now })
		e.reconcile(e.reconciler())
		Expect(e.rp.count(contracts.PowerOpReboot)).To(BeZero())

		// The administrator sets the status record to the VM's creation
		// time: the status wins over the annotation, which follows it, and
		// the request now reboots the VM.
		created := metav1.NewTime(e.created)
		Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
			fresh := e.get()
			fresh.Status.LastRebootRequestedAt = &created
			return k8sClient.Status().Update(ctx, fresh)
		})).To(Succeed())
		e.reconcile(e.reconciler())
		Expect(e.rp.count(contracts.PowerOpReboot)).To(Equal(1))
		got := e.get()
		Expect(recordedAt(got, now)).To(BeTrue())
		Expect(got.Annotations[infravirtrigaudiov1beta1.VirtualMachineLastRebootRequestedAtAnnotation]).
			To(Equal(infravirtrigaudiov1beta1.FormatLastRebootRequestedAt(now)))
	})

	It("writes the annotation again after a replace-style write removed it", func() {
		e := newRebootEnv(infravirtrigaudiov1beta1.PowerStateOn, contracts.PowerStateOn)
		at := e.request(1)
		e.reconcile(e.reconciler())
		Expect(e.rebootAckAnnotation()).To(Equal(infravirtrigaudiov1beta1.FormatLastRebootRequestedAt(at)))

		// kubectl replace (or a GitOps replace) of a manifest without it.
		e.update(func(vm *infravirtrigaudiov1beta1.VirtualMachine) {
			delete(vm.Annotations, infravirtrigaudiov1beta1.VirtualMachineLastRebootRequestedAtAnnotation)
		})
		Expect(e.rebootAckAnnotation()).To(BeEmpty())
		e.reconcile(e.reconciler())
		Expect(e.rebootAckAnnotation()).To(Equal(infravirtrigaudiov1beta1.FormatLastRebootRequestedAt(at)),
			"the next reconcile backfills it from the status")
		Expect(e.rp.count(contracts.PowerOpReboot)).To(Equal(1))
	})

	It("backfills the annotation of a VM whose request was recorded by a release that wrote none", func() {
		e := newRebootEnv(infravirtrigaudiov1beta1.PowerStateOn, contracts.PowerStateOn)
		at := e.request(1)
		Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
			fresh := e.get()
			fresh.Status.LastRebootRequestedAt = &at
			return k8sClient.Status().Update(ctx, fresh)
		})).To(Succeed())
		Expect(e.rebootAckAnnotation()).To(BeEmpty())

		e.reconcile(e.reconciler())
		Expect(e.rp.count(contracts.PowerOpReboot)).To(BeZero())
		Expect(e.rebootAckAnnotation()).To(Equal(infravirtrigaudiov1beta1.FormatLastRebootRequestedAt(at)), "backfilled from the status")

		// Then a rollback drops the status record: still no reboot.
		e.dropRebootStatus()
		e.reconcile(e.reconciler())
		e.reconcile(e.reconciler())
		Expect(e.rp.count(contracts.PowerOpReboot)).To(BeZero())
		Expect(recordedAt(e.get(), at)).To(BeTrue())
	})
})
