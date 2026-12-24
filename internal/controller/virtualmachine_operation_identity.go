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
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/k8s"
	"github.com/projectbeskar/virtrigaud/internal/netclaim"
	"github.com/projectbeskar/virtrigaud/internal/obs/metrics"
	"github.com/projectbeskar/virtrigaud/internal/operation"
	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// Operation identity on the VirtualMachine controller (development builds
// only; ADR-0016 Part A, manager half). For a Provider whose spec.type
// requires operation identity (operation.RequiredProtection), the Create,
// Delete, Power (on, off, reboot, graceful shutdown) and Reconfigure of a VM
// are sent as signed operations, each in this order:
//
//  1. decide: a new attempt only when no attempt of any kind is in flight for
//     the VM and the latest attempt of the kind ended not performed (after a
//     backoff), or there is none; its op_id and digest salt are drawn once;
//  2. persist: the exact request bytes and salt in an intent Secret
//     (operation_intent.go), then the attempt marker in phase Prepared on
//     status.operationAttempts, with JSON Patch test preconditions on the
//     markers (and placement, and id) this reconcile read;
//  3. transmit: the stored bytes under a freshly minted grant; a re-send of
//     the attempt (after a transport error, a lost reply or a restart) sends
//     the same bytes with the same op_id;
//  4. close: Sent with the task reference, then Terminal with the typed
//     outcome, then the intent Secret is deleted.
//
// At most one attempt of any kind is in flight per VM: it is driven to its
// end before anything else is decided (reconcileIdentityGate, identityDelete).
// The other operation kinds of the provider contract have no signed path and
// are refused locally (virtualmachine_operation_identity_kinds.go).
//
// Every other Provider never enters this file: no marker, no intent Secret,
// no envelope, and its capabilities 31-34 are not read here.

// operationCrashPoint names a point of the attempt lifecycle at which a test
// can stop the reconcile as if the manager died there, and a development
// manager can exit (--dev-crash-at, dev_crash.go).
type operationCrashPoint string

// The crash points of the attempt lifecycle (tests, and --dev-crash-at in
// development builds; their values are the flag's point names).
const (
	// crashAfterPrepared: the marker is Prepared, nothing sent.
	crashAfterPrepared operationCrashPoint = "after-prepared"
	// crashAfterClaimsAcquired: the VM's address claims are acquired
	// (Reserved), not marked InUse; no marker, nothing sent.
	crashAfterClaimsAcquired operationCrashPoint = "after-claims-acquired"
	// crashAfterClaimsInUse: the claims are InUse; no marker, nothing sent.
	crashAfterClaimsInUse operationCrashPoint = "after-claims-in-use"
	// crashAfterSend: the operation was sent, its answer not recorded.
	crashAfterSend operationCrashPoint = "after-send"
	// crashAfterReply: a signed outcome was read, the marker not Terminal.
	crashAfterReply operationCrashPoint = "after-reply"
	// crashBeforeRetireCover: an applied retirement answer was verified,
	// the host ledger not yet raised over it.
	crashBeforeRetireCover operationCrashPoint = "before-retire-cover"
	// crashAfterTerminal: the marker is Terminal, the intent Secret not
	// deleted.
	crashAfterTerminal operationCrashPoint = "after-terminal"
)

// errOperationCrashed is what a reconcile stopped at a crash point returns.
var errOperationCrashed = errors.New("stopped at an injected crash point")

// Requeue intervals of operation identity.
const (
	// operationPollInterval is how often an operation in flight is polled.
	operationPollInterval = 5 * time.Second
	// operationHoldRecheckInterval is how often a held attempt is asked
	// about (or re-sent with the same op_id) again.
	operationHoldRecheckInterval = blockedRetryMax
)

// outcomeOperationRelease is the outcome reason of an attempt an approved
// recovery request released at its host (a FailedDirty whose VM admits a
// Delete only).
const outcomeOperationRelease = "operation_release"

// releasedDelete reports whether prev, the latest attempt of kind, is a
// Delete released by an approved recovery request: a new Delete attempt
// may follow. The host is the authority: it admits the Delete only when its
// own record of prev says the same.
func releasedDelete(prev *infravirtrigaudiov1beta1.OperationAttempt, kind contracts.OperationKind) bool {
	return kind == contracts.OperationKindDelete && prev.Kind == infravirtrigaudiov1beta1.OperationAttemptKindDelete &&
		prev.Outcome == infravirtrigaudiov1beta1.OperationAttemptOutcomeFailedDirty && prev.OutcomeReason == outcomeOperationRelease
}

// operationHoldRecovery ends every operation-identity hold message.
var operationHoldRecovery = fmt.Sprintf("no new attempt is sent; to release the VirtualMachine after checking its host by hand, "+
	"set %s=true (or %s=true) and delete it (docs/operation-grants-manager.md)",
	infravirtrigaudiov1beta1.VirtualMachineOrphanOnDeleteAnnotation, forceDeleteAnnotation)

// Messages of operation-identity conditions. None of them carries request
// bytes, a salt or an identifier beyond reason codes.
var (
	msgOperationSignerUnavailable = "the Provider requires operation identity and this manager has no operation signer " +
		"(a release build has none; a development build needs --" + operation.DevSignerKeyFileFlagName + "): nothing is sent to it"
	msgOperationStateLost = "the VM records a binding or a provider id but no attempt marker of its Create " +
		"(status.operationAttempts was edited or restored); " + operationHoldRecovery
	msgOperationIntentLost = "an attempt in flight names an operation-intent Secret that does not exist " +
		"(for example after an etcd restore), so it cannot be re-sent with its exact request; " + operationHoldRecovery
	msgOperationFailedDirty    = "the Provider reported that the operation failed after an irreversible step began; " + operationHoldRecovery
	msgOperationUnknownToAgent = "the host has no record of the operation's task, which proves nothing about the operation; " +
		operationHoldRecovery
	msgOperationIntentTampered = "the stored intent of an attempt in flight failed its authenticity or consistency checks; " +
		"nothing is sent and the Secret is kept as evidence; " + operationHoldRecovery
	msgOperationHostRevoked = "the host of an attempt in flight is revoked (its Host's spec.revoked is true, or its agent enrolment " +
		"is retired), so the enrolment the attempt's stored intent names is no longer current; nothing is sent to it and the intent " +
		"Secret is kept as evidence; " + operationHoldRecovery
	msgOperationRequestTooLarge = "the operation's request is larger than an operation-intent Secret may hold " +
		"(reduce the cloud-init user data); nothing is sent"
	msgOperationProviderMismatch = "the host refused the operation as coming from another Provider than the one it is enrolled with; " +
		"the same attempt is re-sent periodically; " + operationHoldRecovery
)

// identityRequired reports whether the manager requires operation identity
// for provider's mutating calls: from its immutable spec.type only.
func identityRequired(provider *infravirtrigaudiov1beta1.Provider) bool {
	return provider != nil && operation.RequiredProtection(provider.Spec.Type) == operation.ProtectionIdentity
}

// operationHintMismatch checks what a Provider advertises (capabilities
// 31-34, unauthenticated hints) against the protection required for it. It
// returns "" when they match, or why they do not. A Provider that requires
// operation identity must advertise supports_ and requires_operation_identity;
// one that requires none must advertise neither; any fencing gate is a
// mismatch (fencing is not implemented). The required protection is never
// lowered to match.
func operationHintMismatch(required operation.Protection, caps contracts.Capabilities) string {
	switch {
	case caps.SupportsFencing || caps.RequiresFencing:
		return "the Provider advertises fencing, which this manager does not implement"
	case required == operation.ProtectionIdentity && (!caps.SupportsOperationIdentity || !caps.RequiresOperationIdentity):
		return "the Provider's type requires operation identity, but the Provider does not advertise that it supports and requires it"
	case required == operation.ProtectionNone && (caps.SupportsOperationIdentity || caps.RequiresOperationIdentity):
		return "the Provider advertises operation identity, which its type does not use"
	}
	return ""
}

// attemptKindOf is the CRD kind of a contracts operation kind.
func attemptKindOf(kind contracts.OperationKind) infravirtrigaudiov1beta1.OperationAttemptKind {
	return infravirtrigaudiov1beta1.OperationAttemptKind(kind)
}

// findAttempt returns a copy of vm's attempt marker of kind, or nil.
func findAttempt(vm *infravirtrigaudiov1beta1.VirtualMachine, kind contracts.OperationKind) *infravirtrigaudiov1beta1.OperationAttempt {
	for i := range vm.Status.OperationAttempts {
		if vm.Status.OperationAttempts[i].Kind == attemptKindOf(kind) {
			a := vm.Status.OperationAttempts[i]
			return &a
		}
	}
	return nil
}

// inFlightAttempt returns a copy of vm's non-terminal attempt marker, or nil.
// There is at most one: a new attempt is written only when none is in flight.
func inFlightAttempt(vm *infravirtrigaudiov1beta1.VirtualMachine) *infravirtrigaudiov1beta1.OperationAttempt {
	for i := range vm.Status.OperationAttempts {
		if vm.Status.OperationAttempts[i].Phase != infravirtrigaudiov1beta1.OperationAttemptPhaseTerminal {
			a := vm.Status.OperationAttempts[i]
			return &a
		}
	}
	return nil
}

// notPerformed reports whether outcome says the attempt was definitely not
// performed, so a new attempt may follow (after a backoff).
func notPerformed(outcome infravirtrigaudiov1beta1.OperationAttemptOutcome) bool {
	switch outcome {
	case infravirtrigaudiov1beta1.OperationAttemptOutcomeRetired, infravirtrigaudiov1beta1.OperationAttemptOutcomeFailedClean,
		infravirtrigaudiov1beta1.OperationAttemptOutcomeCancelled, infravirtrigaudiov1beta1.OperationAttemptOutcomeRejected:
		return true
	}
	return false
}

// bindingIDOf is vm's placement binding id, or "".
func bindingIDOf(vm *infravirtrigaudiov1beta1.VirtualMachine) string {
	if vm.Status.Placement == nil {
		return ""
	}
	return vm.Status.Placement.BindingID
}

// stateLost reports whether vm records a binding or an id but no Create
// marker: its status was edited or restored, and a new attempt must not be
// minted in the gap.
//
// It also reports a VM that records a provider id, a confirmed host or a
// Bound placement while its Create marker is not Succeeded: the operator
// records those only in the write that makes the Create Succeeded, so the
// status was edited (for example a Succeeded marker rewritten as not
// performed, which would otherwise start a new Create).
func stateLost(vm *infravirtrigaudiov1beta1.VirtualMachine) bool {
	c := findAttempt(vm, contracts.OperationKindCreate)
	if c == nil {
		return vm.Status.ID != "" || bindingIDOf(vm) != "" || boundHost(vm) != ""
	}
	if c.Outcome == infravirtrigaudiov1beta1.OperationAttemptOutcomeSucceeded {
		return false
	}
	placed := k8s.GetCondition(vm.Status.Conditions, k8s.ConditionPlaced)
	return vm.Status.ID != "" || boundHost(vm) != "" ||
		(placed != nil && placed.Status == metav1.ConditionTrue && placed.Reason == k8s.ReasonBound)
}

// attemptDelivered reports whether phase records that the Provider accepted
// the attempt's operation and its outcome is not known yet: Sent, or
// Accepted, which is Sent with the host agent's receipt. Accepted is reserved
// and not written yet; an attempt in it is driven exactly as a Sent one.
func attemptDelivered(phase infravirtrigaudiov1beta1.OperationAttemptPhase) bool {
	return phase == infravirtrigaudiov1beta1.OperationAttemptPhaseSent || phase == infravirtrigaudiov1beta1.OperationAttemptPhaseAccepted
}

// deleteAwaitingRelease reports whether a is a Delete recorded Succeeded
// whose VM still holds its finalizer: its intent Secret is kept until the
// finalizer is released, as the evidence the release is checked against.
func deleteAwaitingRelease(vm *infravirtrigaudiov1beta1.VirtualMachine, a *infravirtrigaudiov1beta1.OperationAttempt) bool {
	return a.Kind == infravirtrigaudiov1beta1.OperationAttemptKindDelete && a.Phase == infravirtrigaudiov1beta1.OperationAttemptPhaseTerminal &&
		a.Outcome == infravirtrigaudiov1beta1.OperationAttemptOutcomeSucceeded &&
		controllerutilContains(vm.Finalizers, infravirtrigaudiov1beta1.VirtualMachineFinalizer)
}

// controllerutilContains reports whether list holds v.
func controllerutilContains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// attemptRetryWait is how long after a not-performed attempt a's terminal
// transition the next attempt waits: blockedRetryMin doubling per attempt,
// at most blockedRetryMax.
//
// A lastTransitionTime in the future (an edited status) counts as now, so the
// wait never exceeds blockedRetryMax.
func attemptRetryWait(a *infravirtrigaudiov1beta1.OperationAttempt, now time.Time) time.Duration {
	wait := blockedRetryMin
	for i := int64(1); i < a.Attempt && wait < blockedRetryMax; i++ {
		wait *= 2
	}
	wait = min(wait, blockedRetryMax)
	since := now.Sub(a.LastTransitionTime.Time)
	if since < 0 {
		since = 0
	}
	return min(max(wait-since, 0), blockedRetryMax)
}

// operationOutcomeHostCapacity is the outcome reason a per-host agent signs
// for an operation that failed clean because the host had no room for it
// (its VM leaf cap is reached).
const operationOutcomeHostCapacity = "host_capacity"

// operationOutcomeNotPerformed is the outcome reason a per-host agent signs
// for an operation whose failing step it recorded definitely not performed.
// A FailedDirty with this reason does not hold the VM on its host (every
// earlier step is done and that step did nothing): the host admits the VM's
// Delete, which removes what the earlier steps left.
const operationOutcomeNotPerformed = "not_performed"

// msgCreateFailedDirtyNotPerformed is the hold message of a VM whose Create
// failed dirty with operationOutcomeNotPerformed. orphan-on-delete and
// force-delete never reach the host: they would leave the prepared storage,
// the VM's uid, cgroup leaf, records and runtime directory there (a uid
// binding counts against the host's VM cap) and the address claims
// Orphaned, while a plain delete removes all of it through the host.
var msgCreateFailedDirtyNotPerformed = "the host reported that the Create failed on a step it did not perform, after earlier " +
	"steps prepared the VM's storage and host resources; no new attempt is sent. Delete the VirtualMachine without " +
	fmt.Sprintf("%s or %s: its host's Delete removes them and the VM's network address claims are released with the host's ",
		infravirtrigaudiov1beta1.VirtualMachineOrphanOnDeleteAnnotation, forceDeleteAnnotation) +
	"proof; orphan-on-delete and force-delete leave them on the host and the claims Orphaned (docs/operation-grants-manager.md)"

// createDirtyNotPerformed reports whether a is a Create attempt that ended
// FailedDirty with the host's not_performed reason (guard
// dirty-create-delete-guidance: only that reason).
func createDirtyNotPerformed(a *infravirtrigaudiov1beta1.OperationAttempt) bool {
	return a != nil && a.Kind == infravirtrigaudiov1beta1.OperationAttemptKindCreate &&
		a.Outcome == infravirtrigaudiov1beta1.OperationAttemptOutcomeFailedDirty &&
		(a.OutcomeReason == operationOutcomeNotPerformed || mutationOff(guardDirtyCreateDeleteGuidance))
}

// msgCreateFailedDirtyReleased is the hold message of a VM whose Create an
// approved operation_release recovery request ended at its host
// (FailedDirty with outcomeOperationRelease): the host admits the VM's
// Delete and nothing else, so a plain delete removes what the Create left
// on the host, as for a Create that failed on a step it did not perform.
var msgCreateFailedDirtyReleased = "an approved operation_release ended the VM's Create at its host; the host admits the VM's Delete " +
	"and nothing else, and no new attempt is sent. Delete the VirtualMachine without " +
	fmt.Sprintf("%s or %s: its host's Delete removes what the Create left there and the VM's network address claims are released "+
		"with the host's ", infravirtrigaudiov1beta1.VirtualMachineOrphanOnDeleteAnnotation, forceDeleteAnnotation) +
	"proof; orphan-on-delete and force-delete leave them on the host and the claims Orphaned (docs/operation-grants-manager.md)"

// createDirtyReleased reports whether a is a Create attempt that an
// approved operation_release ended at its host (FailedDirty with
// outcomeOperationRelease, the reason the host signs for it).
func createDirtyReleased(a *infravirtrigaudiov1beta1.OperationAttempt) bool {
	return a != nil && a.Kind == infravirtrigaudiov1beta1.OperationAttemptKindCreate &&
		a.Outcome == infravirtrigaudiov1beta1.OperationAttemptOutcomeFailedDirty && a.OutcomeReason == outcomeOperationRelease
}

// failedDirtyMessage is the hold message of a, an attempt that ended
// FailedDirty: a Create whose failing step was not performed
// (createDirtyNotPerformed), or that an approved operation_release ended
// (createDirtyReleased), is released by a plain delete; every other one
// needs the operator.
func failedDirtyMessage(a *infravirtrigaudiov1beta1.OperationAttempt) string {
	switch {
	case createDirtyNotPerformed(a):
		return msgCreateFailedDirtyNotPerformed
	case createDirtyReleased(a):
		return msgCreateFailedDirtyReleased
	}
	return msgOperationFailedDirty
}

// createDirtyDeleteNow reports whether a, the attempt in flight that a
// deletion's reconcile just drove, is now a Create that ended FailedDirty
// with a reason whose VM its host admits a Delete of (not_performed, or an
// approved operation_release), or a Delete that an approved
// operation_release ended (deleteReleasedNow): the Delete is sent (again) at
// once, not after the FailedDirty hold's re-check interval. Every other
// FailedDirty keeps its hold interval.
func createDirtyDeleteNow(vm *infravirtrigaudiov1beta1.VirtualMachine, a *infravirtrigaudiov1beta1.OperationAttempt) bool {
	if a != nil && a.Kind == infravirtrigaudiov1beta1.OperationAttemptKindDelete {
		return deleteReleasedNow(vm, a)
	}
	if a == nil || a.Kind != infravirtrigaudiov1beta1.OperationAttemptKindCreate {
		return false
	}
	c := findAttempt(vm, contracts.OperationKindCreate)
	if c == nil || c.OpID != a.OpID || c.Phase != infravirtrigaudiov1beta1.OperationAttemptPhaseTerminal {
		return false
	}
	return c.Outcome == infravirtrigaudiov1beta1.OperationAttemptOutcomeFailedDirty &&
		(c.OutcomeReason == operationOutcomeNotPerformed || c.OutcomeReason == outcomeOperationRelease)
}

// deleteReleasedNow reports whether a, the attempt in flight that a
// deletion's reconcile just drove, is now a Delete that an approved
// operation_release ended at its host (FailedDirty, releasedDelete): a new
// Delete attempt follows at once, not after the hold's re-check interval.
func deleteReleasedNow(vm *infravirtrigaudiov1beta1.VirtualMachine, a *infravirtrigaudiov1beta1.OperationAttempt) bool {
	d := findAttempt(vm, contracts.OperationKindDelete)
	if d == nil || d.OpID != a.OpID || d.Phase != infravirtrigaudiov1beta1.OperationAttemptPhaseTerminal {
		return false
	}
	return releasedDelete(d, contracts.OperationKindDelete)
}

// retryBackoffCondition is the Ready reason and message of a VM whose latest
// attempt a was not performed and whose next attempt is sent after wait:
// ReasonOperationHostAtCapacity when the host refused it for capacity (a
// FailedClean with outcome reason host_capacity), ReasonOperationRetryBackoff
// otherwise.
func retryBackoffCondition(a *infravirtrigaudiov1beta1.OperationAttempt, wait time.Duration) (string, string) {
	if a.Outcome == infravirtrigaudiov1beta1.OperationAttemptOutcomeFailedClean && a.OutcomeReason == operationOutcomeHostCapacity {
		return k8s.ReasonOperationHostAtCapacity, fmt.Sprintf("%s attempt %d was not performed: host %s has no room for it now (%s: its VM limit, or the space of its storage pool); "+
			"attempt %d is sent in %s", a.Kind, a.Attempt, a.HostID, a.OutcomeReason, a.Attempt+1, wait.Round(time.Second))
	}
	return k8s.ReasonOperationRetryBackoff, fmt.Sprintf("%s attempt %d was not performed (%s); attempt %d is sent in %s",
		a.Kind, a.Attempt, a.Outcome, a.Attempt+1, wait.Round(time.Second))
}

// identityStatusWrite is one write of operation-identity status fields:
// the new markers, and optionally the new placement and id. It is sent as a
// JSON Patch on the status subresource whose test operations require the
// markers, placement and id to be as this reconcile read them.
type identityStatusWrite struct {
	attempts     []infravirtrigaudiov1beta1.OperationAttempt
	setPlacement bool
	placement    *infravirtrigaudiov1beta1.PlacementStatus
	setID        bool
	id           string
	// resources, when set, replaces status.currentResources (a Reconfigure
	// or a Create that Succeeded records its size in the write that makes it
	// Terminal).
	resources *infravirtrigaudiov1beta1.VirtualMachineResources
}

// rawJSON encodes v; an empty marker list encodes as null (it is not stored).
func rawJSON(v any) (json.RawMessage, error) {
	if a, ok := v.([]infravirtrigaudiov1beta1.OperationAttempt); ok && len(a) == 0 {
		return json.RawMessage("null"), nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("encode status patch value: %w", err)
	}
	return b, nil
}

// writeIdentityStatus applies w to vm through the status subresource, with
// test preconditions on what vm holds. On success vm carries the written
// fields and the new resourceVersion; on any error nothing of w is in vm,
// and the caller must not act as if it were written.
func (r *VirtualMachineReconciler) writeIdentityStatus(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine,
	w identityStatusWrite) error {
	var ops []jsonPatchOp
	add := func(op, path string, v any) error {
		raw, err := rawJSON(v)
		if err != nil {
			return err
		}
		ops = append(ops, jsonPatchOp{Op: op, Path: path, Value: raw})
		return nil
	}
	if err := add("test", "/status/operationAttempts", vm.Status.OperationAttempts); err != nil {
		return err
	}
	if w.setPlacement {
		if err := add("test", "/status/placement", vm.Status.Placement); err != nil {
			return err
		}
	}
	if w.setID {
		var id any
		if vm.Status.ID != "" {
			id = vm.Status.ID
		}
		if err := add("test", "/status/id", id); err != nil {
			return err
		}
	}
	if err := add("add", "/status/operationAttempts", w.attempts); err != nil {
		return err
	}
	if w.setPlacement {
		if err := add("add", "/status/placement", w.placement); err != nil {
			return err
		}
	}
	if w.setID {
		if err := add("add", "/status/id", w.id); err != nil {
			return err
		}
	}
	if w.resources != nil {
		if err := add("add", "/status/currentResources", w.resources); err != nil {
			return err
		}
	}
	body, err := json.Marshal(ops)
	if err != nil {
		return fmt.Errorf("encode status patch: %w", err)
	}
	obj := vm.DeepCopy()
	if err := r.Status().Patch(ctx, obj, client.RawPatch(types.JSONPatchType, body)); err != nil {
		return fmt.Errorf("write the operation attempt of VirtualMachine %s/%s: %w", vm.Namespace, vm.Name, err)
	}
	vm.ResourceVersion = obj.ResourceVersion
	vm.Status.OperationAttempts = obj.Status.OperationAttempts
	vm.Status.Placement = obj.Status.Placement
	vm.Status.ID = obj.Status.ID
	vm.Status.CurrentResources = obj.Status.CurrentResources
	// The Reboot attempt marker as now stored is what a later conflicting
	// reboot write is checked against (writeRebootStatus).
	noteRebootAttemptBaseline(ctx, vm)
	return nil
}

// withAttempt is vm's markers with a replacing the marker of its kind.
func withAttempt(vm *infravirtrigaudiov1beta1.VirtualMachine, a infravirtrigaudiov1beta1.OperationAttempt) []infravirtrigaudiov1beta1.OperationAttempt {
	out := make([]infravirtrigaudiov1beta1.OperationAttempt, 0, len(vm.Status.OperationAttempts)+1)
	replaced := false
	for _, cur := range vm.Status.OperationAttempts {
		if cur.Kind == a.Kind {
			out = append(out, a)
			replaced = true
			continue
		}
		out = append(out, cur)
	}
	if !replaced {
		out = append(out, a)
	}
	return out
}

// markerNotStored reports whether the VM as the API server has it now
// certainly carries no attempt marker of op_id opID (after a marker write
// failed, whatever the error). Any doubt (the read failed) answers false.
func (r *VirtualMachineReconciler) markerNotStored(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine, opID string) bool {
	live, gone, err := r.readLiveVM(ctx, vm)
	if err != nil {
		return false
	}
	if gone {
		return true
	}
	for _, a := range live.Status.OperationAttempts {
		if a.OpID == opID {
			return false
		}
	}
	return true
}

// operationCrashed reports whether a test stops the reconcile at point (as if
// the manager died there). Release managers have no hook; a development
// manager has one only with --dev-crash-at (ArmDevCrash).
func (r *VirtualMachineReconciler) operationCrashed(ctx context.Context, point operationCrashPoint) bool {
	return r.operationCrashHook != nil && r.operationCrashHook(ctx, point)
}

// holdOperation records Ready=False with reason and msg (and, for a VM not
// being deleted, Provisioning=False with the same), writes the status, and
// returns a requeue after.
func (r *VirtualMachineReconciler) holdOperation(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine,
	reason, msg string, after time.Duration) ctrl.Result {
	fields := []any{"reason", reason}
	if a := inFlightAttempt(vm); a != nil {
		// A hold of an attempt in flight names the operation (the caller
		// holds no Provider, so the line carries no epoch: the lines that
		// lead to the hold do).
		fields = append(fields, logKeyOpID, a.OpID)
	}
	log.FromContext(ctx).Info("Operation-identity hold", fields...)
	k8s.SetReadyCondition(&vm.Status.Conditions, metav1.ConditionFalse, reason, msg, vm.Generation)
	r.updateStatus(ctx, vm)
	return ctrl.Result{RequeueAfter: after}
}

// stillExecutingAfter is how long after its delivery an attempt its host
// signs still running is reported, for a VM being deleted, as
// OperationStillExecuting, with what the host reports, instead of
// OperationInProgress: longer than a usual delete,
// whose guest has a minute to shut down.
const stillExecutingAfter = 2 * time.Minute

// forceReleaseExecutingAfter is how long after an attempt's delivery an
// operator's force-delete releases the VM although the attempt is still
// running on its host. It is the per-host agent's default step deadline
// (opstore.DefaultStepDeadline): no single step of a healthy operation runs
// longer, so a force-delete never overtakes an ordinary slow step, and an
// operation that waits on its host without an end no longer keeps the
// VirtualMachine for ever.
const forceReleaseExecutingAfter = 10 * time.Minute

// deliveredFor is how long ago the attempt a was delivered (its Sent
// transition; one in the future counts as now).
func (r *VirtualMachineReconciler) deliveredFor(a *infravirtrigaudiov1beta1.OperationAttempt) time.Duration {
	return max(r.now().Sub(a.LastTransitionTime.Time), 0)
}

// forceReleasesExecuting reports whether an honoured force-delete releases vm
// although the attempt it waits for is still in flight: the attempt was
// delivered at least forceReleaseExecutingAfter ago.
func (r *VirtualMachineReconciler) forceReleasesExecuting(vm *infravirtrigaudiov1beta1.VirtualMachine) bool {
	a := inFlightAttempt(vm)
	return a != nil && attemptDelivered(a.Phase) && r.deliveredFor(a) >= forceReleaseExecutingAfter
}

// operationExecuting records that a, delivered, is still running by its
// host's signed answer: OperationInProgress, and, for a VM being deleted,
// OperationStillExecuting once it takes longer than usual or a force-delete
// waits for it. The message changes only with its facts, so an unchanged wait
// writes no status.
func (r *VirtualMachineReconciler) operationExecuting(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine,
	ia identityAttempt, a *infravirtrigaudiov1beta1.OperationAttempt) ctrl.Result {
	late := r.deliveredFor(a) >= stillExecutingAfter
	if vm.DeletionTimestamp.IsZero() || (!late && !ia.force) {
		return r.operationInProgress(ctx, vm, a, operationPollInterval)
	}
	msg := fmt.Sprintf("%s attempt %d was delivered at %s and its host still reports it running; the host finishes it by itself "+
		"once it can", a.Kind, a.Attempt, a.LastTransitionTime.UTC().Format(time.RFC3339))
	if late {
		if cause, err := r.hostGateCause(ctx, ia.providerCR, a.HostID, "running operation"); err == nil && cause != "" {
			msg += fmt.Sprintf(". Host %s is not Ready: %s", a.HostID, cause)
		}
	}
	at := a.LastTransitionTime.Add(forceReleaseExecutingAfter).UTC().Format(time.RFC3339)
	if ia.force {
		msg += fmt.Sprintf(". %s=true is set; it is honoured at %s if this still runs then", forceDeleteAnnotation, at)
	} else {
		msg += fmt.Sprintf(". To release the VirtualMachine without waiting: %s=true (honoured from %s), or %s=true (at once); "+
			"either can leave the VM on its host (docs/operation-grants-manager.md)", forceDeleteAnnotation, at,
			infravirtrigaudiov1beta1.VirtualMachineOrphanOnDeleteAnnotation)
	}
	k8s.SetReadyCondition(&vm.Status.Conditions, metav1.ConditionFalse, k8s.ReasonOperationStillExecuting, msg, vm.Generation)
	r.updateStatus(ctx, vm)
	return ctrl.Result{RequeueAfter: operationPollInterval}
}

// operationInProgress records that an operation of a is in flight.
func (r *VirtualMachineReconciler) operationInProgress(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine,
	a *infravirtrigaudiov1beta1.OperationAttempt, after time.Duration) ctrl.Result {
	msg := fmt.Sprintf("%s attempt %d is in flight (%s)", a.Kind, a.Attempt, a.Phase)
	k8s.SetReadyCondition(&vm.Status.Conditions, metav1.ConditionFalse, k8s.ReasonOperationInProgress, msg, vm.Generation)
	if vm.DeletionTimestamp.IsZero() {
		k8s.SetProvisioningCondition(&vm.Status.Conditions, metav1.ConditionTrue, k8s.ReasonOperationInProgress, msg, vm.Generation)
	}
	r.updateStatus(ctx, vm)
	return ctrl.Result{RequeueAfter: after}
}

// attemptStep is the outcome of one step of an attempt.
type attemptStep int

const (
	// stepWaiting: the attempt is in flight, held, or waiting for a write; res
	// says when to look again.
	stepWaiting attemptStep = iota
	// stepSucceeded: the attempt is Terminal and Succeeded.
	stepSucceeded
	// stepNotPerformed: the attempt is Terminal and was not performed; a new
	// one follows after its backoff.
	stepNotPerformed
	// stepHeld: the attempt is held for an operator.
	stepHeld
)

// identityAttempt carries what one reconcile needs to drive an attempt.
type identityAttempt struct {
	providerCR *infravirtrigaudiov1beta1.Provider
	instance   contracts.Provider
	sender     contracts.OperationSender
	// reader asks hosts for signed answers about the attempt.
	reader  contracts.HostAnswerReader
	vmClass *infravirtrigaudiov1beta1.VMClass
	// deleteRef is the VM reference a Delete attempt must name (set by
	// identityDelete); a stored Delete intent naming another is tampered.
	deleteRef *contracts.VMRef
	// force is set by identityDelete when the operator's force-delete of the
	// VM is honoured (forceDeleteHonoured).
	force bool
	// result is what this reconcile learned about the attempt it drove
	// (shared by the copies of the identityAttempt).
	result *attemptResult
	// networkRefusal is why the VM's network attachments ask for a security
	// control the Provider does not enforce ("" when they do not): an
	// in-flight Create is then never sent again (networkRefusedCreate).
	networkRefusal string
}

// attemptResult is what one reconcile learned about the attempt it drove: the
// verified prepared operation, and the Provider's answer when the outcome came
// from a send (nil when it came from a task).
type attemptResult struct {
	prepared *contracts.PreparedOperation
	answer   *contracts.OperationAnswer
}

// identityAttemptFor checks the Provider's client and advertised capabilities
// for an operation-identity reconcile of vm. ok is false when vm was held (or
// must wait), with res to return.
func (r *VirtualMachineReconciler) identityAttemptFor(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine,
	providerCR *infravirtrigaudiov1beta1.Provider, instance contracts.Provider) (identityAttempt, ctrl.Result, bool) {
	sender, ok := instance.(contracts.OperationSender)
	if !ok || r.OperationIntentAuth == nil {
		return identityAttempt{}, r.holdOperation(ctx, vm, k8s.ReasonOperationSignerUnavailable, msgOperationSignerUnavailable,
			operationHoldRecheckInterval), false
	}
	reporter, ok := instance.(contracts.CapabilityReporter)
	if !ok {
		return identityAttempt{}, r.holdOperation(ctx, vm, k8s.ReasonOperationIdentityMismatch,
			"the Provider's client reports no capabilities, so its advertised operation identity cannot be checked; nothing is sent",
			operationHoldRecheckInterval), false
	}
	caps, err := reporter.GetCapabilities(ctx)
	if err != nil {
		log.FromContext(ctx).Info("Cannot read the Provider's capabilities; nothing is sent until they are read", "error", err.Error())
		k8s.SetReadyCondition(&vm.Status.Conditions, metav1.ConditionFalse, k8s.ReasonProviderError,
			"Cannot read the provider's capabilities: "+providerFailureDetail(err), vm.Generation)
		r.updateStatus(ctx, vm)
		return identityAttempt{}, ctrl.Result{RequeueAfter: providerErrorRetryInterval}, false
	}
	if why := operationHintMismatch(operation.ProtectionIdentity, caps); why != "" {
		return identityAttempt{}, r.holdOperation(ctx, vm, k8s.ReasonOperationIdentityMismatch,
			why+"; the manager never lowers the protection it requires: nothing is sent until the Provider advertises a match",
			operationHoldRecheckInterval), false
	}
	reader, ok := instance.(contracts.HostAnswerReader)
	if !ok || r.HostAnswers == nil {
		return identityAttempt{}, r.holdOperation(ctx, vm, k8s.ReasonOperationHostAnswerUnavailable, msgHostAnswersUnavailable,
			operationHoldRecheckInterval), false
	}
	return identityAttempt{providerCR: providerCR, instance: instance, sender: sender, reader: reader, result: &attemptResult{}},
		ctrl.Result{}, true
}

// reconcileIdentityGate runs, for a VM of a Provider that requires operation
// identity, before anything else is sent for it: it checks the Provider's
// client and advertised capabilities, holds a VM whose markers were lost, and
// drives an attempt in flight until it is over. handled is false when the
// reconcile goes on as usual (it then reaches startIdentityAttempt for a
// Create). networks are the VM's network attachments: when they ask for a
// security control the Provider does not enforce, an in-flight Create is
// never sent again (network_attachment_refusal.go).
func (r *VirtualMachineReconciler) reconcileIdentityGate(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine,
	providerCR *infravirtrigaudiov1beta1.Provider, instance contracts.Provider,
	vmClass *infravirtrigaudiov1beta1.VMClass, networks []*infravirtrigaudiov1beta1.VMNetworkAttachment) (ctrl.Result, bool, error) {
	ia, res, ok := r.identityAttemptFor(ctx, vm, providerCR, instance)
	if !ok {
		return res, true, nil
	}
	ia.vmClass = vmClass
	ia.networkRefusal = unsupportedNetworkRefusal(providerCR, networks)
	if stateLost(vm) {
		return r.holdOperation(ctx, vm, k8s.ReasonOperationStateLost, msgOperationStateLost, operationHoldRecheckInterval), true, nil
	}
	r.cleanupTerminalIntents(ctx, vm, providerCR)
	if a := inFlightAttempt(vm); a != nil {
		step, res, err := r.driveAttempt(ctx, vm, ia, a)
		if err == nil && ia.networkRefusal != "" {
			switch {
			case step == stepNotPerformed && a.Kind == infravirtrigaudiov1beta1.OperationAttemptKindCreate:
				// Nothing ran: the normal refusal applies at once.
				r.setNetworkRefusal(ctx, vm, nil, networkRefusalCreatePrefix+ia.networkRefusal+networkRefusalCreateTail, true)
				return ctrl.Result{RequeueAfter: unsupportedNetworkRetryInterval}, true, nil
			case step == stepHeld:
				r.noteNetworkRefusalOnHold(ctx, vm, ia.networkRefusal)
			}
		}
		res, err = r.gateDriveStep(ctx, vm, ia, a, step, res, err)
		return res, true, err
	}
	if c := findAttempt(vm, contracts.OperationKindCreate); c != nil && vm.Status.ID == "" &&
		c.Outcome == infravirtrigaudiov1beta1.OperationAttemptOutcomeFailedDirty {
		return r.holdOperation(ctx, vm, k8s.ReasonOperationFailedDirty, failedDirtyMessage(c), operationHoldRecheckInterval), true, nil
	}
	if c := findAttempt(vm, contracts.OperationKindCreate); c != nil && vm.Status.ID == "" &&
		c.Outcome == infravirtrigaudiov1beta1.OperationAttemptOutcomeSucceeded {
		// A Create recorded Succeeded with no id recorded: the id was lost
		// with the status.
		return r.holdOperation(ctx, vm, k8s.ReasonOperationStateLost, msgOperationStateLost, operationHoldRecheckInterval), true, nil
	}
	// No attempt is in flight: the claims the VM no longer wants are
	// released once its host proves them unused (proof P2).
	r.releaseUnwantedNetworkClaims(ctx, vm, ia, networks)
	// The NICs' observed state (status.networks), from the host's signed
	// answers and the VM's claims, paced and written only on change.
	r.observeNetworkStatus(ctx, vm, ia, networks)
	return ctrl.Result{}, false, nil
}

// startIdentityCreate starts a new Create attempt of vm on host with req
// (createVMOn, clustered, once the pending host is recorded): steps 1-3 of
// the lifecycle.
func (r *VirtualMachineReconciler) startIdentityCreate(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine,
	providerCR *infravirtrigaudiov1beta1.Provider, instance contracts.Provider, vmClass *infravirtrigaudiov1beta1.VMClass,
	req contracts.CreateRequest) (ctrl.Result, error) {
	ia, res, ok := r.identityAttemptFor(ctx, vm, providerCR, instance)
	if !ok {
		return res, nil
	}
	ia.vmClass = vmClass
	step, res, err := r.startAttempt(ctx, vm, ia, contracts.OperationRequest{Kind: contracts.OperationKindCreate, Spec: req}, req.TargetHostID)
	if step == stepSucceeded {
		return r.afterCreateSucceeded(ctx, vm, ia), nil
	}
	return res, err
}

// startAttempt is steps 1-3 for a new attempt of opReq on host. It refuses
// while any attempt is in flight, while the latest attempt of the kind is
// held or in its backoff, and when the host has no enrolment.
func (r *VirtualMachineReconciler) startAttempt(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine,
	ia identityAttempt, opReq contracts.OperationRequest, host string) (attemptStep, ctrl.Result, error) {
	logger := log.FromContext(ctx)
	if a := inFlightAttempt(vm); a != nil {
		return stepWaiting, ctrl.Result{RequeueAfter: operationPollInterval}, nil
	}
	attemptNo := int64(1)
	if prev := findAttempt(vm, opReq.Kind); prev != nil {
		switch {
		case releasedDelete(prev, opReq.Kind):
			// A Delete an approved recovery request released at its host
			// (operation_release): the host admits a Delete of the VM and
			// nothing else, so a new Delete attempt follows.
		case prev.Outcome == infravirtrigaudiov1beta1.OperationAttemptOutcomeFailedDirty:
			acked, err := r.consumeAcknowledgement(ctx, vm, ia.providerCR, prev)
			if err != nil {
				return stepWaiting, ctrl.Result{}, err
			}
			if !acked {
				return stepHeld, r.holdOperation(ctx, vm, k8s.ReasonOperationFailedDirty, failedDirtyMessage(prev), operationHoldRecheckInterval), nil
			}
		case notPerformed(prev.Outcome):
			if wait := attemptRetryWait(prev, r.now()); wait > 0 {
				reason, msg := retryBackoffCondition(prev, wait)
				k8s.SetReadyCondition(&vm.Status.Conditions, metav1.ConditionFalse, reason, msg, vm.Generation)
				r.updateStatus(ctx, vm)
				return stepWaiting, ctrl.Result{RequeueAfter: wait}, nil
			}
		case prev.Outcome == infravirtrigaudiov1beta1.OperationAttemptOutcomeSuperseded &&
			powerKind(opReq.Kind) && vm.DeletionTimestamp.IsZero():
			// A power attempt superseded by a change of spec.powerState
			// (supersedeForPowerChange), or a PowerOn whose network
			// authorisation no longer holds (redeliveryNetworkGate): its
			// op_id is never delivered again, and a new one of its kind is
			// a new attempt (gated again).
		case prev.Outcome == infravirtrigaudiov1beta1.OperationAttemptOutcomeSucceeded && opReq.Kind == contracts.OperationKindDelete:
			return stepSucceeded, ctrl.Result{}, nil
		case prev.Outcome == infravirtrigaudiov1beta1.OperationAttemptOutcomeSucceeded && repeatableKind(opReq.Kind):
			// A power operation or a Reconfigure may be asked for again once
			// the last one Succeeded (the VM changed since), but not sooner
			// than repeatGap after it, doubling over consecutive successes
			// of the kind within repeatWindow (repeatGapWait), so a guest
			// that powers itself off, or a Provider whose Describe lags its
			// task, cannot drive a fast loop of new attempts.
			now := r.now()
			if wait := r.repeatGapWait(vm, prev, now); wait > 0 {
				next := now.Add(wait)
				logger.V(1).Info("A repeat of the operation is spaced", "kind", prev.Kind, "attempt", prev.Attempt+1,
					"wait", wait.Round(time.Second).String(), "next", next.UTC().Format(time.RFC3339))
				k8s.SetReadyCondition(&vm.Status.Conditions, metav1.ConditionFalse, k8s.ReasonOperationRepeatSpaced,
					repeatSpacedMessage(prev, next), vm.Generation)
				r.updateStatus(ctx, vm)
				return stepWaiting, ctrl.Result{RequeueAfter: wait}, nil
			}
		default:
			return stepHeld, r.holdOperation(ctx, vm, k8s.ReasonOperationStateLost, msgOperationStateLost, operationHoldRecheckInterval), nil
		}
		attemptNo = prev.Attempt + 1
	}
	enrol, step, res, ok := r.grantEnrolment(ctx, vm, ia, host)
	if !ok {
		return step, res, nil
	}
	binding := bindingIDOf(vm)
	newBinding := false
	if binding == "" {
		if opReq.Kind != contracts.OperationKindCreate || vm.Status.Placement == nil {
			return stepHeld, r.holdOperation(ctx, vm, k8s.ReasonOperationStateLost, msgOperationStateLost, operationHoldRecheckInterval), nil
		}
		// A binding id drawn with the pending host (the VM's network address
		// claims are bound to it) becomes the binding id; otherwise one is
		// drawn now.
		if pending := vm.Status.Placement.PendingBindingID; pending != "" {
			binding, newBinding = pending, true
		} else {
			b, err := operation.NewRandomID()
			if err != nil {
				return stepWaiting, ctrl.Result{}, fmt.Errorf("draw a binding id: %w", err)
			}
			binding, newBinding = hex.EncodeToString(b), true
		}
	}
	bindingBytes, err := hex.DecodeString(binding)
	if err != nil || len(bindingBytes) != operation.IDLen {
		return stepHeld, r.holdOperation(ctx, vm, k8s.ReasonOperationStateLost, msgOperationStateLost, operationHoldRecheckInterval), nil
	}
	opID, err := operation.NewRandomID()
	if err != nil {
		return stepWaiting, ctrl.Result{}, fmt.Errorf("draw an op_id: %w", err)
	}
	logger = logger.WithValues(r.opLogFields(ia.providerCR, hex.EncodeToString(opID))...)
	identity := contracts.OperationAttemptIdentity{
		ProviderUID: string(ia.providerCR.UID),
		HostID:      host,
		EnrolmentID: enrol.EnrolmentID,
		Epoch:       contracts.OperationEpoch{Counter: enrol.Epoch.Counter, Holder: enrol.Epoch.Holder},
		VMUID:       string(vm.UID),
		BindingID:   bindingBytes,
		OpID:        opID,
		Attempt:     uint64(attemptNo), // #nosec G115 -- attemptNo >= 1
		MintEpoch:   contracts.OperationEpoch{Counter: enrol.Mint().Counter, Holder: enrol.Mint().Holder},
	}
	prepared, err := ia.sender.BuildOperation(ctx, identity, opReq)
	if err != nil {
		logger.Error(err, "Cannot build the operation; nothing is sent", "kind", opReq.Kind)
		k8s.SetReadyCondition(&vm.Status.Conditions, metav1.ConditionFalse, k8s.ReasonProviderError,
			fmt.Sprintf("Cannot build the %s operation from the VM's specification; nothing is sent (see the manager log)", opReq.Kind),
			vm.Generation)
		r.updateStatus(ctx, vm)
		return stepWaiting, ctrl.Result{RequeueAfter: providerErrorRetryInterval}, nil
	}
	if len(prepared.RequestBytes) > maxIntentRequestBytes {
		return stepHeld, r.holdOperation(ctx, vm, k8s.ReasonOperationRequestTooLarge, msgOperationRequestTooLarge, operationHoldRecheckInterval), nil
	}
	// An attempt on a host the host ledger drives (grant version 2, or 3
	// in fencing mode) records, in its authenticated intent, the ledger
	// (store and generation) it is prepared under.
	if store, gen, ok := r.HostAnswers.attemptLedgerStamp(ia.providerCR, host); ok {
		prepared.LedgerStoreID, prepared.LedgerGeneration = bytes.Clone(store[:]), gen
	}
	if err := r.storeIntent(ctx, ia.providerCR, vm, prepared); err != nil {
		logger.Error(err, "Cannot store the operation's intent; nothing is sent", "kind", opReq.Kind)
		if errors.Is(err, errIntentTooLarge) {
			return stepHeld, r.holdOperation(ctx, vm, k8s.ReasonOperationRequestTooLarge, msgOperationRequestTooLarge, operationHoldRecheckInterval), nil
		}
		return stepWaiting, ctrl.Result{RequeueAfter: providerErrorRetryInterval}, nil
	}
	opIDHex := hex.EncodeToString(opID)
	marker := infravirtrigaudiov1beta1.OperationAttempt{
		Kind: attemptKindOf(opReq.Kind), Attempt: attemptNo, OpID: opIDHex, BindingID: binding, HostID: host,
		Phase: infravirtrigaudiov1beta1.OperationAttemptPhasePrepared, LastTransitionTime: metav1.NewTime(r.now()),
	}
	w := identityStatusWrite{attempts: withAttempt(vm, marker)}
	if newBinding {
		pl := vm.Status.Placement.DeepCopy()
		pl.BindingID = binding
		w.setPlacement, w.placement = true, pl
	}
	if err := r.writeIdentityStatus(ctx, vm, w); err != nil {
		logger.Info("The attempt marker was not written; nothing is sent", "kind", opReq.Kind, "attempt", attemptNo,
			"error", err.Error())
		if r.markerNotStored(ctx, vm, opIDHex) {
			// Certainly not stored: the intent Secret is this reconcile's
			// own and nothing will ever name it.
			if derr := r.deleteIntent(ctx, ia.providerCR.Namespace, opIDHex, vm.UID); derr != nil {
				logger.Info("Could not remove the unused operation-intent Secret; the sweeper will", "error", derr.Error())
			}
		}
		return stepWaiting, ctrl.Result{RequeueAfter: providerErrorRetryInterval}, nil
	}
	metrics.RecordOperationAttempt(providerLabel(ia.providerCR), string(opReq.Kind))
	logger.Info("Operation attempt recorded", "kind", opReq.Kind, "attempt", attemptNo, "host", host)
	// The host's store position the manager holds now is persisted before the
	// attempt is first sent: every answer about the attempt is checked
	// against at least that position, also after a restart.
	if err := r.HostAnswers.persistPosition(ctx, ia.providerCR, host); err != nil {
		logger.Info("The host's store position was not persisted; the attempt is sent later", "error", err.Error())
		return stepWaiting, ctrl.Result{RequeueAfter: providerErrorRetryInterval}, nil
	}
	if r.operationCrashed(ctx, crashAfterPrepared) {
		return stepWaiting, ctrl.Result{}, errOperationCrashed
	}
	// The enrolment was read before the marker was written: read the Host's
	// enrolment again, now that the marker is visible to the freeze check,
	// and never send an attempt minted under an enrolment that is no longer
	// the host's current one (a re-key in between). It is then asked about
	// as a predecessor's, never sent.
	now, terr := r.HostAnswers.Trust.HostTrust(ctx, ia.providerCR, host)
	if terr != nil {
		// Not known to be re-keyed: the attempt stays Prepared and the next
		// reconcile asks about it and decides again (a predecessor's
		// attempt is then never sent).
		logger.Info("The host's enrolment could not be read again before the first send; the attempt is sent later",
			"kind", opReq.Kind, "attempt", attemptNo, "host", host, "error", terr.Error())
		return stepWaiting, ctrl.Result{RequeueAfter: providerErrorRetryInterval}, nil
	}
	if !bytes.Equal(now.Enrolment.EnrolmentID, enrol.EnrolmentID) {
		logger.Info("The host's enrolment changed before the attempt was first sent; it is not sent", "kind", opReq.Kind,
			"attempt", attemptNo, "host", host)
		return stepHeld, r.holdOperation(ctx, vm, k8s.ReasonOperationHostRekeyed, msgOperationHostRekeyed, operationHoldRecheckInterval), nil
	}
	ia.noteResult(&prepared, nil)
	return r.sendAttempt(ctx, vm, ia, &marker, prepared, true)
}

// driveAttempt is step 3 or 4 for the attempt a in flight, once its intent
// Secret authenticates and matches a, vm and the Provider
// (loadVerifiedIntent): the host is asked about its op_id, and only a
// verified signed answer moves it (driveSigned); it is re-sent from the
// Secret with the same bytes and op_id only after the host signed that it
// has no record of it.
func (r *VirtualMachineReconciler) driveAttempt(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine,
	ia identityAttempt, a *infravirtrigaudiov1beta1.OperationAttempt) (attemptStep, ctrl.Result, error) {
	prepared, predecessor, step, res, ok := r.loadVerifiedIntent(ctx, vm, ia, a)
	if !ok {
		return step, res, nil
	}
	ia.noteResult(&prepared, nil)
	if attemptDelivered(a.Phase) && !r.taskRefBound(vm, a) {
		return stepHeld, r.holdOperation(ctx, vm, k8s.ReasonOperationStateLost, msgTaskNotBound, operationHoldRecheckInterval), nil
	}
	return r.driveSigned(ctx, vm, ia, a, prepared, predecessor, false)
}

// loadVerifiedIntent loads the intent of attempt a and checks it: it must
// authenticate (OperationIntentAuth), and its identity must name vm's UID,
// the Provider's UID, a's op_id, kind, attempt, host and binding, and the
// host's current enrolment; a Delete's request must name the VM a Delete is
// routed to now (ia.deleteRef), and a Create's request a's host and vm as
// owner. ok is false when it does not, with the hold to return: a missing
// Secret is OperationIntentLost; anything else is OperationIntentTampered
// (with a Warning event), the Secret is kept as evidence, and nothing is
// sent.
func (r *VirtualMachineReconciler) loadVerifiedIntent(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine,
	ia identityAttempt, a *infravirtrigaudiov1beta1.OperationAttempt) (contracts.PreparedOperation, bool, attemptStep, ctrl.Result, bool) {
	prepared, found, err := r.loadIntent(ctx, vm, a.OpID, ia.providerCR.Namespace)
	switch {
	case err != nil && errors.Is(err, operation.ErrNoIntentAuthenticator):
		return prepared, false, stepHeld, r.holdOperationSignerUnavailable(ctx, vm), false
	case err != nil && errors.Is(err, errIntentTampered):
		return prepared, false, stepHeld, r.holdIntentTampered(ctx, vm, ia.providerCR, a, err), false
	case err != nil:
		log.FromContext(ctx).Info("Cannot read the operation-intent Secret; retrying", "error", err.Error())
		return prepared, false, stepWaiting, ctrl.Result{RequeueAfter: providerErrorRetryInterval}, false
	case !found:
		return prepared, false, stepHeld, r.holdOperation(ctx, vm, k8s.ReasonOperationIntentLost, msgOperationIntentLost, operationHoldRecheckInterval), false
	}
	err = r.checkIntent(ctx, vm, ia, a, prepared)
	switch {
	case err == nil:
		return prepared, false, stepWaiting, ctrl.Result{}, true
	case errors.Is(err, errIntentPredecessor):
		return prepared, true, stepWaiting, ctrl.Result{}, true
	case errors.Is(err, errNoEnrolmentSource):
		return prepared, false, stepHeld, r.holdNoEnrolmentSource(ctx, vm), false
	case errors.Is(err, errIntentHostRevoked):
		return prepared, false, stepHeld, r.holdHostRevoked(ctx, vm, ia.providerCR, a), false
	}
	return prepared, false, stepHeld, r.holdIntentTampered(ctx, vm, ia.providerCR, a, err), false
}

// errIntentHostRevoked is checkIntent's answer for an intent whose
// enrolment is not the host's current one (nor a predecessor) while the
// host is revoked: the enrolment was retired by the revocation, not
// tampered with.
var errIntentHostRevoked = errors.New("the intent's host is revoked")

// hostRevoked reports whether the Host hostID of providerCR is revoked: its
// spec.revoked is true, or its AgentEnrolled condition is False with reason
// Revoked. A Host that cannot be read (or a reconciler with no client) is
// not reported revoked.
func (r *VirtualMachineReconciler) hostRevoked(ctx context.Context, providerCR *infravirtrigaudiov1beta1.Provider, hostID string) bool {
	if r.Client == nil {
		return false
	}
	h, err := r.providerHost(ctx, providerCR, hostID)
	if err != nil || h == nil {
		return false
	}
	if h.Spec.Revoked {
		return true
	}
	c := meta.FindStatusCondition(h.Status.Conditions, infravirtrigaudiov1beta1.HostConditionAgentEnrolled)
	return c != nil && c.Status == metav1.ConditionFalse && c.Reason == infravirtrigaudiov1beta1.HostReasonAgentRevoked
}

// holdHostRevoked holds vm for an attempt a whose host is revoked, and
// records a Warning event when the hold begins.
func (r *VirtualMachineReconciler) holdHostRevoked(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine,
	provider *infravirtrigaudiov1beta1.Provider, a *infravirtrigaudiov1beta1.OperationAttempt) ctrl.Result {
	log.FromContext(ctx).Info("The host of an attempt in flight is revoked; nothing is sent and its intent is kept as evidence",
		append(r.opLogFields(provider, a.OpID), "kind", a.Kind, "attempt", a.Attempt, "host", a.HostID)...)
	if c := k8s.GetCondition(vm.Status.Conditions, k8s.ConditionReady); c == nil || c.Reason != k8s.ReasonOperationHostRevoked {
		r.recordEvent(vm, corev1.EventTypeWarning, k8s.ReasonOperationHostRevoked, fmt.Sprintf(
			"%s attempt %d is in flight on host %s, which is revoked; nothing is sent to it and its intent Secret %s is kept",
			a.Kind, a.Attempt, a.HostID, intentSecretName(a.OpID)))
	}
	return r.holdOperation(ctx, vm, k8s.ReasonOperationHostRevoked, hostRevokedMessage(vm), operationHoldRecheckInterval)
}

// hostRevokedMessage is the Ready message of a VM held for a revoked host:
// msgOperationHostRevoked and, when the VM has an observed power state, that
// it is the last one known: a revoked host is never asked again, so nothing
// confirms it (its VMM may have stopped, for example when the host's agent
// was stopped in the middle of a power-off).
func hostRevokedMessage(vm *infravirtrigaudiov1beta1.VirtualMachine) string {
	if vm.Status.PowerState == "" {
		return msgOperationHostRevoked
	}
	return fmt.Sprintf("%s. status.powerState %s is the last power state known before the host was revoked and is not confirmed since",
		msgOperationHostRevoked, vm.Status.PowerState)
}

// checkIntent cross-checks an authenticated intent against the state the
// manager holds now (see loadVerifiedIntent).
func (r *VirtualMachineReconciler) checkIntent(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine, ia identityAttempt,
	a *infravirtrigaudiov1beta1.OperationAttempt, p contracts.PreparedOperation) error {
	err := r.checkIntentIdentity(ctx, vm, ia, a, p.Kind, p.Identity)
	if err != nil && !errors.Is(err, errIntentPredecessor) {
		return err
	}
	if rerr := checkIntentRequest(vm, ia, a, p); rerr != nil {
		return rerr
	}
	return err
}

// checkIntentIdentity is the part of checkIntent about the stored identity
// of kind: it must name a's kind, attempt, op_id, host and binding, vm's UID,
// the Provider's UID, and the host's current enrolment (or a predecessor one:
// errIntentPredecessor). It is all a redacted intent can be checked against;
// its request is bound by its digest instead.
func (r *VirtualMachineReconciler) checkIntentIdentity(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine, ia identityAttempt,
	a *infravirtrigaudiov1beta1.OperationAttempt, kind contracts.OperationKind, id contracts.OperationAttemptIdentity) error {
	switch {
	case attemptKindOf(kind) != a.Kind:
		return fmt.Errorf("kind: %w", errIntentTampered)
	case id.Attempt != uint64(a.Attempt): // #nosec G115 -- CRD minimum 1
		return fmt.Errorf("attempt: %w", errIntentTampered)
	case hex.EncodeToString(id.OpID) != a.OpID:
		return fmt.Errorf("op_id: %w", errIntentTampered)
	case id.VMUID != string(vm.UID):
		return fmt.Errorf("VM uid: %w", errIntentTampered)
	case id.ProviderUID != string(ia.providerCR.UID):
		return fmt.Errorf("Provider uid: %w", errIntentTampered)
	case id.HostID != a.HostID:
		return fmt.Errorf("host: %w", errIntentTampered)
	case hex.EncodeToString(id.BindingID) != a.BindingID:
		return fmt.Errorf("binding: %w", errIntentTampered)
	}
	if r.HostAnswers == nil {
		return errNoEnrolmentSource
	}
	trust, err := r.HostAnswers.Trust.HostTrust(ctx, ia.providerCR, a.HostID)
	if err != nil {
		if errors.Is(err, operation.ErrNoEnrolment) {
			return r.enrolmentNotCurrent(ctx, ia, a)
		}
		return errNoEnrolmentSource
	}
	if !intentEnrolmentCurrent(trust, id) {
		for _, pre := range trust.Predecessors {
			if bytes.Equal(pre, id.EnrolmentID) {
				return errIntentPredecessor
			}
		}
		for _, gone := range trust.Discarded {
			if bytes.Equal(gone, id.EnrolmentID) {
				// The host discarded it: asked about (UNKNOWN_TO_AGENT, so
				// held), never re-sent, and not tampered.
				return errIntentPredecessorDiscarded
			}
		}
		return r.enrolmentNotCurrent(ctx, ia, a)
	}
	return nil
}

// enrolmentNotCurrent is checkIntentIdentity's answer for an intent that
// names no enrolment the host holds now: errIntentHostRevoked when the host
// is revoked (its enrolment was retired), errIntentTampered otherwise.
func (r *VirtualMachineReconciler) enrolmentNotCurrent(ctx context.Context, ia identityAttempt,
	a *infravirtrigaudiov1beta1.OperationAttempt) error {
	if r.hostRevoked(ctx, ia.providerCR, a.HostID) {
		return fmt.Errorf("enrolment: %w", errIntentHostRevoked)
	}
	return fmt.Errorf("enrolment: %w", errIntentTampered)
}

// intentEnrolmentCurrent reports whether the stored identity id names the
// host's current enrolment of trust. Identity mode compares the enrolment
// and the epoch (one counter for the grant and the mint). Fencing mode
// compares the enrolment and the mint epoch only: the grant epoch is the
// term's, re-minted at every send, so a re-send or an adoption under a newer
// term is still the same attempt.
func intentEnrolmentCurrent(trust HostTrust, id contracts.OperationAttemptIdentity) bool {
	enrol := trust.Enrolment
	if !bytes.Equal(enrol.EnrolmentID, id.EnrolmentID) {
		return false
	}
	if trust.FencingMode {
		mint := enrol.Mint()
		if mutationOff(guardIntentMintEpoch) {
			return true
		}
		return mint.Counter == id.MintEpoch.Counter && bytes.Equal(mint.Holder, id.MintEpoch.Holder)
	}
	return enrol.Epoch.Counter == id.Epoch.Counter && bytes.Equal(enrol.Epoch.Holder, id.Epoch.Holder)
}

// errNoEnrolmentSource is checkIntent's answer when the host's enrolment
// cannot be read: the intent's enrolment cannot be checked, so nothing is
// sent.
var errNoEnrolmentSource = errors.New("the host's operation-identity enrolment cannot be read")

// errIntentPredecessor is checkIntent's answer for an intent issued under an
// earlier enrolment that the host still holds frozen: the attempt may be
// asked about by op_id, never re-sent.
var errIntentPredecessor = errors.New("the intent names a predecessor enrolment of the host")

// msgOperationHostRekeyed is the hold of an attempt minted just before its
// host was re-keyed.
var msgOperationHostRekeyed = "the host was re-keyed after this attempt was minted and before it was first sent, so it is never sent; " +
	"it is asked about as a predecessor enrolment's attempt (the host has no record of it) and held for an operator " +
	"(orphan-on-delete or force-delete)"

// errIntentPredecessorDiscarded is checkIntent's answer for an intent issued
// under a predecessor enrolment the host has since discarded; it is an
// errIntentPredecessor (treated the same way).
var errIntentPredecessorDiscarded = fmt.Errorf("%w, which the host has discarded", errIntentPredecessor)

// msgNoEnrolmentSource is the hold of a manager that cannot read the host's
// enrolment.
var msgNoEnrolmentSource = "the host's operation-identity enrolment cannot be read (a development build needs per-host agent " +
	"enrolment, --" + DevHostEnrolmentNamespaceFlagName + "); nothing is sent"

// holdNoEnrolmentSource holds vm when no enrolment source is loaded.
func (r *VirtualMachineReconciler) holdNoEnrolmentSource(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine) ctrl.Result {
	return r.holdOperation(ctx, vm, k8s.ReasonOperationEnrolmentUnavailable, msgNoEnrolmentSource, operationHoldRecheckInterval)
}

// msgTaskNotBound is the hold of an attempt whose task reference is not bound
// to it.
var msgTaskNotBound = "the task reference recorded for an operation attempt is not bound to it " +
	"(status.operationAttempts may have been edited): it is neither polled nor used to confirm an outcome; " + operationHoldRecovery

// taskTag is the hex task tag binding taskRef to the attempt a of vm
// (operation.TaskMessage under the intent authenticator).
func (r *VirtualMachineReconciler) taskTag(vm *infravirtrigaudiov1beta1.VirtualMachine, a *infravirtrigaudiov1beta1.OperationAttempt,
	taskRef string) string {
	return hex.EncodeToString(r.OperationIntentAuth.SealIntent(taskMessage(vm, a, taskRef)))
}

// taskMessage is the message a task tag covers: the attempt's op_id, kind
// and number, the VM's UID and the task reference.
func taskMessage(vm *infravirtrigaudiov1beta1.VirtualMachine, a *infravirtrigaudiov1beta1.OperationAttempt, taskRef string) []byte {
	return operation.TaskMessage([]byte(a.OpID), []byte(a.Kind), []byte(strconv.FormatInt(a.Attempt, 10)),
		[]byte(vm.UID), []byte(taskRef), []byte(strconv.FormatBool(a.Honest)), []byte(strconv.FormatBool(a.RestartRequired)))
}

// taskRefBound reports whether what a's Sent marker records (its task
// reference, possibly empty, the provider's id and the Reconfigure flags) is
// what the operator recorded for it: its TaskTag verifies over a's op_id,
// kind, attempt, vm's UID, the reference and the flags, and no other marker
// of vm names the same non-empty reference.
func (r *VirtualMachineReconciler) taskRefBound(vm *infravirtrigaudiov1beta1.VirtualMachine, a *infravirtrigaudiov1beta1.OperationAttempt) bool {
	if r.OperationIntentAuth == nil {
		return false
	}
	for _, other := range vm.Status.OperationAttempts {
		if a.TaskRef != "" && other.Kind != a.Kind && other.TaskRef == a.TaskRef {
			return false
		}
	}
	tag, err := hex.DecodeString(a.TaskTag)
	return err == nil && r.OperationIntentAuth.OpenIntent(taskMessage(vm, a, a.TaskRef), tag)
}

// checkIntentRequest decodes the stored request as its kind's message and
// checks what it targets: a Delete names ia.deleteRef (its id, host and
// owner), a Create targets a's host with vm as owner.
func checkIntentRequest(vm *infravirtrigaudiov1beta1.VirtualMachine, ia identityAttempt,
	a *infravirtrigaudiov1beta1.OperationAttempt, p contracts.PreparedOperation) error {
	wire, ok := wireKinds[p.Kind]
	if !ok {
		return fmt.Errorf("kind: %w", errIntentTampered)
	}
	msg, err := operation.DecodeRequest(wire, p.RequestBytes)
	if err != nil {
		return fmt.Errorf("request: %w", errIntentTampered)
	}
	switch req := msg.(type) {
	case *providerv1.DeleteRequest:
		if ia.deleteRef == nil {
			return fmt.Errorf("a Delete outside a deletion: %w", errIntentTampered)
		}
		ref := ia.deleteRef
		if req.GetId() != ref.ID || req.GetTargetHostId() != ref.HostID || req.GetTargetHostId() != a.HostID ||
			req.GetOwner().GetUid() != string(vm.UID) {
			return fmt.Errorf("Delete target: %w", errIntentTampered)
		}
	case *providerv1.CreateRequest:
		if req.GetTargetHostId() != a.HostID || req.GetOwner().GetUid() != string(vm.UID) {
			return fmt.Errorf("Create target: %w", errIntentTampered)
		}
	case *providerv1.PowerRequest:
		row, _ := operation.RowFor(wire) // DecodeRequest refused a kind with no row
		if req.GetOp() != row.FixedPowerOp {
			return fmt.Errorf("power op: %w", errIntentTampered)
		}
		if err := checkVMTarget(vm, a, req.GetId(), req.GetTargetHostId(), req.GetOwner().GetUid()); err != nil {
			return fmt.Errorf("Power target: %w", err)
		}
	case *providerv1.ReconfigureRequest:
		if err := checkVMTarget(vm, a, req.GetId(), req.GetTargetHostId(), req.GetOwner().GetUid()); err != nil {
			return fmt.Errorf("Reconfigure target: %w", err)
		}
		if _, _, err := requestedResources(req); err != nil {
			return fmt.Errorf("Reconfigure resources: %w", errIntentTampered)
		}
		if err := checkReconfigureProjection(req); err != nil {
			return fmt.Errorf("Reconfigure projection: %w", errIntentTampered)
		}
	default:
		return fmt.Errorf("unexpected request type: %w", errIntentTampered)
	}
	return nil
}

// wireKinds maps the kinds this controller sends to their wire kinds.
var wireKinds = map[contracts.OperationKind]providerv1.OperationKind{
	contracts.OperationKindCreate:           providerv1.OperationKind_OPERATION_KIND_CREATE,
	contracts.OperationKindDelete:           providerv1.OperationKind_OPERATION_KIND_DELETE,
	contracts.OperationKindPowerOn:          providerv1.OperationKind_OPERATION_KIND_POWER_ON,
	contracts.OperationKindPowerOff:         providerv1.OperationKind_OPERATION_KIND_POWER_OFF,
	contracts.OperationKindReboot:           providerv1.OperationKind_OPERATION_KIND_REBOOT,
	contracts.OperationKindShutdownGraceful: providerv1.OperationKind_OPERATION_KIND_SHUTDOWN_GRACEFUL,
	contracts.OperationKindReconfigure:      providerv1.OperationKind_OPERATION_KIND_RECONFIGURE,
}

// holdIntentTampered holds vm for an intent that failed loadVerifiedIntent,
// and records a Warning event (without any of the Secret's content) when the
// hold begins.
func (r *VirtualMachineReconciler) holdIntentTampered(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine,
	provider *infravirtrigaudiov1beta1.Provider, a *infravirtrigaudiov1beta1.OperationAttempt, cause error) ctrl.Result {
	log.FromContext(ctx).Info("The operation-intent Secret failed its checks; nothing is sent and it is kept as evidence",
		append(r.opLogFields(provider, a.OpID), "kind", a.Kind, "attempt", a.Attempt, "check", cause.Error())...)
	if c := k8s.GetCondition(vm.Status.Conditions, k8s.ConditionReady); c == nil || c.Reason != k8s.ReasonOperationIntentTampered {
		r.recordEvent(vm, corev1.EventTypeWarning, k8s.ReasonOperationIntentTampered, fmt.Sprintf(
			"The stored intent of %s attempt %d (Secret %s in the Provider's namespace) failed its authenticity or consistency "+
				"checks; nothing is sent and the Secret is kept", a.Kind, a.Attempt, intentSecretName(a.OpID)))
	}
	return r.holdOperation(ctx, vm, k8s.ReasonOperationIntentTampered, msgOperationIntentTampered, operationHoldRecheckInterval)
}

// sendAttempt delivers prepared (the attempt a) and then asks the host about
// it. The answer to a send, a success or a refusal, is the Provider's
// unsigned claim: it never decides the attempt, whatever its reason (a
// refusal of a mutating call carries no signed answer, and a grant or
// Provider refusal is definite for that delivery only). It only records the
// task reference, the provider's VM id (Create) and the Reconfigure flags on
// the Sent marker; the attempt moves on the host's signed answer about its
// op_id (driveSigned). first is true only for the delivery made by the
// reconcile that wrote a as Prepared.
func (r *VirtualMachineReconciler) sendAttempt(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine,
	ia identityAttempt, a *infravirtrigaudiov1beta1.OperationAttempt, prepared contracts.PreparedOperation,
	first bool) (attemptStep, ctrl.Result, error) {
	if len(prepared.RequestBytes) == 0 {
		// Only a full intent can be sent; never an empty or partial request.
		return stepHeld, r.holdOperation(ctx, vm, k8s.ReasonOperationIntentLost, msgOperationIntentLost, operationHoldRecheckInterval), nil
	}
	answer, err := r.signedSend(ctx, vm, ia, a, &prepared, first)
	if errors.Is(err, errLedgerNotAttested) {
		return stepHeld, r.holdOperation(ctx, vm, k8s.ReasonOperationHostAnswerUnavailable,
			fmt.Sprintf("host %s is not attested in its host ledger (%s); nothing is sent to it", a.HostID, err.Error()),
			r.transientHoldRecheck(vm)), nil
	}
	r.transientHolds.clear(vm.UID)
	if r.operationCrashed(ctx, crashAfterSend) {
		return stepWaiting, ctrl.Result{}, errOperationCrashed
	}
	var sentAnswer *contracts.OperationAnswer
	var receipt *verifiedReceipt
	if err != nil {
		log.FromContext(ctx).Info("The operation was not accepted; the host is asked about its op_id",
			append(r.opLogFields(ia.providerCR, a.OpID), "kind", a.Kind, "attempt", a.Attempt, "first", first,
				"error", providerFailureDetail(err))...)
		r.noteAgentNetworkRefusal(ctx, vm, ia, a, prepared, err)
		if prepared.GrantVersion == grantverify.FencingGrantVersion {
			// A refused re-send of an adoption request waits, and after
			// adoptionMaxRefusals holds the VM as an orphan.
			r.HostAnswers.adoptionRefused(ia.providerCR, a.HostID, a.OpID, string(vm.UID))
		}
		if contracts.HasErrorInfoReason(err, contracts.ProviderMismatchReason) {
			return stepHeld, r.holdOperation(ctx, vm, k8s.ReasonOperationProviderMismatch, msgOperationProviderMismatch,
				operationHoldRecheckInterval), nil
		}
	} else {
		ia.noteResult(nil, &answer)
		log.FromContext(ctx).Info("The operation was accepted by the Provider",
			append(r.opLogFields(ia.providerCR, a.OpID), "kind", a.Kind, "attempt", a.Attempt, "first", first,
				"host", a.HostID, "grantVersion", prepared.GrantVersion)...)
		sentAnswer = &answer
		receipt = r.acceptReceipt(ctx, vm, ia, a, prepared, answer)
		if prepared.GrantVersion == grantverify.FencingGrantVersion {
			// Re-sent at grant version 3 and answered: an adoption request
			// waits for the host's signed inherited list to confirm it
			// (verifyAdoptions) instead of being sent on every reconcile.
			r.HostAnswers.adoptionSent(ia.providerCR, a.HostID, a.OpID)
		}
	}
	sent, werr := r.markSentWith(ctx, vm, a, sentAnswer, receipt)
	if werr != nil {
		log.FromContext(ctx).Info("The Sent marker was not written; the host is asked about the attempt again",
			append(r.opLogFields(ia.providerCR, a.OpID), "error", werr.Error())...)
		return stepWaiting, ctrl.Result{RequeueAfter: providerErrorRetryInterval}, nil
	}
	if receipt != nil {
		r.HostAnswers.ledgerReceipt(ctx, ia.providerCR, ia.reader, a.HostID, receipt.receipt)
	}
	if err != nil && repeatableKind(contracts.OperationKind(a.Kind)) {
		// A host-level answer (an unavailable host, a VM missing on its host
		// or not this VM's) is reported as such and paced as the unsigned
		// path paces it; it decides nothing, and the host is asked about
		// the op_id when the hold is re-checked.
		ref := contracts.VMRef{ID: vm.Status.ID, HostID: a.HostID, Owner: vmOwnerIdentity(vm)}
		errReason := errReasonProviderPower
		if a.Kind == infravirtrigaudiov1beta1.OperationAttemptKindReconfigure {
			errReason = errReasonProviderReconfigure
		}
		if res, handled := r.handleRoutedOpError(ctx, vm, ref, err, errReason); handled {
			return stepHeld, res, nil
		}
		if res, held := r.holdOwnerRefusal(ctx, vm, ref, err, string(a.Kind)); held {
			return stepHeld, res, nil
		}
	}
	return r.driveSigned(ctx, vm, ia, sent, prepared, false, true)
}

// markSent writes a as Sent, recording what the answer to a send (nil: none)
// carried: the task reference, bound to the attempt by its task tag, the
// provider's VM id of a Create (kept on the marker, never in the Secret,
// until the Create Succeeded) and the flags of a Reconfigure. A marker that
// is already Sent (or Accepted, which stays Accepted) keeps its transition
// time, so a re-send does not extend the attempt's deadline, and a known
// value is not cleared by a send that was not answered.
func (r *VirtualMachineReconciler) markSent(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine,
	a *infravirtrigaudiov1beta1.OperationAttempt, answer *contracts.OperationAnswer) (*infravirtrigaudiov1beta1.OperationAttempt, error) {
	return r.markSentWith(ctx, vm, a, answer, nil)
}

// markSentWith is markSent that also records a verified receipt of the send
// (nil: none), moving the marker to Accepted in the same write.
func (r *VirtualMachineReconciler) markSentWith(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine,
	a *infravirtrigaudiov1beta1.OperationAttempt, answer *contracts.OperationAnswer,
	receipt *verifiedReceipt) (*infravirtrigaudiov1beta1.OperationAttempt, error) {
	sent := *a
	if !attemptDelivered(sent.Phase) {
		sent.Phase, sent.LastTransitionTime = infravirtrigaudiov1beta1.OperationAttemptPhaseSent, metav1.NewTime(r.now())
	}
	if answer != nil {
		if answer.TaskRef != "" {
			sent.TaskRef = answer.TaskRef
		}
		if a.Kind == infravirtrigaudiov1beta1.OperationAttemptKindCreate && answer.ID != "" {
			sent.ID = answer.ID
		}
		if a.Kind == infravirtrigaudiov1beta1.OperationAttemptKindReconfigure {
			sent.Honest, sent.RestartRequired = answer.Honest, answer.RestartRequired
		}
	}
	sent.TaskTag = r.taskTag(vm, &sent, sent.TaskRef)
	sent = r.recordReceipt(vm, sent, receipt)
	if sent == *a {
		return a, nil
	}
	if err := r.writeIdentityStatus(ctx, vm, identityStatusWrite{attempts: withAttempt(vm, sent)}); err != nil {
		return nil, err
	}
	return &sent, nil
}

// closeAttempt writes the attempt a Terminal with outcome (and, for a
// successful Create, the VM's id, confirmed placement and size in the same write),
// then deletes its intent Secret.
func (r *VirtualMachineReconciler) closeAttempt(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine,
	ia identityAttempt, a *infravirtrigaudiov1beta1.OperationAttempt, outcome infravirtrigaudiov1beta1.OperationAttemptOutcome,
	reason, answerID string) (attemptStep, ctrl.Result, error) {
	logger := log.FromContext(ctx)
	done := *a
	done.Phase, done.Outcome, done.LastTransitionTime = infravirtrigaudiov1beta1.OperationAttemptPhaseTerminal, outcome, metav1.NewTime(r.now())
	done.OutcomeReason = truncateForLog(reason, 128)
	w := identityStatusWrite{attempts: withAttempt(vm, done)}
	if a.Kind == infravirtrigaudiov1beta1.OperationAttemptKindCreate && outcome == infravirtrigaudiov1beta1.OperationAttemptOutcomeSucceeded {
		if answerID == "" {
			return stepHeld, r.holdOperation(ctx, vm, k8s.ReasonOperationIntentLost, msgOperationIntentLost, operationHoldRecheckInterval), nil
		}
		promoted := vm.DeepCopy()
		promotePendingHost(promoted, a.HostID)
		w.setPlacement, w.placement = true, promoted.Status.Placement
		w.setID, w.id = true, answerID
		// The size is recorded in the same write too: a VM with an id and no
		// recorded size is taken for one not tracked yet (needsReconfigure),
		// so a restart, or a failed write, in between would lose every later
		// resize.
		w.resources = r.createdResources(ctx, vm, ia)
	}
	if a.Kind == infravirtrigaudiov1beta1.OperationAttemptKindReconfigure && outcome == infravirtrigaudiov1beta1.OperationAttemptOutcomeSucceeded {
		// The size is recorded in the same write as Terminal, so a restart
		// in between cannot lose it.
		w.resources = r.reconfiguredResources(vm, ia, isClusterTopology(ia.providerCR))
	}
	if err := r.writeIdentityStatus(ctx, vm, w); err != nil {
		logger.Info("The Terminal marker was not written; the attempt is asked about again",
			append(r.opLogFields(ia.providerCR, a.OpID), "error", err.Error())...)
		return stepWaiting, ctrl.Result{RequeueAfter: providerErrorRetryInterval}, nil
	}
	metrics.RecordOperationOutcome(providerLabel(ia.providerCR), string(a.Kind), string(outcome))
	logger.Info("Operation attempt is over",
		append(r.opLogFields(ia.providerCR, a.OpID), "kind", a.Kind, "attempt", a.Attempt, "outcome", outcome, "reason", done.OutcomeReason)...)
	if r.operationCrashed(ctx, crashAfterTerminal) {
		return stepWaiting, ctrl.Result{}, errOperationCrashed
	}
	// A Delete that Succeeded keeps its intent Secret until the finalizer is
	// released, and a Create that was not performed keeps it while it is the
	// VM's latest: each is what a later release asks the host about again.
	switch {
	case !intentKeptAsEvidence(vm, &done):
		if err := r.deleteIntent(ctx, ia.providerCR.Namespace, a.OpID, vm.UID); err != nil {
			logger.Info("Could not remove the operation-intent Secret; the sweeper will", "error", err.Error())
		}
	case createNotPerformedLatest(&done):
		// Kept for asking the host again, but only its identity and digest:
		// the request bytes, cloud-init user data included, are dropped.
		r.ensureRedacted(ctx, ia.providerCR, vm, &done)
	}
	switch outcome {
	case infravirtrigaudiov1beta1.OperationAttemptOutcomeSucceeded:
		if a.Kind == infravirtrigaudiov1beta1.OperationAttemptKindCreate {
			setPlacedCondition(vm, metav1.ConditionTrue, k8s.ReasonBound, fmt.Sprintf("VM is bound to host %s", a.HostID))
		}
		return stepSucceeded, ctrl.Result{}, nil
	case infravirtrigaudiov1beta1.OperationAttemptOutcomeFailedDirty:
		return stepHeld, r.holdOperation(ctx, vm, k8s.ReasonOperationFailedDirty, failedDirtyMessage(&done), operationHoldRecheckInterval), nil
	}
	wait := attemptRetryWait(&done, r.now())
	reason, msg := retryBackoffCondition(&done, wait)
	k8s.SetReadyCondition(&vm.Status.Conditions, metav1.ConditionFalse, reason, msg, vm.Generation)
	r.updateStatus(ctx, vm)
	return stepNotPerformed, ctrl.Result{RequeueAfter: wait}, nil
}

// cleanupTerminalIntents deletes the intent Secrets of vm's attempts that
// became Terminal within operationIntentSweepGrace: a manager that stopped
// between an attempt's Terminal write and its Secret delete leaves one behind.
// Later ones are left to the sweeper. The latest Create, when not performed,
// has its intent redacted (ensureRedacted): checked once per manager process,
// which finishes a redaction a crash interrupted whenever it happened, and
// not read again. So a settled VM costs no reads.
func (r *VirtualMachineReconciler) cleanupTerminalIntents(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine,
	provider *infravirtrigaudiov1beta1.Provider) {
	ns := provider.Namespace
	for _, a := range vm.Status.OperationAttempts {
		if createNotPerformedLatest(&a) {
			// A redaction interrupted (by a crash or a failed write) is
			// finished here; once this process has seen it done, it is not
			// read again.
			r.ensureRedacted(ctx, provider, vm, &a)
			continue
		}
		if a.Phase != infravirtrigaudiov1beta1.OperationAttemptPhaseTerminal || r.now().Sub(a.LastTransitionTime.Time) > operationIntentSweepGrace ||
			intentKeptAsEvidence(vm, &a) {
			continue
		}
		if err := r.deleteIntent(ctx, ns, a.OpID, vm.UID); err != nil {
			log.FromContext(ctx).Info("Could not remove a finished attempt's operation-intent Secret; the sweeper will",
				"kind", a.Kind, "error", err.Error())
		}
	}
}

// eventReasonIntentRedactionBlocked is the Warning event of a redaction that
// cannot be done (a Secret at the redacted intent's name that is not this
// attempt's, a full intent that does not authenticate, or a full intent
// stuck on finalizers).
const eventReasonIntentRedactionBlocked = "OperationIntentRedactionBlocked"

// redactionState is the redaction state of a VM's latest not-performed
// Create, kept in memory per VM: its op_id, whether this process saw its
// redaction done (then it is not read again: a settled VM costs no reads;
// after a restart it is checked once, which also finishes a redaction a crash
// interrupted), and whether its blocked redaction was announced.
type redactionState struct {
	opID   string
	done   bool
	warned bool
}

// ensureRedacted redacts the intent of a, a not-performed latest Create,
// unless this process already saw it redacted. A blocked redaction is
// announced once per op_id with a Warning event that names both Secrets and
// none of their content; the full intent stays, and it is tried again on the
// next reconcile.
func (r *VirtualMachineReconciler) ensureRedacted(ctx context.Context, provider *infravirtrigaudiov1beta1.Provider,
	vm *infravirtrigaudiov1beta1.VirtualMachine, a *infravirtrigaudiov1beta1.OperationAttempt) {
	key := client.ObjectKeyFromObject(vm).String()
	st := redactionState{opID: a.OpID}
	if v, ok := r.redactions.Load(key); ok {
		if cur, ok := v.(redactionState); ok && cur.opID == a.OpID {
			st = cur
		}
	}
	if st.done {
		return
	}
	err := r.redactIntent(ctx, provider, vm, a.OpID)
	if err == nil {
		r.redactions.Store(key, redactionState{opID: a.OpID, done: true})
		return
	}
	log.FromContext(ctx).Info("Could not redact a not-performed Create's operation-intent Secret; retrying",
		append(r.opLogFields(provider, a.OpID), "error", err.Error())...)
	blocked := errors.Is(err, errIntentTampered) || errors.Is(err, errRedactionMismatch) || errors.Is(err, errIntentStuck)
	if !blocked || st.warned {
		r.redactions.Store(key, st)
		return
	}
	st.warned = true
	r.redactions.Store(key, st)
	why := fmt.Sprintf("Secret %s or %s in the Provider's namespace is not this attempt's (or does not authenticate)",
		intentSecretName(a.OpID), redactedIntentName(a.OpID))
	if errors.Is(err, errIntentStuck) {
		why = fmt.Sprintf("the full intent Secret %s in the Provider's namespace is stuck on finalizers and is not deleted",
			intentSecretName(a.OpID))
	}
	r.recordEvent(vm, corev1.EventTypeWarning, eventReasonIntentRedactionBlocked, fmt.Sprintf(
		"The intent of %s attempt %d cannot be redacted: %s. The full intent is kept; see docs/operation-grants-manager.md "+
			"(\"A blocked redaction\"), and the next reconcile redacts", a.Kind, a.Attempt, why))
}

// afterCreateSucceeded records what follows a successful Create once its id,
// placement and size are written (closeAttempt): the Create's outcome and the
// Bound condition. The size is recorded here only if it could not be computed
// then. The VM is described next.
func (r *VirtualMachineReconciler) afterCreateSucceeded(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine,
	ia identityAttempt) ctrl.Result {
	setCreateOutcome(vm, false)
	if ia.vmClass != nil && vm.Status.CurrentResources == nil {
		r.updateCurrentResources(vm, ia.vmClass)
	}
	r.updateStatus(ctx, vm)
	return ctrl.Result{RequeueAfter: createdDescribeFallback}
}

// identityDelete is the finalizer of a VM of a Provider that requires
// operation identity, in place of the unsigned Delete: an attempt in flight
// (of any kind) is driven first; the finalizer is released only once a
// Delete attempt is Terminal and Succeeded, or when nothing was ever created
// (no Create attempt, or the latest one was not performed and no id is
// recorded). Orphan-on-delete is decided before this is reached;
// force-delete releases the VM wherever this would hold it, and once an
// attempt has been running on its host for forceReleaseExecutingAfter.
func (r *VirtualMachineReconciler) identityDelete(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine,
	providerCR *infravirtrigaudiov1beta1.Provider, instance contracts.Provider, ref contracts.VMRef, force bool) (ctrl.Result, error) {
	ia, res, ok := r.identityAttemptFor(ctx, vm, providerCR, instance)
	if !ok {
		if force {
			return r.releaseLeavingHypervisorVM(ctx, vm, vmLeftOperationHeld)
		}
		return res, nil
	}
	ia.deleteRef, ia.force = &ref, force
	// An in-flight Create of a VM whose network attachments ask for a
	// security control the Provider does not enforce is never delivered
	// again for its Delete either.
	ia.networkRefusal = r.networkRefusalOf(ctx, vm, providerCR)
	if stateLost(vm) {
		if force {
			return r.releaseLeavingHypervisorVM(ctx, vm, vmLeftOperationHeld)
		}
		return r.holdOperation(ctx, vm, k8s.ReasonOperationStateLost, msgOperationStateLost, operationHoldRecheckInterval), nil
	}
	if a := inFlightAttempt(vm); a != nil {
		step, res, err := r.driveAttempt(ctx, vm, ia, a)
		if err == nil && step == stepHeld && !force && supersedableByDelete(vm, a) {
			return r.supersedeForDelete(ctx, vm, ia.providerCR, a)
		}
		if err == nil && step == stepHeld && !force && createDirtyDeleteNow(vm, a) {
			// The Create just ended FailedDirty with a reason its host
			// admits the VM's Delete for: the Delete follows on the next
			// reconcile, not after the hold's re-check interval.
			return ctrl.Result{Requeue: true}, nil
		}
		return r.afterDeleteStep(ctx, vm, ia, a.Kind, step, res, err, force)
	}
	r.cleanupTerminalIntents(ctx, vm, providerCR)
	if d := findAttempt(vm, contracts.OperationKindDelete); d != nil && d.Outcome == infravirtrigaudiov1beta1.OperationAttemptOutcomeSucceeded {
		return r.confirmDeleteRelease(ctx, vm, ia, d, force)
	}
	if nothingCreated(vm) {
		if c := findAttempt(vm, contracts.OperationKindCreate); c != nil && !r.signedNotPerformed(ctx, vm, ia, c) {
			// The latest Create is recorded not performed, but the host does
			// not sign that again: the stored outcome alone is not enough.
			if force {
				return r.releaseLeavingHypervisorVM(ctx, vm, vmLeftOperationHeld)
			}
			return r.holdOperation(ctx, vm, k8s.ReasonOperationStateLost, msgCreateNotPerformedUnconfirmed, operationHoldRecheckInterval), nil
		}
		log.FromContext(ctx).Info("No Create of this VM was ever performed; releasing it without a Delete")
		// No Create was performed (signed) under the binding its claims
		// were made for: they are released (never-placed proof).
		if done, cerr := r.settleNetworkClaims(ctx, vm, netclaim.ProofNeverPlaced,
			claimBindingOfCreate(vm, findAttempt(vm, contracts.OperationKindCreate))); !done {
			if cerr != nil {
				log.FromContext(ctx).Info("The VM's network address claims are not released yet", "error", cerr.Error())
			}
			return ctrl.Result{RequeueAfter: providerErrorRetryInterval}, nil
		}
		return r.removeFinalizer(ctx, vm)
	}
	step, res, err := r.startAttempt(ctx, vm, ia, contracts.OperationRequest{Kind: contracts.OperationKindDelete, VM: ref}, ref.HostID)
	return r.afterDeleteStep(ctx, vm, ia, infravirtrigaudiov1beta1.OperationAttemptKindDelete, step, res, err, force)
}

// msgDeleteNotConfirmed is the hold of a Delete recorded Succeeded that its
// stored intent or the Provider does not confirm.
var msgDeleteNotConfirmed = "the VM's Delete is recorded Succeeded, but its stored intent or the Provider does not confirm it " +
	"(status.operationAttempts may have been edited); " + operationHoldRecovery

// confirmDeleteRelease releases the finalizer of a VM whose Delete attempt d
// is recorded Succeeded but whose release was not made by the reconcile that
// recorded it (a restart in between, or an edited status): the Delete's
// intent Secret must authenticate and match d, and the host must confirm it
// again with a fresh signed answer: the Delete's op_id COMPLETED, or the
// VM's placement DELETED (signedDeleteConfirmed). A task status, a re-send
// or a Describe that finds no VM never does. Otherwise the VM is held (or
// released by force-delete).
func (r *VirtualMachineReconciler) confirmDeleteRelease(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine,
	ia identityAttempt, d *infravirtrigaudiov1beta1.OperationAttempt, force bool) (ctrl.Result, error) {
	hold := func(res ctrl.Result) (ctrl.Result, error) {
		if force {
			return r.releaseLeavingHypervisorVM(ctx, vm, vmLeftOperationHeld)
		}
		return res, nil
	}
	prepared, found, err := r.loadIntent(ctx, vm, d.OpID, ia.providerCR.Namespace)
	switch {
	case err == nil && !found:
		return hold(r.holdOperation(ctx, vm, k8s.ReasonOperationStateLost, msgDeleteNotConfirmed, operationHoldRecheckInterval))
	case err != nil && errors.Is(err, errIntentTampered):
		return hold(r.holdIntentTampered(ctx, vm, ia.providerCR, d, err))
	case err != nil:
		log.FromContext(ctx).Info("Cannot read the Delete's operation-intent Secret; retrying", "error", err.Error())
		return ctrl.Result{RequeueAfter: providerErrorRetryInterval}, nil
	}
	cerr := r.checkIntent(ctx, vm, ia, d, prepared)
	switch {
	case cerr == nil, errors.Is(cerr, errIntentPredecessor):
	case errors.Is(cerr, errNoEnrolmentSource):
		return hold(r.holdNoEnrolmentSource(ctx, vm))
	case errors.Is(cerr, errIntentHostRevoked):
		return hold(r.holdHostRevoked(ctx, vm, ia.providerCR, d))
	default:
		return hold(r.holdIntentTampered(ctx, vm, ia.providerCR, d, cerr))
	}
	if !r.signedDeleteConfirmed(ctx, vm, ia, d, refOf(prepared)) {
		return hold(r.holdOperation(ctx, vm, k8s.ReasonOperationStateLost, msgDeleteNotConfirmed, operationHoldRecheckInterval))
	}
	return r.releaseAfterDelete(ctx, vm, ia, d.OpID)
}

// releaseAfterDelete removes the finalizer of a VM whose Delete attempt opID
// Succeeded, then deletes that attempt's intent Secret (the sweeper removes
// it if this fails). The Secret is deleted only once the finalizer is gone:
// while it is kept (claims not settled yet, for example after a conflict),
// the next reconcile's confirmDeleteRelease still needs the Secret, and
// without it the VM would be held for good.
func (r *VirtualMachineReconciler) releaseAfterDelete(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine,
	ia identityAttempt, opID string) (ctrl.Result, error) {
	// The claims of the deleted binding are released with the host's signed
	// answer that the placement is DELETED; until then the VM is held.
	// Force-delete does not wait: removeFinalizerForced leaves them Orphaned.
	forced := false
	if done, cerr := r.releaseClaimsAfterDelete(ctx, vm, ia, opID); !done {
		if force, ferr := r.forceDeleteHonoured(ctx, vm); ferr != nil || !force {
			log.FromContext(ctx).Info("The VM's network address claims wait for its host's signed answer that the placement is deleted",
				"error", fmt.Sprint(cerr))
			return ctrl.Result{RequeueAfter: providerErrorRetryInterval}, nil
		}
		forced = true
	}
	res, err := r.removeFinalizerWith(ctx, vm, forced)
	if err != nil {
		return res, err
	}
	if controllerutilContains(vm.Finalizers, infravirtrigaudiov1beta1.VirtualMachineFinalizer) {
		// Not released yet: the intent is kept for the next attempt.
		return res, nil
	}
	if derr := r.deleteIntent(ctx, ia.providerCR.Namespace, opID, vm.UID); derr != nil {
		log.FromContext(ctx).Info("Could not remove the Delete's operation-intent Secret; the sweeper will", "error", derr.Error())
	}
	return res, nil
}

// afterDeleteStep maps a step of an attempt of kind driven by identityDelete.
func (r *VirtualMachineReconciler) afterDeleteStep(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine,
	ia identityAttempt, kind infravirtrigaudiov1beta1.OperationAttemptKind, step attemptStep, res ctrl.Result, err error,
	force bool) (ctrl.Result, error) {
	switch {
	case err != nil:
		return res, err
	case step == stepSucceeded && kind == infravirtrigaudiov1beta1.OperationAttemptKindDelete:
		opID := ""
		if d := findAttempt(vm, contracts.OperationKindDelete); d != nil {
			opID = d.OpID
		}
		return r.releaseAfterDelete(ctx, vm, ia, opID)
	case step == stepSucceeded:
		// The Create in flight is over (its id is recorded): the Delete
		// follows on the next reconcile.
		return ctrl.Result{Requeue: true}, nil
	case force && (step == stepHeld || step == stepNotPerformed || r.forceReleasesExecuting(vm)):
		why := vmLeftOperationHeld
		if step == stepWaiting {
			why = vmLeftOperationExecuting
		}
		return r.releaseLeavingHypervisorVM(ctx, vm, why)
	}
	return res, nil
}

// nothingCreated reports whether no Create of vm was ever performed: it has
// no id and either no Create attempt (and no binding: a Create attempt is
// always recorded before its first send) or a latest Create attempt that was
// not performed (an attempt follows another only when that one was not
// performed).
func nothingCreated(vm *infravirtrigaudiov1beta1.VirtualMachine) bool {
	if vm.Status.ID != "" {
		return false
	}
	c := findAttempt(vm, contracts.OperationKindCreate)
	if c == nil {
		return bindingIDOf(vm) == ""
	}
	return c.Phase == infravirtrigaudiov1beta1.OperationAttemptPhaseTerminal && notPerformed(c.Outcome)
}

// vmLeftOperationHeld is why a force-delete released a VM whose
// operation-identity delete was held.
const vmLeftOperationHeld = "its operation-identity delete was held"

// vmLeftOperationExecuting is why a force-delete released a VM one of whose
// operations its host had not finished (forceReleasesExecuting).
const vmLeftOperationExecuting = "an operation of it was still running on its host, which may finish it later"

// identityAttemptsNeedHost reports whether an unbound VM still has an
// operation attempt that may have done something on a host (its pending host
// was cleared by hand): one in flight, or a Create that was performed or may
// have been.
func identityAttemptsNeedHost(vm *infravirtrigaudiov1beta1.VirtualMachine) bool {
	if len(vm.Status.OperationAttempts) == 0 {
		return false
	}
	return inFlightAttempt(vm) != nil || !nothingCreated(vm)
}

// holdOperationSignerUnavailable holds vm of a Provider that requires
// operation identity when the manager has no signer.
func (r *VirtualMachineReconciler) holdOperationSignerUnavailable(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine) ctrl.Result {
	return r.holdOperation(ctx, vm, k8s.ReasonOperationSignerUnavailable, msgOperationSignerUnavailable, operationHoldRecheckInterval)
}
