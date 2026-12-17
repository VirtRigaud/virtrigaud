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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	infrav1alpha1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1alpha1"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// whenRunning: the host decides under the VM's lock. With Refuse, a VMM the
// host finds (the residue snapshot said it was not running) is refused
// vm_running: nothing changes on the host but its durable audit event, and
// the request ends Failed with the finished record (guard
// fencing-placement-exec-refusal-final). With Stop, the host's Delete plan
// stops the VM and the placement is deleted.
func TestPlacementDeleteExec_WhenRunning(t *testing.T) {
	t.Run("refuse", func(t *testing.T) {
		f := newPDExecFixture(t)
		req := f.run(f.filePD("pd", false))
		c := requirePD(t, req, infrav1alpha1.PhaseFailed, ReasonHostActionFailed)
		assert.Contains(t, c.Message, "vm_running")
		assert.Contains(t, c.Message, "whenRunning: Stop")
		completed, finished := f.finished(req)
		assert.True(t, finished)
		assert.False(t, completed)
		require.Len(t, f.host.admissions, 1)
		assert.Equal(t, opstore.AdminDeleteNotApplicable, f.host.admissions[0].Outcome)
		assert.Empty(t, f.host.admitted, "no Delete admitted")
		assert.True(t, f.host.audited(opstore.EventPlacementDeleteRefused), "the host keeps the refusal in its audit")
		v, err := f.host.s.AnswerVM(context.Background(), string(f.owner), f.host.binding, 0)
		require.NoError(t, err)
		assert.Equal(t, opstore.VMPresent, v.Presence, "the placement is untouched")
		assert.Contains(t, f.eventsSeen(), EventPlacementDeleteRefused)
		req = f.reconcile(req)
		requirePD(t, req, infrav1alpha1.PhaseFailed, ReasonHostActionFailed)
		assert.Equal(t, 1, f.host.delivered(), "a failed request is never acted on again")
	})
	t.Run("stop", func(t *testing.T) {
		f := newPDExecFixture(t)
		f.host.set(func() { f.host.residueRunning = true })
		req := f.run(f.filePD("pd", true))
		requirePD(t, req, infrav1alpha1.PhaseExecuting, ReasonHostActionsPending)
		rec, ok := f.pdRecord(req)
		require.True(t, ok)
		assert.True(t, rec.HostAction.PlacementDelete.AllowRunning, "the record carries whenRunning: Stop")
		require.Len(t, f.host.admitted, 1)
		f.host.runAll()
		req = f.reconcile(req)
		requirePD(t, req, infrav1alpha1.PhaseCompleted, ReasonPlacementDeleted)
		assert.False(t, f.host.exec.vmm, "the Delete plan stopped the VM")
	})
}

// Restarts and redelivery: a manager restart between the record and the
// grant delivers the record's op_id (never a second one); a restart while
// the host runs the Delete asks the host about the op_id and delivers again
// only after the pause, answered ALREADY_APPLIED; the host admits exactly
// one Delete for the request, and the request completes once.
func TestPlacementDeleteExec_RestartOneOpID(t *testing.T) {
	f := newPDExecFixture(t)
	f.host.set(func() { f.host.exec.vmm, f.host.notReady = false, true })
	req := f.run(f.filePD("pd", false))
	requirePD(t, req, infrav1alpha1.PhaseExecuting, ReasonHostActionsPending)
	rec, ok := f.pdRecord(req)
	require.True(t, ok)
	op := rec.HostAction.PlacementDelete.OpID
	assert.Zero(t, f.host.delivered())

	f.pdRestart()
	f.host.set(func() { f.host.notReady = false })
	req = f.reconcile(req)
	requirePD(t, req, infrav1alpha1.PhaseExecuting, ReasonHostActionsPending)
	require.Equal(t, 1, f.host.delivered())
	assert.Equal(t, op, f.host.orders[0].OpID, "the record's op_id, not a new one")
	again, _ := f.pdRecord(req)
	assert.Equal(t, rec.Position, again.Position, "one record")

	f.pdRestart()
	req = f.reconcile(req)
	assert.Equal(t, 1, f.host.delivered(), "a running Delete is not delivered again before the pause")
	f.now = f.now.Add(placementDeleteRedeliver + time.Second)
	req = f.reconcile(req)
	require.Equal(t, 2, f.host.delivered(), "delivered again after the pause")
	assert.Equal(t, op, f.host.orders[1].OpID)
	require.Len(t, f.host.admissions, 2)
	assert.Equal(t, opstore.AdminDeleteKnown, f.host.admissions[1].Outcome, "ALREADY_APPLIED")
	require.Len(t, f.host.admitted, 1, "exactly one Delete admitted")

	f.host.runAll()
	req = f.reconcile(req)
	requirePD(t, req, infrav1alpha1.PhaseCompleted, ReasonPlacementDeleted)
	assert.Equal(t, 1, f.host.exec.deletes([][]byte{op}), "exactly one Delete ran")
}

// A host that cannot be reached is retried until notAfter, then the
// request ends Failed with the finished record: before the record nothing
// is recorded or sent; after it, the message says the host may still
// complete a Delete it admitted (guard fencing-placement-exec-not-after).
func TestPlacementDeleteExec_Unreachable(t *testing.T) {
	t.Run("before-the-record", func(t *testing.T) {
		f := newPDExecFixture(t)
		f.host.set(func() { f.host.exec.vmm = false })
		req := f.filePD("pd", false)
		req = f.reconcile(req)
		f.settle()
		f.host.set(func() { f.host.unreachable = true })
		req = f.reconcile(req)
		// Never consumed while the host gives no evidence.
		requirePhase(t, req.Status, infrav1alpha1.PhaseApproved, ReasonApproved)
		assert.False(t, f.consumed(req))
	})
	t.Run("after-the-record", func(t *testing.T) {
		f := newPDExecFixture(t)
		f.host.set(func() { f.host.exec.vmm, f.host.notReady = false, true })
		req := f.run(f.filePD("pd", false))
		_, ok := f.pdRecord(req)
		require.True(t, ok)
		f.host.set(func() { f.host.unreachable = true })
		f.now = f.now.Add(placementDeleteSendMax)
		req = f.reconcile(req)
		requirePD(t, req, infrav1alpha1.PhaseExecuting, ReasonHostActionsPending)
		f.now = req.Spec.NotAfter.Add(time.Second)
		req = f.reconcile(req)
		c := requirePD(t, req, infrav1alpha1.PhaseFailed, ReasonHostActionFailed)
		assert.Contains(t, c.Message, "notAfter")
		completed, finished := f.finished(req)
		assert.True(t, finished)
		assert.False(t, completed)
		f.host.set(func() { f.host.unreachable = false })
		req = f.reconcile(req)
		requirePD(t, req, infrav1alpha1.PhaseFailed, ReasonHostActionFailed)
		assert.Zero(t, f.host.delivered(), "nothing is sent after notAfter")
	})
	t.Run("not-admitted-by-not-after", func(t *testing.T) {
		f := newPDExecFixture(t)
		f.host.set(func() { f.host.exec.vmm, f.host.notReady = false, true })
		req := f.run(f.filePD("pd", false))
		f.host.set(func() { f.host.notReady = false })
		f.now = req.Spec.NotAfter.Add(time.Second)
		req = f.reconcile(req)
		requirePD(t, req, infrav1alpha1.PhaseFailed, ReasonHostActionFailed)
		assert.Zero(t, f.host.delivered(), "never delivered at or after notAfter")
	})
}

// A host whose agent advertises the API version but answers the call
// Unimplemented (a release build) fails the request for good.
func TestPlacementDeleteExec_ReleaseAgent(t *testing.T) {
	f := newPDExecFixture(t)
	f.host.set(func() { f.host.exec.vmm, f.host.unsupported = false, true })
	req := f.run(f.filePD("pd", false))
	c := requirePD(t, req, infrav1alpha1.PhaseFailed, ReasonHostActionFailed)
	assert.Contains(t, c.Message, "does not serve placement deletes")
	_, finished := f.finished(req)
	assert.True(t, finished)
	assert.Empty(t, f.host.admitted)
}

// Completion needs the host's own proof of this request's Delete: the
// operation the host records under the op_id must have the record's digest
// as its intent digest (guard fencing-placement-exec-op-binding), the host
// must sign the placement DELETED (guard fencing-placement-exec-deleted) by
// a tombstone whose delete_op_id is the op_id (guard
// fencing-placement-exec-deleted-op-id), and the answers must be signed
// under the record's enrolment (guard fencing-placement-exec-same-enrolment).
func TestPlacementDeleteExec_CompletionProof(t *testing.T) {
	admitted := func(t *testing.T) (*pdExecFixture, *infrav1alpha1.FencingRecoveryRequest) {
		f := newPDExecFixture(t)
		f.host.set(func() { f.host.exec.vmm = false })
		req := f.run(f.filePD("pd", false))
		require.Len(t, f.host.admitted, 1)
		f.host.runAll()
		return f, req
	}
	t.Run("intent-digest", func(t *testing.T) {
		f, req := admitted(t)
		f.host.set(func() {
			f.host.editOp = func(a *PlacementOperationAnswer) { a.IntentDigest = bytes.Repeat([]byte{9}, 32) }
		})
		req = f.reconcile(req)
		c := requirePD(t, req, infrav1alpha1.PhaseFailed, ReasonHostActionFailed)
		assert.Contains(t, c.Message, "intent digest")
		completed, _ := f.finished(req)
		assert.False(t, completed)
	})
	t.Run("delete-op-id", func(t *testing.T) {
		f, req := admitted(t)
		f.host.set(func() { f.host.editVM = func(a *ClaimPlacementAnswer) { a.DeleteOpID = bytes.Repeat([]byte{7}, 16) } })
		req = f.reconcile(req)
		c := requirePD(t, req, infrav1alpha1.PhaseFailed, ReasonHostActionFailed)
		assert.Contains(t, c.Message, "another Delete")
		completed, _ := f.finished(req)
		assert.False(t, completed)
	})
	t.Run("not-deleted", func(t *testing.T) {
		f, req := admitted(t)
		f.host.set(func() {
			f.host.editVM = func(a *ClaimPlacementAnswer) {
				a.Presence, a.DeleteOpID = providerv1.VMPresence_VM_PRESENCE_PRESENT, nil
			}
		})
		req = f.reconcile(req)
		requirePD(t, req, infrav1alpha1.PhaseExecuting, ReasonHostActionsPending)
		_, finished := f.finished(req)
		assert.False(t, finished, "not completed on the operation's COMPLETED alone")
	})
	t.Run("another-enrolment", func(t *testing.T) {
		f, req := admitted(t)
		f.host.set(func() { f.host.editOp = func(a *PlacementOperationAnswer) { a.EnrolmentID = rid16() } })
		req = f.reconcile(req)
		c := requirePD(t, req, infrav1alpha1.PhaseFailed, ReasonHostActionFailed)
		assert.Contains(t, c.Message, "enrolled again")
	})
	t.Run("completes", func(t *testing.T) {
		f, req := admitted(t)
		req = f.reconcile(req)
		requirePD(t, req, infrav1alpha1.PhaseCompleted, ReasonPlacementDeleted)
	})
}

// A REQUEST_CONSUMED or OP_ID_CONFLICT is final only when the host records
// no operation under the op_id: when it holds the record's Delete already
// (for example after a new authority generation), the request follows it
// and completes (guard fencing-placement-exec-taken-liveness); when it
// holds none, the request fails.
func TestPlacementDeleteExec_TakenLiveness(t *testing.T) {
	t.Run("held", func(t *testing.T) {
		f := newPDExecFixture(t)
		f.host.set(func() { f.host.exec.vmm = false })
		req := f.run(f.filePD("pd", false))
		require.Len(t, f.host.admitted, 1)
		// A read that misses the operation once, then the host refuses the
		// delivery OP_ID_CONFLICT.
		f.host.set(func() {
			f.host.opOverride = func(a *PlacementOperationAnswer) {
				a.State, a.Kind, a.VMUID, a.BindingID, a.IntentDigest = providerv1.OperationRecordState_OPERATION_RECORD_STATE_NO_RECORD,
					0, "", nil, nil
			}
			f.host.deliverOverride = func(PlacementDeleteOrder) (PlacementDeleteDelivery, bool) {
				return PlacementDeleteDelivery{Outcome: providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED, Reason: "OP_ID_CONFLICT"}, true
			}
		})
		req = f.reconcile(req)
		c := requirePD(t, req, infrav1alpha1.PhaseExecuting, ReasonHostActionsPending)
		assert.Contains(t, c.Message, "already")
		f.host.runAll()
		req = f.reconcile(req)
		requirePD(t, req, infrav1alpha1.PhaseCompleted, ReasonPlacementDeleted)
	})
	t.Run("none", func(t *testing.T) {
		f := newPDExecFixture(t)
		f.host.set(func() {
			f.host.exec.vmm = false
			f.host.deliverOverride = func(PlacementDeleteOrder) (PlacementDeleteDelivery, bool) {
				return PlacementDeleteDelivery{Outcome: providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED, Reason: "REQUEST_CONSUMED"}, true
			}
		})
		req := f.run(f.filePD("pd", false))
		c := requirePD(t, req, infrav1alpha1.PhaseFailed, ReasonHostActionFailed)
		assert.Contains(t, c.Message, "REQUEST_CONSUMED")
	})
}

// A refusal the host repeats whenever the grant is sent ends the request
// (guard fencing-placement-exec-refusal-final); one that passes (not
// attested, ledger behind) is retried.
func TestPlacementDeleteExec_Refusals(t *testing.T) {
	for _, tc := range []struct {
		reason string
		final  bool
	}{
		{"VM_BUSY", true}, {"VM_NOT_OWNED", true}, {"grant_invalid", true}, {"PRECONDITION_FAILED", true},
		{"UNATTESTED", false}, {"LEDGER_BEHIND", false}, {"EPOCH_NOT_ACTIVATED", false},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			f := newPDExecFixture(t)
			f.host.set(func() {
				f.host.exec.vmm = false
				f.host.deliverOverride = func(PlacementDeleteOrder) (PlacementDeleteDelivery, bool) {
					return PlacementDeleteDelivery{Outcome: providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED, Reason: tc.reason}, true
				}
			})
			req := f.run(f.filePD("pd", false))
			if tc.final {
				c := requirePD(t, req, infrav1alpha1.PhaseFailed, ReasonHostActionFailed)
				assert.Contains(t, c.Message, tc.reason)
				return
			}
			requirePD(t, req, infrav1alpha1.PhaseExecuting, ReasonHostActionsPending)
			f.host.set(func() { f.host.deliverOverride = nil })
			req = f.reconcile(req)
			assert.Equal(t, 1, f.host.delivered(), "paced: not delivered again at once")
			f.now = f.now.Add(placementDeleteSendMax)
			req = f.reconcile(req)
			requirePD(t, req, infrav1alpha1.PhaseExecuting, ReasonHostActionsPending)
			require.Len(t, f.host.admitted, 1, "delivered again and admitted")
		})
	}
}

// A request the log records as finished is never acted on again, whatever
// its status says (guard fencing-placement-exec-finished).
func TestPlacementDeleteExec_FinishedNeverActs(t *testing.T) {
	f := newPDExecFixture(t)
	f.host.set(func() { f.host.exec.vmm, f.host.notReady = false, true })
	req := f.run(f.filePD("pd", false))
	requirePD(t, req, infrav1alpha1.PhaseExecuting, ReasonHostActionsPending)
	digest, err := SpecDigest(req.Spec)
	require.NoError(t, err)
	_, err = f.auth.FinishHostAction(context.Background(), string(f.provider.UID), string(req.UID), digest, HostActionPlacementDelete, false)
	require.NoError(t, err)
	f.host.set(func() { f.host.notReady = false })
	f.now = f.now.Add(placementDeleteSendMax)
	req = f.reconcile(req)
	requirePD(t, req, infrav1alpha1.PhaseFailed, ReasonHostActionFailed)
	assert.Zero(t, f.host.delivered())
}

// The record is valid only with its own evidence digest (guard
// fencing-placement-record-evidence-digest), names the enrolment that
// signed its evidence, and only a placement_delete record carries one.
func TestPlacementDeleteRecord_Check(t *testing.T) {
	pa, ra := bytes.Repeat([]byte{1}, 32), bytes.Repeat([]byte{2}, 32)
	enrol := bytes.Repeat([]byte{3}, 16)
	good := func() *PlacementDeleteRecord {
		return &PlacementDeleteRecord{VMUID: "vm", BindingID: bytes.Repeat([]byte{4}, 16), OpID: bytes.Repeat([]byte{5}, 16),
			PlacementAnswerDigest: pa, ResidueAnswerDigest: ra, PlacementEnrolmentID: enrol, ResidueEnrolmentID: enrol,
			EvidenceDigest: PlacementEvidenceDigest(pa, ra)}
	}
	rec := func(d *PlacementDeleteRecord) LogRecord {
		return LogRecord{HostID: "h1", EnrolmentID: hex.EncodeToString(enrol), HostAction: &HostActionRecord{Action: HostActionPlacementDelete,
			RequestUID: "req", SpecDigest: hex.EncodeToString(bytes.Repeat([]byte{6}, 32)),
			StoreID: hex.EncodeToString(bytes.Repeat([]byte{7}, 16)), PlacementDelete: d}}
	}
	require.NoError(t, checkHostAction(rec(good())))
	bad := good()
	bad.EvidenceDigest = PlacementEvidenceDigest(ra, pa)
	assert.Error(t, checkHostAction(rec(bad)), "an evidence digest that is not its answers'")
	other := rec(good())
	other.EnrolmentID = hex.EncodeToString(bytes.Repeat([]byte{8}, 16))
	assert.Error(t, checkHostAction(other), "another enrolment than the evidence's")
	assert.Error(t, checkHostAction(rec(nil)), "a placement_delete record without its placement")
	q := rec(good())
	q.HostAction.Action = HostActionQuarantine
	assert.Error(t, checkHostAction(q), "a placement on another action's record")
	short := good()
	short.ResidueEnrolmentID = nil
	assert.Error(t, checkHostAction(rec(short)))

	m, err := hostActionMessage(*rec(good()).HostAction)
	require.NoError(t, err)
	back := hostActionRecordOf(m, "req", bytes.Repeat([]byte{6}, 32))
	assert.True(t, back.Equal(*rec(good()).HostAction), "the record round-trips")
}

// The residue answer and the answer about the placement must name the same
// operation store (guard fencing-placement-evidence-same-store); the
// request's own recorded Delete does not hold its placement busy, any other
// operation does.
func TestPlacementDelete_EvidenceStoreAndOwnOp(t *testing.T) {
	now := time.Now()
	tg := pdTarget(false)
	a := pdAnswer(tg, now)
	res := pdResidue(tg, now)
	res.StoreID = bytes.Repeat([]byte{0xee}, 16)
	v, _ := judgePlacementResidue(res, a, tg, now.Add(-time.Second), now, nil, nil)
	assert.Equal(t, ReasonPlacementResidueUnreported, v.reason)

	own := bytes.Repeat([]byte{0x0c}, 16)
	res = pdResidue(tg, now)
	pdEntry(&res).BusyOpId = own
	v, _ = judgePlacementResidue(res, a, tg, now.Add(-time.Second), now, nil, nil)
	assert.Equal(t, ReasonPlacementBusy, v.reason, "busy before the request's Delete is recorded")
	v, _ = judgePlacementResidue(res, a, tg, now.Add(-time.Second), now, own, nil)
	assert.Empty(t, v.reason, "the request's own Delete")
	v, _ = judgePlacementResidue(res, a, tg, now.Add(-time.Second), now, bytes.Repeat([]byte{0x0d}, 16), nil)
	assert.Equal(t, ReasonPlacementBusy, v.reason, "another operation")
}
