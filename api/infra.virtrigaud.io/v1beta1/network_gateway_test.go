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

package v1beta1

import (
	"context"
	"reflect"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestNICsWithGateway(t *testing.T) {
	got := NICsWithGateway([]VMNetworkRef{{Name: "a"}, {Name: "b", Gateway: "10.0.0.1"}, {Name: "c", Gateway: " "},
		{Name: "d", Gateway: "10.1.0.1"}})
	if !reflect.DeepEqual(got, []int{1, 3}) {
		t.Fatalf("got %v", got)
	}
}

// The webhook refuses a cloudhypervisor VM (Provider in its namespace) that
// sets a gateway on two NICs; one gateway, another Provider type, a Provider
// in another namespace and an update that keeps two gateways are admitted.
func TestVirtualMachineWebhook_OneGateway(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		&Provider{ObjectMeta: metav1.ObjectMeta{Name: "ch", Namespace: "team-a"}, Spec: ProviderSpec{Type: ProviderTypeCloudHypervisor}},
		&Provider{ObjectMeta: metav1.ObjectMeta{Name: "kvm", Namespace: "team-a"}, Spec: ProviderSpec{Type: ProviderTypeLibvirt}}).Build()
	vm := func(provider string, gateways ...string) *VirtualMachine {
		v := &VirtualMachine{ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "team-a"},
			Spec: VirtualMachineSpec{ProviderRef: ObjectRef{Name: provider}}}
		for i, g := range gateways {
			v.Spec.Networks = append(v.Spec.Networks, VMNetworkRef{Name: string(rune('a' + i)), Gateway: g})
		}
		return v
	}
	v := &VirtualMachineValidator{Reader: reader}
	ctx := context.Background()
	if _, err := v.ValidateCreate(ctx, vm("ch", "10.0.0.1", "10.1.0.1")); err == nil ||
		!strings.Contains(err.Error(), "spec.networks[1].gateway") {
		t.Fatalf("two gateways on a cloudhypervisor VM: %v", err)
	}
	if _, err := v.ValidateUpdate(ctx, vm("ch", "10.0.0.1", ""), vm("ch", "10.0.0.1", "10.1.0.1")); err == nil {
		t.Fatal("an update adding a second gateway is admitted")
	}
	for name, tc := range map[string]struct{ old, vm *VirtualMachine }{
		"one gateway": {nil, vm("ch", "10.0.0.1", "")},
		"libvirt":     {nil, vm("kvm", "10.0.0.1", "10.1.0.1")},
		"provider in other namespace": {nil, func() *VirtualMachine {
			x := vm("ch", "1.1.1.1", "2.2.2.2")
			x.Spec.ProviderRef.Namespace = "infra"
			return x
		}()},
		"kept on update": {vm("ch", "10.0.0.1", "10.1.0.1"), vm("ch", "10.0.0.1", "10.1.0.1")},
	} {
		var err error
		if tc.old == nil {
			_, err = v.ValidateCreate(ctx, tc.vm)
		} else {
			_, err = v.ValidateUpdate(ctx, tc.old, tc.vm)
		}
		if err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}
