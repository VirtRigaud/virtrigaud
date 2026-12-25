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

package grantverify

import (
	"bytes"
	"crypto/sha256"
	"crypto/x509"
	"slices"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// Administrative grants (GRANT_KIND_ADMIN) at FencingGrantVersion: one host's
// part of an approved recovery request, delivered by HostAuthority Admin to
// a host in fencing mode (development builds only).

// The administrative actions a version 3 ADMIN grant may name.
const (
	// AdminActionQuarantine: the host quarantines the operation store the
	// grant's precondition names.
	AdminActionQuarantine = "quarantine"
	// AdminActionJumpApproval: the host may activate once at the grant's
	// epoch beyond its activation jump bound; the request carries the host
	// action record that authorises it.
	AdminActionJumpApproval = "jump_approval"
	// AdminActionOperationReinspect: the host inspects again, running no step,
	// every step of the one operation the grant names (op_id, vm_uid,
	// binding_id, kind, attempt), held OutcomeUnknown, and records it
	// COMPLETED only when every step's effect is proven.
	AdminActionOperationReinspect = "operation_reinspect"
	// AdminActionOperationRelease: the host ends the one operation the grant
	// names, held OutcomeUnknown, FAILED_DIRTY{operation_release}; its VM
	// then admits a Delete and nothing else. The request may carry the host
	// action record of a gone VirtualMachine (AdminGrant.VMGone): only then
	// may the host also end an accepted or executing operation its epoch
	// fence has stopped.
	AdminActionOperationRelease = "operation_release"
	// AdminActionPlacementDelete: the host runs its own, unchanged Delete
	// plan for the one VM placement (vm_uid, binding_id) of a VirtualMachine
	// that is gone, as the operation op_id names (kind DELETE, attempt 1; the
	// host assigns the real attempt). The grant names the host's current
	// attestation session (attestation_id) and the host action record the
	// request carries, which names the same placement and op_id and whether
	// a VM found running may be stopped.
	AdminActionPlacementDelete = "placement_delete"
)

// AdminNamesOperation reports whether action is an administrative action
// whose grant names one operation's identity (op_id, vm_uid, binding_id,
// kind, attempt): an operation action (OperationAdminAction) or a placement
// delete.
func AdminNamesOperation(action string) bool {
	return OperationAdminAction(action) || action == AdminActionPlacementDelete
}

// adminRecordAction reports whether action is an administrative action
// whose grant names, and whose request carries, a host action record: a
// jump approval or a placement delete, always, and an operation_release of
// a gone VirtualMachine's operation.
func adminRecordAction(action string) bool {
	return action == AdminActionJumpApproval || action == AdminActionPlacementDelete || action == AdminActionOperationRelease
}

// OperationAdminAction reports whether action is an administrative action
// that names one operation (operation_reinspect, operation_release): its
// grant carries the operation's identity (op_id, vm_uid, binding_id, kind,
// attempt) and no other operation field.
func OperationAdminAction(action string) bool {
	return action == AdminActionOperationReinspect || action == AdminActionOperationRelease
}

// Bounds of an administrative grant's fields.
const (
	// SpecDigestLen is the length of an approved request's spec digest.
	SpecDigestLen = 32
	// maxAdminRequestUID bounds request_uid (a Kubernetes uid).
	maxAdminRequestUID = 253
	// maxAdminNamespace bounds target_namespace (a Kubernetes namespace).
	maxAdminNamespace = 63
)

// RuleAdminRecord is the rule of an administrative grant whose host action
// record is missing, unnamed, or does not verify or match the grant
// (GRANT_MISMATCH, or GRANT_UNAUTHENTICATED for its signature).
const RuleAdminRecord Rule = "admin_record"

// adminActions is the closed set of administrative actions.
var adminActions = []string{AdminActionQuarantine, AdminActionJumpApproval, AdminActionOperationReinspect, AdminActionOperationRelease,
	AdminActionPlacementDelete}

// AdminGrant is what a verified version 3 administrative grant asks of the
// host.
type AdminGrant struct {
	// Action is AdminActionQuarantine, AdminActionJumpApproval,
	// AdminActionOperationReinspect, AdminActionOperationRelease or
	// AdminActionPlacementDelete.
	Action string
	// RequestUID is the approved request the grant executes.
	RequestUID string
	// SpecDigest is the request's 32-byte spec digest.
	SpecDigest []byte
	// StoreID is the 16-byte operation store the grant requires.
	StoreID []byte
	// SingleUseNonce is the grant's 16-byte single-use nonce.
	SingleUseNonce []byte
	// TargetCounter is, for a jump approval, the epoch counter the host may
	// activate at (the grant's epoch counter); 0 otherwise.
	TargetCounter uint64
	// RecordDigest is, for a jump approval, a placement delete or a release
	// that carries a record, the SHA-256 digest of the host action record's
	// body; nil otherwise.
	RecordDigest []byte
	// VMGone is set for an operation_release whose verified host action
	// record names the grant's operation as the one of a VirtualMachine that
	// is gone (checkReleaseRecord).
	VMGone bool
	// Operation is, for an action that names an operation
	// (AdminNamesOperation), the identity of the one operation the grant
	// names; nil otherwise.
	Operation *AdminOperation
	// Session is, for a placement delete, the 16-byte attestation session
	// the grant names (the host admits the Delete only in it); nil
	// otherwise.
	Session []byte
	// PlacementDelete is, for a placement delete, what its verified host
	// action record says beyond the grant; nil otherwise.
	PlacementDelete *AdminPlacementDelete
}

// AdminPlacementDelete is what a placement delete's verified host action
// record says beyond its grant (which names the placement and the op_id,
// equal to the record's).
type AdminPlacementDelete struct {
	// AllowRunning is set when the approved request lets the host stop a
	// VM it finds running (whenRunning Stop).
	AllowRunning bool
	// EvidenceDigest is the SHA-256 of the host-signed evidence the
	// manager acted on.
	EvidenceDigest []byte
}

// AdminOperation is the identity of the operation an operation action's
// grant names.
type AdminOperation struct {
	// OpID and BindingID are 16 bytes each.
	OpID      []byte
	BindingID []byte
	// VMUID is the VirtualMachine metadata.uid.
	VMUID string
	// Kind and Attempt are the operation's kind and attempt number.
	Kind    providerv1.OperationKind
	Attempt uint64
}

// CheckAdminBody applies every rule that a GRANT_KIND_ADMIN body at
// FencingGrantVersion must satisfy on its own: the common fields (1 to 8, 30
// and 31) set, counters at least 1 and lengths exact, an epoch holder that is
// not all zero; target_namespace (20) of 1 to 63 bytes, request_uid (21) of
// 1 to 253 bytes, action (22) one of the administrative actions, spec_digest
// (23) of SpecDigestLen bytes, single_use_nonce (24) of IDLen bytes,
// precondition (25) naming exactly a 16-byte store_id, eal_seq (26) at least
// 1; a ceremony_record_digest (29) of CeremonyRecordDigestLen bytes for a
// jump approval and a placement delete, that or unset for an
// operation_release, and unset otherwise; for an
// action that names an operation exactly one operation's op_id, binding_id,
// vm_uid, kind and attempt (checkAdminOperationFields; a placement delete:
// kind DELETE, attempt 1); an attestation_id (19) of AttestationIDLen
// bytes exactly for a placement delete and unset otherwise
// (checkAdminSession); and every other field unset: the other operation
// fields, reset_floor, the ledger fields 32 and 33, issued_floor and
// ledger_hw_acked. A release build refuses every body (FencingGrantVersion
// is not implemented there).
func CheckAdminBody(b *providerv1.GrantBody) *Refusal {
	if r := walkMessage(b.ProtoReflect(), "GrantBody"); r != nil {
		return r
	}
	if !FencingCompiled || b.GetGrantVersion() != FencingGrantVersion {
		return versionNotImplemented(b.GetGrantVersion())
	}
	if b.GetGrantKind() != providerv1.GrantKind_GRANT_KIND_ADMIN {
		return mismatch(RuleGrantKind, "grant_kind %s is not an administrative grant", b.GetGrantKind())
	}
	if r := checkCommonFields(b); r != nil {
		return r
	}
	if r := checkEpochHolderAt(b, FencingGrantVersion); r != nil {
		return r
	}
	if r := checkAdminOperationFields(b); r != nil {
		return r
	}
	switch {
	case b.GetResetFloor() != nil:
		return mismatch(RuleFieldNotForKind, "reset_floor (28) is set in an administrative grant")
	case b.GetLedger() != nil || b.GetLedgerCheckpoint() != nil:
		return mismatch(RuleFieldNotForKind, "ledger or ledger_checkpoint is set in an administrative grant")
	case b.GetIssuedFloor() != 0 || b.GetLedgerHwAcked() != nil:
		return mismatch(RuleFieldNotForKind, "issued_floor or ledger_hw_acked is set in an administrative grant")
	}
	if r := checkAdminSession(b); r != nil {
		return r
	}
	if r := checkAdminFields(b); r != nil {
		return r
	}
	if r := checkAdminPrecondition(b.GetPrecondition()); r != nil {
		return r
	}
	n := len(b.GetCeremonyRecordDigest())
	if mutationOff(guardAdminRecordPaired) {
		if n != 0 && n != CeremonyRecordDigestLen {
			return mismatch(RuleMalformedField, "ceremony_record_digest is %d bytes, not %d", n, CeremonyRecordDigestLen)
		}
		return nil
	}
	switch b.GetAction() {
	case AdminActionJumpApproval:
		if n != CeremonyRecordDigestLen {
			return mismatch(RuleAdminRecord, "a jump approval names no %d-byte host action record digest (it has %d bytes)",
				CeremonyRecordDigestLen, n)
		}
	case AdminActionPlacementDelete:
		// The host acts on a placement delete only with its audit record.
		if n != CeremonyRecordDigestLen && !mutationOff(guardAdminPlacementRecordPaired) {
			return mismatch(RuleAdminRecord, "a placement delete names no %d-byte host action record digest (it has %d bytes)",
				CeremonyRecordDigestLen, n)
		}
	case AdminActionOperationRelease:
		if n != 0 && n != CeremonyRecordDigestLen {
			return mismatch(RuleAdminRecord, "a release's host action record digest is %d bytes, not %d", n, CeremonyRecordDigestLen)
		}
	default:
		if n != 0 {
			return mismatch(RuleFieldNotForKind, "ceremony_record_digest (29) is set in a %s grant", b.GetAction())
		}
	}
	return nil
}

// checkAdminSession checks attestation_id (19): a placement delete names
// the host's attestation session it was minted for (AttestationIDLen bytes;
// the host runs steps for it, so it admits it only in that session, as an
// operation); every other administrative action names none (a quarantine
// must reach a host the manager cannot attest).
func checkAdminSession(b *providerv1.GrantBody) *Refusal {
	n := len(b.GetAttestationId())
	if mutationOff(guardAdminPlacementSession) {
		if n != 0 && n != AttestationIDLen {
			return mismatch(RuleMalformedField, "attestation_id is %d bytes, not %d", n, AttestationIDLen)
		}
		return nil
	}
	switch {
	case b.GetAction() == AdminActionPlacementDelete && n != AttestationIDLen:
		return mismatch(RuleMalformedField, "a placement delete's attestation_id is %d bytes, not %d", n, AttestationIDLen)
	case b.GetAction() != AdminActionPlacementDelete && n != 0:
		return mismatch(RuleFieldNotForKind, "attestation_id is set in a %s grant", b.GetAction())
	}
	return nil
}

// checkAdminOperationFields checks the operation fields (10 to 18) of an
// administrative grant: an action that names an operation
// (AdminNamesOperation) names exactly one operation's op_id (16 bytes),
// vm_uid (1 to 128 bytes), binding_id (16 bytes), kind (one the verifier
// implements) and attempt (at least 1), and nothing else of an operation
// grant (no intent digest, salt, mint epoch or expect_known: the host
// matches the identity against its own record); a placement delete names
// kind DELETE and attempt 1 (the host assigns the real attempt); every
// other administrative action sets none of them.
func checkAdminOperationFields(b *providerv1.GrantBody) *Refusal {
	if !AdminNamesOperation(b.GetAction()) {
		return checkNoOperationFields(b, "an administrative grant")
	}
	switch {
	case len(b.GetOpId()) != IDLen || len(b.GetBindingId()) != IDLen:
		return mismatch(RuleMalformedField, "an operation action's op_id and binding_id must be %d bytes", IDLen)
	case b.GetVmUid() == "" || len(b.GetVmUid()) > maxAdminVMUID:
		return mismatch(RuleMalformedField, "an operation action's vm_uid is %d bytes, not 1 to %d", len(b.GetVmUid()), maxAdminVMUID)
	case b.GetKind() == providerv1.OperationKind_OPERATION_KIND_UNSPECIFIED:
		return mismatch(RuleUnspecifiedEnum, "an operation action's kind is UNSPECIFIED")
	case b.GetAttempt() == 0:
		return mismatch(RuleCounterZero, "an operation action's attempt is 0")
	case len(b.GetIntentDigest()) > 0 || len(b.GetDigestSalt()) > 0 || b.GetMintEpoch() != nil || b.GetExpectKnown():
		return mismatch(RuleFieldNotForKind, "an intent digest, salt, mint epoch or expect_known is set in an operation action")
	}
	if _, ok := RowFor(b.GetKind()); !ok {
		return mismatch(RuleUnknownEnum, "kind %d is not implemented", b.GetKind())
	}
	if b.GetAction() == AdminActionPlacementDelete && !mutationOff(guardAdminPlacementShape) &&
		(b.GetKind() != providerv1.OperationKind_OPERATION_KIND_DELETE || b.GetAttempt() != 1) {
		return mismatch(RuleFieldNotForKind, "a placement delete names kind %s attempt %d, not a Delete at attempt 1",
			b.GetKind(), b.GetAttempt())
	}
	return nil
}

// maxAdminVMUID bounds an operation action's vm_uid (a Kubernetes uid).
const maxAdminVMUID = 128

// checkAdminFields checks the administrative fields 20 to 24 and eal_seq.
func checkAdminFields(b *providerv1.GrantBody) *Refusal {
	if mutationOff(guardAdminFields) {
		return nil
	}
	switch ns, uid := b.GetTargetNamespace(), b.GetRequestUid(); {
	case ns == "" || len(ns) > maxAdminNamespace:
		return mismatch(RuleMalformedField, "target_namespace is %d bytes, not 1 to %d", len(ns), maxAdminNamespace)
	case uid == "" || len(uid) > maxAdminRequestUID:
		return mismatch(RuleMalformedField, "request_uid is %d bytes, not 1 to %d", len(uid), maxAdminRequestUID)
	case !slices.Contains(adminActions, b.GetAction()):
		return mismatch(RuleFieldNotForKind, "action %q is not an administrative action this verifier implements", b.GetAction())
	case len(b.GetSpecDigest()) != SpecDigestLen:
		return mismatch(RuleMalformedField, "spec_digest is %d bytes, not %d", len(b.GetSpecDigest()), SpecDigestLen)
	case len(b.GetSingleUseNonce()) != IDLen:
		return mismatch(RuleMalformedField, "single_use_nonce is %d bytes, not %d", len(b.GetSingleUseNonce()), IDLen)
	case b.GetEalSeq() == 0:
		return mismatch(RuleCounterZero, "eal_seq is 0 in an administrative grant")
	}
	return nil
}

// checkAdminPrecondition checks that p names exactly a 16-byte store_id:
// both administrative actions require it, and neither defines another
// precondition field.
func checkAdminPrecondition(p *providerv1.GrantPrecondition) *Refusal {
	if mutationOff(guardAdminPrecondition) {
		return nil
	}
	switch {
	case p == nil || len(p.GetStoreId()) != IDLen:
		return mismatch(RuleMalformedField, "precondition.store_id is %d bytes, not %d", len(p.GetStoreId()), IDLen)
	case p.GetSeq() != 0 || len(p.GetHead()) != 0 || len(p.GetQuarantineId()) != 0 || p.GetClockFloor() != nil:
		return mismatch(RuleFieldNotForKind, "a precondition field other than store_id is set in an administrative grant")
	}
	return nil
}

// checkNoOperationFields refuses a body that sets an operation field (10 to
// 18). what names the kind in errors.
func checkNoOperationFields(b *providerv1.GrantBody, what string) *Refusal {
	if b.GetVmUid() != "" || len(b.GetBindingId()) > 0 || len(b.GetOpId()) > 0 ||
		b.GetKind() != providerv1.OperationKind_OPERATION_KIND_UNSPECIFIED || b.GetAttempt() != 0 ||
		len(b.GetIntentDigest()) > 0 || len(b.GetDigestSalt()) > 0 || b.GetMintEpoch() != nil || b.GetExpectKnown() {
		return mismatch(RuleFieldNotForKind, "an operation field (10-18) is set in %s", what)
	}
	return nil
}

// checkAdminRecord pairs the host action record an AdminRequest carries with
// the record digest its grant b names, verifies the record against issuer
// and the grant, and returns what the grant asks (the body rules,
// CheckAdminBody, have passed). A quarantine and a reinspection carry no
// record; a jump approval and a placement delete, and a release of a gone
// VirtualMachine's operation, carry exactly the record their grant names: a
// signed EAL_RECORD_KIND_HOST_ACTION record of the
// grant's installation, Provider, authority generation, host, enrolment,
// request and spec digest, whose payload names the grant's action and
// precondition store and, for a jump approval, the grant's epoch counter as
// its target counter; for a placement delete, the grant's op_id, VM uid and
// binding (checkPlacementRecord); for a release, the grant's operation as
// that of a gone VirtualMachine (checkReleaseRecord).
func checkAdminRecord(req *providerv1.AdminRequest, b *providerv1.GrantBody, issuer *x509.Certificate) (*AdminGrant, *Refusal) {
	out := &AdminGrant{Action: b.GetAction(), RequestUID: b.GetRequestUid(), SpecDigest: bytes.Clone(b.GetSpecDigest()),
		StoreID: bytes.Clone(b.GetPrecondition().GetStoreId()), SingleUseNonce: bytes.Clone(b.GetSingleUseNonce())}
	if b.GetAction() == AdminActionPlacementDelete {
		out.Session = bytes.Clone(b.GetAttestationId())
	}
	if AdminNamesOperation(b.GetAction()) {
		out.Operation = &AdminOperation{OpID: bytes.Clone(b.GetOpId()), BindingID: bytes.Clone(b.GetBindingId()), VMUID: b.GetVmUid(),
			Kind: b.GetKind(), Attempt: b.GetAttempt()}
	}
	blob, digest := req.GetAuthorityRecord(), b.GetCeremonyRecordDigest()
	switch {
	case blob == nil && len(digest) == 0:
		return out, nil
	case blob == nil:
		return nil, mismatch(RuleAdminRecord, "the grant names a host action record the request does not carry")
	case len(digest) == 0:
		return nil, mismatch(RuleAdminRecord, "the request carries a host action record the grant does not name")
	}
	body := blob.GetBody()
	if blob.GetBodyType() != CeremonyRecordBodyType || len(body) == 0 || len(body) > maxCeremonyRecordBytes {
		return nil, mismatch(RuleAdminRecord, "the host action record is not an authority log record within the size cap")
	}
	sum := sha256.Sum256(body)
	if !bytes.Equal(sum[:], digest) && !mutationOff(guardAdminRecordDigest) {
		return nil, mismatch(RuleAdminRecord, "the host action record is not the one the grant names")
	}
	if r := checkCeremonySigner(blob, issuer); r != nil {
		return nil, &Refusal{Reason: r.Reason, Rule: RuleAdminRecord, detail: r.detail}
	}
	m := &providerv1.EALRecord{}
	if err := proto.Unmarshal(body, m); err != nil {
		return nil, mismatch(RuleAdminRecord, "the host action record's body does not decode")
	}
	if r := walkMessage(m.ProtoReflect(), "EALRecord"); r != nil {
		return nil, r
	}
	if r := checkHostActionRecord(m, b); r != nil {
		return nil, r
	}
	out.TargetCounter, out.RecordDigest = m.GetHostAction().GetTargetCounter(), sum[:]
	out.VMGone = b.GetAction() == AdminActionOperationRelease
	if pd := m.GetHostAction().GetPlacementDelete(); b.GetAction() == AdminActionPlacementDelete && pd != nil {
		out.PlacementDelete = &AdminPlacementDelete{AllowRunning: pd.GetAllowRunning(), EvidenceDigest: bytes.Clone(pd.GetEvidenceDigest())}
	}
	return out, nil
}

// checkHostActionRecord checks the decoded host action record m against the
// grant b.
func checkHostActionRecord(m *providerv1.EALRecord, b *providerv1.GrantBody) *Refusal {
	p := m.GetHostAction()
	switch {
	case m.GetRecordVersion() != ceremonyRecordVersion:
		return mismatch(RuleAdminRecord, "host action record version %d is not %d", m.GetRecordVersion(), ceremonyRecordVersion)
	case !bytes.Equal(m.GetInstallId(), b.GetInstallId()) || m.GetProviderUid() != b.GetProviderUid():
		return mismatch(RuleAdminRecord, "the host action record is for another installation or Provider")
	case m.GetAuthorityGeneration() != b.GetAuthorityGeneration():
		return mismatch(RuleAdminRecord, "the host action record is signed under generation %d, not the grant's %d",
			m.GetAuthorityGeneration(), b.GetAuthorityGeneration())
	case (m.GetKind() != providerv1.EALRecordKind_EAL_RECORD_KIND_HOST_ACTION || p == nil || p.GetAction() != b.GetAction() ||
		!adminRecordAction(b.GetAction())) && !mutationOff(guardAdminRecordKind):
		return mismatch(RuleAdminRecord, "the record is not the host action record of the grant's %s", b.GetAction())
	}
	if mutationOff(guardAdminRecordBinding) {
		return nil
	}
	switch {
	case m.GetHostId() != b.GetHostId() || !bytes.Equal(m.GetEnrolmentId(), b.GetEnrolmentId()):
		return mismatch(RuleAdminRecord, "the host action record is for another host or enrolment")
	case m.GetRequestUid() != b.GetRequestUid() || !bytes.Equal(m.GetSpecDigest(), b.GetSpecDigest()):
		return mismatch(RuleAdminRecord, "the host action record executes another request")
	case !bytes.Equal(p.GetStoreId(), b.GetPrecondition().GetStoreId()):
		return mismatch(RuleAdminRecord, "the host action record names another operation store")
	}
	switch b.GetAction() {
	case AdminActionPlacementDelete:
		return checkPlacementRecord(p, b)
	case AdminActionOperationRelease:
		return checkReleaseRecord(p, b)
	}
	switch {
	case p.GetTargetCounter() != b.GetEpoch().GetCounter():
		return mismatch(RuleAdminRecord, "the host action record's target counter %d is not the grant's epoch counter %d",
			p.GetTargetCounter(), b.GetEpoch().GetCounter())
	case p.GetPlacementDelete() != nil:
		return mismatch(RuleAdminRecord, "a jump approval's host action record names a placement delete")
	}
	return nil
}

// Bounds of a placement delete record's owner (informational; Kubernetes
// namespace and object name lengths).
const (
	maxPlacementOwnerNamespace = 63
	maxPlacementOwnerName      = 253
)

// checkPlacementRecord checks the payload p of a placement delete's host
// action record against its grant b: p names the grant's op_id, VM uid and
// binding, a 32-byte evidence digest and an owner of bounded length, and
// nothing of another action (no target counter, counter, operation, claim
// release or re-key request, and it is not a finished record).
func checkPlacementRecord(p *providerv1.HostAction, b *providerv1.GrantBody) *Refusal {
	if mutationOff(guardAdminPlacementRecord) {
		return nil
	}
	d := p.GetPlacementDelete()
	switch {
	case d == nil:
		return mismatch(RuleAdminRecord, "a placement delete's host action record names no placement")
	case !bytes.Equal(d.GetOpId(), b.GetOpId()):
		return mismatch(RuleAdminRecord, "the host action record names another op_id")
	case d.GetVmUid() != b.GetVmUid() || !bytes.Equal(d.GetBindingId(), b.GetBindingId()):
		return mismatch(RuleAdminRecord, "the host action record names another placement")
	case len(d.GetEvidenceDigest()) != DigestLen:
		return mismatch(RuleAdminRecord, "the host action record's evidence digest is %d bytes, not %d", len(d.GetEvidenceDigest()), DigestLen)
	case len(d.GetOwnerNamespace()) > maxPlacementOwnerNamespace || len(d.GetOwnerName()) > maxPlacementOwnerName:
		return mismatch(RuleAdminRecord, "the host action record's owner is too long")
	case p.GetTargetCounter() != 0 || p.GetCounter() != 0 || p.GetOperation() != nil || p.GetClaimRelease() != nil ||
		p.GetRekeyRequest() != "" || p.GetFinished() || p.GetCompleted():
		return mismatch(RuleAdminRecord, "a placement delete's host action record carries a field of another action")
	}
	return nil
}

// checkReleaseRecord checks the payload p of a release's host action record
// against its grant b: p names exactly the grant's operation (op_id, VM uid,
// binding, kind and attempt) and the host's signed answers it was read from,
// all four fields, which the manager sets only when it read the
// VirtualMachine gone; and nothing of another action. A record of an
// existing VirtualMachine's attempt names no such answers and is refused: a
// release of one carries no record.
func checkReleaseRecord(p *providerv1.HostAction, b *providerv1.GrantBody) *Refusal {
	if mutationOff(guardAdminReleaseRecord) {
		return nil
	}
	o := p.GetOperation()
	switch {
	case o == nil:
		return mismatch(RuleAdminRecord, "a release's host action record names no operation")
	case !bytes.Equal(o.GetOpId(), b.GetOpId()) || o.GetKind() != b.GetKind() || o.GetAttempt() != b.GetAttempt():
		return mismatch(RuleAdminRecord, "the host action record names another operation")
	case o.GetVmUid() != b.GetVmUid() || !bytes.Equal(o.GetBindingId(), b.GetBindingId()):
		return mismatch(RuleAdminRecord, "the host action record names another placement")
	case len(o.GetResidueAnswerDigest()) != DigestLen || len(o.GetOperationAnswerDigest()) != DigestLen ||
		!validRecordTime(o.GetResidueVerifiedAt()) || !validRecordTime(o.GetOperationVerifiedAt()):
		return mismatch(RuleAdminRecord, "the host action record names no signed answers of a gone VirtualMachine's operation")
	case p.GetTargetCounter() != 0 || p.GetCounter() != 0 || p.GetPlacementDelete() != nil || p.GetClaimRelease() != nil ||
		p.GetRekeyRequest() != "" || p.GetFinished() || p.GetCompleted():
		return mismatch(RuleAdminRecord, "a release's host action record carries a field of another action")
	}
	return nil
}

// validRecordTime reports whether t is a set, valid time after the epoch.
func validRecordTime(t *timestamppb.Timestamp) bool {
	return t.CheckValid() == nil && t.GetSeconds() > 0
}

// checkRegulatedApprovals applies, on a verifier for a host that runs the
// regulated recovery profile, the approvals rule of an administrative grant
// whose action RegulatedRecordApprovers names: its host action record (which
// checkAdminRecord verified and paired with the grant) must carry an
// approver list that CheckRecordApprovals accepts for the grant's request,
// spec digest and installation, at now, under the pinned anchors and the
// trust domain the grant's issuer names. Every other verifier, and every
// other action, passes.
func (v *Verifier) checkRegulatedApprovals(req *providerv1.AdminRequest, b *providerv1.GrantBody, trustDomain string,
	now time.Time) *Refusal {
	need := RegulatedRecordApprovers(b.GetAction())
	if !v.regulated || need == 0 || mutationOff(guardAdminRegulatedApprovals) {
		return nil
	}
	m := &providerv1.EALRecord{}
	if err := proto.Unmarshal(req.GetAuthorityRecord().GetBody(), m); err != nil {
		return mismatch(RuleAdminRecord, "the host action record's body does not decode")
	}
	pd := m.GetHostAction().GetPlacementDelete()
	// The approved target, from the grant the host acts on and its record
	// (which checkAdminRecord paired with it), never from the approver list.
	s := ApprovalSubject{RequestUID: b.GetRequestUid(), SpecDigest: b.GetSpecDigest(), Action: b.GetAction(),
		ProviderUID: b.GetProviderUid(), Host: b.GetHostId(), VMUID: b.GetVmUid(), BindingID: b.GetBindingId(),
		AllowRunning: pd.GetAllowRunning(), NotAfter: pd.GetRequestNotAfter()}
	if (s.NotAfter == 0 || !now.Before(time.Unix(s.NotAfter, 0))) && !mutationOff(guardApproverNotAfter) {
		return unauthenticated(RuleAdminApprovals, "the approved request's notAfter is unset or has passed")
	}
	return CheckRecordApprovals(pd.GetApprovals(), need, s, b.GetInstallId(), v.anchors, trustDomain, now)
}
