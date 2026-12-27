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

// The placement delete evaluator judges approved placement_delete requests
// (development builds with the fencing authority only). A placement_delete
// names one placement (VM uid and binding) on one host of a VirtualMachine
// that is gone (force-deleted, deleted with orphan-on-delete, or removed
// while its host could not be reached): the host keeps the placement, signs
// it PRESENT, and so keeps its network address claims Orphaned and its VM
// leaf taken. The request is authorised as every recovery request is (the
// requester's placement_delete verb on providers/fencing, which only the
// opt-in placement requester role grants; the seal; the recovery policy and
// its continuity; distinct approvers, two in the regulated profile).
//
// Once the request is Approved, every evaluation checks, in this order,
// failing closed:
//
//  1. The request's one host is a Host of the target Provider (by name in the
//     request's namespace, and the Provider by uid), and the Provider is not
//     held by its fencing authority.
//  2. The VirtualMachine is gone, read uncached: the request's namespace and
//     name are not found or name another uid, and a paged cluster-wide list
//     of VirtualMachines holds no object with the uid (a request that names
//     the wrong namespace must not pass because its read missed). An object
//     with the uid that is being deleted is waited for; one that is not
//     rejects the request.
//  3. The host's own fresh, verified, signed evidence, asked for after step
//     2: its answer about the placement (PRESENT or CREATING; DELETED, a
//     record of another binding and no record reject the request), and its
//     measured residue report, signed under the same enrolment, which must
//     list the placement as a record of the request's Provider, of the
//     request's VirtualMachine when it names an owner, not held by an
//     operation (busy, or CREATING: waited for, to be settled first), and,
//     while the VM's VMM runs, the request must say whenRunning: Stop.
//
// The evaluator alone consumes nothing and sends nothing to a host: a
// request whose evidence holds stays Approved (PlacementDeletePending) until
// its notAfter. The placement delete executor (placementdelete_exec.go) runs
// the same checks immediately before it consumes the request and again
// immediately before every delivery to the host. A refusal never consumes
// the request.

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infrav1alpha1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1alpha1"
	infrav1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// Placement delete reasons (the Execution condition; a rejection's reason is
// also the Approved condition's).
const (
	// ReasonPlacementDeletePending: every precondition and the host's
	// evidence hold; without the placement delete executor the request stays
	// Approved until its notAfter.
	ReasonPlacementDeletePending = "PlacementDeletePending"
	// ReasonPlacementOwnerPresent: a VirtualMachine with the placement's uid
	// exists (being deleted: waited for; otherwise rejected).
	ReasonPlacementOwnerPresent = "PlacementOwnerPresent"
	// ReasonPlacementAlreadyDeleted: the host signs the placement DELETED;
	// claim_release releases its claims.
	ReasonPlacementAlreadyDeleted = "PlacementAlreadyDeleted"
	// ReasonPlacementNotHeld: the host signs no record of the placement, or a
	// record of another binding of the VM.
	ReasonPlacementNotHeld = "PlacementNotHeld"
	// ReasonPlacementOwnerMismatch: the host recorded the placement for
	// another VirtualMachine than the request names.
	ReasonPlacementOwnerMismatch = "PlacementOwnerMismatch"
	// ReasonPlacementEvidenceMissing: no fresh, verified answer of the host
	// about the placement is had now.
	ReasonPlacementEvidenceMissing = "PlacementEvidenceMissing"
	// ReasonPlacementResidueUnreported: the host's verified residue report is
	// missing, not measured, too old, or does not list the placement.
	ReasonPlacementResidueUnreported = "PlacementResidueUnreported"
	// ReasonPlacementVMRunning: the host reports the placement's VMM running
	// and the request does not say whenRunning: Stop.
	ReasonPlacementVMRunning = "PlacementVMRunning"
	// ReasonPlacementBusy: an operation still holds the placement (the host
	// reports a busy operation, or the placement CREATING); it is settled
	// first.
	ReasonPlacementBusy = "PlacementBusy"
)

// Bounds of the placement delete evidence.
const (
	// PlacementEvidenceMaxAge bounds how old a host's signed answer may be
	// when it is relied on (as a claim release proof).
	PlacementEvidenceMaxAge = ClaimProofMaxAge
	// PlacementResidueSnapshotMaxAge bounds the age of the residue snapshot a
	// residue report was made from (the Host's HostResidue condition goes
	// stale at the same age).
	PlacementResidueSnapshotMaxAge = 3 * time.Minute
	// PlacementResidueSnapshotTakeMax bounds how long the per-host agent
	// takes for one residue snapshot, which it dates when it is done: what
	// the snapshot says was read at most this long before its date.
	PlacementResidueSnapshotTakeMax = 30 * time.Second
	// placementDeleteRequeue is how soon an approved placement_delete is
	// judged again.
	placementDeleteRequeue = 30 * time.Second
	// placementVMListPage is the default page size of the cluster-wide
	// VirtualMachine list.
	placementVMListPage = 500
)

// PlacementResidueQuery asks a host for its residue report.
type PlacementResidueQuery struct {
	// Provider is the target Provider.
	Provider ProviderRef
	// HostID is the placement's host.
	HostID string
}

// PlacementResidueAnswer is a host's signed host answer with its residue
// report, as the manager verified it.
type PlacementResidueAnswer struct {
	// Verified is set only for an answer that verified (signature, signer
	// host and its current enrolment, nonce, store continuity, the host
	// ledger's session where it applies) from a READY agent.
	Verified bool
	// HostID is the host that signed it.
	HostID string
	// EnrolmentID is the 16-byte enrolment that signed it.
	EnrolmentID []byte
	// Report is the answer's residue report (nil: the answer carries none).
	Report *providerv1.ResidueReport
	// AnswerDigest is the SHA-256 of the signed answer.
	AnswerDigest []byte
	// StoreID is the 16-byte operation store the answer's chain position
	// names.
	StoreID []byte
	// VerifiedAt is the manager's clock when the answer verified.
	VerifiedAt time.Time
}

// PlacementProver asks hosts for the signed evidence of a placement_delete
// (implemented by the manager's host attestation driver).
type PlacementProver interface {
	// PlacementAnswer asks q.HostID, now, about the placement q names. An
	// error (or an answer that is not Verified) is no evidence.
	PlacementAnswer(ctx context.Context, q ClaimPlacementQuery) (ClaimPlacementAnswer, error)
	// ResidueAnswer asks q.HostID, now, for a signed host answer with its
	// residue report. An error (or an answer that is not Verified) is no
	// evidence.
	ResidueAnswer(ctx context.Context, q PlacementResidueQuery) (PlacementResidueAnswer, error)
}

// PlacementDeleteEvaluator judges approved placement_delete requests (see
// the comment at the top of this file). It never consumes a request.
type PlacementDeleteEvaluator struct {
	// Authority is the fencing authority (a held Provider is waited for).
	// Required.
	Authority *Authority
	// Reader reads Hosts, Providers and VirtualMachines uncached. Required.
	Reader client.Reader
	// Prover asks hosts for signed evidence. Required.
	Prover PlacementProver
	// Now is the wall clock (default time.Now).
	Now func() time.Time
	// ListPageSize is the page size of the cluster-wide VirtualMachine list
	// (default 500).
	ListPageSize int64
}

// check refuses an incomplete evaluator.
func (x *PlacementDeleteEvaluator) check() error {
	if x.Authority == nil || x.Reader == nil || x.Prover == nil {
		return errors.New("placement delete evaluator: an authority, an uncached reader and a placement prover are required")
	}
	return nil
}

// now reads the clock.
func (x *PlacementDeleteEvaluator) now() time.Time {
	if x.Now != nil {
		return x.Now()
	}
	return time.Now()
}

// placementTarget is what a placement_delete names.
type placementTarget struct {
	provider ProviderRef
	host     string
	vm       infrav1alpha1.RecoveryVMRef
	// bindingID is the binding decoded (16 bytes).
	bindingID []byte
	stop      bool
}

// placementTargetOf reads fr's target ("" or why it is invalid).
func placementTargetOf(fr *infrav1alpha1.FencingRecoveryRequest) (placementTarget, string) {
	p := fr.Spec.Parameters
	if p == nil || p.PlacementDelete == nil {
		return placementTarget{}, "a placement delete names its placement in parameters.placementDelete"
	}
	pd := p.PlacementDelete
	if len(fr.Spec.Hosts) != 1 || fr.Spec.Hosts[0] == "" {
		return placementTarget{}, "a placement delete names exactly one host, the placement's"
	}
	bid, err := hex.DecodeString(pd.BindingID)
	if err != nil || len(bid) != recordIDLen || pd.BindingID != strings.ToLower(pd.BindingID) {
		return placementTarget{}, "a placement delete names a 32-hex-character binding id"
	}
	if pd.VM.UID == "" || len(pd.VM.UID) > maxOperationVMUID || pd.VM.Namespace == "" || pd.VM.Name == "" {
		return placementTarget{}, "a placement delete names the VirtualMachine's namespace, name and uid"
	}
	switch pd.WhenRunning {
	case "", infrav1alpha1.PlacementWhenRunningRefuse, infrav1alpha1.PlacementWhenRunningStop:
	default:
		return placementTarget{}, "whenRunning is Refuse or Stop"
	}
	return placementTarget{provider: ProviderRef{Namespace: fr.Namespace, Name: fr.Spec.ProviderRef.Name, UID: fr.Spec.ProviderUID},
		host: fr.Spec.Hosts[0], vm: pd.VM, bindingID: bid, stop: pd.Stop()}, ""
}

// placementVerdict is the outcome of one check: ok (empty reason), a wait
// (the request stays Approved) or a rejection (final).
type placementVerdict struct {
	reason, msg string
	final       bool
}

// pdWait is a verdict that keeps the request Approved.
func pdWait(reason, msg string) placementVerdict { return placementVerdict{reason: reason, msg: msg} }

// pdReject is a final verdict.
func pdReject(reason, msg string) placementVerdict {
	return placementVerdict{reason: reason, msg: msg, final: true}
}

// placementDeletePass is one evaluation of a placement_delete request.
type placementDeletePass struct {
	x  *PlacementDeleteEvaluator
	fr *infrav1alpha1.FencingRecoveryRequest
	st infrav1alpha1.FencingRecoveryRequestStatus
	t  placementTarget
}

// out is the evaluation of the pass: the Execution condition (and, for a
// rejection, the Approved condition) with reason and msg, the one host's
// status, and when to look again.
func (p *placementDeletePass) out(v placementVerdict) RecoveryEvaluation {
	now := p.x.now()
	phase, requeue := infrav1alpha1.PhaseApproved, placementDeleteRequeue
	if until := p.fr.Spec.NotAfter.Sub(now); until < requeue {
		requeue = max(until, time.Second)
	}
	step := infrav1alpha1.HostStepPending
	if v.final {
		phase, requeue, step = infrav1alpha1.PhaseRejected, 0, infrav1alpha1.HostStepFailed
		meta.SetStatusCondition(&p.st.Conditions, metav1.Condition{Type: RecoveryConditionApproved, Status: metav1.ConditionFalse,
			Reason: v.reason, Message: v.msg, ObservedGeneration: p.fr.Generation, LastTransitionTime: metav1.NewTime(now)})
	}
	p.st.Phase = phase
	meta.SetStatusCondition(&p.st.Conditions, metav1.Condition{Type: RecoveryConditionExecution, Status: metav1.ConditionFalse,
		Reason: v.reason, Message: v.msg, ObservedGeneration: p.fr.Generation, LastTransitionTime: metav1.NewTime(now)})
	if p.t.host != "" {
		p.st.Hosts = []infrav1alpha1.RecoveryHostStatus{{ProviderUID: p.fr.Spec.ProviderUID, Namespace: p.fr.Namespace, Name: p.t.host,
			Step: step, Reason: truncateReason(v.msg)}}
		p.st.HostsOmitted = 0
	}
	return RecoveryEvaluation{Status: p.st, RequeueAfter: requeue}
}

// transient keeps the request Approved and retries with back-off.
func (p *placementDeletePass) transient(err error) RecoveryEvaluation {
	ev := p.out(pdWait(ReasonPreconditionFailed, err.Error()))
	ev.RequeueAfter, ev.Transient = 0, err
	return ev
}

// Run judges the placement_delete request fr: the standard evaluation
// first, then, for an Approved request, the preconditions and the host's
// evidence. It writes nothing anywhere and consumes nothing.
func (x *PlacementDeleteEvaluator) Run(ctx context.Context, r *RecoveryReconciler, fr *infrav1alpha1.FencingRecoveryRequest) RecoveryEvaluation {
	return x.run(ctx, r, fr, false)
}

// evaluate is Run for the placement delete executor, which consumes a
// request whose evidence holds.
func (x *PlacementDeleteEvaluator) evaluate(ctx context.Context, r *RecoveryReconciler,
	fr *infrav1alpha1.FencingRecoveryRequest) RecoveryEvaluation {
	return x.run(ctx, r, fr, true)
}

// run is Run; executes is set when the executor carries the request out.
func (x *PlacementDeleteEvaluator) run(ctx context.Context, r *RecoveryReconciler, fr *infrav1alpha1.FencingRecoveryRequest,
	executes bool) RecoveryEvaluation {
	ev := r.Evaluate(ctx, fr)
	if ev.Status.Phase != infrav1alpha1.PhaseApproved || ev.Transient != nil {
		return ev
	}
	p := &placementDeletePass{x: x, fr: fr, st: ev.Status}
	t, invalid := placementTargetOf(fr)
	if invalid != "" {
		return p.out(pdReject(ReasonInvalidRequest, invalid))
	}
	p.t = t
	v, _, err := x.judge(ctx, fr, t, nil)
	if err != nil {
		return p.transient(err)
	}
	if v.reason == ReasonPlacementDeletePending && !executes {
		v.msg += ". placement_delete is not carried out by this manager (it runs without the placement delete executor): " +
			"nothing is consumed or changed, and the request stays Approved until its notAfter"
	}
	return p.out(v)
}

// placementEvidence is the host-signed evidence a passing judgement relied
// on.
type placementEvidence struct {
	// answer is the verified answer about the placement.
	answer ClaimPlacementAnswer
	// residue is the verified residue answer.
	residue PlacementResidueAnswer
	// entry is the residue report's entry of the placement.
	entry *providerv1.ResiduePlacement
	// released is the busy operation counted released by an
	// operation_release (nil when none), and releasedDigest the SHA-256 of
	// the host's signed answer that showed it.
	released, releasedDigest []byte
}

// judge runs every check of an approved request in order and returns the
// first verdict that is not ok, or PlacementDeletePending with the evidence
// it relied on. ownOp is the op_id of the request's own Delete once it is
// recorded (nil before): the host's busy mark of that operation does not
// hold the placement against its own request.
func (x *PlacementDeleteEvaluator) judge(ctx context.Context, fr *infrav1alpha1.FencingRecoveryRequest, t placementTarget,
	ownOp []byte) (placementVerdict, placementEvidence, error) {
	if v, err := x.hostOfProvider(ctx, fr, t); err != nil || v.reason != "" {
		return v, placementEvidence{}, err
	}
	if v, err := x.vmGone(ctx, t); err != nil || v.reason != "" {
		return v, placementEvidence{}, err
	}
	// The VM was read gone just now: the evidence must come from requests
	// made after that reading.
	readAt := x.now()
	q := ClaimPlacementQuery{Provider: t.provider, HostID: t.host, VMUID: t.vm.UID, VMNamespace: t.vm.Namespace, VMName: t.vm.Name,
		BindingID: bytes.Clone(t.bindingID)}
	a, err := x.Prover.PlacementAnswer(ctx, q)
	if err != nil {
		return pdWait(ReasonPlacementEvidenceMissing, "no signed answer of the host about the placement: "+err.Error()),
			placementEvidence{}, nil
	}
	if v := judgePlacementAnswer(a, t, readAt, x.now()); v.reason != "" {
		return v, placementEvidence{}, nil
	}
	res, err := x.Prover.ResidueAnswer(ctx, PlacementResidueQuery{Provider: t.provider, HostID: t.host})
	if err != nil {
		return pdWait(ReasonPlacementResidueUnreported, "no signed residue report of the host: "+err.Error()), placementEvidence{}, nil
	}
	released, releasedDigest := x.releasedBusy(ctx, t, res, a, readAt, ownOp)
	v, entry := judgePlacementResidue(res, a, t, readAt, x.now(), ownOp, released)
	if v.reason != "" {
		return v, placementEvidence{}, nil
	}
	running := ""
	if entry.GetVmmRunning() {
		running = "; the host reports its VMM running and the request says whenRunning: Stop"
	}
	ev := placementEvidence{answer: a, residue: res, entry: entry}
	if len(released) > 0 && bytes.Equal(entry.GetBusyOpId(), released) {
		// The busy operation was counted released: the record names it and
		// the signed answer that showed it.
		ev.released, ev.releasedDigest = released, releasedDigest
	}
	return pdWait(ReasonPlacementDeletePending, fmt.Sprintf("the evidence holds: the VirtualMachine is gone and the host signs the "+
		"placement %s%s", presenceName(a.Presence), running)), ev, nil
}

// hostOfProvider judges step 1: t's host is a Host of the target Provider
// (by uid), and the Provider is not held.
func (x *PlacementDeleteEvaluator) hostOfProvider(ctx context.Context, fr *infrav1alpha1.FencingRecoveryRequest,
	t placementTarget) (placementVerdict, error) {
	host := &infrav1beta1.Host{}
	if err := x.Reader.Get(ctx, types.NamespacedName{Namespace: fr.Namespace, Name: t.host}, host); err != nil {
		if apierrors.IsNotFound(err) {
			return pdReject(ReasonPreconditionFailed, fmt.Sprintf("Host %s/%s does not exist", fr.Namespace, t.host)), nil
		}
		return placementVerdict{}, fmt.Errorf("read Host %s/%s: %w", fr.Namespace, t.host, err)
	}
	prov := &infrav1beta1.Provider{}
	if err := x.Reader.Get(ctx, types.NamespacedName{Namespace: fr.Namespace, Name: fr.Spec.ProviderRef.Name}, prov); err != nil {
		if apierrors.IsNotFound(err) {
			return pdReject(ReasonPreconditionFailed, fmt.Sprintf("Provider %s/%s does not exist", fr.Namespace, fr.Spec.ProviderRef.Name)), nil
		}
		return placementVerdict{}, fmt.Errorf("read Provider %s/%s: %w", fr.Namespace, fr.Spec.ProviderRef.Name, err)
	}
	if !mutationOff(guardPlacementDeleteHostOfProvider) &&
		(host.Spec.ProviderRef.Name != fr.Spec.ProviderRef.Name || string(prov.UID) != fr.Spec.ProviderUID) {
		return pdReject(ReasonPreconditionFailed, fmt.Sprintf("Host %s/%s is not a Host of the request's Provider", fr.Namespace, t.host)), nil
	}
	if st := x.Authority.Evaluate(ctx, fr.Spec.ProviderUID); st.Held && !mutationOff(guardPlacementDeleteProviderHeld) {
		return pdWait(ReasonPreconditionFailed, fmt.Sprintf("the Provider is held (%s)", st.Reason)), nil
	}
	return placementVerdict{}, nil
}

// vmGone judges step 2: no VirtualMachine with t's uid exists, read
// uncached by the request's namespace and name and in a paged cluster-wide
// list.
func (x *PlacementDeleteEvaluator) vmGone(ctx context.Context, t placementTarget) (placementVerdict, error) {
	// One message for an object found by name and one found by uid, so the
	// outcome tells nothing about where it lives.
	present := func(vm *infrav1beta1.VirtualMachine) placementVerdict {
		if !vm.DeletionTimestamp.IsZero() {
			return pdWait(ReasonPlacementOwnerPresent, "a VirtualMachine with the placement's uid is being deleted; its own "+
				"Delete may still remove the placement")
		}
		return pdReject(ReasonPlacementOwnerPresent, "a VirtualMachine with the placement's uid exists; a live VirtualMachine's "+
			"placement is removed by deleting the VirtualMachine")
	}
	vm, err := vmWithUID(ctx, x.Reader, x.ListPageSize, t.vm)
	if err != nil || vm == nil {
		return placementVerdict{}, err
	}
	return present(vm), nil
}

// vmWithUID returns the VirtualMachine with ref's uid, read uncached through
// r: by ref's namespace and name, then in a paged cluster-wide list (page
// objects per page, placementVMListPage when not positive), so a ref that
// names the wrong namespace is not taken for a gone VirtualMachine. nil when
// no object has the uid. The caller never names where an object found by
// uid lives (it may be another tenant's).
func vmWithUID(ctx context.Context, r client.Reader, page int64, ref infrav1alpha1.RecoveryVMRef) (*infrav1beta1.VirtualMachine, error) {
	vm := &infrav1beta1.VirtualMachine{}
	err := r.Get(ctx, types.NamespacedName{Namespace: ref.Namespace, Name: ref.Name}, vm)
	switch {
	case apierrors.IsNotFound(err):
	case err != nil:
		return nil, fmt.Errorf("read the request's VirtualMachine: %w", err)
	case string(vm.UID) == ref.UID && !mutationOff(guardPlacementDeleteVMGoneByName):
		return vm, nil
	}
	if mutationOff(guardPlacementDeleteVMGoneByUID) {
		return nil, nil
	}
	if page <= 0 {
		page = placementVMListPage
	}
	cont := ""
	for {
		list := &infrav1beta1.VirtualMachineList{}
		opts := []client.ListOption{client.Limit(page)}
		if cont != "" {
			opts = append(opts, client.Continue(cont))
		}
		if err := r.List(ctx, list, opts...); err != nil {
			return nil, fmt.Errorf("list VirtualMachines: %w", err)
		}
		for i := range list.Items {
			if string(list.Items[i].UID) == ref.UID {
				return &list.Items[i], nil
			}
		}
		cont = list.Continue
		if cont == "" || mutationOff(guardPlacementDeleteVMListPaged) {
			return nil, nil
		}
	}
}

// releasedBusy returns the op_id of the operation that holds t's placement
// when the host signs that it ended in a dirty failure, with the digest of
// that signed answer (nil otherwise): an operation an operation_release
// ended, or one that failed dirty on its own (for example a Create whose
// VMM a host power loss ended), is terminal, nothing of it runs any more,
// and the host admits a placement delete of its VM, so it does not hold the
// placement against a placement_delete. The residue report must list the
// placement busy with an operation other than ownOp in state FAILED_DIRTY,
// and the host's fresh, verified answer about that operation under its
// active enrolment (asked only when the prover can ask it), signed under the
// enrolment and store of the residue answer and the answer about the
// placement, must record it FAILED_DIRTY for t's VM uid and binding.
// Anything else (an operation accepted, executing or held OUTCOME_UNKNOWN)
// keeps the placement busy.
func (x *PlacementDeleteEvaluator) releasedBusy(ctx context.Context, t placementTarget, res PlacementResidueAnswer,
	a ClaimPlacementAnswer, readAt time.Time, ownOp []byte) (op, digest []byte) {
	var busy []byte
	for _, e := range res.Report.GetPlacements() {
		if e.GetVmUid() == t.vm.UID && bytes.Equal(e.GetBindingId(), t.bindingID) &&
			e.GetBusyState() == providerv1.OperationRecordState_OPERATION_RECORD_STATE_FAILED_DIRTY {
			busy = e.GetBusyOpId()
			break
		}
	}
	if len(busy) != recordIDLen || (len(ownOp) != 0 && bytes.Equal(busy, ownOp)) {
		return nil, nil
	}
	if mutationOff(guardPlacementReleasedProof) {
		return bytes.Clone(busy), nil
	}
	ops, ok := x.Prover.(interface {
		HeldOperationAnswer(ctx context.Context, q HeldOperationQuery) (PlacementOperationAnswer, error)
	})
	if !ok {
		return nil, nil
	}
	o, err := ops.HeldOperationAnswer(ctx, HeldOperationQuery{Provider: t.provider, HostID: t.host, OpID: bytes.Clone(busy)})
	switch {
	case err != nil, !o.Verified, o.HostID != t.host, !fresh(o.VerifiedAt, readAt, x.now()),
		!bytes.Equal(o.EnrolmentID, res.EnrolmentID), !bytes.Equal(o.EnrolmentID, a.EnrolmentID),
		!bytes.Equal(o.OpEnrolmentID, o.EnrolmentID), !bytes.Equal(o.StoreID, res.StoreID), !bytes.Equal(o.OpID, busy),
		o.State != providerv1.OperationRecordState_OPERATION_RECORD_STATE_FAILED_DIRTY,
		o.OutcomeReason != OperationReasonReleased && mutationOff(guardPlacementSettlesDirty),
		o.VMUID != t.vm.UID, !bytes.Equal(o.BindingID, t.bindingID), len(o.AnswerDigest) != 32:
		return nil, nil
	}
	return bytes.Clone(busy), bytes.Clone(o.AnswerDigest)
}

// placementBusyMessage says which operation holds a placement and how it is
// settled, by the state its host records.
func placementBusyMessage(busy []byte, state providerv1.OperationRecordState) string {
	const again = "; the request is judged again then"
	op := hex.EncodeToString(busy)
	switch {
	case len(busy) == 0:
		return "the host reports the placement CREATING, and its last residue snapshot names no operation that holds it. Its next " +
			"snapshot, taken about every minute, names the operation to settle with an operation_reinspect or an operation_release" + again
	case unfinishedState(state):
		return fmt.Sprintf("the operation %s still holds the placement (%s). %s%s", op, stateName(state), stoppedAdvice(busy), again)
	case state == providerv1.OperationRecordState_OPERATION_RECORD_STATE_OUTCOME_UNKNOWN:
		return fmt.Sprintf("the operation %s still holds the placement, its outcome unknown: settle it first with an operation_reinspect "+
			"or an operation_release that names opID %s and bindingID%s", op, op, again)
	}
	return fmt.Sprintf("the operation %s still holds the placement (%s) until the host's fresh signed answer about it says how it "+
		"ended%s", op, stateName(state), again)
}

// presenceName is a presence without its prefix.
func presenceName(p providerv1.VMPresence) string {
	return strings.TrimPrefix(p.String(), "VM_PRESENCE_")
}

// judgePlacementAnswer judges the host's answer a about t's placement: a
// verified answer signed by t's host, about t's VM uid and binding, to a
// request made at or after readAt, at most PlacementEvidenceMaxAge old at
// now, naming its enrolment and digest; then the presence it signs.
func judgePlacementAnswer(a ClaimPlacementAnswer, t placementTarget, readAt, now time.Time) placementVerdict {
	switch {
	case !a.Verified:
		return pdWait(ReasonPlacementEvidenceMissing, "no verified signed answer of the host about the placement")
	case a.HostID != t.host && !mutationOff(guardPlacementEvidenceHost):
		return pdWait(ReasonPlacementEvidenceMissing, "the signed answer is not from the request's host")
	case (a.VMUID != t.vm.UID || !bytes.Equal(a.BindingID, t.bindingID)) && !mutationOff(guardPlacementEvidenceBinding):
		return pdWait(ReasonPlacementEvidenceMissing, "the signed answer is about another VM or binding than the request's")
	case a.VerifiedAt.Before(readAt) && !mutationOff(guardPlacementEvidenceFresh):
		return pdWait(ReasonPlacementEvidenceMissing, "the signed answer predates this reading of the VirtualMachine")
	case now.Sub(a.VerifiedAt) > PlacementEvidenceMaxAge && !mutationOff(guardPlacementEvidenceFresh):
		return pdWait(ReasonPlacementEvidenceMissing, fmt.Sprintf("the signed answer is older than %s", PlacementEvidenceMaxAge))
	case len(a.EnrolmentID) != recordIDLen || len(a.AnswerDigest) != 32 || len(a.StoreID) != recordIDLen:
		return pdWait(ReasonPlacementEvidenceMissing, "the signed answer names no enrolment, store or digest")
	}
	if mutationOff(guardPlacementEvidencePresence) {
		return placementVerdict{}
	}
	switch a.Presence {
	case providerv1.VMPresence_VM_PRESENCE_PRESENT, providerv1.VMPresence_VM_PRESENCE_CREATING:
		return placementVerdict{}
	case providerv1.VMPresence_VM_PRESENCE_DELETED:
		return pdReject(ReasonPlacementAlreadyDeleted, "the host signs the placement DELETED: there is nothing to delete; "+
			"a claim_release releases its Orphaned network address claims")
	case providerv1.VMPresence_VM_PRESENCE_NO_RECORD, providerv1.VMPresence_VM_PRESENCE_OTHER_BINDING:
		return pdReject(ReasonPlacementNotHeld, fmt.Sprintf("the host signs the placement %s: it holds no record of this "+
			"placement, so there is no placement to delete", presenceName(a.Presence)))
	}
	return pdWait(ReasonPlacementEvidenceMissing, fmt.Sprintf("the host signs the placement %s", presenceName(a.Presence)))
}

// judgePlacementResidue judges the host's residue answer res: verified,
// from t's host under the enrolment that signed a, to a request made at or
// after readAt and fresh at now, with a measured report of a recent
// snapshot that lists t's placement as a record of the request's Provider,
// of the request's VirtualMachine when it names an owner, and whose VMM
// runs only when the request says whenRunning: Stop; the residue answer
// names its digest and the store the answer about the placement names. A
// busy mark of ownOp (the request's own recorded Delete) does not hold the
// placement, nor does one the host signs released for a Delete (released,
// from releasedBusy): a placement left CREATING by a released Create is
// deleted like any other. It returns the placement's entry when the verdict
// is ok.
func judgePlacementResidue(res PlacementResidueAnswer, a ClaimPlacementAnswer, t placementTarget, readAt,
	now time.Time, ownOp, released []byte) (placementVerdict, *providerv1.ResiduePlacement) {
	r := res.Report
	switch {
	case !res.Verified:
		return pdWait(ReasonPlacementResidueUnreported, "no verified signed residue report of the host"), nil
	case res.HostID != t.host && !mutationOff(guardPlacementEvidenceHost):
		return pdWait(ReasonPlacementResidueUnreported, "the signed residue report is not from the request's host"), nil
	case !bytes.Equal(res.EnrolmentID, a.EnrolmentID) && !mutationOff(guardPlacementResidueSameEnrolment):
		return pdWait(ReasonPlacementResidueUnreported, "the residue report and the answer about the placement are signed under "+
			"different enrolments"), nil
	case (res.VerifiedAt.Before(readAt) || now.Sub(res.VerifiedAt) > PlacementEvidenceMaxAge) && !mutationOff(guardPlacementResidueFresh):
		return pdWait(ReasonPlacementResidueUnreported, "the signed residue report is not fresh"), nil
	case (r == nil || r.GetState() != providerv1.ResidueReportState_RESIDUE_REPORT_STATE_MEASURED) &&
		!mutationOff(guardPlacementResidueRequired):
		return pdWait(ReasonPlacementResidueUnreported, "the host's agent reports no measured residue report; placement_delete "+
			"needs one (upgrade the agent, or wait for its snapshot)"), nil
	case time.Duration(r.GetSnapshotAgeSeconds())*time.Second > PlacementResidueSnapshotMaxAge && !mutationOff(guardPlacementResidueFresh):
		return pdWait(ReasonPlacementResidueUnreported, fmt.Sprintf("the host's residue snapshot is older than %s",
			PlacementResidueSnapshotMaxAge)), nil
	case r.GetOverLimit():
		return pdWait(ReasonPlacementResidueUnreported, "the host's residue report holds more placements than it lists"), nil
	case len(res.AnswerDigest) != 32 || len(res.StoreID) != recordIDLen:
		return pdWait(ReasonPlacementResidueUnreported, "the signed residue answer names no digest or store"), nil
	case !bytes.Equal(res.StoreID, a.StoreID) && !mutationOff(guardPlacementEvidenceSameStore):
		return pdWait(ReasonPlacementResidueUnreported, "the residue report and the answer about the placement name different "+
			"operation stores"), nil
	}
	var entry *providerv1.ResiduePlacement
	for _, e := range r.GetPlacements() {
		if e.GetVmUid() == t.vm.UID && bytes.Equal(e.GetBindingId(), t.bindingID) {
			entry = e
			break
		}
	}
	if entry == nil {
		if !mutationOff(guardPlacementResidueListed) {
			return pdWait(ReasonPlacementResidueUnreported, "the host's residue report does not list the placement"), nil
		}
		entry = &providerv1.ResiduePlacement{VmUid: t.vm.UID, BindingId: bytes.Clone(t.bindingID), ProviderUid: t.provider.UID}
	}
	busy := entry.GetBusyOpId()
	// The busy operation is the request's own recorded Delete, or one the
	// host signs released for a Delete: it does not hold the placement.
	settled := len(busy) > 0 && ((len(ownOp) > 0 && bytes.Equal(busy, ownOp)) || (len(released) > 0 && bytes.Equal(busy, released)))
	creating := entry.GetPresence() == providerv1.VMPresence_VM_PRESENCE_CREATING || a.Presence == providerv1.VMPresence_VM_PRESENCE_CREATING
	switch {
	case entry.GetProviderUid() != t.provider.UID && !mutationOff(guardPlacementResidueProvider):
		return pdReject(ReasonProviderMismatch, "the host records the placement for another Provider than the request's, or for "+
			"none; it is never touched through this Provider"), nil
	case entry.GetOwnerName() != "" && (entry.GetOwnerNamespace() != t.vm.Namespace || entry.GetOwnerName() != t.vm.Name) &&
		!mutationOff(guardPlacementResidueOwner):
		// The recorded owner is never named: it may be another tenant's.
		return pdReject(ReasonPlacementOwnerMismatch, "the host recorded the placement for another VirtualMachine than the "+
			"request names"), nil
	case ((len(busy) > 0 && !settled) || (creating && !settled)) && !mutationOff(guardPlacementNotBusy):
		return pdWait(ReasonPlacementBusy, placementBusyMessage(busy, entry.GetBusyState())), nil
	case entry.GetVmmRunning() && !t.stop && !mutationOff(guardPlacementWhenRunning):
		return pdWait(ReasonPlacementVMRunning, "the host reports the placement's VMM running (vm_running) and the request "+
			"says whenRunning: Refuse; file a request with whenRunning: Stop to have the host stop the VM"), nil
	}
	return placementVerdict{}, entry
}
