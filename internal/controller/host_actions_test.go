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
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/fencing"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	"github.com/projectbeskar/virtrigaud/internal/operation"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// fakeHostActions records what the attestation driver hands the host action
// executor.
type fakeHostActions struct {
	pending  bool
	observed []fencing.HostActionView
	take     *fencing.HostActionAttempt
	reported []string
	// applied and final are the last report's.
	applied, final bool
}

func (f *fakeHostActions) Pending(string, string) bool { return f.pending }

func (f *fakeHostActions) Observe(_ context.Context, _, _ string, v fencing.HostActionView) {
	f.observed = append(f.observed, v)
}

func (f *fakeHostActions) Take(context.Context, string, string, fencing.HostActionView) (fencing.HostActionAttempt, bool) {
	if f.take == nil {
		return fencing.HostActionAttempt{}, false
	}
	return *f.take, true
}

func (f *fakeHostActions) Delivered(_, _ string, _ fencing.HostActionAttempt, applied, final bool, reason string) {
	f.reported = append(f.reported, reason)
	f.applied, f.final = applied, final
}

// hostActionProvider is the Provider of the host action tests.
func hostActionProvider() *infravirtrigaudiov1beta1.Provider {
	return &infravirtrigaudiov1beta1.Provider{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "ch", UID: types.UID("p-uid")}}
}

// A verified answer of a host in fencing mode is handed to the executor
// with its enrolment and store; a host in identity mode never is (guard
// host-action-fencing-only). The activated epoch is the one the host
// activated under the answer's enrolment, never one of an earlier
// enrolment (guard host-action-activated-scoped). A grant the executor asks
// for that the Provider client cannot deliver is reported, not dropped.
func TestFencingManager_HostActionsHandAnswers(t *testing.T) {
	ctx := context.Background()
	p := hostActionProvider()
	enrolment := []byte("enrolment-0001ab")
	v := hostidentity.VerifiedAnswer{Context: &providerv1.AnswerContext{EnrolmentId: enrolment},
		Position: hostidentity.ChainPosition{StoreID: [16]byte{1, 2, 3}}}
	fake := &fakeHostActions{pending: true}
	h := &HostAnswers{HostActions: fake}

	h.driveHostAction(ctx, p, nil, "h1", HostTrust{FencingMode: false}, v)
	assert.Empty(t, fake.observed, "identity mode")

	old := operation.Epoch{Counter: 7, Holder: []byte("holder-0000000aa")}
	h.updateFencing(p, "h1", func(st *hostFencingState) { st.enrolment, st.activated = []byte("enrolment-0000zz"), old })
	h.driveHostAction(ctx, p, nil, "h1", HostTrust{FencingMode: true}, v)
	require.Len(t, fake.observed, 1)
	assert.Equal(t, enrolment, fake.observed[0].EnrolmentID)
	assert.Equal(t, []byte{1, 2, 3, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}, fake.observed[0].StoreID)
	assert.Zero(t, fake.observed[0].Activated.Counter, "an epoch of an earlier enrolment")

	h.updateFencing(p, "h1", func(st *hostFencingState) { st.enrolment = enrolment })
	fake.take = &fencing.HostActionAttempt{Action: fencing.HostActionQuarantine}
	h.driveHostAction(ctx, p, nil, "h1", HostTrust{FencingMode: true}, v)
	require.Len(t, fake.observed, 2)
	assert.Equal(t, old.Counter, fake.observed[1].Activated.Counter)
	require.Len(t, fake.reported, 1)
	assert.Contains(t, fake.reported[0], "cannot deliver administrative grants")

	fake.pending = false
	h.driveHostAction(ctx, p, nil, "h1", HostTrust{FencingMode: true}, v)
	assert.Len(t, fake.observed, 2, "nothing waits on the host")
}

// An administrative answer counts as the effect only for its own action
// (guard host-action-judge-action); a jump approval the host refuses as
// used counts once the host activated at or above its target (guard
// host-action-jump-used); a refusal the host repeats is final, any other is
// retried.
func TestFencingManager_HostActionsJudgeAdminAnswer(t *testing.T) {
	used := operation.Epoch{Counter: 50}
	ans := func(out providerv1.AuthorityOutcome, reason string) *providerv1.AuthorityAnswer {
		return &providerv1.AuthorityAnswer{Outcome: out, OutcomeReason: reason}
	}
	q, j := fencing.HostActionQuarantine, fencing.HostActionJumpApproval
	for name, tc := range map[string]struct {
		action         string
		a              *providerv1.AuthorityAnswer
		activated      operation.Epoch
		applied, final bool
	}{
		"quarantined":              {action: q, a: ans(providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_QUARANTINED, ""), applied: true},
		"quarantine applied":       {action: q, a: ans(providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_APPLIED, "")},
		"jump applied":             {action: j, a: ans(providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_APPLIED, ""), applied: true},
		"jump already":             {action: j, a: ans(providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_ALREADY_APPLIED, ""), applied: true},
		"jump on a quarantined":    {action: j, a: ans(providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_QUARANTINED, ""), final: true},
		"another store":            {action: q, a: ans(providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED, "PRECONDITION_FAILED"), final: true},
		"request used":             {action: j, a: ans(providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED, "REQUEST_CONSUMED"), final: true},
		"jump used":                {action: j, a: ans(providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED, "REQUEST_CONSUMED"), activated: used, applied: true},
		"jump consumed, below":     {action: j, a: ans(providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED, "REQUEST_CONSUMED"), activated: operation.Epoch{Counter: 49}, final: true},
		"quarantine executed":      {action: q, a: ans(providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED, "REQUEST_CONSUMED"), applied: true},
		"journal full":             {action: j, a: ans(providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED, "REQUEST_JOURNAL_FULL"), final: true},
		"stale epoch, retried":     {action: j, a: ans(providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED, "STALE_EPOCH")},
		"not applicable, retried":  {action: q, a: ans(providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_NOT_APPLICABLE, "")},
		"unspecified, not applied": {action: j, a: ans(providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_UNSPECIFIED, "")},
	} {
		applied, final, reason := judgeAdminAnswer(tc.action, tc.a, tc.activated, used.Counter)
		assert.Equal(t, tc.applied, applied, name)
		assert.Equal(t, tc.final, final, name)
		assert.NotEmpty(t, reason, name)
	}
}

// unsupportedAdmin is a Provider client whose host's agent answers an
// administrative grant Unimplemented (an agent built before them).
type unsupportedAdmin struct {
	contracts.HostAnswerReader
}

func (unsupportedAdmin) Admin(context.Context, contracts.AdminOrder) (contracts.AuthorityRead, error) {
	return contracts.AuthorityRead{}, contracts.NewNotSupportedError("unknown method Admin")
}

// An agent that does not serve administrative grants is reported with the
// upgrade reason, and retried, not failed (guard
// host-action-agent-unsupported).
func TestFencingManager_HostActionsAgentUnsupported(t *testing.T) {
	applied, final, reason := (&HostAnswers{}).deliverAdmin(context.Background(), hostActionProvider(), unsupportedAdmin{}, "h1",
		HostTrust{FencingMode: true}, fencing.HostActionAttempt{Action: fencing.HostActionQuarantine})
	assert.False(t, applied)
	assert.False(t, final, "an upgraded agent completes the action")
	assert.Equal(t, HostActionAgentUnsupported, reason)
}

// changedSignerAdmin is a Provider client that sent nothing: the order's
// record was signed by an earlier authority signer (or a later one, ahead).
type changedSignerAdmin struct {
	contracts.HostAnswerReader
	err error
}

func (c changedSignerAdmin) Admin(context.Context, contracts.AdminOrder) (contracts.AuthorityRead, error) {
	return contracts.AuthorityRead{}, fmt.Errorf("admin: %w", c.err)
}

// A release whose record an earlier signer wrote ends at once, saying that a
// new request is needed: the host would refuse the record for ever. A record
// ahead of the grants' generation is delivered later.
func TestFencingManager_HostActionsRecordSigner(t *testing.T) {
	for err, final := range map[error]bool{contracts.ErrRecordSignerChanged: true, contracts.ErrRecordSignerAhead: false} {
		applied, gotFinal, reason := (&HostAnswers{}).deliverAdmin(context.Background(), hostActionProvider(), changedSignerAdmin{err: err},
			"h1", HostTrust{FencingMode: true}, fencing.HostActionAttempt{Action: fencing.HostActionOperationRelease, Record: []byte("r")})
		assert.False(t, applied)
		assert.Equal(t, final, gotFinal, reason)
		assert.Equal(t, final, reason == fencing.ReasonRecordSignerChanged, reason)
	}
}

// recordingAdmin keeps the order it is given and answers nothing.
type recordingAdmin struct {
	contracts.HostAnswerReader
	order contracts.AdminOrder
}

func (r *recordingAdmin) Admin(_ context.Context, o contracts.AdminOrder) (contracts.AuthorityRead, error) {
	r.order = o
	return contracts.AuthorityRead{}, errors.New("no answer")
}

// The order names everything the attempt does: the host's record and the
// operation included.
func TestFencingManager_HostActionsOrder(t *testing.T) {
	a := fencing.HostActionAttempt{Action: fencing.HostActionOperationRelease, RequestUID: "req", SpecDigest: []byte{1}, TargetNamespace: "ns",
		EnrolmentID: []byte{2}, StoreID: []byte{3}, Epoch: operation.Epoch{Counter: 4, Holder: []byte{5}}, EALSeq: 6, Record: []byte("record"),
		Operation: &fencing.HostActionOperation{OpID: []byte{7}, BindingID: []byte{8}, VMUID: "vm", Attempt: 9}}
	c := &recordingAdmin{}
	applied, final, _ := (&HostAnswers{}).deliverAdmin(context.Background(), hostActionProvider(), c, "h1", HostTrust{FencingMode: true}, a)
	assert.False(t, applied)
	assert.False(t, final)
	assert.Equal(t, contracts.AdminOrder{HostID: "h1", ProviderUID: "p-uid", TargetNamespace: "ns", EnrolmentID: []byte{2},
		Epoch: contracts.OperationEpoch{Counter: 4, Holder: []byte{5}}, EALSeq: 6, Action: fencing.HostActionOperationRelease, RequestUID: "req",
		SpecDigest: []byte{1}, StoreID: []byte{3}, AuthorityRecord: []byte("record"),
		Operation: &contracts.AdminOperation{OpID: []byte{7}, BindingID: []byte{8}, VMUID: "vm", Attempt: 9}}, c.order)
}

// panicAdmin panics while a grant is delivered.
type panicAdmin struct{ contracts.HostAnswerReader }

func (panicAdmin) Admin(context.Context, contracts.AdminOrder) (contracts.AuthorityRead, error) {
	panic("admin")
}

// A panic while a grant is delivered goes on to the caller, and the delivery
// is reported as not completed, so that it holds up nothing at the host.
func TestFencingManager_HostActionsPanic(t *testing.T) {
	d := &fakeHostActions{pending: true, take: &fencing.HostActionAttempt{Action: fencing.HostActionQuarantine, RequestUID: "req", Attempt: 1}}
	h := &HostAnswers{HostActions: d}
	v := hostidentity.VerifiedAnswer{Context: &providerv1.AnswerContext{EnrolmentId: []byte{2}}}
	assert.PanicsWithValue(t, "admin", func() {
		h.driveHostAction(context.Background(), hostActionProvider(), panicAdmin{}, "h1", HostTrust{FencingMode: true}, v)
	})
	require.Len(t, d.reported, 1)
	assert.False(t, d.applied)
	assert.False(t, d.final)
}
