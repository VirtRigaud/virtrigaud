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
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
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

// These specs run the network address claims of Cloud Hypervisor VMs end to
// end (development build): the netEnv world (a tenant VM on a catalogue
// entry of the infrastructure namespace's HostPool), with a manager that
// claims MACs and addresses in the real API server. The claims admission
// policy check reads a policy installed for the manager in a fake reader
// (installing the real policy would refuse every other spec's claims).

const claimsTestManager = "system:serviceaccount:virtrigaud-system:manager"

// claimsPolicy is a policy gate that verifies (the policy as installed).
func claimsPolicy() *netclaim.PolicyGate {
	p, pb := netclaim.Policy(claimsTestManager)
	r := fakeclient.NewClientBuilder().WithScheme(k8sClient.Scheme()).WithObjects(p, pb).Build()
	return &netclaim.PolicyGate{Reader: r, ManagerUsername: claimsTestManager}
}

// claimEntry is the catalogue entry with an IPv4 address policy.
func claimEntry() infravirtrigaudiov1beta1.PoolNetworkRef {
	e := catalogueEntry(120)
	e.IPv4 = &infravirtrigaudiov1beta1.CatalogAddressPolicy{Prefixes: []string{"192.0.2.0/24"}}
	return e
}

// newClaimsEnv is a granted netEnv whose managers claim addresses, on a
// catalogue entry that permits 192.0.2.0/24. Every claim of its tenant is
// removed (finalizer and all) when the spec ends.
func newClaimsEnv(ctx context.Context) *netEnv {
	e := newNetEnv(ctx, true)
	e.claims = claimsPolicy()
	e.setCatalogue(ctx, claimEntry())
	DeferCleanup(func() {
		var l infravirtrigaudiov1beta1.NetworkAddressClaimList
		Expect(k8sClient.List(ctx, &l)).To(Succeed())
		for i := range l.Items {
			if l.Items[i].Spec.Owner.Namespace != e.tenant {
				continue
			}
			key := client.ObjectKeyFromObject(&l.Items[i])
			Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
				c := &infravirtrigaudiov1beta1.NetworkAddressClaim{}
				if err := k8sClient.Get(ctx, key, c); err != nil {
					return client.IgnoreNotFound(err)
				}
				c.Finalizers = nil
				return client.IgnoreNotFound(k8sClient.Update(ctx, c))
			})).To(Succeed())
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &l.Items[i]))).To(Succeed())
		}
	})
	return e
}

// createAddressedVM creates a tenant VM whose NIC configures address.
func (e *netEnv) createAddressedVM(ctx context.Context, name, address string) client.ObjectKey {
	vm := &infravirtrigaudiov1beta1.VirtualMachine{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: e.tenant},
		Spec: infravirtrigaudiov1beta1.VirtualMachineSpec{
			ProviderRef: infravirtrigaudiov1beta1.ObjectRef{Name: e.provider.Name, Namespace: e.ns},
			ClassRef:    infravirtrigaudiov1beta1.ObjectRef{Name: "small"},
			ImageRef:    &infravirtrigaudiov1beta1.ObjectRef{Name: "test-image"},
			PowerState:  infravirtrigaudiov1beta1.PowerStateOff,
			Networks: []infravirtrigaudiov1beta1.VMNetworkRef{{Name: "eth0", IPAddress: address, Prefix: 24,
				NetworkRef: &infravirtrigaudiov1beta1.ObjectRef{Name: "prod-net"}}},
		},
	}
	Expect(k8sClient.Create(ctx, vm)).To(Succeed())
	return client.ObjectKeyFromObject(vm)
}

// nudge re-drives the Provider's VMs now (a HostPool spec change), instead
// of waiting for a hold's recheck.
func (e *netEnv) nudge(ctx context.Context) {
	e.setCatalogue(ctx, claimEntry(), infravirtrigaudiov1beta1.PoolNetworkRef{Name: "nudge-" + string(uuid.NewUUID())[:8]})
}

// claimsOf lists the claims owned by uid.
func claimsOf(ctx context.Context, g Gomega, uid types.UID) []infravirtrigaudiov1beta1.NetworkAddressClaim {
	var l infravirtrigaudiov1beta1.NetworkAddressClaimList
	g.Expect(k8sClient.List(ctx, &l, client.MatchingLabels{infravirtrigaudiov1beta1.NetworkClaimOwnerUIDLabel: string(uid)})).
		To(Succeed())
	return l.Items
}

// expectClaims waits until uid owns exactly the claims of keys, each in
// phase, bound to binding (when set) and NIC eth0.
func expectClaims(ctx context.Context, uid types.UID, phase string, binding *infravirtrigaudiov1beta1.NetworkClaimBinding,
	keys ...netclaim.Key) {
	Eventually(func(g Gomega) {
		cs := claimsOf(ctx, g, uid)
		names := map[string]bool{}
		for i := range cs {
			c := &cs[i]
			names[c.Name] = true
			g.Expect(c.Status.Phase).To(Equal(phase), c.Name)
			g.Expect(c.Spec.Owner.Interface).To(Equal("eth0"))
			if binding != nil {
				g.Expect(c.Spec.Owner.Binding).To(Equal(*binding))
			}
		}
		want := map[string]bool{}
		for _, k := range keys {
			want[netclaim.Name(k)] = true
		}
		g.Expect(names).To(Equal(want))
	}, "30s", "100ms").Should(Succeed())
}

// keysOf are the MAC (derived, alternate alt) and IPv4 address keys of a
// VM with uid.
func keysOf(uid types.UID, alt int, address string) []netclaim.Key {
	mk, err := netclaim.MACKey(netEnvPhysnet, netmac.Derive(string(uid), netcatalog.DerivedNICName(0), alt).String())
	Expect(err).NotTo(HaveOccurred())
	out := []netclaim.Key{mk}
	if address != "" {
		ik, err := netclaim.IPKey(netEnvPhysnet, 120, address)
		Expect(err).NotTo(HaveOccurred())
		out = append(out, ik)
	}
	return out
}

// faultyClaims fails claim writes of a kind while armed.
type faultyClaims struct {
	client.Client
	failCreate, failStatus atomic.Bool
	// conflictOrphan, while set, fails the next write that marks a claim
	// Orphaned with a Conflict (as a concurrent write to the claim does),
	// once.
	conflictOrphan atomic.Bool
}

// staleClaims is a claim reader whose next list of claims, once armed,
// finds none: a read that misses the claims another read then finds.
type staleClaims struct {
	client.Reader
	hideNext atomic.Bool
}

func (s *staleClaims) List(ctx context.Context, l client.ObjectList, opts ...client.ListOption) error {
	if cl, ok := l.(*infravirtrigaudiov1beta1.NetworkAddressClaimList); ok && s.hideNext.CompareAndSwap(true, false) {
		cl.Items = nil
		return nil
	}
	return s.Reader.List(ctx, l, opts...)
}

var errInjected = errors.New("injected claim store fault")

func (f *faultyClaims) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if _, ok := obj.(*infravirtrigaudiov1beta1.NetworkAddressClaim); ok && f.failCreate.Load() {
		return errInjected
	}
	return f.Client.Create(ctx, obj, opts...)
}

func (f *faultyClaims) Status() client.SubResourceWriter {
	return faultyStatus{SubResourceWriter: f.Client.Status(), f: f}
}

type faultyStatus struct {
	client.SubResourceWriter
	f *faultyClaims
}

func (s faultyStatus) Update(ctx context.Context, obj client.Object, opts ...client.SubResourceUpdateOption) error {
	if c, ok := obj.(*infravirtrigaudiov1beta1.NetworkAddressClaim); ok && s.f.failStatus.Load() &&
		c.Status.Phase == infravirtrigaudiov1beta1.NetworkClaimPhaseInUse {
		return errInjected
	}
	if c, ok := obj.(*infravirtrigaudiov1beta1.NetworkAddressClaim); ok &&
		c.Status.Phase == infravirtrigaudiov1beta1.NetworkClaimPhaseOrphaned && s.f.conflictOrphan.CompareAndSwap(true, false) {
		return apierrors.NewConflict(infravirtrigaudiov1beta1.GroupVersion.WithResource("networkaddressclaims").GroupResource(),
			c.Name, errors.New("the object has been modified"))
	}
	return s.SubResourceWriter.Update(ctx, obj, opts...)
}

var _ = Describe("Network address claims of Cloud Hypervisor VMs (envtest, development build)", func() {
	ctx := context.Background()

	It("claims the derived MAC and the configured address InUse before the Create, sends them, and releases them on a "+
		"signed deletion", func() {
		e := newClaimsEnv(ctx)
		e.startManager(ctx, nil)
		key := e.createAddressedVM(ctx, "owner", "192.0.2.10")
		vm := e.waitCreated(ctx, key)

		pl := vm.Status.Placement
		Expect(pl.BindingID).NotTo(BeEmpty())
		Expect(pl.PendingBindingID).To(Equal(pl.BindingID), "the binding drawn with the pending host is the Create's")
		expectClaims(ctx, vm.UID, infravirtrigaudiov1beta1.NetworkClaimPhaseInUse,
			&infravirtrigaudiov1beta1.NetworkClaimBinding{Host: "host-a", ID: pl.BindingID}, keysOf(vm.UID, 0, "192.0.2.10")...)
		Expect(conditionReasonOf(vm, k8s.ConditionNetworkAuthorized)).To(Equal(k8s.ReasonNetworkAuthorized))

		auths := e.netAuthsOf(providerv1.Provider_Create_FullMethodName)
		Expect(auths).To(HaveLen(1))
		nic := auths[0].GetNics()[0]
		Expect(net.HardwareAddr(nic.GetMac()).String()).To(Equal(netmac.Derive(string(vm.UID), "net0", 0).String()))
		Expect(nic.GetAddresses()).To(HaveLen(1))
		Expect(net.IP(nic.GetAddresses()[0].GetIp()).String()).To(Equal("192.0.2.10"))
		Expect(nic.GetAddresses()[0].GetPrefixLen()).To(Equal(uint32(24)))

		Expect(k8sClient.Delete(ctx, vm)).To(Succeed())
		e.waitDeleted(ctx, key)
		Eventually(func(g Gomega) {
			g.Expect(claimsOf(ctx, g, vm.UID)).To(BeEmpty(), "released with the host's signed deletion")
		}, "30s", "100ms").Should(Succeed())
	})

	It("releases a VM whose claims could not be settled right after its Delete Succeeded, keeping the Delete's intent "+
		"until the release", func() {
		e := newClaimsEnv(ctx)
		var f *faultyClaims
		e.claimClient = func(c client.Client) client.Client {
			f = &faultyClaims{Client: c}
			return f
		}
		stale := &staleClaims{}
		e.claimReader = func(r client.Reader) client.Reader {
			stale.Reader = r
			return stale
		}
		e.startManager(ctx, nil)
		key := e.createAddressedVM(ctx, "conflict", "192.0.2.60")
		vm := e.waitCreated(ctx, key)

		// Once the Delete Succeeded, the first read of the claims misses
		// them and the settling before the finalizer is removed then hits
		// a conflict: the finalizer is kept, and the next reconcile must
		// still find the Delete's intent to confirm the release.
		Expect(k8sClient.Delete(ctx, vm)).To(Succeed())
		Eventually(func(g Gomega) {
			d := findAttempt(getIdentityVM(ctx, g, key), contracts.OperationKindDelete)
			g.Expect(d).NotTo(BeNil())
			g.Expect(d.Phase).To(Equal(infravirtrigaudiov1beta1.OperationAttemptPhaseSent))
		}, "30s", "100ms").Should(Succeed())
		stale.hideNext.Store(true)
		f.conflictOrphan.Store(true)
		e.waitDeleted(ctx, key)
		Expect(stale.hideNext.Load()).To(BeFalse(), "a read missed the claims")
		Expect(f.conflictOrphan.Load()).To(BeFalse(), "the conflict was injected")
		Eventually(func(g Gomega) {
			g.Expect(claimsOf(ctx, g, vm.UID)).To(BeEmpty(), "released with the host's signed deletion")
		}, "30s", "100ms").Should(Succeed())
	})

	It("refuses a second tenant VM on an address another VM holds (AddressInUse), sends nothing for it, and creates it "+
		"once the address is released", func() {
		e := newClaimsEnv(ctx)
		e.startManager(ctx, nil)
		keyA := e.createAddressedVM(ctx, "holder-vm", "192.0.2.20")
		vmA := e.waitCreated(ctx, keyA)
		keyB := e.createAddressedVM(ctx, "latecomer", "192.0.2.20")

		expectNetworkReason(ctx, keyB, k8s.ReasonNetworkAddressInUse)
		Consistently(func(g Gomega) {
			g.Expect(e.called(providerv1.Provider_Create_FullMethodName)).To(Equal(int64(1)), "nothing is sent for the second")
			vmB := getIdentityVM(ctx, g, keyB)
			g.Expect(findAttempt(vmB, contracts.OperationKindCreate)).To(BeNil(), "no attempt is recorded")
			c := networkCondition(ctx, g, keyB)
			g.Expect(c.Message).NotTo(ContainSubstring(vmA.Name), "the message names no other VM")
			g.Expect(c.Message).NotTo(ContainSubstring(string(vmA.UID)))
			// Only its own MAC claim was made, and it is not kept.
			for _, cl := range claimsOf(ctx, g, vmB.UID) {
				g.Expect(cl.Spec.Type).To(Equal(infravirtrigaudiov1beta1.NetworkClaimTypeMAC))
			}
		}, "3s", "200ms").Should(Succeed())

		Expect(k8sClient.Delete(ctx, vmA)).To(Succeed())
		e.waitDeleted(ctx, keyA)
		e.nudge(ctx)
		vmB := e.waitCreated(ctx, keyB)
		expectClaims(ctx, vmB.UID, infravirtrigaudiov1beta1.NetworkClaimPhaseInUse, nil, keysOf(vmB.UID, 0, "192.0.2.20")...)
	})

	It("uses the next derivation when another VM holds the VM's derived MAC", func() {
		e := newClaimsEnv(ctx)
		key := e.createAddressedVM(ctx, "alt", "")
		vm := getIdentityVM(ctx, Default, key)
		// Another owner holds the VM's original derived MAC.
		other := netclaim.Holder{UID: "00000000-0000-0000-0000-00000000beef", Namespace: "elsewhere", Name: "other",
			Binding: infravirtrigaudiov1beta1.NetworkClaimBinding{Host: "host-z", ID: "0123456789abcdef0123456789abcdef"}}
		s := &netclaim.Store{Client: k8sClient, Reader: k8sClient}
		res, err := s.Acquire(ctx, other, []netclaim.Want{{Key: keysOf(vm.UID, 0, "")[0], Interface: "eth0"}})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Outcome).To(Equal(netclaim.Held))
		DeferCleanup(func() {
			for _, c := range res.Claims {
				got := &infravirtrigaudiov1beta1.NetworkAddressClaim{}
				if k8sClient.Get(ctx, client.ObjectKeyFromObject(c), got) == nil {
					got.Finalizers = nil
					_ = k8sClient.Update(ctx, got)
					_ = k8sClient.Delete(ctx, got)
				}
			}
		})

		e.startManager(ctx, nil)
		vm = e.waitCreated(ctx, key)
		expectClaims(ctx, vm.UID, infravirtrigaudiov1beta1.NetworkClaimPhaseInUse, nil, keysOf(vm.UID, 1, "")...)
		auths := e.netAuthsOf(providerv1.Provider_Create_FullMethodName)
		Expect(auths).To(HaveLen(1))
		Expect(net.HardwareAddr(auths[0].GetNics()[0].GetMac()).String()).
			To(Equal(netmac.Derive(string(vm.UID), "net0", 1).String()))
	})

	It("keeps the claims of a VM whose host is unreachable while it is deleted, and leaves them Orphaned on force-delete",
		func() {
			e := newClaimsEnv(ctx)
			e.startManager(ctx, nil)
			key := e.createAddressedVM(ctx, "unreachable", "192.0.2.30")
			vm := e.waitCreated(ctx, key)
			Expect(e.target.SetHostReachable("host-a", false)).To(Succeed())
			Expect(k8sClient.Delete(ctx, vm)).To(Succeed())

			Consistently(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, key, &infravirtrigaudiov1beta1.VirtualMachine{})).To(Succeed(), "the VM is held")
				cs := claimsOf(ctx, g, vm.UID)
				g.Expect(cs).To(HaveLen(2))
				for _, c := range cs {
					g.Expect(c.Status.Phase).To(Equal(infravirtrigaudiov1beta1.NetworkClaimPhaseInUse), "never released")
				}
			}, "3s", "200ms").Should(Succeed())

			// The Provider's administrator lets its consumers force-delete.
			Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
				p := &infravirtrigaudiov1beta1.Provider{}
				Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(e.provider), p)).To(Succeed())
				p.Annotations = map[string]string{infravirtrigaudiov1beta1.ProviderAllowConsumerOrphanOnDeleteAnnotation: "true"}
				return k8sClient.Update(ctx, p)
			})).To(Succeed())
			// The Delete could not be sent: a force-delete waits its bound.
			e.clockSkew.Store(int64(ForceReleaseDeleteAfter + time.Minute))
			e.patchVM(ctx, key, func(vm *infravirtrigaudiov1beta1.VirtualMachine) {
				vm.Annotations = map[string]string{forceDeleteAnnotation: "true"}
			})
			Eventually(func() error {
				return k8sClient.Get(ctx, key, &infravirtrigaudiov1beta1.VirtualMachine{})
			}, "30s", "100ms").Should(HaveOccurred(), "force-delete releases the VM")
			expectClaims(ctx, vm.UID, infravirtrigaudiov1beta1.NetworkClaimPhaseOrphaned, nil, keysOf(vm.UID, 0, "192.0.2.30")...)
			for _, c := range claimsOf(ctx, Default, vm.UID) {
				Expect(c.Finalizers).To(ContainElement(infravirtrigaudiov1beta1.NetworkClaimFinalizer), "the address stays taken")
				Expect(c.Status.HoldReason).To(Equal(infravirtrigaudiov1beta1.NetworkClaimHoldOwnerGone))
			}
		})

	DescribeTable("a manager restarted between the claims and the Create creates the VM once, with its claims",
		func(point operationCrashPoint, phase string) {
			e := newClaimsEnv(ctx)
			crashed := make(chan struct{})
			stop := e.startManager(ctx, crashAt(point, contracts.OperationKindCreate, crashed))
			key := e.createAddressedVM(ctx, "restart", "192.0.2.40")
			Eventually(crashed, "30s").Should(BeClosed())
			stop()

			vm := getIdentityVM(ctx, Default, key)
			Expect(findAttempt(vm, contracts.OperationKindCreate)).To(BeNil(), "no attempt was recorded")
			Expect(e.called(providerv1.Provider_Create_FullMethodName)).To(BeZero(), "nothing was sent")
			expectClaims(ctx, vm.UID, phase, nil, keysOf(vm.UID, 0, "192.0.2.40")...)

			e.startManager(ctx, nil)
			vm = e.waitCreated(ctx, key)
			Expect(e.target.AcceptedOperations(providerv1.OperationKind_OPERATION_KIND_CREATE)).To(Equal(1))
			expectClaims(ctx, vm.UID, infravirtrigaudiov1beta1.NetworkClaimPhaseInUse,
				&infravirtrigaudiov1beta1.NetworkClaimBinding{Host: "host-a", ID: vm.Status.Placement.BindingID},
				keysOf(vm.UID, 0, "192.0.2.40")...)
		},
		Entry("after the claims are acquired, before they are InUse", crashAfterClaimsAcquired,
			infravirtrigaudiov1beta1.NetworkClaimPhaseReserved),
		Entry("after the claims are InUse, before the attempt is recorded", crashAfterClaimsInUse,
			infravirtrigaudiov1beta1.NetworkClaimPhaseInUse),
	)

	DescribeTable("sends nothing while the claim store fails, and creates the VM once it recovers",
		func(arm func(*faultyClaims)) {
			e := newClaimsEnv(ctx)
			var f *faultyClaims
			e.claimClient = func(c client.Client) client.Client {
				f = &faultyClaims{Client: c}
				arm(f)
				return f
			}
			e.startManager(ctx, nil)
			key := e.createAddressedVM(ctx, "faulty", "192.0.2.50")
			expectNetworkReason(ctx, key, k8s.ReasonNetworkClaimStoreUnavailable)
			Consistently(func(g Gomega) {
				g.Expect(e.called(providerv1.Provider_Create_FullMethodName)).To(BeZero())
				g.Expect(findAttempt(getIdentityVM(ctx, g, key), contracts.OperationKindCreate)).To(BeNil())
			}, "2s", "200ms").Should(Succeed())

			f.failCreate.Store(false)
			f.failStatus.Store(false)
			e.nudge(ctx)
			vm := e.waitCreated(ctx, key)
			expectClaims(ctx, vm.UID, infravirtrigaudiov1beta1.NetworkClaimPhaseInUse, nil, keysOf(vm.UID, 0, "192.0.2.50")...)
		},
		Entry("a claim cannot be created", func(f *faultyClaims) { f.failCreate.Store(true) }),
		Entry("a claim cannot be marked InUse", func(f *faultyClaims) { f.failStatus.Store(true) }),
	)

	It("refuses a configured address without a claim store (ClaimStoreUnavailable), and sends nothing", func() {
		e := newNetEnv(ctx, true)
		e.setCatalogue(ctx, claimEntry())
		e.startManager(ctx, nil)
		key := e.createAddressedVM(ctx, "noclaims", "192.0.2.60")
		expectNetworkReason(ctx, key, k8s.ReasonNetworkClaimStoreUnavailable)
		Consistently(func(g Gomega) {
			g.Expect(e.called(providerv1.Provider_Create_FullMethodName)).To(BeZero())
		}, "2s", "200ms").Should(Succeed())
	})

	It("lets exactly one of two VMs racing for one address on two managers be created", func() {
		e := newClaimsEnv(ctx)
		e.startManager(ctx, nil)
		e.startManager(ctx, nil)
		var wg sync.WaitGroup
		keys := make([]client.ObjectKey, 2)
		for i, name := range []string{"race-a", "race-b"} {
			wg.Add(1)
			go func() {
				defer GinkgoRecover()
				defer wg.Done()
				keys[i] = e.createAddressedVM(ctx, name, "192.0.2.70")
			}()
		}
		wg.Wait()
		var created, refused client.ObjectKey
		Eventually(func(g Gomega) {
			n := 0
			for _, k := range keys {
				vm := getIdentityVM(ctx, g, k)
				if c := findAttempt(vm, contracts.OperationKindCreate); c != nil {
					created = k
					n++
				} else if networkConditionReason(vm.Status.Conditions) == k8s.ReasonNetworkAddressInUse {
					refused = k
				}
			}
			g.Expect(n).To(Equal(1), "exactly one is attempted")
			g.Expect(refused.Name).NotTo(BeEmpty(), "the other is refused AddressInUse")
		}, "30s", "100ms").Should(Succeed())
		vm := e.waitCreated(ctx, created)
		Consistently(func(g Gomega) {
			g.Expect(findAttempt(getIdentityVM(ctx, g, refused), contracts.OperationKindCreate)).To(BeNil())
			g.Expect(e.target.AcceptedOperations(providerv1.OperationKind_OPERATION_KIND_CREATE)).To(Equal(1))
		}, "3s", "200ms").Should(Succeed())
		ik, err := netclaim.IPKey(netEnvPhysnet, 120, "192.0.2.70")
		Expect(err).NotTo(HaveOccurred())
		c := &infravirtrigaudiov1beta1.NetworkAddressClaim{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: netclaim.Name(ik)}, c)).To(Succeed())
		Expect(c.Spec.Owner.UID).To(Equal(string(vm.UID)), "the address is the created VM's")
	})
})

// conditionReasonOf is the reason of vm's condition t ("" when absent).
func conditionReasonOf(vm *infravirtrigaudiov1beta1.VirtualMachine, t string) string {
	for _, c := range vm.Status.Conditions {
		if c.Type == t {
			return c.Reason
		}
	}
	return ""
}
