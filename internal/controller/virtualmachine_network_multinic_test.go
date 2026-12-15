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
	"reflect"
	"testing"

	infrav1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/netcatalog"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// A VM with more than one NIC needs a host whose agent realises several:
// with an authorisation (its entries' labels plus the multi-NIC label), and
// without one on a cloudhypervisor Provider (legacy mode); one NIC, or
// another Provider type, needs no such label.
func TestRequiredPlacementLabels_MultiNIC(t *testing.T) {
	ch := &infrav1.Provider{Spec: infrav1.ProviderSpec{Type: infrav1.ProviderTypeCloudHypervisor}}
	kvm := &infrav1.Provider{Spec: infrav1.ProviderSpec{Type: infrav1.ProviderTypeLibvirt}}
	two := &providerv1.NetworkAuthorization{Version: 1, Nics: []*providerv1.NICAuthorization{
		{Name: "eth0", CatalogEntry: "prod"}, {Name: "eth1", CatalogEntry: "storage"}}}
	one := &providerv1.NetworkAuthorization{Version: 1, Nics: []*providerv1.NICAuthorization{{Name: "eth0", CatalogEntry: "prod"}}}
	for name, tc := range map[string]struct {
		p    *infrav1.Provider
		auth *providerv1.NetworkAuthorization
		nics int
		want []string
	}{
		"two authorised NICs": {ch, two, 2, []string{netcatalog.LabelMultiNIC, netcatalog.EntryLabel("prod"),
			netcatalog.EntryLabel("storage")}},
		"one authorised NIC":      {ch, one, 1, []string{netcatalog.EntryLabel("prod")}},
		"two NICs, legacy":        {ch, nil, 2, []string{netcatalog.LabelMultiNIC}},
		"one NIC, legacy":         {ch, nil, 1, nil},
		"two NICs, libvirt":       {kvm, nil, 2, nil},
		"no NIC, cloudhypervisor": {ch, nil, 0, nil},
	} {
		if got := requiredPlacementLabels(tc.p, tc.auth, tc.nics); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
	}
}
