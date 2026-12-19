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

// The regulated profile's approval mutation guards.
const (
	// guardRegulatedApproverSignature: in the regulated profile an
	// approval counts only with a verified approver signature.
	guardRegulatedApproverSignature mutationGuard = "fencing-regulated-approver-signature"
	// guardApproverRevocationsRequired: an unreadable revocation list
	// leaves every approval uncounted.
	guardApproverRevocationsRequired mutationGuard = "fencing-approver-revocations-required"
	// guardApproverRevoked: a revoked approver certificate or key does not
	// count.
	guardApproverRevoked mutationGuard = "fencing-approver-revoked"
	// guardApproverCertIdentity: the approver certificate names the
	// approval's sealed identity.
	guardApproverCertIdentity mutationGuard = "fencing-approver-cert-identity"
	// guardApproverKeyDistinct: one approver key counts once per request.
	guardApproverKeyDistinct mutationGuard = "fencing-approver-key-distinct"
	// guardConsumedRegulatedEvidence: a request consumed under the
	// regulated profile carries the required count of approvals, each with
	// its approver certificate and signature.
	guardConsumedRegulatedEvidence mutationGuard = "fencing-consumed-regulated-evidence"
	// guardPlacementRecordApprovals: a placement delete recorded under the
	// regulated profile carries its request's consumed approver list (and
	// is not recorded without it).
	guardPlacementRecordApprovals mutationGuard = "fencing-placement-record-approvals"
	// guardRegulatedNeedsCustody: the regulated profile refuses to start
	// with the development signer (the anchor key in the manager).
	guardRegulatedNeedsCustody mutationGuard = "fencing-regulated-needs-custody"
)

// approvalMutationGuards lists the guards declared in this file.
func approvalMutationGuards() []mutationGuard {
	return []mutationGuard{guardRegulatedApproverSignature, guardApproverRevocationsRequired, guardApproverRevoked,
		guardApproverCertIdentity, guardApproverKeyDistinct, guardConsumedRegulatedEvidence, guardPlacementRecordApprovals,
		guardRegulatedNeedsCustody}
}
