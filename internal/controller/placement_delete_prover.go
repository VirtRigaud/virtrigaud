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
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
)

// PlacementDeleteProver implements fencing.PlacementProver: the host side of
// a placement_delete recovery request's evidence. Its answer about the
// placement is the claim release one (ClaimPlacementProver); its residue
// answer is a signed host answer asking for the residue report, verified by
// the host attestation driver exactly as the Host's own heartbeat read is
// (signature, the host and its current enrolment, the nonce, the store's
// continuity, and, for a host the host ledger drives, the ledger's adopted
// session). It only reports what was verified; the evaluator decides.
type PlacementDeleteProver struct {
	ClaimPlacementProver
}

var _ fencing.PlacementProver = (*PlacementDeleteProver)(nil)

// ResidueAnswer implements fencing.PlacementProver.
func (p *PlacementDeleteProver) ResidueAnswer(ctx context.Context, q fencing.PlacementResidueQuery) (fencing.PlacementResidueAnswer, error) {
	if p.Answers == nil || p.Answers.Trust == nil || p.Reader == nil || p.Providers == nil {
		return fencing.PlacementResidueAnswer{}, errors.New("the host side of placement delete is not configured")
	}
	if q.HostID == "" {
		return fencing.PlacementResidueAnswer{}, errors.New("the query names no host")
	}
	prov := &infravirtrigaudiov1beta1.Provider{}
	if err := p.Reader.Get(ctx, client.ObjectKey{Namespace: q.Provider.Namespace, Name: q.Provider.Name}, prov); err != nil {
		return fencing.PlacementResidueAnswer{}, fmt.Errorf("read Provider %s/%s: %w", q.Provider.Namespace, q.Provider.Name, err)
	}
	if string(prov.UID) != q.Provider.UID {
		return fencing.PlacementResidueAnswer{}, fmt.Errorf("Provider %s/%s is not the one the request names", q.Provider.Namespace,
			q.Provider.Name)
	}
	inst, err := p.Providers.GetProvider(ctx, prov)
	if err != nil {
		return fencing.PlacementResidueAnswer{}, fmt.Errorf("reach Provider %s/%s: %w", q.Provider.Namespace, q.Provider.Name, err)
	}
	reader, ok := inst.(contracts.HostAnswerReader)
	if !ok {
		return fencing.PlacementResidueAnswer{}, errors.New("the Provider's client cannot ask for signed host answers")
	}
	ledger := p.Answers.ledgerAsk(prov, q.HostID)
	_, v, verdict, err := p.Answers.RefreshHostAnswer(ctx, prov, reader, q.HostID)
	if err != nil {
		return fencing.PlacementResidueAnswer{}, fmt.Errorf("no signed host answer: %w", err)
	}
	if verdict != answerVerified || v.Host == nil {
		return fencing.PlacementResidueAnswer{}, errors.New("the host's answer did not verify")
	}
	if ledger != 0 && !p.Answers.inLedgerSession(prov, q.HostID, v) {
		return fencing.PlacementResidueAnswer{}, errors.New("the host's answer is not from the host ledger's adopted session")
	}
	return fencing.PlacementResidueAnswer{Verified: v.Ready(), HostID: q.HostID, EnrolmentID: bytes.Clone(v.Context.GetEnrolmentId()),
		Report: v.Host.GetResidue(), AnswerDigest: bytes.Clone(v.BlobSHA256[:]), StoreID: bytes.Clone(v.Position.StoreID[:]),
		VerifiedAt: v.VerifiedAt}, nil
}
