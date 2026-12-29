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
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/devgate"
	"github.com/projectbeskar/virtrigaud/internal/operation"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// The Host controller writes both pressure conditions of a verified answer
// to an API server, which keeps them side by side, and never leaves an old
// OK.
var _ = Describe("Host state filesystem pressure (envtest)", func() {
	It("shows both pressures, an unverified heartbeat as stale, and the end of the pressure", func() {
		if !devgate.Compiled {
			Skip("per-host agents are served only by development builds")
		}
		ctx, t := context.Background(), GinkgoTB()
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "state-disk-"}}
		Expect(k8sClient.Create(ctx, ns)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ns) })
		prov := envtestProvider(ns.Name, "ch", nil)
		prov.Spec.Type = infravirtrigaudiov1beta1.ProviderTypeCloudHypervisor
		prov.Spec.Topology = infravirtrigaudiov1beta1.ProviderTopologyCluster
		Expect(k8sClient.Create(ctx, prov)).To(Succeed())
		withRuntime(prov)
		Expect(k8sClient.Status().Update(ctx, prov)).To(Succeed())
		host := &infravirtrigaudiov1beta1.Host{
			ObjectMeta: metav1.ObjectMeta{Name: "host-a", Namespace: ns.Name},
			Spec: infravirtrigaudiov1beta1.HostSpec{ProviderRef: infravirtrigaudiov1beta1.LocalObjectReference{Name: "ch"},
				PoolRef: infravirtrigaudiov1beta1.LocalObjectReference{Name: "pool"}, Endpoint: "grpc://host-a:7443",
				Identity: "serial-a-" + ns.Name, Schedulable: true},
		}
		Expect(k8sClient.Create(ctx, host)).To(Succeed())

		enrol, holder := make([]byte, operation.IDLen), make([]byte, operation.IDLen)
		enrol[0], holder[0] = 2, 1
		th := newTestHost(t, prov, "host-a", enrol, operation.Epoch{Counter: 2, Holder: holder})
		stub, signed := newIdentityStub(), newSignedHostStub(t, th)
		signed.inventory = goodInventory
		disk := diskReport(0, 5000, true)
		signed.storeCapacity = func() *providerv1.StoreCapacity { return capacityOf(1001) }
		signed.stateDisk = func() *providerv1.StateDisk { return disk }
		stub.setSigned(signed)
		now := time.Now()
		r := &HostReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), RemoteResolver: &stubResolver{provider: stub},
			Recorder: record.NewFakeRecorder(64), HostAnswers: &HostAnswers{Trust: &staticTrust{hosts: map[string]*testHost{"host-a": th}},
				Inventory: testPolicy(t), Now: func() time.Time { return now }}}

		heartbeat := func() map[string]string {
			GinkgoHelper()
			now = now.Add(time.Second)
			for range 2 { // the first reconcile may only add the finalizer
				_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(host)})
				Expect(err).NotTo(HaveOccurred())
			}
			got := &infravirtrigaudiov1beta1.Host{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(host), got)).To(Succeed())
			out := map[string]string{}
			for _, typ := range []string{HostConditionAgentStorePressure, HostConditionAgentStateDiskPressure} {
				if c := meta.FindStatusCondition(got.Status.Conditions, typ); c != nil {
					out[typ] = string(c.Status) + "/" + c.Reason
				}
			}
			return out
		}
		Expect(heartbeat()).To(Equal(map[string]string{HostConditionAgentStorePressure: "True/StoreFull",
			HostConditionAgentStateDiskPressure: "True/StateDiskLow"}))
		disk = diskReport(1<<39, 5000, false)
		Expect(heartbeat()).To(HaveKeyWithValue(HostConditionAgentStateDiskPressure, "False/StateDiskOK"))
		signed.hostErr = contracts.NewRetryableError("getHostInfo: connection refused", nil)
		Expect(heartbeat()).To(Equal(map[string]string{HostConditionAgentStorePressure: "True/StoreFull",
			HostConditionAgentStateDiskPressure: "Unknown/StateDiskStale"}))
		signed.hostErr = nil
		disk = diskReportNotMeasured()
		Expect(heartbeat()).To(HaveKeyWithValue(HostConditionAgentStateDiskPressure, "Unknown/StateDiskNotMeasured"))
		disk = diskReport(1<<39, 5000, false)
		Expect(heartbeat()).To(HaveKeyWithValue(HostConditionAgentStateDiskPressure, "False/StateDiskOK"))
	})
})
