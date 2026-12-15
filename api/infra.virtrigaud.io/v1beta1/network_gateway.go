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
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

// NICsWithGateway returns the indexes of the networks that set a gateway
// (spec.networks[].gateway, not blank), in order. A VM of a cloudhypervisor
// Provider may set it on one NIC at most: the guest gets one default route,
// and a second gateway is refused rather than silently dropped.
func NICsWithGateway(networks []VMNetworkRef) []int {
	var out []int
	for i := range networks {
		if strings.TrimSpace(networks[i].Gateway) != "" {
			out = append(out, i)
		}
	}
	return out
}

// gatewayErrors refuses (advisory: the manager refuses it authoritatively)
// a VirtualMachine of a cloudhypervisor Provider in its own namespace whose
// spec.networks sets a gateway on more than one NIC. An update that keeps a
// VM that already did is admitted (upgrade safety). A Provider in another
// namespace, or one that cannot be read, is left to the manager (its type
// is not disclosed to a consumer at admission).
func (v *VirtualMachineValidator) gatewayErrors(ctx context.Context, old, vm *VirtualMachine) field.ErrorList {
	gws := NICsWithGateway(vm.Spec.Networks)
	if v.Reader == nil || len(gws) < 2 || vm.Spec.ProviderRef.Name == "" {
		return nil
	}
	if old != nil && len(NICsWithGateway(old.Spec.Networks)) > 1 {
		return nil
	}
	ns := vm.Namespace
	if ns == "" {
		if req, err := admission.RequestFromContext(ctx); err == nil {
			ns = req.Namespace
		}
	}
	if ns == "" || (vm.Spec.ProviderRef.Namespace != "" && vm.Spec.ProviderRef.Namespace != ns) {
		return nil
	}
	provider := &Provider{}
	if err := v.Reader.Get(ctx, types.NamespacedName{Namespace: ns, Name: vm.Spec.ProviderRef.Name}, provider); err != nil ||
		provider.Spec.Type != ProviderTypeCloudHypervisor {
		return nil
	}
	return field.ErrorList{field.Invalid(field.NewPath("spec", "networks").Index(gws[1]).Child("gateway"),
		vm.Spec.Networks[gws[1]].Gateway, fmt.Sprintf(
			"a cloudhypervisor VM may set a gateway on one NIC only (spec.networks[%d] sets one too): the guest gets one "+
				"default route; remove the other gateways", gws[0]))}
}
