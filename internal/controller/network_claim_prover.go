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
	"errors"
	"fmt"

	"sigs.k8s.io/controller-runtime/pkg/client"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/fencing"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// ClaimPlacementProver implements fencing.ClaimProver: the host side of a
// claim_release recovery request. It asks the claims' host, now, for a
// signed answer about the gone VM's placement of the claims' binding (a
// Describe naming the VM uid and the binding, with a fresh nonce, as a
// plain Delete's release does: authenticatedHostDeleted) and verifies it
// with the host attestation driver (signature, the host and its current
// enrolment, the nonce, the store's continuity, and, for a host the host
// ledger drives, the ledger's adopted session) before anything it says is
// reported. The executor decides; this only reports what was verified.
type ClaimPlacementProver struct {
	// Answers is the host attestation driver. Required.
	Answers *HostAnswers
	// Reader reads Provider objects (uncached). Required.
	Reader client.Reader
	// Providers resolves a Provider's client. Required.
	Providers ProviderResolver
}

var _ fencing.ClaimProver = (*ClaimPlacementProver)(nil)

// PlacementAnswer implements fencing.ClaimProver.
func (p *ClaimPlacementProver) PlacementAnswer(ctx context.Context, q fencing.ClaimPlacementQuery) (fencing.ClaimPlacementAnswer, error) {
	if p.Answers == nil || p.Answers.Trust == nil || p.Reader == nil || p.Providers == nil {
		return fencing.ClaimPlacementAnswer{}, errors.New("the host side of claim release is not configured")
	}
	if q.HostID == "" || q.VMUID == "" || len(q.BindingID) != hostidentity.IDLen {
		return fencing.ClaimPlacementAnswer{}, errors.New("the query names no host, VM uid or binding")
	}
	prov := &infravirtrigaudiov1beta1.Provider{}
	if err := p.Reader.Get(ctx, client.ObjectKey{Namespace: q.Provider.Namespace, Name: q.Provider.Name}, prov); err != nil {
		return fencing.ClaimPlacementAnswer{}, fmt.Errorf("read Provider %s/%s: %w", q.Provider.Namespace, q.Provider.Name, err)
	}
	if string(prov.UID) != q.Provider.UID {
		return fencing.ClaimPlacementAnswer{}, fmt.Errorf("Provider %s/%s is not the one the request names", q.Provider.Namespace, q.Provider.Name)
	}
	inst, err := p.Providers.GetProvider(ctx, prov)
	if err != nil {
		return fencing.ClaimPlacementAnswer{}, fmt.Errorf("reach Provider %s/%s: %w", q.Provider.Namespace, q.Provider.Name, err)
	}
	reader, ok := inst.(contracts.HostAnswerReader)
	if !ok {
		return fencing.ClaimPlacementAnswer{}, errors.New("the Provider's client cannot ask for signed host answers")
	}
	hr, err := p.Answers.begin(ctx, prov, q.HostID)
	if err != nil {
		return fencing.ClaimPlacementAnswer{}, err
	}
	hr.ledgerVersion = p.Answers.ledgerAsk(prov, q.HostID)
	ref := contracts.VMRef{HostID: q.HostID, Owner: contracts.ObjectIdentity{UID: q.VMUID, Namespace: q.VMNamespace, Name: q.VMName}}
	_, read, rerr := reader.VMAnswer(ctx, contracts.VMAnswerQuery{VM: ref, BindingID: bytes.Clone(q.BindingID),
		ContinuitySeq: hr.snapshot.ContinuitySeq(), LedgerVersion: hr.ledgerVersion})
	if read.Answer == nil {
		return fencing.ClaimPlacementAnswer{}, fmt.Errorf("no signed answer from the host: %s", errString(rerr))
	}
	deleted := func(v hostidentity.VerifiedAnswer) bool {
		return placementDeletedFor(v, q.VMUID, q.BindingID)
	}
	v, verdict := p.Answers.finish(ctx, prov, q.HostID, hr, hostidentity.BodyTypeVMAnswer, read, deleted)
	if verdict != answerVerified || v.VM == nil {
		return fencing.ClaimPlacementAnswer{}, errors.New("the host's answer did not verify")
	}
	if hr.ledgerVersion != 0 && !p.Answers.inLedgerSession(prov, q.HostID, v) {
		return fencing.ClaimPlacementAnswer{}, errors.New("the host's answer is not from the host ledger's adopted session")
	}
	out := claimPlacementAnswerOf(q.HostID, v)
	if deleted(v) {
		auditSignedDecision(ctx, read, v, "network address claims' placement deleted (claim_release proof)")
	}
	return out, nil
}

// placementDeletedFor reports whether v, a verified VM answer, is from a
// READY agent and signs the placement of vmUID and binding DELETED.
func placementDeletedFor(v hostidentity.VerifiedAnswer, vmUID string, binding []byte) bool {
	return v.VM != nil && v.Ready() && v.VM.GetPresence() == providerv1.VMPresence_VM_PRESENCE_DELETED && v.VM.GetVmUid() == vmUID &&
		bytes.Equal(v.VM.GetBindingId(), binding)
}

// claimPlacementAnswerOf reports the verified VM answer v of host: Verified
// only from a READY agent.
func claimPlacementAnswerOf(host string, v hostidentity.VerifiedAnswer) fencing.ClaimPlacementAnswer {
	return fencing.ClaimPlacementAnswer{Verified: v.VM != nil && v.Ready(), HostID: host,
		EnrolmentID: bytes.Clone(v.Context.GetEnrolmentId()), VMUID: v.VM.GetVmUid(), BindingID: bytes.Clone(v.VM.GetBindingId()),
		Presence: v.VM.GetPresence(), AnswerDigest: bytes.Clone(v.BlobSHA256[:]), StoreID: bytes.Clone(v.Position.StoreID[:]),
		DeleteOpID: bytes.Clone(v.VM.GetDeleteOpId()), VerifiedAt: v.VerifiedAt}
}
