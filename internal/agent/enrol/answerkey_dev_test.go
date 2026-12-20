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

package enrol_test

import (
	"errors"
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/agent/enrol"
	"github.com/projectbeskar/virtrigaud/internal/agent/trust/trusttest"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity/hostidentitytest"
)

// A request binds a host answer key by adding its URI to the Host's request
// URIs, once; the request is refused when the answer key is the host key.
func TestRequestWithAnswerKey(t *testing.T) {
	p := trusttest.New(t)
	uris := hostidentity.RequestURIs(p.HostURI, p.Record)
	ak := hostidentitytest.NewKey(t)
	with, err := enrol.WithAnswerKey(uris, &ak.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	if len(with) != len(uris)+1 || !hostidentity.IsAnswerKeyURI(with[len(with)-1], p.HostURI) {
		t.Fatalf("URIs = %v", with)
	}
	if _, err := enrol.WithAnswerKey(with, &ak.PublicKey); !errors.Is(err, enrol.ErrRequest) {
		t.Fatalf("a second answer key: %v", err)
	}
	csrPEM, err := enrol.BuildCSR(p.HostKey, with)
	if err != nil {
		t.Fatal(err)
	}
	csr, err := hostidentity.ParseCSR(csrPEM)
	if err != nil {
		t.Fatal(err)
	}
	rec, err := hostidentity.RecordFromURIs(csr.URIs, p.HostURI)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := rec.AnswerPublicKey(); !ok || !got.Equal(&ak.PublicKey) {
		t.Fatal("the request does not bind the answer key")
	}
	same, err := enrol.WithAnswerKey(uris, &p.HostKey.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := enrol.BuildCSR(p.HostKey, same); !errors.Is(err, enrol.ErrRequest) {
		t.Fatalf("a request whose answer key is the host key: %v", err)
	}
}
