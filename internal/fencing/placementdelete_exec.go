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

// The placement delete executor carries out approved placement_delete
// requests (development builds with the fencing authority only): the host
// deletes one placement whose VirtualMachine is gone by running its own,
// unchanged Delete plan, as one operation whose op_id the manager minted and
// recorded in the authority log before anything was sent.
//
// Order, the authority log first:
//
//  1. Approved: every check of the placement delete evaluator runs again
//     (the Host and the Provider, the Provider not held, the VirtualMachine
//     gone by name and by uid read uncached, the host's fresh, verified
//     answer about the placement and its residue report, the owner, the
//     busy mark and whenRunning against the VMM the host reports); only
//     then is the request consumed (request_consumed, under the Provider's
//     evaluation lock).
//  2. Executing, no record yet: the same checks run again, then the manager
//     mints the op_id and writes the per-host host_action record
//     (placement_delete: the VM uid, the binding, the op_id, whether a
//     running VM may be stopped, the owner the request names, the digest and
//     the signing enrolment of the answer about the placement and of the
//     residue answer, and their evidence digest), under the enrolment and
//     the store that signed the evidence. The first record of the request
//     and host is the one the request follows: a second op_id is never
//     minted for it.
//  3. Each pass asks the host about the op_id first (TaskStatus, a signed
//     operation answer). An operation the host records under that op_id
//     must be exactly the record's: its enrolment, a Delete, the VM uid, the
//     binding, and an intent digest equal to the digest of the record's
//     body (the host records it so for a placement delete); anything else is
//     a final failure. While the host records no operation, and only before
//     the request's notAfter, every check runs again immediately before the
//     administrative grant is delivered (the evidence must be signed under
//     the record's enrolment and store), and the grant names the record.
//     The host decides the running check itself under the VM's lock.
//  4. Completed only when the host signs the operation COMPLETED and then
//     signs the placement DELETED with its tombstone's delete_op_id equal to
//     the record's op_id; the finished record (completed) is written, then
//     the status. The host's VM tombstone is then the proof a claim_release
//     of the VM's Orphaned claims needs; the claims are not released here.
//  5. A refusal the host repeats whenever the grant is sent (vm_running,
//     VM_NOT_OWNED, VM_BINDING_STALE, PROVIDER_MISMATCH, VM_BUSY, another
//     store, a full request index, grant_invalid, an agent that does not
//     serve placement deletes), an operation that failed or is held
//     OutcomeUnknown, or no admitted operation by notAfter ends the request
//     Failed, with the finished record (not completed) first. A
//     REQUEST_CONSUMED or OP_ID_CONFLICT is final only when the host does
//     not record the record's operation (after a new authority generation
//     the record's digest changes, and the host keeps the operation it
//     admitted). A host that cannot be reached, or refuses for a reason that
//     passes (not attested, another epoch, ledger behind), is retried until
//     notAfter.
//
// After a restart nothing is trusted from status: the consumption, the
// record (with its op_id) and the finished record are read from the log, and
// the host is asked about the op_id again before anything is sent.

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infrav1alpha1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1alpha1"
	"github.com/projectbeskar/virtrigaud/internal/operation"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// Placement delete execution reasons (the Execution condition).
const (
	// ReasonPlacementDeleted: the host signed the placement DELETED by the
	// request's Delete.
	ReasonPlacementDeleted = "PlacementDeleted"
)

// Events of a placement delete on its request.
const (
	// EventPlacementDeleteAccepted: the host admitted the request's Delete.
	EventPlacementDeleteAccepted = "PlacementDeleteAccepted"
	// EventPlacementDeleted: the host deleted the placement.
	EventPlacementDeleted = "PlacementDeleted"
	// EventPlacementDeleteRefused: the host refused the request's Delete for
	// good.
	EventPlacementDeleteRefused = "PlacementDeleteRefused"
)

// Pacing of a placement delete.
const (
	// placementDeleteExecRequeue is how soon an executing placement delete
	// is evaluated again.
	placementDeleteExecRequeue = 15 * time.Second
	// placementDeleteSendMin is the first wait after a delivery that did not
	// admit the Delete; each further one doubles it.
	placementDeleteSendMin = 15 * time.Second
	// placementDeleteSendMax bounds that wait.
	placementDeleteSendMax = 5 * time.Minute
	// placementDeleteRedeliver is how often a Delete the host records as
	// running is delivered again (ALREADY_APPLIED; a host that changed its
	// activated epoch since adopts it).
	placementDeleteRedeliver = 2 * time.Minute
	// placementDeleteStranded is how long the host must have signed a Delete
	// unfinished and not taken over, after the request's notAfter, before the
	// request ends. A new manager term stops the next step of an operation,
	// not one that is running: this is the per-host agent's deadline of one
	// step of a Delete (15 minutes) and a margin.
	placementDeleteStranded = 20 * time.Minute
)

// Refusal reasons of a host that it repeats whenever the grant is sent: the
// request fails for good.
var placementFinalRefusals = map[string]bool{
	"VM_NOT_OWNED":         true,
	"VM_BINDING_STALE":     true,
	"PROVIDER_MISMATCH":    true,
	"VM_BUSY":              true,
	"PRECONDITION_FAILED":  true,
	"REQUEST_JOURNAL_FULL": true,
	"grant_invalid":        true,
	"enrolment_not_active": true,
}

// Refusal reasons a host answers when the request's uid or op_id is taken:
// final unless the host records the record's operation.
var placementTakenRefusals = map[string]bool{
	"REQUEST_CONSUMED": true,
	"OP_ID_CONFLICT":   true,
}

// PlacementReasonVMRunning is the host's reason for not applying a
// placement delete whose VMM it finds while the request does not allow a
// running VM (whenRunning: Refuse).
const PlacementReasonVMRunning = "vm_running"

// ErrPlacementDeleteNotReady reports a delivery that sent nothing because
// the host cannot be sent a placement delete now (not in fencing mode, an
// agent API version below the one that admits placement deletes, the term's
// epoch not activated, no attested session): retried until notAfter.
var ErrPlacementDeleteNotReady = errors.New("the host cannot be sent a placement delete now")

// ErrPlacementDeleteUnsupported reports a host whose agent answered the
// administrative call Unimplemented although it advertises the agent API
// version that admits placement deletes (a release build): final.
var ErrPlacementDeleteUnsupported = errors.New("the host's agent does not serve placement deletes")

// PlacementOperationQuery asks a host about one operation by op_id.
type PlacementOperationQuery struct {
	// Provider is the target Provider.
	Provider ProviderRef
	// HostID is the placement's host.
	HostID string
	// OpID is the record's op_id; EnrolmentID the record's enrolment.
	OpID        []byte
	EnrolmentID []byte
}

// PlacementOperationAnswer is what a host signed about one operation, as
// the manager verified it.
type PlacementOperationAnswer struct {
	// Verified is set only for an answer that verified from a READY agent.
	Verified bool
	// HostID is the host that signed it; EnrolmentID its signing enrolment.
	HostID      string
	EnrolmentID []byte
	// OpID and OpEnrolmentID are the operation asked about, echoed.
	OpID          []byte
	OpEnrolmentID []byte
	// State is what the host records for the operation.
	State providerv1.OperationRecordState
	// Kind, VMUID, BindingID and IntentDigest are the recorded identity
	// (unset for NO_RECORD and UNKNOWN_TO_AGENT).
	Kind         providerv1.OperationKind
	VMUID        string
	BindingID    []byte
	IntentDigest []byte
	// OutcomeReason qualifies State.
	OutcomeReason string
	// Attempt is the recorded attempt number (0 for NO_RECORD and
	// UNKNOWN_TO_AGENT).
	Attempt uint64
	// StoreID is the 16-byte operation store the answer's chain position
	// names.
	StoreID []byte
	// AnswerDigest is the SHA-256 of the signed answer (the verified
	// SignedBlob), so a record can name the exact statement it relied on.
	AnswerDigest []byte
	// VerifiedAt is the manager's clock when the answer verified.
	VerifiedAt time.Time
}

// PlacementDeleteOrder is one delivery of a placement delete's
// administrative grant.
type PlacementDeleteOrder struct {
	// Provider is the target Provider; HostID the placement's host.
	Provider ProviderRef
	HostID   string
	// RequestUID and SpecDigest (32 bytes) name the request.
	RequestUID string
	SpecDigest []byte
	// EnrolmentID and StoreID are the record's.
	EnrolmentID []byte
	StoreID     []byte
	// Epoch is the term's epoch, which the host must have activated; EALSeq
	// the log head's sequence number at or after the record.
	Epoch  operation.Epoch
	EALSeq uint64
	// Record is the stored SignedBlob of the host's record.
	Record []byte
	// OpID, VMUID and BindingID are the record's.
	OpID      []byte
	VMUID     string
	BindingID []byte
}

// PlacementDeleteDelivery is the host's verified answer to a delivery.
type PlacementDeleteDelivery struct {
	// Outcome and Reason are the answer's.
	Outcome providerv1.AuthorityOutcome
	Reason  string
	// OpID and OpState are the operation the answer names.
	OpID    []byte
	OpState providerv1.OperationRecordState
}

// PlacementDeleteHost is the host side of a placement delete (implemented
// by the manager's host attestation driver): the evidence, the signed
// answer about the request's operation, and the delivery.
type PlacementDeleteHost interface {
	PlacementProver
	StoppedOperationProver
	// OperationAnswer asks q.HostID, now, about the operation q names. An
	// error (or an answer that is not Verified) is no answer.
	OperationAnswer(ctx context.Context, q PlacementOperationQuery) (PlacementOperationAnswer, error)
	// DeliverPlacementDelete delivers the administrative grant o names to a
	// host in fencing mode whose agent admits placement deletes, at the
	// epoch it activated and in its current attestation session, and
	// returns its verified answer. ErrPlacementDeleteNotReady: nothing was
	// sent; ErrPlacementDeleteUnsupported: the agent refused the call as
	// unknown; any other error: no verified answer.
	DeliverPlacementDelete(ctx context.Context, o PlacementDeleteOrder) (PlacementDeleteDelivery, error)
}

// PlacementDeleteExecutor carries out approved placement_delete requests
// (see the comment at the top of this file).
type PlacementDeleteExecutor struct {
	// HostActions consumes requests (its authority, record reader,
	// APIService settling and evaluation lock). Required.
	HostActions *HostActionExecutor
	// Evaluator runs the evaluation checks. Required; its Prover is the
	// host side's evidence.
	Evaluator *PlacementDeleteEvaluator
	// Host is the host side. Required.
	Host PlacementDeleteHost
	// Now is the wall clock (default time.Now).
	Now func() time.Time

	mu    sync.Mutex
	sends map[string]*placementSend
	// live are the unfinished Deletes (op_id, hex) of the requests this
	// executor follows.
	live map[string]liveDelete
	// stranded is when each request's Delete was first found stopped after
	// the request's notAfter, by request uid.
	stranded map[string]time.Time
}

// placementSend paces the deliveries of one request (in memory only: a
// restarted manager may deliver once at once).
type placementSend struct {
	at      time.Time
	backoff time.Duration
}

// check refuses an incomplete executor.
func (x *PlacementDeleteExecutor) check() error {
	if x.HostActions == nil || x.HostActions.Authority == nil || x.HostActions.Records == nil || x.Evaluator == nil || x.Host == nil {
		return errors.New("placement delete executor: the host action executor, the evaluator and the host side are required")
	}
	return x.Evaluator.check()
}

// now reads the clock.
func (x *PlacementDeleteExecutor) now() time.Time {
	if x.Now != nil {
		return x.Now()
	}
	return time.Now()
}

// placementExecPass is one evaluation of a placement_delete request.
type placementExecPass struct {
	hostActionPass
	t placementTarget
}

// Run carries the placement_delete request fr as far as it can now and
// returns its evaluated status.
func (x *PlacementDeleteExecutor) Run(ctx context.Context, r *RecoveryReconciler, fr *infrav1alpha1.FencingRecoveryRequest) RecoveryEvaluation {
	ha := x.HostActions
	p := &placementExecPass{hostActionPass: hostActionPass{x: ha, r: r, fr: fr}}
	digest, err := SpecDigest(fr.Spec)
	if err != nil {
		return r.Evaluate(ctx, fr)
	}
	ha.noteAPIService(ctx, r.APIReader)
	hist, err := ha.Authority.RecoveryHistory(ctx, fr.Spec.ProviderUID)
	if err != nil {
		if fr.Status.Phase == infrav1alpha1.PhaseExecuting {
			p.st = *fr.Status.DeepCopy()
			return p.transient(infrav1alpha1.PhaseExecuting, err)
		}
		return r.Evaluate(ctx, fr)
	}
	if hist.Consumed[string(fr.UID)] {
		p.st = *fr.Status.DeepCopy()
		if spec, ok := hist.ConsumedSpec[string(fr.UID)]; ok && spec != digest {
			return p.out(infrav1alpha1.PhaseFailed, metav1.ConditionFalse, ReasonExecutionFailed,
				"the authority log consumed this request with another spec", 0)
		}
		p.st.ObservedGeneration, p.st.SpecDigest = fr.Generation, digest
		completed, finished, err := ha.Authority.HostActionFinished(ctx, fr.Spec.ProviderUID, string(fr.UID))
		switch {
		case err != nil:
			return p.transient(infrav1alpha1.PhaseExecuting, err)
		case finished && !mutationOff(guardPlacementExecFinished):
			// The log ended the request: it is never acted on again.
			x.forget(string(fr.UID))
			if completed {
				return p.out(infrav1alpha1.PhaseCompleted, metav1.ConditionTrue, ReasonPlacementDeleted,
					"the authority log records that the host deleted the placement", 0)
			}
			return p.out(infrav1alpha1.PhaseFailed, metav1.ConditionFalse, ReasonHostActionFailed,
				"the authority log records that the placement was not deleted", 0)
		}
		return x.execute(ctx, p, digest)
	}
	// Every evaluation check, immediately before the request is consumed.
	ev := x.Evaluator.evaluate(ctx, r, fr)
	if ev.Status.Phase != infrav1alpha1.PhaseApproved || ev.Transient != nil {
		return ev
	}
	if c := findCondition(ev.Status.Conditions, RecoveryConditionExecution); c == nil || c.Reason != ReasonPlacementDeletePending {
		return ev
	}
	p.st = ev.Status
	settle, consumed, cev, err := ha.consume(ctx, r, fr)
	switch {
	case err != nil:
		return p.transient(infrav1alpha1.PhaseApproved, err)
	case settle > 0:
		return p.out(infrav1alpha1.PhaseApproved, metav1.ConditionFalse, ReasonAPIServiceSettling,
			"waiting for the v1alpha1 APIService to stay unchanged for the settle interval", settle)
	case !consumed:
		return cev
	}
	p.st = cev.Status
	return x.execute(ctx, p, digest)
}

// findCondition is the condition of type t in cs (nil when none).
func findCondition(cs []metav1.Condition, t string) *metav1.Condition {
	for i := range cs {
		if cs[i].Type == t {
			return &cs[i]
		}
	}
	return nil
}

// execute carries a consumed request on (see the file comment).
func (x *PlacementDeleteExecutor) execute(ctx context.Context, p *placementExecPass, digest string) RecoveryEvaluation {
	fr, ha := p.fr, x.HostActions
	t, invalid := placementTargetOf(fr)
	if invalid != "" {
		return x.finish(ctx, p, digest, false, ReasonPreconditionFailed, invalid)
	}
	p.t = t
	recs, err := ha.Authority.HostActionRecords(ctx, t.provider.UID, string(fr.UID))
	if err != nil {
		return p.transient(infrav1alpha1.PhaseExecuting, err)
	}
	rec, recorded := recs[t.host]
	if recorded {
		pd := rec.HostAction.PlacementDelete
		if pd == nil || pd.VMUID != t.vm.UID || !bytes.Equal(pd.BindingID, t.bindingID) || pd.AllowRunning != t.stop {
			return x.finish(ctx, p, digest, false, ReasonExecutionFailed, "the authority log's record of this request names another "+
				"placement")
		}
	} else {
		var ev *RecoveryEvaluation
		rec, ev = x.record(ctx, p, digest)
		if ev != nil {
			return *ev
		}
	}
	return x.follow(ctx, p, digest, rec)
}

// record writes the host's record (step 2): the checks run again first;
// the op_id is minted here, once. It returns the record, or the evaluation
// when there is none.
func (x *PlacementDeleteExecutor) record(ctx context.Context, p *placementExecPass, digest string) (LogRecord, *RecoveryEvaluation) {
	fr, t := p.fr, p.t
	if !x.now().Before(fr.Spec.NotAfter.Time) {
		ev := x.finish(ctx, p, digest, false, ReasonHostActionFailed, "the request's notAfter passed before its Delete was recorded; "+
			"nothing was sent to the host")
		return LogRecord{}, &ev
	}
	v, e, err := x.Evaluator.judge(ctx, fr, t, nil)
	if err != nil {
		ev := p.transient(infrav1alpha1.PhaseExecuting, err)
		return LogRecord{}, &ev
	}
	if v.reason != ReasonPlacementDeletePending && !mutationOff(guardPlacementExecRecheckBeforeRecord) {
		ev := x.notNow(ctx, p, digest, v, "nothing was recorded or sent")
		return LogRecord{}, &ev
	}
	op := make([]byte, recordIDLen)
	if _, err := rand.Read(op); err != nil {
		ev := p.transient(infrav1alpha1.PhaseExecuting, fmt.Errorf("draw the op_id: %w", err))
		return LogRecord{}, &ev
	}
	approvals, ev := x.recordApprovals(ctx, p, digest)
	if ev != nil {
		return LogRecord{}, ev
	}
	a, res := e.answer, e.residue
	var notAfter int64
	if len(approvals) != 0 {
		notAfter = fr.Spec.NotAfter.Unix()
	}
	pd := &PlacementDeleteRecord{Approvals: approvals, RequestNotAfter: notAfter, VMUID: t.vm.UID, BindingID: bytes.Clone(t.bindingID), OpID: op, AllowRunning: t.stop,
		OwnerNamespace: t.vm.Namespace, OwnerName: t.vm.Name, PlacementAnswerDigest: bytes.Clone(a.AnswerDigest),
		PlacementEnrolmentID: bytes.Clone(a.EnrolmentID), ResidueAnswerDigest: bytes.Clone(res.AnswerDigest),
		ResidueEnrolmentID: bytes.Clone(res.EnrolmentID), ReleasedOpID: nilIfEmpty(e.released),
		ReleasedAnswerDigest: nilIfEmpty(e.releasedDigest)}
	pd.EvidenceDigest = PlacementEvidenceDigest(pd.PlacementAnswerDigest, pd.ResidueAnswerDigest)
	rec, err := x.HostActions.Authority.AppendHostAction(ctx, t.provider.UID, LogRecord{HostID: t.host,
		EnrolmentID: hex.EncodeToString(a.EnrolmentID), HostAction: &HostActionRecord{Action: HostActionPlacementDelete,
			RequestUID: string(fr.UID), SpecDigest: digest, StoreID: hex.EncodeToString(a.StoreID), PlacementDelete: pd}})
	if err != nil {
		ev := p.transient(infrav1alpha1.PhaseExecuting, fmt.Errorf("write the placement delete record: %w", err))
		return LogRecord{}, &ev
	}
	if rec.HostAction == nil || rec.HostAction.PlacementDelete == nil {
		ev := x.finish(ctx, p, digest, false, ReasonExecutionFailed, "the authority log's record of this request names no placement")
		return LogRecord{}, &ev
	}
	ctrl.LoggerFrom(ctx).Info("Placement delete recorded in the authority log", "requestUID", fr.UID, "host", t.host,
		"vmUID", t.vm.UID, "binding", hex.EncodeToString(t.bindingID), "opID", hex.EncodeToString(rec.HostAction.PlacementDelete.OpID),
		"evidenceSHA256", hex.EncodeToString(rec.HostAction.PlacementDelete.EvidenceDigest))
	return rec, nil
}

// recordApprovals is, under the regulated profile, the approver list the
// placement delete record carries for the host to verify: the request's
// request_consumed record's, read from the authority log (never from the
// request or its status). A log whose request_consumed record no longer
// shows the list (a checkpoint after it) ends the request Failed: nothing
// is recorded or sent. In the standard profile the record carries none.
func (x *PlacementDeleteExecutor) recordApprovals(ctx context.Context, p *placementExecPass, digest string) ([]LogApproval,
	*RecoveryEvaluation) {
	if p.r.Profile != RecoveryProfileRegulated || mutationOff(guardPlacementRecordApprovals) {
		return nil, nil
	}
	hist, err := x.HostActions.Authority.RecoveryHistory(ctx, p.t.provider.UID)
	if err != nil {
		ev := p.transient(infrav1alpha1.PhaseExecuting, err)
		return nil, &ev
	}
	as := hist.ConsumedApprovals[string(p.fr.UID)]
	if len(as) < 1+RequiredApprovers(p.r.Profile, p.fr.Spec.Action) || hist.ConsumedSpec[string(p.fr.UID)] != digest {
		ev := x.finish(ctx, p, digest, false, ReasonExecutionFailed, "the authority log no longer shows the request's consumed "+
			"approver list; nothing was recorded or sent")
		return nil, &ev
	}
	return as, nil
}

// notNow is the evaluation of a check that does not pass now: a final
// verdict ends the request Failed, any other keeps it Executing (until
// notAfter, which ends it Failed).
func (x *PlacementDeleteExecutor) notNow(ctx context.Context, p *placementExecPass, digest string, v placementVerdict,
	what string) RecoveryEvaluation {
	switch {
	case v.final:
		return x.finish(ctx, p, digest, false, ReasonPreconditionFailed, v.msg+"; "+what)
	case !x.now().Before(p.fr.Spec.NotAfter.Time):
		return x.finish(ctx, p, digest, false, ReasonPreconditionFailed, "not by the request's notAfter: "+v.msg+"; "+what)
	}
	return x.pending(p, v.reason, v.msg+"; "+what+" yet")
}

// follow moves a recorded request on from the host's signed answer about
// its op_id (steps 3 to 5).
func (x *PlacementDeleteExecutor) follow(ctx context.Context, p *placementExecPass, digest string, rec LogRecord) RecoveryEvaluation {
	fr, t, pd := p.fr, p.t, rec.HostAction.PlacementDelete
	opHex := hex.EncodeToString(pd.OpID)
	enrolment, err := hex.DecodeString(rec.EnrolmentID)
	if err != nil {
		return x.finish(ctx, p, digest, false, ReasonExecutionFailed, "the record's enrolment does not decode")
	}
	blob, err := x.HostActions.Records.RecordBlob(ctx, t.provider.UID, rec.Position)
	if err != nil {
		if !x.now().Before(fr.Spec.NotAfter.Time) && !mutationOff(guardPlacementExecRecordUnreadable) {
			return x.finish(ctx, p, digest, false, ReasonHostActionFailed, fmt.Sprintf("the placement delete record could not be "+
				"read by the request's notAfter (%v); if the host admitted the Delete %s, it completes it on its own and then signs the "+
				"placement DELETED", err, opHex))
		}
		return p.transient(infrav1alpha1.PhaseExecuting, fmt.Errorf("read the placement delete record: %w", err))
	}
	_, recordDigest, err := operation.CeremonyRecordOf(blob)
	if err != nil {
		return x.finish(ctx, p, digest, false, ReasonExecutionFailed, "the stored placement delete record is not a signed record")
	}
	oa, err := x.Host.OperationAnswer(ctx, PlacementOperationQuery{Provider: t.provider, HostID: t.host, OpID: bytes.Clone(pd.OpID),
		EnrolmentID: bytes.Clone(enrolment)})
	if err != nil || !oa.Verified {
		why := "the host's answer about the Delete did not verify"
		if err != nil {
			why = "no signed answer of the host about the Delete: " + err.Error()
		}
		return x.unreachable(ctx, p, digest, opHex, why)
	}
	if why := judgePlacementOperation(oa, t, pd.OpID, enrolment, recordDigest); why != "" {
		return x.finish(ctx, p, digest, false, ReasonHostActionFailed, fmt.Sprintf("the Delete %s: %s; nothing more is sent", opHex, why))
	}
	if unfinishedState(oa.State) {
		x.follows(string(fr.UID), pd.OpID, fr.Spec.NotAfter.Time)
	}
	switch oa.State {
	case providerv1.OperationRecordState_OPERATION_RECORD_STATE_NO_RECORD:
		return x.deliver(ctx, p, digest, rec, blob, enrolment)
	case providerv1.OperationRecordState_OPERATION_RECORD_STATE_ACCEPTED, providerv1.OperationRecordState_OPERATION_RECORD_STATE_EXECUTING:
		if x.now().Before(fr.Spec.NotAfter.Time) && x.due(string(fr.UID), placementDeleteRedeliver) {
			x.redeliver(ctx, p, digest, rec, blob, enrolment)
		}
		return x.unfinished(ctx, p, digest, enrolment, pd.OpID, oa.State)
	case providerv1.OperationRecordState_OPERATION_RECORD_STATE_COMPLETED:
		return x.complete(ctx, p, digest, pd, enrolment)
	case providerv1.OperationRecordState_OPERATION_RECORD_STATE_OUTCOME_UNKNOWN:
		return x.refused(ctx, p, digest, fmt.Sprintf("the host holds the Delete %s with its outcome unknown (%s); it changes nothing "+
			"more on its own: settle it with operation_reinspect or operation_release naming that op_id and the placement "+
			"(parameters.operation.opID and bindingID: the VirtualMachine is gone)", opHex, oa.OutcomeReason))
	case providerv1.OperationRecordState_OPERATION_RECORD_STATE_UNKNOWN_TO_AGENT:
		return x.refused(ctx, p, digest, fmt.Sprintf("the host does not know the enrolment the Delete %s was recorded under (it was "+
			"enrolled again); file a new request", opHex))
	}
	return x.refused(ctx, p, digest, fmt.Sprintf("the Delete %s ended %s (%s); the placement is not deleted", opHex,
		stateName(oa.State), oa.OutcomeReason))
}

// stateName is a record state without its prefix.
func stateName(s providerv1.OperationRecordState) string {
	const prefix = "OPERATION_RECORD_STATE_"
	n := s.String()
	if len(n) > len(prefix) && n[:len(prefix)] == prefix {
		return n[len(prefix):]
	}
	return n
}

// judgePlacementOperation says why the host's verified answer oa about the
// op_id op does not name the record's operation ("" when it does, or when
// the host records nothing under it): from t's host, under enrolment, about
// op of enrolment, and, for an operation the host records, a Delete of t's
// VM uid and binding whose intent digest is the record's digest.
func judgePlacementOperation(oa PlacementOperationAnswer, t placementTarget, op, enrolment, recordDigest []byte) string {
	switch {
	case oa.HostID != t.host:
		return "the answer is not from the request's host"
	case !bytes.Equal(oa.OpID, op) || !bytes.Equal(oa.OpEnrolmentID, enrolment):
		return "the answer is about another operation"
	case !bytes.Equal(oa.EnrolmentID, enrolment) && !mutationOff(guardPlacementExecSameEnrolment):
		return "the host was enrolled again since the record"
	}
	switch oa.State {
	case providerv1.OperationRecordState_OPERATION_RECORD_STATE_NO_RECORD,
		providerv1.OperationRecordState_OPERATION_RECORD_STATE_UNKNOWN_TO_AGENT:
		return ""
	}
	if mutationOff(guardPlacementExecOpBinding) {
		return ""
	}
	switch {
	case oa.Kind != providerv1.OperationKind_OPERATION_KIND_DELETE || oa.VMUID != t.vm.UID || !bytes.Equal(oa.BindingID, t.bindingID):
		return "the host records another operation under the op_id"
	case len(recordDigest) == 0 || subtle.ConstantTimeCompare(oa.IntentDigest, recordDigest) != 1:
		return "the host records the op_id with an intent digest that is not the record's"
	}
	return ""
}

// unreachable keeps the request Executing while the host cannot be asked,
// and ends it Failed at notAfter.
func (x *PlacementDeleteExecutor) unreachable(ctx context.Context, p *placementExecPass, digest, opHex, why string) RecoveryEvaluation {
	if !x.now().Before(p.fr.Spec.NotAfter.Time) && !mutationOff(guardPlacementExecNotAfter) {
		return x.finish(ctx, p, digest, false, ReasonHostActionFailed, fmt.Sprintf("the host could not be asked about the Delete %s by "+
			"the request's notAfter (%s); if the host admitted it, it completes it on its own and then signs the placement DELETED", opHex, why))
	}
	return x.pending(p, ReasonHostActionsPending, why)
}

// due reports whether a repeated delivery of request uid is due now, after
// a pause of at least every.
func (x *PlacementDeleteExecutor) due(uid string, every time.Duration) bool {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.sends == nil {
		x.sends = map[string]*placementSend{}
	}
	s := x.sends[uid]
	now := x.now()
	if s == nil {
		// The pause starts now (the Delete was just delivered, or this
		// process just started following it).
		x.sends[uid] = &placementSend{at: now.Add(every)}
		return false
	}
	if now.Before(s.at) {
		return false
	}
	s.at = now.Add(every)
	return true
}

// backOff delays the next delivery of request uid.
func (x *PlacementDeleteExecutor) backOff(uid string) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.sends == nil {
		x.sends = map[string]*placementSend{}
	}
	s := x.sends[uid]
	if s == nil {
		s = &placementSend{}
		x.sends[uid] = s
	}
	s.backoff = min(max(2*s.backoff, placementDeleteSendMin), placementDeleteSendMax)
	s.at = x.now().Add(s.backoff)
}

// sendDue reports whether a first delivery of request uid is due (not paced
// by an earlier one that did not admit it).
func (x *PlacementDeleteExecutor) sendDue(uid string) bool {
	x.mu.Lock()
	defer x.mu.Unlock()
	s := x.sends[uid]
	return s == nil || !x.now().Before(s.at)
}

// forget drops what is kept of a finished request.
func (x *PlacementDeleteExecutor) forget(uid string) {
	x.mu.Lock()
	defer x.mu.Unlock()
	delete(x.sends, uid)
	delete(x.stranded, uid)
	for op, l := range x.live {
		if l.uid == uid {
			delete(x.live, op)
		}
	}
}

// liveDelete is the unfinished Delete of a request the executor follows.
type liveDelete struct {
	// uid is the request; until its notAfter, up to which it delivers the
	// Delete again.
	uid   string
	until time.Time
}

// Delivers reports whether a request this executor follows still delivers
// its unfinished Delete op again, so that a new manager term takes it over.
func (x *PlacementDeleteExecutor) Delivers(op []byte) bool {
	x.mu.Lock()
	defer x.mu.Unlock()
	l, ok := x.live[hex.EncodeToString(op)]
	return ok && x.now().Before(l.until)
}

// follows records that request uid, with notAfter until, follows its Delete
// op, unfinished at the host.
func (x *PlacementDeleteExecutor) follows(uid string, op []byte, until time.Time) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.live == nil {
		x.live = map[string]liveDelete{}
	}
	x.live[hex.EncodeToString(op)] = liveDelete{uid: uid, until: until}
}

// strandedFor is how long request uid's Delete has been found stopped
// (stopped false: it is not, and the time starts again).
func (x *PlacementDeleteExecutor) strandedFor(uid string, stopped bool) time.Duration {
	x.mu.Lock()
	defer x.mu.Unlock()
	if !stopped {
		delete(x.stranded, uid)
		return 0
	}
	if x.stranded == nil {
		x.stranded = map[string]time.Time{}
	}
	since, ok := x.stranded[uid]
	if !ok {
		since = x.now()
		x.stranded[uid] = since
	}
	return x.now().Sub(since)
}

// recheck runs every check again immediately before a delivery (the
// record's op_id does not hold the placement against its own request). It
// returns ok when they pass with evidence signed under the record's
// enrolment and store, or the verdict that stops the delivery (err: the
// checks could not be made).
func (x *PlacementDeleteExecutor) recheck(ctx context.Context, p *placementExecPass, rec LogRecord, enrolment []byte) (placementVerdict,
	bool, error) {
	if mutationOff(guardPlacementExecRecheckBeforeSend) {
		return placementVerdict{}, true, nil
	}
	v, e, err := x.Evaluator.judge(ctx, p.fr, p.t, rec.HostAction.PlacementDelete.OpID)
	if err != nil || v.reason != ReasonPlacementDeletePending {
		return v, false, err
	}
	store, _ := hex.DecodeString(rec.HostAction.StoreID)
	if (!bytes.Equal(e.answer.EnrolmentID, enrolment) || !bytes.Equal(e.residue.EnrolmentID, enrolment) ||
		!bytes.Equal(e.answer.StoreID, store)) && !mutationOff(guardPlacementExecSameEnrolment) {
		return pdReject(ReasonPreconditionFailed, "the host's evidence is now signed under another enrolment or store than the "+
			"record's (file a new request)"), false, nil
	}
	return placementVerdict{}, true, nil
}

// order is the delivery of rec (whose stored blob is blob).
func (x *PlacementDeleteExecutor) order(ctx context.Context, p *placementExecPass, digest string, rec LogRecord, blob,
	enrolment []byte) (PlacementDeleteOrder, string) {
	st := x.HostActions.Authority.Evaluate(ctx, p.t.provider.UID)
	if st.Held || st.LogHead.Seq == 0 {
		return PlacementDeleteOrder{}, fmt.Sprintf("the Provider is held (%s)", st.Reason)
	}
	spec, err := hex.DecodeString(digest)
	if err != nil {
		return PlacementDeleteOrder{}, "the request's spec digest does not decode"
	}
	store, _ := hex.DecodeString(rec.HostAction.StoreID)
	pd := rec.HostAction.PlacementDelete
	return PlacementDeleteOrder{Provider: p.t.provider, HostID: p.t.host, RequestUID: string(p.fr.UID), SpecDigest: spec,
		EnrolmentID: bytes.Clone(enrolment), StoreID: store, Epoch: copyEpoch(st.Epoch), EALSeq: st.LogHead.Seq, Record: bytes.Clone(blob),
		OpID: bytes.Clone(pd.OpID), VMUID: pd.VMUID, BindingID: bytes.Clone(pd.BindingID)}, ""
}

// deliver sends the grant while the host records no operation under the
// op_id: never at or after notAfter, after every check passed again.
func (x *PlacementDeleteExecutor) deliver(ctx context.Context, p *placementExecPass, digest string, rec LogRecord, blob,
	enrolment []byte) RecoveryEvaluation {
	fr := p.fr
	opHex := hex.EncodeToString(rec.HostAction.PlacementDelete.OpID)
	if !x.now().Before(fr.Spec.NotAfter.Time) && !mutationOff(guardPlacementExecNotAfter) {
		return x.finish(ctx, p, digest, false, ReasonHostActionFailed, fmt.Sprintf("the host had not admitted the Delete %s by the "+
			"request's notAfter; nothing more is sent", opHex))
	}
	if !x.sendDue(string(fr.UID)) {
		return x.pending(p, ReasonHostActionsPending, fmt.Sprintf("the Delete %s is delivered again shortly", opHex))
	}
	v, ok, err := x.recheck(ctx, p, rec, enrolment)
	switch {
	case err != nil:
		return p.transient(infrav1alpha1.PhaseExecuting, err)
	case !ok:
		return x.notNow(ctx, p, digest, v, "nothing was sent")
	}
	o, why := x.order(ctx, p, digest, rec, blob, enrolment)
	if why != "" {
		return x.pending(p, ReasonHostActionsPending, why+"; nothing was sent")
	}
	if !x.beforeNotAfter(fr) {
		// The checks took the request past its notAfter.
		return x.finish(ctx, p, digest, false, ReasonHostActionFailed, fmt.Sprintf("the request's notAfter passed before the Delete "+
			"%s was sent; nothing was sent", opHex))
	}
	d, err := x.Host.DeliverPlacementDelete(ctx, o)
	return x.delivered(ctx, p, digest, rec, d, err)
}

// redeliver sends the grant again while the host records the Delete as
// running (paced), after every check passed again: the host answers
// ALREADY_APPLIED and adopts the Delete when its activated epoch changed
// since it admitted it. The answer decides nothing: the host's answer about
// the op_id does.
func (x *PlacementDeleteExecutor) redeliver(ctx context.Context, p *placementExecPass, digest string, rec LogRecord, blob,
	enrolment []byte) {
	if _, ok, err := x.recheck(ctx, p, rec, enrolment); err != nil || !ok {
		return
	}
	o, why := x.order(ctx, p, digest, rec, blob, enrolment)
	if why != "" || !x.beforeNotAfter(p.fr) {
		return
	}
	d, err := x.Host.DeliverPlacementDelete(ctx, o)
	ctrl.LoggerFrom(ctx).V(1).Info("Placement delete delivered again", "requestUID", p.fr.UID, "host", p.t.host,
		"outcome", d.Outcome.String(), "reason", d.Reason, "error", errString(err))
}

// beforeNotAfter reports whether fr's notAfter has not passed, read again
// immediately before a send (the checks before it ask the host and the API
// server, which takes time).
func (x *PlacementDeleteExecutor) beforeNotAfter(fr *infrav1alpha1.FencingRecoveryRequest) bool {
	return x.now().Before(fr.Spec.NotAfter.Time) || mutationOff(guardPlacementExecNotAfterAtSend)
}

// unfinished is the evaluation while the host has not finished the Delete
// op. Until notAfter it is delivered again, so that a new manager term
// adopts it. After notAfter nothing more is sent: the host still finishes a
// Delete that runs, and the request follows it. A new manager term stops the
// Delete's next step, but not one that is running, and no host answer tells
// the two apart; so the request ends Failed only once the host has signed the
// Delete unfinished, and not taken over, for longer than a step may take. It
// names the way out, instead of staying Executing for ever. The host decides
// anyway: it ends no operation that has a step running.
func (x *PlacementDeleteExecutor) unfinished(ctx context.Context, p *placementExecPass, digest string, enrolment, op []byte,
	state providerv1.OperationRecordState) RecoveryEvaluation {
	msg := fmt.Sprintf("the host runs the Delete %s (%s)", hex.EncodeToString(op), stateName(state))
	if x.now().Before(p.fr.Spec.NotAfter.Time) {
		return x.pending(p, ReasonHostActionsPending, msg)
	}
	stopped, _ := x.Host.OperationInherited(p.t.provider, p.t.host, enrolment, op)
	found := x.strandedFor(string(p.fr.UID), stopped)
	switch {
	case !stopped, mutationOff(guardPlacementStrandedEnds):
		return x.pending(p, ReasonHostActionsPending, msg+"; the request's notAfter has passed, so nothing more is sent")
	case found < placementDeleteStranded && !mutationOff(guardPlacementStrandedWaits):
		return x.pending(p, ReasonHostActionsPending, fmt.Sprintf("%s; a restart or change of the manager stopped it, and the request's "+
			"notAfter has passed, so nothing more is sent. The request ends %s after this was found, when a step that was still "+
			"running then has ended", msg, placementDeleteStranded))
	}
	return x.finish(ctx, p, digest, false, ReasonHostActionFailed, fmt.Sprintf("the Delete %s is %s at the host and starts no further "+
		"step: a restart or change of the manager stopped it, and the request's notAfter has passed, so it is not sent again. End it "+
		"with an operation_release that names opID %s and bindingID, then file a new placement_delete. If the host signs the "+
		"placement DELETED after all, only the claim_release is left", hex.EncodeToString(op), stateName(state), hex.EncodeToString(op)))
}

// errString is err's text ("" for nil).
func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// delivered judges the host's answer to a delivery.
func (x *PlacementDeleteExecutor) delivered(ctx context.Context, p *placementExecPass, digest string, rec LogRecord,
	d PlacementDeleteDelivery, err error) RecoveryEvaluation {
	fr, pd := p.fr, rec.HostAction.PlacementDelete
	opHex := hex.EncodeToString(pd.OpID)
	switch {
	case errors.Is(err, ErrPlacementDeleteUnsupported):
		return x.refused(ctx, p, digest, "the host's agent does not serve placement deletes (it answers the administrative call "+
			"Unimplemented); upgrade the agent to a development build of agent API 11 or later and file a new request")
	case errors.Is(err, ErrPlacementDeleteNotReady):
		x.backOff(string(fr.UID))
		return x.pending(p, ReasonHostActionsPending, err.Error()+"; nothing was sent")
	case err != nil:
		x.backOff(string(fr.UID))
		return x.pending(p, ReasonHostActionsPending, fmt.Sprintf("no verified answer to the Delete %s: %v", opHex, err))
	}
	named := len(d.OpID) == 0 || bytes.Equal(d.OpID, pd.OpID)
	switch {
	case !named:
		x.backOff(string(fr.UID))
		return x.pending(p, ReasonHostActionsPending, "the host's answer names another operation")
	case d.Outcome == providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_APPLIED,
		d.Outcome == providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_ALREADY_APPLIED:
		if d.Outcome == providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_APPLIED && p.r.Recorder != nil {
			p.r.Recorder.Eventf(fr, corev1.EventTypeNormal, EventPlacementDeleteAccepted, "the host admitted the Delete %s", opHex)
		}
		return x.pending(p, ReasonHostActionsPending, fmt.Sprintf("the host admitted the Delete %s (%s)", opHex, stateName(d.OpState)))
	case d.Outcome == providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_NOT_APPLICABLE && d.Reason == PlacementReasonVMRunning:
		if mutationOff(guardPlacementExecRefusalFinal) {
			x.backOff(string(fr.UID))
			return x.pending(p, ReasonHostActionsPending, "vm_running")
		}
		return x.refused(ctx, p, digest, "the host refused vm_running: it finds the VM's VMM and the request says whenRunning: "+
			"Refuse; nothing changed on the host (it records the refusal in its audit). File a request with whenRunning: Stop to have "+
			"the host stop the VM")
	case d.Outcome == providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_QUARANTINED:
		return x.refused(ctx, p, digest, "the host's store is quarantined")
	case d.Outcome == providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED && placementTakenRefusals[d.Reason]:
		// Liveness: the host may hold the record's operation already (a
		// record digest that changed with a new authority generation).
		return x.taken(ctx, p, digest, rec, d.Reason)
	case d.Outcome == providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED && placementFinalRefusals[d.Reason] &&
		!mutationOff(guardPlacementExecRefusalFinal):
		return x.refused(ctx, p, digest, fmt.Sprintf("the host refused the Delete %s (%s)", opHex, d.Reason))
	}
	x.backOff(string(fr.UID))
	return x.pending(p, ReasonHostActionsPending, fmt.Sprintf("the host answered the Delete %s %s (%s); delivered again", opHex,
		d.Outcome, d.Reason))
}

// taken judges a REQUEST_CONSUMED or OP_ID_CONFLICT: the host is asked
// about the op_id again; the request follows an operation the host records
// as the record's, and fails otherwise.
func (x *PlacementDeleteExecutor) taken(ctx context.Context, p *placementExecPass, digest string, rec LogRecord,
	reason string) RecoveryEvaluation {
	pd := rec.HostAction.PlacementDelete
	opHex := hex.EncodeToString(pd.OpID)
	enrolment, _ := hex.DecodeString(rec.EnrolmentID)
	if !mutationOff(guardPlacementExecTakenLiveness) {
		oa, err := x.Host.OperationAnswer(ctx, PlacementOperationQuery{Provider: p.t.provider, HostID: p.t.host,
			OpID: bytes.Clone(pd.OpID), EnrolmentID: bytes.Clone(enrolment)})
		if err != nil || !oa.Verified {
			x.backOff(string(p.fr.UID))
			return x.pending(p, ReasonHostActionsPending, fmt.Sprintf("the host refused the Delete %s (%s); its operation is asked "+
				"about again", opHex, reason))
		}
		if oa.State != providerv1.OperationRecordState_OPERATION_RECORD_STATE_NO_RECORD &&
			oa.State != providerv1.OperationRecordState_OPERATION_RECORD_STATE_UNKNOWN_TO_AGENT {
			// follow judges the identity at the next pass.
			return x.pending(p, ReasonHostActionsPending, fmt.Sprintf("the host holds the Delete %s already (%s)", opHex,
				stateName(oa.State)))
		}
	}
	return x.refused(ctx, p, digest, fmt.Sprintf("the host refused the Delete %s (%s) and records no operation under its op_id", opHex,
		reason))
}

// complete ends the request Completed when the host signs the placement
// DELETED by the record's op_id (after the operation COMPLETED).
func (x *PlacementDeleteExecutor) complete(ctx context.Context, p *placementExecPass, digest string, pd *PlacementDeleteRecord,
	enrolment []byte) RecoveryEvaluation {
	fr, t := p.fr, p.t
	opHex := hex.EncodeToString(pd.OpID)
	askedAt := x.now()
	a, err := x.Host.PlacementAnswer(ctx, ClaimPlacementQuery{Provider: t.provider, HostID: t.host, VMUID: t.vm.UID,
		VMNamespace: t.vm.Namespace, VMName: t.vm.Name, BindingID: bytes.Clone(t.bindingID)})
	why := ""
	switch {
	case err != nil:
		why = "no signed answer of the host about the placement: " + err.Error()
	case !a.Verified || a.HostID != t.host || a.VMUID != t.vm.UID || !bytes.Equal(a.BindingID, t.bindingID) || a.VerifiedAt.Before(askedAt):
		why = "no verified, fresh answer of the host about the placement"
	case !bytes.Equal(a.EnrolmentID, enrolment) && !mutationOff(guardPlacementExecSameEnrolment):
		why = "the host's answer about the placement is signed under another enrolment than the record's"
	case a.Presence != providerv1.VMPresence_VM_PRESENCE_DELETED && !mutationOff(guardPlacementExecDeleted):
		why = fmt.Sprintf("the Delete %s completed but the host signs the placement %s", opHex, presenceName(a.Presence))
	case !bytes.Equal(a.DeleteOpID, pd.OpID) && !mutationOff(guardPlacementExecDeletedOpID):
		return x.refused(ctx, p, digest, fmt.Sprintf("the host signs the placement DELETED by another Delete than %s; this "+
			"request did not delete it", opHex))
	}
	if why != "" {
		if !x.now().Before(fr.Spec.NotAfter.Time) {
			return x.finish(ctx, p, digest, false, ReasonHostActionFailed, "not confirmed by the request's notAfter: "+why)
		}
		return x.pending(p, ReasonHostActionsPending, why)
	}
	msg := fmt.Sprintf("the host deleted the placement: it signs it DELETED by the Delete %s; a claim_release now releases the "+
		"VirtualMachine's Orphaned network address claims", opHex)
	proof := pd.DeepCopy()
	proof.DeletedAnswerDigest, proof.DeletedEnrolmentID = bytes.Clone(a.AnswerDigest), bytes.Clone(a.EnrolmentID)
	ev := x.finishWith(ctx, p, digest, true, ReasonPlacementDeleted, msg, proof)
	if ev.Status.Phase == infrav1alpha1.PhaseCompleted {
		ctrl.LoggerFrom(ctx).Info("Placement deleted by an approved recovery request", "request", client.ObjectKeyFromObject(fr),
			"requestUID", fr.UID, "host", t.host, "vmUID", t.vm.UID, "binding", hex.EncodeToString(t.bindingID), "opID", opHex,
			"answerSHA256", hex.EncodeToString(a.AnswerDigest))
		if p.r.Recorder != nil {
			p.r.Recorder.Eventf(fr, corev1.EventTypeNormal, EventPlacementDeleted, "the host deleted the placement by the Delete %s", opHex)
		}
	}
	return ev
}

// refused ends the request Failed for a reason the host repeats.
func (x *PlacementDeleteExecutor) refused(ctx context.Context, p *placementExecPass, digest, msg string) RecoveryEvaluation {
	ev := x.finish(ctx, p, digest, false, ReasonHostActionFailed, msg)
	if ev.Status.Phase == infrav1alpha1.PhaseFailed && p.r.Recorder != nil {
		p.r.Recorder.Event(p.fr, corev1.EventTypeWarning, EventPlacementDeleteRefused, truncateReason(msg))
	}
	return ev
}

// pending keeps the request Executing with the host pending.
func (x *PlacementDeleteExecutor) pending(p *placementExecPass, reason, msg string) RecoveryEvaluation {
	p.setHost(infrav1alpha1.HostStepPending, msg)
	requeue := placementDeleteExecRequeue
	if until := p.fr.Spec.NotAfter.Sub(x.now()); until > 0 && until < requeue {
		requeue = max(until, time.Second)
	}
	return p.out(infrav1alpha1.PhaseExecuting, metav1.ConditionFalse, reason, msg, requeue)
}

// finish records the request's end in the authority log, then reports it.
func (x *PlacementDeleteExecutor) finish(ctx context.Context, p *placementExecPass, digest string, completed bool, reason,
	msg string) RecoveryEvaluation {
	return x.finishWith(ctx, p, digest, completed, reason, msg, nil)
}

// finishWith is finish; a completed request's finished record carries
// proof, the placement delete with the host's DELETED answer.
func (x *PlacementDeleteExecutor) finishWith(ctx context.Context, p *placementExecPass, digest string, completed bool, reason,
	msg string, proof *PlacementDeleteRecord) RecoveryEvaluation {
	if _, err := x.HostActions.Authority.FinishPlacementDelete(ctx, p.fr.Spec.ProviderUID, string(p.fr.UID), digest, completed,
		proof); err != nil {
		return p.transient(infrav1alpha1.PhaseExecuting, fmt.Errorf("record the request's end in the authority log: %w", err))
	}
	x.forget(string(p.fr.UID))
	if completed {
		p.setHost(infrav1alpha1.HostStepApplied, msg)
		return p.out(infrav1alpha1.PhaseCompleted, metav1.ConditionTrue, reason, msg, 0)
	}
	p.setHost(infrav1alpha1.HostStepFailed, msg)
	return p.out(infrav1alpha1.PhaseFailed, metav1.ConditionFalse, reason, msg, 0)
}

// setHost reports the request's one host.
func (p *placementExecPass) setHost(step infrav1alpha1.RecoveryHostStep, reason string) {
	if p.t.host == "" {
		return
	}
	p.st.Hosts = []infrav1alpha1.RecoveryHostStatus{{ProviderUID: p.fr.Spec.ProviderUID, Namespace: p.fr.Namespace, Name: p.t.host,
		Step: step, Reason: truncateReason(reason)}}
	p.st.HostsOmitted = 0
}
