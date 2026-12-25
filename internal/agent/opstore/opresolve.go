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

package opstore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/projectbeskar/virtrigaud/internal/agent/executor"
	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// Operation actions of approved recovery requests (host-scoped fencing,
// development builds): an administrative grant that names one operation of
// the active enrolment held OutcomeUnknown.
//
//   - operation_reinspect inspects again, without running any step (the
//     probes are restart recovery's), every step of the
//     operation (its journalled flags, its witness, and the executor's
//     Inspect or Goal). Only when every step is proven does it record the
//     operation COMPLETED{reinspected}, in one commit with its tombstone, the
//     VM record's update and the request's uid in the consumed request
//     journal. Otherwise nothing changes and the result names the first
//     step's missing evidence. It never runs a step and never concludes
//     "not performed": an effect found absent may still appear.
//   - operation_release ends the operation FAILED_DIRTY{operation_release}
//     in one such commit. The VM stays busy for every kind but Delete
//     (busyReleased): the only operation it admits afterwards is a Delete of
//     the same placement.
//
// A release whose verified host action record says that the operation's
// VirtualMachine is gone (OperationAdminRequest.VMGone) also ends an
// operation that is stopped: ACCEPTED or EXECUTING, and neither accepted nor
// adopted at the activated epoch, the grant's. Such an operation starts no
// step until a re-delivery adopts it, and the manager re-delivers only
// operations of a VirtualMachine that exists. Adoption and release are
// decided under the store lock, so exactly one of them wins. An operation
// that may still run under the activated epoch is never ended
// (ReasonOperationRunnable). The operation's step flags and witnesses stay
// as they are: a release proves nothing about its effects, is no retirement,
// and permits no new run of it.
//
// Both act only on the operation whose record, under the grant's enrolment,
// carries exactly the grant's kind, attempt, VM UID and binding, whose VM
// record names that binding and that operation as busy, and which has no
// runner. Nothing here logs a request byte, a key or a path.

// The operation actions (grantverify's closed set).
const (
	// AdminActionOperationReinspect inspects one operation again.
	AdminActionOperationReinspect = grantverify.AdminActionOperationReinspect
	// AdminActionOperationRelease releases one operation for a Delete.
	AdminActionOperationRelease = grantverify.AdminActionOperationRelease
)

// Record and answer reasons of the operation actions.
const (
	// ReasonReinspected is the reason of an operation an approved
	// reinspection proved completed.
	ReasonReinspected = "reinspected"
	// ReasonOperationRelease is the reason of an operation an approved
	// release ended: a dirty failure whose VM admits a Delete only.
	ReasonOperationRelease = "operation_release"
	// ReasonEvidenceAbsent: a step's effect or goal is positively absent.
	ReasonEvidenceAbsent = "evidence_absent"
	// ReasonEvidenceUndecided: a step's inspection or goal check failed or
	// could not decide, or its witness exists without its intent.
	ReasonEvidenceUndecided = "evidence_undecided"
	// ReasonStepNotStarted: a step never began (no intent, or a once step's
	// intent without its witness), so inspection cannot show the operation
	// completed.
	ReasonStepNotStarted = "step_not_started"
	// ReasonOperationRunnable: a release of an accepted or executing
	// operation that was accepted or adopted at the activated epoch, and so
	// may still run: nothing changed.
	ReasonOperationRunnable = "operation_runnable"
	// ReasonOpNotFound: the store holds no record of the operation under the
	// grant's enrolment.
	ReasonOpNotFound = "op_not_found"
)

// ErrOperationIdentity is returned when the operation the grant names is
// held with other identity fields (kind, attempt, VM UID or binding), or its
// VM record does not name it as busy under that binding.
var ErrOperationIdentity = errors.New("the operation is held with other identity fields")

// OperationAdminRequest is what one verified operation action asks of the
// store.
type OperationAdminRequest struct {
	// Admin carries the grant's enrolment, epoch, generation, action,
	// request uid and precondition store.
	Admin AdminRequest
	// OpID and BindingID (16 bytes each), VMUID, Kind and Attempt are the
	// operation's identity as the grant names it.
	OpID      []byte
	BindingID []byte
	VMUID     string
	Kind      providerv1.OperationKind
	Attempt   uint64
	// VMGone is set for an operation_release whose verified host action
	// record says that the operation's VirtualMachine is gone: only then may
	// it end an accepted or executing operation. Without it such an
	// operation is answered OperationAdminNotApplicable with its state.
	VMGone bool
}

// validate checks the shape of r.
func (r OperationAdminRequest) validate() error {
	a := r.Admin
	switch {
	case !grantverify.OperationAdminAction(a.Action):
		return fmt.Errorf("%w: not an operation action", ErrInvalidRequest)
	case len(a.EnrolmentID) != idLen || a.Epoch.Counter == 0 || len(a.Epoch.Holder) != idLen || a.Generation == 0:
		return fmt.Errorf("%w: malformed enrolment, epoch or generation", ErrInvalidRequest)
	case a.RequestUID == "" || len(a.RequestUID) > maxNameLen || len(a.StoreID) != idLen:
		return fmt.Errorf("%w: malformed request uid or store", ErrInvalidRequest)
	case r.VMGone && a.Action != AdminActionOperationRelease:
		return fmt.Errorf("%w: only a release names a gone VirtualMachine", ErrInvalidRequest)
	case len(r.OpID) != idLen || len(r.BindingID) != idLen || r.VMUID == "" || r.Attempt == 0 ||
		r.Kind == providerv1.OperationKind_OPERATION_KIND_UNSPECIFIED:
		return fmt.Errorf("%w: malformed operation identity", ErrInvalidRequest)
	}
	return nil
}

// OperationAdminOutcome is what an operation action did.
type OperationAdminOutcome int

const (
	// OperationAdminApplied: the operation's record changed now.
	OperationAdminApplied OperationAdminOutcome = iota + 1
	// OperationAdminAlreadyApplied: this request changed it already.
	OperationAdminAlreadyApplied
	// OperationAdminNotApplicable: nothing changed (Reason and State say
	// why).
	OperationAdminNotApplicable
)

// StepProof is what a reinspection found for one step.
type StepProof struct {
	// Name is the step's name.
	Name string
	// Proof is "done" (journalled), "inspection" or "goal" for a proven
	// step, or the missing evidence reason.
	Proof string
}

// OperationAdminResult is the outcome of an operation action.
type OperationAdminResult struct {
	// Outcome is what the action did.
	Outcome OperationAdminOutcome
	// State and Reason are the operation's state after the action, and,
	// for OperationAdminNotApplicable of an operation still OutcomeUnknown,
	// the missing evidence reason (ReasonEvidence*, ReasonStepNotStarted),
	// or, of one a release of a gone VirtualMachine found runnable,
	// ReasonOperationRunnable.
	State  OpState
	Reason string
	// Steps is what a reinspection found, step by step.
	Steps []StepProof
}

// proofDone, proofInspection and proofGoal name a proven step.
const (
	proofDone       = "done"
	proofInspection = evidenceInspection
	proofGoal       = evidenceGoal
)

// stepProof is the reinspection table for one step (Classify's facts, with
// no step ever run): its proof, or the reason its effect is not proven.
func stepProof(f StepFacts) (proof string, proven bool) {
	switch {
	case f.Done:
		return proofDone, true
	case f.Witness && !f.Intent:
		return ReasonEvidenceUndecided, false
	case !f.Intent, f.Once && !f.Witness:
		return ReasonStepNotStarted, false
	case f.ProbeFailed:
		return ReasonEvidenceUndecided, false
	case f.Irreversible && !f.Once:
		if f.GoalReached {
			return proofGoal, true
		}
		return ReasonEvidenceAbsent, false
	}
	switch f.Evidence {
	case executor.EvidencePresent:
		return proofInspection, true
	case executor.EvidenceAbsent:
		return ReasonEvidenceAbsent, false
	}
	return ReasonEvidenceUndecided, false
}

// targetState is the state and reason an operation action records.
func targetState(action string) (OpState, string) {
	if action == AdminActionOperationRelease {
		return StateFailedDirty, ReasonOperationRelease
	}
	return StateCompleted, ReasonReinspected
}

// OperationAdmin applies a verified operation action (see the top of this
// file), in this order (nothing changes on a refusal):
//
//  1. a malformed request is ErrInvalidRequest; a lost store wraps
//     journal.ErrLost; a store not recovered, or not ready to commit, is
//     ErrNotReady or ErrContinuityPending; an operation with a runner is
//     ErrRunning;
//  2. the active enrolment must be in fencing mode (ErrNotFencing) and be
//     the grant's (ErrEnrolmentNotActive); for a request this store has
//     not journalled, adminVerdict's store, generation, epoch and journal
//     bound rules;
//  3. no record or tombstone of the operation under the grant's enrolment
//     is ErrUnknownOperation; other identity fields ErrOperationIdentity; a
//     request journalled already is OperationAdminAlreadyApplied while the
//     operation is in the action's state, REQUEST_CONSUMED otherwise; an
//     operation that is not OutcomeUnknown is OperationAdminNotApplicable
//     with its state, except an accepted or executing one a release of a gone
//     VirtualMachine names (VMGone): the grant's epoch must be the activated
//     one (EPOCH_NOT_ACTIVATED), and the operation neither accepted nor
//     adopted at it (OperationAdminNotApplicable with
//     ReasonOperationRunnable); a VM record that does not hold the operation
//     under its binding is ErrOperationIdentity;
//  4. a reinspection that does not prove every step is
//     OperationAdminNotApplicable with the first missing evidence reason;
//  5. the commit: the record in the action's state, its tombstone and the
//     VM record (terminalWrites), the request uid journalled, and an audit
//     event naming the request and what the operation was before.
//
// A reinspection holds the operation's run marker while it probes. A release
// decides and commits under the store lock alone: a run that wants to start
// meanwhile waits for the lock instead of being turned away (ErrRunning ends
// a pool's run, and nothing would start another for an operation whose
// VirtualMachine is gone).
func (s *Store) OperationAdmin(ctx context.Context, r OperationAdminRequest) (OperationAdminResult, error) {
	if err := r.validate(); err != nil {
		return OperationAdminResult{}, fmt.Errorf("operation admin: %w", err)
	}
	ref := OpRef{EnrolmentID: bytes.Clone(r.Admin.EnrolmentID), OpID: bytes.Clone(r.OpID)}
	k := runKey(ref)
	s.mu.Lock()
	if st, lost := s.j.State(); st == journal.StateLost {
		s.mu.Unlock()
		return OperationAdminResult{}, fmt.Errorf("operation admin: %w", &journal.LostError{Reason: lost})
	}
	switch st, _ := s.j.State(); {
	case !s.ready || s.freezing.Load():
		s.mu.Unlock()
		return OperationAdminResult{}, fmt.Errorf("operation admin: %w", ErrNotReady)
	case st != journal.StateReady:
		s.mu.Unlock()
		return OperationAdminResult{}, fmt.Errorf("operation admin: %w", ErrContinuityPending)
	case s.running[k] && !guard.Off(guard.OperationAdminNoRunner):
		s.mu.Unlock()
		return OperationAdminResult{}, fmt.Errorf("operation admin: %w", ErrRunning)
	}
	if r.Admin.Action == AdminActionOperationRelease {
		res, buf, err := s.operationReleaseLocked(ctx, r)
		s.mu.Unlock()
		s.settle(buf, err)
		if err != nil {
			return OperationAdminResult{}, fmt.Errorf("operation admin: %w", err)
		}
		return res, nil
	}
	s.running[k] = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.running, k)
		s.mu.Unlock()
	}()

	// The store id is read outside the transactions (Position takes the
	// journal's lock).
	storeID := s.j.Position().StoreID
	var rec *pb.OpRecord
	var res OperationAdminResult
	var decided bool
	if err := s.j.View(ctx, func(tx *journal.Tx) error {
		var err error
		rec, res, decided, err = s.operationAdminCheck(tx, storeID, r)
		return err
	}); err != nil || decided {
		if err != nil {
			return OperationAdminResult{}, fmt.Errorf("operation admin: %w", err)
		}
		return res, nil
	}
	steps, proven, why, err := s.reinspect(ctx, rec)
	if err != nil {
		return OperationAdminResult{}, fmt.Errorf("operation admin: %w", err)
	}
	if !proven {
		return OperationAdminResult{Outcome: OperationAdminNotApplicable, State: StateOutcomeUnknown, Reason: why, Steps: steps}, nil
	}
	s.mu.Lock()
	res, buf, err := s.operationAdminCommitLocked(ctx, r, steps)
	s.mu.Unlock()
	s.settle(buf, err)
	if err != nil {
		return OperationAdminResult{}, fmt.Errorf("operation admin: %w", err)
	}
	return res, nil
}

// operationReleaseLocked applies a release under the store lock: the checks
// in a read first, so that a release that changes nothing commits nothing,
// then the commit. An ended operation that was parked is woken, so that its
// run ends too, and its request bytes are dropped. s.mu is held.
func (s *Store) operationReleaseLocked(ctx context.Context, r OperationAdminRequest) (res OperationAdminResult, buf *auditBuf, err error) {
	buf = s.newAuditBuf()
	storeID := s.j.Position().StoreID
	var decided bool
	if err := s.j.View(ctx, func(tx *journal.Tx) error {
		var err error
		_, res, decided, err = s.operationAdminCheck(tx, storeID, r)
		return err
	}); err != nil || decided {
		return res, buf, err
	}
	res, buf, err = s.operationAdminCommitLocked(ctx, r, nil)
	if err != nil || res.Outcome != OperationAdminApplied {
		return res, buf, err
	}
	k := runKey(OpRef{EnrolmentID: r.Admin.EnrolmentID, OpID: r.OpID})
	delete(s.recoveredIntents, k)
	delete(s.uninspected, k)
	s.unpark(k)
	s.wakeParked()
	return res, buf, nil
}

// operationAdminCheck applies OperationAdmin's steps 2 and 3 in tx (storeID is
// this store's identifier). decided
// is true when res is the answer (already applied, not applicable); rec is
// the operation's record otherwise.
func (s *Store) operationAdminCheck(tx *journal.Tx, storeID [16]byte, r OperationAdminRequest) (rec *pb.OpRecord, res OperationAdminResult,
	decided bool, err error) {
	e, f, err := s.activeFencing(tx)
	switch {
	case err != nil:
		return nil, res, false, err
	case f == nil:
		return nil, res, false, ErrNotFencing
	case !bytes.Equal(e.GetEnrolmentId(), r.Admin.EnrolmentID):
		return nil, res, false, ErrEnrolmentNotActive
	}
	if indexed, err := requestIndexed(tx, r.Admin.EnrolmentID, r.RequestUID()); err != nil || indexed {
		// A placement delete executed this request.
		return nil, res, false, errors.Join(err, requestConsumedIf(indexed))
	}
	consumed := slices.Contains(f.GetConsumedRequestUids(), r.RequestUID())
	if !consumed {
		// The grant's own rules first: another store, a generation below
		// the minimum, a stale epoch or a full request journal.
		if _, err := adminVerdict(f, storeID, r.Admin); err != nil {
			return nil, res, false, err
		}
	}
	rec = &pb.OpRecord{}
	found, err := get(tx, bucketOps, opKey(r.Admin.EnrolmentID, r.OpID), rec)
	if err != nil {
		return nil, res, false, err
	}
	var id *pb.OpIdentity
	state, reason := OpState(0), ""
	if found {
		id, state, reason = rec.GetIdentity(), rec.GetState(), rec.GetReason()
	} else {
		t := &pb.Tombstone{}
		ok, err := get(tx, bucketTombstones, opKey(r.Admin.EnrolmentID, r.OpID), t)
		if err != nil {
			return nil, res, false, err
		}
		if !ok {
			return nil, res, false, ErrUnknownOperation
		}
		id, state, reason = t.GetIdentity(), t.GetState(), t.GetReason()
	}
	if !identityMatches(id, r) {
		return nil, res, false, ErrOperationIdentity
	}
	if consumed {
		// Each approved request is executed once per enrolment: answered
		// again as applied while the operation is in the action's state.
		if want, wantReason := targetState(r.Admin.Action); state == want && reason == wantReason {
			return nil, OperationAdminResult{Outcome: OperationAdminAlreadyApplied, State: state, Reason: reason}, true, nil
		}
		return nil, res, false, fencingRefused(ReasonRequestConsumed)
	}
	switch {
	case found && state == StateOutcomeUnknown:
	case found && (state == StateAccepted || state == StateExecuting) && r.Admin.Action == AdminActionOperationRelease &&
		(r.VMGone || guard.Off(guard.StoppedReleaseVMGone)):
		// The operation may end only when the epoch fence has stopped it.
		if !guard.Off(guard.StoppedReleaseEpochEqual) {
			if err := checkEpochEqualsHW(f, &r.Admin.Epoch); err != nil {
				return nil, res, false, err
			}
		}
		if runsAtEpoch(rec, epochOf(f.GetHw())) && !guard.Off(guard.StoppedReleaseFenced) {
			return nil, OperationAdminResult{Outcome: OperationAdminNotApplicable, State: state, Reason: ReasonOperationRunnable}, true, nil
		}
	default:
		return nil, OperationAdminResult{Outcome: OperationAdminNotApplicable, State: state}, true, nil
	}
	vm := &pb.VMRecord{}
	hasVM, err := get(tx, bucketVMs, []byte(r.VMUID), vm)
	if err != nil {
		return nil, res, false, err
	}
	if !hasVM || !bytes.Equal(vm.GetBindingId(), r.BindingID) || !bytes.Equal(vm.GetBusyOpId(), r.OpID) ||
		!bytes.Equal(vm.GetBusyEnrolmentId(), r.Admin.EnrolmentID) {
		return nil, res, false, ErrOperationIdentity
	}
	return rec, res, false, nil
}

// RequestUID is the request the grant executes.
func (r OperationAdminRequest) RequestUID() string { return r.Admin.RequestUID }

// identityMatches reports whether the recorded identity id is the
// operation r names (its op_id and enrolment are the record's key).
func identityMatches(id *pb.OpIdentity, r OperationAdminRequest) bool {
	return id != nil && bytes.Equal(id.GetOpId(), r.OpID) && bytes.Equal(id.GetEnrolmentId(), r.Admin.EnrolmentID) &&
		providerv1.OperationKind(id.GetKind()) == r.Kind && id.GetAttempt() == r.Attempt && id.GetVmUid() == r.VMUID &&
		bytes.Equal(id.GetBindingId(), r.BindingID)
}

// reinspect probes every step of rec without running one (the witness,
// then Inspect or Goal where the step's facts call for one, as recovery
// does). proven is true when every
// step is proven; otherwise why is the first unproven step's reason.
func (s *Store) reinspect(ctx context.Context, rec *pb.OpRecord) (out []StepProof, proven bool, why string, err error) {
	id := rec.GetIdentity()
	op := operationOf(id, nil)
	steps := rec.GetSteps()
	if len(steps) == 0 {
		plan, err := s.exec.Plan(op.Kind)
		if err != nil {
			return nil, false, "", err
		}
		for _, p := range plan {
			steps = append(steps, &pb.Step{Name: p.Name, Once: p.Once, Irreversible: p.Irreversible})
		}
	}
	proven = true
	for i, st := range steps {
		w, err := s.witnessExists(id, i)
		if err != nil {
			return nil, false, "", err
		}
		f := StepFacts{Once: st.GetOnce(), Irreversible: st.GetIrreversible(), Intent: st.GetIntent(), Done: st.GetDone(), Witness: w}
		switch {
		case f.Done || !f.Intent || (f.Once && !f.Witness):
		case f.Irreversible && !f.Once:
			reached, perr := s.exec.Goal(ctx, op, stepOf(st))
			f.GoalReached, f.ProbeFailed = reached, perr != nil
		default:
			ev, perr := s.exec.Inspect(ctx, op, stepOf(st))
			f.Evidence, f.ProbeFailed = ev, perr != nil
		}
		p, ok := stepProof(f)
		out = append(out, StepProof{Name: st.GetName(), Proof: p})
		if !ok && proven {
			proven, why = false, p
		}
	}
	if len(out) == 0 {
		return out, false, ReasonStepNotStarted, nil
	}
	return out, proven, why, nil
}

// operationAdminCommitLocked is OperationAdmin's step 5: steps 2 and 3 again
// in the commit's transaction, then the writes. proofs are a reinspection's
// step proofs (nil for a release). s.mu is held; the caller settles the
// returned audit buffer with the returned error once it released it.
func (s *Store) operationAdminCommitLocked(ctx context.Context, r OperationAdminRequest, proofs []StepProof) (OperationAdminResult,
	*auditBuf, error) {
	want, wantReason := targetState(r.Admin.Action)
	storeID := s.j.Position().StoreID
	buf := s.newAuditBuf()
	var res OperationAdminResult
	_, err := s.j.Update(ctx, func(tx *journal.Tx) error {
		rec, early, decided, err := s.operationAdminCheck(tx, storeID, r)
		if err != nil || decided {
			res = early
			return err
		}
		ev := AuditEvent{Event: "admin", Ref: refOf(rec), VMUID: rec.GetIdentity().GetVmUid(),
			Kind: providerv1.OperationKind(rec.GetIdentity().GetKind()), Actor: recoveryActorPrefix + r.Admin.RequestUID,
			Reason: r.Admin.Action, State: want, PriorState: rec.GetState(), AcceptedEpoch: epochPtr(rec.GetAcceptedEpoch()),
			AdoptedEpoch: epochPtr(rec.GetAdoptedEpoch()), Step: firstOpenStep(rec)}
		if r.Admin.Action == AdminActionOperationReinspect {
			if len(proofs) != len(rec.GetSteps()) && len(rec.GetSteps()) != 0 {
				return ErrConcurrentChange
			}
			for i, st := range rec.GetSteps() {
				if !st.GetDone() {
					st.Done, st.Evidence = true, proofs[i].Proof
				}
			}
		}
		rec.State, rec.Reason = want, wantReason
		id := rec.GetIdentity()
		if err := put(tx, bucketOps, opKey(id.GetEnrolmentId(), id.GetOpId()), rec); err != nil {
			return err
		}
		if err := terminalWrites(tx, rec, buf); err != nil {
			return err
		}
		_, f, err := s.activeFencing(tx)
		if err != nil {
			return err
		}
		if err := commitFencing(tx, applyAdmin(f, r.Admin)); err != nil {
			return err
		}
		res = OperationAdminResult{Outcome: OperationAdminApplied, State: want, Reason: wantReason, Steps: proofs}
		return buf.write(tx, ev)
	})
	return res, buf, err
}

// firstOpenStep is the name of rec's first recorded step that is not done,
// "" when there is none.
func firstOpenStep(rec *pb.OpRecord) string {
	for _, st := range rec.GetSteps() {
		if !st.GetDone() {
			return st.GetName()
		}
	}
	return ""
}

// recoveryActorPrefix starts the audit actor of an operation action: the
// approved recovery request's uid follows.
const recoveryActorPrefix = "recovery-request/"

// releasedForDelete reports whether a terminal operation in state s, ended
// with reason, is an approved release: its VM admits a Delete and nothing
// else.
func releasedForDelete(s OpState, reason string) bool {
	return s == StateFailedDirty && reason == ReasonOperationRelease
}
