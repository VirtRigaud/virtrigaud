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
	"sync"
	"sync/atomic"

	"github.com/prometheus/client_golang/prometheus"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
)

// The minimal observability set of a clustered Provider: how many enrolled
// hosts have not activated the manager's fencing term, how many VMs each
// wake reaches, and the outcome of every signed operation. Every label is
// bounded: the Provider ("namespace/name"), an operation kind, an outcome or
// a wake reason. No metric is labelled with an op_id, a VM name or a uid.

// FencingHostCount is what the manager knows of one Provider's enrolled hosts
// in fencing mode.
type FencingHostCount struct {
	// Enrolled is the number of hosts the manager holds an enrolment in
	// fencing mode for (read at a heartbeat since the manager started).
	Enrolled int
	// NotActivated is how many of them have not completed their activation of
	// the manager term's epoch (all of them while the manager holds no epoch
	// for the Provider).
	NotActivated int
}

// fencingHostsSource returns the current counts, by Provider
// ("namespace/name"); nil until a source is set.
var fencingHostsSource atomic.Pointer[func() map[string]FencingHostCount]

// SetFencingHostsSource sets the function the fencing host gauges are read
// from at every scrape (the manager's host answers). Setting nil removes it.
func SetFencingHostsSource(f func() map[string]FencingHostCount) {
	if f == nil {
		fencingHostsSource.Store(nil)
		return
	}
	fencingHostsSource.Store(&f)
}

var (
	fencingHostsEnrolledDesc = prometheus.NewDesc("virtrigaud_fencing_hosts_enrolled",
		"Hosts the manager holds an enrolment in fencing mode for, by provider (namespace/name). Hosts the manager has not read at a heartbeat since it started are not counted.",
		[]string{"provider"}, nil)
	fencingHostsNotActivatedDesc = prometheus.NewDesc("virtrigaud_fencing_hosts_not_activated",
		"Enrolled hosts in fencing mode that have not completed their activation of the manager term's epoch, by provider (namespace/name): hosts never driven, hosts still activating, and every host while the manager holds no epoch. 0 for every provider means all enrolled hosts are activated.",
		[]string{"provider"}, nil)
)

// fencingHostsCollector reads the fencing host counts at scrape time, so the
// gauges are exact when scraped (an epoch change shows at once).
type fencingHostsCollector struct{}

// Describe implements prometheus.Collector.
func (fencingHostsCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- fencingHostsEnrolledDesc
	ch <- fencingHostsNotActivatedDesc
}

// Collect implements prometheus.Collector.
func (fencingHostsCollector) Collect(ch chan<- prometheus.Metric) {
	src := fencingHostsSource.Load()
	if src == nil {
		return
	}
	for provider, c := range (*src)() {
		ch <- prometheus.MustNewConstMetric(fencingHostsEnrolledDesc, prometheus.GaugeValue, float64(c.Enrolled), provider)
		ch <- prometheus.MustNewConstMetric(fencingHostsNotActivatedDesc, prometheus.GaugeValue, float64(c.NotActivated), provider)
	}
}

// NewFencingHostsCollector returns the collector of the fencing host gauges.
// It is registered on the manager's registry at start; tests register it on a
// private one.
func NewFencingHostsCollector() prometheus.Collector { return fencingHostsCollector{} }

func init() {
	ctrlmetrics.Registry.MustRegister(NewFencingHostsCollector())
}

// Reasons of virtrigaud_vm_wake_events_total: what woke VirtualMachines that
// were waiting. A fixed set.
const (
	// WakeReasonCapacityReleased: another VM released capacity on the
	// Provider (waiters for capacity).
	WakeReasonCapacityReleased = "capacity_released"
	// WakeReasonHostCapacity: a Host of the Provider may have gained capacity
	// (waiters for capacity).
	WakeReasonHostCapacity = "host_capacity"
	// WakeReasonHostReady: a Host became Ready for a power-on (VMs held until
	// it is).
	WakeReasonHostReady = "host_ready"
	// WakeReasonEpochCommitted: an epoch was committed for the Provider (VMs
	// held for a host answer).
	WakeReasonEpochCommitted = "epoch_committed"
	// WakeReasonHostSendReady: a host became ready to be sent operations (VMs
	// held for it).
	WakeReasonHostSendReady = "host_send_ready"
	// WakeReasonHostNetworkReport: a Host's verified network report
	// (reportedLabels) or its AgentAnswerVerified status changed (VMs held
	// HostCannotEnforce on it, an agent's network refusal among them).
	WakeReasonHostNetworkReport = "host_network_report"
)

var (
	vmWakeEventsTotal = registerer.NewCounterVec(
		prometheus.CounterOpts{
			Name: "virtrigaud_vm_wake_events_total",
			Help: "Events that woke waiting VirtualMachines (a Host condition or capacity change, an epoch commit), by provider (namespace/name) and reason. An event that wakes no VM is counted too.",
		},
		[]string{"provider", "reason"},
	)
	vmWakeVMs = registerer.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "virtrigaud_vm_wake_vms",
			Help:    "VirtualMachines woken by one event, by provider (namespace/name) and reason. The _sum is the total number of VMs woken.",
			Buckets: []float64{0, 1, 2, 5, 10, 25, 50, 100, 250, 500, 1000, 5000},
		},
		[]string{"provider", "reason"},
	)
)

// RecordVMWake counts one wake event of reason on provider ("namespace/name")
// that reached vms VirtualMachines.
func RecordVMWake(provider, reason string, vms int) {
	vmWakeEventsTotal.WithLabelValues(provider, reason).Inc()
	vmWakeVMs.WithLabelValues(provider, reason).Observe(float64(vms))
}

// hostResidueClasses are the class labels of virtrigaud_host_residue_items,
// a fixed set (the HostResidueClass values).
var hostResidueClasses = []string{"Owned", "Tombstoned", "Unrecorded", "Inconsistent"}

var hostResidueItems = registerer.NewGaugeVec(
	prometheus.GaugeOpts{
		Name: "virtrigaud_host_residue_items",
		Help: "Items the hosts of a provider (namespace/name) hold for VM placements, by residue class (Owned, Tombstoned, Unrecorded, Inconsistent), from each host's last verified residue report. Hosts without a measured report are not counted.",
	},
	[]string{"provider", "class"},
)

// hostResidue tracks the last measured residue counts of each host: byHost
// maps a Host key to its Provider and its counts by class.
var hostResidue = struct {
	sync.Mutex
	byHost map[string]hostResidueEntry
}{byHost: map[string]hostResidueEntry{}}

type hostResidueEntry struct {
	provider string
	counts   map[string]int64
}

// ObserveHostResidue records the residue counts by class of the Host hostKey
// ("namespace/name") of provider as last verified (nil: no measured report),
// and updates virtrigaud_host_residue_items for the providers it touches.
// Only the classes of hostResidueClasses are counted.
func ObserveHostResidue(hostKey, provider string, counts map[string]int64) {
	s := &hostResidue
	s.Lock()
	defer s.Unlock()
	prev, had := s.byHost[hostKey]
	if counts == nil && !had {
		return
	}
	touched := map[string]bool{provider: true}
	if had {
		touched[prev.provider] = true
	}
	if counts == nil {
		delete(s.byHost, hostKey)
	} else {
		s.byHost[hostKey] = hostResidueEntry{provider: provider, counts: counts}
	}
	for p := range touched {
		sums := map[string]int64{}
		hosts := 0
		for _, e := range s.byHost {
			if e.provider != p {
				continue
			}
			hosts++
			for c, n := range e.counts {
				sums[c] += n
			}
		}
		for _, c := range hostResidueClasses {
			if hosts == 0 {
				hostResidueItems.DeleteLabelValues(p, c)
				continue
			}
			hostResidueItems.WithLabelValues(p, c).Set(float64(sums[c]))
		}
	}
}

// ForgetHostResidue drops the Host hostKey (it no longer exists, or is no
// longer polled for signed answers).
func ForgetHostResidue(hostKey string) {
	s := &hostResidue
	s.Lock()
	prev, ok := s.byHost[hostKey]
	s.Unlock()
	if ok {
		ObserveHostResidue(hostKey, prev.provider, nil)
	}
}

// OutcomeUnknown is the outcome label of virtrigaud_operation_outcomes_total
// for an attempt whose outcome the manager cannot decide: the VM is held
// (Ready=False, reason OperationOutcomeUnknown). It is counted when a VM
// enters that hold, not at every re-check.
const OutcomeUnknown = "OutcomeUnknown"

var (
	operationAttemptsTotal = registerer.NewCounterVec(
		prometheus.CounterOpts{
			Name: "virtrigaud_operation_attempts_total",
			Help: "Signed operation attempts the manager recorded (marker Prepared), by provider (namespace/name) and kind (Create, PowerOn, PowerOff, ...).",
		},
		[]string{"provider", "kind"},
	)
	operationOutcomesTotal = registerer.NewCounterVec(
		prometheus.CounterOpts{
			Name: "virtrigaud_operation_outcomes_total",
			Help: "Terminal outcomes of signed operation attempts, by provider (namespace/name), kind and outcome (Succeeded, FailedClean, FailedDirty, Retired, Cancelled, Rejected, Superseded), plus OutcomeUnknown each time a VM enters the OutcomeUnknown hold.",
		},
		[]string{"provider", "kind", "outcome"},
	)
	operationOutcomeUnknownVMs = registerer.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "virtrigaud_operation_outcome_unknown_vms",
			Help: "VirtualMachines currently held with Ready=False reason OperationOutcomeUnknown, by provider (namespace/name). Updated when a VM is reconciled or deleted.",
		},
		[]string{"provider"},
	)
)

// RecordOperationAttempt counts one attempt of kind recorded on provider.
func RecordOperationAttempt(provider, kind string) {
	operationAttemptsTotal.WithLabelValues(provider, kind).Inc()
}

// RecordOperationOutcome counts one terminal outcome of an attempt of kind on
// provider.
func RecordOperationOutcome(provider, kind, outcome string) {
	operationOutcomesTotal.WithLabelValues(provider, kind, outcome).Inc()
}

// outcomeUnknownHeld tracks which VMs are held OutcomeUnknown: byVM maps a
// VM key to its Provider, perProv counts them per Provider.
var outcomeUnknownHeld = struct {
	sync.Mutex
	byVM    map[string]string
	perProv map[string]int
}{byVM: map[string]string{}, perProv: map[string]int{}}

// ObserveOutcomeUnknownHold records whether the VM vmKey ("namespace/name") of
// provider is held OutcomeUnknown as last observed, and updates
// virtrigaud_operation_outcome_unknown_vms. It returns true when the VM has
// just entered the hold (it was not held before as observed).
func ObserveOutcomeUnknownHold(vmKey, provider string, held bool) (entered bool) {
	s := &outcomeUnknownHeld
	s.Lock()
	defer s.Unlock()
	prev, was := s.byVM[vmKey]
	if held && was && prev == provider {
		return false
	}
	if was {
		delete(s.byVM, vmKey)
		s.perProv[prev]--
		operationOutcomeUnknownVMs.WithLabelValues(prev).Set(float64(s.perProv[prev]))
	}
	if held {
		s.byVM[vmKey] = provider
		s.perProv[provider]++
		operationOutcomeUnknownVMs.WithLabelValues(provider).Set(float64(s.perProv[provider]))
	}
	return held && !was
}

// ForgetOutcomeUnknownHold drops the VM vmKey (it no longer exists).
func ForgetOutcomeUnknownHold(vmKey string) {
	s := &outcomeUnknownHeld
	s.Lock()
	provider, was := s.byVM[vmKey]
	s.Unlock()
	if was {
		ObserveOutcomeUnknownHold(vmKey, provider, false)
	}
}
