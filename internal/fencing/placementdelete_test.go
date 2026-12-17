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

package fencing

import (
	"bytes"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	infrav1alpha1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1alpha1"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// The placement of the placement delete unit tests.
var (
	pdBinding     = bytes.Repeat([]byte{0xcd}, 16)
	pdOtherTenant = "another-tenant-vm"
)

// pdTarget is the target of the unit tests: VM tenant-a/web-1 on h1 of
// Provider prov-uid.
func pdTarget(stop bool) placementTarget {
	return placementTarget{provider: ProviderRef{Namespace: "tenant-a", Name: "ch", UID: "prov-uid"}, host: "h1",
		vm:        infrav1alpha1.RecoveryVMRef{Namespace: "tenant-a", Name: "web-1", UID: "7d1e0000-0000-4000-8000-000000000001"},
		bindingID: bytes.Clone(pdBinding), stop: stop}
}

// pdAnswer is a verified PRESENT answer about t's placement at now.
func pdAnswer(t placementTarget, now time.Time) ClaimPlacementAnswer {
	return ClaimPlacementAnswer{Verified: true, HostID: t.host, EnrolmentID: bytes.Clone(haEnrolment), VMUID: t.vm.UID,
		BindingID: bytes.Clone(t.bindingID), Presence: providerv1.VMPresence_VM_PRESENCE_PRESENT,
		AnswerDigest: bytes.Repeat([]byte{0x5a}, 32), StoreID: bytes.Clone(haStore), VerifiedAt: now}
}

// pdResidue is a verified, measured residue report from t's host at now
// listing t's placement (of t's Provider and VM, not running) after another
// tenant's placement.
func pdResidue(t placementTarget, now time.Time) PlacementResidueAnswer {
	return PlacementResidueAnswer{Verified: true, HostID: t.host, EnrolmentID: bytes.Clone(haEnrolment), VerifiedAt: now,
		AnswerDigest: bytes.Repeat([]byte{0x6b}, 32), StoreID: bytes.Clone(haStore),
		Report: &providerv1.ResidueReport{State: providerv1.ResidueReportState_RESIDUE_REPORT_STATE_MEASURED, SnapshotAgeSeconds: 10,
			Placements: []*providerv1.ResiduePlacement{
				{VmUid: "0000", BindingId: bytes.Repeat([]byte{1}, 16), ProviderUid: t.provider.UID, OwnerNamespace: "tenant-b",
					OwnerName: pdOtherTenant, Presence: providerv1.VMPresence_VM_PRESENCE_PRESENT, VmmRunning: true},
				{VmUid: t.vm.UID, BindingId: bytes.Clone(t.bindingID), ProviderUid: t.provider.UID, OwnerNamespace: t.vm.Namespace,
					OwnerName: t.vm.Name, Presence: providerv1.VMPresence_VM_PRESENCE_PRESENT},
			}}}
}

// pdEntry is t's placement's entry of r.
func pdEntry(r *PlacementResidueAnswer) *providerv1.ResiduePlacement { return r.Report.Placements[1] }

// The host's answer about the placement: only a verified answer from the
// request's host, about its VM uid and binding, asked for after the VM was
// read gone and fresh, that signs PRESENT or CREATING passes. DELETED,
// NO_RECORD and OTHER_BINDING reject the request (final), each with its own
// reason; anything unverifiable waits.
func TestPlacementDelete_JudgeAnswer(t *testing.T) {
	now := time.Now()
	readAt := now.Add(-time.Second)
	for _, tc := range []struct {
		name   string
		edit   func(*ClaimPlacementAnswer)
		reason string
		final  bool
		guard  mutationGuard
	}{
		{name: "present"},
		{name: "creating", edit: func(a *ClaimPlacementAnswer) { a.Presence = providerv1.VMPresence_VM_PRESENCE_CREATING }},
		{name: "unverified", edit: func(a *ClaimPlacementAnswer) { a.Verified = false }, reason: ReasonPlacementEvidenceMissing},
		{name: "other-host", edit: func(a *ClaimPlacementAnswer) { a.HostID = "h2" }, reason: ReasonPlacementEvidenceMissing,
			guard: guardPlacementEvidenceHost},
		{name: "other-binding-answer", edit: func(a *ClaimPlacementAnswer) { a.BindingID = bytes.Repeat([]byte{2}, 16) },
			reason: ReasonPlacementEvidenceMissing, guard: guardPlacementEvidenceBinding},
		{name: "other-vm", edit: func(a *ClaimPlacementAnswer) { a.VMUID = "other" }, reason: ReasonPlacementEvidenceMissing,
			guard: guardPlacementEvidenceBinding},
		{name: "before-read", edit: func(a *ClaimPlacementAnswer) { a.VerifiedAt = readAt.Add(-time.Millisecond) },
			reason: ReasonPlacementEvidenceMissing, guard: guardPlacementEvidenceFresh},
		{name: "no-digest", edit: func(a *ClaimPlacementAnswer) { a.AnswerDigest = nil }, reason: ReasonPlacementEvidenceMissing},
		{name: "deleted", edit: func(a *ClaimPlacementAnswer) { a.Presence = providerv1.VMPresence_VM_PRESENCE_DELETED },
			reason: ReasonPlacementAlreadyDeleted, final: true, guard: guardPlacementEvidencePresence},
		{name: "no-record", edit: func(a *ClaimPlacementAnswer) { a.Presence = providerv1.VMPresence_VM_PRESENCE_NO_RECORD },
			reason: ReasonPlacementNotHeld, final: true, guard: guardPlacementEvidencePresence},
		{name: "other-binding", edit: func(a *ClaimPlacementAnswer) { a.Presence = providerv1.VMPresence_VM_PRESENCE_OTHER_BINDING },
			reason: ReasonPlacementNotHeld, final: true, guard: guardPlacementEvidencePresence},
		{name: "unspecified", edit: func(a *ClaimPlacementAnswer) { a.Presence = providerv1.VMPresence_VM_PRESENCE_UNSPECIFIED },
			reason: ReasonPlacementEvidenceMissing, guard: guardPlacementEvidencePresence},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tg := pdTarget(false)
			a := pdAnswer(tg, now)
			if tc.edit != nil {
				tc.edit(&a)
			}
			v := judgePlacementAnswer(a, tg, readAt, now)
			assert.Equal(t, tc.reason, v.reason, v.msg)
			assert.Equal(t, tc.final, v.final, v.msg)
		})
	}

	// Stale: verified after the reading, judged past the evidence's
	// lifetime (guard fencing-placement-evidence-fresh).
	tg := pdTarget(false)
	v := judgePlacementAnswer(pdAnswer(tg, now), tg, readAt, now.Add(PlacementEvidenceMaxAge+time.Second))
	assert.Equal(t, ReasonPlacementEvidenceMissing, v.reason)
	assert.Contains(t, v.msg, "older than")
	assert.False(t, v.final)
}

// The host's residue report: required, measured, from the same host and
// enrolment, fresh, of a recent snapshot, and listing the placement as a
// record of the request's Provider and VirtualMachine. A record of another
// Provider (or of none) and a record of another owner reject the request,
// never naming the recorded owner; a running VMM waits unless the request
// says whenRunning: Stop.
func TestPlacementDelete_JudgeResidue(t *testing.T) {
	now := time.Now()
	readAt := now.Add(-time.Second)
	for _, tc := range []struct {
		name   string
		stop   bool
		edit   func(*PlacementResidueAnswer)
		reason string
		final  bool
	}{
		{name: "listed"},
		{name: "unverified", edit: func(r *PlacementResidueAnswer) { r.Verified = false }, reason: ReasonPlacementResidueUnreported},
		{name: "other-host", edit: func(r *PlacementResidueAnswer) { r.HostID = "h2" }, // guard fencing-placement-evidence-host
			reason: ReasonPlacementResidueUnreported},
		{name: "other-enrolment", edit: func(r *PlacementResidueAnswer) { r.EnrolmentID = bytes.Clone(haEnrolment2) }, // guard fencing-placement-residue-same-enrolment
			reason: ReasonPlacementResidueUnreported},
		{name: "before-read", edit: func(r *PlacementResidueAnswer) { r.VerifiedAt = readAt.Add(-time.Millisecond) }, // guard fencing-placement-residue-fresh
			reason: ReasonPlacementResidueUnreported},
		{name: "stale-answer", edit: func(r *PlacementResidueAnswer) { r.VerifiedAt = now.Add(-PlacementEvidenceMaxAge - time.Second) },
			reason: ReasonPlacementResidueUnreported},
		{name: "stale-snapshot", edit: func(r *PlacementResidueAnswer) { // guard fencing-placement-residue-fresh
			r.Report.SnapshotAgeSeconds = uint32(PlacementResidueSnapshotMaxAge/time.Second) + 1
		}, reason: ReasonPlacementResidueUnreported},
		{name: "no-report", edit: func(r *PlacementResidueAnswer) { r.Report = nil }, // guard fencing-placement-residue-required
			reason: ReasonPlacementResidueUnreported},
		{name: "not-measured", edit: func(r *PlacementResidueAnswer) {
			r.Report = &providerv1.ResidueReport{State: providerv1.ResidueReportState_RESIDUE_REPORT_STATE_NOT_MEASURED}
		}, reason: ReasonPlacementResidueUnreported},
		// Not relied on even if a report that is not measured listed the
		// placement (the answer's verification refuses such a report).
		{name: "not-measured-listing", edit: func(r *PlacementResidueAnswer) { // guard fencing-placement-residue-required
			r.Report.State = providerv1.ResidueReportState_RESIDUE_REPORT_STATE_NOT_MEASURED
		}, reason: ReasonPlacementResidueUnreported},
		{name: "unspecified-state-listing", edit: func(r *PlacementResidueAnswer) {
			r.Report.State = providerv1.ResidueReportState_RESIDUE_REPORT_STATE_UNSPECIFIED
		}, reason: ReasonPlacementResidueUnreported},
		{name: "over-limit", edit: func(r *PlacementResidueAnswer) { r.Report.OverLimit, r.Report.Placements = true, nil },
			reason: ReasonPlacementResidueUnreported},
		{name: "not-listed", edit: func(r *PlacementResidueAnswer) { r.Report.Placements = r.Report.Placements[:1] }, // guard fencing-placement-residue-listed
			reason: ReasonPlacementResidueUnreported},
		{name: "listed-other-binding", edit: func(r *PlacementResidueAnswer) { pdEntry(r).BindingId = bytes.Repeat([]byte{3}, 16) },
			reason: ReasonPlacementResidueUnreported},
		{name: "other-provider", edit: func(r *PlacementResidueAnswer) { pdEntry(r).ProviderUid = "other-prov" }, // guard fencing-placement-residue-provider
			reason: ReasonProviderMismatch, final: true},
		{name: "no-provider", edit: func(r *PlacementResidueAnswer) { pdEntry(r).ProviderUid = "" },
			reason: ReasonProviderMismatch, final: true},
		{name: "other-owner-name", edit: func(r *PlacementResidueAnswer) { pdEntry(r).OwnerName = pdOtherTenant }, // guard fencing-placement-residue-owner
			reason: ReasonPlacementOwnerMismatch, final: true},
		{name: "other-owner-namespace", edit: func(r *PlacementResidueAnswer) { pdEntry(r).OwnerNamespace = "tenant-b" },
			reason: ReasonPlacementOwnerMismatch, final: true},
		{name: "no-owner", edit: func(r *PlacementResidueAnswer) { pdEntry(r).OwnerNamespace, pdEntry(r).OwnerName = "", "" }},
		{name: "running-refuse", edit: func(r *PlacementResidueAnswer) { pdEntry(r).VmmRunning = true }, // guard fencing-placement-when-running
			reason: ReasonPlacementVMRunning},
		{name: "running-stop", stop: true, edit: func(r *PlacementResidueAnswer) { pdEntry(r).VmmRunning = true }},
		{name: "busy", edit: func(r *PlacementResidueAnswer) { pdEntry(r).BusyOpId = bytes.Repeat([]byte{9}, 16) }, // guard fencing-placement-not-busy
			reason: ReasonPlacementBusy},
		{name: "busy-with-stop", stop: true, edit: func(r *PlacementResidueAnswer) { pdEntry(r).BusyOpId = bytes.Repeat([]byte{9}, 16) },
			reason: ReasonPlacementBusy},
		{name: "creating-in-report", edit: func(r *PlacementResidueAnswer) {
			pdEntry(r).Presence = providerv1.VMPresence_VM_PRESENCE_CREATING
		}, reason: ReasonPlacementBusy},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tg := pdTarget(tc.stop)
			a := pdAnswer(tg, now)
			res := pdResidue(tg, now)
			if tc.edit != nil {
				tc.edit(&res)
			}
			v, entry := judgePlacementResidue(res, a, tg, readAt, now, nil, nil)
			assert.Equal(t, tc.reason, v.reason, v.msg)
			assert.Equal(t, tc.final, v.final, v.msg)
			assert.NotContains(t, v.msg, pdOtherTenant, "another tenant's VirtualMachine is never named")
			assert.NotContains(t, v.msg, "tenant-b")
			if tc.reason == "" {
				require.NotNil(t, entry)
				assert.Equal(t, tg.vm.UID, entry.GetVmUid())
			}
		})
	}
}

// A placement the host's answer signs CREATING is held by its Create: it
// waits (PlacementBusy), never PlacementDeletePending, even with Stop.
func TestPlacementDelete_JudgeCreatingAnswerBusy(t *testing.T) {
	now := time.Now()
	tg := pdTarget(true)
	a := pdAnswer(tg, now)
	a.Presence = providerv1.VMPresence_VM_PRESENCE_CREATING
	require.Empty(t, judgePlacementAnswer(a, tg, now.Add(-time.Second), now).reason, "CREATING is a placement the host holds")
	v, _ := judgePlacementResidue(pdResidue(tg, now), a, tg, now.Add(-time.Second), now, nil, nil)
	assert.Equal(t, ReasonPlacementBusy, v.reason, v.msg)
	assert.False(t, v.final)
	assert.Contains(t, v.msg, "operation_release")
}

// A placement_delete names one host, a 32-hex-character binding, the VM's
// namespace, name and uid, and whenRunning Refuse, Stop or nothing (Refuse).
func TestPlacementDelete_TargetOf(t *testing.T) {
	good := func() *infrav1alpha1.FencingRecoveryRequest {
		return &infrav1alpha1.FencingRecoveryRequest{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-a"},
			Spec: infrav1alpha1.FencingRecoveryRequestSpec{Action: infrav1alpha1.ActionPlacementDelete, Hosts: []string{"h1"},
				ProviderRef: infrav1alpha1.RecoveryProviderRef{Name: "ch"}, ProviderUID: "prov-uid",
				Parameters: &infrav1alpha1.RecoveryParameters{PlacementDelete: &infrav1alpha1.PlacementDeleteParameters{
					VM:        infrav1alpha1.RecoveryVMRef{Namespace: "tenant-a", Name: "web-1", UID: "7d1e"},
					BindingID: "cdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcd"}}}}
	}
	tg, why := placementTargetOf(good())
	require.Empty(t, why)
	assert.False(t, tg.stop, "whenRunning defaults to Refuse")
	assert.Equal(t, pdBinding, tg.bindingID)
	for name, edit := range map[string]func(*infrav1alpha1.FencingRecoveryRequest){
		"no-params": func(r *infrav1alpha1.FencingRecoveryRequest) { r.Spec.Parameters = nil },
		"two-hosts": func(r *infrav1alpha1.FencingRecoveryRequest) { r.Spec.Hosts = []string{"h1", "h2"} },
		"short":     func(r *infrav1alpha1.FencingRecoveryRequest) { r.Spec.Parameters.PlacementDelete.BindingID = "cd" },
		"upper": func(r *infrav1alpha1.FencingRecoveryRequest) {
			r.Spec.Parameters.PlacementDelete.BindingID = "CDCDCDCDCDCDCDCDCDCDCDCDCDCDCDCD"
		},
		"no-uid":       func(r *infrav1alpha1.FencingRecoveryRequest) { r.Spec.Parameters.PlacementDelete.VM.UID = "" },
		"when-running": func(r *infrav1alpha1.FencingRecoveryRequest) { r.Spec.Parameters.PlacementDelete.WhenRunning = "Kill" },
	} {
		r := good()
		edit(r)
		_, why := placementTargetOf(r)
		assert.NotEmpty(t, why, name)
	}
	r := good()
	r.Spec.Parameters.PlacementDelete.WhenRunning = infrav1alpha1.PlacementWhenRunningStop
	tg, why = placementTargetOf(r)
	require.Empty(t, why)
	assert.True(t, tg.stop)
}

// The regulated profile needs two approvers for a placement_delete (it
// removes a VM's disks and may stop the VM); the standard profile one.
func TestPlacementDelete_RequiredApprovers(t *testing.T) {
	assert.Equal(t, 2, RequiredApprovers(RecoveryProfileRegulated, infrav1alpha1.ActionPlacementDelete))
	assert.Equal(t, 1, RequiredApprovers(RecoveryProfileStandard, infrav1alpha1.ActionPlacementDelete))
}

// The spec digest the approvers approve covers every placement_delete
// parameter: whenRunning: Stop is part of what was approved.
func TestPlacementDelete_SpecDigestCoversParameters(t *testing.T) {
	spec := infrav1alpha1.FencingRecoveryRequestSpec{Action: infrav1alpha1.ActionPlacementDelete, Hosts: []string{"h1"},
		ProviderRef: infrav1alpha1.RecoveryProviderRef{Name: "ch"}, ProviderUID: "prov-uid", Reason: "r",
		Parameters: &infrav1alpha1.RecoveryParameters{PlacementDelete: &infrav1alpha1.PlacementDeleteParameters{
			VM:        infrav1alpha1.RecoveryVMRef{Namespace: "tenant-a", Name: "web-1", UID: "7d1e"},
			BindingID: "cdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcd", WhenRunning: infrav1alpha1.PlacementWhenRunningRefuse}}}
	base, err := SpecDigest(spec)
	require.NoError(t, err)
	seen := map[string]string{base: "base"}
	for name, edit := range map[string]func(*infrav1alpha1.PlacementDeleteParameters){
		"stop": func(p *infrav1alpha1.PlacementDeleteParameters) {
			p.WhenRunning = infrav1alpha1.PlacementWhenRunningStop
		},
		"binding":   func(p *infrav1alpha1.PlacementDeleteParameters) { p.BindingID = "abababababababababababababababab" },
		"uid":       func(p *infrav1alpha1.PlacementDeleteParameters) { p.VM.UID = "8e2f" },
		"namespace": func(p *infrav1alpha1.PlacementDeleteParameters) { p.VM.Namespace = "tenant-b" },
		"name":      func(p *infrav1alpha1.PlacementDeleteParameters) { p.VM.Name = "web-2" },
	} {
		s := *spec.DeepCopy()
		edit(s.Parameters.PlacementDelete)
		d, err := SpecDigest(s)
		require.NoError(t, err)
		_, dup := seen[d]
		assert.False(t, dup, "%s changes the digest", name)
		seen[d] = name
	}
}
