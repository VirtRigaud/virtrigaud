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
	"context"
	"encoding/hex"
	"errors"
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/fencing"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// PlacementDeleteHost implements fencing.PlacementDeleteHost: the host side
// of a placement_delete's execution. Its evidence is PlacementDeleteProver's.
// It asks the host about the request's op_id (a signed operation answer,
// verified by the host attestation driver as every operation answer is) and
// delivers the administrative grant only to a host the manager holds in
// fencing mode, whose last verified host answer advertises an agent API
// version that admits placement deletes, that completed its activation of
// the manager term's epoch under the record's enrolment, and whose host
// ledger adopted an attestation session: the grant names that epoch and that
// session. The agent API version alone is never trusted: an agent that
// answers the administrative call Unimplemented is reported as such (a
// release build), and the executor fails the request.
type PlacementDeleteHost struct {
	PlacementDeleteProver
}

var _ fencing.PlacementDeleteHost = (*PlacementDeleteHost)(nil)

// reach reads the request's Provider (uncached, by uid) and its client's
// signed reads.
func (p *PlacementDeleteHost) reach(ctx context.Context, ref fencing.ProviderRef) (*infravirtrigaudiov1beta1.Provider,
	contracts.HostAnswerReader, error) {
	if p.Answers == nil || p.Answers.Trust == nil || p.Reader == nil || p.Providers == nil {
		return nil, nil, errors.New("the host side of placement delete is not configured")
	}
	prov := &infravirtrigaudiov1beta1.Provider{}
	if err := p.Reader.Get(ctx, client.ObjectKey{Namespace: ref.Namespace, Name: ref.Name}, prov); err != nil {
		return nil, nil, fmt.Errorf("read Provider %s/%s: %w", ref.Namespace, ref.Name, err)
	}
	if string(prov.UID) != ref.UID {
		return nil, nil, fmt.Errorf("Provider %s/%s is not the one the request names", ref.Namespace, ref.Name)
	}
	inst, err := p.Providers.GetProvider(ctx, prov)
	if err != nil {
		return nil, nil, fmt.Errorf("reach Provider %s/%s: %w", ref.Namespace, ref.Name, err)
	}
	reader, ok := inst.(contracts.HostAnswerReader)
	if !ok {
		return nil, nil, errors.New("the Provider's client cannot ask for signed host answers")
	}
	return prov, reader, nil
}

// OperationAnswer implements fencing.PlacementDeleteHost.
func (p *PlacementDeleteHost) OperationAnswer(ctx context.Context, q fencing.PlacementOperationQuery) (fencing.PlacementOperationAnswer,
	error) {
	if q.HostID == "" || len(q.OpID) != grantverify.IDLen || len(q.EnrolmentID) != grantverify.IDLen {
		return fencing.PlacementOperationAnswer{}, errors.New("the query names no host, op_id or enrolment")
	}
	return p.operationAnswer(ctx, q.Provider, q.HostID, q.OpID, q.EnrolmentID)
}

// HeldOperationAnswer implements fencing.HeldOperationProver: the host's
// signed answer about an operation of its active enrolment (the one the
// manager holds for it now), verified as every operation answer is.
func (p *PlacementDeleteHost) HeldOperationAnswer(ctx context.Context, q fencing.HeldOperationQuery) (fencing.PlacementOperationAnswer,
	error) {
	if q.HostID == "" || len(q.OpID) != grantverify.IDLen {
		return fencing.PlacementOperationAnswer{}, errors.New("the query names no host or op_id")
	}
	return p.operationAnswer(ctx, q.Provider, q.HostID, q.OpID, nil)
}

var _ fencing.HeldOperationProver = (*PlacementDeleteHost)(nil)

// providerOfRef is the Provider ref names, as the state of the host answers is
// keyed (no read).
func providerOfRef(ref fencing.ProviderRef) *infravirtrigaudiov1beta1.Provider {
	return &infravirtrigaudiov1beta1.Provider{ObjectMeta: metav1.ObjectMeta{Namespace: ref.Namespace, Name: ref.Name, UID: types.UID(ref.UID)}}
}

// OperationInherited implements fencing.StoppedOperationProver.
func (p *PlacementDeleteHost) OperationInherited(ref fencing.ProviderRef, host string, enrolment, op []byte) (bool, string) {
	if p.Answers == nil {
		return false, "this manager holds no answers of the host"
	}
	return p.Answers.inheritedAt(providerOfRef(ref), host, enrolment, hex.EncodeToString(op))
}

// AgentAPIVersion implements fencing.StoppedOperationProver.
func (p *PlacementDeleteHost) AgentAPIVersion(ref fencing.ProviderRef, host string) uint32 {
	if p.Answers == nil {
		return 0
	}
	p.Answers.mu.Lock()
	defer p.Answers.mu.Unlock()
	if s := p.Answers.hosts[hostAnswerKey(providerOfRef(ref), host)]; s != nil {
		return s.hostAPIVersion
	}
	return 0
}

// operationAnswer asks hostID about the operation opID of enrolment (nil:
// the host's active enrolment, as its trust names it) and verifies the
// signed answer.
func (p *PlacementDeleteHost) operationAnswer(ctx context.Context, ref fencing.ProviderRef, hostID string, opID, enrolment []byte) (
	fencing.PlacementOperationAnswer, error) {
	prov, reader, err := p.reach(ctx, ref)
	if err != nil {
		return fencing.PlacementOperationAnswer{}, err
	}
	h := p.Answers
	hr, err := h.begin(ctx, prov, hostID)
	if err != nil {
		return fencing.PlacementOperationAnswer{}, err
	}
	if enrolment == nil {
		enrolment = hr.trust.Enrolment.EnrolmentID
	}
	if len(enrolment) != grantverify.IDLen {
		return fencing.PlacementOperationAnswer{}, errors.New("the host has no active enrolment")
	}
	hr.ledgerVersion = h.ledgerAsk(prov, hostID)
	_, read, rerr := reader.OperationAnswer(ctx, contracts.OperationAnswerQuery{OpID: bytes.Clone(opID),
		OpEnrolmentID: bytes.Clone(enrolment), HostID: hostID, ContinuitySeq: hr.snapshot.ContinuitySeq(),
		LedgerVersion: hr.ledgerVersion})
	if read.Answer == nil {
		return fencing.PlacementOperationAnswer{}, fmt.Errorf("no signed answer from the host: %s", errString(rerr))
	}
	definite := func(v hostidentity.VerifiedAnswer) bool {
		return v.Ready() && v.Operation != nil && definiteOpState(v.Operation.GetState())
	}
	v, verdict := h.finish(ctx, prov, hostID, hr, hostidentity.BodyTypeOperationAnswer, read, definite)
	if verdict != answerVerified || v.Operation == nil {
		return fencing.PlacementOperationAnswer{}, errors.New("the host's answer did not verify")
	}
	if hr.ledgerVersion != 0 && !h.inLedgerSession(prov, hostID, v) {
		return fencing.PlacementOperationAnswer{}, errors.New("the host's answer is not from the host ledger's adopted session")
	}
	o := v.Operation
	return fencing.PlacementOperationAnswer{Verified: v.Ready(), HostID: hostID, EnrolmentID: bytes.Clone(v.Context.GetEnrolmentId()),
		OpID: bytes.Clone(o.GetOpId()), OpEnrolmentID: bytes.Clone(o.GetOpEnrolmentId()), State: o.GetState(),
		Kind: providerv1.OperationKind(o.GetKind()), VMUID: o.GetVmUid(), BindingID: bytes.Clone(o.GetBindingId()),
		IntentDigest: bytes.Clone(o.GetIntentDigest()), OutcomeReason: o.GetOutcomeReason(), Attempt: o.GetAttempt(),
		StoreID: bytes.Clone(v.Position.StoreID[:]), AnswerDigest: bytes.Clone(v.BlobSHA256[:]), VerifiedAt: v.VerifiedAt}, nil
}

// placementDeleteReady says why the host cannot be sent the placement delete
// o now ("" when it can), with the session the grant names: the manager
// holds the host's enrolment (the record's) in fencing mode, the host's last
// verified answer advertises an agent API version that admits placement
// deletes, the host completed its activation of the term's epoch (o's)
// under that enrolment, and its host ledger adopted an attestation session.
func (h *HostAnswers) placementDeleteReady(provider *infravirtrigaudiov1beta1.Provider, o fencing.PlacementDeleteOrder,
	t HostTrust) (string, []byte) {
	if !t.FencingMode && !mutationOff(guardPlacementDeliverFencingMode) {
		return "the manager does not hold the host's enrolment in fencing mode", nil
	}
	if !bytes.Equal(t.Enrolment.EnrolmentID, o.EnrolmentID) {
		return "the host's active enrolment is not the one the record names", nil
	}
	h.mu.Lock()
	var api uint32
	if s := h.hosts[hostAnswerKey(provider, o.HostID)]; s != nil {
		api = s.hostAPIVersion
	}
	h.mu.Unlock()
	if api < hostidentity.PlacementDeleteAgentAPIVersion && !mutationOff(guardPlacementDeliverAPIVersion) {
		return fmt.Sprintf("the host's agent does not support placement_delete (agent API version %d, %d needed); upgrade the agent",
			api, hostidentity.PlacementDeleteAgentAPIVersion), nil
	}
	if !h.readyAtTerm(provider, o.HostID, o.EnrolmentID) && !mutationOff(guardPlacementDeliverActivated) {
		return "the host has not completed its activation of the manager term's epoch", nil
	}
	if e, ok := h.fencingEpochFor(provider); !ok || e.Counter != o.Epoch.Counter || !bytes.Equal(e.Holder, o.Epoch.Holder) {
		return "the order's epoch is not the manager term's epoch for the Provider", nil
	}
	st := h.ledgerOf(provider, o.HostID)
	if (!st.ready || st.session == ([16]byte{})) && !mutationOff(guardPlacementDeliverSession) {
		return "the host's ledger has adopted no attestation session", nil
	}
	return "", bytes.Clone(st.session[:])
}

// DeliverPlacementDelete implements fencing.PlacementDeleteHost.
func (p *PlacementDeleteHost) DeliverPlacementDelete(ctx context.Context, o fencing.PlacementDeleteOrder) (fencing.PlacementDeleteDelivery,
	error) {
	prov, reader, err := p.reach(ctx, o.Provider)
	if err != nil {
		return fencing.PlacementDeleteDelivery{}, fmt.Errorf("%w: %v", fencing.ErrPlacementDeleteNotReady, err)
	}
	h := p.Answers
	t, err := h.Trust.HostTrust(ctx, prov, o.HostID)
	if err != nil {
		return fencing.PlacementDeleteDelivery{}, fmt.Errorf("%w: %v", fencing.ErrPlacementDeleteNotReady, err)
	}
	why, session := h.placementDeleteReady(prov, o, t)
	if why != "" {
		return fencing.PlacementDeleteDelivery{}, fmt.Errorf("%w: %s", fencing.ErrPlacementDeleteNotReady, why)
	}
	adm, ok := reader.(contracts.HostAdministrator)
	if !ok {
		return fencing.PlacementDeleteDelivery{}, fmt.Errorf("%w: the Provider client cannot deliver administrative grants",
			fencing.ErrPlacementDeleteNotReady)
	}
	if !mutationOff(guardPlacementResentAdopts) {
		// The host adopts its own unfinished Delete on this delivery, whether
		// or not the answer arrives: it no longer counts as stopped.
		h.inheritedResent(prov, o.HostID, hex.EncodeToString(o.OpID))
		defer h.inheritedResent(prov, o.HostID, hex.EncodeToString(o.OpID))
	}
	ar, err := adm.Admin(ctx, contracts.AdminOrder{HostID: o.HostID, ProviderUID: string(prov.UID), TargetNamespace: prov.Namespace,
		EnrolmentID: bytes.Clone(o.EnrolmentID), Epoch: contracts.OperationEpoch{Counter: o.Epoch.Counter, Holder: bytes.Clone(o.Epoch.Holder)},
		EALSeq: o.EALSeq, Action: grantverify.AdminActionPlacementDelete, RequestUID: o.RequestUID, SpecDigest: bytes.Clone(o.SpecDigest),
		StoreID: bytes.Clone(o.StoreID), AuthorityRecord: bytes.Clone(o.Record), AttestationID: session,
		Operation: &contracts.AdminOperation{OpID: bytes.Clone(o.OpID), BindingID: bytes.Clone(o.BindingID), VMUID: o.VMUID,
			Kind: providerv1.OperationKind_OPERATION_KIND_DELETE, Attempt: 1}})
	if ar.Answer == nil {
		if contracts.IsNotSupported(err) {
			// An agent that advertises the version but answers
			// Unimplemented (a release build): final.
			return fencing.PlacementDeleteDelivery{}, fmt.Errorf("%w: %v", fencing.ErrPlacementDeleteUnsupported, err)
		}
		return fencing.PlacementDeleteDelivery{}, fmt.Errorf("no signed answer to the placement delete: %s", errString(err))
	}
	exp := t.expectation(prov, o.HostID, hostidentity.BodyTypeAuthorityAnswer, ar.Nonce, h.now())
	exp.GrantKind, exp.GrantDigest = providerv1.GrantKind_GRANT_KIND_ADMIN, ar.GrantDigest
	va, err := hostidentity.VerifyAnswer(blobOf(ar.Answer), exp)
	if err != nil {
		return fencing.PlacementDeleteDelivery{}, fmt.Errorf("the answer to the placement delete did not verify: %w", err)
	}
	a := va.Authority
	return fencing.PlacementDeleteDelivery{Outcome: a.GetOutcome(), Reason: a.GetOutcomeReason(), OpID: bytes.Clone(a.GetOpId()),
		OpState: a.GetOpState()}, nil
}
