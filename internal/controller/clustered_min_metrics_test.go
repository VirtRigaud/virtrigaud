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
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/k8s"
	"github.com/projectbeskar/virtrigaud/internal/obs/metrics"
	"github.com/projectbeskar/virtrigaud/internal/operation"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
)

// Tests of the minimal clustered observability set: the fencing host gauges,
// the wake counters, the operation counters, the OutcomeUnknown gauge and the
// op_id/epoch log fields.

// sampleOf returns the value of the series of family name whose labels are
// exactly labels (counter, gauge, or histogram sample count), or 0.
func sampleOf(t *testing.T, name string, labels map[string]string) float64 {
	t.Helper()
	families, err := metrics.GetRegistry().Gather()
	require.NoError(t, err)
	for _, f := range families {
		if f.GetName() != name {
			continue
		}
		for _, m := range f.GetMetric() {
			got := map[string]string{}
			for _, lp := range m.GetLabel() {
				got[lp.GetName()] = lp.GetValue()
			}
			if len(got) != len(labels) {
				continue
			}
			match := true
			for k, v := range labels {
				match = match && got[k] == v
			}
			if !match {
				continue
			}
			switch {
			case m.GetCounter() != nil:
				return m.GetCounter().GetValue()
			case m.GetGauge() != nil:
				return m.GetGauge().GetValue()
			case m.GetHistogram() != nil:
				return float64(m.GetHistogram().GetSampleCount())
			}
		}
	}
	return 0
}

// TestFencingHostCounts: hosts enrolled in fencing mode count as not activated
// until their activation run is complete at the term's epoch, including hosts
// the manager never drove; a lost term makes every host not activated.
func TestFencingHostCounts(t *testing.T) {
	term := operation.Epoch{Counter: 3, Holder: fid(0xE1)}
	auth := &fakeFencingAuthority{epochs: map[string]operation.Epoch{"p-uid": term}}
	h := &HostAnswers{Fencing: auth}
	prov := &infravirtrigaudiov1beta1.Provider{}
	prov.Namespace, prov.Name, prov.UID = "ns", "prov", "p-uid"

	h.noteFencingEnrolment(prov, "driven", true)
	h.noteFencingEnrolment(prov, "stale", true)
	h.noteFencingEnrolment(prov, "never", true)
	h.noteFencingEnrolment(prov, "legacy", false)
	h.updateFencing(prov, "driven", func(st *hostFencingState) { st.activated, st.complete = term, true })
	h.updateFencing(prov, "stale", func(st *hostFencingState) {
		st.activated, st.complete = operation.Epoch{Counter: 2, Holder: fid(0xE1)}, true
	})

	got := h.fencingHostCounts()
	assert.Equal(t, map[string]metrics.FencingHostCount{"ns/prov": {Enrolled: 3, NotActivated: 2}}, got,
		"only the host complete at the term is activated; non-fencing hosts are not counted")

	h.updateFencing(prov, "never", func(st *hostFencingState) { st.activated = term })
	assert.Equal(t, 2, h.fencingHostCounts()["ns/prov"].NotActivated, "an incomplete run is not activated")
	h.updateFencing(prov, "never", func(st *hostFencingState) { st.complete = true })
	assert.Equal(t, 1, h.fencingHostCounts()["ns/prov"].NotActivated)

	// It is the scrape source of the gauges.
	assert.Equal(t, 1.0, sampleOf(t, "virtrigaud_fencing_hosts_not_activated", map[string]string{"provider": "ns/prov"}))
	assert.Equal(t, 3.0, sampleOf(t, "virtrigaud_fencing_hosts_enrolled", map[string]string{"provider": "ns/prov"}))

	auth.epochs = nil
	assert.Equal(t, 3, h.fencingHostCounts()["ns/prov"].NotActivated, "no term held: no host is activated")

	h.forgetFencingEnrolled("ns", "never")
	h.noteFencingEnrolment(prov, "driven", false)
	assert.Equal(t, 1, h.fencingHostCounts()["ns/prov"].Enrolled)
	metrics.SetFencingHostsSource(nil)
}

// TestWakeMetrics: the capacity wake mappers count one event per call, with
// the number of VMs they wake, by provider and reason.
func TestWakeMetrics(t *testing.T) {
	f := newWakeFixture(t, append(capBase(),
		waiterVM("waiter-a", "prov-cluster"),
		waiterVM("waiter-b", "prov-cluster"),
	)...)
	provider := capNS + "/prov-cluster"
	ev := func(reason string) float64 {
		return sampleOf(t, "virtrigaud_vm_wake_events_total", map[string]string{"provider": provider, "reason": reason})
	}
	vms := func(reason string) float64 {
		return sampleOf(t, "virtrigaud_vm_wake_vms", map[string]string{"provider": provider, "reason": reason})
	}
	relBefore, hostBefore := ev(metrics.WakeReasonCapacityReleased), ev(metrics.WakeReasonHostCapacity)
	relVMs := vms(metrics.WakeReasonCapacityReleased)

	gone := withPlacement(capVM("gone"), "host-alpha", "")
	require.Len(t, f.r.waitersForReleasedVM(context.Background(), gone), 2)
	require.Len(t, f.r.waitersForHost(context.Background(), capHost("host-alpha", 4)), 2)

	assert.Equal(t, relBefore+1, ev(metrics.WakeReasonCapacityReleased))
	assert.Equal(t, hostBefore+1, ev(metrics.WakeReasonHostCapacity))
	assert.Equal(t, relVMs+1, vms(metrics.WakeReasonCapacityReleased), "one observation of the fan-out")

	// A Host that is Ready for a power-on adds the host_ready wake.
	readyBefore := ev(metrics.WakeReasonHostReady)
	h := readyHost("host-alpha", capNS, "pool-a", "prov-cluster")
	f.r.vmsToWakeForHost(context.Background(), h)
	assert.Equal(t, readyBefore+1, ev(metrics.WakeReasonHostReady))
}

// TestObserveOutcomeUnknown: a VM entering the OperationOutcomeUnknown hold is
// counted once as an OutcomeUnknown outcome of its attempt's kind and held in
// the gauge until it leaves the hold.
func TestObserveOutcomeUnknown(t *testing.T) {
	vm := capVM("held-vm")
	vm.Spec.ProviderRef.Name = "prov-cluster"
	vm.Status.OperationAttempts = []infravirtrigaudiov1beta1.OperationAttempt{{
		Kind: infravirtrigaudiov1beta1.OperationAttemptKindPowerOn, Attempt: 1, OpID: "aa",
		Phase: infravirtrigaudiov1beta1.OperationAttemptPhaseSent}}
	provider := capNS + "/prov-cluster"
	outcome := map[string]string{"provider": provider, "kind": "PowerOn", "outcome": metrics.OutcomeUnknown}
	before := sampleOf(t, "virtrigaud_operation_outcomes_total", outcome)
	gauge := func() float64 {
		return sampleOf(t, "virtrigaud_operation_outcome_unknown_vms", map[string]string{"provider": provider})
	}
	base := gauge()

	k8s.SetReadyCondition(&vm.Status.Conditions, metav1.ConditionFalse, k8s.ReasonOperationOutcomeUnknown, "unknown", 1)
	observeOutcomeUnknown(vm)
	observeOutcomeUnknown(vm)
	assert.Equal(t, before+1, sampleOf(t, "virtrigaud_operation_outcomes_total", outcome), "counted at entry, not at every look")
	assert.Equal(t, base+1, gauge())

	k8s.SetReadyCondition(&vm.Status.Conditions, metav1.ConditionFalse, k8s.ReasonOperationFailedDirty, "dirty", 1)
	observeOutcomeUnknown(vm)
	assert.Equal(t, base, gauge())
}

// TestOpLogFields: lines carry op_id and the term's epoch counter, 0 without
// host answers or a held term.
func TestOpLogFields(t *testing.T) {
	prov := &infravirtrigaudiov1beta1.Provider{}
	prov.UID = "p-uid"
	auth := &fakeFencingAuthority{epochs: map[string]operation.Epoch{"p-uid": {Counter: 7, Holder: fid(0xE1)}}}
	r := &VirtualMachineReconciler{HostAnswers: &HostAnswers{Fencing: auth}}
	assert.Equal(t, []any{"op_id", "ab", "epoch", uint64(7)}, r.opLogFields(prov, "ab"))
	assert.Equal(t, []any{"op_id", "ab", "epoch", uint64(0)}, (&VirtualMachineReconciler{}).opLogFields(prov, "ab"))
	assert.Equal(t, []any{"op_id", "ab", "epoch", uint64(0)}, r.opLogFields(nil, "ab"))
	auth.epochs = nil
	assert.Equal(t, []any{"op_id", "ab", "epoch", uint64(0)}, r.opLogFields(prov, "ab"))
}

// TestIdentityCreate_OperationMetrics: a Create attempt is counted when its
// marker is recorded and again by its terminal outcome, under the Provider.
func TestIdentityCreate_OperationMetrics(t *testing.T) {
	provider := clusteredNS + "/prov-cluster"
	attempts := map[string]string{"provider": provider, "kind": "Create"}
	outcomes := map[string]string{"provider": provider, "kind": "Create", "outcome": "Succeeded"}
	ba := sampleOf(t, "virtrigaud_operation_attempts_total", attempts)
	bo := sampleOf(t, "virtrigaud_operation_outcomes_total", outcomes)

	stub := newIdentityStub()
	r, req := identityFixture(t, stub)
	stub.onSend = func(contracts.PreparedOperation) (contracts.OperationAnswer, error) {
		return contracts.OperationAnswer{ID: "vm-1"}, nil
	}
	reconcileN(t, r, req, 1)

	assert.Equal(t, ba+1, sampleOf(t, "virtrigaud_operation_attempts_total", attempts))
	assert.Equal(t, bo+1, sampleOf(t, "virtrigaud_operation_outcomes_total", outcomes))
}
