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

// Package netcatalog holds the manager-side logic of the HostPool network
// catalogue: the items of HostPool spec.networks with physicalNetwork set,
// which cloudhypervisor Providers (development builds) attach VM NICs to.
//
// In this release it only validates entries. The HostPool admission webhook
// (api/infra.virtrigaud.io/v1beta1/hostpool_webhook.go) runs the same checks;
// a controller that reads a catalogue calls ValidateEntry so that, on a
// cluster without the webhook, an invalid entry is unusable rather than
// trusted.
package netcatalog

import (
	"k8s.io/apimachinery/pkg/util/validation/field"

	infrav1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
)

// ValidateEntry checks one HostPool spec.networks item: nil for a descriptive
// item (no physicalNetwork) and for a valid catalogue entry, otherwise every
// problem found (shape, CIDR syntax and canonical form, IP family,
// overlapping prefixes, reserved items outside every prefix). fldPath is the
// item's path, used in the returned errors.
func ValidateEntry(fldPath *field.Path, entry *infrav1beta1.PoolNetworkRef) field.ErrorList {
	return infrav1beta1.ValidateNetworkCatalogEntry(fldPath, entry)
}
