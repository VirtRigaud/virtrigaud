//go:build virtrigaud_dev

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

package hostidentity_test

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"io"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/agent/answer"
	"github.com/projectbeskar/virtrigaud/internal/agent/answersigner"
	"github.com/projectbeskar/virtrigaud/internal/agent/trust/trusttest"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity/hostidentitytest"
)

// answerKeyDER is the DER SubjectPublicKeyInfo of a new ECDSA P-256 key.
func answerKeyDER(t *testing.T) (*ecdsa.PrivateKey, []byte) {
	t.Helper()
	k := hostidentitytest.NewKey(t)
	der, err := x509.MarshalPKIXPublicKey(&k.PublicKey)
	require.NoError(t, err)
	return k, der
}

// A record that binds a host answer key round-trips through its URIs, and
// binds exactly that key: Equal tells two records with different keys, or
// one with and one without, apart.
func TestAnswerKeyRecordRoundTrip(t *testing.T) {
	host := testHostURI(t)
	_, der := answerKeyDER(t)
	rec := testRecord()
	rec.AnswerKey = der
	uris := hostidentity.RequestURIs(host, rec)
	parsed := make([]*url.URL, 0, len(uris))
	for _, s := range uris {
		u, err := url.Parse(s)
		require.NoError(t, err)
		require.Equal(t, s, u.String(), "the URI is canonical")
		parsed = append(parsed, u)
	}
	got, err := hostidentity.RecordFromURIs(parsed, host)
	require.NoError(t, err)
	assert.True(t, got.Equal(rec))
	assert.False(t, got.Equal(testRecord()), "a record without the key is another record")
	_, other := answerKeyDER(t)
	o := rec
	o.AnswerKey = other
	assert.False(t, got.Equal(o), "a record with another key is another record")
	assert.True(t, got.WithoutAnswerKey().Equal(testRecord()))
	pub, ok := got.AnswerPublicKey()
	require.True(t, ok)
	again, err := x509.MarshalPKIXPublicKey(pub)
	require.NoError(t, err)
	assert.Equal(t, der, again)
}

// An answer key URI that is not one canonical P-256 key, or a second one, is
// refused.
func TestAnswerKeyURIRefusals(t *testing.T) {
	host := testHostURI(t)
	td, err := hostidentity.TrustDomainOf(host)
	require.NoError(t, err)
	_, der := answerKeyDER(t)
	_, der2 := answerKeyDER(t)
	p384, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	require.NoError(t, err)
	der384, err := x509.MarshalPKIXPublicKey(&p384.PublicKey)
	require.NoError(t, err)
	base := hostidentity.RequestURIs(host, testRecord())
	for name, extra := range map[string][]string{
		"padded base64url":     {hostidentity.RecordURI(td, hostidentity.RecordKindAnswerKey, base64.URLEncoding.EncodeToString(der))},
		"standard base64":      {hostidentity.RecordURI(td, hostidentity.RecordKindAnswerKey, base64.RawStdEncoding.EncodeToString(append(der, 0xfb, 0xff)))},
		"not a key":            {hostidentity.RecordURI(td, hostidentity.RecordKindAnswerKey, base64.RawURLEncoding.EncodeToString([]byte("nope")))},
		"a P-384 key":          {hostidentity.AnswerKeyURI(td, der384)},
		"two keys":             {hostidentity.AnswerKeyURI(td, der), hostidentity.AnswerKeyURI(td, der2)},
		"the same key twice":   {hostidentity.AnswerKeyURI(td, der), hostidentity.AnswerKeyURI(td, der)},
		"another trust domain": {hostidentity.AnswerKeyURI("other.test", der)},
	} {
		t.Run(name, func(t *testing.T) {
			var parsed []*url.URL
			for _, s := range append(append([]string(nil), base...), extra...) {
				u, err := url.Parse(s)
				require.NoError(t, err)
				parsed = append(parsed, u)
			}
			_, err := hostidentity.RecordFromURIs(parsed, host)
			require.ErrorIs(t, err, hostidentity.ErrRecord)
		})
	}
}

// The manager authorises a request that adds a host answer key to the drawn
// record, and the authorisation carries it; it refuses one whose answer key
// is the request's own key, one without an answer key when it requires one,
// and an issued certificate that drops or changes the key.
func TestAuthoriseAnswerKey(t *testing.T) {
	host := testHostURI(t)
	_, der := answerKeyDER(t)
	rec := testRecord()
	rec.AnswerKey = der
	key := hostidentitytest.NewKey(t)
	csr := hostidentitytest.NewCSR(t, key, hostidentitytest.CSROptions{URIs: hostidentity.RequestURIs(host, rec)})
	p := testPolicy(t)
	p.RequireAnswerKey = true
	auth, err := hostidentity.Authorise(p, goodRequest(csr))
	require.NoError(t, err)
	assert.Equal(t, der, auth.Record.AnswerKey)

	plain := hostidentitytest.NewCSR(t, key, hostidentitytest.CSROptions{URIs: hostidentity.RequestURIs(host, testRecord())})
	_, err = hostidentity.Authorise(p, goodRequest(plain))
	d, ok := hostidentity.AsDenial(err)
	require.True(t, ok)
	assert.Equal(t, hostidentity.ReasonAnswerKey, d.Reason)
	p.RequireAnswerKey = false
	_, err = hostidentity.Authorise(p, goodRequest(plain))
	require.NoError(t, err, "a request without an answer key, where none is required (the transition)")

	own := testRecord()
	own.AnswerKey, err = x509.MarshalPKIXPublicKey(&key.PublicKey)
	require.NoError(t, err)
	same := hostidentitytest.NewCSR(t, key, hostidentitytest.CSROptions{URIs: hostidentity.RequestURIs(host, own)})
	_, err = hostidentity.Authorise(p, goodRequest(same))
	d, ok = hostidentity.AsDenial(err)
	require.True(t, ok)
	assert.Equal(t, hostidentity.ReasonAnswerKey, d.Reason)

	ca := hostidentitytest.NewCA(t)
	roots, err := hostidentity.RootPool(ca.PEM)
	require.NoError(t, err)
	_, err = hostidentity.ValidateIssued(auth, ca.Issue(t, csr, hostidentitytest.IssueOptions{}), roots, time.Now())
	require.NoError(t, err)
	_, other := answerKeyDER(t)
	changed := testRecord()
	changed.AnswerKey = other
	for name, uris := range map[string][]string{
		"the key dropped": hostidentity.RequestURIs(host, testRecord()),
		"another key":     hostidentity.RequestURIs(host, changed),
	} {
		_, err = hostidentity.ValidateIssued(auth, ca.Issue(t, csr, hostidentitytest.IssueOptions{URIs: uris}), roots, time.Now())
		assert.ErrorIs(t, err, hostidentity.ErrIssued, name)
	}
}

// answerKeyFixture is an answer fixture whose host certificate binds a host
// answer key.
func answerKeyFixture(t *testing.T) (*answerFixture, *ecdsa.PrivateKey) {
	t.Helper()
	ak, der := answerKeyDER(t)
	p := trusttest.NewWithRecord(t, func(r *hostidentity.Record) { r.AnswerKey = der })
	block, _ := pem.Decode(p.HostCertPEM)
	pin, err := hostidentity.SPKIPin(&p.HostKey.PublicKey)
	require.NoError(t, err)
	n := make([]byte, 16)
	_, _ = rand.Read(n)
	return &answerFixture{pki: p, cert: block.Bytes, nonce: n, pin: pin}, ak
}

// The manager verifies an answer of an enrolment that binds a host answer key
// under that key only: one signed with the answer key is accepted; one signed
// with the host key (the key TLS uses, the certificate's own) is refused, and
// so is one signed with any other key. An enrolment that binds none keeps
// verifying under the host key.
func TestVerifyAnswerUnderTheAnswerKey(t *testing.T) {
	f, ak := answerKeyFixture(t)
	body, err := proto.MarshalOptions{Deterministic: true}.Marshal(f.opAnswer())
	require.NoError(t, err)
	exp := f.exp(hostidentity.BodyTypeOperationAnswer)

	_, err = hostidentity.VerifyAnswer(signRaw(t, ak, f.cert, hostidentity.BodyTypeOperationAnswer, body), exp)
	require.NoError(t, err, "signed with the answer key")
	_, err = hostidentity.VerifyAnswer(signRaw(t, f.pki.HostKey, f.cert, hostidentity.BodyTypeOperationAnswer, body), exp)
	require.ErrorIs(t, err, hostidentity.ErrAnswer, "signed with the host key")
	_, err = hostidentity.VerifyAnswer(signRaw(t, hostidentitytest.NewKey(t), f.cert, hostidentity.BodyTypeOperationAnswer, body), exp)
	require.ErrorIs(t, err, hostidentity.ErrAnswer, "signed with another key")

	plain := newAnswerFixture(t)
	pb, err := proto.MarshalOptions{Deterministic: true}.Marshal(plain.opAnswer())
	require.NoError(t, err)
	_, err = hostidentity.VerifyAnswer(signRaw(t, plain.pki.HostKey, plain.cert, hostidentity.BodyTypeOperationAnswer, pb),
		plain.exp(hostidentity.BodyTypeOperationAnswer))
	require.NoError(t, err, "an enrolment from before the transition signs with the host key")
}

// The agent signs nothing for an enrolment that binds a host answer key
// unless the signer is a signer of that key: not with the host key, not with
// a message signer of another key; and nothing with a message signer for an
// enrolment that binds none.
func TestAgentSignsWithTheAnswerKeyOnly(t *testing.T) {
	f, ak := answerKeyFixture(t)
	_, err := answer.Sign(f.pki.HostKey, f.cert, f.opAnswer())
	require.ErrorIs(t, err, answer.ErrSign)
	require.ErrorIs(t, err, answer.ErrNoAnswerSigner)
	_, err = answer.Sign(localMessageSigner{hostidentitytest.NewKey(t)}, f.cert, f.opAnswer())
	require.ErrorIs(t, err, answer.ErrNoAnswerSigner)

	blob, err := answer.Sign(localMessageSigner{ak}, f.cert, f.opAnswer())
	require.NoError(t, err)
	_, err = hostidentity.VerifyAnswer(blob, f.exp(hostidentity.BodyTypeOperationAnswer))
	require.NoError(t, err)

	plain := newAnswerFixture(t)
	_, err = answer.Sign(localMessageSigner{plain.pki.HostKey}, plain.cert, plain.opAnswer())
	require.ErrorIs(t, err, answer.ErrSign, "a message signer for an enrolment that binds no answer key")
}

// localMessageSigner is an in-process stand-in for the host answer signer:
// it signs whole answers with key (answersigner.SignAnswer) and refuses
// digests.
type localMessageSigner struct{ key *ecdsa.PrivateKey }

// Public implements crypto.Signer.
func (l localMessageSigner) Public() crypto.PublicKey { return &l.key.PublicKey }

// Sign implements crypto.Signer and refuses.
func (localMessageSigner) Sign(io.Reader, []byte, crypto.SignerOpts) ([]byte, error) {
	return nil, answersigner.ErrDigest
}

// SignMessage signs body of bodyType.
func (l localMessageSigner) SignMessage(bodyType string, body []byte) ([]byte, error) {
	return answersigner.SignAnswer(l.key, bodyType, body)
}
