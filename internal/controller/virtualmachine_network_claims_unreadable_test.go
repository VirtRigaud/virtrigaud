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
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/k8s"
	"github.com/projectbeskar/virtrigaud/internal/netcatalog"
	"github.com/projectbeskar/virtrigaud/internal/netclaim"
)

// claimFaults switches the failures of a fake claim store: every read of a
// claim (get or list), or only the read of the claims of an address, or the
// create of a claim, fails as an unreachable API server does.
type claimFaults struct {
	getAll, getIP, list, create atomic.Bool
}

var errClaimStoreDown = errors.New("the API server is unreachable")

// faultyClaimStore returns a claim store over a fake API server whose
// failures f switches, with the claims admission policy installed.
func faultyClaimStore(t *testing.T, f *claimFaults) (*VirtualMachineReconciler, string) {
	t.Helper()
	s := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(s))
	require.NoError(t, infravirtrigaudiov1beta1.AddToScheme(s))
	p, pb := netclaim.Policy(testClaimsManager)
	ipKey, err := netclaim.IPKey("dev", 0, "192.0.2.10")
	require.NoError(t, err)
	ipName := netclaim.Name(ipKey)
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(p, pb).
		WithStatusSubresource(&infravirtrigaudiov1beta1.NetworkAddressClaim{}).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*infravirtrigaudiov1beta1.NetworkAddressClaim); ok &&
					(f.getAll.Load() || (f.getIP.Load() && key.Name == ipName)) {
					return errClaimStoreDown
				}
				return cl.Get(ctx, key, obj, opts...)
			},
			List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if f.list.Load() {
					return errClaimStoreDown
				}
				return cl.List(ctx, list, opts...)
			},
			Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if _, ok := obj.(*infravirtrigaudiov1beta1.NetworkAddressClaim); ok && f.create.Load() {
					return errClaimStoreDown
				}
				return cl.Create(ctx, obj, opts...)
			},
		}).Build()
	return &VirtualMachineReconciler{
		NetworkClaims:      &netclaim.Store{Client: c, Reader: c},
		NetworkClaimPolicy: &netclaim.PolicyGate{Reader: c, ManagerUsername: testClaimsManager},
	}, ipName
}

// claimGate is the gate of a VM with one NIC (the derived MAC, or a tenant
// one) and one configured address.
func claimGate(mac string) networkGate {
	return networkGate{applies: true, decision: netcatalog.Decision{
		Catalogue: true, Reason: k8s.ReasonNetworkAuthorized,
		NICs: []netcatalog.ResolvedNIC{{Name: "net0", Entry: "dev", GuestMTU: 1450, MAC: mac,
			Identity:  netcatalog.Identity{PhysicalNetwork: "dev", Mode: infravirtrigaudiov1beta1.NetworkSegmentationUntagged, MTU: 1500, AntiSpoof: infravirtrigaudiov1beta1.NetworkAntiSpoofNone},
			Addresses: []netcatalog.Address{{Addr: netip.MustParseAddr("192.0.2.10"), Prefix: 24}}}}}}
}

// TestClaimStoreUnreadableHoldsTheVM: when the NetworkAddressClaim store
// cannot be read, a VM that needs claims is held with ClaimStoreUnavailable
// and nothing is sent, at each place the store is read: acquiring the claims
// of a Create, and checking the claims of a request that is delivered again or
// adopted (the claim read, the address claim read, the list of the VM's own
// claims). A claim that cannot be read is never taken for one the VM does not
// hold, and the hold ends when the store can be read again.
func TestClaimStoreUnreadableHoldsTheVM(t *testing.T) {
	ctx := context.Background()
	vm := &infravirtrigaudiov1beta1.VirtualMachine{
		ObjectMeta: metav1.ObjectMeta{Name: "vm", Namespace: "ns", UID: types.UID("0f1e2d3c-4b5a-6978-8796-a5b4c3d2e1f0")}}
	vm.Status.Placement = &infravirtrigaudiov1beta1.PlacementStatus{PendingBindingID: "b1"}
	prov := &infravirtrigaudiov1beta1.Provider{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "ns", UID: "p-uid"}}
	g := claimGate("02:00:00:00:00:77")

	for name, tc := range map[string]struct {
		arm func(f *claimFaults)
		// held: the claims are held first, so the check reads them.
		held bool
	}{
		"a claim cannot be created":       {arm: func(f *claimFaults) { f.create.Store(true) }},
		"a claim cannot be read":          {arm: func(f *claimFaults) { f.getAll.Store(true) }, held: true},
		"an address claim cannot be read": {arm: func(f *claimFaults) { f.getIP.Store(true) }, held: true},
	} {
		t.Run(name, func(t *testing.T) {
			f := &claimFaults{}
			r, _ := faultyClaimStore(t, f)
			if tc.held {
				held, ref := r.acquireNetworkClaims(ctx, vm, prov, g, "host-a", true)
				require.Nil(t, ref)
				require.NotNil(t, held.auth)
				h := claimHolder(vm, "host-a")
				require.NoError(t, r.NetworkClaims.MarkInUse(ctx, h, held.names))
			}
			tc.arm(f)
			var ref *networkGate
			if tc.held {
				var auth any
				a, got := r.heldNetworkAuthorization(ctx, vm, g, "host-a", "b1")
				if a != nil {
					auth = a
				}
				ref = got
				assert.Nil(t, auth, "no authorisation is built from claims that cannot be read")
			} else {
				var held heldClaims
				held, ref = r.acquireNetworkClaims(ctx, vm, prov, g, "host-a", true)
				assert.Nil(t, held.auth, "nothing is sent")
			}
			require.NotNil(t, ref, "the VM is held")
			assert.Equal(t, k8s.ReasonNetworkClaimStoreUnavailable, ref.decision.Reason)
			assert.Contains(t, ref.decision.Message, "could not be made or checked")
			assert.False(t, strings.Contains(ref.decision.Message, errClaimStoreDown.Error()), "no API error in the condition")
		})
	}
}

// TestClaimStoreListUnreadable: a VM's own claims that cannot be listed
// (the release and the settle read them) are an error, never "none".
func TestClaimStoreListUnreadable(t *testing.T) {
	f := &claimFaults{}
	r, _ := faultyClaimStore(t, f)
	vm := &infravirtrigaudiov1beta1.VirtualMachine{ObjectMeta: metav1.ObjectMeta{Name: "vm", Namespace: "ns", UID: "u1"}}
	_, err := r.ownedClaims(context.Background(), vm)
	require.NoError(t, err)
	f.list.Store(true)
	_, err = r.ownedClaims(context.Background(), vm)
	require.Error(t, err)
}
