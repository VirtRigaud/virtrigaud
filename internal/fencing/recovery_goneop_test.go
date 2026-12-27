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
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	krecord "k8s.io/client-go/tools/record"

	infrav1alpha1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1alpha1"
	infrav1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/operation"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// Operation actions (operation_reinspect, operation_release) on a gone
// VirtualMachine, against the agent's real operation store in fencing mode:
// the placement's Create (a launch) is held OUTCOME_UNKNOWN, the
// VirtualMachine is gone, and the operation is named only from the host's
// signed answers (its residue report and its answer about the operation).

// goneOpFixture is a placement delete fixture whose gone VM's placement is
// held by a Create OUTCOME_UNKNOWN on h1, with the host action executor able
// to name a gone VM's operation.
type goneOpFixture struct {
	*pdExecFixture
	// taken are the grants the driver took; loseAnswer reports the next
	// answer as lost, after the host applied the grant.
	taken      []HostActionAttempt
	loseAnswer bool
}

// verifyRelease is what the host's verifier concludes from the record a
// carries: the operation's VirtualMachine is gone. A record must name the
// grant's request, operation and the signed answers it was read from.
func (g *goneOpFixture) verifyRelease(a HostActionAttempt) bool {
	g.t.Helper()
	if a.Record == nil {
		return false
	}
	sb, _, err := operation.CeremonyRecordOf(a.Record)
	require.NoError(g.t, err)
	m := &providerv1.EALRecord{}
	require.NoError(g.t, proto.Unmarshal(sb.GetBody(), m))
	require.Equal(g.t, a.RequestUID, m.GetRequestUid())
	require.Equal(g.t, a.Action, m.GetHostAction().GetAction())
	o := m.GetHostAction().GetOperation()
	require.Equal(g.t, a.Operation.OpID, o.GetOpId())
	require.Equal(g.t, a.Operation.VMUID, o.GetVmUid())
	require.Len(g.t, o.GetResidueAnswerDigest(), 32)
	require.Len(g.t, o.GetOperationAnswerDigest(), 32)
	return a.Action == HostActionOperationRelease
}

// newGoneOpFixture builds the fixture.
func newGoneOpFixture(t *testing.T, held bool) *goneOpFixture {
	t.Helper()
	end := createCompletes
	if held {
		end = createHeldUnknown
	}
	return newGoneOpFixtureEnd(t, end)
}

// newGoneOpFixtureEnd is newGoneOpFixture with the placement's Create
// ending as end says.
func newGoneOpFixtureEnd(t *testing.T, end createEnd) *goneOpFixture {
	t.Helper()
	f := &pdExecFixture{claimFixture: newClaimFixture(t), vmName: "gone-vm"}
	b, err := hex.DecodeString(f.binding)
	require.NoError(t, err)
	f.host = newStoreHostWith(t, string(f.provider.UID), "h1", string(f.owner), f.ns, f.vmName, b, func() time.Time { return f.now }, end)
	f.px = &PlacementDeleteEvaluator{Authority: f.auth, Reader: f.cl, Prover: f.host, Now: func() time.Time { return f.now }}
	f.events = krecord.NewFakeRecorder(100)
	f.r.Recorder = f.events
	g := &goneOpFixture{pdExecFixture: f}
	g.goneRestart()
	return g
}

// goneRestart replaces every executor (a manager restart).
func (g *goneOpFixture) goneRestart() {
	g.pdRestart()
	g.x.GoneVM = &GoneVMOperations{Reader: g.cl, Prover: g.host, Now: func() time.Time { return g.now }}
}

// fileOp files an approved operation action of the gone VM's placement on
// h1 naming op (hex; "" for the operation that holds the placement).
func (g *goneOpFixture) fileOp(name string, action infrav1alpha1.FencingRecoveryAction, op string,
	edit func(*infrav1alpha1.OperationParameters)) *infrav1alpha1.FencingRecoveryRequest {
	g.t.Helper()
	return g.fileApproved(name, action, []string{"h1"}, func(r *infrav1alpha1.FencingRecoveryRequest) {
		o := &infrav1alpha1.OperationParameters{VM: infrav1alpha1.RecoveryVMRef{Namespace: g.ns, Name: g.vmName, UID: string(g.owner)},
			OpID: op, BindingID: g.binding}
		if edit != nil {
			edit(o)
		}
		r.Spec.Parameters = &infrav1alpha1.RecoveryParameters{Operation: o}
	})
}

// view is the host's current answer as the attestation driver hands it to
// the executor.
func (g *goneOpFixture) view() HostActionView {
	return HostActionView{EnrolmentID: bytes.Clone(g.host.enrol), StoreID: g.host.storeID()}
}

// deliverOp is the attestation driver's step for h1: the executor sees the
// host's answer, and the operation grant it takes, if any, is applied by the
// host's store and its outcome reported back (applied when the store
// records the operation in the action's state; final unless the store kept
// the hold on undecided evidence). It reports whether a grant was taken and
// the store's result.
func (g *goneOpFixture) deliverOp() (bool, opstore.OperationAdminResult) {
	g.t.Helper()
	ctx := context.Background()
	uid := string(g.provider.UID)
	v := g.view()
	g.x.Observe(ctx, uid, "h1", v)
	a, ok := g.x.Take(ctx, uid, "h1", v)
	if !ok {
		return false, opstore.OperationAdminResult{}
	}
	require.NotNil(g.t, a.Operation)
	o := a.Operation
	g.taken = append(g.taken, a)
	gone := g.verifyRelease(a)
	res, err := g.host.s.OperationAdmin(ctx, opstore.OperationAdminRequest{Admin: opstore.AdminRequest{EnrolmentID: bytes.Clone(a.EnrolmentID),
		Epoch: g.host.epoch, Generation: 1, Action: a.Action, RequestUID: a.RequestUID, StoreID: bytes.Clone(a.StoreID)},
		OpID: bytes.Clone(o.OpID), BindingID: bytes.Clone(o.BindingID), VMUID: o.VMUID, Kind: o.Kind, Attempt: o.Attempt,
		VMGone: gone})
	if err != nil {
		reason := opstore.FencingReason(err)
		if reason == "" {
			reason = err.Error()
		}
		g.x.Delivered(uid, "h1", a, false, true, reason)
		return true, res
	}
	if g.loseAnswer {
		g.loseAnswer = false
		g.x.Delivered(uid, "h1", a, false, false, "no signed answer")
		return true, res
	}
	want := opstore.StateCompleted
	if a.Action == HostActionOperationRelease {
		want = opstore.StateFailedDirty
	}
	switch {
	case (res.Outcome == opstore.OperationAdminApplied || res.Outcome == opstore.OperationAdminAlreadyApplied) && res.State == want:
		g.x.Delivered(uid, "h1", a, true, false, "the host recorded the operation "+string(res.State))
	case res.Outcome == opstore.OperationAdminNotApplicable && res.State == opstore.StateOutcomeUnknown:
		g.x.Delivered(uid, "h1", a, false, res.Reason != opstore.ReasonEvidenceUndecided, "the host kept the hold ("+res.Reason+")")
	default:
		g.x.Delivered(uid, "h1", a, false, true, "the host answered "+string(res.State))
	}
	return true, res
}

// opState is what the store records for op.
func (g *goneOpFixture) opState(op []byte) (opstore.OpState, string) {
	g.t.Helper()
	v, err := g.host.s.AnswerOp(context.Background(), opstore.OpRef{EnrolmentID: g.host.enrol, OpID: op}, 0)
	require.NoError(g.t, err)
	require.True(g.t, v.Found)
	return v.Op.State, v.Op.Reason
}

// requireWaiting requires req Approved (not consumed, nothing recorded or
// sent) with msg in its Execution condition.
func (g *goneOpFixture) requireWaiting(req *infrav1alpha1.FencingRecoveryRequest, msg string) {
	g.t.Helper()
	c := execCond(g.t, req)
	require.Equal(g.t, infrav1alpha1.PhaseApproved, req.Status.Phase, "%s: %s", c.Reason, c.Message)
	assert.Equal(g.t, ReasonPreconditionFailed, c.Reason)
	assert.Contains(g.t, c.Message, msg)
	assert.False(g.t, g.consumed(req))
	_, recorded := g.pdRecord(req)
	assert.False(g.t, recorded)
}

// requireIssued requires d to be the digest of an answer the host gave
// about what.
func (g *goneOpFixture) requireIssued(d []byte, what string) {
	g.t.Helper()
	require.Len(g.t, d, 32)
	g.host.mu.Lock()
	got := g.host.issued[hex.EncodeToString(d)]
	g.host.mu.Unlock()
	assert.Equal(g.t, what, got, "the digest of a signed answer the host gave about %s", what)
}

// requireReleasedIn requires req's placement_delete record, read from the
// log, and its finished record to name op as the released busy operation,
// with the digest of the host's answer that showed it released.
func (g *goneOpFixture) requireReleasedIn(req *infrav1alpha1.FencingRecoveryRequest, op []byte) {
	g.t.Helper()
	rec, ok := g.pdRecord(req)
	require.True(g.t, ok)
	pd := rec.HostAction.PlacementDelete
	require.NotNil(g.t, pd)
	assert.Equal(g.t, op, pd.ReleasedOpID)
	g.requireIssued(pd.ReleasedAnswerDigest, "op")
	fin := g.finishedRecord(req)
	require.NotNil(g.t, fin)
	require.NotNil(g.t, fin.PlacementDelete)
	assert.Equal(g.t, op, fin.PlacementDelete.ReleasedOpID)
	assert.Equal(g.t, pd.ReleasedAnswerDigest, fin.PlacementDelete.ReleasedAnswerDigest)
}

// requireRejected requires req Rejected (not consumed) with msg.
func (g *goneOpFixture) requireRejected(req *infrav1alpha1.FencingRecoveryRequest, msg string) {
	g.t.Helper()
	c := execCond(g.t, req)
	require.Equal(g.t, infrav1alpha1.PhaseRejected, req.Status.Phase, "%s: %s", c.Reason, c.Message)
	assert.Contains(g.t, c.Message, msg)
	assert.False(g.t, g.consumed(req))
}

// The whole flow of a launch held OUTCOME_UNKNOWN whose VirtualMachine was
// force-deleted: placement_delete waits PlacementBusy; an operation_release
// in the gone-VM form, naming no op_id, is consumed with the Create's
// identity read from the host's signed answers (op_id, kind, attempt,
// binding, VM uid, and the enrolment and store that signed them), written
// in the host's record before anything is sent and kept across a restart;
// the host releases it; the placement then no longer counts as busy only on
// the host's signed answer that the release ended the operation (guard
// fencing-placement-released-proof), placement_delete deletes it (DELETED),
// and claim_release releases its Orphaned claims.
func TestGoneVMOperation_ReleaseThenPlacementDelete(t *testing.T) {
	ctx := context.Background()
	g := newGoneOpFixture(t, true)
	claims, _ := g.claimsOf("h1", true)
	pd := g.run(g.filePD("pd", false))
	requirePD(t, pd, infrav1alpha1.PhaseApproved, ReasonPlacementBusy)
	assert.False(t, g.consumed(pd))

	rel := g.run(g.fileOp("rel", infrav1alpha1.ActionOperationRelease, "", nil))
	c := requirePD(t, rel, infrav1alpha1.PhaseExecuting, ReasonHostActionsPending)
	assert.True(t, g.consumed(rel))
	rec, ok := g.pdRecord(rel)
	require.True(t, ok, "the record is written from the host's answers before anything is sent: %s", c.Message)
	op := rec.HostAction.Operation
	require.NotNil(t, op)
	assert.Equal(t, g.host.createOp, op.OpID, "the operation that holds the placement")
	assert.Equal(t, providerv1.OperationKind_OPERATION_KIND_CREATE, op.Kind)
	assert.Equal(t, uint64(1), op.Attempt)
	assert.Equal(t, g.binding, hex.EncodeToString(op.BindingID))
	assert.Equal(t, string(g.owner), op.VMUID)
	assert.Equal(t, hex.EncodeToString(g.host.enrol), rec.EnrolmentID)
	assert.Equal(t, hex.EncodeToString(g.host.storeID()), rec.HostAction.StoreID)
	g.requireIssued(op.ResidueAnswerDigest, "residue")
	g.requireIssued(op.OperationAnswerDigest, "op")
	assert.True(t, op.ResidueVerifiedAt.Equal(g.now))
	assert.True(t, op.OperationVerifiedAt.Equal(g.now))

	// A restart: the record, never a status, names the operation.
	g.goneRestart()
	rel = g.reconcile(rel)
	requirePD(t, rel, infrav1alpha1.PhaseExecuting, ReasonHostActionsPending)
	taken, res := g.deliverOp()
	require.True(t, taken)
	require.Equal(t, opstore.OperationAdminApplied, res.Outcome, "%s %s", res.State, res.Reason)
	rel = g.reconcile(rel)
	requirePD(t, rel, infrav1alpha1.PhaseCompleted, ReasonCompleted)
	require.Len(t, rel.Status.Hosts, 1)
	assert.Contains(t, rel.Status.Hosts[0].Reason, hex.EncodeToString(g.host.createOp), "the status names the pinned op_id")
	st, why := g.opState(g.host.createOp)
	assert.Equal(t, opstore.StateFailedDirty, st)
	assert.Equal(t, OperationReasonReleased, why)

	// Without the host's signed answer that the operation ended dirty, the
	// busy operation still holds the placement.
	g.host.set(func() {
		g.host.editOp = func(a *PlacementOperationAnswer) {
			if bytes.Equal(a.OpID, g.host.createOp) {
				a.State, a.OutcomeReason = providerv1.OperationRecordState_OPERATION_RECORD_STATE_OUTCOME_UNKNOWN, "witness_no_effect"
			}
		}
	})
	pd = g.reconcile(pd)
	requirePD(t, pd, infrav1alpha1.PhaseApproved, ReasonPlacementBusy)
	g.host.set(func() { g.host.editOp = nil })

	g.host.set(func() { g.host.exec.probe = nil })
	pd = g.run(pd)
	requirePD(t, pd, infrav1alpha1.PhaseExecuting, ReasonHostActionsPending)
	require.Len(t, g.host.admitted, 1, "the host admits the Delete after the release")
	g.host.runAll()
	pd = g.reconcile(pd)
	requirePD(t, pd, infrav1alpha1.PhaseCompleted, ReasonPlacementDeleted)
	g.requireReleasedIn(pd, g.host.createOp)
	v, err := g.host.s.AnswerVM(ctx, string(g.owner), rec.HostAction.Operation.BindingID, 0)
	require.NoError(t, err)
	assert.Equal(t, opstore.VMDeletedPresence, v.Presence)

	cr := g.run(g.file("cr", "h1", claims))
	requirePhase(t, cr.Status, infrav1alpha1.PhaseCompleted, ReasonApproved)
	for _, cl := range claims {
		assert.True(t, g.claimGone(cl), "claim %s is released", cl.Name)
	}
}

// A Create that ended FAILED_DIRTY on its own (its VMM gone after a host
// power loss, say), not released: nothing of it runs any more, and neither
// operation_release nor operation_reinspect applies to it (the host holds it
// terminal, not OUTCOME_UNKNOWN). The placement_delete of its gone
// VirtualMachine is not held PlacementBusy for ever: on the host's signed
// answer that the busy operation is FAILED_DIRTY, the host admits the
// placement's Delete, which removes it (DELETED), and the record names the
// settled operation (guard fencing-placement-settles-dirty on the manager,
// admin-delete-settles-dirty on the host).
func TestGoneVMOperation_DirtyCreateThenPlacementDelete(t *testing.T) {
	ctx := context.Background()
	g := newGoneOpFixtureEnd(t, createFailsDirty)
	st, why := g.opState(g.host.createOp)
	require.Equal(t, opstore.StateFailedDirty, st)
	require.Equal(t, opstore.ReasonEffectError, why)

	pd := g.run(g.filePD("pd", false))
	requirePD(t, pd, infrav1alpha1.PhaseExecuting, ReasonHostActionsPending)
	require.Len(t, g.host.admitted, 1, "the host admits the Delete of the placement")
	g.host.runAll()
	pd = g.reconcile(pd)
	requirePD(t, pd, infrav1alpha1.PhaseCompleted, ReasonPlacementDeleted)
	g.requireReleasedIn(pd, g.host.createOp)
	v, err := g.host.s.AnswerVM(ctx, string(g.owner), g.host.binding, 0)
	require.NoError(t, err)
	assert.Equal(t, opstore.VMDeletedPresence, v.Presence)
}

// A reinspection in the gone-VM form naming the op_id: the host proves
// nothing (the step's effect is absent), keeps the hold, and the request
// ends as an operation action on an existing VM does (Failed, the host's
// reason named); the placement stays busy.
func TestGoneVMOperation_ReinspectProvesNothing(t *testing.T) {
	g := newGoneOpFixture(t, true)
	g.host.set(func() { g.host.exec.probe = nil })
	req := g.run(g.fileOp("reinspect", infrav1alpha1.ActionOperationReinspect, hex.EncodeToString(g.host.createOp), nil))
	requirePD(t, req, infrav1alpha1.PhaseExecuting, ReasonHostActionsPending)
	taken, res := g.deliverOp()
	require.True(t, taken)
	require.Equal(t, opstore.OperationAdminNotApplicable, res.Outcome)
	req = g.reconcile(req)
	requirePD(t, req, infrav1alpha1.PhaseFailed, ReasonHostActionFailed)
	assert.Equal(t, infrav1alpha1.HostStepFailed, hostStep(req, "h1"))
	st, _ := g.opState(g.host.createOp)
	assert.Equal(t, opstore.StateOutcomeUnknown, st, "the hold is kept")
	pd := g.run(g.filePD("pd", false))
	requirePD(t, pd, infrav1alpha1.PhaseApproved, ReasonPlacementBusy)
}

// The record of a gone VM's operation is written only from the host's
// signed answers at an evaluation: an answer the driver hands over before
// then neither fails the host nor names the operation (guard
// fencing-gone-op-record-from-answers).
func TestGoneVMOperation_RecordOnlyFromAnswers(t *testing.T) {
	g := newGoneOpFixture(t, true)
	// The answer asked for the record does not verify (the first two are
	// the evaluations before the consumption).
	g.host.set(func() {
		g.host.editOp = func(a *PlacementOperationAnswer) {
			if g.host.heldAsked == 3 {
				a.Verified = false
			}
		}
	})
	req := g.run(g.fileOp("rel", infrav1alpha1.ActionOperationRelease, "", nil))
	c := requirePD(t, req, infrav1alpha1.PhaseExecuting, ReasonHostActionsPending)
	assert.Equal(t, infrav1alpha1.HostStepPending, hostStep(req, "h1"), c.Message)
	_, recorded := g.pdRecord(req)
	require.False(t, recorded)
	taken, _ := g.deliverOp()
	assert.False(t, taken, "nothing is sent before the record")
	req = g.reconcile(req)
	require.Equal(t, infrav1alpha1.PhaseExecuting, req.Status.Phase)
	assert.Equal(t, infrav1alpha1.HostStepPending, hostStep(req, "h1"))
	_, recorded = g.pdRecord(req)
	require.True(t, recorded, "the next evaluation names it")
	taken, res := g.deliverOp()
	require.True(t, taken)
	assert.Equal(t, opstore.OperationAdminApplied, res.Outcome)
}

// Refusals before the request is consumed: each sends nothing, records
// nothing, and the request waits (an answer that is not usable now) or is
// rejected (the request can never pass). Each case is killed by its guard.
func TestGoneVMOperation_Refusals(t *testing.T) {
	other := bytes.Repeat([]byte{0x0e}, 16)
	waits := map[string]struct {
		op  func(g *goneOpFixture, a *PlacementOperationAnswer)
		res func(g *goneOpFixture, a *PlacementResidueAnswer)
		msg string
	}{
		// guard fencing-gone-op-verified
		"unverified": {op: func(_ *goneOpFixture, a *PlacementOperationAnswer) { a.Verified = false }, msg: "no verified"},
		// guard fencing-gone-op-fresh
		"stale": {op: func(g *goneOpFixture, a *PlacementOperationAnswer) { a.VerifiedAt = g.now.Add(-time.Hour) }, msg: "not fresh"},
		"before-read": {op: func(g *goneOpFixture, a *PlacementOperationAnswer) { a.VerifiedAt = g.now.Add(-time.Second) },
			msg: "not fresh"},
		// guard fencing-gone-op-host
		"other-host": {op: func(_ *goneOpFixture, a *PlacementOperationAnswer) { a.HostID = "h2" }, msg: "not from the request's host"},
		// guard fencing-gone-op-same-enrolment
		"other-enrolment": {op: func(_ *goneOpFixture, a *PlacementOperationAnswer) { a.EnrolmentID = other },
			msg: "different enrolments"},
		"op-of-other-enrolment": {op: func(_ *goneOpFixture, a *PlacementOperationAnswer) { a.OpEnrolmentID = other },
			msg: "not of its active enrolment"},
		// guard fencing-gone-op-same-store
		"other-store": {op: func(_ *goneOpFixture, a *PlacementOperationAnswer) { a.StoreID = other }, msg: "different operation stores"},
		// guard fencing-gone-op-residue-measured
		"not-measured": {res: func(_ *goneOpFixture, a *PlacementResidueAnswer) {
			a.Report.State = providerv1.ResidueReportState_RESIDUE_REPORT_STATE_NOT_MEASURED
		}, msg: "no recent measured snapshot"},
	}
	for name, tc := range waits {
		t.Run(name, func(t *testing.T) {
			g := newGoneOpFixture(t, true)
			g.host.set(func() {
				if tc.op != nil {
					g.host.editOp = func(a *PlacementOperationAnswer) { tc.op(g, a) }
				}
				if tc.res != nil {
					g.host.editRes = func(a *PlacementResidueAnswer) { tc.res(g, a) }
				}
			})
			req := g.run(g.fileOp("rel", infrav1alpha1.ActionOperationRelease, "", nil))
			g.requireWaiting(req, tc.msg)
		})
	}
	rejects := map[string]struct {
		op     func(g *goneOpFixture, a *PlacementOperationAnswer)
		res    func(g *goneOpFixture, a *PlacementResidueAnswer)
		opID   func(g *goneOpFixture) string
		msg    string
		hidden string
	}{
		// guard fencing-gone-op-identity
		"other-vm": {op: func(_ *goneOpFixture, a *PlacementOperationAnswer) { a.VMUID = "another-vm" }, msg: "another VM or binding"},
		"other-binding": {op: func(_ *goneOpFixture, a *PlacementOperationAnswer) { a.BindingID = other },
			msg: "another VM or binding"},
		// guard fencing-gone-op-outcome-unknown
		"not-held": {op: func(_ *goneOpFixture, a *PlacementOperationAnswer) {
			a.State = providerv1.OperationRecordState_OPERATION_RECORD_STATE_COMPLETED
		}, msg: "COMPLETED, not held with its outcome unknown"},
		// guard fencing-gone-op-busy
		"named-op-not-busy": {opID: func(*goneOpFixture) string { return hex.EncodeToString(other) }, msg: "does not hold the placement"},
		// guard fencing-gone-op-provider
		"other-provider": {res: func(_ *goneOpFixture, a *PlacementResidueAnswer) { a.Report.Placements[0].ProviderUid = "other" },
			msg: "another Provider"},
		// guard fencing-gone-op-owner: the recorded owner is never named.
		"other-owner": {res: func(_ *goneOpFixture, a *PlacementResidueAnswer) { a.Report.Placements[0].OwnerName = "tenant-b-vm" },
			msg: "another VirtualMachine", hidden: "tenant-b-vm"},
	}
	for name, tc := range rejects {
		t.Run(name, func(t *testing.T) {
			g := newGoneOpFixture(t, true)
			g.host.set(func() {
				if tc.op != nil {
					g.host.editOp = func(a *PlacementOperationAnswer) { tc.op(g, a) }
				}
				if tc.res != nil {
					g.host.editRes = func(a *PlacementResidueAnswer) { tc.res(g, a) }
				}
			})
			op := ""
			if tc.opID != nil {
				op = tc.opID(g)
			}
			req := g.run(g.fileOp("rel", infrav1alpha1.ActionOperationRelease, op, nil))
			g.requireWaiting(req, "judged again on a newer one")
			g.now = g.now.Add(newerSnapshot)
			req = g.reconcile(req)
			g.requireRejected(req, tc.msg)
			if tc.hidden != "" {
				for _, c := range req.Status.Conditions {
					assert.NotContains(t, c.Message, tc.hidden)
				}
				for _, h := range req.Status.Hosts {
					assert.NotContains(t, h.Reason, tc.hidden)
				}
			}
		})
	}
}

// newerSnapshot is how long after a request's first evaluation the fixture's
// host reports a snapshot (5 seconds old) that was read after it.
const newerSnapshot = PlacementResidueSnapshotTakeMax + 6*time.Second

// The race of a request filed right after its operation began: the host's
// residue snapshot is older than the operation, and shows the one before it,
// or none, or the placement as it was recorded before. Nothing is consumed or
// sent, and the request passes once a newer snapshot shows the operation, also
// after a restart; when the newer one says the same, it is Rejected (guard
// fencing-gone-op-snapshot-after-gone).
func TestGoneVMOperation_SnapshotOlderThanTheOperation(t *testing.T) {
	before := bytes.Repeat([]byte{0x0e}, 16)
	stale := map[string]func(p *providerv1.ResiduePlacement){
		"the operation before": func(p *providerv1.ResiduePlacement) { p.BusyOpId = before },
		"no operation":         func(p *providerv1.ResiduePlacement) { p.BusyOpId = nil },
		"no Provider":          func(p *providerv1.ResiduePlacement) { p.ProviderUid = "" },
		"another owner":        func(p *providerv1.ResiduePlacement) { p.OwnerName = "other" },
	}
	for name, edit := range stale {
		for _, named := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/named=%v", name, named), func(t *testing.T) {
				g := newGoneOpFixture(t, true)
				show := func(age time.Duration, edit func(*providerv1.ResiduePlacement)) {
					g.host.set(func() {
						g.host.editRes = func(a *PlacementResidueAnswer) {
							a.Report.SnapshotAgeSeconds = uint32(age / time.Second)
							if edit != nil {
								edit(a.Report.Placements[0])
							}
						}
					})
				}
				waits := func(req *infrav1alpha1.FencingRecoveryRequest) *infrav1alpha1.FencingRecoveryRequest {
					t.Helper()
					req = g.reconcile(req)
					g.requireWaiting(req, "judged again on a newer one")
					taken, _ := g.deliverOp()
					require.False(t, taken)
					return req
				}
				op := ""
				if named {
					op = hex.EncodeToString(g.host.createOp)
				}
				show(time.Minute, edit)
				req := waits(g.run(g.fileOp("rel", infrav1alpha1.ActionOperationRelease, op, nil)))

				// Dated after the first reading, but maybe read before it.
				g.now = g.now.Add(time.Minute)
				show(time.Minute-PlacementResidueSnapshotTakeMax, edit)
				req = waits(req)

				g.goneRestart()
				g.settle()
				req = waits(req)
				g.now = g.now.Add(newerSnapshot)
				show(5*time.Second, nil)
				req = g.run(req)
				requirePD(t, req, infrav1alpha1.PhaseExecuting, ReasonHostActionsPending)
				taken, res := g.deliverOp()
				require.True(t, taken)
				assert.Equal(t, opstore.OperationAdminApplied, res.Outcome)
			})
		}
	}
	t.Run("the newer snapshot says the same", func(t *testing.T) {
		g := newGoneOpFixture(t, true)
		req := g.run(g.fileOp("rel", infrav1alpha1.ActionOperationRelease, hex.EncodeToString(before), nil))
		g.requireWaiting(req, "judged again on a newer one")
		g.now = g.now.Add(newerSnapshot)
		req = g.reconcile(req)
		g.requireRejected(req, "does not hold the placement on the host")
		assert.NotContains(t, execCond(t, req).Message, "newer one")
	})
	// What the host answers now about an operation the request names is final
	// whatever the snapshot's age.
	t.Run("the named operation ended", func(t *testing.T) {
		g := newGoneOpFixture(t, true)
		g.host.set(func() {
			g.host.editOp = func(a *PlacementOperationAnswer) {
				a.State = providerv1.OperationRecordState_OPERATION_RECORD_STATE_COMPLETED
			}
		})
		g.requireRejected(g.run(g.fileOp("rel", infrav1alpha1.ActionOperationRelease, hex.EncodeToString(g.host.createOp), nil)), "COMPLETED")
	})
}

// The gone-VM form is refused while a VirtualMachine with the request's uid
// exists, wherever it lives (guard fencing-gone-op-vm-gone); one that is
// being deleted is waited for. The VM-present form is unchanged: it never
// reads the host's answers.
func TestGoneVMOperation_VMPresent(t *testing.T) {
	ctx := context.Background()
	g := newGoneOpFixture(t, true)
	vm := &infrav1beta1.VirtualMachine{ObjectMeta: metav1.ObjectMeta{Namespace: g.ns, Name: "live-vm"},
		Spec: infrav1beta1.VirtualMachineSpec{ProviderRef: infrav1beta1.ObjectRef{Name: g.provider.Name},
			ClassRef: infrav1beta1.ObjectRef{Name: "small"}, ImageRef: &infrav1beta1.ObjectRef{Name: "image"}}}
	require.NoError(t, g.cl.Create(ctx, vm))
	req := g.run(g.fileOp("present", infrav1alpha1.ActionOperationRelease, hex.EncodeToString(g.host.createOp),
		func(o *infrav1alpha1.OperationParameters) {
			o.VM = infrav1alpha1.RecoveryVMRef{Namespace: g.ns, Name: "live-vm", UID: string(vm.UID)}
		}))
	g.requireRejected(req, "exists")

	// The request names the right uid under another name: the cluster-wide
	// read finds it, and nothing tells where it lives.
	req = g.run(g.fileOp("renamed", infrav1alpha1.ActionOperationRelease, "", func(o *infrav1alpha1.OperationParameters) {
		o.VM = infrav1alpha1.RecoveryVMRef{Namespace: g.ns, Name: "elsewhere", UID: string(vm.UID)}
	}))
	g.requireRejected(req, "exists")
	assert.NotContains(t, execCond(t, req).Message, "live-vm")

	vm.Finalizers = []string{"example.invalid/hold"}
	require.NoError(t, g.cl.Update(ctx, vm))
	require.NoError(t, g.cl.Delete(ctx, vm))
	req = g.run(g.fileOp("deleting", infrav1alpha1.ActionOperationRelease, "", func(o *infrav1alpha1.OperationParameters) {
		o.VM = infrav1alpha1.RecoveryVMRef{Namespace: g.ns, Name: "live-vm", UID: string(vm.UID)}
	}))
	g.requireWaiting(req, "being deleted")
	cur := &infrav1beta1.VirtualMachine{}
	require.NoError(t, g.cl.Get(ctx, types.NamespacedName{Namespace: g.ns, Name: "live-vm"}, cur))
	cur.Finalizers = nil
	require.NoError(t, g.cl.Update(ctx, cur))

	asked := g.host.heldAsked
	present := g.run(g.fileOp("present-form", infrav1alpha1.ActionOperationRelease, hex.EncodeToString(g.host.createOp),
		func(o *infrav1alpha1.OperationParameters) { o.BindingID = "" }))
	g.requireRejected(present, "does not exist")
	assert.Equal(t, asked, g.host.heldAsked, "the VM-present form reads no host answer")
}

// Without the gone-VM naming (a manager without per-host agent enrolment)
// the request waits; the regulated profile counts no approval for an
// operation_release in the gone-VM form either.
func TestGoneVMOperation_NoProverAndRegulated(t *testing.T) {
	g := newGoneOpFixture(t, true)
	g.x.GoneVM = nil
	req := g.run(g.fileOp("unjudged", infrav1alpha1.ActionOperationRelease, "", nil))
	g.requireWaiting(req, "cannot name the operation of a gone VirtualMachine")

	g.goneRestart()
	g.r.Profile = RecoveryProfileRegulated
	reg := g.run(g.fileOp("regulated", infrav1alpha1.ActionOperationRelease, "", nil))
	requirePhase(t, reg.Status, infrav1alpha1.PhasePending, ReasonAwaitingApprovals)
	assert.False(t, g.consumed(reg))
	assert.False(t, g.x.Pending(string(g.provider.UID), "h1"))
}

// A placement_delete's own Delete held OUTCOME_UNKNOWN (an admin-origin
// operation: host-assigned attempt, no request digest) is settled by an
// operation_release in the gone-VM form naming its op_id; a new
// placement_delete then deletes the placement.
func TestGoneVMOperation_PlacementDeleteHeld(t *testing.T) {
	ctx := context.Background()
	g := newGoneOpFixture(t, false)
	g.host.set(func() { g.host.exec.vmm = false })
	pd := g.run(g.filePD("pd", false))
	requirePD(t, pd, infrav1alpha1.PhaseExecuting, ReasonHostActionsPending)
	require.Len(t, g.host.admitted, 1)
	del := g.host.admitted[0]
	inDoubt := func(on bool) {
		g.host.exec.mu.Lock()
		defer g.host.exec.mu.Unlock()
		g.host.exec.failDelete, g.host.exec.probe = nil, nil
		if on {
			g.host.exec.failDelete, g.host.exec.probe = errors.New("connection reset"), errors.New("probe failed")
		}
	}
	inDoubt(true)
	v, _ := g.host.s.Execute(ctx, opstore.OpRef{EnrolmentID: g.host.enrol, OpID: del}, nil)
	require.Equal(t, opstore.StateOutcomeUnknown, v.State)
	pd = g.reconcile(pd)
	require.Equal(t, infrav1alpha1.PhaseFailed, pd.Status.Phase)
	assert.Contains(t, execCond(t, pd).Message, hex.EncodeToString(del))

	rel := g.run(g.fileOp("rel", infrav1alpha1.ActionOperationRelease, hex.EncodeToString(del), nil))
	requirePD(t, rel, infrav1alpha1.PhaseExecuting, ReasonHostActionsPending)
	rec, ok := g.pdRecord(rel)
	require.True(t, ok)
	assert.Equal(t, del, rec.HostAction.Operation.OpID)
	assert.Equal(t, providerv1.OperationKind_OPERATION_KIND_DELETE, rec.HostAction.Operation.Kind)
	taken, res := g.deliverOp()
	require.True(t, taken)
	require.Equal(t, opstore.OperationAdminApplied, res.Outcome, "%s %s", res.State, res.Reason)
	rel = g.reconcile(rel)
	requirePD(t, rel, infrav1alpha1.PhaseCompleted, ReasonCompleted)

	inDoubt(false)
	pd2 := g.run(g.filePD("pd2", false))
	requirePD(t, pd2, infrav1alpha1.PhaseExecuting, ReasonHostActionsPending)
	require.Len(t, g.host.admitted, 2, "the host admits a new Delete after the release")
	_, err := g.host.s.Execute(ctx, opstore.OpRef{EnrolmentID: g.host.enrol, OpID: g.host.admitted[1]}, nil)
	require.NoError(t, err)
	pd2 = g.reconcile(pd2)
	requirePD(t, pd2, infrav1alpha1.PhaseCompleted, ReasonPlacementDeleted)
	g.requireReleasedIn(pd2, del)
}

// The audit fields: a gone VM's operation record names all four of the
// signed answers it was read from (32-byte digests and their times) or none
// (guard fencing-gone-op-record-answers), and they survive the log's
// encoding; a placement delete record names a released operation only with
// its 16-byte op_id and the 32-byte digest of the answer that showed it
// (guard fencing-placement-record-released).
func TestGoneVMOperation_RecordAuditFields(t *testing.T) {
	digest := hex.EncodeToString(make([]byte, 32))
	at := time.Unix(1_800_000_000, 123)
	op := &HostActionOperation{OpID: haStore, BindingID: haEnrolment, VMUID: "vm-uid", Kind: providerv1.OperationKind_OPERATION_KIND_CREATE,
		Attempt: 1, ResidueAnswerDigest: bytes.Repeat([]byte{1}, 32), ResidueVerifiedAt: at,
		OperationAnswerDigest: bytes.Repeat([]byte{2}, 32), OperationVerifiedAt: at.Add(time.Second)}
	base := func(o *HostActionOperation) LogRecord {
		return LogRecord{Kind: LogRecordHostAction, InstallID: testInstallHex, ProviderUID: "p-uid", Position: LogPosition{Incarnation: 1,
			Seq: 5}, Generation: 1, TermNonce: testNonce, HostID: "h1", EnrolmentID: hex.EncodeToString(haEnrolment),
			HostAction: &HostActionRecord{Action: HostActionOperationRelease, RequestUID: "req-1", SpecDigest: digest,
				StoreID: hex.EncodeToString(haStore), Operation: o}}
	}
	prev := make([]byte, 32)
	rec := base(op)
	body, err := encodeRecord(rec, testInstallID, prev, at)
	require.NoError(t, err)
	m := &providerv1.EALRecord{}
	require.NoError(t, proto.Unmarshal(body, m))
	got, err := logRecordOf(m, testInstallHex)
	require.NoError(t, err)
	assert.True(t, got.HostAction.Equal(*rec.HostAction), "the audit fields round-trip")
	for name, edit := range map[string]func(*HostActionOperation){
		"no residue digest":   func(o *HostActionOperation) { o.ResidueAnswerDigest = nil },
		"no residue time":     func(o *HostActionOperation) { o.ResidueVerifiedAt = time.Time{} },
		"short answer digest": func(o *HostActionOperation) { o.OperationAnswerDigest = o.OperationAnswerDigest[:31] },
		"no answer time":      func(o *HostActionOperation) { o.OperationVerifiedAt = time.Time{} },
		"only a residue digest": func(o *HostActionOperation) {
			o.ResidueVerifiedAt, o.OperationAnswerDigest, o.OperationVerifiedAt = time.Time{}, nil, time.Time{}
		},
	} {
		o := *op
		edit(&o)
		assert.Error(t, checkHostAction(base(&o)), name)
	}

	pa, ra := bytes.Repeat([]byte{1}, 32), bytes.Repeat([]byte{2}, 32)
	enrol := bytes.Repeat([]byte{3}, 16)
	pd := func(released, releasedDigest []byte) LogRecord {
		d := &PlacementDeleteRecord{VMUID: "vm", BindingID: bytes.Repeat([]byte{4}, 16), OpID: bytes.Repeat([]byte{5}, 16),
			PlacementAnswerDigest: pa, ResidueAnswerDigest: ra, PlacementEnrolmentID: enrol, ResidueEnrolmentID: enrol,
			EvidenceDigest: PlacementEvidenceDigest(pa, ra), ReleasedOpID: released, ReleasedAnswerDigest: releasedDigest}
		return LogRecord{HostID: "h1", EnrolmentID: hex.EncodeToString(enrol), HostAction: &HostActionRecord{Action: HostActionPlacementDelete,
			RequestUID: "req", SpecDigest: digest, StoreID: hex.EncodeToString(bytes.Repeat([]byte{7}, 16)), PlacementDelete: d}}
	}
	require.NoError(t, checkHostAction(pd(nil, nil)))
	full := pd(bytes.Repeat([]byte{8}, 16), bytes.Repeat([]byte{9}, 32))
	require.NoError(t, checkHostAction(full))
	pm, err := hostActionMessage(*full.HostAction)
	require.NoError(t, err)
	back := hostActionRecordOf(pm, "req", make([]byte, 32))
	assert.True(t, back.Equal(*full.HostAction), "the released operation round-trips")
	assert.Error(t, checkHostAction(pd(bytes.Repeat([]byte{8}, 16), nil)), "a released op_id without its answer")
	assert.Error(t, checkHostAction(pd(nil, bytes.Repeat([]byte{9}, 32))), "an answer without its op_id")
	assert.Error(t, checkHostAction(pd(bytes.Repeat([]byte{8}, 15), bytes.Repeat([]byte{9}, 32))), "a short op_id")
}

// The CRD: opID is required unless bindingID is set; bindingID is 32
// lower-case hex characters.
func TestGoneVMOperation_CRDValidation(t *testing.T) {
	f := newHostActionFixture(t)
	cl, cs := as(t, f.cfg, alice)
	id := identityOf(t, cs)
	create := func(name string, o infrav1alpha1.OperationParameters) error {
		r := newRequest(f.ns, name, id, f.provider.Name, string(f.provider.UID))
		r.Spec.Action, r.Spec.Hosts = infrav1alpha1.ActionOperationRelease, []string{"h1"}
		r.Spec.Parameters = &infrav1alpha1.RecoveryParameters{Operation: &o}
		return cl.Create(context.Background(), r)
	}
	vm := infrav1alpha1.RecoveryVMRef{Namespace: f.ns, Name: "vm", UID: "uid-1"}
	assert.Error(t, create("no-op", infrav1alpha1.OperationParameters{VM: vm}))
	assert.Error(t, create("bad-binding", infrav1alpha1.OperationParameters{VM: vm, BindingID: "CD"}))
	require.NoError(t, create("gone", infrav1alpha1.OperationParameters{VM: vm, BindingID: opHeldBinding}))
	require.NoError(t, create("gone-op", infrav1alpha1.OperationParameters{VM: vm, BindingID: opHeldBinding, OpID: opHeldID}))
	require.NoError(t, create("present", infrav1alpha1.OperationParameters{VM: vm, OpID: opHeldID}))
}

// The answer checks alone (unit): every field of the host's answer must be
// the request's and the residue answer's.
func TestGoneVMOperation_AnswerChecks(t *testing.T) {
	now := time.Now()
	enrol, store, op, binding := bytes.Repeat([]byte{1}, 16), bytes.Repeat([]byte{2}, 16), bytes.Repeat([]byte{3}, 16),
		bytes.Repeat([]byte{4}, 16)
	tg := goneOpTarget{host: "h1", vm: infrav1alpha1.RecoveryVMRef{Namespace: "ns", Name: "vm", UID: "uid"}, binding: binding}
	res := PlacementResidueAnswer{EnrolmentID: enrol, StoreID: store}
	good := func() PlacementOperationAnswer {
		return PlacementOperationAnswer{Verified: true, HostID: "h1", EnrolmentID: enrol, OpEnrolmentID: enrol, StoreID: store,
			OpID: op, State: providerv1.OperationRecordState_OPERATION_RECORD_STATE_OUTCOME_UNKNOWN, VMUID: "uid", BindingID: binding,
			Kind: providerv1.OperationKind_OPERATION_KIND_POWER_ON, Attempt: 3, AnswerDigest: bytes.Repeat([]byte{5}, 32), VerifiedAt: now}
	}
	got, why, _ := judgeGoneOpAnswer(good(), res, tg, op, now.Add(-time.Second), now)
	require.Empty(t, why)
	assert.Equal(t, &HostActionOperation{OpID: op, BindingID: binding, VMUID: "uid", Kind: providerv1.OperationKind_OPERATION_KIND_POWER_ON,
		Attempt: 3}, got)
	for name, edit := range map[string]func(*PlacementOperationAnswer){
		"other-op":   func(a *PlacementOperationAnswer) { a.OpID = binding },
		"no-kind":    func(a *PlacementOperationAnswer) { a.Kind = providerv1.OperationKind_OPERATION_KIND_UNSPECIFIED },
		"bad-kind":   func(a *PlacementOperationAnswer) { a.Kind = 999 },
		"no-attempt": func(a *PlacementOperationAnswer) { a.Attempt = 0 },
	} {
		a := good()
		edit(&a)
		_, why, _ := judgeGoneOpAnswer(a, res, tg, op, now.Add(-time.Second), now)
		assert.NotEmpty(t, why, name)
	}
}
