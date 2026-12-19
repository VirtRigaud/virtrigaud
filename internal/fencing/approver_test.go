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
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	infrav1alpha1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1alpha1"
)

// The recovery profile flags: regulated needs fencing, the custody signer
// (guard fencing-regulated-needs-custody) and a revocation list; a revocation list needs the regulated profile; nothing else is a
// profile.
func TestCheckRecoveryProfile(t *testing.T) {
	assert.NoError(t, CheckRecoveryProfile(false, "standard", "", false))
	assert.NoError(t, CheckRecoveryProfile(true, "regulated", "/etc/revoked", true))
	for name, err := range map[string]error{
		"unknown":              CheckRecoveryProfile(true, "strict", "", true),
		"without fencing":      CheckRecoveryProfile(false, "regulated", "/etc/revoked", true),
		"development signer":   CheckRecoveryProfile(true, "regulated", "/etc/revoked", false),
		"without revocations":  CheckRecoveryProfile(true, "regulated", "", true),
		"revocations standard": CheckRecoveryProfile(true, "standard", "/etc/revoked", true),
	} {
		assert.Error(t, err, name)
	}
}

// The revocation list: digests one per line, comments and blank lines
// skipped; a malformed line, or a file that cannot be read, is an error.
func TestApproverRevocations(t *testing.T) {
	d := strings.Repeat("ab", 32)
	got, err := ParseApproverRevocations([]byte("# revoked\n\n" + d + "\n"))
	require.NoError(t, err)
	assert.True(t, got[d])
	for name, b := range map[string]string{"short": "abcd\n", "upper": strings.ToUpper(d) + "\n", "text": "bob\n"} {
		_, err := ParseApproverRevocations([]byte(b))
		assert.Error(t, err, name)
	}
	path := filepath.Join(t.TempDir(), "revoked")
	_, err = FileApproverRevocations{Path: path}.Revoked(context.Background())
	assert.Error(t, err, "a missing file")
	require.NoError(t, os.WriteFile(path, []byte(d+"\n"), 0o600))
	got, err = FileApproverRevocations{Path: path}.Revoked(context.Background())
	require.NoError(t, err)
	assert.True(t, got[d])
	_, err = FileApproverRevocations{Path: t.TempDir()}.Revoked(context.Background())
	assert.Error(t, err, "a directory")
}

// SignApproval refuses a key that is not its certificate's, a certificate
// that names no approver, a request without a uid and a binding that is not
// hexadecimal.
func TestSignApprovalRefusals(t *testing.T) {
	p := newApproverPKI(t)
	c := p.issue(bob)
	req := newRequest("ns", "r", infrav1alpha1.RecoveryIdentity{Username: "alice"}, "ch", "puid")
	req.UID = "uid"
	_, err := SignApproval(c.key, c.der, testInstallID, req)
	require.NoError(t, err)
	other, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	_, err = SignApproval(other, c.der, testInstallID, req)
	assert.Error(t, err, "another key")
	_, err = SignApproval(c.key, []byte("not a certificate"), testInstallID, req)
	assert.Error(t, err, "no certificate")
	_, err = SignApproval(nil, c.der, testInstallID, req)
	assert.Error(t, err, "no key")
	noUID := req.DeepCopy()
	noUID.UID = ""
	_, err = SignApproval(c.key, c.der, testInstallID, noUID)
	assert.Error(t, err, "no request uid")
	bad := req.DeepCopy()
	bad.Spec.Parameters = &infrav1alpha1.RecoveryParameters{PlacementDelete: &infrav1alpha1.PlacementDeleteParameters{BindingID: "zz"}}
	_, err = SignApproval(c.key, c.der, testInstallID, bad)
	assert.Error(t, err, "a binding that is not hexadecimal")
}

// The approval subject names the request's target as the spec does.
func TestApprovalSubjectOf(t *testing.T) {
	req := newRequest("ns", "r", infrav1alpha1.RecoveryIdentity{Username: "alice"}, "ch", "puid")
	req.UID = "uid"
	req.Spec.Action, req.Spec.Hosts = infrav1alpha1.ActionPlacementDelete, []string{"h1"}
	req.Spec.Parameters = &infrav1alpha1.RecoveryParameters{PlacementDelete: &infrav1alpha1.PlacementDeleteParameters{
		VM: infrav1alpha1.RecoveryVMRef{UID: "vm-1"}, BindingID: strings.Repeat("ab", 16),
		WhenRunning: infrav1alpha1.PlacementWhenRunningStop}}
	s, err := ApprovalSubjectOf(req, strings.Repeat("0", 64))
	require.NoError(t, err)
	assert.Equal(t, "placement_delete", s.Action)
	assert.Equal(t, "puid", s.ProviderUID)
	assert.Equal(t, "h1", s.Host)
	assert.Equal(t, "vm-1", s.VMUID)
	assert.Len(t, s.BindingID, 16)
	assert.True(t, s.AllowRunning)
	assert.Equal(t, req.Spec.NotAfter.Unix(), s.NotAfter)
	_, err = ApprovalSubjectOf(req, "00")
	assert.Error(t, err, "a short digest")
}
