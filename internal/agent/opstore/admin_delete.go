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
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/agent/executor"
	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// Placement deletes of approved recovery requests (host-scoped fencing,
// development builds): the host removes one VM placement whose
// VirtualMachine is gone by admitting an ordinary Delete operation, with the
// op_id the manager minted, that runs the executor's unchanged Delete plan
// (its steps, step journal, witnesses, restart recovery, deadline and
// OutcomeUnknown, and the terminal transaction that writes the VM
// tombstone). Only its admission is new: it is authorised by a verified
// administrative grant and its host action record instead of a grant of the
// VM controller, and it is decided under the executor's VM lock, where a VMM
// found refuses it unless the record allows a running VM.
//
// Each approved request admits at most one operation per enrolment: its uid
// and the op_id are written into the request index (bucketAdminOps) in the
// admission commit, and a delivery of the same request is answered from the
// operation's record or tombstone. The request index replaces, for this
// action only, the consumed request journal and its bound of
// MaxConsumedRequests: it holds at most MaxAdminOps entries per enrolment,
// counts toward the store's size threshold, survives compaction and is
// removed only with the enrolment's other records (a confirmed discard).

// AdminActionPlacementDelete is the placement delete (grantverify's closed
// set).
const AdminActionPlacementDelete = grantverify.AdminActionPlacementDelete

// ReasonVMRunning is the reason a placement delete is not applicable: a VMM
// of the VM is found and the approved request does not allow a running VM
// to be stopped (whenRunning Refuse). Nothing changed.
const ReasonVMRunning = "vm_running"

// ReasonPlacementDelete is the audit reason of a placement delete's
// admission.
const ReasonPlacementDelete = AdminActionPlacementDelete

// bucketAdminOps is the request index of placement deletes: key
// enrolment_id || request uid, value AdminOp.
const bucketAdminOps = "admin_ops"

// DefaultMaxAdminOps is the most request index entries one enrolment holds
// (Options.MaxAdminOps overrides it). An entry is about 100 bytes, so a full
// index stays far below the store's size threshold; a placement delete
// beyond it is refused REQUEST_JOURNAL_FULL until a re-key.
const DefaultMaxAdminOps = 1 << 16

// adminOpKey is the request index key of request uid under enrolment.
func adminOpKey(enrolment []byte, uid string) []byte {
	k := make([]byte, 0, len(enrolment)+len(uid))
	return append(append(k, enrolment...), uid...)
}

// maxAdminOps is the request index bound per enrolment.
func (s *Store) maxAdminOps() int {
	if s.opts.MaxAdminOps > 0 {
		return s.opts.MaxAdminOps
	}
	return DefaultMaxAdminOps
}

// AdminDeleteRequest is what one verified placement delete grant asks of
// the store.
type AdminDeleteRequest struct {
	// Admin carries the grant's enrolment, epoch, generation, action
	// (AdminActionPlacementDelete), request uid and precondition store.
	Admin AdminRequest
	// ProviderUID is the grant's Provider.
	ProviderUID string
	// Session is the attestation session the grant names (16 bytes).
	Session []byte
	// OpID is the op_id the manager minted (16 bytes).
	OpID []byte
	// VMUID and BindingID name the placement.
	VMUID     string
	BindingID []byte
	// RecordDigest is the SHA-256 of the verified host action record's
	// body. The admitted operation records it as its intent digest (it has
	// no request bytes), so its answers name the audit record that
	// authorised it, and no grant of the VM controller can ever name the
	// same identity.
	RecordDigest []byte
	// AllowRunning is set when the verified record allows a VMM found under
	// the VM lock to be stopped by the Delete plan.
	AllowRunning bool
}

// validate checks the shape of r.
func (r AdminDeleteRequest) validate() error {
	a := r.Admin
	switch {
	case a.Action != AdminActionPlacementDelete:
		return fmt.Errorf("%w: not a placement delete", ErrInvalidRequest)
	case len(a.EnrolmentID) != idLen || a.Epoch.Counter == 0 || len(a.Epoch.Holder) != idLen || a.Generation == 0:
		return fmt.Errorf("%w: malformed enrolment, epoch or generation", ErrInvalidRequest)
	case a.RequestUID == "" || len(a.RequestUID) > maxNameLen || len(a.StoreID) != idLen:
		return fmt.Errorf("%w: malformed request uid or store", ErrInvalidRequest)
	case r.ProviderUID == "" || len(r.ProviderUID) > maxNameLen || len(r.Session) != idLen:
		return fmt.Errorf("%w: malformed provider or session", ErrInvalidRequest)
	case len(r.OpID) != idLen || len(r.BindingID) != idLen || r.VMUID == "" || len(r.VMUID) > 1024 || len(r.RecordDigest) != digestLen:
		return fmt.Errorf("%w: malformed operation identity", ErrInvalidRequest)
	}
	return nil
}

// identity is the identity the admitted operation is recorded with, at
// attempt (the host's: its attempt mark of Deletes of the VM, plus one).
func (r AdminDeleteRequest) identity(attempt uint64) *pb.OpIdentity {
	return &pb.OpIdentity{ProviderUid: r.ProviderUID, EnrolmentId: bytes.Clone(r.Admin.EnrolmentID), OpId: bytes.Clone(r.OpID),
		VmUid: r.VMUID, BindingId: bytes.Clone(r.BindingID), Kind: int32(providerv1.OperationKind_OPERATION_KIND_DELETE),
		Attempt: attempt, IntentDigest: bytes.Clone(r.RecordDigest), MintEpoch: pbEpoch(r.Admin.Epoch)}
}

// sameAdminIdentity reports whether the recorded identity id is the one r
// admits: every identity field but the attempt (the host's) and the mint
// epoch (the grant's epoch, which a delivery under a later activated epoch
// raises).
func sameAdminIdentity(id *pb.OpIdentity, r AdminDeleteRequest) bool {
	return id != nil && id.GetProviderUid() == r.ProviderUID && bytes.Equal(id.GetEnrolmentId(), r.Admin.EnrolmentID) &&
		bytes.Equal(id.GetOpId(), r.OpID) && id.GetVmUid() == r.VMUID && bytes.Equal(id.GetBindingId(), r.BindingID) &&
		id.GetKind() == int32(providerv1.OperationKind_OPERATION_KIND_DELETE) && bytes.Equal(id.GetIntentDigest(), r.RecordDigest)
}

// AdminDeleteOutcome is what a placement delete did.
type AdminDeleteOutcome int

const (
	// AdminDeleteAccepted: the Delete was recorded now, durably; the
	// caller starts its runner.
	AdminDeleteAccepted AdminDeleteOutcome = iota + 1
	// AdminDeleteKnown: this request admitted the Delete already; the
	// answer is its current state, and it is never admitted again.
	AdminDeleteKnown
	// AdminDeleteRefused: refused with Refusal; nothing changed.
	AdminDeleteRefused
	// AdminDeleteNotApplicable: a VMM of the VM is found and the request
	// does not allow a running VM (ReasonVMRunning); only the refusal's audit
	// event (EventPlacementDeleteRefused) is recorded.
	AdminDeleteNotApplicable
)

// AdminDeleteResult is the outcome of a placement delete.
type AdminDeleteResult struct {
	// Outcome is what the grant did.
	Outcome AdminDeleteOutcome
	// Refusal says why, for AdminDeleteRefused.
	Refusal Refusal
	// Reason is ReasonVMRunning for AdminDeleteNotApplicable.
	Reason string
	// Op is the operation's state, for AdminDeleteAccepted and
	// AdminDeleteKnown.
	Op OpView
}

// AdminDeleteHoldWait bounds the wait for the VM's lock (a step of the VM,
// or a network reconcile, holds it): a placement delete that cannot have it
// in time admits nothing, and the manager delivers it again.
const AdminDeleteHoldWait = 10 * time.Second

// ErrNoVMHold is returned when the executor cannot hold a VM's lock
// (executor.VMHolder): the store never admits a placement delete it cannot
// decide under the lock.
var ErrNoVMHold = errors.New("the executor cannot hold a VM's lock; no placement delete is admitted")

func adminDeleteRefused(r Refusal) AdminDeleteResult {
	return AdminDeleteResult{Outcome: AdminDeleteRefused, Refusal: r}
}

// adminDeleteVerdict is the decision on a placement delete read in one
// transaction.
type adminDeleteVerdict struct {
	// res is the answer when decided is set.
	res     AdminDeleteResult
	decided bool
	// attempt is the attempt the Delete is admitted at, otherwise.
	attempt uint64
	// adopt is set for a known runnable operation the activated epoch has
	// neither accepted nor adopted.
	adopt bool
	// hw is the activated epoch (fencing state f).
	f *pb.FencingState
}

// AdminDelete admits a verified placement delete (see the top of this file),
// in this order; nothing is written on a refusal:
//
//  1. a malformed request is ErrInvalidRequest; a lost store wraps
//     journal.ErrLost; a store not recovered, freezing or not ready to
//     commit is refused UNATTESTED; the active enrolment must be in fencing
//     mode (ErrNotFencing) and be the grant's (ErrEnrolmentNotActive); the
//     grant's precondition must name this store (PRECONDITION_FAILED); the
//     generation, epoch (equal to the activated one) and clock probation
//     rules (STALE_EPOCH, EPOCH_NOT_ACTIVATED, JUMP_TOO_LARGE,
//     CLOCK_PROBATION, ErrGenerationBelowMinimum); the grant's session must
//     be the current attestation session (UNATTESTED when there is none,
//     stale attestation otherwise);
//  2. the request index: the request uid under the same op_id is answered
//     from the operation's record or tombstone (AdminDeleteKnown; a
//     runnable operation not yet adopted at the activated epoch is adopted),
//     under another op_id REQUEST_CONSUMED; a request uid in the consumed
//     request journal REQUEST_CONSUMED; a full index REQUEST_JOURNAL_FULL;
//  3. the op_id: a record or tombstone under the same identity fields is
//     known (as 2), under any other OP_ID_CONFLICT;
//  4. the VM record: none VM_NOT_OWNED, another binding VM_BINDING_STALE,
//     another Provider PROVIDER_MISMATCH, a busy mark that does not release
//     the VM for a Delete VM_BUSY;
//  5. the store above its size threshold is refused (store full), the state
//     filesystem below its reserve or not measurable (state disk low), the
//     ledger gate's backlog bound (ledger behind);
//  6. under the executor's VM lock (executor.VMHolder; ErrNoVMHold
//     without one): a VMM found while the record does not allow a running
//     VM is AdminDeleteNotApplicable{vm_running}, with one stored audit
//     event (recordVMRunning) and nothing else written;
//  7. under the store lock and the VM lock, rows 1 to 5 again in the
//     commit's transaction, then one commit: the Delete's record (state
//     ACCEPTED, identity at the host's next attempt, the record digest as
//     its intent digest, admin_request_uid), the VM's busy mark, the attempt
//     mark, the request index entry, and an audit event naming the request.
//
// From then on the operation is an ordinary Delete: the caller starts its
// runner, and restart recovery resumes it like any other.
func (s *Store) AdminDelete(ctx context.Context, r AdminDeleteRequest) (AdminDeleteResult, error) {
	if err := r.validate(); err != nil {
		return AdminDeleteResult{}, fmt.Errorf("placement delete: %w", err)
	}
	if res, done, err := s.adminDeleteReady(); done || err != nil {
		return res, err
	}
	storeID := s.j.Position().StoreID
	var v adminDeleteVerdict
	if err := s.j.View(ctx, func(tx *journal.Tx) error {
		var err error
		v, err = s.adminDeleteCheck(tx, storeID, r)
		return err
	}); err != nil {
		return AdminDeleteResult{}, fmt.Errorf("placement delete: %w", err)
	}
	if v.decided {
		return s.adminDeleteDecided(ctx, r, v)
	}
	// The running check, under the VM's lock, held through the commit: no
	// step of the VM runs meanwhile, and once the Delete is committed it
	// holds the VM's busy slot, so nothing can start the VM before the
	// Delete's own stop and kill steps run.
	holder, ok := s.exec.(executor.VMHolder)
	var release func()
	switch {
	case ok:
		var vmm bool
		var err error
		hctx, cancel := context.WithTimeout(ctx, AdminDeleteHoldWait)
		release, vmm, err = holder.HoldVM(hctx, r.VMUID)
		cancel()
		if err != nil {
			return AdminDeleteResult{}, fmt.Errorf("placement delete: hold the VM: %w", err)
		}
		defer release()
		if vmm && !r.AllowRunning && !guard.Off(guard.AdminDeleteRunning) {
			if err := s.recordVMRunning(ctx, r); err != nil {
				return AdminDeleteResult{}, fmt.Errorf("placement delete: record the refusal: %w", err)
			}
			return AdminDeleteResult{Outcome: AdminDeleteNotApplicable, Reason: ReasonVMRunning}, nil
		}
	case !guard.Off(guard.AdminDeleteVMHold):
		return AdminDeleteResult{}, fmt.Errorf("placement delete: %w", ErrNoVMHold)
	}
	return s.adminDeleteCommit(ctx, storeID, r)
}

// EventPlacementDeleteRefused is the stored audit event of a placement
// delete refused because a VMM of the VM is found and the approved request
// does not allow a running VM (ReasonVMRunning): an operator decision is
// due, so the refusal is kept durably with the request (actor
// recovery-request/<uid>), the op_id, the VM UID and the binding.
const EventPlacementDeleteRefused = "placement_delete_refused"

// recordVMRunning commits, under the store lock, the audit event of a
// placement delete refused vm_running, and nothing else: no operation
// record, no request index entry, no busy mark, no attempt mark. Its reason
// is "vm_running binding=<hex>"; it names no path and no address.
func (s *Store) recordVMRunning(ctx context.Context, r AdminDeleteRequest) error {
	if guard.Off(guard.AdminDeleteRunningAudited) {
		return nil
	}
	buf := s.newAuditBuf()
	s.mu.Lock()
	_, err := s.j.Update(ctx, func(tx *journal.Tx) error {
		return buf.write(tx, AuditEvent{Event: EventPlacementDeleteRefused, Ref: OpRef{EnrolmentID: r.Admin.EnrolmentID, OpID: r.OpID},
			VMUID: r.VMUID, Kind: providerv1.OperationKind_OPERATION_KIND_DELETE, Actor: recoveryActorPrefix + r.Admin.RequestUID,
			Reason: ReasonVMRunning + " binding=" + hex.EncodeToString(r.BindingID)})
	})
	s.mu.Unlock()
	s.settle(buf, err)
	return err
}

// adminDeleteReady is AdminDelete's readiness rule (row 1's start): done
// with the answer when the store cannot decide now.
func (s *Store) adminDeleteReady() (AdminDeleteResult, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch st, lost := s.j.State(); {
	case st == journal.StateLost:
		return AdminDeleteResult{}, true, fmt.Errorf("placement delete: %w", &journal.LostError{Reason: lost})
	case st != journal.StateReady || !s.ready || s.freezing.Load():
		return adminDeleteRefused(RefusalUnattested), true, nil
	}
	return AdminDeleteResult{}, false, nil
}

// adminDeleteDecided answers a placement delete decided without a commit: a
// refusal, or the known operation (adopted first when its verdict says so).
func (s *Store) adminDeleteDecided(ctx context.Context, r AdminDeleteRequest, v adminDeleteVerdict) (AdminDeleteResult, error) {
	if v.adopt {
		// v was read in a View without the store lock, so the activated
		// epoch in v.f may be stale by now. That is safe: adoptLocked reads
		// the record again under the lock and only raises its adopted epoch
		// (laterAdoption) to v.f's epoch, which, when stale, is below the
		// activated one and so never lets a step run (runsAtEpoch needs the
		// activated epoch itself); the operation then waits for a delivery
		// under the activated epoch, as any inherited operation does.
		s.mu.Lock()
		err := s.adoptLocked(ctx, opKey(r.Admin.EnrolmentID, r.OpID), v.f)
		s.mu.Unlock()
		if err != nil {
			return AdminDeleteResult{}, fmt.Errorf("placement delete: adopt: %w", err)
		}
	}
	ev := AuditEvent{Event: "known", Ref: OpRef{EnrolmentID: r.Admin.EnrolmentID, OpID: r.OpID}, VMUID: r.VMUID,
		Kind: providerv1.OperationKind_OPERATION_KIND_DELETE, Actor: recoveryActorPrefix + r.Admin.RequestUID, State: v.res.Op.State}
	if v.res.Outcome == AdminDeleteRefused {
		ev.Event, ev.Reason, ev.State = "refused", v.res.Refusal.String(), 0
	}
	s.emitNonStored(ev)
	return v.res, nil
}

// adminDeleteCheck runs AdminDelete's rows 1 to 4 in tx (storeID is this
// store's identifier).
func (s *Store) adminDeleteCheck(tx *journal.Tx, storeID [16]byte, r AdminDeleteRequest) (adminDeleteVerdict, error) {
	decided := func(res AdminDeleteResult) (adminDeleteVerdict, error) {
		return adminDeleteVerdict{res: res, decided: true}, nil
	}
	e, f, err := s.activeFencing(tx)
	switch {
	case err != nil:
		return adminDeleteVerdict{}, err
	case f == nil:
		return adminDeleteVerdict{}, ErrNotFencing
	case !bytes.Equal(e.GetEnrolmentId(), r.Admin.EnrolmentID):
		return adminDeleteVerdict{}, ErrEnrolmentNotActive
	case !bytes.Equal(r.Admin.StoreID, storeID[:]) && !guard.Off(guard.AdminDeletePrecondition):
		return adminDeleteVerdict{}, fencingRefused(ReasonPreconditionFailed)
	}
	if !guard.Off(guard.AdminDeleteGrantState) {
		if err := checkGrantAgainstState(f, &r.Admin.Epoch, r.Admin.Generation); err != nil {
			return adminDeleteVerdict{}, err
		}
	}
	if !guard.Off(guard.AdminDeleteSession) {
		a := s.attestation.Load()
		switch {
		case a == nil:
			return decided(adminDeleteRefused(RefusalUnattested))
		case !bytes.Equal(a.Session, r.Session):
			return decided(adminDeleteRefused(RefusalStaleAttestation))
		}
	}
	known := func(id *pb.OpIdentity, v OpView, rec *pb.OpRecord) (adminDeleteVerdict, error) {
		if !sameAdminIdentity(id, r) && !guard.Off(guard.AdminDeleteOpIDConflict) {
			return decided(adminDeleteRefused(RefusalOpIDConflict))
		}
		out := adminDeleteVerdict{res: AdminDeleteResult{Outcome: AdminDeleteKnown, Op: v}, decided: true, f: f}
		if rec != nil && (rec.GetState() == StateAccepted || rec.GetState() == StateExecuting) {
			out.adopt = !runsAtEpoch(rec, epochOf(f.GetHw()))
		}
		return out, nil
	}
	// The request index first: each approved request admits one operation
	// per enrolment.
	idx := &pb.AdminOp{}
	indexed, err := get(tx, bucketAdminOps, adminOpKey(r.Admin.EnrolmentID, r.Admin.RequestUID), idx)
	if err != nil {
		return adminDeleteVerdict{}, err
	}
	if indexed && !bytes.Equal(idx.GetOpId(), r.OpID) && !guard.Off(guard.AdminDeleteReplay) {
		return adminDeleteVerdict{}, fencingRefused(ReasonRequestConsumed)
	}
	if slices.Contains(f.GetConsumedRequestUids(), r.Admin.RequestUID) && !guard.Off(guard.AdminDeleteConsumedJournal) {
		// The uid of a request another administrative action executed.
		return adminDeleteVerdict{}, fencingRefused(ReasonRequestConsumed)
	}
	key := opKey(r.Admin.EnrolmentID, r.OpID)
	t := &pb.Tombstone{}
	tomb, err := get(tx, bucketTombstones, key, t)
	if err != nil {
		return adminDeleteVerdict{}, err
	}
	if tomb {
		return known(t.GetIdentity(), viewOfTombstone(t), nil)
	}
	rec := &pb.OpRecord{}
	found, err := get(tx, bucketOps, key, rec)
	if err != nil {
		return adminDeleteVerdict{}, err
	}
	if found {
		if rec.GetAdminRequestUid() != r.Admin.RequestUID && !guard.Off(guard.AdminDeleteOpIDConflict) {
			// An op_id another request (or the VM controller) holds.
			return decided(adminDeleteRefused(RefusalOpIDConflict))
		}
		return known(rec.GetIdentity(), viewOfRecord(rec), rec)
	}
	if indexed && bytes.Equal(idx.GetOpId(), r.OpID) {
		// The index names this op_id, and the store holds neither its
		// record nor its tombstone (written in the same commit, and kept
		// for the enrolment's life): never admitted again.
		return adminDeleteVerdict{}, fencingRefused(ReasonRequestConsumed)
	}
	if !guard.Off(guard.AdminDeleteIndexBound) {
		full, err := adminOpsFull(tx, r.Admin.EnrolmentID, s.maxAdminOps())
		if err != nil {
			return adminDeleteVerdict{}, err
		}
		if full {
			return adminDeleteVerdict{}, fencingRefused(ReasonRequestJournalFull)
		}
	}
	vm := &pb.VMRecord{}
	hasVM, err := get(tx, bucketVMs, []byte(r.VMUID), vm)
	if err != nil {
		return adminDeleteVerdict{}, err
	}
	switch {
	case !hasVM && !guard.Off(guard.AdminDeleteVMOwned):
		return decided(adminDeleteRefused(RefusalVMNotOwned))
	case hasVM && !bytes.Equal(vm.GetBindingId(), r.BindingID) && !guard.Off(guard.AdminDeleteBinding):
		return decided(adminDeleteRefused(RefusalVMBindingStale))
	case vm.GetProviderUid() != "" && vm.GetProviderUid() != r.ProviderUID && !guard.Off(guard.AdminDeleteProvider):
		return decided(adminDeleteRefused(RefusalProviderMismatch))
	}
	if len(vm.GetBusyOpId()) > 0 && !guard.Off(guard.AdminDeleteBusy) {
		released, err := busySettledForAdminDelete(tx, vm)
		if err != nil {
			return adminDeleteVerdict{}, err
		}
		if !released {
			return decided(adminDeleteRefused(RefusalVMBusy))
		}
	}
	mark := &pb.AttemptMark{}
	if _, err := get(tx, bucketAttempts, attemptKey(r.Admin.EnrolmentID, r.VMUID, int32(providerv1.OperationKind_OPERATION_KIND_DELETE)), mark); err != nil {
		return adminDeleteVerdict{}, err
	}
	return adminDeleteVerdict{attempt: mark.GetAttempt() + 1, f: f}, nil
}

// errAdminOpsFull stops the count of a full request index.
var errAdminOpsFull = errors.New("request index full")

// adminOpsFull reports whether enrolment's request index holds bound
// entries already.
func adminOpsFull(tx *journal.Tx, enrolment []byte, bound int) (bool, error) {
	n := 0
	err := tx.ForEach(bucketAdminOps, enrolment, func(_, _ []byte) error {
		if n++; n >= bound {
			return errAdminOpsFull
		}
		return nil
	})
	if errors.Is(err, errAdminOpsFull) {
		return true, nil
	}
	return false, err
}

// adminDeleteCommit is AdminDelete's row 7: under the store lock (the
// caller holds the VM lock), the size, state filesystem and backlog bounds, then rows 1 to 4
// again in the commit's transaction, and the commit.
func (s *Store) adminDeleteCommit(ctx context.Context, storeID [16]byte, r AdminDeleteRequest) (AdminDeleteResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch st, _ := s.j.State(); {
	case st == journal.StateLost:
		return adminDeleteRefused(RefusalQuarantined), nil
	case st != journal.StateReady || !s.ready || s.freezing.Load():
		return adminDeleteRefused(RefusalUnattested), nil
	}
	if s.j.LiveSize() > s.opts.MaxStoreBytes && !guard.Off(guard.AdminDeleteStoreFull) {
		return adminDeleteRefused(RefusalStoreFull), nil
	}
	if rf := s.stateDiskRefusalLocked(); rf != RefusalNone && !guard.Off(guard.StateDiskAdminDelete) {
		return adminDeleteRefused(rf), nil
	}
	if !s.admitBacklogLocked(nil) {
		return adminDeleteRefused(RefusalLedgerBehind), nil
	}
	if err := s.j.CrashPoint(PointBeforeAccept); err != nil {
		return AdminDeleteResult{}, fmt.Errorf("placement delete: %w", err)
	}
	buf := s.newAuditBuf()
	var res AdminDeleteResult
	var rec *pb.OpRecord
	var early *adminDeleteVerdict
	_, err := s.j.Update(ctx, func(tx *journal.Tx) error {
		v, err := s.adminDeleteCheck(tx, storeID, r)
		if err != nil {
			return err
		}
		if guard.Off(guard.AdminDeleteRecheck) {
			if v.attempt == 0 {
				v.attempt = 1
			}
			v.decided = false
		}
		if v.decided {
			early = &v
			return nil
		}
		key := opKey(r.Admin.EnrolmentID, r.OpID)
		rec = &pb.OpRecord{Identity: r.identity(v.attempt), State: StateAccepted, AcceptedSeq: tx.Seq(),
			AcceptedEpoch: proto.CloneOf(v.f.GetHw()), AdminRequestUid: r.Admin.RequestUID}
		if err := put(tx, bucketOps, key, rec); err != nil {
			return err
		}
		vm := &pb.VMRecord{}
		if _, err := get(tx, bucketVMs, []byte(r.VMUID), vm); err != nil {
			return err
		}
		vm.BusyOpId, vm.BusyEnrolmentId = bytes.Clone(r.OpID), bytes.Clone(r.Admin.EnrolmentID)
		if err := put(tx, bucketVMs, []byte(r.VMUID), vm); err != nil {
			return err
		}
		mk := attemptKey(r.Admin.EnrolmentID, r.VMUID, int32(providerv1.OperationKind_OPERATION_KIND_DELETE))
		if err := put(tx, bucketAttempts, mk, &pb.AttemptMark{Attempt: v.attempt}); err != nil {
			return err
		}
		if !guard.Off(guard.AdminDeleteIndexed) {
			if err := put(tx, bucketAdminOps, adminOpKey(r.Admin.EnrolmentID, r.Admin.RequestUID), &pb.AdminOp{OpId: bytes.Clone(r.OpID)}); err != nil {
				return err
			}
		}
		return buf.write(tx, AuditEvent{Event: "accepted", Ref: OpRef{EnrolmentID: r.Admin.EnrolmentID, OpID: r.OpID}, VMUID: r.VMUID,
			Kind: providerv1.OperationKind_OPERATION_KIND_DELETE, Actor: recoveryActorPrefix + r.Admin.RequestUID, Reason: ReasonPlacementDelete,
			State: StateAccepted})
	})
	s.settle(buf, err)
	if err != nil {
		return AdminDeleteResult{}, fmt.Errorf("placement delete: record operation: %w", err)
	}
	if early != nil {
		// Something changed since the first read: the answer is the new
		// one (a known operation is not adopted here; its next delivery
		// does that).
		return early.res, nil
	}
	res = AdminDeleteResult{Outcome: AdminDeleteAccepted, Op: viewOfRecord(rec)}
	if s.opts.LedgerGate {
		s.parkAcceptedLocked(runKey(OpRef{EnrolmentID: r.Admin.EnrolmentID, OpID: r.OpID}), rec.GetAcceptedSeq(), nil)
	}
	return res, nil
}

// requestConsumedIf is REQUEST_CONSUMED when indexed, nil otherwise.
func requestConsumedIf(indexed bool) error {
	if indexed {
		return fencingRefused(ReasonRequestConsumed)
	}
	return nil
}

// requestIndexed reports whether the request index of enrolment holds uid:
// a placement delete executed that request, so no other administrative
// action executes it.
func requestIndexed(tx *journal.Tx, enrolment []byte, uid string) (bool, error) {
	if guard.Off(guard.AdminRequestIndexReserved) {
		return false, nil
	}
	return has(tx, bucketAdminOps, adminOpKey(enrolment, uid))
}

// busySettledForAdminDelete reports whether vm's busy mark lets a placement
// delete in: the busy operation released its VM for a Delete
// (busyReleased), or it is over with a dirty failure of any reason (a
// FAILED_DIRTY tombstone). Such an operation is terminal: no step of it runs
// any more and nothing re-runs it, so the placement delete (an approved
// recovery request, under the same authorisation and approvals as an
// operation_release) is the documented way to remove what it began. An
// operation without a tombstone (accepted, executing or held OUTCOME_UNKNOWN)
// still holds the VM.
func busySettledForAdminDelete(tx *journal.Tx, vm *pb.VMRecord) (bool, error) {
	released, err := busyReleased(tx, vm, providerv1.OperationKind_OPERATION_KIND_DELETE)
	if err != nil || released || guard.Off(guard.AdminDeleteSettlesDirty) {
		return released, err
	}
	t := &pb.Tombstone{}
	ok, err := get(tx, bucketTombstones, opKey(vm.GetBusyEnrolmentId(), vm.GetBusyOpId()), t)
	if err != nil {
		return false, err
	}
	return ok && t.GetState() == StateFailedDirty, nil
}
