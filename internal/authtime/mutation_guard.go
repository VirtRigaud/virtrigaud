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

package authtime

// mutationGuard names a safety check of the authenticated time client that
// a mutation test build can switch off, so that a test proves it notices
// the check's removal (hack/agent-mutation.sh). In every ordinary build
// mutationOff is a constant false and the compiler removes the branch.
type mutationGuard string

// The authenticated time client's mutation guards.
const (
	// guardConfigDistinctKeys: no two configured sources share a public key.
	guardConfigDistinctKeys mutationGuard = "authtime-config-distinct-keys"
	// guardConfigDistinctOperators: no two configured sources share an
	// operator (independence domain).
	guardConfigDistinctOperators mutationGuard = "authtime-config-distinct-operators"
	// guardConfigDistinctAddresses: no two configured sources share an
	// address.
	guardConfigDistinctAddresses mutationGuard = "authtime-config-distinct-addresses"
	// guardConfigFileMode: a configuration file that group or others may
	// write is refused.
	guardConfigFileMode mutationGuard = "authtime-config-file-mode"
	// guardRadius: a reply's radius is at most the configured maximum.
	guardRadius mutationGuard = "authtime-radius"
	// guardRoundTrip: a reply arrived within the configured maximum round
	// trip.
	guardRoundTrip mutationGuard = "authtime-round-trip"
	// guardQuorum: an agreement needs the configured quorum of sources.
	guardQuorum mutationGuard = "authtime-quorum"
	// guardAgreement: readings that do not overlap fail the sample.
	guardAgreement mutationGuard = "authtime-agreement"
	// guardIndependentPeers: two sources answering from one network address
	// fail the sample.
	guardIndependentPeers mutationGuard = "authtime-independent-peers"
	// guardRollback: an agreement that lies before the persisted floor
	// fails the sample.
	guardRollback mutationGuard = "authtime-rollback"
	// guardFloorPersistFirst: a sample is used only after its floor is
	// persisted.
	guardFloorPersistFirst mutationGuard = "authtime-floor-persist-first"
	// guardFloorChecksum: a persisted floor whose checksum does not match is
	// refused.
	guardFloorChecksum mutationGuard = "authtime-floor-checksum"
	// guardOfflineBound: the extrapolated time is refused past the maximum
	// offline duration.
	guardOfflineBound mutationGuard = "authtime-offline-bound"
	// guardEvidenceFresh: a sample is reused only within the maximum
	// evidence age.
	guardEvidenceFresh mutationGuard = "authtime-evidence-fresh"
	// guardValidityInterval: a validity window must contain the whole
	// authenticated interval.
	guardValidityInterval mutationGuard = "authtime-validity-interval"
	// guardEvidenceBinding: archived evidence's nonce is derived from its
	// previous reply and blind.
	guardEvidenceBinding mutationGuard = "authtime-evidence-binding"
	// guardChainOrder: a chain whose later reply lies wholly before an
	// earlier one is reported as misbehaviour.
	guardChainOrder mutationGuard = "authtime-chain-order"
	// guardProofFloor: a proof source's reply that lies before the floor is
	// not relayed.
	guardProofFloor mutationGuard = "authtime-proof-floor"
)

// mutationGuards lists every guard declared above.
func mutationGuards() []mutationGuard {
	return []mutationGuard{guardConfigDistinctKeys, guardConfigDistinctOperators, guardConfigDistinctAddresses,
		guardConfigFileMode, guardRadius, guardRoundTrip, guardQuorum, guardAgreement, guardIndependentPeers, guardRollback,
		guardFloorPersistFirst, guardFloorChecksum, guardOfflineBound, guardEvidenceFresh, guardValidityInterval,
		guardEvidenceBinding, guardChainOrder, guardProofFloor}
}
