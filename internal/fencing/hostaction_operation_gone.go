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

// Operation actions on a gone VirtualMachine. An operation held with its
// outcome unknown keeps its placement busy on the host; once the
// VirtualMachine was force-deleted no status names the attempt any more, so
// the request names the placement instead (parameters.operation.vm with its
// uid, and bindingID) and, optionally, the op_id. The manager then names the
// operation only from the host's own signed answers, in this order, failing
// closed:
//
//  1. The VirtualMachine is gone: read uncached by the request's namespace
//     and name, and in a paged cluster-wide list by uid (the checks of a
//     placement_delete). An object with the uid that is being deleted is
//     waited for; one that is not rejects the request (its attempt is named
//     by the request form without bindingID).
//  2. Asked after that reading, the host's fresh, verified residue report
//     (measured, a recent snapshot) lists the placement as a record of the
//     request's Provider, of the request's VirtualMachine when it names an
//     owner, held by an operation: the request's op_id, or, when it names
//     none, the one the host reports.
//  3. Asked after that reading too, the host's fresh, verified signed answer
//     about that op_id under its active enrolment (TaskStatus), signed under
//     the residue report's enrolment and store, records the operation held
//     OUTCOME_UNKNOWN for the request's VM uid and binding, with its kind and
//     attempt.
//
// An operation_release also passes for an operation the host records ACCEPTED
// or EXECUTING when a new manager term has stopped it: nothing adopts the
// operation of a VirtualMachine that is gone, so the host starts no step of
// it. Such a request must name the op_id (approvers approve one known
// operation, not whatever holds the placement when it runs), the host's
// agent must end stopped operations (hostidentity.
// StoppedReleaseAgentAPIVersion), and the operation must be one of those the
// host listed, in its signed activation answers at this term's epoch, as
// not adopted. The host itself decides, on the release's record, which it
// verifies (hostaction_release_stopped.go).
//
// The identity so read (op_id, binding, VM uid, kind, attempt) is written
// into the host's host_action record, under the enrolment and the store
// that signed it, before anything is sent; the grant then names the record,
// exactly as for a VirtualMachine that exists, and the host matches it
// against its own record. Approvals, the seal, the requester's verb, the
// regulated profile's count and the grant are those of every operation
// action.

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"

	infrav1alpha1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1alpha1"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// OperationReasonReleased is the outcome reason a host records for an
// operation an operation_release ended: FAILED_DIRTY, after which the host
// admits a Delete of the VM and nothing else.
const OperationReasonReleased = "operation_release"

// HeldOperationQuery asks a host about one operation recorded under its
// active enrolment.
type HeldOperationQuery struct {
	// Provider is the target Provider; HostID the placement's host.
	Provider ProviderRef
	HostID   string
	// OpID is the 16-byte op_id asked about.
	OpID []byte
}

// HeldOperationProver asks hosts for the signed answers that name the
// operation holding a gone VirtualMachine's placement (implemented by the
// manager's host attestation driver).
type HeldOperationProver interface {
	StoppedOperationProver
	// ResidueAnswer asks q.HostID, now, for a signed host answer with its
	// residue report. An error (or an answer that is not Verified) is no
	// evidence.
	ResidueAnswer(ctx context.Context, q PlacementResidueQuery) (PlacementResidueAnswer, error)
	// HeldOperationAnswer asks q.HostID, now, about the operation q.OpID
	// recorded under the host's active enrolment. An error (or an answer
	// that is not Verified) is no answer.
	HeldOperationAnswer(ctx context.Context, q HeldOperationQuery) (PlacementOperationAnswer, error)
}

// GoneVMOperations names the operation an operation action on a gone
// VirtualMachine acts on (see the top of this file). Without it, the host
// action executor never consumes such a request.
type GoneVMOperations struct {
	// Reader reads VirtualMachines uncached. Required.
	Reader client.Reader
	// Prover asks hosts for signed answers. Required.
	Prover HeldOperationProver
	// Now is the wall clock (default time.Now).
	Now func() time.Time
	// ListPageSize is the page size of the cluster-wide VirtualMachine
	// list (default 500).
	ListPageSize int64

	mu sync.Mutex
	// gone is when this process first read the VirtualMachine of each
	// request (by uid) gone.
	gone map[string]goneSince
}

// goneSince is when a request's VirtualMachine was first read gone, kept
// until the request's notAfter.
type goneSince struct{ at, notAfter time.Time }

// goneAt is when this process first read t's VirtualMachine gone for t's
// request: readAt, at the first call. A restarted manager starts again, which
// only makes a request wait longer.
func (g *GoneVMOperations) goneAt(t goneOpTarget, readAt time.Time) time.Time {
	g.mu.Lock()
	defer g.mu.Unlock()
	if s, ok := g.gone[t.request]; ok {
		return s.at
	}
	for uid, s := range g.gone {
		if !readAt.Before(s.notAfter) {
			delete(g.gone, uid)
		}
	}
	if g.gone == nil {
		g.gone = map[string]goneSince{}
	}
	g.gone[t.request] = goneSince{at: readAt, notAfter: t.notAfter}
	return readAt
}

// waitsForSnapshot follows a verdict that a newer residue snapshot can
// change.
const waitsForSnapshot = "; the host's residue snapshot may be older than the operation, so this is judged again on a newer one"

// fromSnapshot is the verdict why, final or not, that rests on what the
// residue report res says, asked for at askedAt. It is final only when the
// report's content was read after since: when this process first read the
// VirtualMachine gone for the request, so that the manager starts no operation
// of it any more, which is also after the request was filed and approved. (An
// operation sent before and still on its way to the host at since is not
// covered: a request for it can end too early, nothing sent.) An older
// snapshot may show the operation before the one that holds the placement now;
// the request then waits for a newer one, nothing consumed and nothing sent.
//
// The report's content was read at the earliest PlacementResidueSnapshotTakeMax
// before the snapshot's date, which is the signed age (whole seconds, rounded
// down) before the answer, and the answer was made after askedAt. since and
// askedAt are this process's clock, and the age is a duration the host
// measured: no two clocks are compared, only their rates over minutes are
// taken as equal.
func fromSnapshot(res PlacementResidueAnswer, askedAt, since time.Time, why string, final bool) (string, bool) {
	readFrom := askedAt.Add(-time.Duration(res.Report.GetSnapshotAgeSeconds())*time.Second - time.Second - PlacementResidueSnapshotTakeMax)
	if !final || !readFrom.Before(since) || mutationOff(guardGoneOpSnapshotAfterGone) {
		return why, final
	}
	return why + waitsForSnapshot, false
}

// now reads the clock.
func (g *GoneVMOperations) now() time.Time {
	if g.Now != nil {
		return g.Now()
	}
	return time.Now()
}

// goneOpTarget is what an operation action on a gone VirtualMachine names.
type goneOpTarget struct {
	// request is the request's uid, and notAfter its deadline.
	request  string
	notAfter time.Time
	provider ProviderRef
	host     string
	vm       infrav1alpha1.RecoveryVMRef
	// binding is the placement's binding (16 bytes); opID the op_id the
	// request names (nil: the operation that holds the placement).
	binding []byte
	opID    []byte
	// release is set for an operation_release: only it settles a stopped
	// operation.
	release bool
}

// goneVMForm reports whether fr is an operation action in the gone
// VirtualMachine form (parameters.operation.bindingID set).
func goneVMForm(fr *infrav1alpha1.FencingRecoveryRequest) bool {
	p := fr.Spec.Parameters
	return fr.Spec.Action.OperationAction() && p != nil && p.Operation.GoneVM()
}

// hex16 decodes a lower-case 32-hex-character identifier (nil when s is not
// one).
func hex16(s string) []byte {
	b, err := hex.DecodeString(s)
	if err != nil || len(b) != recordIDLen || s != strings.ToLower(s) {
		return nil
	}
	return b
}

// goneOpTargetOf reads the target of fr, an operation action in the gone
// VirtualMachine form on host ("" or why the request is invalid).
func goneOpTargetOf(fr *infrav1alpha1.FencingRecoveryRequest, host string) (goneOpTarget, string) {
	o := fr.Spec.Parameters.Operation
	t := goneOpTarget{request: string(fr.UID), notAfter: fr.Spec.NotAfter.Time, provider: ProviderRef{Namespace: fr.Namespace, Name: fr.Spec.ProviderRef.Name, UID: fr.Spec.ProviderUID},
		host: host, vm: o.VM, binding: hex16(o.BindingID), release: fr.Spec.Action == infrav1alpha1.ActionOperationRelease}
	switch {
	case t.binding == nil:
		return goneOpTarget{}, "parameters.operation.bindingID is a 32-hex-character binding id"
	case o.VM.UID == "" || len(o.VM.UID) > maxOperationVMUID || o.VM.Namespace == "" || o.VM.Name == "":
		return goneOpTarget{}, "parameters.operation.vm names the VirtualMachine's namespace, name and uid"
	case o.OpID != "":
		if t.opID = hex16(o.OpID); t.opID == nil {
			return goneOpTarget{}, "parameters.operation.opID is a 32-hex-character op_id"
		}
	}
	return t, ""
}

// goneOpEvidence is what signed the identity: the host's enrolment and
// store.
type goneOpEvidence struct {
	enrolment []byte
	store     []byte
	// stopped is set when the operation is accepted or executing, stopped
	// by a new manager term, rather than held OUTCOME_UNKNOWN.
	stopped bool
}

// name names the operation t acts on (see the top of this file) and the
// enrolment and store that signed it, or says why not and whether that is
// final (the request can never pass) or a wait.
func (g *GoneVMOperations) name(ctx context.Context, t goneOpTarget) (*HostActionOperation, goneOpEvidence, string, bool) {
	if g == nil || g.Reader == nil || g.Prover == nil {
		return nil, goneOpEvidence{}, "this manager cannot name the operation of a gone VirtualMachine (it runs without per-host " +
			"agent enrolment); the request stays Approved until its notAfter", false
	}
	if !mutationOff(guardGoneOpVMGone) {
		vm, err := vmWithUID(ctx, g.Reader, g.ListPageSize, t.vm)
		switch {
		case err != nil:
			return nil, goneOpEvidence{}, err.Error(), false
		case vm != nil && !vm.DeletionTimestamp.IsZero():
			return nil, goneOpEvidence{}, "a VirtualMachine with the request's uid is being deleted; its own Delete may still " +
				"settle the operation", false
		case vm != nil:
			// One message wherever it was found: another namespace's object
			// is never named.
			return nil, goneOpEvidence{}, "a VirtualMachine with the request's uid exists: name its attempt without " +
				"parameters.operation.bindingID (its status names the attempt)", true
		}
	}
	// The VirtualMachine was read gone just now: the answers must come from
	// requests made after that reading.
	readAt := g.now()
	since := g.goneAt(t, readAt)
	res, err := g.Prover.ResidueAnswer(ctx, PlacementResidueQuery{Provider: t.provider, HostID: t.host})
	if err != nil {
		return nil, goneOpEvidence{}, "no signed residue report of the host: " + err.Error(), false
	}
	busy, why, final := judgeGoneOpResidue(res, t, readAt, g.now())
	if why != "" {
		why, final = fromSnapshot(res, readAt, since, why, final)
		return nil, goneOpEvidence{}, why, final
	}
	a, err := g.Prover.HeldOperationAnswer(ctx, HeldOperationQuery{Provider: t.provider, HostID: t.host, OpID: bytes.Clone(busy)})
	if err != nil {
		return nil, goneOpEvidence{}, "no signed answer of the host about the operation: " + err.Error(), false
	}
	op, why, final := judgeGoneOpAnswer(a, res, t, busy, readAt, g.now())
	if why != "" {
		if t.opID == nil {
			// The snapshot named the operation: it may have ended since, and
			// another one hold the placement. The answer about an operation
			// the request names is about now.
			why, final = fromSnapshot(res, readAt, since, why, final)
		}
		return nil, goneOpEvidence{}, why, final
	}
	stopped := unfinishedState(a.State)
	if stopped {
		if why, final := g.stoppedReleasable(t, res.EnrolmentID, busy, a.State); why != "" {
			return nil, goneOpEvidence{}, why, final
		}
	}
	// The record names the exact signed statements the identity was read
	// from.
	op.ResidueAnswerDigest, op.ResidueVerifiedAt = bytes.Clone(res.AnswerDigest), res.VerifiedAt
	op.OperationAnswerDigest, op.OperationVerifiedAt = bytes.Clone(a.AnswerDigest), a.VerifiedAt
	return op, goneOpEvidence{enrolment: bytes.Clone(res.EnrolmentID), store: bytes.Clone(res.StoreID), stopped: stopped}, "", false
}

// fresh reports whether an answer verified at at answers a request made at
// or after readAt and is at most PlacementEvidenceMaxAge old at now.
func fresh(at, readAt, now time.Time) bool {
	return !at.Before(readAt) && now.Sub(at) <= PlacementEvidenceMaxAge
}

// judgeGoneOpResidue judges the host's residue answer res for t: verified,
// from t's host, fresh, measured from a recent snapshot that lists t's
// placement as a record of t's Provider and (when it names an owner) of t's
// VirtualMachine, held by an operation, which is t's op_id when t names
// one. It returns that operation's op_id, or why not and whether that is
// final once the snapshot is not older than the operation (fromSnapshot).
func judgeGoneOpResidue(res PlacementResidueAnswer, t goneOpTarget, readAt, now time.Time) ([]byte, string, bool) {
	r := res.Report
	switch {
	case !res.Verified && !mutationOff(guardGoneOpVerified):
		return nil, "no verified signed residue report of the host", false
	case res.HostID != t.host && !mutationOff(guardGoneOpHost):
		return nil, "the signed residue report is not from the request's host", false
	case !fresh(res.VerifiedAt, readAt, now) && !mutationOff(guardGoneOpFresh):
		return nil, "the signed residue report is not fresh (asked before the VirtualMachine was read gone, or too old)", false
	case len(res.EnrolmentID) != recordIDLen || len(res.StoreID) != recordIDLen || len(res.AnswerDigest) != 32 || res.VerifiedAt.IsZero():
		return nil, "the signed residue answer names no enrolment, store or digest", false
	case (r == nil || r.GetState() != providerv1.ResidueReportState_RESIDUE_REPORT_STATE_MEASURED ||
		time.Duration(r.GetSnapshotAgeSeconds())*time.Second > PlacementResidueSnapshotMaxAge || r.GetOverLimit()) &&
		!mutationOff(guardGoneOpResidueMeasured):
		return nil, "the host's residue report holds no recent measured snapshot that lists every placement (upgrade the agent, " +
			"or wait for its snapshot)", false
	}
	var entry *providerv1.ResiduePlacement
	for _, e := range r.GetPlacements() {
		if e.GetVmUid() == t.vm.UID && bytes.Equal(e.GetBindingId(), t.binding) {
			entry = e
			break
		}
	}
	switch {
	case entry == nil:
		return nil, "the host's residue report does not list the placement", false
	case entry.GetProviderUid() != t.provider.UID && !mutationOff(guardGoneOpProvider):
		return nil, "the host records the placement for another Provider than the request's, or for none", true
	case entry.GetOwnerName() != "" && (entry.GetOwnerNamespace() != t.vm.Namespace || entry.GetOwnerName() != t.vm.Name) &&
		!mutationOff(guardGoneOpOwner):
		// The recorded owner is never named: it may be another tenant's.
		return nil, "the host recorded the placement for another VirtualMachine than the request names", true
	case len(entry.GetBusyOpId()) != recordIDLen:
		return nil, "no operation holds the placement on the host: there is nothing to settle", true
	case t.opID != nil && !bytes.Equal(entry.GetBusyOpId(), t.opID) && !mutationOff(guardGoneOpBusy):
		return nil, "the operation the request names does not hold the placement on the host", true
	}
	if t.opID != nil {
		return bytes.Clone(t.opID), "", false
	}
	return bytes.Clone(entry.GetBusyOpId()), "", false
}

// judgeGoneOpAnswer judges the host's signed answer a about op: verified,
// from t's host, fresh, signed under the residue answer's enrolment and
// store for an operation of that enrolment, about op, recording it held
// OUTCOME_UNKNOWN (or, for a release, unfinished: name then asks whether it
// is stopped) for t's VM uid and binding with a kind and an attempt. It
// returns the operation, or why not and whether that is final.
func judgeGoneOpAnswer(a PlacementOperationAnswer, res PlacementResidueAnswer, t goneOpTarget, op []byte,
	readAt, now time.Time) (*HostActionOperation, string, bool) {
	_, kindKnown := providerv1.OperationKind_name[int32(a.Kind)]
	switch {
	case !a.Verified && !mutationOff(guardGoneOpVerified):
		return nil, "no verified signed answer of the host about the operation", false
	case a.HostID != t.host && !mutationOff(guardGoneOpHost):
		return nil, "the signed answer about the operation is not from the request's host", false
	case !fresh(a.VerifiedAt, readAt, now) && !mutationOff(guardGoneOpFresh):
		return nil, "the signed answer about the operation is not fresh (asked before the VirtualMachine was read gone, or too old)", false
	case (!bytes.Equal(a.EnrolmentID, res.EnrolmentID) || !bytes.Equal(a.OpEnrolmentID, a.EnrolmentID)) &&
		!mutationOff(guardGoneOpSameEnrolment):
		return nil, "the host's answers are signed under different enrolments, or the operation is not of its active enrolment", false
	case !bytes.Equal(a.StoreID, res.StoreID) && !mutationOff(guardGoneOpSameStore):
		return nil, "the host's answers name different operation stores", false
	case len(a.AnswerDigest) != 32 || a.VerifiedAt.IsZero():
		return nil, "the signed answer about the operation names no digest", false
	case !bytes.Equal(a.OpID, op) && !mutationOff(guardGoneOpIdentity):
		return nil, "the signed answer is about another operation", false
	case unfinishedState(a.State) && !t.release && !mutationOff(guardGoneOpOutcomeUnknown):
		return nil, fmt.Sprintf("the host records the operation %s: operation_reinspect settles only one held with its outcome "+
			"unknown. %s", stateName(a.State), stoppedAdvice(op)), true
	case a.State != providerv1.OperationRecordState_OPERATION_RECORD_STATE_OUTCOME_UNKNOWN && !unfinishedState(a.State) &&
		!mutationOff(guardGoneOpOutcomeUnknown):
		return nil, fmt.Sprintf("the host records the operation %s, not held with its outcome unknown", stateName(a.State)), true
	case (a.VMUID != t.vm.UID || !bytes.Equal(a.BindingID, t.binding)) && !mutationOff(guardGoneOpIdentity):
		return nil, "the host recorded the operation for another VM or binding than the request's placement", true
	case a.Kind == providerv1.OperationKind_OPERATION_KIND_UNSPECIFIED || !kindKnown || a.Attempt == 0:
		return nil, "the host's answer names no operation kind or attempt", true
	}
	return &HostActionOperation{OpID: bytes.Clone(op), BindingID: bytes.Clone(t.binding), VMUID: t.vm.UID, Kind: a.Kind,
		Attempt: a.Attempt}, "", false
}

// errGoneRecordPending: the host's record of an operation action on a gone
// VirtualMachine is written by the request's evaluation (from the host's
// signed answers), never from a host answer the driver hands over.
var errGoneRecordPending = errors.New("the operation is named from the host's signed answers at the request's next evaluation")

// recordGoneOperation writes the record of host for run, an operation action
// on a gone VirtualMachine whose host has none yet: the operation named
// from the host's signed answers (GoneVMOperations.name), under the
// enrolment and the store that signed them, the log first. A wait is
// reported on the host and tried again at the next evaluation; a final
// verdict fails the host.
func (x *HostActionExecutor) recordGoneOperation(ctx context.Context, run *hostActionRun, host string) {
	x.mu.Lock()
	h := run.hosts[host]
	if h == nil || h.busy || h.record != nil || h.final || h.step == infrav1alpha1.HostStepApplied {
		x.mu.Unlock()
		return
	}
	h.busy = true
	x.mu.Unlock()
	defer x.release(h)
	op, ev, why, final := x.GoneVM.name(ctx, *run.gone)
	if why != "" {
		if final {
			x.fail(h, why, true)
			return
		}
		x.mu.Lock()
		h.reason = why
		x.mu.Unlock()
		return
	}
	rec, err := x.Authority.AppendHostAction(ctx, run.provider.UID, LogRecord{HostID: host, EnrolmentID: hex.EncodeToString(ev.enrolment),
		HostAction: &HostActionRecord{Action: run.action, RequestUID: run.uid, SpecDigest: run.digest,
			StoreID: hex.EncodeToString(ev.store), Operation: op}})
	if err != nil {
		x.mu.Lock()
		h.reason = fmt.Sprintf("write the host's host action record: %v", err)
		x.mu.Unlock()
		return
	}
	x.mu.Lock()
	h.record = &rec
	h.settle = settleHeld
	if ev.stopped {
		h.settle = settleStopped
	}
	h.reason = fmt.Sprintf("the host's signed answers name the operation %s (%s attempt %d)", hex.EncodeToString(op.OpID),
		strings.TrimPrefix(op.Kind.String(), "OPERATION_KIND_"), op.Attempt)
	x.mu.Unlock()
}
