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

package metrics

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// labelMap returns the labels of a gathered series by name.
func labelMap(lps []*dto.LabelPair) map[string]string {
	out := make(map[string]string, len(lps))
	for _, lp := range lps {
		out[lp.GetName()] = lp.GetValue()
	}
	return out
}

// gatherCollector gathers the fencing host collector on a private pedantic
// registry (which also checks its descriptors) and returns, per metric name,
// the value by provider label.
func gatherCollector(t *testing.T) map[string]map[string]float64 {
	t.Helper()
	reg := prometheus.NewPedanticRegistry()
	require.NoError(t, reg.Register(NewFencingHostsCollector()))
	families, err := reg.Gather()
	require.NoError(t, err)
	out := map[string]map[string]float64{}
	for _, f := range families {
		out[f.GetName()] = map[string]float64{}
		for _, m := range f.GetMetric() {
			out[f.GetName()][labelMap(m.GetLabel())["provider"]] = m.GetGauge().GetValue()
		}
	}
	return out
}

// TestFencingHostsCollector pins the two scrape-time gauges: they follow the
// source at every gather and vanish with it.
func TestFencingHostsCollector(t *testing.T) {
	t.Cleanup(func() { SetFencingHostsSource(nil) })
	SetFencingHostsSource(nil)
	assert.Empty(t, gatherCollector(t), "no source, no series")

	counts := map[string]FencingHostCount{"ns/prov": {Enrolled: 3, NotActivated: 2}}
	SetFencingHostsSource(func() map[string]FencingHostCount { return counts })
	got := gatherCollector(t)
	assert.Equal(t, map[string]float64{"ns/prov": 3}, got["virtrigaud_fencing_hosts_enrolled"])
	assert.Equal(t, map[string]float64{"ns/prov": 2}, got["virtrigaud_fencing_hosts_not_activated"])

	counts = map[string]FencingHostCount{"ns/prov": {Enrolled: 3}}
	got = gatherCollector(t)
	assert.Equal(t, 0.0, got["virtrigaud_fencing_hosts_not_activated"]["ns/prov"], "all activated reads 0")

	// The collector is on the manager's registry too.
	counts = map[string]FencingHostCount{"ns/reg": {Enrolled: 1, NotActivated: 1}}
	assert.Equal(t, 1.0, gaugeValue(t, "virtrigaud_fencing_hosts_not_activated", map[string]string{"provider": "ns/reg"}))
}

// TestRecordVMWake pins the wake counters: one event per call, the VM count in
// the histogram, labelled by provider and reason only.
func TestRecordVMWake(t *testing.T) {
	labels := map[string]string{"provider": "ns/p", "reason": WakeReasonHostReady}
	before := counterValue(t, "virtrigaud_vm_wake_events_total", labels)
	RecordVMWake("ns/p", WakeReasonHostReady, 7)
	RecordVMWake("ns/p", WakeReasonHostReady, 0)
	assert.Equal(t, before+2, counterValue(t, "virtrigaud_vm_wake_events_total", labels))

	families, err := GetRegistry().Gather()
	require.NoError(t, err)
	found := false
	for _, f := range families {
		if f.GetName() != "virtrigaud_vm_wake_vms" {
			continue
		}
		for _, m := range f.GetMetric() {
			if labelsEqual(labelMap(m.GetLabel()), labels) {
				found = true
				assert.GreaterOrEqual(t, m.GetHistogram().GetSampleSum(), 7.0)
				assert.GreaterOrEqual(t, m.GetHistogram().GetSampleCount(), uint64(2))
			}
		}
	}
	assert.True(t, found, "the histogram series exists")
}

// TestOperationCounters pins the attempt and outcome counters.
func TestOperationCounters(t *testing.T) {
	a := map[string]string{"provider": "ns/p", "kind": "Create"}
	o := map[string]string{"provider": "ns/p", "kind": "Create", "outcome": "FailedDirty"}
	ba, bo := counterValue(t, "virtrigaud_operation_attempts_total", a), counterValue(t, "virtrigaud_operation_outcomes_total", o)
	RecordOperationAttempt("ns/p", "Create")
	RecordOperationOutcome("ns/p", "Create", "FailedDirty")
	assert.Equal(t, ba+1, counterValue(t, "virtrigaud_operation_attempts_total", a))
	assert.Equal(t, bo+1, counterValue(t, "virtrigaud_operation_outcomes_total", o))
}

// TestOutcomeUnknownHold pins the held gauge: a VM counts once, moves with its
// Provider, leaves when released or forgotten, and only its entry is reported.
func TestOutcomeUnknownHold(t *testing.T) {
	g := func(p string) float64 {
		return gaugeValue(t, "virtrigaud_operation_outcome_unknown_vms", map[string]string{"provider": p})
	}
	assert.True(t, ObserveOutcomeUnknownHold("ns/a", "ns/prov", true), "first observation is an entry")
	assert.False(t, ObserveOutcomeUnknownHold("ns/a", "ns/prov", true), "a repeat is not")
	assert.True(t, ObserveOutcomeUnknownHold("ns/b", "ns/prov", true))
	assert.Equal(t, 2.0, g("ns/prov"))

	assert.False(t, ObserveOutcomeUnknownHold("ns/a", "ns/other", true), "a VM moving provider is not a new entry")
	assert.Equal(t, 1.0, g("ns/prov"))
	assert.Equal(t, 1.0, g("ns/other"))

	assert.False(t, ObserveOutcomeUnknownHold("ns/a", "ns/other", false))
	assert.Equal(t, 0.0, g("ns/other"))
	ForgetOutcomeUnknownHold("ns/b")
	assert.Equal(t, 0.0, g("ns/prov"))
	ForgetOutcomeUnknownHold("ns/b")
	assert.Equal(t, 0.0, g("ns/prov"), "forgetting twice changes nothing")
}

// TestHostResidueItems: the residue gauge sums each provider's hosts by
// class; a host without a measured report, moved to another provider or
// forgotten stops counting; labels are the provider and the class only.
func TestHostResidueItems(t *testing.T) {
	g := func(p, c string) float64 {
		return gaugeValue(t, "virtrigaud_host_residue_items", map[string]string{"provider": p, "class": c})
	}
	ObserveHostResidue("ns/h1", "ns/res", map[string]int64{"Owned": 3, "Unrecorded": 1})
	ObserveHostResidue("ns/h2", "ns/res", map[string]int64{"Owned": 2, "Inconsistent": 4})
	assert.Equal(t, 5.0, g("ns/res", "Owned"))
	assert.Equal(t, 1.0, g("ns/res", "Unrecorded"))
	assert.Equal(t, 4.0, g("ns/res", "Inconsistent"))
	assert.Equal(t, 0.0, g("ns/res", "Tombstoned"))

	ObserveHostResidue("ns/h2", "ns/res", nil)
	assert.Equal(t, 3.0, g("ns/res", "Owned"))
	assert.Equal(t, 0.0, g("ns/res", "Inconsistent"))

	ObserveHostResidue("ns/h1", "ns/res2", map[string]int64{"Owned": 1})
	assert.Equal(t, 1.0, g("ns/res2", "Owned"))
	assert.Equal(t, 0.0, g("ns/res", "Owned"), "the host moved to another provider")
	ForgetHostResidue("ns/h1")
	assert.Equal(t, 0.0, g("ns/res2", "Owned"))
	ForgetHostResidue("ns/h1")
}
