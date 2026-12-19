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

package authtime

import (
	"errors"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// Result labels of virtrigaud_authtime_samples_total.
const (
	// SampleOK: the reset sources agreed and the floor was persisted.
	SampleOK = "ok"
	// SampleNoQuorum: fewer reset sources than the quorum answered.
	SampleNoQuorum = "no_quorum"
	// SampleDisagreement: two answering sources disagree, or their chain
	// shows a misbehaving source.
	SampleDisagreement = "disagreement"
	// SampleNotIndependent: two sources share an operator or an address.
	SampleNotIndependent = "not_independent"
	// SampleRollback: the agreement lies before the persisted floor.
	SampleRollback = "rollback"
	// SamplePersistFailed: the raised floor could not be persisted.
	SamplePersistFailed = "persist_failed"
	// SampleFailed: any other failure (a chain that does not verify).
	SampleFailed = "failed"
)

// Metrics are the authenticated time client's metrics. Every label is
// bounded: a configured source name (at most MaxSources) and a result of a
// fixed set.
type Metrics struct {
	queries       *prometheus.CounterVec
	samples       *prometheus.CounterVec
	uncertainty   prometheus.Gauge
	floor         prometheus.Gauge
	lastAgreement prometheus.Gauge
	localOffset   prometheus.Gauge
}

// NewMetrics returns unregistered metrics; register Collectors on the
// manager's registry (tests use a private one).
func NewMetrics() *Metrics {
	return &Metrics{
		queries: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "virtrigaud_authtime_queries_total",
			Help: "Roughtime queries of the configured authenticated time sources, by source and result (ok, unreachable, invalid, radius, round_trip, below_floor)."},
			[]string{"source", "result"}),
		samples: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "virtrigaud_authtime_samples_total",
			Help: "Samples of the reset time sources, by result (ok, no_quorum, disagreement, not_independent, rollback, persist_failed, failed)."},
			[]string{"result"}),
		uncertainty: prometheus.NewGauge(prometheus.GaugeOpts{Name: "virtrigaud_authtime_uncertainty_seconds",
			Help: "Half the width of the last agreed authenticated time interval."}),
		floor: prometheus.NewGauge(prometheus.GaugeOpts{Name: "virtrigaud_authtime_floor_timestamp_seconds",
			Help: "The persisted authenticated time floor, as Unix seconds."}),
		lastAgreement: prometheus.NewGauge(prometheus.GaugeOpts{Name: "virtrigaud_authtime_last_agreement_timestamp_seconds",
			Help: "The midpoint of the last agreed authenticated time, as Unix seconds."}),
		localOffset: prometheus.NewGauge(prometheus.GaugeOpts{Name: "virtrigaud_authtime_local_clock_offset_seconds",
			Help: "The manager's wall clock minus the last agreed authenticated time (diagnostic: the wall clock is never used as authenticated time)."}),
	}
}

// Collectors are the metrics to register.
func (m *Metrics) Collectors() []prometheus.Collector {
	return []prometheus.Collector{m.queries, m.samples, m.uncertainty, m.floor, m.lastAgreement, m.localOffset}
}

// query counts one query of source.
func (m *Metrics) query(source, result string) {
	if m != nil {
		m.queries.WithLabelValues(source, result).Inc()
	}
}

// sample counts one sample with the result of err.
func (m *Metrics) sample(err error) {
	if m == nil {
		return
	}
	var mis *MisbehaviourError
	r := SampleFailed
	switch {
	case err == nil:
		r = SampleOK
	case errors.Is(err, ErrNoQuorum):
		r = SampleNoQuorum
	case errors.Is(err, ErrDisagreement), errors.As(err, &mis):
		r = SampleDisagreement
	case errors.Is(err, ErrNotIndependent):
		r = SampleNotIndependent
	case errors.Is(err, ErrRollback):
		r = SampleRollback
	case errors.Is(err, ErrPersist):
		r = SamplePersistFailed
	}
	m.samples.WithLabelValues(r).Inc()
}

// agreed records an agreement, the floor and the wall clock's offset.
func (m *Metrics) agreed(a Interval, floor, wall time.Time) {
	if m == nil {
		return
	}
	m.uncertainty.Set(a.Radius().Seconds())
	m.floor.Set(float64(floor.UnixNano()) / 1e9)
	m.lastAgreement.Set(float64(a.Midpoint().UnixNano()) / 1e9)
	m.localOffset.Set(wall.Sub(a.Midpoint()).Seconds())
}
