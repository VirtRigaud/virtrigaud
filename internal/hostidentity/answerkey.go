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

package hostidentity

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
)

// The host answer key (development builds only). An enrolment record may
// bind a host answer key: an ECDSA P-256 key, other than the certificate's
// own, held by the host answer signer, a process that never terminates TLS.
// Its DER SubjectPublicKeyInfo is carried in the record's URI
//
//	spiffe://<trust domain>/virtrigaud/record/answerkey/<base64url, unpadded>
//
// so the CA signs the binding together with the rest of the record and
// anyone holding the certificate can read it offline. Every host-signed
// message of an enrolment whose record binds an answer key (the answers, the
// operation receipts, the renewal requests) is verified under the answer key
// and never under the certificate's key, so the TLS stack's signing path
// cannot produce one; a renewal must keep the record, and so the key.

// RecordKindAnswerKey names the host answer key URI.
const RecordKindAnswerKey = "answerkey"

// maxAnswerKeyDERBytes bounds the DER SubjectPublicKeyInfo of an answer key
// (an ECDSA P-256 key's is 91 bytes).
const maxAnswerKeyDERBytes = 128

// ErrAnswerKey is wrapped by every refused host answer key.
var ErrAnswerKey = errors.New("host answer key refused")

// ParseAnswerKey parses the DER SubjectPublicKeyInfo of a host answer key:
// an ECDSA P-256 public key in its one canonical encoding.
func ParseAnswerKey(der []byte) (*ecdsa.PublicKey, error) {
	if len(der) == 0 || len(der) > maxAnswerKeyDERBytes {
		return nil, fmt.Errorf("%w: %d bytes", ErrAnswerKey, len(der))
	}
	pk, err := x509.ParsePKIXPublicKey(der)
	if err != nil {
		return nil, fmt.Errorf("%w: it does not decode", ErrAnswerKey)
	}
	pub, ok := pk.(*ecdsa.PublicKey)
	if !ok || pub.Curve != elliptic.P256() {
		return nil, fmt.Errorf("%w: it is not ECDSA P-256", ErrAnswerKey)
	}
	again, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil || !bytes.Equal(again, der) {
		return nil, fmt.Errorf("%w: it is not in its canonical encoding", ErrAnswerKey)
	}
	return pub, nil
}

// EncodeAnswerKey returns the DER SubjectPublicKeyInfo of pub, which must be
// an ECDSA P-256 public key.
func EncodeAnswerKey(pub any) ([]byte, error) {
	k, ok := pub.(*ecdsa.PublicKey)
	if !ok || k.Curve != elliptic.P256() {
		return nil, fmt.Errorf("%w: it is not ECDSA P-256", ErrAnswerKey)
	}
	der, err := x509.MarshalPKIXPublicKey(k)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrAnswerKey, err)
	}
	return der, nil
}

// AnswerKeyValue is the value of the answer key URI for der: unpadded
// base64url.
func AnswerKeyValue(der []byte) string { return base64.RawURLEncoding.EncodeToString(der) }

// AnswerKeyURI returns the host answer key URI of der under the trust
// domain.
func AnswerKeyURI(trustDomain string, der []byte) string {
	return RecordURI(trustDomain, RecordKindAnswerKey, AnswerKeyValue(der))
}

// IsAnswerKeyURI reports whether s is a host answer key URI under the host
// URI's trust domain.
func IsAnswerKeyURI(s, hostURI string) bool {
	td, err := TrustDomainOf(hostURI)
	if err != nil {
		return false
	}
	prefix := RecordURI(td, RecordKindAnswerKey, "")
	return len(s) > len(prefix) && s[:len(prefix)] == prefix
}

// decodeAnswerKeyValue decodes the value of an answer key URI: unpadded
// base64url (one spelling per key) of a valid answer key.
func decodeAnswerKeyValue(v string) ([]byte, error) {
	der, err := base64.RawURLEncoding.Strict().DecodeString(v)
	if err != nil || AnswerKeyValue(der) != v {
		return nil, fmt.Errorf("%w: not unpadded base64url", ErrAnswerKey)
	}
	if _, err := ParseAnswerKey(der); err != nil {
		return nil, err
	}
	return der, nil
}

// AnswerPublicKey returns the host answer key the record binds, and false
// when it binds none.
func (r Record) AnswerPublicKey() (*ecdsa.PublicKey, bool) {
	if r.AnswerKey == nil {
		return nil, false
	}
	pub, err := ParseAnswerKey(r.AnswerKey)
	if err != nil {
		return nil, false
	}
	return pub, true
}

// WithoutAnswerKey returns a copy of the record that binds no answer key:
// the part of the record the manager draws.
func (r Record) WithoutAnswerKey() Record {
	r.AnswerKey = nil
	return r
}

// answerVerificationKey returns the key every host-signed message of rec's
// enrolment is verified under: its answer key when it binds one (then
// never leaf, the certificate's key), else leaf.
func answerVerificationKey(rec Record, leaf *ecdsa.PublicKey) (*ecdsa.PublicKey, error) {
	if rec.AnswerKey == nil {
		return leaf, nil
	}
	pub, ok := rec.AnswerPublicKey()
	if !ok {
		return nil, fmt.Errorf("%w: the record's answer key does not parse", ErrAnswerKey)
	}
	if pub.Equal(leaf) {
		return nil, fmt.Errorf("%w: the answer key is the certificate's own key", ErrAnswerKey)
	}
	return pub, nil
}

// AnswerKeyOfCertificate returns the host answer key a certificate's
// enrolment record binds (its answer key URI, under any trust domain), and
// false when it carries none. Two answer key URIs, or one that does not
// decode, are an error. A release build finds none (AnswerKeysCompiled).
func AnswerKeyOfCertificate(leaf *x509.Certificate) ([]byte, bool, error) {
	if leaf == nil || !AnswerKeysCompiled {
		return nil, false, nil
	}
	var found []byte
	for _, u := range leaf.URIs {
		if u == nil || u.Scheme != hostURIScheme {
			continue
		}
		v, ok := strings.CutPrefix(u.Path, RecordPathPrefix+RecordKindAnswerKey+"/")
		if !ok {
			continue
		}
		if found != nil {
			return nil, false, fmt.Errorf("%w: two answer key URIs", ErrAnswerKey)
		}
		der, err := decodeAnswerKeyValue(v)
		if err != nil {
			return nil, false, err
		}
		found = der
	}
	return found, found != nil, nil
}
