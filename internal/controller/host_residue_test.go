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
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// residueOwner is the owner name a host records for its VMs in these tests:
// it must never reach the Host's status.
const residueOwner = "secret-tenant-vm"

// residueTestReport is a measured report: one owned VM (with its recorded
// owner), and the given placements, with counts to match.
func residueTestReport(extra ...*providerv1.ResiduePlacement) *providerv1.ResidueReport {
	r := &providerv1.ResidueReport{State: providerv1.ResidueReportState_RESIDUE_REPORT_STATE_MEASURED, SnapshotAgeSeconds: 5}
	counts := map[[2]int32]uint32{{1, 1}: 1}
	r.Placements = append(r.Placements, &providerv1.ResiduePlacement{VmUid: "7d1e0000-0000-4000-8000-000000000000",
		BindingId: bytes.Repeat([]byte{1}, 16), ProviderUid: string(identityProviderUID), OwnerNamespace: "tenant-b", OwnerName: residueOwner,
		Presence: providerv1.VMPresence_VM_PRESENCE_PRESENT, ItemKinds: 1 << providerv1.ResidueKind_RESIDUE_KIND_STORE_RECORD,
		Class: providerv1.ResidueClass_RESIDUE_CLASS_OWNED})
	for _, p := range extra {
		r.Placements = append(r.Placements, p)
		counts[[2]int32{int32(p.GetClass()), int32(providerv1.ResidueKind_RESIDUE_KIND_TAP)}]++
	}
	for c := int32(1); c <= 4; c++ {
		for k := int32(1); k <= 9; k++ {
			if n := counts[[2]int32{c, k}]; n > 0 {
				r.Counts = append(r.Counts, &providerv1.ResidueCount{Class: providerv1.ResidueClass(c), Kind: providerv1.ResidueKind(k), Count: n})
			}
		}
	}
	return r
}

// residueTAP is a placement of VM i holding only a TAP, of class c.
func residueTAP(i int, c providerv1.ResidueClass) *providerv1.ResiduePlacement {
	p := &providerv1.ResiduePlacement{VmUid: fmt.Sprintf("7d1e0000-0000-4000-8000-%012d", i), BindingId: bytes.Repeat([]byte{2}, 16),
		Presence: providerv1.VMPresence_VM_PRESENCE_NO_RECORD, ItemKinds: 1 << providerv1.ResidueKind_RESIDUE_KIND_TAP, Class: c}
	if c == providerv1.ResidueClass_RESIDUE_CLASS_TOMBSTONED {
		p.Presence = providerv1.VMPresence_VM_PRESENCE_DELETED
	}
	return p
}

// tamperedResidueAnswer is a, its residue report changed after signing
// (every placement made owned, the counts dropped), the signature kept.
func tamperedResidueAnswer(t require.TestingT, a *contracts.SignedAnswer) *contracts.SignedAnswer {
	ha := &providerv1.HostAnswer{}
	require.NoError(t, proto.Unmarshal(a.Body, ha))
	ha.Residue.Counts = nil
	for _, p := range ha.Residue.Placements {
		p.Class = providerv1.ResidueClass_RESIDUE_CLASS_OWNED
	}
	b, err := proto.MarshalOptions{Deterministic: true}.Marshal(ha)
	require.NoError(t, err)
	out := *a
	out.Body = b
	return &out
}

// residueSnapshotAt is when the fixture host's agent took its residue
// snapshot: the report's age follows the fixture clock from it.
var residueSnapshotAt = map[*invFixture]time.Time{}

// newResidueFixture is a host whose agent reports report(), its snapshot
// taken when the fixture starts (retakeResidue takes a new one).
func newResidueFixture(t *testing.T, report *func() *providerv1.ResidueReport) *invFixture {
	f := newInvFixture(t, testPolicy(t))
	f.signed.apiVersion = hostidentity.NetworkAgentAPIVersion
	f.signed.storeCapacity = func() *providerv1.StoreCapacity { return capacityOf(10) }
	f.signed.storage = func() *providerv1.HostStorage { return &providerv1.HostStorage{} }
	f.signed.network = func() *providerv1.HostNetwork { return &providerv1.HostNetwork{} }
	f.signed.residue = func() *providerv1.ResidueReport {
		if *report == nil {
			return nil
		}
		r := proto.CloneOf((*report)())
		if r.GetState() == providerv1.ResidueReportState_RESIDUE_REPORT_STATE_MEASURED {
			r.SnapshotAgeSeconds = uint32(f.clock.Now().Sub(residueSnapshotAt[f]) / time.Second)
		}
		return r
	}
	residueSnapshotAt[f] = f.clock.Now()
	t.Cleanup(func() { delete(residueSnapshotAt, f) })
	return f
}

// retakeResidue makes the fixture host's agent take a new snapshot now.
func retakeResidue(f *invFixture) { residueSnapshotAt[f] = f.clock.Now() }

// TestHostResidue: the heartbeat asks for the residue report; a verified
// report sets agentResidue (counts and up to 16 placements that are not
// owned, by opaque identifiers only) and the HostResidue condition, by the
// most serious class; an identical report changes nothing of it; no
// snapshot is Unknown; a report withdrawn is Unknown; an agent that never
// reported leaves both absent.
func TestHostResidue(t *testing.T) {
	var report func() *providerv1.ResidueReport
	f := newResidueFixture(t, &report)

	// An agent that does not report residue: nothing.
	h := f.reconcile(t)
	assert.EqualValues(t, hostidentity.ResidueVersion, f.lastQuery(t).ResidueVersion)
	assert.Nil(t, h.Status.AgentResidue)
	assert.Nil(t, meta.FindStatusCondition(h.Status.Conditions, infravirtrigaudiov1beta1.HostConditionResidue))

	// Owned only: False/None.
	report = func() *providerv1.ResidueReport { return residueTestReport() }
	f.clock.advance(time.Second)
	h = f.reconcile(t)
	requireCond(t, h, infravirtrigaudiov1beta1.HostConditionResidue, metav1.ConditionFalse, infravirtrigaudiov1beta1.HostReasonResidueNone)
	require.NotNil(t, h.Status.AgentResidue)
	assert.True(t, h.Status.AgentResidue.Measured)
	assert.Empty(t, h.Status.AgentResidue.Placements, "owned placements are never named")
	assert.Equal(t, []infravirtrigaudiov1beta1.HostAgentResidueCount{{Class: infravirtrigaudiov1beta1.HostResidueOwned,
		Kind: infravirtrigaudiov1beta1.HostResidueStoreRecord, Count: 1}}, h.Status.AgentResidue.Counts)

	// Residue of every class: True by the most serious, then less.
	for _, tc := range []struct {
		extra  []*providerv1.ResiduePlacement
		reason string
	}{
		{[]*providerv1.ResiduePlacement{residueTAP(1, providerv1.ResidueClass_RESIDUE_CLASS_TOMBSTONED)}, infravirtrigaudiov1beta1.HostReasonResidueTombstoned},
		{[]*providerv1.ResiduePlacement{residueTAP(1, providerv1.ResidueClass_RESIDUE_CLASS_TOMBSTONED),
			residueTAP(2, providerv1.ResidueClass_RESIDUE_CLASS_UNRECORDED)}, infravirtrigaudiov1beta1.HostReasonResidueUnrecorded},
		{[]*providerv1.ResiduePlacement{residueTAP(2, providerv1.ResidueClass_RESIDUE_CLASS_UNRECORDED),
			residueTAP(3, providerv1.ResidueClass_RESIDUE_CLASS_INCONSISTENT)}, infravirtrigaudiov1beta1.HostReasonResidueInconsistent},
	} {
		report = func() *providerv1.ResidueReport { return residueTestReport(tc.extra...) }
		f.clock.advance(time.Second)
		h = f.reconcile(t)
		requireCond(t, h, infravirtrigaudiov1beta1.HostConditionResidue, metav1.ConditionTrue, tc.reason)
		require.Len(t, h.Status.AgentResidue.Placements, len(tc.extra))
	}
	assert.Equal(t, infravirtrigaudiov1beta1.HostResidueInconsistent, h.Status.AgentResidue.Placements[0].Class, "the most serious first")
	assert.Equal(t, 1, residueEvents(f, "Warning"), "one Warning when the condition became True")

	// Redaction: the Host's status never carries the recorded owner.
	raw, err := json.Marshal(h.Status)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), residueOwner)
	assert.NotContains(t, string(raw), "tenant-b")

	// An identical report changes nothing of agentResidue (not even its
	// ObservedAt), however much later.
	before := h.Status.AgentResidue.DeepCopy()
	f.clock.advance(time.Minute)
	h = f.reconcile(t)
	assert.Equal(t, before, h.Status.AgentResidue, "an identical report rewrote agentResidue")

	// TAP list overflow with nothing else.
	report = func() *providerv1.ResidueReport {
		r := residueTestReport()
		r.TapListOverflow = true
		return r
	}
	f.clock.advance(time.Second)
	h = f.reconcile(t)
	requireCond(t, h, infravirtrigaudiov1beta1.HostConditionResidue, metav1.ConditionTrue, infravirtrigaudiov1beta1.HostReasonResidueTapListOverflow)
	assert.NotEqual(t, before.ObservedAt, h.Status.AgentResidue.ObservedAt, "a changed report is a new observation")

	// No snapshot: Unknown, never "no residue".
	report = func() *providerv1.ResidueReport {
		return &providerv1.ResidueReport{State: providerv1.ResidueReportState_RESIDUE_REPORT_STATE_NOT_MEASURED}
	}
	f.clock.advance(time.Second)
	h = f.reconcile(t)
	requireCond(t, h, infravirtrigaudiov1beta1.HostConditionResidue, metav1.ConditionUnknown, infravirtrigaudiov1beta1.HostReasonResidueNotMeasured)
	assert.False(t, h.Status.AgentResidue.Measured)
	assert.Empty(t, h.Status.AgentResidue.Counts)

	// Withdrawn: Unknown/NotReported, the mirror dropped.
	report = nil
	f.clock.advance(time.Second)
	h = f.reconcile(t)
	requireCond(t, h, infravirtrigaudiov1beta1.HostConditionResidue, metav1.ConditionUnknown, infravirtrigaudiov1beta1.HostReasonResidueNotReported)
	assert.Nil(t, h.Status.AgentResidue)
}

// residueGauge is virtrigaud_host_residue_items of the fixture's Provider
// and class.
func residueGauge(t *testing.T, class string) float64 {
	t.Helper()
	families, err := ctrlmetrics.Registry.Gather()
	require.NoError(t, err)
	for _, fam := range families {
		if fam.GetName() != "virtrigaud_host_residue_items" {
			continue
		}
		for _, m := range fam.GetMetric() {
			labels := map[string]string{}
			for _, lp := range m.GetLabel() {
				labels[lp.GetName()] = lp.GetValue()
			}
			if labels["provider"] == clusteredNS+"/prov-cluster" && labels["class"] == class {
				return m.GetGauge().GetValue()
			}
		}
	}
	return 0
}

// TestHostResidue_StaleSnapshot: a verified report whose snapshot is older
// than three minutes (the agent's collection keeps failing) is Unknown/Stale
// and leaves the residue metric; a new snapshot restores the verdict.
// snapshotAt moves only in steps of five minutes.
func TestHostResidue_StaleSnapshot(t *testing.T) {
	report := func() *providerv1.ResidueReport {
		return residueTestReport(residueTAP(1, providerv1.ResidueClass_RESIDUE_CLASS_UNRECORDED))
	}
	f := newResidueFixture(t, &report)
	h := f.reconcile(t)
	requireCond(t, h, infravirtrigaudiov1beta1.HostConditionResidue, metav1.ConditionTrue, infravirtrigaudiov1beta1.HostReasonResidueUnrecorded)
	require.NotNil(t, h.Status.AgentResidue.SnapshotAt)
	assert.Equal(t, f.clock.Now().Truncate(residueSnapshotGrain).Unix(), h.Status.AgentResidue.SnapshotAt.Unix())
	assert.Equal(t, 1.0, residueGauge(t, "Unrecorded"))

	f.clock.advance(residueStaleAfter + time.Second)
	h = f.reconcile(t)
	requireCond(t, h, infravirtrigaudiov1beta1.HostConditionResidue, metav1.ConditionUnknown, infravirtrigaudiov1beta1.HostReasonResidueStale)
	assert.Equal(t, 0.0, residueGauge(t, "Unrecorded"))

	retakeResidue(f)
	f.clock.advance(time.Second)
	h = f.reconcile(t)
	requireCond(t, h, infravirtrigaudiov1beta1.HostConditionResidue, metav1.ConditionTrue, infravirtrigaudiov1beta1.HostReasonResidueUnrecorded)
	assert.Equal(t, 1.0, residueGauge(t, "Unrecorded"))
}

// TestHostResidue_HeldOrUntrustedNotClean: no path that gets no verified
// answer leaves a clean (False/None) verdict as current: a host whose store
// regressed (held), or whose enrolment the manager no longer holds, is
// Unknown/Stale and leaves the residue metric; a revoked one loses the
// mirror and the condition; a Host whose Provider stops running per-host
// agents loses them too.
func TestHostResidue_HeldOrUntrustedNotClean(t *testing.T) {
	report := func() *providerv1.ResidueReport { return residueTestReport() }
	setup := func(t *testing.T) *invFixture {
		f := newResidueFixture(t, &report)
		for range 4 {
			f.clock.advance(time.Second)
			h := f.reconcile(t)
			requireCond(t, h, infravirtrigaudiov1beta1.HostConditionResidue, metav1.ConditionFalse, infravirtrigaudiov1beta1.HostReasonResidueNone)
		}
		require.Equal(t, 1.0, residueGauge(t, "Owned"))
		return f
	}

	t.Run("store regressed", func(t *testing.T) {
		f := setup(t)
		f.signed.host.rollBack(3)
		h := f.reconcile(t)
		requireCond(t, h, HostConditionAgentStoreRegressed, metav1.ConditionTrue, reasonHostStoreRegressed)
		requireCond(t, h, infravirtrigaudiov1beta1.HostConditionResidue, metav1.ConditionUnknown, infravirtrigaudiov1beta1.HostReasonResidueStale)
		assert.Equal(t, 0.0, residueGauge(t, "Owned"))
	})
	t.Run("no enrolment", func(t *testing.T) {
		f := setup(t)
		f.r.HostAnswers.Trust = noEnrolmentTrust{f.r.HostAnswers.Trust}
		f.clock.advance(time.Second)
		h := f.reconcile(t)
		requireCond(t, h, HostConditionAgentAnswer, metav1.ConditionFalse, reasonHostAnswerNoTrust)
		requireCond(t, h, infravirtrigaudiov1beta1.HostConditionResidue, metav1.ConditionUnknown, infravirtrigaudiov1beta1.HostReasonResidueStale)
		assert.NotNil(t, h.Status.AgentResidue, "the mirror is kept, with its age")
		assert.Equal(t, 0.0, residueGauge(t, "Owned"))
	})
	t.Run("no enrolment, revoked", func(t *testing.T) {
		f := setup(t)
		f.r.HostAnswers.Trust = noEnrolmentTrust{f.r.HostAnswers.Trust}
		h := f.reconcile(t)
		h.Spec.Revoked = true
		require.NoError(t, f.r.Update(context.Background(), h))
		f.clock.advance(time.Second)
		h = f.reconcile(t)
		assert.Nil(t, meta.FindStatusCondition(h.Status.Conditions, infravirtrigaudiov1beta1.HostConditionResidue))
		assert.Nil(t, h.Status.AgentResidue)
		assert.Equal(t, 0.0, residueGauge(t, "Owned"))
	})
	t.Run("provider stops running per-host agents", func(t *testing.T) {
		f := setup(t)
		p := &infravirtrigaudiov1beta1.Provider{}
		require.NoError(t, f.r.Get(context.Background(), client.ObjectKeyFromObject(f.provider), p))
		p.Spec.Type = infravirtrigaudiov1beta1.ProviderTypeLibvirt
		require.NoError(t, f.r.Update(context.Background(), p))
		f.clock.advance(time.Second)
		h := f.reconcile(t)
		assert.Nil(t, meta.FindStatusCondition(h.Status.Conditions, infravirtrigaudiov1beta1.HostConditionResidue))
		assert.Nil(t, h.Status.AgentResidue)
		assert.Equal(t, 0.0, residueGauge(t, "Owned"))
	})
}

// residueEvents drains the recorded events and counts the HostResidue ones
// of type typ.
func residueEvents(f *invFixture, typ string) int {
	n := 0
	for {
		select {
		case ev := <-f.events.Events:
			if strings.HasPrefix(ev, typ+" "+eventReasonHostResidue+" ") {
				n++
			}
		default:
			return n
		}
	}
}

// TestHostResidue_PlacementsBounded: at most 16 placements are named, the
// most serious class first.
func TestHostResidue_PlacementsBounded(t *testing.T) {
	var extra []*providerv1.ResiduePlacement
	for i := 1; i <= 20; i++ {
		c := providerv1.ResidueClass_RESIDUE_CLASS_TOMBSTONED
		if i == 20 {
			c = providerv1.ResidueClass_RESIDUE_CLASS_UNRECORDED
		}
		extra = append(extra, residueTAP(i, c))
	}
	report := func() *providerv1.ResidueReport { return residueTestReport(extra...) }
	f := newResidueFixture(t, &report)
	h := f.reconcile(t)
	require.NotNil(t, h.Status.AgentResidue)
	require.Len(t, h.Status.AgentResidue.Placements, maxResidueStatusPlacements)
	assert.Equal(t, infravirtrigaudiov1beta1.HostResidueUnrecorded, h.Status.AgentResidue.Placements[0].Class)
	assert.Equal(t, "7d1e0000-0000-4000-8000-000000000020", h.Status.AgentResidue.Placements[0].VMUID)
	assert.Equal(t, strings.Repeat("02", 16), h.Status.AgentResidue.Placements[0].BindingID)
	assert.Equal(t, []infravirtrigaudiov1beta1.HostResidueKind{infravirtrigaudiov1beta1.HostResidueTAP}, h.Status.AgentResidue.Placements[0].Kinds)
}

// TestHostResidue_UnverifiedIgnored: a residue report changed after the
// host signed it makes the answer unverified: the Host's residue status
// stays as the last verified answer left it.
func TestHostResidue_UnverifiedIgnored(t *testing.T) {
	report := func() *providerv1.ResidueReport {
		return residueTestReport(residueTAP(1, providerv1.ResidueClass_RESIDUE_CLASS_INCONSISTENT))
	}
	f := newResidueFixture(t, &report)
	h := f.reconcile(t)
	requireCond(t, h, infravirtrigaudiov1beta1.HostConditionResidue, metav1.ConditionTrue, infravirtrigaudiov1beta1.HostReasonResidueInconsistent)
	want := h.Status.AgentResidue.DeepCopy()
	wantCond := meta.FindStatusCondition(h.Status.Conditions, infravirtrigaudiov1beta1.HostConditionResidue).DeepCopy()

	f.signed.tamperResidue = true
	f.clock.advance(time.Second)
	h = f.reconcile(t)
	requireCond(t, h, HostConditionAgentAnswer, metav1.ConditionFalse, reasonHostAnswerMissing)
	assert.Equal(t, want, h.Status.AgentResidue, "an unverified report changed agentResidue")
	// The last verdict is not presented as current (Unknown/Stale), and the
	// host leaves the residue metric.
	requireCond(t, h, infravirtrigaudiov1beta1.HostConditionResidue, metav1.ConditionUnknown, infravirtrigaudiov1beta1.HostReasonResidueStale)
	assert.Equal(t, 0.0, residueGauge(t, "Inconsistent"))
	f.signed.tamperResidue = false
	f.clock.advance(time.Second)
	h = f.reconcile(t)
	assert.Equal(t, wantCond.Reason, cond(t, h, infravirtrigaudiov1beta1.HostConditionResidue).Reason, "a verified answer restores it")
	assert.Equal(t, 1.0, residueGauge(t, "Inconsistent"))
	f.signed.tamperResidue = true

	// An unsigned answer likewise.
	f.signed.tamperResidue, f.signed.unsigned = false, true
	f.clock.advance(time.Second)
	h = f.reconcile(t)
	assert.Equal(t, want, h.Status.AgentResidue)
}

// TestResidueConditionMessage: the HostResidue message says what happens to
// the items by reason: tombstoned items are collected by the agent once
// proven unowned; unrecorded, inconsistent and overflowed ones are reported
// only, never removed automatically, and a VM that is gone is the operator's
// placement_delete. A tombstoned item beside a more serious reason is named
// as collected too.
func TestResidueConditionMessage(t *testing.T) {
	count := func(c infravirtrigaudiov1beta1.HostResidueClass) infravirtrigaudiov1beta1.HostAgentResidueCount {
		return infravirtrigaudiov1beta1.HostAgentResidueCount{Class: c, Count: 1}
	}
	tests := []struct {
		name         string
		counts       []infravirtrigaudiov1beta1.HostAgentResidueCount
		overflow     bool
		reason       string
		wantReported bool
		wantCollects bool
	}{
		{"tombstoned", []infravirtrigaudiov1beta1.HostAgentResidueCount{count(infravirtrigaudiov1beta1.HostResidueTombstoned)},
			false, infravirtrigaudiov1beta1.HostReasonResidueTombstoned, false, true},
		{"unrecorded", []infravirtrigaudiov1beta1.HostAgentResidueCount{count(infravirtrigaudiov1beta1.HostResidueUnrecorded)},
			false, infravirtrigaudiov1beta1.HostReasonResidueUnrecorded, true, false},
		{"inconsistent", []infravirtrigaudiov1beta1.HostAgentResidueCount{count(infravirtrigaudiov1beta1.HostResidueInconsistent)},
			false, infravirtrigaudiov1beta1.HostReasonResidueInconsistent, true, false},
		{"overflow", nil, true, infravirtrigaudiov1beta1.HostReasonResidueTapListOverflow, true, false},
		{"unrecorded beside tombstoned", []infravirtrigaudiov1beta1.HostAgentResidueCount{
			count(infravirtrigaudiov1beta1.HostResidueUnrecorded), count(infravirtrigaudiov1beta1.HostResidueTombstoned)},
			false, infravirtrigaudiov1beta1.HostReasonResidueUnrecorded, true, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			status, reason, msg := residueCondition(&infravirtrigaudiov1beta1.HostAgentResidueStatus{
				Measured: true, Counts: tt.counts, TapListOverflow: tt.overflow})
			assert.Equal(t, metav1.ConditionTrue, status)
			assert.Equal(t, tt.reason, reason)
			assert.Equal(t, tt.wantReported, strings.Contains(msg, "reported only"), msg)
			assert.Equal(t, tt.wantReported, strings.Contains(msg, "placement_delete"), msg)
			assert.Equal(t, tt.wantCollects, strings.Contains(msg, "collect"), msg)
			assert.NotContains(t, msg, "nothing is removed")
		})
	}
}
