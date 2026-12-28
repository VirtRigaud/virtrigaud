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

package server

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/agent/answer"
	"github.com/projectbeskar/virtrigaud/internal/agent/attest"
	"github.com/projectbeskar/virtrigaud/internal/agent/clockfloor"
	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// Host-scoped fencing at the agent's server (development builds only): a host
// whose certificate carries a fencing-mode enrolment record verifies grants
// at grant version 3 only, serves HostAuthority Activate, carries its
// fencing state in the host and challenge answers of a request that asks for
// it, and applies the fencing rules of the operation store
// (opstore.Store.Activate) to every grant.

// fencingMode reports whether this host is in fencing mode and serves the
// host authority service.
func (s *Server) fencingMode() bool {
	return s.opts.Authority != nil && answer.FencingMode(s.opts.Credentials.Load().Identity.Record)
}

// grantVersion is the one grant version this host verifies.
func (s *Server) grantVersion() uint32 {
	return answer.GrantVersionFor(s.opts.Credentials.Load().Identity.Record)
}

// authorityGrant is the fencing part of the verified version 3 authority
// grant g (verified as got), with the ceremony record it names, if any.
func authorityGrant(got *grantverify.VerifiedAuthority, g *providerv1.OperationGrant) (opstore.AuthorityGrant, error) {
	raw, err := proto.MarshalOptions{Deterministic: true}.Marshal(g)
	if err != nil {
		return opstore.AuthorityGrant{}, err
	}
	b := got.Body
	return opstore.AuthorityGrant{EnrolmentID: bytes.Clone(b.GetEnrolmentId()), Epoch: epochOf(b.GetEpoch()),
		Generation: b.GetAuthorityGeneration(), EALSeq: b.GetEalSeq(), Grant: raw, Ceremony: got.Ceremony}, nil
}

// epochOf is the store form of a grant's epoch.
func epochOf(e *providerv1.Epoch) opstore.Epoch {
	return opstore.Epoch{Counter: e.GetCounter(), Holder: bytes.Clone(e.GetHolder())}
}

// fencingEpochOf is the grant's epoch for the store when this host is in
// fencing mode, nil otherwise.
func (s *Server) fencingEpochOf(b *providerv1.GrantBody) *opstore.Epoch {
	if !s.fencingMode() {
		return nil
	}
	e := epochOf(b.GetEpoch())
	return &e
}

// fencingOutcome classifies an error of a fencing rule of the operation store
// as a REFUSED authority outcome and its reason; ok is false for any other
// error.
func fencingOutcome(err error) (providerv1.AuthorityOutcome, string, bool) {
	refused := providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED
	if reason := opstore.FencingReason(err); reason != "" {
		return refused, reason, true
	}
	if errors.Is(err, opstore.ErrGenerationBelowMinimum) {
		return refused, answer.ReasonGrantInvalid, true
	}
	return 0, "", false
}

// clockStamp is the clock stamp of a challenge being issued: the clock
// floor's reading for a host in fencing mode, the zero stamp otherwise.
func (s *Server) clockStamp() attest.Stamp {
	if s.opts.Clock == nil || !s.fencingMode() {
		return attest.Stamp{}
	}
	st := s.opts.Clock.Stamp()
	return attest.Stamp{Raw: st.Raw, Wall: st.Wall, OK: st.OK}
}

// beginCatchUp plans the clock floor's catch-up of a corroboration bound to
// a challenge stamped at, for a grant issued at issuedAt; nil when the host
// has no corroborated floor or it cannot plan (a failed floor): such a
// corroboration corroborates nothing.
func (s *Server) beginCatchUp(at attest.Stamp, issuedAt time.Time) *clockfloor.CatchUpPlan {
	if s.opts.Clock == nil {
		return nil
	}
	plan, err := s.opts.Clock.BeginCatchUp(clockfloor.Stamp{Raw: at.Raw, Wall: at.Wall, OK: at.OK}, issuedAt)
	if err != nil {
		s.opts.Log.Info("the clock floor cannot be caught up", "error", err.Error())
		return nil
	}
	return plan
}

// TimeSync applies a time synchronisation grant (host-scoped fencing,
// development builds, a host in fencing mode; Unimplemented otherwise), in
// this order:
//
//  1. the request rules (strict path at grant version 3, this host, a
//     16-byte answer_nonce);
//  2. the grant verifies at grant version 3 as a time synchronisation grant
//     for this host, Provider, installation and the certificate's
//     enrolment, at the clock floor (else REFUSED grant_invalid);
//  3. a quarantined store is QUARANTINED, unchanged; an agent that is not
//     attested is REFUSED not_attested;
//  4. the grant's challenge nonce names an outstanding TIME challenge (else
//     REFUSED challenge_unknown or challenge_expired); only then is it
//     consumed;
//  5. the clock floor plans the catch-up against the challenge's stamp and
//     the grant's issued_at;
//  6. the store checks the grant against the fencing state under its lock
//     (opstore.Store.TimeSync: the grant's enrolment, the minimum
//     generation, the activated epoch, else REFUSED with the fencing
//     reason) and commits a fresh, agreeing catch-up in the same
//     transaction: APPLIED. A stale or disagreeing corroboration commits
//     nothing, keeps the alarm it raised, and is REFUSED
//     CLOCK_UNCORROBORATED.
//
// The answer carries no fencing state; the host's clock floor and alarms
// are in its next host or challenge answer.
func (a *authorityService) TimeSync(ctx context.Context, req *providerv1.TimeSyncRequest) (*providerv1.AuthorityResponse, error) {
	s := a.s
	if !s.fencingMode() {
		return nil, status.Error(codes.Unimplemented, "this host is not enrolled in fencing mode")
	}
	if err := s.checkAuthorityRequest(req, req.GetTargetHostId(), req.GetAnswerNonce()); err != nil {
		return nil, err
	}
	s.attestMu.Lock()
	defer s.attestMu.Unlock()
	outcome, reason := s.timeSync(ctx, req)
	digest := decodedGrantDigest(req.GetGrant())
	blob := s.signAnswer(ctx, req.GetAnswerNonce(), 0, func(h answer.Host) (proto.Message, error) {
		view, err := s.opts.Agent.HostView(ctx, 0)
		if err != nil {
			return nil, err
		}
		h.View = view
		return answer.AuthorityAnswer(answer.Authority{Host: h, GrantKind: providerv1.GrantKind_GRANT_KIND_TIME_SYNC,
			GrantDigest: digest, Outcome: outcome, Reason: reason})
	})
	s.opts.Log.V(1).Info("time synchronisation", "outcome", outcome.String(), "reason", reason)
	return &providerv1.AuthorityResponse{HostAnswer: blob}, nil
}

// timeSync decides on one time synchronisation grant (TimeSync steps 2 to
// 6).
func (s *Server) timeSync(ctx context.Context, req *providerv1.TimeSyncRequest) (providerv1.AuthorityOutcome, string) {
	refused := providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED
	v, err := s.verifier()
	if err != nil {
		return refused, answer.ReasonGrantInvalid
	}
	clock, _ := s.grantClock()
	got, err := v.VerifyAuthority(providerv1.HostAuthority_TimeSync_FullMethodName, req, clock)
	if err != nil {
		if r, ok := grantverify.AsRefusal(err); ok {
			s.opts.Log.Info("time synchronisation grant refused", "rule", string(r.Rule))
		}
		return refused, answer.ReasonGrantInvalid
	}
	if state, _ := s.opts.Agent.TrustState(); state == providerv1.AgentState_AGENT_STATE_QUARANTINED {
		return providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_QUARANTINED, ""
	}
	if _, ok := s.opts.Authority.Attestation(); !ok {
		return refused, answer.ReasonNotAttested
	}
	b := got.Body
	nonce := b.GetSingleUseNonce()
	purpose, found := s.challenges.Find(nonce)
	switch {
	case found == attest.Unknown:
		return refused, answer.ReasonChallengeUnknown
	case found == attest.Expired:
		return refused, answer.ReasonChallengeExpired
	case purpose != providerv1.ChallengePurpose_CHALLENGE_PURPOSE_TIME && !guard.Off(guard.TimeSyncRefusesAttestChallenge):
		return refused, answer.ReasonChallengeUnknown
	}
	stamp, ok := s.challenges.Take(purpose, nonce)
	if !ok {
		return refused, answer.ReasonChallengeUnknown
	}
	plan := s.beginCatchUp(stamp, b.GetIssuedAt().AsTime())
	if plan == nil {
		return refused, opstore.ReasonClockUncorroborated
	}
	defer plan.Abort()
	r := opstore.TimeSyncRequest{EnrolmentID: bytes.Clone(b.GetEnrolmentId()), Epoch: epochOf(b.GetEpoch()),
		Generation: b.GetAuthorityGeneration()}
	if plan.Corroborated() {
		r.ClockFloor = plan.Merge
		sources, ok := s.timeProofSources(ctx, req.GetTimeProofs(), nonce, s.opts.Now(), plan.Result().Floor)
		if !ok {
			return refused, answer.ReasonGrantInvalid
		}
		r.ProofSources = sources
	}
	res, err := s.opts.Authority.TimeSync(ctx, r)
	if o, reason, ok := fencingOutcome(err); ok {
		return o, reason
	}
	switch {
	case errors.Is(err, journal.ErrLost):
		return providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_QUARANTINED, ""
	case errors.Is(err, opstore.ErrAttestState):
		return refused, answer.ReasonNotAttested
	case errors.Is(err, opstore.ErrEnrolmentNotActive), errors.Is(err, opstore.ErrNotFencing):
		return refused, answer.ReasonEnrolmentNotActive
	case err != nil:
		s.logNoAnswer(err, "the time synchronisation could not be decided")
		return refused, answer.ReasonStoreBusy
	}
	if !plan.Corroborated() {
		// A verified grant at the activated epoch whose corroboration was
		// stale or disagreed: its alarm stays, nothing else changes.
		plan.NoteAlarms()
		s.opts.Log.Info("a time synchronisation did not corroborate the clock floor",
			"corroboration", string(plan.Result().Outcome))
		return refused, opstore.ReasonClockUncorroborated
	}
	if res.ClockFloorWritten || guard.Off(guard.ClockCatchUpCommitted) {
		plan.Commit()
	}
	return providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_APPLIED, ""
}

// administration is what the agent decided on one administrative grant.
type administration struct {
	outcome providerv1.AuthorityOutcome
	reason  string
	res     opstore.AdminResult
	// opID and opState are, for an operation action whose grant verified,
	// the operation it names and its state after the grant.
	opID    []byte
	opState providerv1.OperationRecordState
}

// OperationAdministrator is implemented by an Authority that applies the
// operation actions of approved recovery requests
// (opstore.Store.OperationAdmin; host-scoped fencing, development builds).
type OperationAdministrator interface {
	// OperationAdmin applies a verified operation action.
	OperationAdmin(ctx context.Context, r opstore.OperationAdminRequest) (opstore.OperationAdminResult, error)
}

// PlacementAdministrator is implemented by an Authority that admits the
// placement deletes of approved recovery requests
// (opstore.Store.AdminDelete; host-scoped fencing, development builds).
type PlacementAdministrator interface {
	// AdminDelete admits a verified placement delete.
	AdminDelete(ctx context.Context, r opstore.AdminDeleteRequest) (opstore.AdminDeleteResult, error)
}

// Admin applies an administrative grant (host-scoped fencing, development
// builds, a host in fencing mode; Unimplemented otherwise). A RESET grant
// (action clock_floor_reset) is decided by clockReset; any other, in this
// order:
//
//  1. the request rules (strict path at grant version 3, this host, a
//     16-byte answer_nonce);
//  2. the grant verifies at grant version 3 as an administrative grant for
//     this host, Provider, installation and the certificate's enrolment, at
//     the clock floor, with the host action record a jump approval carries
//     (else REFUSED grant_invalid);
//  3. a quarantined store is QUARANTINED, unchanged;
//  4. the store applies it under its lock (opstore.Store.Admin): another
//     store PRECONDITION_FAILED, a generation below the minimum
//     grant_invalid, JUMP_TOO_LARGE, STALE_EPOCH, REQUEST_CONSUMED or
//     REQUEST_JOURNAL_FULL refused; a quarantine quarantines the store
//     durably and is answered QUARANTINED (the host's state reason is
//     admin_quarantine); a jump approval
//     is durable and answered APPLIED, or ALREADY_APPLIED when the same
//     approval is held already.
//
// The answer carries no fencing state; the host's state after the grant
// (its jump approval, or its quarantine) is in its next host or challenge
// answer.
func (a *authorityService) Admin(ctx context.Context, req *providerv1.AdminRequest) (*providerv1.AuthorityResponse, error) {
	s := a.s
	if !s.fencingMode() {
		return nil, status.Error(codes.Unimplemented, "this host is not enrolled in fencing mode")
	}
	if err := s.checkAuthorityRequest(req, req.GetTargetHostId(), req.GetAnswerNonce()); err != nil {
		return nil, err
	}
	s.attestMu.Lock()
	defer s.attestMu.Unlock()
	d := s.admin(ctx, req)
	digest := decodedGrantDigest(req.GetGrant())
	blob := s.signAnswer(ctx, req.GetAnswerNonce(), 0, func(h answer.Host) (proto.Message, error) {
		view, err := s.opts.Agent.HostView(ctx, 0)
		if err != nil {
			return nil, err
		}
		h.View = view
		return answer.AuthorityAnswer(answer.Authority{Host: h, GrantKind: providerv1.GrantKind_GRANT_KIND_ADMIN, GrantDigest: digest,
			Outcome: d.outcome, Reason: d.reason, OpID: d.opID, OpState: d.opState})
	})
	s.opts.Log.Info("administrative grant", "outcome", d.outcome.String(), "reason", d.reason)
	return &providerv1.AuthorityResponse{HostAnswer: blob}, nil
}

// admin decides on one administrative grant (Admin steps 2 to 4).
func (s *Server) admin(ctx context.Context, req *providerv1.AdminRequest) administration {
	if isClockReset(req.GetGrant()) {
		return s.clockReset(ctx, req)
	}
	refused := func(reason string) administration {
		return administration{outcome: providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED, reason: reason}
	}
	quarantined := administration{outcome: providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_QUARANTINED}
	v, err := s.verifier()
	if err != nil {
		return refused(answer.ReasonGrantInvalid)
	}
	clock, _ := s.grantClock()
	got, err := v.VerifyAuthority(providerv1.HostAuthority_Admin_FullMethodName, req, clock)
	if err != nil || got.Admin == nil {
		if r, ok := grantverify.AsRefusal(err); ok {
			s.opts.Log.Info("administrative grant refused", "rule", string(r.Rule))
		}
		return refused(answer.ReasonGrantInvalid)
	}
	if state, _ := s.opts.Agent.TrustState(); state == providerv1.AgentState_AGENT_STATE_QUARANTINED {
		return quarantined
	}
	b := got.Body
	if got.Admin.Action == grantverify.AdminActionPlacementDelete {
		return s.placementDelete(ctx, got.Admin, b)
	}
	if got.Admin.Operation != nil {
		return s.operationAdmin(ctx, got.Admin, b)
	}
	res, err := s.opts.Authority.Admin(ctx, opstore.AdminRequest{EnrolmentID: bytes.Clone(b.GetEnrolmentId()), Epoch: epochOf(b.GetEpoch()),
		Generation: b.GetAuthorityGeneration(), Action: got.Admin.Action, RequestUID: got.Admin.RequestUID,
		StoreID: bytes.Clone(got.Admin.StoreID)})
	if o, reason, ok := fencingOutcome(err); ok {
		return administration{outcome: o, reason: reason}
	}
	switch {
	case errors.Is(err, journal.ErrLost):
		return quarantined
	case errors.Is(err, opstore.ErrEnrolmentNotActive), errors.Is(err, opstore.ErrNotFencing):
		return refused(answer.ReasonEnrolmentNotActive)
	case err != nil:
		s.logNoAnswer(err, "the administrative grant could not be decided")
		return refused(answer.ReasonStoreBusy)
	case res.Quarantined != "":
		s.opts.Log.Error(nil, "an approved recovery request quarantined the store", "request", got.Admin.RequestUID)
		return administration{outcome: providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_QUARANTINED, res: res}
	case res.Outcome == opstore.AdminAlreadyApplied:
		return administration{outcome: providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_ALREADY_APPLIED, res: res}
	}
	return administration{outcome: providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_APPLIED, res: res}
}

// activation is what the agent decided on one activation grant.
type activation struct {
	outcome providerv1.AuthorityOutcome
	reason  string
	res     opstore.ActivateResult
}

// Activate applies an activation grant (host-scoped fencing, development
// builds, a host in fencing mode; Unimplemented otherwise), in this order:
//
//  1. the request rules (strict path at grant version 3, this host, a
//     16-byte answer_nonce, an after_op_id of 0 or 16 bytes);
//  2. the grant verifies at grant version 3 as an activation grant for this
//     host, Provider, installation and the certificate's enrolment, at the
//     clock floor (else REFUSED grant_invalid);
//  3. a quarantined store is QUARANTINED, unchanged;
//  4. the store applies it under its lock (opstore.Store.Activate): another
//     session REFUSED stale_attestation, none REFUSED not_attested; a
//     generation below the minimum REFUSED grant_invalid; JUMP_TOO_LARGE,
//     EAL_BEHIND, STALE_EPOCH or, for a ceremony record, REQUEST_CONSUMED or
//     REQUEST_JOURNAL_FULL refused; otherwise the new fencing state is
//     durable and the answer is APPLIED (the epoch was raised) or
//     ALREADY_APPLIED.
//
// A ceremony record beside the grant (authority_record) is verified with it
// in step 2 and judged against the fencing state in step 4.
//
// The answer carries the fencing state after the grant (hw, hw_grant,
// min_generation, eal_position, eal_grant), the inherited operations of the
// page after after_op_id, and after_op_id echoed.
func (a *authorityService) Activate(ctx context.Context, req *providerv1.ActivateRequest) (*providerv1.AuthorityResponse, error) {
	s := a.s
	if !s.fencingMode() {
		return nil, status.Error(codes.Unimplemented, "this host is not enrolled in fencing mode")
	}
	if err := s.checkAuthorityRequest(req, req.GetTargetHostId(), req.GetAnswerNonce()); err != nil {
		return nil, err
	}
	s.attestMu.Lock()
	defer s.attestMu.Unlock()
	d := s.activate(ctx, req)
	digest := decodedGrantDigest(req.GetGrant())
	blob := s.signAnswer(ctx, req.GetAnswerNonce(), 0, func(h answer.Host) (proto.Message, error) {
		view, err := s.opts.Agent.HostView(ctx, 0)
		if err != nil {
			return nil, err
		}
		h.View = view
		au := answer.Authority{Host: h, GrantKind: providerv1.GrantKind_GRANT_KIND_ACTIVATE, GrantDigest: digest,
			Outcome: d.outcome, Reason: d.reason, AfterOpID: bytes.Clone(req.GetAfterOpId()), Fencing: view.Fencing}
		if d.res.Outcome != 0 {
			st := d.res.State
			au.Fencing, au.Inherited, au.Truncated = &st, d.res.Inherited, d.res.Truncated
		}
		return answer.AuthorityAnswer(au)
	})
	s.opts.Log.Info("activation", "outcome", d.outcome.String(), "reason", d.reason)
	return &providerv1.AuthorityResponse{HostAnswer: blob}, nil
}

// activate decides on one activation grant (Activate steps 2 to 4).
func (s *Server) activate(ctx context.Context, req *providerv1.ActivateRequest) activation {
	refused := func(reason string) activation {
		return activation{outcome: providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED, reason: reason}
	}
	v, err := s.verifier()
	if err != nil {
		return refused(answer.ReasonGrantInvalid)
	}
	clock, _ := s.grantClock()
	got, err := v.VerifyAuthority(providerv1.HostAuthority_Activate_FullMethodName, req, clock)
	if err != nil {
		if r, ok := grantverify.AsRefusal(err); ok {
			s.opts.Log.Info("activation grant refused", "rule", string(r.Rule))
		}
		return refused(answer.ReasonGrantInvalid)
	}
	if state, _ := s.opts.Agent.TrustState(); state == providerv1.AgentState_AGENT_STATE_QUARANTINED {
		return activation{outcome: providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_QUARANTINED}
	}
	g, err := authorityGrant(got, req.GetGrant())
	if err != nil {
		return refused(answer.ReasonGrantInvalid)
	}
	res, err := s.opts.Authority.Activate(ctx, opstore.ActivateRequest{Session: bytes.Clone(got.Body.GetAttestationId()), Grant: g,
		AfterOpID: bytes.Clone(req.GetAfterOpId())})
	if o, reason, ok := fencingOutcome(err); ok {
		return activation{outcome: o, reason: reason}
	}
	switch {
	case opstore.IsActivationApplied(err):
		// Applied and durable; only the inherited list could not be read:
		// the answer carries none, and the manager asks again.
		s.logNoAnswer(err, "the inherited operations could not be listed")
		res.Inherited, res.Truncated = nil, true
	case errors.Is(err, journal.ErrLost):
		return activation{outcome: providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_QUARANTINED}
	case errors.Is(err, opstore.ErrStaleAttestation):
		return refused(answer.ReasonStaleAttestation)
	case errors.Is(err, opstore.ErrAttestState):
		return refused(answer.ReasonNotAttested)
	case errors.Is(err, opstore.ErrEnrolmentNotActive), errors.Is(err, opstore.ErrNotFencing):
		return refused(answer.ReasonEnrolmentNotActive)
	case err != nil:
		s.logNoAnswer(err, "the activation could not be decided")
		return refused(answer.ReasonStoreBusy)
	}
	out := activation{outcome: providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_ALREADY_APPLIED, res: res}
	if res.Outcome == opstore.ActivateApplied {
		out.outcome = providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_APPLIED
	}
	return out
}

// operationAdmin applies a verified operation action (operation_reinspect,
// operation_release) of grant body b (Admin step 4 for an operation action):
//
//   - another store PRECONDITION_FAILED, a generation below the minimum
//     grant_invalid, STALE_EPOCH, REQUEST_CONSUMED or REQUEST_JOURNAL_FULL
//     refused, as for every administrative grant;
//   - no record of the operation under the grant's enrolment REFUSED
//     op_not_found; other identity fields, or a VM record that does not
//     hold the operation, REFUSED op_known; an operation with a runner, or a
//     store that cannot commit yet, REFUSED store_busy;
//   - applied: APPLIED (or ALREADY_APPLIED for a request journalled
//     already) with the operation's new state;
//   - not applicable: NOT_APPLICABLE with the operation's state and, for a
//     reinspection that did not prove every step, the missing evidence; for a
//     release of a gone VirtualMachine's operation that may still run under
//     the activated epoch, operation_runnable.
//
// Only a release that carries the host action record of a gone
// VirtualMachine (g.VMGone, verified with the grant) may end an accepted or
// executing operation, and only at the activated epoch
// (EPOCH_NOT_ACTIVATED above it).
func (s *Server) operationAdmin(ctx context.Context, g *grantverify.AdminGrant, b *providerv1.GrantBody) administration {
	o := g.Operation
	opID := bytes.Clone(o.OpID)
	refused := func(reason string) administration {
		return administration{outcome: providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED, reason: reason}
	}
	adm, ok := s.opts.Authority.(OperationAdministrator)
	if !ok {
		s.opts.Log.Info("operation action refused: this agent's authority does not serve operation actions",
			"request", g.RequestUID, "action", g.Action, "reason", answer.ReasonStoreBusy)
		return refused(answer.ReasonStoreBusy)
	}
	res, err := adm.OperationAdmin(ctx, opstore.OperationAdminRequest{Admin: opstore.AdminRequest{EnrolmentID: bytes.Clone(b.GetEnrolmentId()),
		Epoch: epochOf(b.GetEpoch()), Generation: b.GetAuthorityGeneration(), Action: g.Action, RequestUID: g.RequestUID,
		StoreID: bytes.Clone(g.StoreID)}, OpID: opID, BindingID: bytes.Clone(o.BindingID), VMUID: o.VMUID, Kind: o.Kind, Attempt: o.Attempt,
		VMGone: g.VMGone})
	if o, reason, ok := fencingOutcome(err); ok {
		return administration{outcome: o, reason: reason}
	}
	switch {
	case errors.Is(err, journal.ErrLost):
		return administration{outcome: providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_QUARANTINED}
	case errors.Is(err, opstore.ErrEnrolmentNotActive), errors.Is(err, opstore.ErrNotFencing):
		return refused(answer.ReasonEnrolmentNotActive)
	case errors.Is(err, opstore.ErrUnknownOperation):
		return refused(opstore.ReasonOpNotFound)
	case errors.Is(err, opstore.ErrOperationIdentity):
		return refused(answer.ReasonOpKnown)
	case err != nil:
		s.logNoAnswer(err, "the operation action could not be decided")
		return refused(answer.ReasonStoreBusy)
	}
	for _, p := range res.Steps {
		s.opts.Log.Info("operation action step", "request", g.RequestUID, "step", p.Name, "proof", p.Proof)
	}
	out := administration{outcome: providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_APPLIED, opID: opID, opState: answer.OpRecordState(res.State)}
	switch res.Outcome {
	case opstore.OperationAdminAlreadyApplied:
		out.outcome = providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_ALREADY_APPLIED
	case opstore.OperationAdminNotApplicable:
		out.outcome, out.reason = providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_NOT_APPLICABLE, res.Reason
	}
	return out
}

// placementDelete admits a verified placement delete of grant body b (Admin
// step 4 for a placement delete), whose host action record verified with
// the grant (g.PlacementDelete, g.RecordDigest), and starts the admitted
// Delete's runner:
//
//   - another store PRECONDITION_FAILED, a generation below the minimum
//     grant_invalid, STALE_EPOCH, EPOCH_NOT_ACTIVATED, JUMP_TOO_LARGE,
//     CLOCK_PROBATION, REQUEST_CONSUMED or REQUEST_JOURNAL_FULL refused, as
//     for every administrative grant; another session stale_attestation;
//   - the store's admission refusals (UNATTESTED, VM_BUSY,
//     VM_BINDING_STALE, VM_NOT_OWNED, PROVIDER_MISMATCH, OP_ID_CONFLICT,
//     STORE_FULL, LEDGER_BEHIND) REFUSED with that reason; a state
//     filesystem that admits no new operation REFUSED STORE_FULL too (the
//     reasons are a closed set the manager checks); a store that could
//     not decide (or hold the VM) REFUSED store_busy;
//   - a VMM found while the request does not allow a running VM:
//     NOT_APPLICABLE vm_running, naming the op_id with NO_RECORD;
//   - admitted: APPLIED with the operation's state (ACCEPTED); a delivery
//     of the request already admitted: ALREADY_APPLIED with its current
//     state (its runner restarted while it is runnable).
func (s *Server) placementDelete(ctx context.Context, g *grantverify.AdminGrant, b *providerv1.GrantBody) administration {
	refused := func(reason string) administration {
		return administration{outcome: providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED, reason: reason}
	}
	o, pd := g.Operation, g.PlacementDelete
	if o == nil || pd == nil || len(g.RecordDigest) != grantverify.DigestLen || len(g.Session) != grantverify.AttestationIDLen {
		// The verifier sets every one of them for a placement delete.
		return refused(answer.ReasonGrantInvalid)
	}
	adm, ok := s.opts.Authority.(PlacementAdministrator)
	if !ok || s.opts.Operations == nil {
		s.opts.Log.Info("placement delete refused: this agent's authority does not serve placement deletes",
			"request", g.RequestUID, "reason", answer.ReasonStoreBusy)
		return refused(answer.ReasonStoreBusy)
	}
	opID := bytes.Clone(o.OpID)
	res, err := adm.AdminDelete(ctx, opstore.AdminDeleteRequest{Admin: opstore.AdminRequest{EnrolmentID: bytes.Clone(b.GetEnrolmentId()),
		Epoch: epochOf(b.GetEpoch()), Generation: b.GetAuthorityGeneration(), Action: g.Action, RequestUID: g.RequestUID,
		StoreID: bytes.Clone(g.StoreID)}, ProviderUID: b.GetProviderUid(), Session: bytes.Clone(g.Session), OpID: opID,
		VMUID: o.VMUID, BindingID: bytes.Clone(o.BindingID), RecordDigest: bytes.Clone(g.RecordDigest), AllowRunning: pd.AllowRunning})
	if out, reason, ok := fencingOutcome(err); ok {
		return administration{outcome: out, reason: reason}
	}
	switch {
	case errors.Is(err, journal.ErrLost):
		return administration{outcome: providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_QUARANTINED}
	case errors.Is(err, opstore.ErrEnrolmentNotActive), errors.Is(err, opstore.ErrNotFencing):
		return refused(answer.ReasonEnrolmentNotActive)
	case err != nil:
		s.logNoAnswer(err, "the placement delete could not be decided")
		return refused(answer.ReasonStoreBusy)
	}
	ref := opstore.OpRef{EnrolmentID: bytes.Clone(b.GetEnrolmentId()), OpID: opID}
	switch res.Outcome {
	case opstore.AdminDeleteAccepted:
		s.opts.Log.Info("placement delete admitted", "request", g.RequestUID, "op_id", hex.EncodeToString(opID))
		s.opts.Operations.Start(ref, nil)
		return administration{outcome: providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_APPLIED, opID: opID,
			opState: answer.OpRecordState(res.Op.State)}
	case opstore.AdminDeleteKnown:
		if (res.Op.State == opstore.StateAccepted || res.Op.State == opstore.StateExecuting) && !res.Op.Tombstoned {
			// A run that ended early is resumed; a live run makes this a
			// no-op.
			s.opts.Operations.Start(ref, nil)
		}
		return administration{outcome: providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_ALREADY_APPLIED, opID: opID,
			opState: answer.OpRecordState(res.Op.State)}
	case opstore.AdminDeleteNotApplicable:
		return administration{outcome: providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_NOT_APPLICABLE, reason: res.Reason, opID: opID,
			opState: providerv1.OperationRecordState_OPERATION_RECORD_STATE_NO_RECORD}
	}
	if res.Refusal == opstore.RefusalStateDiskLow || res.Refusal == opstore.RefusalStateDiskUnmeasured {
		s.opts.Log.Info("placement delete refused for the state filesystem; the answer says "+answer.ReasonStoreFull,
			"request", g.RequestUID, "reason", res.Refusal.String())
	}
	return placementRefusal(res.Refusal)
}

// placementRefusal is the answer to a placement delete the store refused
// with r.
func placementRefusal(r opstore.Refusal) administration {
	out := administration{outcome: providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED}
	switch r {
	case opstore.RefusalQuarantined:
		return administration{outcome: providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_QUARANTINED}
	case opstore.RefusalStaleAttestation:
		out.reason = answer.ReasonStaleAttestation
	case opstore.RefusalStoreFull, opstore.RefusalStateDiskLow, opstore.RefusalStateDiskUnmeasured:
		out.reason = answer.ReasonStoreFull
	case opstore.RefusalLedgerBehind:
		out.reason = answer.ReasonLedgerBehind
	case opstore.RefusalUnattested, opstore.RefusalVMBusy, opstore.RefusalVMBindingStale, opstore.RefusalVMNotOwned,
		opstore.RefusalProviderMismatch, opstore.RefusalOpIDConflict:
		out.reason = r.Reason()
	default:
		out.reason = answer.ReasonStoreBusy
	}
	return out
}
