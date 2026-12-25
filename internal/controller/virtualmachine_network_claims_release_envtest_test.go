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
	"net"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	fakeclient "sigs.k8s.io/controller-runtime/pkg/client/fake"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/k8s"
	"github.com/projectbeskar/virtrigaud/internal/netcatalog"
	"github.com/projectbeskar/virtrigaud/internal/netclaim"
	"github.com/projectbeskar/virtrigaud/internal/netmac"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// allowConsumerRelease lets the Provider's consumers force-delete and
// orphan-on-delete their VMs.
func (e *netEnv) allowConsumerRelease(ctx context.Context) {
	Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
		p := &infravirtrigaudiov1beta1.Provider{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(e.provider), p)).To(Succeed())
		p.Annotations = map[string]string{infravirtrigaudiov1beta1.ProviderAllowConsumerOrphanOnDeleteAnnotation: "true"}
		return k8sClient.Update(ctx, p)
	})).To(Succeed())
}

// dropClaim removes a claim as an administrator would without the
// admission policy (finalizer and all).
func dropClaim(ctx context.Context, name string) {
	Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
		c := &infravirtrigaudiov1beta1.NetworkAddressClaim{}
		if err := k8sClient.Get(ctx, client.ObjectKey{Name: name}, c); err != nil {
			return client.IgnoreNotFound(err)
		}
		c.Finalizers = nil
		return client.IgnoreNotFound(k8sClient.Update(ctx, c))
	})).To(Succeed())
	Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &infravirtrigaudiov1beta1.NetworkAddressClaim{
		ObjectMeta: metav1.ObjectMeta{Name: name}}))).To(Succeed())
}

// expectNoClaims waits until uid owns no claim.
func expectNoClaims(ctx context.Context, uid types.UID) {
	Eventually(func(g Gomega) {
		g.Expect(claimsOf(ctx, g, uid)).To(BeEmpty())
	}, "30s", "100ms").Should(Succeed())
}

var _ = Describe("Network address claims: release, redelivery and power (envtest, development build)", func() {
	ctx := context.Background()

	It("releases the claims of a VM deleted after a restart between its claims and its Create (never-placed proof)", func() {
		e := newClaimsEnv(ctx)
		crashed := make(chan struct{})
		stop := e.startManager(ctx, crashAt(crashAfterClaimsInUse, contracts.OperationKindCreate, crashed))
		key := e.createAddressedVM(ctx, "p3-crash", "192.0.2.80")
		Eventually(crashed, "30s").Should(BeClosed())
		stop()
		vm := getIdentityVM(ctx, Default, key)
		expectClaims(ctx, vm.UID, infravirtrigaudiov1beta1.NetworkClaimPhaseInUse, nil, keysOf(vm.UID, 0, "192.0.2.80")...)

		Expect(k8sClient.Delete(ctx, vm)).To(Succeed())
		e.startManager(ctx, nil)
		e.waitDeleted(ctx, key)
		expectNoClaims(ctx, vm.UID)
		Expect(e.called(providerv1.Provider_Create_FullMethodName)).To(BeZero())
	})

	It("sends a power-on with the MAC and addresses the VM holds", func() {
		e := newClaimsEnv(ctx)
		e.startManager(ctx, nil)
		key := e.createAddressedVM(ctx, "power", "192.0.2.82")
		vm := e.waitCreated(ctx, key)
		e.patchVM(ctx, key, func(vm *infravirtrigaudiov1beta1.VirtualMachine) {
			vm.Spec.PowerState = infravirtrigaudiov1beta1.PowerStateOn
		})
		e.waitPowerState(ctx, key, infravirtrigaudiov1beta1.ObservedPowerStateOn)
		auths := e.netAuthsOf(providerv1.Provider_Power_FullMethodName)
		Expect(auths).NotTo(BeEmpty())
		nic := auths[len(auths)-1].GetNics()[0]
		Expect(net.HardwareAddr(nic.GetMac()).String()).To(Equal(netmac.Derive(string(vm.UID), "net0", 0).String()))
		Expect(nic.GetAddresses()).To(HaveLen(1))
		Expect(net.IP(nic.GetAddresses()[0].GetIp()).String()).To(Equal("192.0.2.82"))
		expectClaims(ctx, vm.UID, infravirtrigaudiov1beta1.NetworkClaimPhaseInUse, nil, keysOf(vm.UID, 0, "192.0.2.82")...)
	})

	It("does not deliver again a lost power-on whose claims the VM no longer holds", func() {
		e := newClaimsEnv(ctx)
		e.startManager(ctx, nil)
		key := e.createAddressedVM(ctx, "lost-power", "192.0.2.83")
		vm := e.waitCreated(ctx, key)
		lost := status.Error(codes.Unavailable, "lost in transit")
		e.failPower.Store(&lost)
		before := e.delivered(providerv1.Provider_Power_FullMethodName)
		e.patchVM(ctx, key, func(vm *infravirtrigaudiov1beta1.VirtualMachine) {
			vm.Spec.PowerState = infravirtrigaudiov1beta1.PowerStateOn
		})
		var a *infravirtrigaudiov1beta1.OperationAttempt
		Eventually(func(g Gomega) {
			g.Expect(e.delivered(providerv1.Provider_Power_FullMethodName)).To(BeNumerically(">", before))
			a = findAttempt(getIdentityVM(ctx, g, key), contracts.OperationKindPowerOn)
			g.Expect(a).NotTo(BeNil())
		}, "30s", "100ms").Should(Succeed())
		// The address claim disappears (deleted without the manager).
		ik, err := netclaim.IPKey(netEnvPhysnet, 120, "192.0.2.83")
		Expect(err).NotTo(HaveOccurred())
		dropClaim(ctx, netclaim.Name(ik))
		Eventually(func(g Gomega) {
			got := findAttempt(getIdentityVM(ctx, g, key), contracts.OperationKindPowerOn)
			g.Expect(got.OpID).NotTo(BeEmpty())
			if got.OpID == a.OpID {
				g.Expect(got.Outcome).To(Equal(infravirtrigaudiov1beta1.OperationAttemptOutcomeSuperseded))
			}
		}, "40s", "100ms").Should(Succeed())
		deliveriesOf := func(opID string) int {
			e.opIDsMu.Lock()
			defer e.opIDsMu.Unlock()
			n := 0
			for _, id := range e.opIDsByMethod[providerv1.Provider_Power_FullMethodName] {
				if id == opID {
					n++
				}
			}
			return n
		}
		sent := deliveriesOf(a.OpID)
		e.failPower.Store(nil)
		Consistently(func(g Gomega) {
			g.Expect(e.target.FinishTasks()).To(Succeed())
			g.Expect(deliveriesOf(a.OpID)).To(Equal(sent), "the stored request is never delivered again")
		}, "5s", "250ms").Should(Succeed())
		// A later power-on is a new attempt, with the address claimed again.
		Eventually(func(g Gomega) {
			g.Expect(e.target.FinishTasks()).To(Succeed())
			g.Expect(getIdentityVM(ctx, g, key).Status.PowerState).To(Equal(infravirtrigaudiov1beta1.ObservedPowerStateOn))
		}, "60s", "250ms").Should(Succeed())
		expectClaims(ctx, vm.UID, infravirtrigaudiov1beta1.NetworkClaimPhaseInUse, nil, keysOf(vm.UID, 0, "192.0.2.83")...)
	})

	It("leaves the claims of an orphan-on-delete VM Orphaned", func() {
		e := newClaimsEnv(ctx)
		e.allowConsumerRelease(ctx)
		e.startManager(ctx, nil)
		key := e.createAddressedVM(ctx, "orphaned", "192.0.2.84")
		vm := e.waitCreated(ctx, key)
		e.patchVM(ctx, key, func(vm *infravirtrigaudiov1beta1.VirtualMachine) {
			vm.Annotations = map[string]string{infravirtrigaudiov1beta1.VirtualMachineOrphanOnDeleteAnnotation: "true"}
		})
		Expect(k8sClient.Delete(ctx, vm)).To(Succeed())
		Eventually(func() error {
			return k8sClient.Get(ctx, key, &infravirtrigaudiov1beta1.VirtualMachine{})
		}, "30s", "100ms").Should(HaveOccurred())
		expectClaims(ctx, vm.UID, infravirtrigaudiov1beta1.NetworkClaimPhaseOrphaned, nil, keysOf(vm.UID, 0, "192.0.2.84")...)
	})

	It("releases a force-deleted VM even while the claims admission policy cannot be verified, and releases no claim",
		func() {
			e := newClaimsEnv(ctx)
			e.allowConsumerRelease(ctx)
			stop := e.startManager(ctx, nil)
			key := e.createAddressedVM(ctx, "nopolicy", "192.0.2.85")
			vm := e.waitCreated(ctx, key)
			stop()
			// A manager whose policy check fails (the policy is missing).
			e.claims = &netclaim.PolicyGate{ManagerUsername: claimsTestManager,
				Reader: fakeclient.NewClientBuilder().WithScheme(k8sClient.Scheme()).Build()}
			e.startManager(ctx, nil)
			Expect(e.target.SetHostReachable("host-a", false)).To(Succeed())
			Expect(k8sClient.Delete(ctx, vm)).To(Succeed())
			// The unreachable host gives no answer about the Delete: a
			// force-delete waits its bound, counted from the attempt.
			Eventually(func(g Gomega) {
				d := findAttempt(getIdentityVM(ctx, g, key), contracts.OperationKindDelete)
				g.Expect(d).NotTo(BeNil())
				// Its last transition before the clock is moved: the bound
				// counts from it.
				g.Expect(d.Phase).To(Equal(infravirtrigaudiov1beta1.OperationAttemptPhaseSent))
			}, "30s", "100ms").Should(Succeed())
			e.clockSkew.Store(int64(ForceReleaseDeleteAfter + time.Minute))
			e.patchVM(ctx, key, func(vm *infravirtrigaudiov1beta1.VirtualMachine) {
				vm.Annotations = map[string]string{forceDeleteAnnotation: "true"}
			})
			Eventually(func() error {
				return k8sClient.Get(ctx, key, &infravirtrigaudiov1beta1.VirtualMachine{})
			}, "30s", "100ms").Should(HaveOccurred(), "force-delete is not blocked by the claims")
			// Nothing was released: the claims stay for the claim controller
			// to orphan.
			expectClaims(ctx, vm.UID, infravirtrigaudiov1beta1.NetworkClaimPhaseInUse, nil, keysOf(vm.UID, 0, "192.0.2.85")...)
		})
})

var _ = Describe("Network address claims of a binding the VM left (envtest, development build)", func() {
	ctx := context.Background()

	// left is a VM (not stored) pending on host-b under binding id, with
	// one NIC on claimEntry() configuring 192.0.2.90, whose claims were made
	// InUse for host-a under the same binding id; r is a reconciler with the
	// claim store; g its resolved gate.
	left := func(edit func(*infravirtrigaudiov1beta1.VirtualMachine)) (*VirtualMachineReconciler,
		*infravirtrigaudiov1beta1.VirtualMachine, networkGate) {
		id := "0123456789abcdef0123456789abcd" + string(uuid.NewUUID())[:2]
		vm := &infravirtrigaudiov1beta1.VirtualMachine{ObjectMeta: metav1.ObjectMeta{Name: "left", Namespace: "left-ns",
			UID: uuid.NewUUID()}}
		vm.Status.Placement = &infravirtrigaudiov1beta1.PlacementStatus{PendingHost: "host-b", PendingBindingID: id}
		if edit != nil {
			edit(vm)
		}
		n := netcatalog.NIC{Ref: infravirtrigaudiov1beta1.VMNetworkRef{Name: "eth0", IPAddress: "192.0.2.90", Prefix: 24},
			Attachment: &infravirtrigaudiov1beta1.VMNetworkAttachment{Spec: infravirtrigaudiov1beta1.VMNetworkAttachmentSpec{
				Network: infravirtrigaudiov1beta1.NetworkConfig{CloudHypervisor: &infravirtrigaudiov1beta1.CloudHypervisorNetworkConfig{
					CatalogEntry: netEnvEntry}}}}}
		d := netcatalog.Resolve(netcatalog.Request{Networks: []infrav1PoolNetworkRef{claimEntry()},
			Grant: netcatalog.Grant{PoolNamespace: "left-ns", Namespace: "left-ns"}, NICs: []netcatalog.NIC{n}, ClaimsAvailable: true})
		Expect(d.Reason).To(Equal(k8s.ReasonNetworkAuthorized), d.Message)
		g := networkGate{applies: true, decision: d}
		s := &netclaim.Store{Client: k8sClient, Reader: k8sClient}
		r := &VirtualMachineReconciler{Client: k8sClient, NetworkClaims: s, NetworkClaimPolicy: claimsPolicy()}
		old := netclaim.Holder{UID: vm.UID, Namespace: vm.Namespace, Name: vm.Name,
			Binding: infravirtrigaudiov1beta1.NetworkClaimBinding{Host: "host-a", ID: id}}
		wants, err := d.ClaimWants(string(vm.UID), nil)
		Expect(err).NotTo(HaveOccurred())
		res, err := s.Acquire(ctx, old, wants)
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Outcome).To(Equal(netclaim.Held))
		var names []string
		for _, c := range res.Claims {
			names = append(names, c.Name)
		}
		Expect(s.MarkInUse(ctx, old, names)).To(Succeed())
		DeferCleanup(func() {
			for _, n := range names {
				dropClaim(ctx, n)
			}
		})
		return r, vm, g
	}

	It("releases them when no Create attempt was recorded, and claims the addresses for the new binding", func() {
		r, vm, g := left(nil)
		held, refusal := r.acquireNetworkClaims(ctx, vm, claimTestProvider(vm), g, "host-b", true)
		Expect(refusal).To(BeNil())
		Expect(held.names).To(HaveLen(2))
		for _, n := range held.names {
			c, err := r.NetworkClaims.Get(ctx, n)
			Expect(err).NotTo(HaveOccurred())
			// The new claims record their Host's namespace and Provider.
			Expect(c.Spec.Owner.HostRef).To(Equal(&infravirtrigaudiov1beta1.NetworkClaimHostRef{Namespace: vm.Namespace,
				ProviderUID: string(claimTestProvider(vm).UID)}))
		}
		expectClaims(ctx, vm.UID, infravirtrigaudiov1beta1.NetworkClaimPhaseReserved,
			&infravirtrigaudiov1beta1.NetworkClaimBinding{Host: "host-b", ID: vm.Status.Placement.PendingBindingID},
			keysOf(vm.UID, 0, "192.0.2.90")...)
	})

	DescribeTable("keeps them, and holds the VM ClaimHeldByPreviousBinding, when something may run under them",
		func(edit func(*infravirtrigaudiov1beta1.VirtualMachine)) {
			r, vm, g := left(edit)
			_, refusal := r.acquireNetworkClaims(ctx, vm, claimTestProvider(vm), g, "host-b", true)
			Expect(refusal).NotTo(BeNil())
			Expect(refusal.decision.Reason).To(Equal(k8s.ReasonNetworkClaimPreviousBinding))
			expectClaims(ctx, vm.UID, infravirtrigaudiov1beta1.NetworkClaimPhaseInUse,
				&infravirtrigaudiov1beta1.NetworkClaimBinding{Host: "host-a", ID: vm.Status.Placement.PendingBindingID},
				keysOf(vm.UID, 0, "192.0.2.90")...)
		},
		Entry("a Create attempt was recorded under them", func(vm *infravirtrigaudiov1beta1.VirtualMachine) {
			vm.Status.OperationAttempts = []infravirtrigaudiov1beta1.OperationAttempt{{
				Kind: infravirtrigaudiov1beta1.OperationAttemptKindCreate, Attempt: 1, HostID: "host-a",
				BindingID: vm.Status.Placement.PendingBindingID, Phase: infravirtrigaudiov1beta1.OperationAttemptPhaseSent}}
		}),
		Entry("the pending host was found by the own-domain lookup", func(vm *infravirtrigaudiov1beta1.VirtualMachine) {
			vm.Status.Placement.Reason = reattachReasonPrefix + " found"
		}),
	)
})

// infrav1PoolNetworkRef shortens the catalogue entry type.
type infrav1PoolNetworkRef = infravirtrigaudiov1beta1.PoolNetworkRef

// claimTestProvider is a Provider of vm's namespace for the claims' host
// identity.
func claimTestProvider(vm *infravirtrigaudiov1beta1.VirtualMachine) *infravirtrigaudiov1beta1.Provider {
	return &infravirtrigaudiov1beta1.Provider{ObjectMeta: metav1.ObjectMeta{Namespace: vm.Namespace, Name: "claims-provider",
		UID: "0f0f0f0f-0000-0000-0000-000000000001"}}
}
