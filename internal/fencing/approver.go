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
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	infrav1alpha1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1alpha1"
	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
)

// The regulated profile's approver signatures (development builds). An
// approval counts there only when it carries an approver signature: a
// software-backed ECDSA P-256 key, certified for the approval's sealed
// Kubernetes identity by an approver certificate that a grant anchor (the
// anchor every host pins) signs directly, signs the approval statement of
// the request's uid and spec digest (grantverify.ApproverStatement). The
// manager verifies it on every evaluation, the consumption's included,
// against the anchors, the certificate's validity at the manager's clock
// and the revocation list; the request_consumed record and, for a placement
// delete, the host action record the host verifies carry the certificate
// and the signature (see docs/fencing-recovery-requests.md).

// ApproverRevocations reads the revoked approver credentials.
type ApproverRevocations interface {
	// Revoked returns the revoked credentials: SHA-256 digests (lower-case
	// hex) of approver certificates' signed content (RawTBSCertificate, not
	// the DER, which an anchor's signature does not make unique) or of their
	// public keys (SubjectPublicKeyInfo). An error means the list could not be read;
	// no approval counts then.
	Revoked(ctx context.Context) (map[string]bool, error)
}

// ApproverVerifier verifies the regulated profile's approver signatures.
type ApproverVerifier struct {
	// Anchors are the grant anchors approver certificates must be signed
	// by directly (the operation signer's anchors, which hosts pin).
	Anchors []*x509.Certificate
	// TrustDomain is the installation's SPIFFE trust domain approver
	// certificates name.
	TrustDomain string
	// Revocations reads the revocation list on every evaluation.
	Revocations ApproverRevocations
}

// approverState is what one evaluation verifies approvals with: the
// verifier's anchors and the revocation list read once for the evaluation,
// or why no approval can be verified.
type approverState struct {
	pool        *x509.CertPool
	trustDomain string
	revoked     map[string]bool
	unavailable string
	// keys are the key digests of the approvals counted so far.
	keys map[string]bool
}

// approverStateOf reads what an evaluation verifies approvals with. Any
// missing piece (no verifier, no anchor, no trust domain, an unreadable
// revocation list) leaves the state unavailable: no approval counts.
func (r *RecoveryReconciler) approverStateOf(ctx context.Context) *approverState {
	st := &approverState{keys: map[string]bool{}}
	v := r.Approvers
	switch {
	case v == nil || len(v.Anchors) == 0 || v.TrustDomain == "" || v.Revocations == nil:
		st.unavailable = "no approver anchor, trust domain or revocation list is configured"
		return st
	}
	revoked, err := v.Revocations.Revoked(ctx)
	if err != nil && !mutationOff(guardApproverRevocationsRequired) {
		st.unavailable = "the approver revocation list cannot be read"
		return st
	}
	st.pool = x509.NewCertPool()
	for _, a := range v.Anchors {
		if a != nil {
			st.pool.AddCert(a)
		}
	}
	st.trustDomain, st.revoked = v.TrustDomain, revoked
	return st
}

// approverProblem says why approval a (decision approve) does not carry a
// valid approver signature for e's request (empty: it does), and returns
// the key digest that signed it.
func (e *evaluation) approverProblem(a *infrav1alpha1.FencingRecoveryApproval, digest string) (string, string) {
	return approverProblemOf(e.approvers, e.r.InstallID, e.fr, a, digest, e.now)
}

// approverProblemOf is approverProblem with st, for the request fr of
// installID at now.
func approverProblemOf(st *approverState, installID []byte, fr *infrav1alpha1.FencingRecoveryRequest,
	a *infrav1alpha1.FencingRecoveryApproval, digest string, now time.Time) (string, string) {
	if st == nil || st.unavailable != "" {
		why := "no approver verifier"
		if st != nil {
			why = st.unavailable
		}
		return "approver identity evidence is unavailable (" + why + "); no approval counts in the regulated profile", ""
	}
	sig := a.Spec.ApproverSignature
	if sig == nil || len(sig.Certificate) == 0 {
		return "the approval carries no approver signature and certificate (required in the regulated profile)", ""
	}
	certDigest := sha256.Sum256(sig.Certificate)
	if sig.KeyID != hex.EncodeToString(certDigest[:]) {
		return "the approver signature's keyID is not the SHA-256 digest of its certificate", ""
	}
	cred, err := grantverify.VerifyApproverCertificate(sig.Certificate, st.pool, st.trustDomain, installID, now)
	if err != nil {
		return "the approver certificate does not verify: " + err.Error(), ""
	}
	keyDigest := hex.EncodeToString(cred.KeyDigest)
	// Revocation names the certificate by its signed content
	// (RawTBSCertificate), never by its DER: an anchor signature (r, s)
	// verifies as (r, n-s) too, so one certificate has two DER encodings.
	tbs := sha256.Sum256(cred.Certificate.RawTBSCertificate)
	if (st.revoked[hex.EncodeToString(tbs[:])] || st.revoked[keyDigest]) && !mutationOff(guardApproverRevoked) {
		return "the approver certificate or its key is revoked", ""
	}
	id := IdentityDigest(installID, a.Spec.Approver.Username, a.Spec.Approver.UID)
	if hex.EncodeToString(cred.IdentityDigest) != id && !mutationOff(guardApproverCertIdentity) {
		return "the approver certificate is not for the approval's sealed identity", ""
	}
	subject, err := ApprovalSubjectOf(fr, digest)
	if err != nil {
		return "the request's approval subject cannot be built: " + err.Error(), ""
	}
	if err := grantverify.VerifyApproverSignature(cred, sig.Signature, installID, subject); err != nil {
		return "the approver signature does not verify over this request's uid, spec digest and target", ""
	}
	if st.keys[keyDigest] && !mutationOff(guardApproverKeyDistinct) {
		return "the approver key has already approved this request", ""
	}
	return "", keyDigest
}

// ApproverChecker verifies approver signatures as the manager does, without
// the revocation list (which the manager reads): for the ceremony
// principal's independent check of an approved request.
type ApproverChecker struct {
	st        *approverState
	installID []byte
}

// NewApproverChecker returns a checker under anchors for trustDomain and
// installID. Each request needs its own checker (it remembers the keys that
// approved).
func NewApproverChecker(anchors []*x509.Certificate, trustDomain string, installID []byte) *ApproverChecker {
	st := &approverState{keys: map[string]bool{}, trustDomain: trustDomain, revoked: map[string]bool{}, pool: x509.NewCertPool()}
	for _, a := range anchors {
		if a != nil {
			st.pool.AddCert(a)
		}
	}
	if len(anchors) == 0 || trustDomain == "" {
		st.unavailable = "no approver anchor or trust domain"
	}
	return &ApproverChecker{st: st, installID: bytes.Clone(installID)}
}

// Check says why approval a (decision approve) of fr, whose spec digest is
// digest, carries no valid approver signature at now (empty: it does, and
// its key now counts as used for fr).
func (c *ApproverChecker) Check(fr *infrav1alpha1.FencingRecoveryRequest, a *infrav1alpha1.FencingRecoveryApproval, digest string,
	now time.Time) string {
	reason, key := approverProblemOf(c.st, c.installID, fr, a, digest, now)
	if reason == "" {
		c.st.keys[key] = true
	}
	return reason
}

// ApprovalSubjectOf is what an approval of fr, whose spec digest is digest
// (hex), signs: the request's uid and spec digest and its target as the
// spec names it (the action, the Provider uid, the one host when it names
// exactly one, the VM uid and binding of a placement_delete or of an
// operation action that names them, whenRunning: Stop, and notAfter in
// Unix seconds). A host compares the same fields with the grant it acts on.
func ApprovalSubjectOf(fr *infrav1alpha1.FencingRecoveryRequest, digest string) (grantverify.ApprovalSubject, error) {
	spec, err := hex.DecodeString(digest)
	if err != nil || len(spec) != sha256.Size {
		return grantverify.ApprovalSubject{}, errors.New("the spec digest is not 64 hexadecimal characters")
	}
	s := grantverify.ApprovalSubject{RequestUID: string(fr.UID), SpecDigest: spec, Action: string(fr.Spec.Action),
		ProviderUID: fr.Spec.ProviderUID, NotAfter: fr.Spec.NotAfter.Unix()}
	if len(fr.Spec.Hosts) == 1 {
		s.Host = fr.Spec.Hosts[0]
	}
	vm, binding := "", ""
	if p := fr.Spec.Parameters; p != nil {
		switch {
		case p.PlacementDelete != nil:
			vm, binding, s.AllowRunning = p.PlacementDelete.VM.UID, p.PlacementDelete.BindingID, p.PlacementDelete.Stop()
		case p.Operation != nil:
			vm, binding = p.Operation.VM.UID, p.Operation.BindingID
		}
	}
	s.VMUID = vm
	if binding != "" {
		if s.BindingID, err = hex.DecodeString(binding); err != nil {
			return grantverify.ApprovalSubject{}, errors.New("the binding is not hexadecimal")
		}
	}
	return s, nil
}

// SignApproval returns the approver signature of an approval of fr, by key,
// certified by certDER for the approver's identity in installID, over fr's
// uid, the spec digest of the spec given (which the approver read) and its
// target (ApprovalSubjectOf). The signature is in low-S form. It is the
// development and test tool's half of the regulated profile; the key is
// software-backed.
func SignApproval(key *ecdsa.PrivateKey, certDER, installID []byte, fr *infrav1alpha1.FencingRecoveryRequest) (*infrav1alpha1.RecoveryApproverSignature, error) {
	if key == nil || key.Curve != elliptic.P256() {
		return nil, errors.New("sign an approval: the key is not ECDSA P-256")
	}
	c, err := x509.ParseCertificate(certDER)
	if err != nil {
		return nil, errors.New("sign an approval: the certificate does not parse")
	}
	pub, ok := c.PublicKey.(*ecdsa.PublicKey)
	if !ok || !pub.Equal(&key.PublicKey) {
		return nil, errors.New("sign an approval: the certificate is not for the key")
	}
	if len(c.URIs) != 1 {
		return nil, errors.New("sign an approval: the certificate names no approver")
	}
	idHex := c.URIs[0].Path[strings.LastIndex(c.URIs[0].Path, "/")+1:]
	id, err := hex.DecodeString(idHex)
	if err != nil || len(id) != sha256.Size {
		return nil, errors.New("sign an approval: the certificate names no identity digest")
	}
	if fr == nil || fr.UID == "" {
		return nil, errors.New("sign an approval: no request uid")
	}
	digest, err := SpecDigest(fr.Spec)
	if err != nil {
		return nil, fmt.Errorf("sign an approval: %w", err)
	}
	subject, err := ApprovalSubjectOf(fr, digest)
	if err != nil {
		return nil, fmt.Errorf("sign an approval: %w", err)
	}
	d := sha256.Sum256(grantverify.ApproverStatement(installID, subject, id))
	raw, err := ecdsa.SignASN1(rand.Reader, key, d[:])
	if err != nil {
		return nil, fmt.Errorf("sign an approval: %w", err)
	}
	sig, err := grantverify.NormalizeLowS(raw, elliptic.P256())
	if err != nil {
		return nil, fmt.Errorf("sign an approval: %w", err)
	}
	cd := sha256.Sum256(certDER)
	return &infrav1alpha1.RecoveryApproverSignature{KeyID: hex.EncodeToString(cd[:]), Signature: sig, Certificate: bytes.Clone(certDER)}, nil
}

// FileApproverRevocations reads the revocation list from a file (for
// example a mounted ConfigMap) on every call: one SHA-256 digest (64
// lower-case hexadecimal characters) per line, of an approver certificate's
// to-be-signed content (RawTBSCertificate) or of its public key
// (SubjectPublicKeyInfo); blank lines and lines starting with '#' are
// ignored. A file that cannot be read, or a line that is not a digest, is
// an error (no approval counts then).
type FileApproverRevocations struct {
	// Path is the file.
	Path string
}

// maxRevocationFileBytes bounds the revocation list.
const maxRevocationFileBytes = 1 << 20

// Revoked implements ApproverRevocations.
func (f FileApproverRevocations) Revoked(context.Context) (map[string]bool, error) {
	st, err := os.Stat(f.Path)
	if err != nil {
		return nil, fmt.Errorf("read the approver revocation list: %w", err)
	}
	if !st.Mode().IsRegular() || st.Size() > maxRevocationFileBytes {
		return nil, errors.New("the approver revocation list is not a regular file of at most 1 MiB")
	}
	b, err := os.ReadFile(f.Path)
	if err != nil {
		return nil, fmt.Errorf("read the approver revocation list: %w", err)
	}
	return ParseApproverRevocations(b)
}

// ParseApproverRevocations parses a revocation list (see
// FileApproverRevocations).
func ParseApproverRevocations(b []byte) (map[string]bool, error) {
	out := map[string]bool{}
	sc := bufio.NewScanner(bytes.NewReader(b))
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		d, err := hex.DecodeString(line)
		if err != nil || len(d) != sha256.Size || strings.ToLower(line) != line {
			return nil, fmt.Errorf("the approver revocation list's line %d is not 64 lower-case hexadecimal characters", n)
		}
		out[line] = true
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("read the approver revocation list: %w", err)
	}
	return out, nil
}
