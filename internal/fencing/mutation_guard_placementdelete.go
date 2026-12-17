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

// The placement delete evaluator's mutation guards.
const (
	// guardPlacementDeleteTwoApprovers: the regulated profile needs two
	// approvers for a placement_delete.
	guardPlacementDeleteTwoApprovers mutationGuard = "fencing-placement-delete-two-approvers"
	// guardPlacementDeleteHostOfProvider: the request's host is a Host of
	// the target Provider, and the Provider is the request's by uid.
	guardPlacementDeleteHostOfProvider mutationGuard = "fencing-placement-delete-host-of-provider"
	// guardPlacementDeleteProviderHeld: a Provider its fencing authority
	// holds is waited for.
	guardPlacementDeleteProviderHeld mutationGuard = "fencing-placement-delete-provider-held"
	// guardPlacementDeleteVMGoneByName: the VirtualMachine the request names
	// (namespace, name) does not exist with the request's uid.
	guardPlacementDeleteVMGoneByName mutationGuard = "fencing-placement-delete-vm-gone-by-name"
	// guardPlacementDeleteVMGoneByUID: no VirtualMachine anywhere has the
	// request's uid.
	guardPlacementDeleteVMGoneByUID mutationGuard = "fencing-placement-delete-vm-gone-by-uid"
	// guardPlacementDeleteVMListPaged: the cluster-wide list reads every
	// page.
	guardPlacementDeleteVMListPaged mutationGuard = "fencing-placement-delete-vm-list-paged"
	// guardPlacementEvidenceHost: the host's answers are signed by the
	// request's host.
	guardPlacementEvidenceHost mutationGuard = "fencing-placement-evidence-host"
	// guardPlacementEvidenceBinding: the host's answer is about the
	// request's VM uid and binding.
	guardPlacementEvidenceBinding mutationGuard = "fencing-placement-evidence-binding"
	// guardPlacementEvidenceFresh: the host's answer about the placement
	// answers a request made after the VM was read gone, and is at most
	// PlacementEvidenceMaxAge old.
	guardPlacementEvidenceFresh mutationGuard = "fencing-placement-evidence-fresh"
	// guardPlacementEvidencePresence: only a placement the host signs
	// PRESENT or CREATING passes (DELETED, OTHER_BINDING and NO_RECORD
	// reject the request).
	guardPlacementEvidencePresence mutationGuard = "fencing-placement-evidence-presence"
	// guardPlacementResidueRequired: a measured residue report is required.
	guardPlacementResidueRequired mutationGuard = "fencing-placement-residue-required"
	// guardPlacementResidueSameEnrolment: the residue report is signed under
	// the enrolment that signed the answer about the placement.
	guardPlacementResidueSameEnrolment mutationGuard = "fencing-placement-residue-same-enrolment"
	// guardPlacementResidueFresh: the residue answer is fresh and its
	// snapshot at most PlacementResidueSnapshotMaxAge old.
	guardPlacementResidueFresh mutationGuard = "fencing-placement-residue-fresh"
	// guardPlacementResidueListed: the residue report lists the placement.
	guardPlacementResidueListed mutationGuard = "fencing-placement-residue-listed"
	// guardPlacementResidueProvider: the host records the placement for the
	// request's Provider.
	guardPlacementResidueProvider mutationGuard = "fencing-placement-residue-provider"
	// guardPlacementResidueOwner: a recorded owner is the request's
	// VirtualMachine.
	guardPlacementResidueOwner mutationGuard = "fencing-placement-residue-owner"
	// guardPlacementWhenRunning: a running VMM passes only with
	// whenRunning: Stop.
	guardPlacementWhenRunning mutationGuard = "fencing-placement-when-running"
	// guardPlacementNotBusy: a placement an operation still holds (busy, or
	// CREATING) waits; it never reaches PlacementDeletePending.
	guardPlacementNotBusy mutationGuard = "fencing-placement-not-busy"
	// guardPlacementEvidenceSameStore: the residue answer and the answer
	// about the placement name the same operation store.
	guardPlacementEvidenceSameStore mutationGuard = "fencing-placement-evidence-same-store"
	// guardPlacementRecordEvidenceDigest: a placement delete record's
	// evidence digest is the digest of its two answer digests.
	guardPlacementRecordEvidenceDigest mutationGuard = "fencing-placement-record-evidence-digest"
	// guardPlacementExecFinished: a request the log records as finished is
	// never acted on again.
	guardPlacementExecFinished mutationGuard = "fencing-placement-exec-finished"
	// guardPlacementExecRecheckBeforeRecord: every check runs again before
	// the record is written.
	guardPlacementExecRecheckBeforeRecord mutationGuard = "fencing-placement-exec-recheck-before-record"
	// guardPlacementExecRecheckBeforeSend: every check runs again
	// immediately before each delivery.
	guardPlacementExecRecheckBeforeSend mutationGuard = "fencing-placement-exec-recheck-before-send"
	// guardPlacementExecSameEnrolment: the host's answers are signed under
	// the record's enrolment (and store).
	guardPlacementExecSameEnrolment mutationGuard = "fencing-placement-exec-same-enrolment"
	// guardPlacementExecOpBinding: an operation the host records under the
	// op_id is a Delete of the placement whose intent digest is the record's
	// digest.
	guardPlacementExecOpBinding mutationGuard = "fencing-placement-exec-op-binding"
	// guardPlacementExecNotAfter: nothing is delivered at or after
	// notAfter, and an unreachable host ends the request there.
	guardPlacementExecNotAfter mutationGuard = "fencing-placement-exec-not-after"
	// guardPlacementExecDeleted: the request completes only on the host's
	// signed DELETED.
	guardPlacementExecDeleted mutationGuard = "fencing-placement-exec-deleted"
	// guardPlacementExecDeletedOpID: the DELETED tombstone's delete_op_id is
	// the record's op_id.
	guardPlacementExecDeletedOpID mutationGuard = "fencing-placement-exec-deleted-op-id"
	// guardPlacementExecRefusalFinal: a refusal the host repeats ends the
	// request.
	guardPlacementExecRefusalFinal mutationGuard = "fencing-placement-exec-refusal-final"
	// guardPlacementExecTakenLiveness: a REQUEST_CONSUMED or OP_ID_CONFLICT
	// is final only when the host records no operation under the op_id.
	guardPlacementExecTakenLiveness mutationGuard = "fencing-placement-exec-taken-liveness"
	// guardPlacementExecNotAfterAtSend: notAfter is read again immediately
	// before each send, after the checks.
	guardPlacementExecNotAfterAtSend mutationGuard = "fencing-placement-exec-not-after-at-send"
	// guardPlacementExecRecordUnreadable: a record that cannot be read ends
	// the request at notAfter.
	guardPlacementExecRecordUnreadable mutationGuard = "fencing-placement-exec-record-unreadable"
	// guardPlacementExecFinishedProof: a completed placement delete's
	// finished record carries the host's DELETED answer digest and its
	// signing enrolment.
	guardPlacementExecFinishedProof mutationGuard = "fencing-placement-exec-finished-proof"
)

// placementDeleteMutationGuards lists the guards declared in this file.
func placementDeleteMutationGuards() []mutationGuard {
	return []mutationGuard{guardPlacementDeleteTwoApprovers, guardPlacementDeleteHostOfProvider, guardPlacementDeleteProviderHeld,
		guardPlacementDeleteVMGoneByName, guardPlacementDeleteVMGoneByUID, guardPlacementDeleteVMListPaged, guardPlacementEvidenceHost,
		guardPlacementEvidenceBinding, guardPlacementEvidenceFresh, guardPlacementEvidencePresence, guardPlacementResidueRequired,
		guardPlacementResidueSameEnrolment, guardPlacementResidueFresh, guardPlacementResidueListed, guardPlacementResidueProvider,
		guardPlacementResidueOwner, guardPlacementWhenRunning, guardPlacementNotBusy, guardPlacementEvidenceSameStore,
		guardPlacementRecordEvidenceDigest, guardPlacementExecFinished, guardPlacementExecRecheckBeforeRecord,
		guardPlacementExecRecheckBeforeSend, guardPlacementExecSameEnrolment, guardPlacementExecOpBinding, guardPlacementExecNotAfter,
		guardPlacementExecDeleted, guardPlacementExecDeletedOpID, guardPlacementExecRefusalFinal, guardPlacementExecTakenLiveness,
		guardPlacementExecNotAfterAtSend, guardPlacementExecRecordUnreadable, guardPlacementExecFinishedProof}
}
