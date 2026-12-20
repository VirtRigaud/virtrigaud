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

package controller

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
)

// The host answer key in the manager's enrolment state: the authorised
// record carries the key the request added, and it round-trips into the
// record a renewal and every answer are checked against; a new enrolment
// must bind an answer key when the manager requires one for every host, or
// when the Host's current enrolment binds one (no silent downgrade).
func TestEnrolmentStateAnswerKey(t *testing.T) {
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(&k.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	pending := enrolmentRecord{EnrolmentID: strings.Repeat("ab", 16), ProviderUID: "0b9a3f2e-5d1c-4f7a-9e6b-2c8d1a4b7e90",
		InstallID: hex.EncodeToString(make([]byte, 16))}
	drawn, err := pending.toRecord()
	if err != nil {
		t.Fatal(err)
	}
	bound := drawn
	bound.AnswerKey = der
	authorised := pending.withAnswerKeyOf(bound)
	if authorised.AnswerKey == "" || pending.AnswerKey != "" {
		t.Fatalf("authorised %q, pending %q", authorised.AnswerKey, pending.AnswerKey)
	}
	back, err := authorised.toRecord()
	if err != nil {
		t.Fatal(err)
	}
	if !back.Equal(bound) {
		t.Fatal("the stored record does not bind the authorised answer key")
	}
	if !authorised.withAnswerKeyOf(drawn).toRecordOK(t).Equal(drawn) {
		t.Fatal("an authorisation without an answer key binds one")
	}
	bad := authorised
	bad.AnswerKey = "not base64url!"
	if _, err := bad.toRecord(); err == nil {
		t.Fatal("a malformed stored answer key was accepted")
	}

	if requireAnswerKey(nil, nil) || requireAnswerKey(&HostEnrolmentConfig{}, &hostEnrolmentState{}) {
		t.Fatal("an answer key is required with nothing asking for one")
	}
	if !requireAnswerKey(&HostEnrolmentConfig{RequireAnswerKey: true}, &hostEnrolmentState{}) {
		t.Fatal("the manager's requirement is not applied")
	}
	st := &hostEnrolmentState{Current: &currentEnrolment{Record: authorised}}
	if !requireAnswerKey(&HostEnrolmentConfig{}, st) {
		t.Fatal("a re-enrolment may drop the current enrolment's answer key")
	}
	st.Current.Record = pending
	if requireAnswerKey(&HostEnrolmentConfig{}, st) {
		t.Fatal("an enrolment from before the transition requires an answer key")
	}
}

// toRecordOK is toRecord, failing the test on an error.
func (e enrolmentRecord) toRecordOK(t *testing.T) hostidentity.Record {
	t.Helper()
	rec, err := e.toRecord()
	if err != nil {
		t.Fatal(err)
	}
	return rec
}
