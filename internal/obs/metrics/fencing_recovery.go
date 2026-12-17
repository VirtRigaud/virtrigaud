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
	"sync/atomic"

	"github.com/prometheus/client_golang/prometheus"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
)

// Metrics of the fencing recovery requests: the outcome of every request that
// reached a final phase, and how many requests exist by phase. Every label is
// bounded: the Provider ("namespace/name"), the action (a fixed set), the
// outcome and the phase (fixed sets). No metric is labelled with a request
// name, an op_id, a VM name, a host name or a uid.

// Final outcomes of virtrigaud_fencing_recovery_action_outcomes_total and
// virtrigaud_fencing_placement_delete_total (the request's final phase).
const (
	// RecoveryOutcomeCompleted: the action was carried out.
	RecoveryOutcomeCompleted = "Completed"
	// RecoveryOutcomeFailed: the action failed.
	RecoveryOutcomeFailed = "Failed"
	// RecoveryOutcomeExpired: notAfter passed before the action was carried out.
	RecoveryOutcomeExpired = "Expired"
	// RecoveryOutcomeRejected: the request was refused for good.
	RecoveryOutcomeRejected = "Rejected"
)

// RecoveryActionPlacementDelete is the action label of a placement_delete
// request, the one action with a metric of its own.
const RecoveryActionPlacementDelete = "placement_delete"

var (
	recoveryActionOutcomesTotal = registerer.NewCounterVec(
		prometheus.CounterOpts{
			Name: "virtrigaud_fencing_recovery_action_outcomes_total",
			Help: "Fencing recovery requests that reached a final phase, by provider (namespace/name), action (operation_reinspect, operation_release, claim_release, placement_delete, ...) and outcome (Completed, Failed, Expired, Rejected). Counted once per request, when the phase becomes final.",
		},
		[]string{"provider", "action", "outcome"},
	)
	placementDeleteTotal = registerer.NewCounterVec(
		prometheus.CounterOpts{
			Name: "virtrigaud_fencing_placement_delete_total",
			Help: "placement_delete recovery requests that reached a final phase, by provider (namespace/name) and outcome (Completed, Failed, Expired, Rejected).",
		},
		[]string{"provider", "outcome"},
	)
)

// RecordRecoveryOutcome counts one recovery request of action on provider that
// has just reached the final phase outcome. A placement_delete is counted in
// virtrigaud_fencing_placement_delete_total as well.
func RecordRecoveryOutcome(provider, action, outcome string) {
	recoveryActionOutcomesTotal.WithLabelValues(provider, action, outcome).Inc()
	if action == RecoveryActionPlacementDelete {
		placementDeleteTotal.WithLabelValues(provider, outcome).Inc()
	}
}

// RecoveryRequestKey identifies a group of recovery requests: the Provider
// ("namespace/name"), the action and the phase ("None" while the request has
// no phase yet).
type RecoveryRequestKey struct {
	Provider string
	Action   string
	Phase    string
}

// recoveryRequestsSource returns the count of recovery requests by key; nil
// until a source is set.
var recoveryRequestsSource atomic.Pointer[func() map[RecoveryRequestKey]int]

// SetRecoveryRequestsSource sets the function the recovery request gauge is
// read from at every scrape. Setting nil removes it.
func SetRecoveryRequestsSource(f func() map[RecoveryRequestKey]int) {
	if f == nil {
		recoveryRequestsSource.Store(nil)
		return
	}
	recoveryRequestsSource.Store(&f)
}

var recoveryRequestsDesc = prometheus.NewDesc("virtrigaud_fencing_recovery_requests",
	"FencingRecoveryRequests that exist, by provider (namespace/name), action and phase (None, Pending, Approved, AwaitingIssuer, Executing, Completed, Rejected, Expired, Failed). Requests in a final phase are kept by design, so their count only grows until an operator deletes them.",
	[]string{"provider", "action", "phase"}, nil)

// recoveryRequestsCollector reads the request counts at scrape time.
type recoveryRequestsCollector struct{}

// Describe implements prometheus.Collector.
func (recoveryRequestsCollector) Describe(ch chan<- *prometheus.Desc) { ch <- recoveryRequestsDesc }

// Collect implements prometheus.Collector.
func (recoveryRequestsCollector) Collect(ch chan<- prometheus.Metric) {
	src := recoveryRequestsSource.Load()
	if src == nil {
		return
	}
	for k, n := range (*src)() {
		ch <- prometheus.MustNewConstMetric(recoveryRequestsDesc, prometheus.GaugeValue, float64(n),
			k.Provider, k.Action, k.Phase)
	}
}

// NewRecoveryRequestsCollector returns the scrape-time collector of
// virtrigaud_fencing_recovery_requests (registered with the controller-runtime
// registry at init; exposed for tests).
func NewRecoveryRequestsCollector() prometheus.Collector { return recoveryRequestsCollector{} }

func init() {
	ctrlmetrics.Registry.MustRegister(NewRecoveryRequestsCollector())
}
