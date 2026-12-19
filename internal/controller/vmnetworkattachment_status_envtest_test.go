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
	"strconv"
	"sync/atomic"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/uuid"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlconfig "sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
)

// startAttachmentManager starts a manager running only the
// VMNetworkAttachment controller; reconciles counts its reconciles of
// attachments with a cloudHypervisor block.
func startAttachmentManager(ctx context.Context) (reconciles *atomic.Int64) {
	mgrCtx, cancel := context.WithCancel(ctx)
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme: k8sClient.Scheme(), Metrics: metricsserver.Options{BindAddress: "0"}, HealthProbeBindAddress: "0",
		Controller: ctrlconfig.Controller{SkipNameValidation: &skipNameValidation, UsePriorityQueue: new(false)},
	})
	Expect(err).NotTo(HaveOccurred())
	reconciles = &atomic.Int64{}
	Expect((&VMNetworkAttachmentReconciler{Client: mgr.GetClient(), Scheme: mgr.GetScheme(),
		reconciled: func() { reconciles.Add(1) }}).SetupWithManager(mgr)).To(Succeed())
	done := make(chan struct{})
	go func() {
		defer GinkgoRecover()
		defer close(done)
		Expect(mgr.Start(mgrCtx)).To(Succeed())
	}()
	DeferCleanup(func() { cancel(); <-done })
	return reconciles
}

// attachmentStatus is the tenant's prod-net status.
func (e *netEnv) attachmentStatus(ctx context.Context, g Gomega) (*infravirtrigaudiov1beta1.VMNetworkAttachment,
	infravirtrigaudiov1beta1.ProviderNetworkStatus) {
	att := &infravirtrigaudiov1beta1.VMNetworkAttachment{}
	g.Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: e.tenant, Name: "prod-net"}, att)).To(Succeed())
	return att, att.Status.ProviderStatus[e.ns+"/"+e.provider.Name]
}

var _ = Describe("VMNetworkAttachment status of Cloud Hypervisor attachments (envtest, development build)", func() {
	ctx := context.Background()

	It("shows whether the entry is usable from the namespace, writes only on change and shows nothing of the wire", func() {
		e := newNetEnv(ctx, true)
		reconciles := startAttachmentManager(ctx)

		// No VM uses it yet: Pending.
		Eventually(func(g Gomega) {
			att, _ := e.attachmentStatus(ctx, g)
			g.Expect(att.Status.Phase).To(Equal(infravirtrigaudiov1beta1.NetworkAttachmentPhasePending))
		}, "30s", "100ms").Should(Succeed())

		key := e.createTenantVM(ctx, "user", infravirtrigaudiov1beta1.PowerStateOff)
		Eventually(func(g Gomega) {
			att, ps := e.attachmentStatus(ctx, g)
			g.Expect(att.Status.Ready).To(BeTrue())
			g.Expect(att.Status.Phase).To(Equal(infravirtrigaudiov1beta1.NetworkAttachmentPhaseReady))
			g.Expect(att.Status.ObservedGeneration).To(Equal(att.Generation))
			g.Expect(ps).To(Equal(infravirtrigaudiov1beta1.ProviderNetworkStatus{Available: true, ID: netEnvEntry,
				State: infravirtrigaudiov1beta1.AttachmentEntryGranted, Message: msgAttachmentGranted}))
			c := meta.FindStatusCondition(att.Status.Conditions, infravirtrigaudiov1beta1.VMNetworkAttachmentConditionValidated)
			g.Expect(c).NotTo(BeNil())
			g.Expect(c.Status).To(Equal(metav1.ConditionTrue))
		}, "30s", "100ms").Should(Succeed())

		// N reconciles (HostPool changes that leave the entry as it is):
		// the attachment's resourceVersion does not move.
		att, _ := e.attachmentStatus(ctx, Default)
		rv := att.ResourceVersion
		for i := 0; i < 5; i++ {
			n := reconciles.Load()
			e.setCatalogue(ctx, catalogueEntry(120), infravirtrigaudiov1beta1.PoolNetworkRef{Name: "nudge-" + string(uuid.NewUUID())[:8]})
			Eventually(reconciles.Load, "30s", "50ms").Should(BeNumerically(">", n))
		}
		Consistently(func(g Gomega) {
			att, _ := e.attachmentStatus(ctx, g)
			g.Expect(att.ResourceVersion).To(Equal(rv), "no status write when nothing changed")
		}, "2s", "100ms").Should(Succeed())

		// The namespace loses the entry's grant: NotGranted, Failed.
		e.setGrantLabel(ctx, false)
		Eventually(func(g Gomega) {
			att, ps := e.attachmentStatus(ctx, g)
			g.Expect(att.Status.Ready).To(BeFalse())
			g.Expect(att.Status.Phase).To(Equal(infravirtrigaudiov1beta1.NetworkAttachmentPhaseFailed))
			g.Expect(ps.State).To(Equal(infravirtrigaudiov1beta1.AttachmentEntryNotGranted))
			g.Expect(ps.Available).To(BeFalse())
			g.Expect(ps.LastUpdated).To(BeNil())
		}, "30s", "100ms").Should(Succeed())
		att, _ = e.attachmentStatus(ctx, Default)
		raw, err := json.Marshal(att.Status)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(raw)).NotTo(ContainSubstring(netEnvPhysnet), "no physical network")
		Expect(string(raw)).NotTo(ContainSubstring(strconv.Itoa(120)), "no VLAN")

		// The entry is removed: EntryNotFound. The VM is removed: Pending.
		e.setGrantLabel(ctx, true)
		e.setCatalogue(ctx, infravirtrigaudiov1beta1.PoolNetworkRef{Name: "descriptive"})
		Eventually(func(g Gomega) {
			_, ps := e.attachmentStatus(ctx, g)
			g.Expect(ps.State).To(Equal(infravirtrigaudiov1beta1.AttachmentEntryNotFound))
		}, "30s", "100ms").Should(Succeed())
		forceRemoveVM(ctx, key)
		Eventually(func(g Gomega) {
			att, _ := e.attachmentStatus(ctx, g)
			g.Expect(att.Status.Phase).To(Equal(infravirtrigaudiov1beta1.NetworkAttachmentPhasePending))
			g.Expect(att.Status.ProviderStatus).To(BeEmpty())
		}, "30s", "100ms").Should(Succeed())
	})
})
