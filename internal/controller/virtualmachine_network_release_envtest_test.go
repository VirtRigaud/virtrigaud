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
	"net/netip"
	"sync/atomic"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/netclaim"
	"github.com/projectbeskar/virtrigaud/internal/netmac"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
	"github.com/projectbeskar/virtrigaud/test/conformance/clustered/fake"
)

// hostNICs is what the fake host reports for a VM's NIC, switchable during
// a test: its enforcement and the addresses its filter lets through.
type hostNICs struct {
	enforced atomic.Int32
	ips      atomic.Pointer[[]string]
}

func (h *hostNICs) report(uid string, running bool) []*providerv1.NICState {
	// On the entry's access VLAN (120), as the host reads it back.
	n := &providerv1.NICState{Name: "net0", Mac: netmac.Derive(uid, "net0", 0), Active: running,
		Enforced: providerv1.EnforcedAntiSpoof(h.enforced.Load()), AccessVlan: 120}
	if n.Enforced == providerv1.EnforcedAntiSpoof_ENFORCED_ANTI_SPOOF_STRICT {
		if p := h.ips.Load(); p != nil {
			for _, s := range *p {
				n.AuthorizedIps = append(n.AuthorizedIps, netip.MustParseAddr(s).AsSlice())
			}
		}
	}
	return []*providerv1.NICState{n}
}

// claimPhase returns the phase and hold reason of the claim of key owned by
// uid ("" when it is gone).
func claimPhase(ctx context.Context, g Gomega, uid types.UID, key netclaim.Key) (string, string) {
	for _, c := range claimsOf(ctx, g, uid) {
		if c.Name == netclaim.Name(key) {
			return c.Status.Phase, c.Status.HoldReason
		}
	}
	return "", ""
}

var _ = Describe("Network address claims: proof P2 (envtest, development build)", func() {
	ctx := context.Background()

	It("holds an address removed from a running VM while its host enforces it, and releases it once the host proves it unused", func() {
		nics := &hostNICs{}
		nics.enforced.Store(int32(providerv1.EnforcedAntiSpoof_ENFORCED_ANTI_SPOOF_MAC_ONLY))
		e := newNetEnvWith(ctx, true, true, fake.WithVMNetwork(nics.report))
		e.claims = claimsPolicy()
		e.setCatalogue(ctx, claimEntry())
		DeferCleanup(func() { cleanupTenantClaims(ctx, e.tenant) })
		e.startManager(ctx, nil)
		key := e.createAddressedVM(ctx, "p2", "192.0.2.90")
		vm := e.waitCreated(ctx, key)
		e.patchVM(ctx, key, func(vm *infravirtrigaudiov1beta1.VirtualMachine) {
			vm.Spec.PowerState = infravirtrigaudiov1beta1.PowerStateOn
		})
		e.waitPowerState(ctx, key, infravirtrigaudiov1beta1.ObservedPowerStateOn)
		keys := keysOf(vm.UID, 0, "192.0.2.90")
		macKey, ipKey := keys[0], keys[1]
		expectClaims(ctx, vm.UID, infravirtrigaudiov1beta1.NetworkClaimPhaseInUse, nil, keys...)

		// The address is removed from the running VM. Its host enforces
		// MACOnly: the NIC may send from any address, so nothing proves the
		// address unused; the claim is Releasing and held.
		e.patchVM(ctx, key, func(vm *infravirtrigaudiov1beta1.VirtualMachine) {
			vm.Spec.Networks[0].IPAddress, vm.Spec.Networks[0].Prefix = "", 0
		})
		e.nudge(ctx)
		Eventually(func(g Gomega) {
			phase, hold := claimPhase(ctx, g, vm.UID, ipKey)
			g.Expect(phase).To(Equal(infravirtrigaudiov1beta1.NetworkClaimPhaseReleasing))
			g.Expect(hold).To(Equal(infravirtrigaudiov1beta1.NetworkClaimHoldStillAuthorised))
		}, "30s", "100ms").Should(Succeed())

		// The host enforces Strict with the address still in the NIC's
		// allow-set: held.
		nics.enforced.Store(int32(providerv1.EnforcedAntiSpoof_ENFORCED_ANTI_SPOOF_STRICT))
		nics.ips.Store(&[]string{"192.0.2.90"})
		e.nudge(ctx)
		Consistently(func(g Gomega) {
			phase, _ := claimPhase(ctx, g, vm.UID, ipKey)
			g.Expect(phase).To(Equal(infravirtrigaudiov1beta1.NetworkClaimPhaseReleasing))
		}, "3s", "250ms").Should(Succeed())

		// The host signs that the running NIC's allow-set no longer has it:
		// released. The MAC claim, still wanted, stays InUse.
		nics.ips.Store(&[]string{})
		e.nudge(ctx)
		Eventually(func(g Gomega) {
			phase, _ := claimPhase(ctx, g, vm.UID, ipKey)
			g.Expect(phase).To(BeEmpty())
		}, "30s", "100ms").Should(Succeed())
		Eventually(func(g Gomega) {
			phase, _ := claimPhase(ctx, g, vm.UID, macKey)
			g.Expect(phase).To(Equal(infravirtrigaudiov1beta1.NetworkClaimPhaseInUse))
		}, "10s", "100ms").Should(Succeed())
	})

	It("releases an address removed from a VM once it is stopped (its NICs are not active)", func() {
		nics := &hostNICs{}
		nics.enforced.Store(int32(providerv1.EnforcedAntiSpoof_ENFORCED_ANTI_SPOOF_MAC_ONLY))
		e := newNetEnvWith(ctx, true, true, fake.WithVMNetwork(nics.report))
		e.claims = claimsPolicy()
		e.setCatalogue(ctx, claimEntry())
		DeferCleanup(func() { cleanupTenantClaims(ctx, e.tenant) })
		e.startManager(ctx, nil)
		key := e.createAddressedVM(ctx, "p2-stop", "192.0.2.91")
		vm := e.waitCreated(ctx, key)
		e.patchVM(ctx, key, func(vm *infravirtrigaudiov1beta1.VirtualMachine) {
			vm.Spec.PowerState = infravirtrigaudiov1beta1.PowerStateOn
		})
		e.waitPowerState(ctx, key, infravirtrigaudiov1beta1.ObservedPowerStateOn)
		ipKey := keysOf(vm.UID, 0, "192.0.2.91")[1]
		e.patchVM(ctx, key, func(vm *infravirtrigaudiov1beta1.VirtualMachine) {
			vm.Spec.Networks[0].IPAddress, vm.Spec.Networks[0].Prefix = "", 0
		})
		e.nudge(ctx)
		Eventually(func(g Gomega) {
			_, hold := claimPhase(ctx, g, vm.UID, ipKey)
			g.Expect(hold).To(Equal(infravirtrigaudiov1beta1.NetworkClaimHoldStillAuthorised))
		}, "30s", "100ms").Should(Succeed())
		e.patchVM(ctx, key, func(vm *infravirtrigaudiov1beta1.VirtualMachine) {
			vm.Spec.PowerState = infravirtrigaudiov1beta1.PowerStateOff
		})
		e.waitPowerState(ctx, key, infravirtrigaudiov1beta1.ObservedPowerStateOff)
		e.nudge(ctx)
		Eventually(func(g Gomega) {
			phase, _ := claimPhase(ctx, g, vm.UID, ipKey)
			g.Expect(phase).To(BeEmpty())
		}, "30s", "100ms").Should(Succeed())
	})
})

// cleanupTenantClaims removes every claim of tenant (finalizer and all).
func cleanupTenantClaims(ctx context.Context, tenant string) {
	var l infravirtrigaudiov1beta1.NetworkAddressClaimList
	Expect(k8sClient.List(ctx, &l)).To(Succeed())
	for i := range l.Items {
		if l.Items[i].Spec.Owner.Namespace != tenant {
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
}
