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

package netclaim

import (
	infrav1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
)

// Proof is the evidence a caller holds that a claim's address can no longer
// be in use on any host. Only the owner's reconcile builds P1 to P3; only
// the recovery request action builds ProofRecoveryApproved.
type Proof int

const (
	// ProofNone: no evidence.
	ProofNone Proof = iota
	// ProofVMDeleted (P1): a fresh signed answer of the claim's binding says
	// the VM is deleted on its host (the host removes every TAP before it
	// forgets the VM), and no other binding or attempt of the VM is in
	// doubt.
	ProofVMDeleted
	// ProofNotAuthorised (P2): a fresh signed answer of the claim's binding
	// shows no NIC carrying the address in an active allow-set, no attempt
	// of the VM has an undetermined outcome and no create is pending.
	ProofNotAuthorised
	// ProofNeverPlaced (P3): the VM was never placed (no id, host or pending
	// host) and every attempt ended definitely without host resources.
	ProofNeverPlaced
	// ProofRecoveryApproved: an approved recovery request names the claim's
	// owner VM or host, with verified fencing or quarantine evidence of the
	// old host or a signed answer that the VM is gone. It releases only an
	// Orphaned or held Releasing claim.
	ProofRecoveryApproved
)

// Facts are what a caller established, through uncached reads and fresh
// signed answers, about one claim it read from the API server.
type Facts struct {
	// Phase is the claim's status.phase ("" is Reserved).
	Phase string
	// Deleting: the claim has a deletion timestamp. Who deleted it is not
	// known: only the phase Released says the manager decided it.
	Deleting bool
	// OwnerPresent: a VirtualMachine with the claim's owner namespace, name
	// and uid exists.
	OwnerPresent bool
	// Wanted: the owner still wants this address on this NIC at this
	// binding (its spec, the catalogue policy and its current binding).
	Wanted bool
	// Proof the caller holds.
	Proof Proof
	// HoldReason is why a Releasing claim without proof is held
	// (HostUnreachable, OperationInDoubt or StillAuthorised; empty:
	// HostUnreachable).
	HoldReason string
}

// Action is what to do with a claim.
type Action int

const (
	// ActionKeep: nothing.
	ActionKeep Action = iota
	// ActionDelete: release the claim: record phase Released, delete it and
	// remove its finalizer.
	ActionDelete
	// ActionFinalize: the manager released and deleted it; remove the
	// finalizer.
	ActionFinalize
	// ActionReleasing: set phase Releasing (with the hold reason).
	ActionReleasing
	// ActionHold: keep it Releasing, recording the hold reason.
	ActionHold
	// ActionOrphan: set phase Orphaned with hold reason OwnerGone.
	ActionOrphan
	// ActionUnreleasedDelete: the claim was deleted without the manager's
	// release mark (by someone else while the admission policy was absent,
	// or by the API server deleting the CRD). Its finalizer stays, so its
	// address stays taken; the caller warns.
	ActionUnreleasedDelete
)

// String names the action.
func (a Action) String() string {
	return [...]string{"Keep", "Delete", "Finalize", "Releasing", "Hold", "Orphan", "UnreleasedDelete"}[a]
}

// Decision is an Action and, for Releasing and Hold, the hold reason.
type Decision struct {
	Action     Action
	HoldReason string
}

// normalPhase maps the empty phase to Reserved.
func normalPhase(p string) string {
	if p == "" {
		return infrav1beta1.NetworkClaimPhaseReserved
	}
	return p
}

// Decide is the release decision table. A claim is released only:
//   - Reserved (never sent): when its owner is gone or no longer wants it;
//   - Releasing: with proof P1, P2 or P3;
//   - Orphaned or held Releasing: with an approved recovery request.
//
// An InUse or Releasing claim whose owner is gone becomes Orphaned and is
// never released without a recovery request: the previous VM may still run
// on an unreachable host. A release first records phase Released, then
// deletes; a Released claim is deleted (again) and, once deleted,
// finalized. A deleted claim in any other phase keeps its finalizer. An
// unknown phase is kept.
func Decide(f Facts) Decision {
	released := f.Phase == infrav1beta1.NetworkClaimPhaseReleased
	switch {
	case f.Deleting && released:
		return Decision{Action: ActionFinalize}
	case f.Deleting:
		return Decision{Action: ActionUnreleasedDelete}
	case released:
		return Decision{Action: ActionDelete}
	}
	hold := f.HoldReason
	switch hold {
	case infrav1beta1.NetworkClaimHoldHostUnreachable, infrav1beta1.NetworkClaimHoldOperationInDoubt,
		infrav1beta1.NetworkClaimHoldStillAuthorised:
	default:
		hold = infrav1beta1.NetworkClaimHoldHostUnreachable
	}
	switch normalPhase(f.Phase) {
	case infrav1beta1.NetworkClaimPhaseReserved:
		if !f.OwnerPresent || !f.Wanted {
			return Decision{Action: ActionDelete}
		}
	case infrav1beta1.NetworkClaimPhaseInUse:
		switch {
		case !f.OwnerPresent:
			return Decision{Action: ActionOrphan, HoldReason: infrav1beta1.NetworkClaimHoldOwnerGone}
		case !f.Wanted:
			return Decision{Action: ActionReleasing, HoldReason: hold}
		}
	case infrav1beta1.NetworkClaimPhaseReleasing:
		switch {
		case f.Proof == ProofRecoveryApproved:
			return Decision{Action: ActionDelete}
		case !f.OwnerPresent:
			return Decision{Action: ActionOrphan, HoldReason: infrav1beta1.NetworkClaimHoldOwnerGone}
		case f.Wanted:
			// Wanted again: the next realisation marks it InUse.
		case f.Proof == ProofVMDeleted, f.Proof == ProofNotAuthorised, f.Proof == ProofNeverPlaced:
			return Decision{Action: ActionDelete}
		default:
			return Decision{Action: ActionHold, HoldReason: hold}
		}
	case infrav1beta1.NetworkClaimPhaseOrphaned:
		if f.Proof == ProofRecoveryApproved {
			return Decision{Action: ActionDelete}
		}
	}
	return Decision{Action: ActionKeep}
}
