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

// The mutation guards of operation actions on a gone VirtualMachine, and of
// a placement_delete after an operation_release.
const (
	// guardGoneOpVMGone: the gone VirtualMachine form is refused while a
	// VirtualMachine with the request's uid exists.
	guardGoneOpVMGone mutationGuard = "fencing-gone-op-vm-gone"
	// guardGoneOpVerified: only verified signed answers name the
	// operation.
	guardGoneOpVerified mutationGuard = "fencing-gone-op-verified"
	// guardGoneOpHost: the answers are signed by the request's host.
	guardGoneOpHost mutationGuard = "fencing-gone-op-host"
	// guardGoneOpFresh: the answers answer requests made after the
	// VirtualMachine was read gone, and are at most PlacementEvidenceMaxAge
	// old.
	guardGoneOpFresh mutationGuard = "fencing-gone-op-fresh"
	// guardGoneOpResidueMeasured: the residue report holds a recent measured
	// snapshot that lists every placement.
	guardGoneOpResidueMeasured mutationGuard = "fencing-gone-op-residue-measured"
	// guardGoneOpProvider: the host records the placement for the request's
	// Provider.
	guardGoneOpProvider mutationGuard = "fencing-gone-op-provider"
	// guardGoneOpOwner: a recorded owner is the request's VirtualMachine.
	guardGoneOpOwner mutationGuard = "fencing-gone-op-owner"
	// guardGoneOpBusy: the op_id the request names is the operation that
	// holds the placement.
	guardGoneOpBusy mutationGuard = "fencing-gone-op-busy"
	// guardGoneOpSameEnrolment: the answers are signed under one enrolment,
	// whose operation the answer names.
	guardGoneOpSameEnrolment mutationGuard = "fencing-gone-op-same-enrolment"
	// guardGoneOpSameStore: the answers name one operation store.
	guardGoneOpSameStore mutationGuard = "fencing-gone-op-same-store"
	// guardGoneOpSnapshotAfterGone: what a residue snapshot says ends a
	// request only when it was read after the manager found the request's
	// VirtualMachine gone.
	guardGoneOpSnapshotAfterGone mutationGuard = "fencing-gone-op-snapshot-after-gone"
	// guardGoneOpIdentity: the answer is about the op_id asked, recorded
	// for the request's VM uid and binding.
	guardGoneOpIdentity mutationGuard = "fencing-gone-op-identity"
	// guardGoneOpOutcomeUnknown: the host records the operation held
	// OUTCOME_UNKNOWN.
	guardGoneOpOutcomeUnknown mutationGuard = "fencing-gone-op-outcome-unknown"
	// guardGoneOpRecordFromAnswers: the record of a gone VirtualMachine's
	// operation is written only from the host's signed answers, never from
	// the answer the driver hands over.
	guardGoneOpRecordFromAnswers mutationGuard = "fencing-gone-op-record-from-answers"
	// guardPlacementReleasedProof: a placement's busy operation stops
	// holding it against a placement_delete only on the host's signed
	// answer that it ended FAILED_DIRTY.
	guardPlacementReleasedProof mutationGuard = "fencing-placement-released-proof"
	// guardPlacementSettlesDirty: a busy operation the host signs
	// FAILED_DIRTY for a reason other than operation_release (a dirty
	// failure of its own) stops holding the placement too.
	guardPlacementSettlesDirty mutationGuard = "fencing-placement-settles-dirty"
	// guardGoneOpRecordAnswers: an operation action's record names either
	// all of the signed answers a gone VirtualMachine's operation was read
	// from (32-byte digests and their times) or none of them.
	guardGoneOpRecordAnswers mutationGuard = "fencing-gone-op-record-answers"
	// guardPlacementRecordReleased: a placement delete record names a
	// released operation only with its 16-byte op_id and the 32-byte digest
	// of the host's signed answer that showed it released.
	guardPlacementRecordReleased mutationGuard = "fencing-placement-record-released"
	// guardStoppedOpNamed: a release of an operation its host has not
	// finished names the op_id.
	guardStoppedOpNamed mutationGuard = "fencing-stopped-op-named"
	// guardStoppedAgentAPI: a stopped operation's release is consumed and
	// delivered only for a host whose agent ends such an operation.
	guardStoppedAgentAPI mutationGuard = "fencing-stopped-agent-api"
	// guardStoppedInherited: a stopped operation's release is consumed and
	// delivered only while the host lists the operation, at this term's
	// epoch, as not adopted.
	guardStoppedInherited mutationGuard = "fencing-stopped-inherited"
	// guardStoppedRecordAttached: a stopped operation's release carries the
	// host's record.
	guardStoppedRecordAttached mutationGuard = "fencing-stopped-record-attached"
	// guardStoppedVMGoneAtSend: the VirtualMachine is read gone again
	// before every delivery of a stopped operation's release.
	guardStoppedVMGoneAtSend mutationGuard = "fencing-stopped-vm-gone-at-send"
	// guardStoppedNotAfterAtSend: a stopped operation's release is not
	// delivered at or after the request's notAfter.
	guardStoppedNotAfterAtSend mutationGuard = "fencing-stopped-not-after-at-send"
	// guardPlacementStrandedEnds: a placement_delete whose Delete the host
	// has not finished ends once its notAfter passed and a new manager term
	// stopped the Delete.
	guardPlacementStrandedEnds mutationGuard = "fencing-placement-stranded-ends"
	// guardPlacementStrandedWaits: such a request ends only after a step of
	// the Delete that was running when it was stopped must have ended.
	guardPlacementStrandedWaits mutationGuard = "fencing-placement-stranded-waits"
)

// goneOpMutationGuards lists the guards declared in this file.
func goneOpMutationGuards() []mutationGuard {
	return []mutationGuard{guardGoneOpVMGone, guardGoneOpVerified, guardGoneOpHost, guardGoneOpFresh, guardGoneOpResidueMeasured,
		guardGoneOpProvider, guardGoneOpOwner, guardGoneOpBusy, guardGoneOpSameEnrolment, guardGoneOpSameStore, guardGoneOpSnapshotAfterGone, guardGoneOpIdentity,
		guardGoneOpOutcomeUnknown, guardGoneOpRecordFromAnswers, guardPlacementReleasedProof, guardGoneOpRecordAnswers,
		guardPlacementRecordReleased, guardPlacementSettlesDirty, guardStoppedOpNamed, guardStoppedAgentAPI, guardStoppedInherited,
		guardStoppedRecordAttached, guardStoppedVMGoneAtSend, guardStoppedNotAfterAtSend, guardPlacementStrandedEnds,
		guardPlacementStrandedWaits}
}
