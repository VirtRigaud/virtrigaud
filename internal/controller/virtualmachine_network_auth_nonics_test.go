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
	"testing"

	"google.golang.org/protobuf/proto"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/netcatalog"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// TestNetworkAuthorizationFor_NoNICs: a VM with no NICs on a catalogued pool
// carries an authorisation that states it has none (present, version 1, no
// NICs, and still present once marshalled into the signed request), which is
// told apart from the nil of legacy mode; it requires no entry label.
func TestNetworkAuthorizationFor_NoNICs(t *testing.T) {
	if !netcatalog.ActsOnCatalogue {
		t.Skip("catalogue mode is a development build feature")
	}
	ctx := context.Background()
	r, prov := netGateWorld(t, map[string]string{"team": "a"}, infravirtrigaudiov1beta1.ProviderTypeCloudHypervisor)
	vm, _ := netGateVM()
	vm.Spec.Networks = nil
	g, err := r.resolveNetworkGate(ctx, vm, prov, nil)
	if err != nil {
		t.Fatal(err)
	}
	auth := networkAuthorizationFor(g)
	if auth == nil || auth.GetVersion() != 1 || len(auth.GetNics()) != 0 {
		t.Fatalf("authorisation = %v, want a version 1 authorisation of no NICs", auth)
	}
	b, err := proto.Marshal(&providerv1.CreateRequest{NetworkAuthorization: auth})
	if err != nil {
		t.Fatal(err)
	}
	var back providerv1.CreateRequest
	if err := proto.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	if back.GetNetworkAuthorization() == nil || back.GetNetworkAuthorization().GetVersion() != 1 {
		t.Fatalf("the zero-NIC authorisation does not survive the wire: %v", back.GetNetworkAuthorization())
	}
	if got := requiredEntryLabels(auth); len(got) != 0 {
		t.Fatalf("required labels = %v, want none", got)
	}

	// Legacy mode (no catalogue) sends none at all.
	pool := &infravirtrigaudiov1beta1.HostPool{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: "infra", Name: "pool"}, pool); err != nil {
		t.Fatal(err)
	}
	pool.Spec.Networks = nil
	if err := r.Update(ctx, pool); err != nil {
		t.Fatal(err)
	}
	gl, err := r.resolveNetworkGate(ctx, vm, prov, nil)
	if err != nil {
		t.Fatal(err)
	}
	if a := networkAuthorizationFor(gl); a != nil {
		t.Fatalf("legacy mode authorisation = %v, want nil", a)
	}
}
