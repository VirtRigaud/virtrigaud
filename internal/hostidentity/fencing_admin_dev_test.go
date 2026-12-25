//go:build virtrigaud_dev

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

package hostidentity_test

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// TestFencingAdmin_Answers: an answer to an administrative grant from a host
// in fencing mode verifies with its outcomes and the precondition reason;
// one that carries activation fields, or comes from a host in identity
// mode, does not.
func TestFencingAdmin_Answers(t *testing.T) {
	f := fencingFixture(t)
	digest := bytes.Repeat([]byte{7}, 32)
	ad := func(outcome providerv1.AuthorityOutcome, reason string) *providerv1.AuthorityAnswer {
		return &providerv1.AuthorityAnswer{Context: f.ctx(), GrantKind: int32(providerv1.GrantKind_GRANT_KIND_ADMIN),
			GrantDigest: digest, Outcome: outcome, OutcomeReason: reason}
	}
	e := f.exp(hostidentity.BodyTypeAuthorityAnswer)
	e.FencingMode, e.GrantKind, e.GrantDigest = true, providerv1.GrantKind_GRANT_KIND_ADMIN, digest
	for _, a := range []*providerv1.AuthorityAnswer{
		ad(providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_APPLIED, ""),
		ad(providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_ALREADY_APPLIED, ""),
		ad(providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_QUARANTINED, ""),
		ad(providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED, "PRECONDITION_FAILED"),
		ad(providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED, "REQUEST_CONSUMED"),
	} {
		_, err := hostidentity.VerifyAnswer(f.signFencing(t, a), e)
		require.NoError(t, err, a.GetOutcome().String()+" "+a.GetOutcomeReason())
	}
	bad := ad(providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_APPLIED, "")
	bad.Hw = &providerv1.FencingEpoch{Counter: 9, Holder: bytes.Repeat([]byte{1}, 16)}
	raw, err := proto.MarshalOptions{Deterministic: true}.Marshal(bad)
	require.NoError(t, err)
	_, err = hostidentity.VerifyAnswer(signRaw(t, f.pki.HostKey, f.cert, hostidentity.BodyTypeAuthorityAnswer, raw), e)
	require.ErrorIs(t, err, hostidentity.ErrAnswer, "activation fields in an administrative answer")

	g := newAnswerFixture(t)
	ei := g.exp(hostidentity.BodyTypeAuthorityAnswer)
	ei.GrantKind, ei.GrantDigest = providerv1.GrantKind_GRANT_KIND_ADMIN, digest
	a := &providerv1.AuthorityAnswer{Context: g.ctx(), GrantKind: int32(providerv1.GrantKind_GRANT_KIND_ADMIN), GrantDigest: digest,
		Outcome: providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_APPLIED}
	raw, err = proto.MarshalOptions{Deterministic: true}.Marshal(a)
	require.NoError(t, err)
	_, err = hostidentity.VerifyAnswer(signRaw(t, g.pki.HostKey, g.cert, hostidentity.BodyTypeAuthorityAnswer, raw), ei)
	require.ErrorIs(t, err, hostidentity.ErrAnswer, "an identity-mode host never answers an administrative grant")
}

// TestFencingAdmin_OperationAnswers: an answer to an operation action
// verifies naming a 16-byte op_id with its state and an operation reason;
// an op_id without a state (or the reverse), a short op_id, or an operation
// reason in an answer to another grant kind does not.
func TestFencingAdmin_OperationAnswers(t *testing.T) {
	f := fencingFixture(t)
	digest := bytes.Repeat([]byte{7}, 32)
	op := bytes.Repeat([]byte{0xAB}, 16)
	e := f.exp(hostidentity.BodyTypeAuthorityAnswer)
	e.FencingMode, e.GrantKind, e.GrantDigest = true, providerv1.GrantKind_GRANT_KIND_ADMIN, digest
	ad := func(outcome providerv1.AuthorityOutcome, opID []byte, st providerv1.OperationRecordState, reason string) *providerv1.AuthorityAnswer {
		return &providerv1.AuthorityAnswer{Context: f.ctx(), GrantKind: int32(providerv1.GrantKind_GRANT_KIND_ADMIN),
			GrantDigest: digest, Outcome: outcome, OpId: opID, OpState: st, OutcomeReason: reason}
	}
	verify := func(a *providerv1.AuthorityAnswer) error {
		raw, err := proto.MarshalOptions{Deterministic: true}.Marshal(a)
		require.NoError(t, err)
		_, err = hostidentity.VerifyAnswer(signRaw(t, f.pki.HostKey, f.cert, hostidentity.BodyTypeAuthorityAnswer, raw), e)
		return err
	}
	unknown := providerv1.OperationRecordState_OPERATION_RECORD_STATE_OUTCOME_UNKNOWN
	for _, a := range []*providerv1.AuthorityAnswer{
		ad(providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_APPLIED, op, providerv1.OperationRecordState_OPERATION_RECORD_STATE_COMPLETED, ""),
		ad(providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_APPLIED, op, providerv1.OperationRecordState_OPERATION_RECORD_STATE_FAILED_DIRTY, ""),
		ad(providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_NOT_APPLICABLE, op, unknown, hostidentity.AuthorityReasonEvidenceAbsent),
		ad(providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_NOT_APPLICABLE, op, unknown, hostidentity.AuthorityReasonStepNotStarted),
		ad(providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED, nil, 0, hostidentity.AuthorityReasonOpNotFound),
		ad(providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_NOT_APPLICABLE, op, providerv1.OperationRecordState_OPERATION_RECORD_STATE_EXECUTING,
			hostidentity.AuthorityReasonOperationRunnable),
	} {
		require.NoError(t, verify(a), a.GetOutcome().String()+" "+a.GetOutcomeReason())
	}
	for name, a := range map[string]*providerv1.AuthorityAnswer{
		"an op_id without a state": ad(providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_APPLIED, op, 0, ""),
		"a state without an op_id": ad(providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_APPLIED, nil, unknown, ""),
		"a short op_id":            ad(providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_APPLIED, op[:15], unknown, ""),
		"an unknown reason":        ad(providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_NOT_APPLICABLE, op, unknown, "evidence_maybe"),
	} {
		require.ErrorIs(t, verify(a), hostidentity.ErrAnswer, name)
	}
	// An operation reason answers an administrative grant only.
	e.GrantKind = providerv1.GrantKind_GRANT_KIND_ACTIVATE
	a := ad(providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED, nil, 0, hostidentity.AuthorityReasonEvidenceAbsent)
	a.GrantKind = int32(providerv1.GrantKind_GRANT_KIND_ACTIVATE)
	require.ErrorIs(t, verify(a), hostidentity.ErrAnswer, "an operation reason in an activation answer")
}
