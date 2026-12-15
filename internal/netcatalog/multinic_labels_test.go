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
	"maps"
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
)

// The multi-NIC label is set only for an agent of the multi-NIC API version
// or later, alongside the report's labels.
func TestWithAgentLabels(t *testing.T) {
	if got := WithAgentLabels(nil, hostidentity.MultiNICAgentAPIVersion-1); got != nil {
		t.Fatalf("older agent: %v", got)
	}
	base := map[string]string{EntryLabel("prod"): LabelValueTrue}
	if got := WithAgentLabels(maps.Clone(base), hostidentity.MultiNICAgentAPIVersion-1); !maps.Equal(got, base) {
		t.Fatalf("older agent keeps the report's labels only: %v", got)
	}
	got := WithAgentLabels(maps.Clone(base), hostidentity.MultiNICAgentAPIVersion)
	if len(got) != 2 || got[LabelMultiNIC] != LabelValueTrue || got[EntryLabel("prod")] != LabelValueTrue {
		t.Fatalf("multi-NIC agent: %v", got)
	}
	if got := WithAgentLabels(nil, hostidentity.MultiNICAgentAPIVersion); len(got) != 1 || got[LabelMultiNIC] != LabelValueTrue {
		t.Fatalf("multi-NIC agent, no network label: %v", got)
	}
	if RequiredNICLabels(1) != nil || RequiredNICLabels(0) != nil {
		t.Fatal("one NIC needs no label")
	}
	if l := RequiredNICLabels(2); len(l) != 1 || l[0] != LabelMultiNIC {
		t.Fatalf("two NICs: %v", l)
	}
}
