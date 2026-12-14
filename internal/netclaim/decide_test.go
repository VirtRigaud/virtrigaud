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
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"

	infrav1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
)

const (
	pReserved  = infrav1beta1.NetworkClaimPhaseReserved
	pInUse     = infrav1beta1.NetworkClaimPhaseInUse
	pReleasing = infrav1beta1.NetworkClaimPhaseReleasing
	pOrphaned  = infrav1beta1.NetworkClaimPhaseOrphaned
	pReleased  = infrav1beta1.NetworkClaimPhaseReleased
)

// expectDecision is the release table written out independently of Decide
// (one row per line of the table).
func expectDecision(f Facts) Decision {
	hold := f.HoldReason
	if hold == "" || hold == "bogus" {
		hold = infrav1beta1.NetworkClaimHoldHostUnreachable
	}
	phase := f.Phase
	if phase == "" {
		phase = pReserved
	}
	keep, del := Decision{Action: ActionKeep}, Decision{Action: ActionDelete}
	orphan := Decision{Action: ActionOrphan, HoldReason: infrav1beta1.NetworkClaimHoldOwnerGone}
	recovery := f.Proof == ProofRecoveryApproved
	ownerProof := f.Proof == ProofVMDeleted || f.Proof == ProofNotAuthorised || f.Proof == ProofNeverPlaced
	switch {
	case f.Deleting && phase == pReleased:
		return Decision{Action: ActionFinalize}
	case f.Deleting:
		return Decision{Action: ActionUnreleasedDelete}
	case phase == pReleased:
		return del
	case phase == pReserved && (!f.OwnerPresent || !f.Wanted):
		return del
	case phase == pReserved:
		return keep
	case phase == pInUse && !f.OwnerPresent:
		return orphan
	case phase == pInUse && !f.Wanted:
		return Decision{Action: ActionReleasing, HoldReason: hold}
	case phase == pInUse:
		return keep
	case phase == pReleasing && recovery:
		return del
	case phase == pReleasing && !f.OwnerPresent:
		return orphan
	case phase == pReleasing && f.Wanted:
		return keep
	case phase == pReleasing && ownerProof:
		return del
	case phase == pReleasing:
		return Decision{Action: ActionHold, HoldReason: hold}
	case phase == pOrphaned && recovery:
		return del
	}
	return keep
}

// TestDecide_Exhaustive walks every combination of the facts and checks
// Decide against the table and its safety invariants.
func TestDecide_Exhaustive(t *testing.T) {
	phases := []string{"", pReserved, pInUse, pReleasing, pOrphaned, pReleased, "Unknown"}
	proofs := []Proof{ProofNone, ProofVMDeleted, ProofNotAuthorised, ProofNeverPlaced, ProofRecoveryApproved}
	holds := []string{"", infrav1beta1.NetworkClaimHoldHostUnreachable, infrav1beta1.NetworkClaimHoldOperationInDoubt,
		infrav1beta1.NetworkClaimHoldStillAuthorised, "bogus"}
	n := 0
	for _, phase := range phases {
		for _, deleting := range []bool{false, true} {
			for _, owner := range []bool{false, true} {
				for _, wanted := range []bool{false, true} {
					for _, proof := range proofs {
						for _, hold := range holds {
							f := Facts{Phase: phase, Deleting: deleting, OwnerPresent: owner, Wanted: wanted, Proof: proof, HoldReason: hold}
							d := Decide(f)
							n++
							name := fmt.Sprintf("%+v", f)
							assert.Equal(t, expectDecision(f), d, name)
							// Invariants, independently of the table.
							if d.Action == ActionFinalize {
								assert.Equal(t, pReleased, phase, "only a released claim is finalized: %s", name)
							}
							if deleting {
								assert.Contains(t, []Action{ActionFinalize, ActionUnreleasedDelete}, d.Action, name)
							}
							if d.Action == ActionDelete {
								switch phase {
								case pReleased:
									// The manager's recorded release, resumed.
								case "", pReserved:
									assert.True(t, !owner || !wanted, "a wanted Reserved claim is never deleted: %s", name)
								case pReleasing:
									assert.True(t, proof != ProofNone, "a Releasing claim is deleted only with proof: %s", name)
									if proof != ProofRecoveryApproved {
										assert.True(t, owner, "without its owner only a recovery request releases: %s", name)
									}
								case pOrphaned:
									assert.Equal(t, ProofRecoveryApproved, proof, "an Orphaned claim is released only by recovery: %s", name)
								default:
									t.Errorf("deleted in phase %q: %s", phase, name)
								}
							}
							if (phase == pInUse || phase == pReleasing || phase == pOrphaned) && !owner && !deleting &&
								proof != ProofRecoveryApproved {
								assert.NotEqual(t, ActionDelete, d.Action, "owner gone: never released: %s", name)
							}
						}
					}
				}
			}
		}
	}
	assert.Equal(t, 7*2*2*2*5*5, n)
}

// Rows of the table, spelled out.
func TestDecide_Rows(t *testing.T) {
	cases := []struct {
		name string
		f    Facts
		want Action
	}{
		{"reserved, abandoned", Facts{Phase: pReserved, OwnerPresent: true}, ActionDelete},
		{"reserved, owner gone", Facts{Phase: pReserved, Wanted: true}, ActionDelete},
		{"empty phase is Reserved", Facts{OwnerPresent: true, Wanted: true}, ActionKeep},
		{"in use, wanted", Facts{Phase: pInUse, OwnerPresent: true, Wanted: true, Proof: ProofVMDeleted}, ActionKeep},
		{"in use, unwanted, even with proof", Facts{Phase: pInUse, OwnerPresent: true, Proof: ProofVMDeleted}, ActionReleasing},
		{"in use, owner gone", Facts{Phase: pInUse, Proof: ProofVMDeleted}, ActionOrphan},
		{"in use, owner gone, recovery does not skip Orphaned", Facts{Phase: pInUse, Proof: ProofRecoveryApproved}, ActionOrphan},
		{"releasing, P1", Facts{Phase: pReleasing, OwnerPresent: true, Proof: ProofVMDeleted}, ActionDelete},
		{"releasing, P2", Facts{Phase: pReleasing, OwnerPresent: true, Proof: ProofNotAuthorised}, ActionDelete},
		{"releasing, P3", Facts{Phase: pReleasing, OwnerPresent: true, Proof: ProofNeverPlaced}, ActionDelete},
		{"releasing, no proof", Facts{Phase: pReleasing, OwnerPresent: true}, ActionHold},
		{"releasing, owner gone", Facts{Phase: pReleasing, Proof: ProofVMDeleted}, ActionOrphan},
		{"releasing, held, recovery", Facts{Phase: pReleasing, Proof: ProofRecoveryApproved}, ActionDelete},
		{"orphaned, P1 is not enough", Facts{Phase: pOrphaned, Proof: ProofVMDeleted}, ActionKeep},
		{"orphaned, recovery", Facts{Phase: pOrphaned, Proof: ProofRecoveryApproved}, ActionDelete},
		{"released by the manager and deleted", Facts{Phase: pReleased, Deleting: true}, ActionFinalize},
		{"released, delete not done yet (restart)", Facts{Phase: pReleased}, ActionDelete},
		{"orphaned, deleted by someone else", Facts{Phase: pOrphaned, Deleting: true, Proof: ProofRecoveryApproved}, ActionUnreleasedDelete},
		{"in use, deleted by someone else", Facts{Phase: pInUse, Deleting: true, OwnerPresent: true, Wanted: true}, ActionUnreleasedDelete},
		{"reserved, deleted by someone else", Facts{Phase: pReserved, Deleting: true}, ActionUnreleasedDelete},
	}
	for _, c := range cases {
		assert.Equal(t, c.want, Decide(c.f).Action, c.name)
	}
	assert.Equal(t, infrav1beta1.NetworkClaimHoldOperationInDoubt,
		Decide(Facts{Phase: pReleasing, OwnerPresent: true, HoldReason: infrav1beta1.NetworkClaimHoldOperationInDoubt}).HoldReason)
}
