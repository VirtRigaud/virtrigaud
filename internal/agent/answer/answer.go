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

// Package answer makes a per-host agent's signed host answers: the exact
// bytes of an answer body, signed by the host key (or, for an enrolment whose
// record binds a host answer key, by the host answer signer: MessageSigner)
// under a fixed domain separator, in a provider.v1.SignedBlob that a Provider relays unchanged and
// a manager verifies without trusting the Provider.
//
// The signature input is the 26 bytes "virtrigaud.host-signed.v1" and a zero
// byte, then the length of body_type as a 2-byte big-endian integer, then
// body_type, then the length of body as a 4-byte big-endian integer, then
// body. The signature is ECDSA P-256 over the SHA-256 digest of that input,
// ASN.1 DER, low-S. The first byte of the input (0x76) is an invalid
// protobuf tag, so the input never parses as a message, and it differs from
// the first byte of what the same key signs in a TLS 1.3 handshake (0x20) or
// in a certificate request (0x30).
//
// An answer is made only for a request that carried a nonce, and only while
// the store's active enrolment is the one the host certificate names; an
// answer never carries request bytes, a secret or key material.
//
// It imports no Kubernetes package.
package answer

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/inventory"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/agent/residue"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// DomainSeparator starts the signature input of every message a host signs
// (shared with the manager's verifier, hostidentity.AnswerDomainSeparator).
const DomainSeparator = hostidentity.AnswerDomainSeparator

// The closed set of body types (shared with the manager's verifier).
const (
	// BodyTypeOperationAnswer is the body type of an answer about one
	// operation.
	BodyTypeOperationAnswer = hostidentity.BodyTypeOperationAnswer
	// BodyTypeVMAnswer is the body type of an answer about one VM placement.
	BodyTypeVMAnswer = hostidentity.BodyTypeVMAnswer
	// BodyTypeHostAnswer is the body type of an answer about the host.
	BodyTypeHostAnswer = hostidentity.BodyTypeHostAnswer
	// BodyTypeChallengeAnswer is the body type of an answer to an
	// attestation challenge request (host ledger protocol).
	BodyTypeChallengeAnswer = hostidentity.BodyTypeChallengeAnswer
	// BodyTypeAuthorityAnswer is the body type of an answer to a host
	// authority grant (host ledger protocol).
	BodyTypeAuthorityAnswer = hostidentity.BodyTypeAuthorityAnswer
)

// Size limits of a signed answer.
const (
	// MaxBodyBytes bounds the body.
	MaxBodyBytes = 64 << 10
	// MaxBodyTypeBytes bounds the body type.
	MaxBodyTypeBytes = 64
	// MaxSignatureBytes bounds the signature.
	MaxSignatureBytes = 160
	// MaxCertBytes bounds the signer certificate.
	MaxCertBytes = 8192
	// MaxBlobBytes bounds the encoded SignedBlob in a response field.
	MaxBlobBytes = 74 << 10
	// NonceLen is the length of a request nonce.
	NonceLen = 16
)

// Versions this agent reports.
const (
	// AgentAPIVersion is the version of the agent's RPC surface. Version 2
	// adds the host inventory to the answer of GetHostInfo; version 3 adds
	// the pending certificate renewal request to it and serves
	// InstallRenewedCertificate (development builds); version 4 puts the
	// store capacity in every answer to a GetHostInfo that asks for it, so a
	// manager that asked can tell a request stripped in transit from an
	// older agent (hostidentity.StoreCapacityAgentAPIVersion); version 5
	// speaks the host ledger protocol (development builds): it serves
	// HostAuthority Challenge and Attest, puts the ledger state in every
	// answer to a GetHostInfo that asks for it and the ledger fields in the
	// context of every answer to a request that asks for them, accepts grant
	// version 2 only, and accepts no operation before it is attested;
	// version 6 (development builds) serves HostAuthority LedgerMark, signs
	// a receipt for every operation it accepts (in CreateResponse and
	// TaskResponse), puts the acceptance position in the operation answers
	// of a request that asks for the ledger fields, honours expect_known,
	// and runs no accepted operation before the ledger mark covers its
	// acceptance (refusing new ones LEDGER_BEHIND while too many wait);
	// version 7 puts the state of its local storage pools in every answer
	// to a GetHostInfo that asks for it (with no pools when it runs no local
	// storage), so a manager that asked can tell a request stripped in
	// transit from an older agent (hostidentity.StorageAgentAPIVersion);
	// version 8 puts the state of its physical networks for VM NICs in every
	// answer to a GetHostInfo that asks for it (with no physical networks
	// when it runs no VM networking), for the same reason
	// (hostidentity.NetworkAgentAPIVersion); version 9 answers a Describe
	// that asks for it (network_version) with the state of the VM's NICs,
	// as read back from the host, in its VMAnswer
	// (hostidentity.VMNetworkAgentAPIVersion); version 10 realises a VM with
	// more than one NIC, each on one of its physical networks
	// (hostidentity.MultiNICAgentAPIVersion); version 11 (development
	// builds) admits the placement deletes of approved recovery requests
	// (HostAuthority Admin, action placement_delete) and answers every
	// GetHostInfo that asks for the residue report with one
	// (hostidentity.PlacementDeleteAgentAPIVersion); version 12 (development
	// builds) also ends, on an operation_release that carries the record of a
	// gone VirtualMachine, an accepted or executing operation the epoch fence
	// has stopped (hostidentity.StoppedReleaseAgentAPIVersion); version 13
	// adds the free space of the state filesystem to the store capacity
	// (version 2 of it, to a request that asks for it;
	// hostidentity.StateDiskAgentAPIVersion).
	AgentAPIVersion uint32 = 13
	// GrantVersion is the one operation grant version the agent implements:
	// the host ledger protocol's.
	GrantVersion = grantverify.LedgerGrantVersion
	// LedgerVersion is the highest host ledger protocol version the agent
	// implements (HostLedgerState.version). Version 2 adds the store's
	// attestation record (fields 11 to 14,
	// hostidentity.StoreAttestedLedgerVersion), set in every state of
	// version 2 or higher.
	LedgerVersion = hostidentity.StoreAttestedLedgerVersion
)

// ErrNoAnswer is returned when no answer may be made: the request carried no
// nonce, the store has no active enrolment, or the active enrolment is not
// the one the host certificate names. The caller answers without a signed
// answer.
var ErrNoAnswer = errors.New("no signed answer can be made")

// ErrSign is wrapped by every signing failure.
var ErrSign = errors.New("sign host answer")

// ErrNoAnswerSigner is wrapped, with ErrSign, when the host certificate's
// enrolment record binds a host answer key and the signer given is not the
// answer signer of that key (development builds): nothing is signed with
// another key instead.
var ErrNoAnswerSigner = errors.New("the enrolment binds a host answer key and its answer signer is not in use")

// MessageSigner is the host answer signer's view (package answersigner): it
// signs whole host answers, never a digest. A host whose certificate binds a
// host answer key signs every answer, receipt and renewal request with it.
type MessageSigner interface {
	crypto.Signer
	// SignMessage returns the signature over the signature input of body of
	// bodyType (SignatureInput), ASN.1 DER.
	SignMessage(bodyType string, body []byte) ([]byte, error)
}

// ErrInvalidInventory is wrapped when an inventory breaks a field rule: the
// answer is not made with it, and nothing that breaks a rule is signed. The
// error also wraps inventory.ErrTooLarge when the cause is the size bound.
var ErrInvalidInventory = errors.New("host inventory breaks a field rule")

// ErrInvalidStorage is wrapped when a storage state breaks a field rule of
// the contract (hostidentity.VerifyStorage): no answer is made with it, so a
// manager never sees a pool state it would refuse, and the host is not
// presented as answering while its storage report is broken.
var ErrInvalidStorage = errors.New("host storage state breaks a field rule")

// SignatureInput returns the exact bytes a host signs for body of bodyType:
// hostidentity.AnswerSignatureInput, the framing the manager verifies.
func SignatureInput(bodyType string, body []byte) ([]byte, error) {
	if len(bodyType) == 0 || len(bodyType) > MaxBodyTypeBytes {
		return nil, fmt.Errorf("%w: body type length %d", ErrSign, len(bodyType))
	}
	if len(body) > MaxBodyBytes {
		return nil, fmt.Errorf("%w: %w: body of %d bytes exceeds %d", ErrSign, inventory.ErrTooLarge, len(body), MaxBodyBytes)
	}
	m, err := hostidentity.AnswerSignatureInput(bodyType, body)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrSign, err)
	}
	return m, nil
}

// bodyTypes is the closed set.
var bodyTypes = []string{BodyTypeOperationAnswer, BodyTypeVMAnswer, BodyTypeHostAnswer, BodyTypeChallengeAnswer,
	BodyTypeAuthorityAnswer}

// Sign serialises body and signs it with signer, whose public key must be the
// ECDSA P-256 key certDER certifies, or, when certDER's enrolment record
// binds a host answer key, a MessageSigner of that key, for a host in
// identity mode (SignAs).
// The signature is verified before it is returned.
func Sign(signer crypto.Signer, certDER []byte, body proto.Message) (*providerv1.SignedBlob, error) {
	return SignAs(signer, certDER, hostidentity.Record{Mode: hostidentity.ModeIdentity}, body)
}

// SignAs is Sign for a host whose certificate carries the enrolment record
// rec: a host in fencing mode (a development build) signs the fencing fields
// where their rules allow them (checkFencingFields); a host in identity mode
// never signs one.
func SignAs(signer crypto.Signer, certDER []byte, rec hostidentity.Record, body proto.Message) (*providerv1.SignedBlob, error) {
	bodyType := string(body.ProtoReflect().Descriptor().FullName())
	if !slices.Contains(bodyTypes, bodyType) {
		return nil, fmt.Errorf("%w: %s is not a host answer body", ErrSign, bodyType)
	}
	// Whatever built the answer, a host ledger field is signed only where
	// the request asked for the ledger protocol, and the fields this agent
	// does not implement yet are never signed.
	if err := checkLedgerFields(body); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrSign, err)
	}
	// Host-scoped fencing is not implemented: whatever built the answer, a
	// field reserved for it is never signed.
	if FencingMode(rec) {
		if err := checkFencingFields(body); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrSign, err)
		}
	} else if !guard.Off(guard.FencingFieldsNeverSigned) {
		if err := hostidentity.CheckNoFencingFields(body); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrSign, err)
		}
	}
	return signBody(signer, certDER, bodyType, body, MaxBlobBytes)
}

// signBody signs body of bodyType (a member of the closed set the caller
// checked) with signer for certDER; the encoded SignedBlob is at most
// maxBlob bytes.
func signBody(signer crypto.Signer, certDER []byte, bodyType string, body proto.Message, maxBlob int) (*providerv1.SignedBlob, error) {
	if len(certDER) == 0 || len(certDER) > MaxCertBytes {
		return nil, fmt.Errorf("%w: signer certificate of %d bytes", ErrSign, len(certDER))
	}
	cert, err := x509.ParseCertificate(certDER)
	if err != nil {
		return nil, fmt.Errorf("%w: signer certificate does not parse", ErrSign)
	}
	// An enrolment whose record binds a host answer key signs with the
	// answer signer only, never with the certificate's key; one that binds
	// none signs with the certificate's key, never with an answer signer.
	answerKeyDER, bound, err := hostidentity.AnswerKeyOfCertificate(cert)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrSign, err)
	}
	ms, isMessageSigner := signer.(MessageSigner)
	var pub *ecdsa.PublicKey
	if bound {
		ak, err := hostidentity.ParseAnswerKey(answerKeyDER)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrSign, err)
		}
		if !isMessageSigner || !ak.Equal(signer.Public()) {
			return nil, fmt.Errorf("%w: %w", ErrSign, ErrNoAnswerSigner)
		}
		pub = ak
	} else {
		k, ok := signer.Public().(*ecdsa.PublicKey)
		if isMessageSigner || !ok || k.Curve != elliptic.P256() || !k.Equal(cert.PublicKey) {
			return nil, fmt.Errorf("%w: the signer is not the ECDSA P-256 key of the certificate", ErrSign)
		}
		pub = k
	}
	if ha, ok := body.(*providerv1.HostAnswer); ok && ha.GetInventory() != nil && !guard.Off(guard.InventoryValidate) {
		// Whatever built the answer, an inventory that breaks a field rule is
		// never signed.
		if err := inventory.Validate(ha.GetInventory(), ha.GetInventory().GetRequestedVersion()); err != nil {
			return nil, fmt.Errorf("%w: %w: %w", ErrSign, ErrInvalidInventory, err)
		}
	}
	raw, err := proto.MarshalOptions{Deterministic: true}.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("%w: marshal body: %v", ErrSign, err)
	}
	m, err := SignatureInput(bodyType, raw)
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256(m)
	var sig []byte
	if bound {
		sig, err = ms.SignMessage(bodyType, raw)
	} else {
		sig, err = signer.Sign(rand.Reader, digest[:], crypto.SHA256)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrSign, err)
	}
	if sig, err = grantverify.NormalizeLowS(sig, elliptic.P256()); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrSign, err)
	}
	if len(sig) > MaxSignatureBytes || !ecdsa.VerifyASN1(pub, digest[:], sig) {
		return nil, fmt.Errorf("%w: the signature does not verify", ErrSign)
	}
	blob := &providerv1.SignedBlob{Body: raw, Signature: sig, SignerCertificate: bytes.Clone(certDER), BodyType: bodyType}
	if proto.Size(blob) > maxBlob {
		return nil, fmt.Errorf("%w: %w: signed answer exceeds %d bytes", ErrSign, inventory.ErrTooLarge, maxBlob)
	}
	return blob, nil
}

// reasonRE is the shape of a state reason.
var reasonRE = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

// lostReasons are the state reasons of a quarantined store that every
// answer may carry.
var lostReasons = []journal.LostReason{
	journal.LostJournalCorrupt, journal.LostRolledBack, journal.LostInconsistentStore, journal.LostAnchorMissing,
	journal.LostAnchorCorrupt, journal.LostJournalMissing, journal.LostIOError,
}

// StoreState maps the journal's state and the operation store's recovery to
// an answer's agent state and state reason: READY only when the journal is
// ready and recovery has run; QUARANTINED, with the loss reason, when the
// journal is lost; UNATTESTED otherwise.
func StoreState(st journal.State, lost journal.LostReason, recovered bool) (providerv1.AgentState, string) {
	switch {
	case st == journal.StateLost:
		return providerv1.AgentState_AGENT_STATE_QUARANTINED, string(lost)
	case st == journal.StateReady && recovered:
		return providerv1.AgentState_AGENT_STATE_READY, ""
	}
	return providerv1.AgentState_AGENT_STATE_UNATTESTED, ""
}

// Host is what a host answer is made from.
type Host struct {
	// Nonce is the request's answer_nonce.
	Nonce []byte
	// View is the store's view, read in one transaction.
	View opstore.HostView
	// HostID is the host identity the answer names.
	HostID string
	// Record is the enrolment record of the host certificate.
	Record hostidentity.Record
	// State and StateReason are the store's trust state (StoreState).
	State       providerv1.AgentState
	StateReason string
	// AgentVersion is the agent's build version.
	AgentVersion string
	// JournalSchemaVersion is the store's schema version.
	JournalSchemaVersion uint32
	// ClockFloor is the host's clock floor; zero when it has none.
	ClockFloor time.Time
	// ClockAlarms are the host's raised clock alarms, wire words in
	// ascending order (clockfloor.Alarms.Words); a host in fencing mode
	// reports them in its fencing state.
	ClockAlarms []string
	// StagedCertificateSHA256 names a staged renewed certificate; nil when
	// none is staged.
	StagedCertificateSHA256 []byte
	// Now is the host's clock, informational.
	Now time.Time
	// InventoryRequested is the request's inventory_version; 0 when it asked
	// for none.
	InventoryRequested uint32
	// Inventory is the host inventory for a request that asked for one
	// (Collector.Inventory); nil answers without one, which a manager treats
	// as no inventory. It must be nil when InventoryRequested is 0.
	Inventory *providerv1.HostInventory
	// InventoryMaxBytes lowers the encoded size bound the inventory is
	// checked against; zero uses inventory.MaxInventoryBytes. Only tests set
	// it.
	InventoryMaxBytes int
	// RenewalRequested is the request's renewal_version; 0 when it asked for
	// no renewal request.
	RenewalRequested uint32
	// PendingRenewal is the host's signed pending renewal request
	// (SignRenewalRequest); it is put in the answer only when
	// RenewalRequested is at least 1.
	PendingRenewal *providerv1.SignedBlob
	// StoreCapacityRequested is the request's store_capacity_version; 0 when
	// it asked for none.
	StoreCapacityRequested uint32
	// StoreCapacity is how full the store is (opstore.Store.Capacity); it is
	// put in the answer only when StoreCapacityRequested is at least 1,
	// whatever the caller passed, as NOT_MEASURED when it was not measured
	// (MaxBytes 0).
	StoreCapacity opstore.Capacity
	// StateDisk is what admission makes of the state filesystem's free space
	// (opstore.Store.MeasureStateDisk); it is put in the answer only when
	// StoreCapacityRequested is at least 2, as NOT_MEASURED when it holds no
	// measurement or the store is quarantined.
	StateDisk opstore.StateDiskState
	// StorageRequested is the request's storage_version; 0 when it asked for
	// none.
	StorageRequested uint32
	// StoragePools are the states of the host's local storage pools, the
	// default pool first (StorageSource); they are put in the answer only
	// when StorageRequested is at least 1, and then always, as an empty list
	// when the agent runs no local storage.
	StoragePools []*providerv1.StoragePoolState
	// NetworkRequested is the request's network_version; 0 when it asked for
	// none.
	NetworkRequested uint32
	// Physnets are the states of the host's physical networks for VM NICs, in
	// configuration order (NetworkSource); they are put in the answer only
	// when NetworkRequested is at least 1, and then always, as an empty list
	// when the agent runs no VM networking.
	Physnets []*providerv1.PhysnetState
	// LedgerRequested is the request's ledger_version; 0 when it asked for
	// none. The context echoes it; at 1 or more it carries the attestation
	// id, a host answer carries the ledger state, and a quarantine an
	// attestation recorded keeps its own reason.
	LedgerRequested uint32
	// Authority marks an answer to a host authority request (a challenge or
	// an authority grant): it is part of the ledger protocol whatever the
	// request carries.
	Authority bool
	// Attestation is the agent's attestation session; Attested is false
	// while it awaits its first attestation.
	Attestation opstore.Attestation
	// Attested reports whether Attestation is set.
	Attested bool
	// Backlog is what the ledger gate holds back (opstore.Store.Backlog),
	// reported in the ledger state.
	Backlog opstore.LedgerBacklog
	// FencingRequested is the request's fencing_version; 0 when it asked for
	// none. A host enrolled in fencing mode echoes it and, at 1 or more,
	// carries its fencing state (View.Fencing) in a host or challenge
	// answer; a host in identity mode answers as if it were 0.
	FencingRequested uint32
	// ResidueRequested is the request's residue_version; 0 when it asked for
	// none.
	ResidueRequested uint32
	// Residue is the host's residue report for the request (ResidueSource);
	// it is put in the answer only when ResidueRequested is at least 1, and
	// then always: NOT_MEASURED when it is nil or breaks the contract's
	// rules (hostResidue).
	Residue *providerv1.ResidueReport
	// ResidueCountsOnly makes the residue report keep its counts and list
	// no placement (over its limit), so that an answer above its size bound
	// is made smaller before anything else is dropped (the server sets it
	// on a second try).
	ResidueCountsOnly bool
}

// HostAnswer builds the HostAnswer for h. It returns ErrNoAnswer when h has no
// 16-byte nonce, when the store has no active enrolment, or when the active
// enrolment is not the one the host certificate names (enrolment, Provider,
// installation and host all equal). It returns ErrInvalidInventory when h
// carries an inventory for a request that asked for none, or one that breaks
// an inventory field rule.
func HostAnswer(h Host) (*providerv1.HostAnswer, error) {
	ctx, err := answerContext(h)
	if err != nil {
		return nil, err
	}
	a := &providerv1.HostAnswer{
		Context:                 ctx,
		AgentVersion:            h.AgentVersion,
		AgentApiVersion:         AgentAPIVersion,
		GrantVersions:           []uint32{GrantVersionFor(h.Record)},
		Ledger:                  hostLedger(h),
		Mode:                    providerv1.AgentMode_AGENT_MODE_IDENTITY,
		JournalSchemaVersion:    h.JournalSchemaVersion,
		StagedCertificateSha256: bytes.Clone(h.StagedCertificateSHA256),
	}
	if FencingMode(h.Record) {
		a.Mode = providerv1.AgentMode_AGENT_MODE_FENCING
		a.Fencing = fencingState(h)
	}
	if !h.ClockFloor.IsZero() {
		a.ClockFloor = timestamppb.New(h.ClockFloor)
	}
	if len(a.StagedCertificateSha256) != 0 && len(a.StagedCertificateSha256) != sha256.Size {
		return nil, fmt.Errorf("%w: staged certificate digest is not %d bytes", ErrSign, sha256.Size)
	}
	if h.Inventory != nil {
		if h.InventoryRequested == 0 && !guard.Off(guard.InventoryOnlyWhenAsked) {
			return nil, fmt.Errorf("%w: an inventory for a request that asked for none", ErrInvalidInventory)
		}
		if h.InventoryRequested != 0 && !guard.Off(guard.InventoryValidate) {
			limit := inventory.MaxInventoryBytes
			if h.InventoryMaxBytes > 0 {
				limit = min(limit, h.InventoryMaxBytes)
			}
			if err := inventory.ValidateWithLimit(h.Inventory, h.InventoryRequested, limit); err != nil {
				return nil, fmt.Errorf("%w: %w", ErrInvalidInventory, err)
			}
		}
		a.Inventory = proto.CloneOf(h.Inventory)
	}
	if h.PendingRenewal != nil && (h.RenewalRequested != 0 || guard.Off(guard.RenewalOnlyWhenAsked)) {
		a.PendingRenewal = proto.CloneOf(h.PendingRenewal)
	}
	a.StoreCapacity = storeCapacity(h.StoreCapacityRequested, h.StoreCapacity)
	if v := a.StoreCapacity.GetVersion(); v >= hostidentity.StateDiskCapacityVersion || v > 0 && guard.Off(guard.StateDiskReportVersion) {
		a.StoreCapacity.StateDisk = stateDisk(h)
	}
	st, err := hostStorage(h.StorageRequested, h.StoragePools)
	if err != nil {
		return nil, err
	}
	a.Storage = st
	nw, err := hostNetwork(h.NetworkRequested, h.Physnets)
	if err != nil {
		return nil, err
	}
	a.Network = nw
	a.Residue = hostResidue(h.ResidueRequested, h.Residue, h.ResidueCountsOnly)
	return a, nil
}

// hostResidue is the ResidueReport of an answer to a request that asked for
// residue version requested: nil when it asked for none (a manager that does
// not know the field refuses an answer that carries it); otherwise r with
// the request's echo, checked against the contract's rules
// (hostidentity.VerifyResidue) before it is signed. A missing report, or one
// that breaks a rule, is replaced by NOT_MEASURED: the report is detective
// only, so a fault in it never costs the host its answer, and a broken one
// is never signed. countsOnly drops a measured report's placements (it is
// then over its limit), keeping its counts.
func hostResidue(requested uint32, r *providerv1.ResidueReport, countsOnly bool) *providerv1.ResidueReport {
	if requested == 0 && !guard.Off(guard.ResidueOnlyWhenAsked) {
		return nil
	}
	if r == nil {
		return residue.NotMeasured(requested)
	}
	out := proto.CloneOf(r)
	out.RequestedVersion, out.Version = requested, max(min(requested, hostidentity.ResidueVersion), 1)
	if countsOnly && len(out.GetPlacements()) != 0 {
		out.Placements, out.OverLimit = nil, true
	}
	if err := hostidentity.VerifyResidue(out, requested); err != nil && !guard.Off(guard.ResidueInvalidNotSigned) {
		return residue.NotMeasured(requested)
	}
	return out
}

// ErrInvalidNetwork is wrapped when a network state breaks a field rule of
// the contract (hostidentity.VerifyNetwork): no answer is made with it, so a
// host is never presented as answering while its network report is broken.
var ErrInvalidNetwork = errors.New("host network state breaks a field rule")

// hostNetwork is the HostNetwork of an answer to a request that asked for
// network version requested, which it echoes, in content version
// min(requested, hostidentity.NetworkVersion): nil when it asked for none (a
// manager that does not know the field refuses an answer that carries it);
// otherwise the physical networks, an empty list included. The state is
// checked against the contract's rules (hostidentity.VerifyNetwork) before
// it is signed: one that breaks them gives no answer (ErrInvalidNetwork).
func hostNetwork(requested uint32, physnets []*providerv1.PhysnetState) (*providerv1.HostNetwork, error) {
	if requested == 0 {
		return nil, nil
	}
	nw := &providerv1.HostNetwork{RequestedVersion: requested, Version: min(requested, hostidentity.NetworkVersion)}
	for _, p := range physnets {
		nw.Physnets = append(nw.Physnets, proto.CloneOf(p))
	}
	if err := hostidentity.VerifyNetwork(nw, requested, AgentAPIVersion); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidNetwork, err)
	}
	return nw, nil
}

// hostStorage is the HostStorage of an answer to a request that asked for
// storage version requested, which it echoes, in content version
// min(requested, hostidentity.StorageVersion): nil when it asked for none (a
// manager that does not know the field refuses an answer that carries it);
// otherwise the pools, an empty list included, so that a manager that asked
// can tell a request stripped in transit from an older agent. The state is
// checked against the contract's rules (hostidentity.VerifyStorage) before it
// is signed: one that breaks them gives no answer (ErrInvalidStorage).
func hostStorage(requested uint32, pools []*providerv1.StoragePoolState) (*providerv1.HostStorage, error) {
	if requested == 0 && !guard.Off(guard.StorageOnlyWhenAsked) {
		return nil, nil
	}
	if len(pools) == 0 && guard.Off(guard.StorageAnsweredWhenAsked) {
		return nil, nil
	}
	st := &providerv1.HostStorage{RequestedVersion: requested, Version: max(min(requested, hostidentity.StorageVersion), 1)}
	for _, p := range pools {
		st.Pools = append(st.Pools, proto.CloneOf(p))
	}
	if requested != 0 {
		if err := hostidentity.VerifyStorage(st, requested, AgentAPIVersion); err != nil {
			return nil, fmt.Errorf("%w: %w", ErrInvalidStorage, err)
		}
	}
	return st, nil
}

// storeCapacity is the StoreCapacity of an answer to a request that asked for
// store capacity version requested, which it echoes, in content version
// min(requested, hostidentity.StoreCapacityVersion): nil when it asked for
// none (a manager that does not know the field refuses an answer that
// carries it); NOT_MEASURED with no sizes when c was not measured; otherwise
// c with the level the contract's rule gives (hostidentity.StoreLevelOf), so
// a verifier never sees a level that contradicts the sizes.
func storeCapacity(requested uint32, c opstore.Capacity) *providerv1.StoreCapacity {
	if requested == 0 && !guard.Off(guard.StoreCapacityOnlyWhenAsked) {
		return nil
	}
	version := max(min(requested, hostidentity.StoreCapacityVersion), 1)
	if c.MaxBytes <= 0 || c.LiveBytes <= 0 {
		return &providerv1.StoreCapacity{Level: providerv1.StoreLevel_STORE_LEVEL_NOT_MEASURED, RequestedVersion: requested,
			Version: version}
	}
	live, limit := uint64(c.LiveBytes), uint64(c.MaxBytes)
	return &providerv1.StoreCapacity{LiveBytes: live, ThresholdBytes: limit, Level: hostidentity.StoreLevelOf(live, limit),
		RequestedVersion: requested, Version: version}
}

// stateDisk is the state filesystem report of h: the measurement and whether
// admission refuses new operations for it. It is NOT_MEASURED when the
// measurement failed, when there is none (the zero state), and while the store
// is quarantined: the agent then accepts no operation, and free space on its
// disk must not read as fine. The report is for operators only, so numbers
// that break the contract's rules (hostidentity.VerifyStateDisk) are not
// signed and do not cost the host its answer: they are NOT_MEASURED too.
func stateDisk(h Host) *providerv1.StateDisk {
	st := h.StateDisk
	notMeasured := &providerv1.StateDisk{Level: providerv1.StateDiskLevel_STATE_DISK_LEVEL_NOT_MEASURED}
	if (h.State == providerv1.AgentState_AGENT_STATE_QUARANTINED || h.View.Lost != "") && !guard.Off(guard.StateDiskReportLost) {
		return notMeasured
	}
	if st.Level == opstore.StateDiskUnmeasured {
		return notMeasured
	}
	d := &providerv1.StateDisk{FreeBytes: min(st.Space.FreeBytes, st.Space.TotalBytes), TotalBytes: st.Space.TotalBytes,
		ReserveBytes: st.ReserveBytes, FreeInodes: min(st.Space.FreeInodes, st.Space.TotalInodes), TotalInodes: st.Space.TotalInodes,
		ReserveInodes: st.ReserveInodes}
	d.Level = hostidentity.StateDiskLevelOf(d, st.Level == opstore.StateDiskLow && !guard.Off(guard.StateDiskReportRefusing))
	if hostidentity.VerifyStateDisk(d) != nil {
		return notMeasured
	}
	return d
}

// answerContext builds the AnswerContext of h, enforcing when an answer may
// be made and the field rules of the context.
func answerContext(h Host) (*providerv1.AnswerContext, error) {
	if len(h.Nonce) != NonceLen {
		return nil, fmt.Errorf("%w: the request carried no %d-byte nonce", ErrNoAnswer, NonceLen)
	}
	e := h.View.Enrolment
	if e == nil {
		return nil, fmt.Errorf("%w: the store has no active enrolment", ErrNoAnswer)
	}
	if h.Record.Mode != hostidentity.ModeIdentity && !FencingMode(h.Record) {
		return nil, fmt.Errorf("%w: the host certificate names no supported mode", ErrNoAnswer)
	}
	if !bytes.Equal(e.ID, h.Record.EnrolmentID) || e.ProviderUID != h.Record.ProviderUID ||
		!bytes.Equal(e.InstallID, h.Record.InstallID) || e.HostID != h.HostID {
		return nil, fmt.Errorf("%w: the store's active enrolment is not the one the host certificate names", ErrNoAnswer)
	}
	pos, err := h.View.Position.MarshalBinary()
	if err != nil {
		return nil, fmt.Errorf("%w: chain position: %v", ErrSign, err)
	}
	if h.View.Position.Seq == 0 || h.View.Position.StoreID == ([16]byte{}) {
		return nil, fmt.Errorf("%w: the store has no chain position", ErrNoAnswer)
	}
	if h.View.Lost != "" && h.State != providerv1.AgentState_AGENT_STATE_QUARANTINED && !guard.Off(guard.LostViewQuarantined) {
		return nil, fmt.Errorf("%w: a view of a lost store in state %v", ErrSign, h.State)
	}
	switch h.State {
	case providerv1.AgentState_AGENT_STATE_QUARANTINED:
		if !slices.Contains(lostReasons, journal.LostReason(h.StateReason)) && !journal.IsLedgerReason(journal.LostReason(h.StateReason)) {
			return nil, fmt.Errorf("%w: quarantine reason %q is not a store loss reason", ErrSign, h.StateReason)
		}
	case providerv1.AgentState_AGENT_STATE_READY, providerv1.AgentState_AGENT_STATE_UNATTESTED:
		if h.StateReason != "" {
			return nil, fmt.Errorf("%w: a state reason without a quarantine", ErrSign)
		}
	default:
		return nil, fmt.Errorf("%w: agent state %v", ErrSign, h.State)
	}
	reason := stateReason(h)
	if reason != "" && !reasonRE.MatchString(reason) {
		return nil, fmt.Errorf("%w: state reason %q is malformed", ErrSign, reason)
	}
	ctx := &providerv1.AnswerContext{
		Nonce:          bytes.Clone(h.Nonce),
		ProviderUid:    e.ProviderUID,
		HostId:         e.HostID,
		InstallId:      bytes.Clone(e.InstallID),
		EnrolmentId:    bytes.Clone(e.ID),
		ChainPosition:  pos,
		AgentState:     h.State,
		StateReason:    reason,
		AgentTime:      timestamppb.New(h.Now),
		ContinuityHead: bytes.Clone(h.View.ContinuityHead),
		CheckpointSeq:  h.View.CheckpointSeq,
	}
	if h.View.CheckpointSeq > 0 {
		ctx.CheckpointHead = bytes.Clone(h.View.CheckpointHead[:])
	}
	// The host ledger fields: the request's ledger_version, echoed so that a
	// manager can tell a request stripped in transit, and the attestation
	// session, only to a ledger-aware request.
	ctx.LedgerVersionEcho = h.LedgerRequested
	if ledgerAware(h) && attested(h) {
		ctx.AttestationId = bytes.Clone(h.Attestation.Session)
	}
	// Host-scoped fencing: the request's fencing_version, echoed by a host
	// in fencing mode only (a host in identity mode answers as if the
	// request asked for none).
	if FencingMode(h.Record) {
		ctx.FencingVersionEcho = h.FencingRequested
	}
	return ctx, nil
}
