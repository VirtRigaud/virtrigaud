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

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"slices"
	"time"

	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// Host actions, as a host action record names them (the request's action).
const (
	// HostActionQuarantine quarantines the host's operation store.
	HostActionQuarantine = "quarantine"
	// HostActionFence forces a new acquisition of the Provider's epoch and
	// re-activates the host at it.
	HostActionFence = "fence"
	// HostActionJumpApproval lets the host activate once at a counter
	// beyond its activation jump bound.
	HostActionJumpApproval = "jump_approval"
	// HostActionReenrol opens the host's re-enrolment.
	HostActionReenrol = "reenrol"
)

// HostActionRecord is the content of a host_action record: one host's part
// of an approved recovery request, written before the manager acts on the
// host. The record's HostID and EnrolmentID name the host and the enrolment
// it held when the record was written. A request also has Provider-level
// records (no HostID, no EnrolmentID): a fence's counter floor, written
// before its forced acquisition, and the finished record that ends the
// request. Checkpoints carry the per-host records and the fence floor of a
// request until its finished record, and the finished request after it.
type HostActionRecord struct {
	// Action is the request's action (a HostAction constant).
	Action string
	// RequestUID and SpecDigest (hex) name the approved request.
	RequestUID string
	SpecDigest string
	// StoreID (hex, 16 bytes) is the host's operation store the action
	// requires: set for a quarantine, a jump approval and an operation
	// action only.
	StoreID string
	// TargetCounter is the one epoch counter a jump approval lets the host
	// activate at beyond its jump bound (jump approvals only).
	TargetCounter uint64
	// Counter is a fence's counter floor (fences only): its forced
	// acquisition, and every epoch its hosts must activate, is at or above
	// it.
	Counter uint64
	// Finished marks the Provider-level record that ends the request;
	// Completed is its outcome (the action took effect on every host).
	Finished  bool
	Completed bool
	// RekeyRequest is a re-enrolment's exact re-key request annotation
	// value (an RFC 3339 time), set on its per-host records only.
	RekeyRequest string
	// Operation is, for an operation action's per-host record, the VM
	// operation attempt the request acts on, as the manager read it before
	// writing the record; nil otherwise. After the record, the operation is
	// named from it, never from the VM's status.
	Operation *HostActionOperation
	// ClaimRelease is, for a claim release's per-host record, the claims it
	// releases and the verified proof it releases them on; nil otherwise.
	ClaimRelease *ClaimReleaseRecord
	// PlacementDelete is, for a placement delete's per-host record, the
	// placement the host deletes, the op_id the manager minted for it and
	// the evidence it acted on; nil otherwise.
	PlacementDelete *PlacementDeleteRecord
}

// maxHostActionNameLen bounds the host name a host action record names (a
// Kubernetes object name).
const maxHostActionNameLen = 253

// hostActionNeedsStore reports whether action requires the host's store.
func hostActionNeedsStore(action string) bool {
	return action == HostActionQuarantine || action == HostActionJumpApproval || operationHostAction(action) ||
		action == HostActionPlacementDelete
}

// checkHostAction refuses a host action record that does not name its
// request and exactly the fields its kind uses: a per-host record names its
// host enrolment and the fields of its action; a Provider-level record is a
// fence's counter floor or a finished record, and nothing else.
func checkHostAction(rec LogRecord) error {
	h := rec.HostAction
	if h == nil {
		return fmt.Errorf("%w: a host action record has no content", errRecordInvalid)
	}
	switch h.Action {
	case HostActionQuarantine, HostActionFence, HostActionJumpApproval, HostActionReenrol, HostActionOperationReinspect,
		HostActionOperationRelease, HostActionClaimRelease, HostActionPlacementDelete:
	default:
		return fmt.Errorf("%w: a host action record names the unknown action %q", errRecordInvalid, h.Action)
	}
	if h.RequestUID == "" || len(h.RequestUID) > maxRequestUIDLen {
		return fmt.Errorf("%w: a host action record names no request", errRecordInvalid)
	}
	if _, err := decodeDigest("request spec digest", h.SpecDigest); err != nil {
		return err
	}
	store, err := decodeHexID("store id", h.StoreID)
	if err != nil {
		return err
	}
	if rec.HostID == "" && rec.EnrolmentID == "" {
		switch {
		case h.Operation != nil:
			return fmt.Errorf("%w: a Provider-level host action record names an operation", errRecordInvalid)
		case h.PlacementDelete != nil && (!h.Finished || !h.Completed || h.Action != HostActionPlacementDelete ||
			h.PlacementDelete.checkProof() != nil):
			return fmt.Errorf("%w: a Provider-level host action record names a placement delete that is not the proof of a "+
				"completed placement delete's finished record", errRecordInvalid)
		case h.Finished && h.Completed && h.Action == HostActionPlacementDelete && h.PlacementDelete == nil &&
			!mutationOff(guardPlacementExecFinishedProof):
			return fmt.Errorf("%w: a completed placement delete's finished record names no DELETED proof", errRecordInvalid)
		case h.ClaimRelease != nil && (!h.Finished || !h.Completed || h.Action != HostActionClaimRelease ||
			len(h.ClaimRelease.EnrolmentID) != recordIDLen || h.ClaimRelease.check() != nil):
			return fmt.Errorf("%w: a Provider-level host action record names a claim release that is not the proof of a completed "+
				"claim release's finished record", errRecordInvalid)
		case h.Finished && (len(store) != 0 || h.TargetCounter != 0 || h.Counter != 0 || h.RekeyRequest != ""):
			return fmt.Errorf("%w: a finished record names a host action's fields", errRecordInvalid)
		case !h.Finished && (h.Action != HostActionFence || h.Counter == 0 || len(store) != 0 || h.TargetCounter != 0 ||
			h.RekeyRequest != "" || h.Completed):
			return fmt.Errorf("%w: a Provider-level host action record that is neither a fence floor nor a finished record",
				errRecordInvalid)
		}
		return nil
	}
	if rec.HostID == "" || len(rec.HostID) > maxHostActionNameLen {
		return fmt.Errorf("%w: a host action record names no host", errRecordInvalid)
	}
	if id, err := decodeHexID("enrolment id", rec.EnrolmentID); err != nil || len(id) != recordIDLen {
		return fmt.Errorf("%w: a host action record names no host enrolment", errRecordInvalid)
	}
	switch {
	case h.Finished || h.Completed:
		return fmt.Errorf("%w: a per-host record marked finished", errRecordInvalid)
	case hostActionNeedsStore(h.Action) != (len(store) != 0):
		return fmt.Errorf("%w: a %s record's store id is not exactly the one its action needs", errRecordInvalid, h.Action)
	case (h.Action == HostActionJumpApproval) != (h.TargetCounter != 0):
		return fmt.Errorf("%w: a target counter in a record that is not a jump approval, or a jump approval without one",
			errRecordInvalid)
	case (h.Action == HostActionFence) != (h.Counter != 0):
		return fmt.Errorf("%w: a fence counter in a record that is not a fence, or a fence without one", errRecordInvalid)
	case operationHostAction(h.Action) != (h.Operation != nil):
		return fmt.Errorf("%w: an operation in a record that is not an operation action, or an operation action without one",
			errRecordInvalid)
	case h.Operation != nil && !h.Operation.valid():
		return fmt.Errorf("%w: an operation action's record names a malformed operation", errRecordInvalid)
	case (h.Action == HostActionClaimRelease) != (h.ClaimRelease != nil):
		return fmt.Errorf("%w: a claim release in a record that is not a claim release, or a claim release without one",
			errRecordInvalid)
	case h.ClaimRelease != nil && len(h.ClaimRelease.EnrolmentID) != 0:
		return fmt.Errorf("%w: a per-host claim release names its enrolment as the record's own", errRecordInvalid)
	case h.ClaimRelease != nil && h.ClaimRelease.check() != nil:
		return fmt.Errorf("%w: a claim release record: %v", errRecordInvalid, h.ClaimRelease.check())
	case (h.Action == HostActionPlacementDelete) != (h.PlacementDelete != nil):
		return fmt.Errorf("%w: a placement delete in a record that is not a placement delete, or a placement delete without one",
			errRecordInvalid)
	case h.PlacementDelete != nil && h.PlacementDelete.check() != nil:
		return fmt.Errorf("%w: a placement delete record: %v", errRecordInvalid, h.PlacementDelete.check())
	case h.PlacementDelete != nil && h.PlacementDelete.hasProof():
		return fmt.Errorf("%w: a per-host placement delete record names a DELETED proof", errRecordInvalid)
	case h.PlacementDelete != nil && rec.EnrolmentID != hex.EncodeToString(h.PlacementDelete.PlacementEnrolmentID):
		return fmt.Errorf("%w: a placement delete record names another enrolment than the one that signed its evidence",
			errRecordInvalid)
	case (h.Action == HostActionReenrol) != (h.RekeyRequest != ""):
		return fmt.Errorf("%w: a re-key request value in a record that is not a re-enrolment, or a re-enrolment without one",
			errRecordInvalid)
	}
	if h.RekeyRequest != "" {
		if _, err := time.Parse(time.RFC3339, h.RekeyRequest); err != nil || len(h.RekeyRequest) > maxRekeyRequestLen {
			return fmt.Errorf("%w: a re-enrolment's re-key request value is not an RFC 3339 time", errRecordInvalid)
		}
	}
	return nil
}

// maxRekeyRequestLen bounds a re-key request value.
const maxRekeyRequestLen = 64

// hostActionMessage is the wire payload of h.
func hostActionMessage(h HostActionRecord) (*providerv1.HostAction, error) {
	store, err := decodeHexID("store id", h.StoreID)
	if err != nil {
		return nil, err
	}
	m := &providerv1.HostAction{Action: h.Action, StoreId: store, TargetCounter: h.TargetCounter, Counter: h.Counter,
		Finished: h.Finished, Completed: h.Completed, RekeyRequest: h.RekeyRequest}
	if o := h.Operation; o != nil {
		m.Operation = &providerv1.HostActionOperation{OpId: bytes.Clone(o.OpID), BindingId: bytes.Clone(o.BindingID), VmUid: o.VMUID,
			Kind: o.Kind, Attempt: o.Attempt}
	}
	if c := h.ClaimRelease; c != nil {
		m.ClaimRelease = &providerv1.HostActionClaimRelease{VmUid: c.VMUID, BindingId: bytes.Clone(c.BindingID),
			Claims: slices.Clone(c.Claims), Proof: c.Proof, AnswerDigest: bytes.Clone(c.AnswerDigest), EnrolmentId: bytes.Clone(c.EnrolmentID)}
	}
	if d := h.PlacementDelete; d != nil {
		m.PlacementDelete = d.message()
	}
	return m, nil
}

// hostActionRecordOf is the payload p of a record of request (uid, spec
// digest).
func hostActionRecordOf(p *providerv1.HostAction, requestUID string, specDigest []byte) *HostActionRecord {
	h := &HostActionRecord{Action: p.GetAction(), RequestUID: requestUID, SpecDigest: hex.EncodeToString(specDigest),
		TargetCounter: p.GetTargetCounter(), Counter: p.GetCounter(), Finished: p.GetFinished(), Completed: p.GetCompleted(),
		RekeyRequest: p.GetRekeyRequest()}
	if len(p.GetStoreId()) != 0 {
		h.StoreID = hex.EncodeToString(p.GetStoreId())
	}
	if o := p.GetOperation(); o != nil {
		h.Operation = &HostActionOperation{OpID: bytes.Clone(o.GetOpId()), BindingID: bytes.Clone(o.GetBindingId()), VMUID: o.GetVmUid(),
			Kind: o.GetKind(), Attempt: o.GetAttempt()}
	}
	if c := p.GetClaimRelease(); c != nil {
		h.ClaimRelease = &ClaimReleaseRecord{VMUID: c.GetVmUid(), BindingID: bytes.Clone(c.GetBindingId()),
			Claims: slices.Clone(c.GetClaims()), Proof: c.GetProof(), AnswerDigest: bytes.Clone(c.GetAnswerDigest()),
			EnrolmentID: bytes.Clone(c.GetEnrolmentId())}
		if len(h.ClaimRelease.EnrolmentID) == 0 {
			h.ClaimRelease.EnrolmentID = nil
		}
	}
	if d := p.GetPlacementDelete(); d != nil {
		h.PlacementDelete = placementDeleteRecordOf(d)
	}
	return h
}

// setHostAction puts rec's host action into m.
func setHostAction(m *providerv1.EALRecord, rec LogRecord) error {
	if err := checkHostAction(rec); err != nil {
		return err
	}
	h := rec.HostAction
	spec, err := decodeDigest("request spec digest", h.SpecDigest)
	if err != nil {
		return err
	}
	pm, err := hostActionMessage(*h)
	if err != nil {
		return err
	}
	m.RequestUid, m.SpecDigest = h.RequestUID, spec
	m.Payload = &providerv1.EALRecord_HostAction{HostAction: pm}
	return nil
}

// hostActionOf reads the host action a decoded record carries into rec.
func hostActionOf(m *providerv1.EALRecord, rec *LogRecord) error {
	p := m.GetHostAction()
	if p == nil {
		return fmt.Errorf("%w: a host action record has no payload", errRecordInvalid)
	}
	if len(m.GetApprovals()) != 0 {
		return fmt.Errorf("%w: a host action record carries an approval list", errRecordInvalid)
	}
	rec.HostAction = hostActionRecordOf(p, m.GetRequestUid(), m.GetSpecDigest())
	return checkHostAction(*rec)
}

// Equal reports whether h and o name the same host action, field by field
// (the operation by its content).
func (h HostActionRecord) Equal(o HostActionRecord) bool {
	ho, oo := h.Operation, o.Operation
	hc, oc := h.ClaimRelease, o.ClaimRelease
	hp, op := h.PlacementDelete, o.PlacementDelete
	h.Operation, o.Operation = nil, nil
	h.ClaimRelease, o.ClaimRelease = nil, nil
	h.PlacementDelete, o.PlacementDelete = nil, nil
	if h != o || (ho == nil) != (oo == nil) || (hc == nil) != (oc == nil) || (hp == nil) != (op == nil) {
		return false
	}
	if hc != nil && !hc.Equal(*oc) {
		return false
	}
	if hp != nil && !hp.Equal(*op) {
		return false
	}
	return ho == nil || (bytes.Equal(ho.OpID, oo.OpID) && bytes.Equal(ho.BindingID, oo.BindingID) && ho.VMUID == oo.VMUID &&
		ho.Kind == oo.Kind && ho.Attempt == oo.Attempt)
}

// Equal reports whether s and o are the same carried record.
func (s HostActionSummary) Equal(o HostActionSummary) bool {
	return s.Position == o.Position && s.HostID == o.HostID && s.EnrolmentID == o.EnrolmentID && s.HostAction.Equal(o.HostAction)
}

// HostActionSummary is a per-host host action record a checkpoint carries
// forward.
type HostActionSummary struct {
	// Position is where the record sits.
	Position LogPosition
	// HostID and EnrolmentID (hex) are the record's.
	HostID      string
	EnrolmentID string
	// HostAction is the record's content.
	HostAction HostActionRecord
}

// FinishedHostAction is a finished host action request a checkpoint carries
// forward.
type FinishedHostAction struct {
	// RequestUID is the request.
	RequestUID string
	// Completed is the request's outcome.
	Completed bool
}

// record is s as the host action record it summarises.
func (s HostActionSummary) record() LogRecord {
	h := s.HostAction
	return LogRecord{Kind: LogRecordHostAction, Position: s.Position, HostID: s.HostID, EnrolmentID: s.EnrolmentID, HostAction: &h}
}

// checkpointHostActionMessages converts and checks a checkpoint's host
// action summaries (each a valid per-host record, ascending by request and
// host, one per pair) and finished requests (ascending, distinct).
func checkpointHostActionMessages(sums []HostActionSummary, fin []FinishedHostAction) ([]*providerv1.EALHostActionSummary,
	[]*providerv1.EALFinishedHostAction, error) {
	var out []*providerv1.EALHostActionSummary
	for i, s := range sums {
		if s.HostID == "" || checkHostAction(s.record()) != nil || (i > 0 && !summaryBefore(sums[i-1], s)) {
			return nil, nil, fmt.Errorf("%w: the checkpoint's host action records are not valid per-host records in order", errRecordInvalid)
		}
		enrol, err := decodeHexID("enrolment id", s.EnrolmentID)
		if err != nil {
			return nil, nil, err
		}
		spec, err := decodeDigest("request spec digest", s.HostAction.SpecDigest)
		if err != nil {
			return nil, nil, err
		}
		pm, err := hostActionMessage(s.HostAction)
		if err != nil {
			return nil, nil, err
		}
		out = append(out, &providerv1.EALHostActionSummary{Position: &providerv1.EALPosition{Generation: s.Position.Incarnation,
			Seq: s.Position.Seq}, HostId: s.HostID, EnrolmentId: enrol, RequestUid: s.HostAction.RequestUID, SpecDigest: spec,
			HostAction: pm})
	}
	var fout []*providerv1.EALFinishedHostAction
	for i, f := range fin {
		if f.RequestUID == "" || len(f.RequestUID) > maxRequestUIDLen || (i > 0 && fin[i-1].RequestUID >= f.RequestUID) {
			return nil, nil, fmt.Errorf("%w: the checkpoint's finished host actions are not distinct requests in order", errRecordInvalid)
		}
		fout = append(fout, &providerv1.EALFinishedHostAction{RequestUid: f.RequestUID, Completed: f.Completed})
	}
	return out, fout, nil
}

// checkpointHostActionsOf reads and checks a decoded checkpoint's host
// action summaries and finished requests.
func checkpointHostActionsOf(cp *providerv1.EALCheckpoint) ([]HostActionSummary, []FinishedHostAction, error) {
	var sums []HostActionSummary
	for _, m := range cp.GetHostActions() {
		if m.GetPosition() == nil || m.GetHostAction() == nil {
			return nil, nil, fmt.Errorf("%w: a checkpoint host action record without its position or payload", errRecordInvalid)
		}
		s := HostActionSummary{Position: LogPosition{Incarnation: m.GetPosition().GetGeneration(), Seq: m.GetPosition().GetSeq()},
			HostID: m.GetHostId(), HostAction: *hostActionRecordOf(m.GetHostAction(), m.GetRequestUid(), m.GetSpecDigest())}
		if len(m.GetEnrolmentId()) != 0 {
			s.EnrolmentID = hex.EncodeToString(m.GetEnrolmentId())
		}
		if s.HostID == "" || s.Position.Seq == 0 || checkHostAction(s.record()) != nil || (len(sums) > 0 && !summaryBefore(sums[len(sums)-1], s)) {
			return nil, nil, fmt.Errorf("%w: the checkpoint's host action records are not valid per-host records in order", errRecordInvalid)
		}
		sums = append(sums, s)
	}
	var fin []FinishedHostAction
	for _, m := range cp.GetFinishedHostActions() {
		f := FinishedHostAction{RequestUID: m.GetRequestUid(), Completed: m.GetCompleted()}
		if f.RequestUID == "" || len(f.RequestUID) > maxRequestUIDLen || (len(fin) > 0 && fin[len(fin)-1].RequestUID >= f.RequestUID) {
			return nil, nil, fmt.Errorf("%w: the checkpoint's finished host actions are not distinct requests in order", errRecordInvalid)
		}
		fin = append(fin, f)
	}
	return sums, fin, nil
}

// summaryBefore reports whether a sorts strictly before b by (request,
// host).
func summaryBefore(a, b HostActionSummary) bool {
	if a.HostAction.RequestUID != b.HostAction.RequestUID {
		return a.HostAction.RequestUID < b.HostAction.RequestUID
	}
	return a.HostID < b.HostID
}
