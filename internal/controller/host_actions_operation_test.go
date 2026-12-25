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
	"testing"

	"github.com/stretchr/testify/assert"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/fencing"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// TestJudgeOperationAnswer: an operation action is applied only on a signed
// answer naming its op_id in the action's state; a hold the host keeps on
// evidence that asking again does not change, another state, or an identity
// refusal is final; an undecided probe is retried.
func TestJudgeOperationAnswer(t *testing.T) {
	op := bytes.Repeat([]byte{0xAB}, 16)
	other := bytes.Repeat([]byte{0xCD}, 16)
	const (
		applied   = providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_APPLIED
		already   = providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_ALREADY_APPLIED
		notAppl   = providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_NOT_APPLICABLE
		refused   = providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED
		completed = providerv1.OperationRecordState_OPERATION_RECORD_STATE_COMPLETED
		dirty     = providerv1.OperationRecordState_OPERATION_RECORD_STATE_FAILED_DIRTY
		unknown   = providerv1.OperationRecordState_OPERATION_RECORD_STATE_OUTCOME_UNKNOWN
		executing = providerv1.OperationRecordState_OPERATION_RECORD_STATE_EXECUTING
	)
	reinspect, release := fencing.HostActionOperationReinspect, fencing.HostActionOperationRelease
	for name, tc := range map[string]struct {
		action         string
		out            providerv1.AuthorityOutcome
		opID           []byte
		state          providerv1.OperationRecordState
		reason         string
		applied, final bool
	}{
		"reinspected":                {action: reinspect, out: applied, opID: op, state: completed, applied: true},
		"reinspected already":        {action: reinspect, out: already, opID: op, state: completed, applied: true},
		"completed before":           {action: reinspect, out: notAppl, opID: op, state: completed, applied: true},
		"another operation":          {action: reinspect, out: applied, opID: other, state: completed},
		"applied in another state":   {action: reinspect, out: applied, opID: op, state: dirty},
		"evidence absent":            {action: reinspect, out: notAppl, opID: op, state: unknown, reason: hostidentity.AuthorityReasonEvidenceAbsent, final: true},
		"step not started":           {action: reinspect, out: notAppl, opID: op, state: unknown, reason: hostidentity.AuthorityReasonStepNotStarted, final: true},
		"probe undecided":            {action: reinspect, out: notAppl, opID: op, state: unknown, reason: hostidentity.AuthorityReasonEvidenceUndecided},
		"running":                    {action: reinspect, out: notAppl, opID: op, state: executing, final: true},
		"released":                   {action: release, out: applied, opID: op, state: dirty, applied: true},
		"release of a completed one": {action: release, out: notAppl, opID: op, state: completed, final: true},
		"still runnable":             {action: release, out: notAppl, opID: op, state: executing, reason: hostidentity.AuthorityReasonOperationRunnable, final: true},
		"identity refused":           {action: release, out: refused, reason: hostidentity.AuthorityReasonOpKnown, final: true},
		"op not found":               {action: reinspect, out: refused, reason: hostidentity.AuthorityReasonOpNotFound, final: true},
		"another store":              {action: release, out: refused, reason: "PRECONDITION_FAILED", final: true},
		"store busy":                 {action: release, out: refused, reason: "store_busy"},
	} {
		a := &providerv1.AuthorityAnswer{Outcome: tc.out, OpId: tc.opID, OpState: tc.state, OutcomeReason: tc.reason}
		gotApplied, gotFinal, why := judgeOperationAnswer(tc.action, op, a)
		assert.Equal(t, tc.applied, gotApplied, "%s: applied (%s)", name, why)
		assert.Equal(t, tc.final, gotFinal, "%s: final (%s)", name, why)
		if tc.reason != "" && tc.state != 0 {
			assert.Contains(t, why, tc.reason, name)
		}
	}
}

// TestReleasedDelete: only a Delete released by an approved recovery
// request lets a new Delete attempt follow; a Create or power attempt
// released, any other dirty Delete, or another kind asked for does not.
func TestReleasedDelete(t *testing.T) {
	dirty := infravirtrigaudiov1beta1.OperationAttemptOutcomeFailedDirty
	del, create := infravirtrigaudiov1beta1.OperationAttemptKindDelete, infravirtrigaudiov1beta1.OperationAttemptKindCreate
	at := func(k infravirtrigaudiov1beta1.OperationAttemptKind, reason string) *infravirtrigaudiov1beta1.OperationAttempt {
		return &infravirtrigaudiov1beta1.OperationAttempt{Kind: k, Outcome: dirty, OutcomeReason: reason}
	}
	assert.True(t, releasedDelete(at(del, outcomeOperationRelease), contracts.OperationKindDelete))
	assert.False(t, releasedDelete(at(del, "effect_error"), contracts.OperationKindDelete))
	assert.False(t, releasedDelete(at(create, outcomeOperationRelease), contracts.OperationKindCreate))
	assert.False(t, releasedDelete(at(del, outcomeOperationRelease), contracts.OperationKindPowerOn))
}
