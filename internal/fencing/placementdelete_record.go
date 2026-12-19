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
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"

	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// HostActionPlacementDelete deletes one VM placement whose VirtualMachine is
// gone, by the host's own Delete plan, as a host action record names it.
const HostActionPlacementDelete = "placement_delete"

// placementEvidenceDomain separates the placement delete evidence digest
// from every other digest.
const placementEvidenceDomain = "virtrigaud placement delete evidence v1"

// Bounds of a placement delete record's owner (informational; Kubernetes
// name limits, as the host checks them).
const (
	maxPlacementOwnerNamespace = 63
	maxPlacementOwnerName      = 253
)

// PlacementEvidenceDigest is the evidence digest of a placement delete: the
// SHA-256 of the domain string followed by the digest of the signed answer
// about the placement and the digest of the signed residue answer.
func PlacementEvidenceDigest(placementAnswer, residueAnswer []byte) []byte {
	h := sha256.New()
	h.Write([]byte(placementEvidenceDomain))
	h.Write(placementAnswer)
	h.Write(residueAnswer)
	return h.Sum(nil)
}

// PlacementDeleteRecord is the content of a placement delete's per-host
// record: the placement (VM uid and binding) the host deletes, the op_id
// the manager minted for its Delete before anything was sent, whether the
// approved request lets the host stop a VM it finds running, the owner the
// request names (informational), and the host-signed evidence the manager
// acted on (each answer's digest and the enrolment that signed it, and their
// combined evidence digest).
type PlacementDeleteRecord struct {
	// VMUID is the gone VirtualMachine's uid.
	VMUID string
	// BindingID is the placement's 16-byte binding.
	BindingID []byte
	// OpID is the Delete's 16-byte op_id.
	OpID []byte
	// AllowRunning is set for whenRunning: Stop.
	AllowRunning bool
	// OwnerNamespace and OwnerName are the request's VirtualMachine.
	OwnerNamespace, OwnerName string
	// EvidenceDigest is PlacementEvidenceDigest of the two answer digests.
	EvidenceDigest []byte
	// PlacementAnswerDigest and PlacementEnrolmentID are the signed answer
	// about the placement and its signer's enrolment.
	PlacementAnswerDigest []byte
	PlacementEnrolmentID  []byte
	// ResidueAnswerDigest and ResidueEnrolmentID are the signed residue
	// answer and its signer's enrolment.
	ResidueAnswerDigest []byte
	ResidueEnrolmentID  []byte
	// DeletedAnswerDigest and DeletedEnrolmentID are, on the finished
	// record of a completed placement delete only, the host's signed answer
	// that the placement is DELETED by OpID and the enrolment that signed
	// it; unset on the per-host record.
	DeletedAnswerDigest []byte
	DeletedEnrolmentID  []byte
	// ReleasedOpID and ReleasedAnswerDigest are, when the manager counted
	// the placement's busy operation released by an operation_release, that
	// operation's 16-byte op_id and the SHA-256 of the host's signed answer
	// that recorded it so; both unset otherwise.
	ReleasedOpID         []byte
	ReleasedAnswerDigest []byte
	// Approvals are, on a per-host record written under the regulated
	// profile, the request's consumed approver list (the requester first,
	// then each approval with its approver certificate and signature), which
	// a host running the regulated profile verifies before it admits the
	// Delete; empty otherwise.
	Approvals []LogApproval
	// RequestNotAfter is, with Approvals, the request's notAfter in Unix
	// seconds (the approvers' signatures cover it; the host refuses the
	// Delete at or after it); 0 otherwise.
	RequestNotAfter int64
}

// check refuses a malformed placement delete record.
func (d *PlacementDeleteRecord) check() error {
	switch {
	case d.VMUID == "" || len(d.VMUID) > maxOperationVMUID:
		return errors.New("no VM uid")
	case len(d.BindingID) != recordIDLen || len(d.OpID) != recordIDLen:
		return errors.New("no 16-byte binding or op_id")
	case len(d.OwnerNamespace) > maxPlacementOwnerNamespace || len(d.OwnerName) > maxPlacementOwnerName:
		return errors.New("an owner that is too long")
	case len(d.PlacementAnswerDigest) != 32 || len(d.ResidueAnswerDigest) != 32:
		return errors.New("no 32-byte answer digests")
	case len(d.PlacementEnrolmentID) != recordIDLen || len(d.ResidueEnrolmentID) != recordIDLen:
		return errors.New("no 16-byte evidence enrolments")
	case !d.releasedShape() && !mutationOff(guardPlacementRecordReleased):
		return errors.New("a released operation without its 16-byte op_id and 32-byte answer digest")
	case !bytes.Equal(d.EvidenceDigest, PlacementEvidenceDigest(d.PlacementAnswerDigest, d.ResidueAnswerDigest)) &&
		!mutationOff(guardPlacementRecordEvidenceDigest):
		return errors.New("an evidence digest that is not the digest of its answers")
	}
	if (len(d.Approvals) == 0) != (d.RequestNotAfter == 0) {
		return errors.New("an approver list without the request's notAfter, or a notAfter without one")
	}
	return checkApproverList(d.Approvals)
}

// checkApproverList refuses a non-empty approver list that is not the shape
// of a consumed request's: at least MinRecordApprovers entries, each with an
// object uid, a 32-byte approval digest and identity digest (pairwise
// distinct), and approver evidence only on approvals (checkApproverEvidence).
func checkApproverList(as []LogApproval) error {
	if len(as) == 0 {
		return nil
	}
	if len(as) < MinRecordApprovers {
		return fmt.Errorf("an approver list of fewer than %d people", MinRecordApprovers)
	}
	seen := map[string]bool{}
	for i, ap := range as {
		if ap.ApprovalUID == "" || len(ap.ApprovalUID) > maxRequestUIDLen {
			return errors.New("an approval without an object uid")
		}
		if _, err := decodeDigest("approval digest", ap.ApprovalDigest); err != nil {
			return err
		}
		if _, err := decodeDigest("identity digest", ap.IdentityDigest); err != nil {
			return err
		}
		if seen[ap.IdentityDigest] {
			return errors.New("an approver list that names one person twice")
		}
		seen[ap.IdentityDigest] = true
		if err := checkApproverEvidence(ap, i == 0); err != nil {
			return err
		}
	}
	return nil
}

// approvalMessages is the wire form of an approver list whose digests
// checkApproverList accepted.
func approvalMessages(as []LogApproval) []*providerv1.EALApproval {
	var out []*providerv1.EALApproval
	for _, ap := range as {
		ad, _ := hex.DecodeString(ap.ApprovalDigest)
		id, _ := hex.DecodeString(ap.IdentityDigest)
		out = append(out, &providerv1.EALApproval{ApprovalUid: ap.ApprovalUID, ApprovalDigest: ad, IdentityDigest: id,
			ApproverCertificate: nilIfEmpty(ap.ApproverCertificate), ApproverSignature: nilIfEmpty(ap.ApproverSignature)})
	}
	return out
}

// approvalsOf reads an approver list from its wire form.
func approvalsOf(ms []*providerv1.EALApproval) []LogApproval {
	var out []LogApproval
	for _, m := range ms {
		out = append(out, LogApproval{ApprovalUID: m.GetApprovalUid(), ApprovalDigest: hex.EncodeToString(m.GetApprovalDigest()),
			IdentityDigest: hex.EncodeToString(m.GetIdentityDigest()), ApproverCertificate: nilIfEmpty(m.GetApproverCertificate()),
			ApproverSignature: nilIfEmpty(m.GetApproverSignature())})
	}
	return out
}

// cloneApprovals returns a deep copy of as (nil for none).
func cloneApprovals(as []LogApproval) []LogApproval {
	var out []LogApproval
	for _, ap := range as {
		ap.ApproverCertificate, ap.ApproverSignature = nilIfEmpty(ap.ApproverCertificate), nilIfEmpty(ap.ApproverSignature)
		out = append(out, ap)
	}
	return out
}

// equalApprovals reports whether a and b are the same approver list.
func equalApprovals(a, b []LogApproval) bool {
	return slices.EqualFunc(a, b, func(x, y LogApproval) bool {
		return x.ApprovalUID == y.ApprovalUID && x.ApprovalDigest == y.ApprovalDigest && x.IdentityDigest == y.IdentityDigest &&
			bytes.Equal(x.ApproverCertificate, y.ApproverCertificate) && bytes.Equal(x.ApproverSignature, y.ApproverSignature)
	})
}

// releasedShape reports whether d names no released operation, or one with
// its 16-byte op_id and the 32-byte digest of the answer that showed it.
func (d *PlacementDeleteRecord) releasedShape() bool {
	none := len(d.ReleasedOpID) == 0 && len(d.ReleasedAnswerDigest) == 0
	return none || (len(d.ReleasedOpID) == recordIDLen && len(d.ReleasedAnswerDigest) == 32)
}

// hasProof reports whether d names the host's DELETED answer.
func (d *PlacementDeleteRecord) hasProof() bool {
	return len(d.DeletedAnswerDigest) != 0 || len(d.DeletedEnrolmentID) != 0
}

// checkProof refuses a finished record's placement delete that does not
// name a 32-byte DELETED answer digest and its 16-byte signing enrolment.
func (d *PlacementDeleteRecord) checkProof() error {
	if err := d.check(); err != nil {
		return err
	}
	if len(d.DeletedAnswerDigest) != 32 || len(d.DeletedEnrolmentID) != recordIDLen {
		return errors.New("no 32-byte DELETED answer digest and 16-byte enrolment")
	}
	return nil
}

// DeepCopy returns a copy of d (nil for nil).
func (d *PlacementDeleteRecord) DeepCopy() *PlacementDeleteRecord {
	if d == nil {
		return nil
	}
	return &PlacementDeleteRecord{VMUID: d.VMUID, BindingID: bytes.Clone(d.BindingID), OpID: bytes.Clone(d.OpID),
		AllowRunning: d.AllowRunning, OwnerNamespace: d.OwnerNamespace, OwnerName: d.OwnerName,
		EvidenceDigest: bytes.Clone(d.EvidenceDigest), PlacementAnswerDigest: bytes.Clone(d.PlacementAnswerDigest),
		PlacementEnrolmentID: bytes.Clone(d.PlacementEnrolmentID), ResidueAnswerDigest: bytes.Clone(d.ResidueAnswerDigest),
		ResidueEnrolmentID: bytes.Clone(d.ResidueEnrolmentID), DeletedAnswerDigest: bytes.Clone(d.DeletedAnswerDigest),
		DeletedEnrolmentID: bytes.Clone(d.DeletedEnrolmentID), ReleasedOpID: bytes.Clone(d.ReleasedOpID),
		ReleasedAnswerDigest: bytes.Clone(d.ReleasedAnswerDigest), Approvals: cloneApprovals(d.Approvals), RequestNotAfter: d.RequestNotAfter}
}

// Equal reports whether d and o are the same placement delete.
func (d PlacementDeleteRecord) Equal(o PlacementDeleteRecord) bool {
	return d.VMUID == o.VMUID && bytes.Equal(d.BindingID, o.BindingID) && bytes.Equal(d.OpID, o.OpID) &&
		d.AllowRunning == o.AllowRunning && d.OwnerNamespace == o.OwnerNamespace && d.OwnerName == o.OwnerName &&
		bytes.Equal(d.EvidenceDigest, o.EvidenceDigest) && bytes.Equal(d.PlacementAnswerDigest, o.PlacementAnswerDigest) &&
		bytes.Equal(d.PlacementEnrolmentID, o.PlacementEnrolmentID) && bytes.Equal(d.ResidueAnswerDigest, o.ResidueAnswerDigest) &&
		bytes.Equal(d.ResidueEnrolmentID, o.ResidueEnrolmentID) && bytes.Equal(d.DeletedAnswerDigest, o.DeletedAnswerDigest) &&
		bytes.Equal(d.DeletedEnrolmentID, o.DeletedEnrolmentID) && bytes.Equal(d.ReleasedOpID, o.ReleasedOpID) &&
		bytes.Equal(d.ReleasedAnswerDigest, o.ReleasedAnswerDigest) && equalApprovals(d.Approvals, o.Approvals) &&
		d.RequestNotAfter == o.RequestNotAfter
}

// message is the wire payload of d.
func (d *PlacementDeleteRecord) message() *providerv1.HostActionPlacementDelete {
	return &providerv1.HostActionPlacementDelete{VmUid: d.VMUID, BindingId: bytes.Clone(d.BindingID), OpId: bytes.Clone(d.OpID),
		AllowRunning: d.AllowRunning, OwnerNamespace: d.OwnerNamespace, OwnerName: d.OwnerName,
		EvidenceDigest: bytes.Clone(d.EvidenceDigest), PlacementAnswerDigest: bytes.Clone(d.PlacementAnswerDigest),
		PlacementEnrolmentId: bytes.Clone(d.PlacementEnrolmentID), ResidueAnswerDigest: bytes.Clone(d.ResidueAnswerDigest),
		ResidueEnrolmentId: bytes.Clone(d.ResidueEnrolmentID), DeletedAnswerDigest: bytes.Clone(d.DeletedAnswerDigest),
		DeletedEnrolmentId: bytes.Clone(d.DeletedEnrolmentID), ReleasedOpId: nilIfEmpty(d.ReleasedOpID),
		ReleasedAnswerDigest: nilIfEmpty(d.ReleasedAnswerDigest), Approvals: approvalMessages(d.Approvals),
		RequestNotAfter: d.RequestNotAfter}
}

// placementDeleteRecordOf reads the wire payload m.
func placementDeleteRecordOf(m *providerv1.HostActionPlacementDelete) *PlacementDeleteRecord {
	return &PlacementDeleteRecord{VMUID: m.GetVmUid(), BindingID: bytes.Clone(m.GetBindingId()), OpID: bytes.Clone(m.GetOpId()),
		AllowRunning: m.GetAllowRunning(), OwnerNamespace: m.GetOwnerNamespace(), OwnerName: m.GetOwnerName(),
		EvidenceDigest: bytes.Clone(m.GetEvidenceDigest()), PlacementAnswerDigest: bytes.Clone(m.GetPlacementAnswerDigest()),
		PlacementEnrolmentID: bytes.Clone(m.GetPlacementEnrolmentId()), ResidueAnswerDigest: bytes.Clone(m.GetResidueAnswerDigest()),
		ResidueEnrolmentID: bytes.Clone(m.GetResidueEnrolmentId()), DeletedAnswerDigest: nilIfEmpty(m.GetDeletedAnswerDigest()),
		DeletedEnrolmentID: nilIfEmpty(m.GetDeletedEnrolmentId()), ReleasedOpID: nilIfEmpty(m.GetReleasedOpId()),
		ReleasedAnswerDigest: nilIfEmpty(m.GetReleasedAnswerDigest()), Approvals: approvalsOf(m.GetApprovals()),
		RequestNotAfter: m.GetRequestNotAfter()}
}

// nilIfEmpty is b, or nil when it is empty.
func nilIfEmpty(b []byte) []byte {
	if len(b) == 0 {
		return nil
	}
	return bytes.Clone(b)
}
