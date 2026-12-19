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
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRecordRecoveryOutcome pins the two outcome counters: every action is
// counted by action, and only a placement_delete in its own metric.
func TestRecordRecoveryOutcome(t *testing.T) {
	const all = "virtrigaud_fencing_recovery_action_outcomes_total"
	a := map[string]string{"provider": "ns/p", "action": "claim_release", "outcome": "Failed"}
	pd := map[string]string{"provider": "ns/p", "action": "placement_delete", "outcome": "Completed"}
	only := map[string]string{"provider": "ns/p", "outcome": "Completed"}
	ba, bpd, bo := counterValue(t, all, a), counterValue(t, all, pd),
		counterValue(t, "virtrigaud_fencing_placement_delete_total", only)

	RecordRecoveryOutcome("ns/p", "claim_release", RecoveryOutcomeFailed)
	RecordRecoveryOutcome("ns/p", RecoveryActionPlacementDelete, RecoveryOutcomeCompleted)

	assert.Equal(t, ba+1, counterValue(t, all, a))
	assert.Equal(t, bpd+1, counterValue(t, all, pd))
	assert.Equal(t, bo+1, counterValue(t, "virtrigaud_fencing_placement_delete_total", only),
		"a placement_delete is counted in its own metric; another action is not")
}

// TestRecoveryRequestsCollector pins the scrape-time gauge: it follows the
// source at every gather, vanishes with it, and passes the pedantic checks.
func TestRecoveryRequestsCollector(t *testing.T) {
	t.Cleanup(func() { SetRecoveryRequestsSource(nil) })
	reg := prometheus.NewPedanticRegistry()
	require.NoError(t, reg.Register(NewRecoveryRequestsCollector()))

	SetRecoveryRequestsSource(nil)
	none, err := reg.Gather()
	require.NoError(t, err)
	assert.Empty(t, none)

	SetRecoveryRequestsSource(func() map[RecoveryRequestKey]int {
		return map[RecoveryRequestKey]int{
			{Provider: "ns/p", Action: "placement_delete", Phase: "Completed"}: 3,
			{Provider: "ns/p", Action: "claim_release", Phase: "Pending"}:      1,
		}
	})
	families, err := reg.Gather()
	require.NoError(t, err)
	require.Len(t, families, 1)
	got := map[string]float64{}
	for _, m := range families[0].GetMetric() {
		l := labelMap(m.GetLabel())
		got[l["provider"]+"/"+l["action"]+"/"+l["phase"]] = m.GetGauge().GetValue()
	}
	assert.Equal(t, map[string]float64{"ns/p/placement_delete/Completed": 3, "ns/p/claim_release/Pending": 1}, got)
}
