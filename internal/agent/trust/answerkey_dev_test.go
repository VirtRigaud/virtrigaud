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

package trust_test

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/projectbeskar/virtrigaud/internal/agent/trust"
	"github.com/projectbeskar/virtrigaud/internal/agent/trust/trusttest"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity/hostidentitytest"
)

// keyMessageSigner is a message signer of key (its signatures are not
// checked here).
type keyMessageSigner struct{ key *ecdsa.PrivateKey }

func (k keyMessageSigner) Public() crypto.PublicKey { return &k.key.PublicKey }
func (keyMessageSigner) Sign(io.Reader, []byte, crypto.SignerOpts) ([]byte, error) {
	return nil, errors.New("no digest")
}
func (keyMessageSigner) SignMessage(string, []byte) ([]byte, error) { return []byte{1}, nil }

// An identity whose certificate binds a host answer key signs nothing until
// a signer of exactly that key is bound: the loaded signer refuses digests
// and messages alike; binding nothing, a signer of another key or the host
// key is refused; an identity that binds no answer key refuses any binding.
// A certificate whose answer key is the host key does not load.
func TestLoadIdentityAnswerKey(t *testing.T) {
	ak := hostidentitytest.NewKey(t)
	der, err := x509.MarshalPKIXPublicKey(&ak.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	p := trusttest.NewWithRecord(t, func(r *hostidentity.Record) { r.AnswerKey = der })
	trustDir, pkiDir := writeAll(t, p)
	cfg, err := trust.LoadConfig(trustDir, nil)
	if err != nil {
		t.Fatal(err)
	}
	id, err := trust.LoadIdentity(pkiDir, cfg, time.Now(), nil, p.HostKey)
	if err != nil {
		t.Fatal(err)
	}
	if !id.AnswerKeyBound() {
		t.Fatal("the answer key is not bound")
	}
	d := sha256.Sum256([]byte("an answer"))
	if _, err := id.Signer.Sign(rand.Reader, d[:], crypto.SHA256); !errors.Is(err, trust.ErrNoAnswerSigner) {
		t.Fatalf("the unbound signer signed a digest: %v", err)
	}
	if ms, ok := id.Signer.(trust.MessageSigner); !ok {
		t.Fatal("the unbound signer is not a message signer")
	} else if _, err := ms.SignMessage(hostidentity.BodyTypeHostAnswer, nil); !errors.Is(err, trust.ErrNoAnswerSigner) {
		t.Fatalf("the unbound signer signed a message: %v", err)
	}
	tlsKey, ok := id.TLS.PrivateKey.(crypto.Signer)
	if !ok || !p.HostKey.PublicKey.Equal(tlsKey.Public()) {
		t.Fatal("TLS does not use the host key")
	}
	if err := id.BindAnswerSigner(nil); !errors.Is(err, trust.ErrNoAnswerSigner) {
		t.Fatalf("bound nothing: %v", err)
	}
	for name, k := range map[string]*ecdsa.PrivateKey{"another key": hostidentitytest.NewKey(t), "the host key": p.HostKey} {
		if err := id.BindAnswerSigner(keyMessageSigner{k}); !errors.Is(err, trust.ErrIdentity) {
			t.Fatalf("%s bound: %v", name, err)
		}
	}
	if err := id.BindAnswerSigner(keyMessageSigner{ak}); err != nil {
		t.Fatal(err)
	}
	if _, ok := id.Signer.(keyMessageSigner); !ok {
		t.Fatal("the answer signer is not in use")
	}

	plain := trusttest.New(t)
	trustDir, pkiDir = writeAll(t, plain)
	cfg, err = trust.LoadConfig(trustDir, nil)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := trust.LoadIdentity(pkiDir, cfg, time.Now(), nil, plain.HostKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := pid.BindAnswerSigner(keyMessageSigner{ak}); !errors.Is(err, trust.ErrIdentity) {
		t.Fatalf("an answer signer bound to an enrolment that binds no answer key: %v", err)
	}

	hostDER, err := x509.MarshalPKIXPublicKey(&p.HostKey.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	same := trusttest.NewWithRecord(t, func(r *hostidentity.Record) { r.AnswerKey = hostDER })
	// Issue the certificate for the host key, with that key as the answer key.
	cert := same.IssueHost(t, p.HostKey, hostidentity.RequestURIs(same.HostURI, recordWith(same.Record, hostDER)),
		hostidentitytest.IssueOptions{})
	same.HostCertPEM, same.HostKey = cert, p.HostKey
	trustDir, pkiDir = writeAll(t, same)
	cfg, err = trust.LoadConfig(trustDir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := trust.LoadIdentity(pkiDir, cfg, time.Now(), nil, p.HostKey); !errors.Is(err, trust.ErrIdentity) {
		t.Fatalf("a certificate whose answer key is the host key loaded: %v", err)
	}
}

// recordWith is r binding der.
func recordWith(r hostidentity.Record, der []byte) hostidentity.Record {
	r.AnswerKey = der
	return r
}
