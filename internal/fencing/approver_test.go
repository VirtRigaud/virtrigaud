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
)

// The recovery profile flags: regulated needs fencing and a revocation
// list; a revocation list needs the regulated profile; nothing else is a
// profile.
func TestCheckRecoveryProfile(t *testing.T) {
	assert.NoError(t, CheckRecoveryProfile(false, "standard", ""))
	assert.NoError(t, CheckRecoveryProfile(true, "regulated", "/etc/revoked"))
	for name, err := range map[string]error{
		"unknown":              CheckRecoveryProfile(true, "strict", ""),
		"without fencing":      CheckRecoveryProfile(false, "regulated", "/etc/revoked"),
		"without revocations":  CheckRecoveryProfile(true, "regulated", ""),
		"revocations standard": CheckRecoveryProfile(true, "standard", "/etc/revoked"),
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
// that names no approver and a spec digest that is not a SHA-256 digest.
func TestSignApprovalRefusals(t *testing.T) {
	p := newApproverPKI(t)
	c := p.issue(bob)
	_, err := SignApproval(c.key, c.der, testInstallID, "uid", strings.Repeat("0", 64))
	require.NoError(t, err)
	other, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	_, err = SignApproval(other, c.der, testInstallID, "uid", strings.Repeat("0", 64))
	assert.Error(t, err, "another key")
	_, err = SignApproval(c.key, c.der, testInstallID, "uid", "00")
	assert.Error(t, err, "a short digest")
	_, err = SignApproval(c.key, []byte("not a certificate"), testInstallID, "uid", strings.Repeat("0", 64))
	assert.Error(t, err, "no certificate")
	_, err = SignApproval(nil, c.der, testInstallID, "uid", strings.Repeat("0", 64))
	assert.Error(t, err, "no key")
}
