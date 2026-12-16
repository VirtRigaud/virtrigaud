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
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"google.golang.org/protobuf/proto"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
	"github.com/projectbeskar/virtrigaud/test/conformance/clustered/fake"
)

// tamperingResidueClient relays the clustered fake's answers, and alters the
// residue report of a signed host answer after the host signed it while
// tamper is set (a relay that changes what the host said).
type tamperingResidueClient struct {
	ownerFilterClient
	mu     *sync.Mutex
	tamper *bool
	asked  *[]uint32
}

func (c tamperingResidueClient) HostAnswer(ctx context.Context, q contracts.HostAnswerQuery) (contracts.HostInfo, contracts.SignedRead, error) {
	info, read, err := c.ownerFilterClient.HostAnswer(ctx, q)
	c.mu.Lock()
	defer c.mu.Unlock()
	*c.asked = append(*c.asked, q.ResidueVersion)
	if *c.tamper && read.Answer != nil {
		read.Answer = tamperedResidueAnswer(GinkgoT(), read.Answer)
	}
	return info, read, err
}

// These specs run the Host controller's heartbeat against the clustered fake
// in operation-identity mode, over the real gRPC client and a real
// apiserver: the host's signed residue report becomes Host.status.agentResidue
// and the HostResidue condition, only from a verified answer, and only when
// its content changes.
var _ = Describe("Host residue report over the signed host answer (envtest)", func() {
	ctx := context.Background()

	It("mirrors a verified report, writes nothing of it when unchanged, and ignores an unverified one", func() {
		var mu sync.Mutex
		report := residueTestReport(residueTAP(1, providerv1.ResidueClass_RESIDUE_CLASS_UNRECORDED))
		// The manager's clock, and when the host's agent took its snapshot:
		// the report's age follows them, as a real agent's does.
		now := time.Now()
		taken := now
		clock := func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return now
		}
		advance := func(d time.Duration) {
			mu.Lock()
			defer mu.Unlock()
			now = now.Add(d)
		}
		current := func() *providerv1.ResidueReport {
			mu.Lock()
			defer mu.Unlock()
			r := proto.CloneOf(report)
			r.SnapshotAgeSeconds = uint32(now.Sub(taken) / time.Second)
			return r
		}
		e := newIdentityEnv(ctx, fake.WithHostResidue(current))
		tamper := false
		var asked []uint32
		relay, ok := e.client.(ownerFilterClient)
		Expect(ok).To(BeTrue())
		client := tamperingResidueClient{ownerFilterClient: relay, mu: &mu, tamper: &tamper, asked: &asked}
		answers := &HostAnswers{Trust: e.trust, Inventory: DefaultHostInventoryPolicy(), Now: clock}
		r := &HostReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), RemoteResolver: &stubResolver{provider: client},
			HostAnswers: answers}
		key := types.NamespacedName{Namespace: e.ns, Name: "host-a"}
		heartbeat := func() *infravirtrigaudiov1beta1.Host {
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			h := &infravirtrigaudiov1beta1.Host{}
			Expect(k8sClient.Get(ctx, key, h)).To(Succeed())
			return h
		}
		residueCond := func(h *infravirtrigaudiov1beta1.Host) *metav1.Condition {
			c := meta.FindStatusCondition(h.Status.Conditions, infravirtrigaudiov1beta1.HostConditionResidue)
			Expect(c).NotTo(BeNil())
			return c
		}

		// A verified report: the mirror and the condition, by opaque ids.
		h := heartbeat()
		Expect(asked).To(ContainElement(hostidentity.ResidueVersion))
		Expect(meta.IsStatusConditionTrue(h.Status.Conditions, HostConditionAgentAnswer)).To(BeTrue())
		c := residueCond(h)
		Expect(c.Status).To(Equal(metav1.ConditionTrue))
		Expect(c.Reason).To(Equal(infravirtrigaudiov1beta1.HostReasonResidueUnrecorded))
		Expect(h.Status.AgentResidue).NotTo(BeNil())
		Expect(h.Status.AgentResidue.Placements).To(HaveLen(1))
		Expect(h.Status.AgentResidue.Placements[0].VMUID).To(Equal("7d1e0000-0000-4000-8000-000000000001"))
		raw, err := json.Marshal(h.Status)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(raw)).NotTo(ContainSubstring(residueOwner), "the recorded owner never reaches the Host's status")
		first := h.Status.AgentResidue.DeepCopy()

		// The same report a minute later: agentResidue is not rewritten.
		advance(time.Minute)
		h = heartbeat()
		Expect(h.Status.AgentResidue).To(Equal(first))
		Expect(residueCond(h).LastTransitionTime).To(Equal(c.LastTransitionTime))

		// A report altered in transit: the answer is not verified; the
		// Host's mirror stays as the last verified answer left it, and its
		// verdict is no longer presented as current (Unknown/Stale).
		mu.Lock()
		report = residueTestReport(residueTAP(1, providerv1.ResidueClass_RESIDUE_CLASS_INCONSISTENT))
		taken, tamper = now, true
		mu.Unlock()
		advance(time.Minute)
		h = heartbeat()
		Expect(meta.IsStatusConditionTrue(h.Status.Conditions, HostConditionAgentAnswer)).To(BeFalse())
		Expect(h.Status.AgentResidue).To(Equal(first))
		Expect(residueCond(h).Status).To(Equal(metav1.ConditionUnknown))
		Expect(residueCond(h).Reason).To(Equal(infravirtrigaudiov1beta1.HostReasonResidueStale))

		// The same change, verified: a new observation.
		mu.Lock()
		tamper = false
		mu.Unlock()
		advance(time.Minute)
		h = heartbeat()
		Expect(residueCond(h).Reason).To(Equal(infravirtrigaudiov1beta1.HostReasonResidueInconsistent))
		Expect(h.Status.AgentResidue.ObservedAt).NotTo(Equal(first.ObservedAt))
		Expect(h.Status.AgentResidue.Placements[0].Class).To(Equal(infravirtrigaudiov1beta1.HostResidueInconsistent))
	})
})
