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

// The release of a stopped operation of a gone VirtualMachine. An operation
// that was still ACCEPTED or EXECUTING when its VirtualMachine went away (a
// force-delete, orphan-on-delete, or a placement_delete whose own Delete was
// not finished by the request's notAfter) is stopped when a new manager term
// activates its epoch at the host: the host starts its next step only once
// the term adopts it, and nothing re-sends it.
//
// Its operation_release is consumed, recorded and approved like every other
// (hostaction_operation_gone.go). It differs in what is sent: the grant
// carries the host's record, and every delivery is preceded by the checks
// again (stoppedReady):
//
//   - the request's notAfter has not passed;
//   - the host's agent ends stopped operations;
//   - the host completed its activation of this term's epoch under the
//     record's enrolment, and listed the operation as not adopted;
//   - the VirtualMachine is still gone, read uncached.
//
// The host verifies the record (who signed it, for which host, request and
// operation) and decides again under its own store lock. It verifies no
// approval: those of a release are enforced by this manager only.
//
// The record can be used only while the signer that wrote it is the signer
// of the grants: a changed signer or authority generation ends the request
// Failed before anything is sent, with that reason, and a new request is
// needed.

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"

	infrav1alpha1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1alpha1"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// StoppedOperationProver says what this manager's current term knows of an
// operation a host has not finished (implemented by the manager's host
// attestation driver, from the host's verified answers; it asks no host).
type StoppedOperationProver interface {
	// OperationInherited reports whether host, under its active enrolment,
	// listed op (an op_id) as not adopted in its signed activation answers
	// at this term's epoch, and nothing re-sent it since: the host starts no
	// step of it. Otherwise why says why not, or why that is not known.
	OperationInherited(p ProviderRef, host string, enrolment, op []byte) (inherited bool, why string)
	// AgentAPIVersion is the agent API version of the host's last verified
	// host answer (0 when there is none).
	AgentAPIVersion(p ProviderRef, host string) uint32
}

// settleKind is how a release settles the operation its record names.
type settleKind int

const (
	// settleUnknown: not known yet (a restarted manager): the host is asked
	// before anything is sent.
	settleUnknown settleKind = iota
	// settleHeld: the operation is held with its outcome unknown, or
	// settled already: the grant carries no record.
	settleHeld
	// settleStopped: the operation is accepted or executing and stopped:
	// the grant carries the host's record.
	settleStopped
)

// unfinishedState reports whether a host records an operation in s as one
// it has not finished: accepted or executing.
func unfinishedState(s providerv1.OperationRecordState) bool {
	return s == providerv1.OperationRecordState_OPERATION_RECORD_STATE_ACCEPTED ||
		s == providerv1.OperationRecordState_OPERATION_RECORD_STATE_EXECUTING
}

// stoppedAdvice says how an unfinished operation op of a gone
// VirtualMachine ends.
func stoppedAdvice(op []byte) string {
	return fmt.Sprintf("While it runs, wait for it (repair the host if it does not go on). If a restart or change of the manager "+
		"stopped it, the Host's HostResidue condition names it: end it with an operation_release that names opID %s and bindingID",
		hex.EncodeToString(op))
}

// stoppedReleasable says why a release of the unfinished operation op, which
// its host records in state, cannot be consumed now ("" when it can), and
// whether that is final.
func (g *GoneVMOperations) stoppedReleasable(t goneOpTarget, enrolment, op []byte, state providerv1.OperationRecordState) (string, bool) {
	if t.opID == nil && !mutationOff(guardStoppedOpNamed) {
		return fmt.Sprintf("the host records the operation %s that holds the placement %s: a release of an operation that is not held "+
			"with its outcome unknown must name it (parameters.operation.opID); file a new request", hex.EncodeToString(op),
			stateName(state)), true
	}
	if why := g.stoppedNow(t, enrolment, op); why != "" {
		return fmt.Sprintf("the host records the operation %s %s, and %s", hex.EncodeToString(op), stateName(state), why), false
	}
	return "", false
}

// stoppedNow says why the unfinished operation op cannot be released now
// ("" when it can): the host's agent does not end stopped operations, or
// the operation is not known to be stopped.
func (g *GoneVMOperations) stoppedNow(t goneOpTarget, enrolment, op []byte) string {
	if v := g.Prover.AgentAPIVersion(t.provider, t.host); v < hostidentity.StoppedReleaseAgentAPIVersion && !mutationOff(guardStoppedAgentAPI) {
		return fmt.Sprintf("the host's agent does not end such an operation (agent API version %d, %d needed): upgrade the agent", v,
			hostidentity.StoppedReleaseAgentAPIVersion)
	}
	if ok, why := g.Prover.OperationInherited(t.provider, t.host, enrolment, op); !ok && !mutationOff(guardStoppedInherited) {
		return why
	}
	return ""
}

// stoppedReady says why the release run of a stopped operation cannot be
// sent to host now ("" when it can), and whether that is final. It runs
// immediately before every delivery.
func (x *HostActionExecutor) stoppedReady(ctx context.Context, run *hostActionRun, rec LogRecord) (string, bool) {
	if x.GoneVM == nil || x.GoneVM.Reader == nil || x.GoneVM.Prover == nil || run.goneTarget == nil {
		return "this manager cannot check the operation of a gone VirtualMachine; nothing was sent", false
	}
	enrolment, err := hex.DecodeString(rec.EnrolmentID)
	if err != nil {
		return "the record's enrolment does not decode", true
	}
	if why := x.GoneVM.stoppedNow(*run.goneTarget, enrolment, rec.HostAction.Operation.OpID); why != "" {
		return why + "; nothing was sent", false
	}
	if !mutationOff(guardStoppedVMGoneAtSend) {
		vm, err := vmWithUID(ctx, x.GoneVM.Reader, x.GoneVM.ListPageSize, run.goneTarget.vm)
		switch {
		case err != nil:
			return err.Error() + "; nothing was sent", false
		case vm != nil && !vm.DeletionTimestamp.IsZero():
			return "a VirtualMachine with the request's uid is being deleted; nothing was sent", false
		case vm != nil:
			return "a VirtualMachine with the request's uid exists again; nothing was sent", true
		}
	}
	// Last: the checks took time.
	if !x.clock().Before(run.notAfter) && !mutationOff(guardStoppedNotAfterAtSend) {
		return "the request's notAfter has passed; nothing was sent", true
	}
	return "", false
}

// refreshStopped asks the host, at an evaluation, what it records for the
// operation of a pending release of a gone VirtualMachine, unless the
// operation is known to be held (settleHeld): a restarted manager does not
// know which grant to send, and a stopped operation can be held or settled
// meanwhile (an agent restart, or a release whose answer was lost). Without
// a verified answer nothing changes, and nothing is sent while it is not
// known.
func (x *HostActionExecutor) refreshStopped(ctx context.Context, run *hostActionRun, host string) {
	x.mu.Lock()
	h := run.hosts[host]
	if h == nil || h.busy || h.record == nil || h.final || h.step == infrav1alpha1.HostStepApplied || h.settle == settleHeld {
		x.mu.Unlock()
		return
	}
	h.busy = true
	rec, known := *h.record, h.settle != settleUnknown
	x.mu.Unlock()
	defer x.release(h)
	set := func(k settleKind, reason string) {
		x.mu.Lock()
		defer x.mu.Unlock()
		if k != settleUnknown {
			h.settle = k
		}
		if reason != "" {
			h.reason = reason
		}
	}
	if x.GoneVM == nil || x.GoneVM.Prover == nil || rec.HostAction == nil || rec.HostAction.Operation == nil {
		return
	}
	op := rec.HostAction.Operation
	askedAt := x.GoneVM.now()
	a, err := x.GoneVM.Prover.HeldOperationAnswer(ctx, HeldOperationQuery{Provider: run.provider, HostID: host, OpID: bytes.Clone(op.OpID)})
	switch {
	case err != nil, !a.Verified, a.HostID != host, !fresh(a.VerifiedAt, askedAt, x.GoneVM.now()), !bytes.Equal(a.OpID, op.OpID):
		if !known {
			set(settleUnknown, "waiting for the host's signed answer about the operation; nothing is sent before it")
		}
	case unfinishedState(a.State):
		set(settleStopped, "")
	default:
		// Held, settled or not known to the host: the grant without a record
		// is answered with the operation's state, and changes only one that
		// is held.
		set(settleHeld, "")
	}
}

// ReasonRecordSignerChanged is the host reason of a release that ended
// because the record was signed by another signer, or at an earlier authority
// generation, than the grants are now (contracts.ErrRecordSignerChanged).
const ReasonRecordSignerChanged = "the authority's signer or generation changed after the request was recorded, so its host can no longer " +
	"verify the record; nothing was sent and the operation is unchanged: file a new operation_release (it needs new approvals)"
