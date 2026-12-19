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

package main

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	infrav1alpha1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1alpha1"
	"github.com/projectbeskar/virtrigaud/internal/fencing"
	"github.com/projectbeskar/virtrigaud/internal/operation/custody"
)

// signedApproval files an approval of the fixture's request by user (uid),
// signed by an approver certificate the fixture's anchor issues when sign is
// set.
func (f *certifyFixture) signedApproval(name, user, uid string, sign bool) {
	f.t.Helper()
	a := &infrav1alpha1.FencingRecoveryApproval{
		ObjectMeta: metav1.ObjectMeta{Namespace: tenantNS, Name: name},
		Spec: infrav1alpha1.FencingRecoveryApprovalSpec{Approver: infrav1alpha1.RecoveryIdentity{Username: user, UID: uid},
			RequestRef: infrav1alpha1.RecoveryRequestRef{Name: "restore", UID: testReqUID}, SpecDigest: f.digest,
			Decision: infrav1alpha1.DecisionApprove},
	}
	if sign {
		id, err := hex.DecodeString(fencing.IdentityDigest(f.install, user, uid))
		require.NoError(f.t, err)
		der, key, err := custody.IssueApprover(f.anchor.Cert, f.anchor.Key, testTD, f.install, id, f.now.Add(-time.Minute),
			f.now.Add(time.Hour))
		require.NoError(f.t, err)
		req := &infrav1alpha1.FencingRecoveryRequest{}
		require.NoError(f.t, f.c.Get(context.Background(), client.ObjectKey{Namespace: tenantNS, Name: "restore"}, req))
		a.Spec.ApproverSignature, err = fencing.SignApproval(key, der, f.install, req)
		require.NoError(f.t, err)
	}
	require.NoError(f.t, f.c.Create(context.Background(), a))
}

// The regulated profile at the ceremony: the principal's own check counts
// an approval only with an approver signature under the custody's anchor;
// unsigned approvals refuse, two signed approvers besides the requester
// certify.
func TestCertifyIssuer_RegulatedApprovals(t *testing.T) {
	f := newCertifyFixture(t, 2)
	f.co.profile = string(fencing.RecoveryProfileRegulated)
	f.sar.allow["carol"] = true
	f.signedApproval("carol-unsigned", "carol", "u-carol", false)
	out, err := f.run()
	require.ErrorIs(t, err, errCertify, out)
	assert.Contains(t, out, "no approver signature")
	assert.Nil(t, f.issuerCM(2))

	g := newCertifyFixture(t, 2)
	g.co.profile = string(fencing.RecoveryProfileRegulated)
	g.sar.allow["carol"], g.sar.allow["dave"] = true, true
	require.NoError(t, g.c.Delete(context.Background(), &infrav1alpha1.FencingRecoveryApproval{
		ObjectMeta: metav1.ObjectMeta{Namespace: tenantNS, Name: "bob-ok"}}))
	g.signedApproval("carol-signed", "carol", "u-carol", true)
	g.signedApproval("dave-signed", "dave", "u-dave", true)
	out, err = g.run()
	require.NoError(t, err, out)
	assert.Contains(t, out, `"carol-signed" by "carol"`)
	assert.NotNil(t, g.issuerCM(2))
}

// certify-approver issues an approver certificate and key under the anchor
// (never overwriting a file), and sign-approval prints an approverSignature
// the manager's checker accepts for that person's approval of the request.
func TestApproverCommands(t *testing.T) {
	f := newCertifyFixture(t, 2)
	dir := t.TempDir()
	anchorFile := filepath.Join(dir, "anchor.crt")
	require.NoError(t, os.WriteFile(anchorFile, custody.EncodeCert(f.anchor.Cert), 0o600))
	out := filepath.Join(dir, "carol")
	require.NoError(t, os.Mkdir(out, 0o700))
	ao := approverOptions{anchorKeyFile: f.keyFile, anchorCertFile: anchorFile, trustDomain: testTD,
		installID: hex.EncodeToString(f.install), username: "carol", uid: "u-carol", validity: 24 * time.Hour, outDir: out}
	require.NoError(t, certifyApprover(ao, f.now))
	require.Error(t, certifyApprover(ao, f.now), "an existing file is never overwritten")
	bad := ao
	bad.validity = 91 * 24 * time.Hour
	require.Error(t, certifyApprover(bad, f.now), "longer than the verifiers accept")

	var buf bytes.Buffer
	so := approverOptions{request: tenantNS + "/restore", certFile: filepath.Join(out, approverCertFile),
		keyFile: filepath.Join(out, approverKeyFile), installID: hex.EncodeToString(f.install)}
	require.NoError(t, runSignApproval(context.Background(), f.c, so, &buf))
	var printed struct {
		SpecDigest        string `json:"specDigest"`
		ApproverSignature struct {
			KeyID       string `json:"keyID"`
			Signature   []byte `json:"signature"`
			Certificate []byte `json:"certificate"`
		} `json:"approverSignature"`
	}
	require.NoError(t, yaml.Unmarshal(buf.Bytes(), &printed))
	assert.Equal(t, f.digest, printed.SpecDigest)

	req := &infrav1alpha1.FencingRecoveryRequest{}
	require.NoError(t, f.c.Get(context.Background(), client.ObjectKey{Namespace: tenantNS, Name: "restore"}, req))
	a := &infrav1alpha1.FencingRecoveryApproval{Spec: infrav1alpha1.FencingRecoveryApprovalSpec{
		Approver: infrav1alpha1.RecoveryIdentity{Username: "carol", UID: "u-carol"}, SpecDigest: f.digest,
		Decision: infrav1alpha1.DecisionApprove, ApproverSignature: &infrav1alpha1.RecoveryApproverSignature{
			KeyID: printed.ApproverSignature.KeyID, Signature: printed.ApproverSignature.Signature,
			Certificate: printed.ApproverSignature.Certificate}}}
	checker := fencing.NewApproverChecker([]*x509.Certificate{f.anchor.Cert}, testTD, f.install)
	assert.Empty(t, checker.Check(req, a, f.digest, f.now))

	req.Status.SpecDigest = hexd("forged")
	require.NoError(t, f.c.Status().Update(context.Background(), req))
	require.Error(t, runSignApproval(context.Background(), f.c, so, &buf), "a status digest that is not the spec's")
}
