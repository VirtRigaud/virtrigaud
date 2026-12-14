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

package netcatalog

import (
	"testing"

	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/utils/ptr"

	infrav1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
)

// TestValidateEntry checks that the controller-side entry point runs the same
// validator as the HostPool webhook: a descriptive item and a valid entry pass,
// an entry with overlapping prefixes does not.
func TestValidateEntry(t *testing.T) {
	path := field.NewPath("spec", "networks").Index(0)
	if errs := ValidateEntry(path, &infrav1beta1.PoolNetworkRef{Name: "br0"}); len(errs) != 0 {
		t.Fatalf("descriptive item: %v", errs)
	}
	entry := &infrav1beta1.PoolNetworkRef{
		Name:            "tenant-a",
		PhysicalNetwork: "datacenter",
		Segmentation:    &infrav1beta1.NetworkSegmentation{Mode: infrav1beta1.NetworkSegmentationAccess, VLANID: ptr.To[int32](120)},
		MTU:             ptr.To[int32](1500),
		AntiSpoof:       infrav1beta1.NetworkAntiSpoofStrict,
		IPv4:            &infrav1beta1.CatalogAddressPolicy{Prefixes: []string{"192.0.2.0/24"}, Reserved: []string{"192.0.2.1"}},
	}
	if errs := ValidateEntry(path, entry); len(errs) != 0 {
		t.Fatalf("valid entry: %v", errs)
	}
	entry.IPv4.Prefixes = append(entry.IPv4.Prefixes, "192.0.2.128/25")
	errs := ValidateEntry(path, entry)
	if len(errs) != 1 || errs[0].Field != "spec.networks[0].ipv4.prefixes[1]" {
		t.Fatalf("overlapping prefixes: want one error on spec.networks[0].ipv4.prefixes[1], got %v", errs)
	}
}
