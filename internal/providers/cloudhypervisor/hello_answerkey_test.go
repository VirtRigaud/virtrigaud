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

package cloudhypervisor

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/x509"
	"encoding/pem"
	"io"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/projectbeskar/virtrigaud/internal/agent/answer"
	"github.com/projectbeskar/virtrigaud/internal/agent/answersigner"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity/hostidentitytest"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// answerKeySigner signs whole answers with key, as the host answer signer
// does.
type answerKeySigner struct{ key *ecdsa.PrivateKey }

func (a answerKeySigner) Public() crypto.PublicKey { return &a.key.PublicKey }
func (answerKeySigner) Sign(io.Reader, []byte, crypto.SignerOpts) ([]byte, error) {
	return nil, answersigner.ErrDigest
}
func (a answerKeySigner) SignMessage(bodyType string, body []byte) ([]byte, error) {
	return answersigner.SignAnswer(a.key, bodyType, body)
}

// hostCertWithAnswerKey issues a host certificate for host whose record
// binds answerDER.
func hostCertWithAnswerKey(t *testing.T, ca *hostidentitytest.CA, host string, key *ecdsa.PrivateKey, answerDER []byte) *x509.Certificate {
	t.Helper()
	uri, err := hostidentity.HostURI(testTrustDomain, testHostNS, host)
	require.NoError(t, err)
	rec := hostidentity.Record{EnrolmentID: make([]byte, hostidentity.IDLen), ProviderUID: testProviderUID,
		InstallID: make([]byte, hostidentity.IDLen), Mode: hostidentity.ModeIdentity, AnswerKey: answerDER}
	rec.EnrolmentID[0], rec.InstallID[0] = 1, 2
	csr := hostidentitytest.NewCSR(t, key, hostidentitytest.CSROptions{URIs: hostidentity.RequestURIs(uri, rec)})
	block, _ := pem.Decode(ca.Issue(t, csr, hostidentitytest.IssueOptions{}))
	require.NotNil(t, block)
	c, err := x509.ParseCertificate(block.Bytes)
	require.NoError(t, err)
	return c
}

// A Hello answer of a host whose certificate binds a host answer key is
// verified under the answer key only: signed by the answer signer it
// passes; signed with the certificate's key (the key TLS uses) it is
// refused; a certificate whose answer key is its own key is refused; a host
// without an answer key keeps verifying under its certificate's key.
func TestVerifyHostAnswer_AnswerKey(t *testing.T) {
	p := newPKI(t)
	nonce := make([]byte, 16)
	nonce[0] = 9
	ha := &providerv1.HostAnswer{Context: &providerv1.AnswerContext{Nonce: nonce, HostId: "host-a"}}

	hostKey, ak := hostidentitytest.NewKey(t), hostidentitytest.NewKey(t)
	der, err := x509.MarshalPKIXPublicKey(&ak.PublicKey)
	require.NoError(t, err)
	leaf := hostCertWithAnswerKey(t, p.ca, "host-a", hostKey, der)

	blob, err := answer.Sign(answerKeySigner{ak}, leaf.Raw, ha)
	require.NoError(t, err)
	_, err = verifyHostAnswer(blob, leaf, nonce, "host-a")
	require.NoError(t, err, "signed by the answer key")

	// The same answer signed with the certificate's key, bypassing the
	// agent's own refusal.
	byHostKey, err := answer.Sign(hostKey, hostCert(t, p.ca, "host-a", testProviderUID, hostKey).Raw, ha)
	require.NoError(t, err)
	byHostKey.SignerCertificate = leaf.Raw
	_, err = verifyHostAnswer(byHostKey, leaf, nonce, "host-a")
	require.Error(t, err, "signed with the certificate's key")

	ownDER, err := x509.MarshalPKIXPublicKey(&hostKey.PublicKey)
	require.NoError(t, err)
	self := hostCertWithAnswerKey(t, p.ca, "host-a", hostKey, ownDER)
	byHostKey.SignerCertificate = self.Raw
	_, err = verifyHostAnswer(byHostKey, self, nonce, "host-a")
	require.Error(t, err, "an answer key that is the certificate's own key")

	plain := hostCert(t, p.ca, "host-a", testProviderUID, hostKey)
	pb, err := answer.Sign(hostKey, plain.Raw, ha)
	require.NoError(t, err)
	_, err = verifyHostAnswer(pb, plain, nonce, "host-a")
	require.NoError(t, err, "a host without an answer key")
}
