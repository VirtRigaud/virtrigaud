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
	"context"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/spf13/cobra"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infrav1alpha1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1alpha1"
	"github.com/projectbeskar/virtrigaud/cmd/internal/cliclient"
	"github.com/projectbeskar/virtrigaud/internal/fencing"
	"github.com/projectbeskar/virtrigaud/internal/operation/custody"
	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
)

// The regulated recovery profile's software-backed approver credentials
// (development and functional qualification only): certify-approver issues
// an approver certificate and key under the authority anchor, sign-approval
// signs one request's approval with them.

// Flags of vrtg authority certify-approver and sign-approval.
const (
	flagAnchorCertFile   = "anchor-cert-file"
	flagApproverUsername = "username"
	flagApproverUID      = "uid"
	flagApproverValidity = "validity"
	flagOutDir           = "out-dir"
	flagApproverCert     = "cert-file"
	flagApproverKey      = "key-file"
)

// Files certify-approver writes into its output directory.
const (
	approverCertFile = "approver.crt"
	approverKeyFile  = "approver.key"
)

// defaultApproverValidity is how long an approver certificate is valid by
// default.
const defaultApproverValidity = 30 * 24 * time.Hour

// maxApproverFileBytes bounds the approver and anchor files read.
const maxApproverFileBytes = 64 << 10

// errApprover is wrapped by every refusal of the approver commands.
var errApprover = errors.New("approver credential refused")

// approverOptions are the flags of the approver commands.
type approverOptions struct {
	anchorKeyFile, anchorCertFile, trustDomain, installID, username, uid, outDir string
	validity                                                                     time.Duration
	certFile, keyFile, request                                                   string
}

// newApproverCmds builds certify-approver and sign-approval.
func (o *options) newApproverCmds() []*cobra.Command {
	ao := &approverOptions{}
	certify := &cobra.Command{
		Use:   "certify-approver",
		Short: "Issue a regulated-profile approver certificate and key under the authority anchor (development only)",
		Long: "Draws an ECDSA P-256 approver key and certifies it with the authority anchor's key for one person's " +
			"Kubernetes identity (user name and uid, as the API server reports them), as the regulated recovery profile " +
			"requires. The key is software-backed: development and functional qualification only. Writes " +
			approverCertFile + " and " + approverKeyFile + " (mode 0600) into --" + flagOutDir + ".",
		Args: cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error { return certifyApprover(*ao, time.Now()) },
	}
	f := certify.Flags()
	f.StringVar(&ao.anchorKeyFile, flagAnchorKeyFile, "", "The authority anchor's PEM PKCS#8 key file (mode 0600 or stricter)")
	f.StringVar(&ao.anchorCertFile, flagAnchorCertFile, "", "The authority anchor's PEM certificate file")
	f.StringVar(&ao.trustDomain, flagTrustDomain, "", "The trust domain of the install's authority")
	f.StringVar(&ao.installID, flagInstallID, "", "The install id, 32 lowercase hexadecimal characters")
	f.StringVar(&ao.username, flagApproverUsername, "", "The approver's Kubernetes user name")
	f.StringVar(&ao.uid, flagApproverUID, "", "The approver's Kubernetes user uid, when the authenticator sets one")
	f.DurationVar(&ao.validity, flagApproverValidity, defaultApproverValidity, "How long the certificate is valid (at most 90 days)")
	f.StringVar(&ao.outDir, flagOutDir, "", "The directory to write the certificate and the key into (must exist)")

	so := &approverOptions{}
	sign := &cobra.Command{
		Use:   "sign-approval",
		Short: "Print the approverSignature of an approval of a fencing recovery request (development only)",
		Long: "Reads the request with your own credentials, recomputes its spec digest from the spec you read (it must " +
			"equal the request's status.specDigest), signs the approval statement of its uid and spec digest with your " +
			"approver key and prints the approverSignature block and the spec digest for your FencingRecoveryApproval.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return o.signApproval(cmd, *so) },
	}
	f = sign.Flags()
	f.StringVar(&so.request, flagRequest, "", "The recovery request, as <namespace>/<name>")
	f.StringVar(&so.certFile, flagApproverCert, "", "Your approver certificate (PEM)")
	f.StringVar(&so.keyFile, flagApproverKey, "", "Your approver key (PEM PKCS#8, mode 0600 or stricter)")
	f.StringVar(&so.installID, flagInstallID, "", "The install id, 32 lowercase hexadecimal characters")
	return []*cobra.Command{certify, sign}
}

// certifyApprover issues the approver certificate and key of ao at now.
func certifyApprover(ao approverOptions, now time.Time) error {
	switch {
	case ao.anchorKeyFile == "" || ao.anchorCertFile == "" || ao.outDir == "" || ao.username == "":
		return fmt.Errorf("%w: --%s, --%s, --%s and --%s are required", errApprover, flagAnchorKeyFile, flagAnchorCertFile,
			flagOutDir, flagApproverUsername)
	case !validInstallHex(ao.installID):
		return fmt.Errorf("%w: --%s must be 32 lowercase hexadecimal characters", errApprover, flagInstallID)
	case ao.validity <= 0 || ao.validity > custody.MaxApproverValidity:
		return fmt.Errorf("%w: --%s must be positive and at most %s", errApprover, flagApproverValidity, custody.MaxApproverValidity)
	}
	install, err := hex.DecodeString(ao.installID)
	if err != nil {
		return fmt.Errorf("%w: --%s: %w", errApprover, flagInstallID, err)
	}
	key, err := readAnchorKey(ao.anchorKeyFile)
	if err != nil {
		return err
	}
	anchor, err := readCertFile(ao.anchorCertFile)
	if err != nil {
		return err
	}
	if !anchor.IsCA {
		return fmt.Errorf("%w: --%s is not a CA certificate", errApprover, flagAnchorCertFile)
	}
	id, err := hex.DecodeString(fencing.IdentityDigest(install, ao.username, ao.uid))
	if err != nil {
		return fmt.Errorf("identity digest: %w", err)
	}
	der, apKey, err := custody.IssueApprover(anchor, key, ao.trustDomain, install, id, now.Add(-time.Minute),
		now.Add(-time.Minute).Add(ao.validity))
	if err != nil {
		return fmt.Errorf("%w: %w", errApprover, err)
	}
	keyPEM, err := custody.EncodeKey(apKey)
	if err != nil {
		return err
	}
	if err := writeNew(filepath.Join(ao.outDir, approverKeyFile), keyPEM); err != nil {
		return err
	}
	return writeNew(filepath.Join(ao.outDir, approverCertFile), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

// writeNew writes data into a new file at path, mode 0600; an existing file
// is refused (never overwritten).
func writeNew(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) // #nosec G304 -- the operator-chosen output directory
	if err != nil {
		return fmt.Errorf("create %s: %w", path, err)
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return fmt.Errorf("write %s: %w", path, err)
	}
	return f.Close()
}

// readCertFile reads one PEM certificate.
func readCertFile(path string) (*x509.Certificate, error) {
	raw, err := readSmall(path)
	if err != nil {
		return nil, err
	}
	block, _ := pem.Decode(raw)
	if block == nil || block.Type != "CERTIFICATE" {
		return nil, fmt.Errorf("%w: %s holds no PEM certificate", errApprover, path)
	}
	c, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("%w: %s: the certificate does not parse", errApprover, path)
	}
	return c, nil
}

// readSmall reads a file of at most maxApproverFileBytes.
func readSmall(path string) ([]byte, error) {
	f, err := os.Open(path) // #nosec G304 -- an operator-chosen credential file
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()
	raw, err := io.ReadAll(io.LimitReader(f, maxApproverFileBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	if len(raw) > maxApproverFileBytes {
		return nil, fmt.Errorf("%w: %s is too large", errApprover, path)
	}
	return raw, nil
}

// signApproval wires sign-approval to the cluster and runs it.
func (o *options) signApproval(cmd *cobra.Command, so approverOptions) error {
	ctx, cancel := o.newContext(cmd)
	defer cancel()
	cfg, err := cliclient.RESTConfig(o.kubeconfig)
	if err != nil {
		return err
	}
	scheme, err := cliclient.NewScheme()
	if err != nil {
		return err
	}
	if err := infrav1alpha1.AddToScheme(scheme); err != nil {
		return fmt.Errorf("add infra.virtrigaud.io/v1alpha1 types to scheme: %w", err)
	}
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		return fmt.Errorf("create Kubernetes client: %w", err)
	}
	return runSignApproval(ctx, c, so, cmd.OutOrStdout())
}

// runSignApproval reads the request so names through c, recomputes its
// spec digest, signs the approval statement with so's key and prints the
// approverSignature block to out.
func runSignApproval(ctx context.Context, c client.Reader, so approverOptions, out io.Writer) error {
	if so.certFile == "" || so.keyFile == "" {
		return fmt.Errorf("%w: --%s and --%s are required", errApprover, flagApproverCert, flagApproverKey)
	}
	if !validInstallHex(so.installID) {
		return fmt.Errorf("%w: --%s must be 32 lowercase hexadecimal characters", errApprover, flagInstallID)
	}
	install, err := hex.DecodeString(so.installID)
	if err != nil {
		return fmt.Errorf("%w: --%s: %w", errApprover, flagInstallID, err)
	}
	ns, name, err := splitRef(so.request, flagRequest)
	if err != nil {
		return err
	}
	cert, err := readCertFile(so.certFile)
	if err != nil {
		return err
	}
	key, err := readAnchorKey(so.keyFile)
	if err != nil {
		return err
	}
	req := &infrav1alpha1.FencingRecoveryRequest{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, req); err != nil {
		return fmt.Errorf("read the request %s/%s: %w", ns, name, err)
	}
	digest, err := fencing.SpecDigest(req.Spec)
	if err != nil {
		return err
	}
	if req.Status.SpecDigest != "" && req.Status.SpecDigest != digest {
		return fmt.Errorf("%w: the request's status.specDigest is not the digest of the spec you read; do not approve it", errApprover)
	}
	sig, err := fencing.SignApproval(key, cert.Raw, install, string(req.UID), digest)
	if err != nil {
		return fmt.Errorf("%w: %w", errApprover, err)
	}
	if len(sig.Certificate) > grantverify.MaxApproverCertificateBytes {
		return fmt.Errorf("%w: the certificate is larger than %d bytes", errApprover, grantverify.MaxApproverCertificateBytes)
	}
	_, err = fmt.Fprintf(out, "# FencingRecoveryApproval spec fields for request %s/%s (uid %s)\nrequestRef:\n  name: %s\n  uid: %s\n"+
		"specDigest: %s\ndecision: approve\napproverSignature:\n  keyID: %s\n  signature: %s\n  certificate: %s\n", ns, name, req.UID,
		name, req.UID, digest, sig.KeyID, base64.StdEncoding.EncodeToString(sig.Signature),
		base64.StdEncoding.EncodeToString(sig.Certificate))
	return err
}
