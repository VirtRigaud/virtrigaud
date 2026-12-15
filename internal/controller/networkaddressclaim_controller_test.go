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
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/devgate"
	"github.com/projectbeskar/virtrigaud/internal/netclaim"
	"github.com/projectbeskar/virtrigaud/internal/obs/metrics"
)

var _ = Describe("NetworkAddressClaim controller", func() {
	var (
		ns       string
		recorder *record.FakeRecorder
	)
	ctx := context.Background()

	// policyInstalled says whether the gate of new reconcilers finds the
	// claims admission policy (a fake reader that holds it, or nothing).
	policyInstalled := true
	// newReconciler is a fresh controller instance (a manager restart).
	newReconciler := func() *NetworkAddressClaimReconciler {
		b := fake.NewClientBuilder().WithScheme(scheme.Scheme)
		if policyInstalled {
			p, pb := netclaim.Policy(testClaimsManager)
			b = b.WithObjects(p, pb)
		}
		return &NetworkAddressClaimReconciler{Client: k8sClient, APIReader: k8sClient, Recorder: recorder,
			Policy: &netclaim.PolicyGate{Reader: b.Build(), ManagerUsername: testClaimsManager}}
	}
	reconcileResult := func(name string) ctrl.Result {
		res, err := newReconciler().Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: name}})
		Expect(err).NotTo(HaveOccurred())
		return res
	}
	reconcileClaim := func(name string) { reconcileResult(name) }
	getClaim := func(name string) *infravirtrigaudiov1beta1.NetworkAddressClaim {
		c := &infravirtrigaudiov1beta1.NetworkAddressClaim{}
		err := k8sClient.Get(ctx, client.ObjectKey{Name: name}, c)
		if apierrors.IsNotFound(err) {
			return nil
		}
		Expect(err).NotTo(HaveOccurred())
		return c
	}
	newVM := func(name string) *infravirtrigaudiov1beta1.VirtualMachine {
		vm := &infravirtrigaudiov1beta1.VirtualMachine{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: infravirtrigaudiov1beta1.VirtualMachineSpec{
				ProviderRef:  infravirtrigaudiov1beta1.ObjectRef{Name: "ch"},
				ClassRef:     infravirtrigaudiov1beta1.ObjectRef{Name: "small"},
				ImportedDisk: &infravirtrigaudiov1beta1.ImportedDiskRef{DiskID: "disk-1", Format: "qcow2", Source: "manual"},
			},
		}
		Expect(k8sClient.Create(ctx, vm)).To(Succeed())
		return vm
	}
	// acquire claims an address for vm through the store and sets phase.
	acquire := func(vm *infravirtrigaudiov1beta1.VirtualMachine, last int, phase string) string {
		k, err := netclaim.IPKey("p-"+rand.String(8), 0, "198.51.100."+itoa(last))
		Expect(err).NotTo(HaveOccurred())
		s := &netclaim.Store{Client: k8sClient, Reader: k8sClient}
		h := netclaim.Holder{UID: vm.UID, Namespace: vm.Namespace, Name: vm.Name,
			Binding: infravirtrigaudiov1beta1.NetworkClaimBinding{Host: "host-a", ID: "0123456789abcdef0123456789abcdef"}}
		r, err := s.Acquire(ctx, h, []netclaim.Want{{Key: k, Interface: "net0"}})
		Expect(err).NotTo(HaveOccurred())
		Expect(r.Outcome).To(Equal(netclaim.Held))
		name := netclaim.Name(k)
		switch phase {
		case infravirtrigaudiov1beta1.NetworkClaimPhaseInUse:
			Expect(s.MarkInUse(ctx, h, []string{name})).To(Succeed())
		case infravirtrigaudiov1beta1.NetworkClaimPhaseReleasing:
			Expect(s.MarkInUse(ctx, h, []string{name})).To(Succeed())
			Expect(s.Apply(ctx, getClaim(name), netclaim.Decision{Action: netclaim.ActionReleasing,
				HoldReason: infravirtrigaudiov1beta1.NetworkClaimHoldHostUnreachable})).To(Succeed())
		}
		return name
	}
	deleteVM := func(vm *infravirtrigaudiov1beta1.VirtualMachine) {
		Expect(k8sClient.Delete(ctx, vm)).To(Succeed())
		Eventually(func() bool {
			return apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(vm), &infravirtrigaudiov1beta1.VirtualMachine{}))
		}).Should(BeTrue())
	}

	BeforeEach(func() {
		ns = "nac-" + rand.String(6)
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		recorder = record.NewFakeRecorder(16)
		policyInstalled = true
	})

	It("leaves the claims of a present owner alone, whatever their phase", func() {
		vm := newVM("web")
		var names []string
		for i, p := range []string{infravirtrigaudiov1beta1.NetworkClaimPhaseReserved, infravirtrigaudiov1beta1.NetworkClaimPhaseInUse,
			infravirtrigaudiov1beta1.NetworkClaimPhaseReleasing} {
			names = append(names, acquire(vm, 10+i, p))
		}
		for _, n := range names {
			before := getClaim(n).ResourceVersion
			reconcileClaim(n)
			reconcileClaim(n)
			Expect(getClaim(n).ResourceVersion).To(Equal(before), "no write")
		}
	})

	It("releases a never-sent Reserved claim of a deleted owner and orphans InUse and Releasing ones, for good", func() {
		vm := newVM("web")
		reserved := acquire(vm, 20, infravirtrigaudiov1beta1.NetworkClaimPhaseReserved)
		inUse := acquire(vm, 21, infravirtrigaudiov1beta1.NetworkClaimPhaseInUse)
		releasing := acquire(vm, 22, infravirtrigaudiov1beta1.NetworkClaimPhaseReleasing)
		deleteVM(vm)

		reconcileClaim(reserved)
		Expect(getClaim(reserved)).To(BeNil(), "never reached a host: released")
		for _, n := range []string{inUse, releasing} {
			reconcileClaim(n)
			c := getClaim(n)
			Expect(c).NotTo(BeNil())
			Expect(c.Status.Phase).To(Equal(infravirtrigaudiov1beta1.NetworkClaimPhaseOrphaned))
			Expect(c.Status.HoldReason).To(Equal(infravirtrigaudiov1beta1.NetworkClaimHoldOwnerGone))
			Expect(recorder.Events).To(Receive(ContainSubstring(EventReasonNetworkClaimOrphaned)))
		}
		// A restarted manager, again and again: an Orphaned claim stays.
		for i := 0; i < 3; i++ {
			for _, n := range []string{inUse, releasing} {
				before := getClaim(n).ResourceVersion
				reconcileClaim(n)
				Expect(getClaim(n).ResourceVersion).To(Equal(before))
			}
		}
		// A new VM of the same name (another uid) does not get the address.
		vm2 := newVM("web")
		reconcileClaim(inUse)
		Expect(getClaim(inUse).Status.Phase).To(Equal(infravirtrigaudiov1beta1.NetworkClaimPhaseOrphaned))
		k, err := netclaim.KeyOf(&getClaim(inUse).Spec)
		Expect(err).NotTo(HaveOccurred())
		r, err := (&netclaim.Store{Client: k8sClient, Reader: k8sClient}).Acquire(ctx, netclaim.Holder{UID: vm2.UID,
			Namespace: ns, Name: "web", Binding: infravirtrigaudiov1beta1.NetworkClaimBinding{Host: "host-a",
				ID: "0123456789abcdef0123456789abcdef"}}, []netclaim.Want{{Key: k, Interface: "net0"}})
		Expect(err).NotTo(HaveOccurred())
		Expect(r.Outcome).To(Equal(netclaim.Conflict))
	})

	It("orphans an InUse claim whose owner name now holds another VM", func() {
		vm := newVM("db")
		n := acquire(vm, 30, infravirtrigaudiov1beta1.NetworkClaimPhaseInUse)
		deleteVM(vm)
		newVM("db")
		reconcileClaim(n)
		Expect(getClaim(n).Status.Phase).To(Equal(infravirtrigaudiov1beta1.NetworkClaimPhaseOrphaned))
	})

	It("reports a claim the VirtualMachine controller orphans once, with one event and one metric increment", func() {
		orphanedTotal := func() float64 {
			families, err := metrics.GetRegistry().Gather()
			Expect(err).NotTo(HaveOccurred())
			for _, f := range families {
				if f.GetName() == "virtrigaud_network_claims_orphaned_total" && len(f.GetMetric()) == 1 {
					return f.GetMetric()[0].GetCounter().GetValue()
				}
			}
			return 0
		}
		vm := newVM("orphaned-by-vm")
		inUse := acquire(vm, 50, infravirtrigaudiov1beta1.NetworkClaimPhaseInUse)
		releasing := acquire(vm, 51, infravirtrigaudiov1beta1.NetworkClaimPhaseReleasing)
		vmr := &VirtualMachineReconciler{NetworkClaims: &netclaim.Store{Client: k8sClient, Reader: k8sClient}, Recorder: recorder}
		start := orphanedTotal()

		// The VM goes away without proof (force-delete, orphan-on-delete).
		for _, n := range []string{inUse, releasing} {
			Expect(vmr.settleClaim(ctx, getClaim(n), false, netclaim.ProofNone)).To(Succeed())
			Expect(getClaim(n).Status.Phase).To(Equal(infravirtrigaudiov1beta1.NetworkClaimPhaseOrphaned))
			Expect(recorder.Events).To(Receive(ContainSubstring(EventReasonNetworkClaimOrphaned)))
		}
		Expect(orphanedTotal() - start).To(BeEquivalentTo(2))

		// Settled again, and seen by the claim controller once the owner is
		// gone: neither counts nor reports the claims again.
		for _, n := range []string{inUse, releasing} {
			Expect(vmr.settleClaim(ctx, getClaim(n), false, netclaim.ProofNone)).To(Succeed())
		}
		deleteVM(vm)
		for _, n := range []string{inUse, releasing} {
			reconcileClaim(n)
			Expect(getClaim(n).Status.Phase).To(Equal(infravirtrigaudiov1beta1.NetworkClaimPhaseOrphaned))
		}
		Expect(orphanedTotal() - start).To(BeEquivalentTo(2))
		Expect(recorder.Events).NotTo(Receive())
	})

	It("finishes a release the manager started, and does not act on a mismatched object", func() {
		vm := newVM("app")
		// Released and deleted, finalizer not removed yet (crash).
		n := acquire(vm, 40, infravirtrigaudiov1beta1.NetworkClaimPhaseReserved)
		c := getClaim(n)
		c.Status.Phase = infravirtrigaudiov1beta1.NetworkClaimPhaseReleased
		Expect(k8sClient.Status().Update(ctx, c)).To(Succeed())
		Expect(k8sClient.Delete(ctx, c)).To(Succeed())
		reconcileClaim(n)
		Expect(getClaim(n)).To(BeNil())
		// Released, not deleted yet (crash), owner present: completed.
		n = acquire(vm, 42, infravirtrigaudiov1beta1.NetworkClaimPhaseInUse)
		c = getClaim(n)
		c.Status.Phase = infravirtrigaudiov1beta1.NetworkClaimPhaseReleased
		Expect(k8sClient.Status().Update(ctx, c)).To(Succeed())
		reconcileClaim(n)
		Expect(getClaim(n)).To(BeNil())

		// An object under a claim name that is not its key's name.
		k, err := netclaim.IPKey("p-"+rand.String(8), 0, "198.51.100.41")
		Expect(err).NotTo(HaveOccurred())
		bad := &infravirtrigaudiov1beta1.NetworkAddressClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "ip4-00000000000000000000000000000000", Finalizers: []string{infravirtrigaudiov1beta1.NetworkClaimFinalizer}},
			Spec: infravirtrigaudiov1beta1.NetworkAddressClaimSpec{Type: k.Type, Segment: netclaim.SegmentOf(k), Address: k.Address,
				Owner: infravirtrigaudiov1beta1.NetworkClaimOwner{UID: "gone", Namespace: ns, Name: "gone", Interface: "net0",
					Binding: infravirtrigaudiov1beta1.NetworkClaimBinding{Host: "h", ID: "0123456789abcdef0123456789abcdef"}}},
		}
		Expect(k8sClient.Create(ctx, bad)).To(Succeed())
		before := getClaim(bad.Name).ResourceVersion
		reconcileClaim(bad.Name)
		Expect(getClaim(bad.Name).ResourceVersion).To(Equal(before))
		Expect(recorder.Events).To(Receive(ContainSubstring(EventReasonNetworkClaimCollision)))
		// Clean up the hand-made object.
		c = getClaim(bad.Name)
		c.Finalizers = nil
		Expect(k8sClient.Update(ctx, c)).To(Succeed())
		Expect(k8sClient.Delete(ctx, c)).To(Succeed())
	})

	It("keeps the finalizer of a claim deleted without the manager's release, with or without the policy", func() {
		vm := newVM("cache")
		inUse := acquire(vm, 50, infravirtrigaudiov1beta1.NetworkClaimPhaseInUse)
		orphan := acquire(vm, 51, infravirtrigaudiov1beta1.NetworkClaimPhaseInUse)
		deleteVM(vm)
		reconcileClaim(orphan)
		Expect(getClaim(orphan).Status.Phase).To(Equal(infravirtrigaudiov1beta1.NetworkClaimPhaseOrphaned))
		Expect(recorder.Events).To(Receive(ContainSubstring(EventReasonNetworkClaimOrphaned)))
		// No admission policy in this API server: a cluster administrator
		// deletes both claims.
		for _, n := range []string{inUse, orphan} {
			Expect(k8sClient.Delete(ctx, getClaim(n))).To(Succeed())
		}
		for _, installed := range []bool{true, false} {
			policyInstalled = installed
			for _, n := range []string{inUse, orphan} {
				reconcileClaim(n)
				reconcileClaim(n)
				c := getClaim(n)
				Expect(c).NotTo(BeNil())
				Expect(c.Finalizers).To(ConsistOf(infravirtrigaudiov1beta1.NetworkClaimFinalizer))
				Expect(c.Status.Phase).NotTo(Equal(infravirtrigaudiov1beta1.NetworkClaimPhaseReleased))
				Expect(recorder.Events).To(Receive(ContainSubstring(EventReasonNetworkClaimUnreleasedDelete)))
			}
		}
		// Clean up.
		for _, n := range []string{inUse, orphan} {
			c := getClaim(n)
			c.Finalizers = nil
			Expect(k8sClient.Update(ctx, c)).To(Succeed())
		}
	})

	It("changes no claim while the admission policy is missing", func() {
		vm := newVM("gate")
		reserved := acquire(vm, 60, infravirtrigaudiov1beta1.NetworkClaimPhaseReserved)
		inUse := acquire(vm, 61, infravirtrigaudiov1beta1.NetworkClaimPhaseInUse)
		deleteVM(vm)
		policyInstalled = false
		for _, n := range []string{reserved, inUse} {
			before := getClaim(n).ResourceVersion
			Expect(reconcileResult(n).RequeueAfter).To(Equal(networkClaimPolicyRetryInterval))
			Expect(getClaim(n).ResourceVersion).To(Equal(before))
			Expect(recorder.Events).To(Receive(ContainSubstring(EventReasonNetworkClaimPolicyUnverified)))
		}
		// Restored: the owner-gone rows apply.
		policyInstalled = true
		reconcileClaim(reserved)
		Expect(getClaim(reserved)).To(BeNil())
		reconcileClaim(inUse)
		Expect(getClaim(inUse).Status.Phase).To(Equal(infravirtrigaudiov1beta1.NetworkClaimPhaseOrphaned))
	})
})

// testClaimsManager is the manager identity of the claim controller tests'
// policy gate.
const testClaimsManager = "system:serviceaccount:virtrigaud-system:virtrigaud-controller-manager"

// itoa formats a small int.
func itoa(i int) string { return fmt.Sprint(i) }

var _ = Describe("CheckNetworkClaimsFlag", func() {
	It("refuses the flag in a release build only", func() {
		Expect(CheckNetworkClaimsFlag(false)).To(Succeed())
		if devgate.Compiled {
			Expect(CheckNetworkClaimsFlag(true)).To(Succeed())
		} else {
			Expect(CheckNetworkClaimsFlag(true)).To(MatchError(errNetworkClaimsRelease))
		}
	})
})
