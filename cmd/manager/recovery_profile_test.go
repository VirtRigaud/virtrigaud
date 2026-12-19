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

package main

import (
	"crypto/x509"
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/fencing"
)

// anchoredSigner names an anchor and a trust domain.
type anchoredSigner struct {
	anchor *x509.Certificate
	td     string
}

func (s anchoredSigner) Anchor() *x509.Certificate { return s.anchor }
func (s anchoredSigner) TrustDomain() string       { return s.td }

// The regulated profile's approver verifier needs the signer's anchor and
// trust domain: without either the manager does not start; the standard
// profile builds none.
func TestNewApproverVerifier(t *testing.T) {
	if v, err := newApproverVerifier(fencing.RecoveryProfileStandard, nil, ""); v != nil || err != nil {
		t.Fatalf("standard: %v, %v", v, err)
	}
	for name, signer := range map[string]any{
		"no signer":       nil,
		"no anchor":       anchoredSigner{td: "cluster.test"},
		"no trust domain": anchoredSigner{anchor: &x509.Certificate{}},
	} {
		if _, err := newApproverVerifier(fencing.RecoveryProfileRegulated, signer, "/revoked"); err == nil {
			t.Fatalf("%s: the manager would start", name)
		}
	}
	v, err := newApproverVerifier(fencing.RecoveryProfileRegulated, anchoredSigner{anchor: &x509.Certificate{}, td: "cluster.test"},
		"/revoked")
	if err != nil || v == nil || v.TrustDomain != "cluster.test" || len(v.Anchors) != 1 {
		t.Fatalf("regulated: %+v, %v", v, err)
	}
}
