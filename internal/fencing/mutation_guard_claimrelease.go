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

// The claim release executor's mutation guards.
const (
	// guardClaimReleaseHostOfProvider: the request's host is a Host of the
	// target Provider.
	guardClaimReleaseHostOfProvider mutationGuard = "fencing-claim-release-host-of-provider"
	// guardClaimReleaseHostIdentity: every claim records its binding Host's
	// namespace and Provider uid, and they are the request's (a Host name
	// is unique only per namespace).
	guardClaimReleaseHostIdentity mutationGuard = "fencing-claim-release-host-identity"
	// guardClaimReleaseOrphanedOnly: only an Orphaned claim is released (a
	// claim in any other phase is refused).
	guardClaimReleaseOrphanedOnly mutationGuard = "fencing-claim-release-orphaned-only"
	// guardClaimReleaseOwnerGone: the claims' owner VirtualMachine is gone.
	guardClaimReleaseOwnerGone mutationGuard = "fencing-claim-release-owner-gone"
	// guardClaimReleasePolicy: the claims admission policy is verified
	// before a request is consumed and before a claim is changed.
	guardClaimReleasePolicy mutationGuard = "fencing-claim-release-policy"
	// guardClaimReleaseProofBeforeConsume: a request is consumed only with a
	// proof had now.
	guardClaimReleaseProofBeforeConsume mutationGuard = "fencing-claim-release-proof-before-consume"
	// guardClaimReleaseAuditRecord: the claim release record is written to
	// the authority log before any claim is released.
	guardClaimReleaseAuditRecord mutationGuard = "fencing-claim-release-audit-record"
	// guardClaimProofHost: the proof is signed by the claims' binding host.
	guardClaimProofHost mutationGuard = "fencing-claim-proof-host"
	// guardClaimProofBinding: the proof is about the claims' VM uid and
	// binding.
	guardClaimProofBinding mutationGuard = "fencing-claim-proof-binding"
	// guardClaimProofDeleted: the proof signs the placement DELETED.
	guardClaimProofDeleted mutationGuard = "fencing-claim-proof-deleted"
	// guardClaimProofAfterRead: the proof answers a request made after the
	// claims were read Orphaned.
	guardClaimProofAfterRead mutationGuard = "fencing-claim-proof-after-read"
	// guardClaimProofFresh: the proof is at most ClaimProofMaxAge old.
	guardClaimProofFresh mutationGuard = "fencing-claim-proof-fresh"
)

// claimReleaseMutationGuards lists the guards declared in this file.
func claimReleaseMutationGuards() []mutationGuard {
	return []mutationGuard{guardClaimReleaseHostOfProvider, guardClaimReleaseHostIdentity, guardClaimReleaseOrphanedOnly, guardClaimReleaseOwnerGone,
		guardClaimReleasePolicy, guardClaimReleaseProofBeforeConsume, guardClaimReleaseAuditRecord, guardClaimProofHost,
		guardClaimProofBinding, guardClaimProofDeleted, guardClaimProofAfterRead, guardClaimProofFresh}
}
