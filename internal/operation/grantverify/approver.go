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
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"crypto/x509"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// Approver credentials of the regulated recovery profile (development
// builds). An approver of a fencing recovery request signs, with a
// software-backed ECDSA P-256 key, the approval statement of exactly one
// request: the installation, the request's uid, its spec digest, the
// approver's identity digest, the decision "approve", and the request's
// target in fields a host can compare with a grant without the spec (the
// action, the Provider uid, the one host, the VM uid, the binding, whether a
// running VM may be stopped, and notAfter; ApprovalSubject). The key is
// certified for that identity by an approver certificate that a pinned grant
// anchor signs directly: a leaf, not a CA, whose one URI subject alternative
// name is
//
//	spiffe://<trust domain>/virtrigaud/approver/<install>/<identity digest>
//
// with <install> the 32 lower-case hexadecimal characters of the 16-byte
// install_id and <identity digest> the 64 of the approver's identity digest
// (the digest authority log records name people by). The manager counts such
// an approval only when the approval object's sealed Kubernetes identity has
// that digest; a host running the regulated profile verifies the same
// signatures in the host action record of a placement delete
// (CheckRecordApprovals). The certificate's validity bounds the key; the
// manager also refuses revoked certificates.

const (
	// approverPathPrefix starts the path of every approver name.
	approverPathPrefix = "/virtrigaud/approver/"
	// approverStatementDomain starts every approval statement.
	approverStatementDomain = "virtrigaud.io/fencing-recovery-approver-signature/v2\x00"
	// ApproverDecisionApprove is the decision an approval statement signs.
	ApproverDecisionApprove = "approve"
	// MaxApproverCertLifetime is the longest validity span (notAfter minus
	// notBefore) of an approver certificate a verifier accepts.
	MaxApproverCertLifetime = 90 * 24 * time.Hour
	// MaxApproverCertificateBytes bounds an approver certificate's DER.
	MaxApproverCertificateBytes = 4096
	// MaxApproverSignatureBytes bounds an approver signature (an ASN.1
	// ECDSA P-256 signature is at most 72 bytes).
	MaxApproverSignatureBytes = 80
	// identityDigestLen is the length of an identity digest.
	identityDigestLen = sha256.Size
)

// RegulatedRecordApprovers is how many distinct approvers besides the
// requester a host running the regulated recovery profile requires in the
// host action record of an administrative action: two for a placement
// delete (it removes a VM's disks and may stop the VM); 0 (no host check)
// for every other action.
func RegulatedRecordApprovers(action string) int {
	if action == AdminActionPlacementDelete {
		return 2
	}
	return 0
}

// errApprover is wrapped by every approver credential error.
var errApprover = errors.New("approver credential refused")

// ApproverURI returns the URI subject alternative name of an approver
// certificate for identityDigest (32 bytes) in installID's trustDomain.
func ApproverURI(trustDomain string, installID, identityDigest []byte) (*url.URL, error) {
	if err := validTrustDomain(trustDomain); err != nil {
		return nil, err
	}
	if len(installID) != IDLen || len(identityDigest) != identityDigestLen {
		return nil, fmt.Errorf("%w: an approver name needs a %d-byte install id and a %d-byte identity digest", errApprover, IDLen,
			identityDigestLen)
	}
	return &url.URL{Scheme: spiffeScheme, Host: trustDomain,
		Path: approverPathPrefix + hex.EncodeToString(installID) + "/" + hex.EncodeToString(identityDigest)}, nil
}

// ApprovalSubject is what an approval statement approves: the request (uid
// and spec digest) and, so that a host which cannot open the spec digest
// can still compare them with a grant and its record, the request's target.
// Fields that do not apply to the action are empty.
type ApprovalSubject struct {
	// RequestUID and SpecDigest (32 bytes) name the request.
	RequestUID string
	SpecDigest []byte
	// Action is the request's action.
	Action string
	// ProviderUID is the target Provider's uid.
	ProviderUID string
	// Host is the request's one host, when it names exactly one.
	Host string
	// VMUID and BindingID are the VM uid and the 16-byte binding the
	// action names (placement_delete; an operation action of a gone VM).
	VMUID     string
	BindingID []byte
	// AllowRunning is set when the request lets the host stop a running VM
	// (placement_delete whenRunning: Stop).
	AllowRunning bool
	// NotAfter is the request's notAfter in Unix seconds.
	NotAfter int64
}

// ApproverStatement is the approval statement of s an approver with
// identityDigest signs (its SHA-256 digest is what the signature covers):
// the domain separator; the 16-byte install id; the request uid; the 32-byte
// spec digest; the 32-byte identity digest; the action, the Provider uid,
// the host, the VM uid and the binding; one byte 1 or 0 for AllowRunning;
// NotAfter as an 8-byte big-endian two's-complement number; and the decision
// "approve". Every variable-length field is preceded by its length in bytes
// as a 4-byte big-endian number.
func ApproverStatement(installID []byte, s ApprovalSubject, identityDigest []byte) []byte {
	var b bytes.Buffer
	field := func(p []byte) {
		var n [4]byte
		binary.BigEndian.PutUint32(n[:], uint32(len(p))) // #nosec G115 -- Kubernetes names and uids, bounded far below 2^32
		b.Write(n[:])
		b.Write(p)
	}
	b.WriteString(approverStatementDomain)
	b.Write(installID)
	field([]byte(s.RequestUID))
	b.Write(s.SpecDigest)
	b.Write(identityDigest)
	if mutationOff(guardApproverTarget) {
		b.WriteString(ApproverDecisionApprove)
		return b.Bytes()
	}
	for _, f := range []string{s.Action, s.ProviderUID, s.Host, s.VMUID} {
		field([]byte(f))
	}
	field(s.BindingID)
	if s.AllowRunning {
		b.WriteByte(1)
	} else {
		b.WriteByte(0)
	}
	var t [8]byte
	binary.BigEndian.PutUint64(t[:], uint64(s.NotAfter)) // #nosec G115 -- a two's-complement encoding of the time
	b.Write(t[:])
	b.WriteString(ApproverDecisionApprove)
	return b.Bytes()
}

// ApproverCredential is a verified approver certificate.
type ApproverCredential struct {
	// Certificate is the parsed certificate.
	Certificate *x509.Certificate
	// IdentityDigest is the 32-byte identity digest the certificate names.
	IdentityDigest []byte
	// KeyDigest is the SHA-256 digest of the certificate's public key
	// (SubjectPublicKeyInfo): two certificates of one key are one approver.
	KeyDigest []byte
}

// VerifyApproverCertificate verifies der as an approver certificate of
// installID in trustDomain at now: at most MaxApproverCertificateBytes, a
// leaf (basic constraints valid, not a CA) whose key usage is digital
// signature only, with an ECDSA P-256 key, valid at now for at most
// MaxApproverCertLifetime, signed directly by one of anchors (no
// intermediate), carrying exactly one subject alternative name, the approver
// URI of this install and trust domain.
func VerifyApproverCertificate(der []byte, anchors *x509.CertPool, trustDomain string, installID []byte,
	now time.Time) (*ApproverCredential, error) {
	if len(der) == 0 || len(der) > MaxApproverCertificateBytes {
		return nil, fmt.Errorf("%w: the certificate is missing or larger than %d bytes", errApprover, MaxApproverCertificateBytes)
	}
	if anchors == nil || now.IsZero() {
		return nil, fmt.Errorf("%w: no anchor or no trustworthy time to verify it at", errApprover)
	}
	c, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, fmt.Errorf("%w: the certificate does not parse", errApprover)
	}
	if mutationOff(guardApproverCertProfile) {
		return approverCredentialOf(c, trustDomain, installID)
	}
	switch {
	case !c.BasicConstraintsValid || c.IsCA:
		return nil, fmt.Errorf("%w: the certificate is not a leaf", errApprover)
	case c.KeyUsage != x509.KeyUsageDigitalSignature:
		return nil, fmt.Errorf("%w: the certificate's key usage is not digital signature only", errApprover)
	case !isP256(c.PublicKey):
		return nil, fmt.Errorf("%w: the certificate's key is not ECDSA P-256", errApprover)
	case c.NotAfter.Sub(c.NotBefore) > MaxApproverCertLifetime:
		return nil, fmt.Errorf("%w: the certificate is valid for longer than %s", errApprover, MaxApproverCertLifetime)
	}
	chains, err := c.Verify(x509.VerifyOptions{Roots: anchors, CurrentTime: now, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}})
	if err != nil {
		return nil, fmt.Errorf("%w: the certificate does not verify to a pinned anchor at %s (expired, not yet valid or "+
			"another anchor)", errApprover, now.UTC().Format(time.RFC3339))
	}
	for _, ch := range chains {
		if len(ch) != 2 {
			return nil, fmt.Errorf("%w: the certificate is not signed directly by a pinned anchor", errApprover)
		}
	}
	return approverCredentialOf(c, trustDomain, installID)
}

// approverCredentialOf reads the approver name of c.
func approverCredentialOf(c *x509.Certificate, trustDomain string, installID []byte) (*ApproverCredential, error) {
	if len(c.DNSNames) != 0 || len(c.EmailAddresses) != 0 || len(c.IPAddresses) != 0 || len(c.URIs) != 1 {
		return nil, fmt.Errorf("%w: the certificate does not carry exactly one URI subject alternative name", errApprover)
	}
	id, err := parseApproverURI(c.URIs[0], trustDomain, installID)
	if err != nil {
		return nil, err
	}
	kd := sha256.Sum256(c.RawSubjectPublicKeyInfo)
	return &ApproverCredential{Certificate: c, IdentityDigest: id, KeyDigest: kd[:]}, nil
}

// parseApproverURI returns the identity digest u names, which must be the
// canonical approver name of installID in trustDomain.
func parseApproverURI(u *url.URL, trustDomain string, installID []byte) ([]byte, error) {
	if u == nil || u.Scheme != spiffeScheme || u.Host != trustDomain {
		return nil, fmt.Errorf("%w: the certificate names no approver of this trust domain", errApprover)
	}
	rest, ok := strings.CutPrefix(u.Path, approverPathPrefix)
	if !ok {
		return nil, fmt.Errorf("%w: the certificate's name is not an approver name", errApprover)
	}
	install, digest, ok := strings.Cut(rest, "/")
	if !ok || len(digest) != 2*identityDigestLen || strings.ToLower(digest) != digest {
		return nil, fmt.Errorf("%w: the approver name's identity digest is not %d lower-case hexadecimal characters", errApprover,
			2*identityDigestLen)
	}
	id, err := hex.DecodeString(digest)
	if err != nil {
		return nil, fmt.Errorf("%w: the approver name's identity digest is not hexadecimal", errApprover)
	}
	canonical, err := ApproverURI(trustDomain, installID, id)
	if err != nil || canonical.String() != u.String() || install != hex.EncodeToString(installID) {
		return nil, fmt.Errorf("%w: the approver name is not this installation's canonical name", errApprover)
	}
	return id, nil
}

// VerifyApproverSignature verifies sig, a low-S ASN.1 ECDSA P-256 signature
// by cred's key, over the SHA-256 of the approval statement of s for cred's
// identity digest in installID.
func VerifyApproverSignature(cred *ApproverCredential, sig, installID []byte, s ApprovalSubject) error {
	if cred == nil || len(sig) == 0 || len(sig) > MaxApproverSignatureBytes {
		return fmt.Errorf("%w: the signature is missing or larger than %d bytes", errApprover, MaxApproverSignatureBytes)
	}
	if mutationOff(guardApproverSignature) {
		return nil
	}
	pub, ok := cred.Certificate.PublicKey.(*ecdsa.PublicKey)
	if !ok || pub.Curve != elliptic.P256() {
		return fmt.Errorf("%w: the certificate's key is not ECDSA P-256", errApprover)
	}
	d := sha256.Sum256(ApproverStatement(installID, s, cred.IdentityDigest))
	if !IsLowS(sig, pub.Curve) || !ecdsa.VerifyASN1(pub, d[:], sig) {
		return fmt.Errorf("%w: the signature does not verify over this request and its target", errApprover)
	}
	return nil
}

// RuleAdminApprovals is the rule of a placement delete whose host action
// record does not prove the regulated profile's approvals
// (GRANT_UNAUTHENTICATED).
const RuleAdminApprovals Rule = "admin_approvals"

// CheckRecordApprovals checks, for a host running the regulated recovery
// profile, the approver list as of a host action record of the request and
// target s: the requester's entry first (the request's own uid and spec
// digest, a 32-byte identity digest, no certificate or signature), then
// entries each with an approver certificate that VerifyApproverCertificate
// accepts at now and whose identity digest is the entry's, and a signature
// over s that VerifyApproverSignature accepts; no two entries name one
// identity digest or one key, and at least need approver entries besides
// the requester's verify. s must be built from the grant and the record the
// host acts on, never from the approver list.
func CheckRecordApprovals(as []*providerv1.EALApproval, need int, s ApprovalSubject, installID []byte,
	anchors *x509.CertPool, trustDomain string, now time.Time) *Refusal {
	requestUID, specDigest := s.RequestUID, s.SpecDigest
	if len(as) == 0 || as[0].GetApprovalUid() != requestUID || !bytes.Equal(as[0].GetApprovalDigest(), specDigest) ||
		len(as[0].GetIdentityDigest()) != identityDigestLen || len(as[0].GetApproverCertificate()) != 0 ||
		len(as[0].GetApproverSignature()) != 0 {
		return unauthenticated(RuleAdminApprovals, "the record's approver list does not start with the requester")
	}
	people := map[string]bool{string(as[0].GetIdentityDigest()): true}
	keys := map[string]bool{}
	verified := 0
	for i, a := range as[1:] {
		if a.GetApprovalUid() == "" || len(a.GetApprovalDigest()) != sha256.Size {
			return unauthenticated(RuleAdminApprovals, "approval %d names no approval object", i+1)
		}
		cred, err := VerifyApproverCertificate(a.GetApproverCertificate(), anchors, trustDomain, installID, now)
		if err != nil {
			return unauthenticated(RuleAdminApprovals, "approval %d: %v", i+1, err)
		}
		if !bytes.Equal(cred.IdentityDigest, a.GetIdentityDigest()) && !mutationOff(guardApproverIdentityBinding) {
			return unauthenticated(RuleAdminApprovals, "approval %d's certificate names another identity than the entry", i+1)
		}
		if err := VerifyApproverSignature(cred, a.GetApproverSignature(), installID, s); err != nil {
			return unauthenticated(RuleAdminApprovals, "approval %d: %v", i+1, err)
		}
		if !mutationOff(guardApproverDistinct) {
			if people[string(cred.IdentityDigest)] || keys[string(cred.KeyDigest)] {
				return unauthenticated(RuleAdminApprovals, "approval %d is by the requester or an approver already listed", i+1)
			}
		}
		people[string(cred.IdentityDigest)], keys[string(cred.KeyDigest)] = true, true
		verified++
	}
	if verified < need && !mutationOff(guardApproverCount) {
		return unauthenticated(RuleAdminApprovals, "the record proves %d of %d approvals", verified, need)
	}
	return nil
}
