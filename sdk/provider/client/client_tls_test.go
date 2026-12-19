/*
Copyright 2025.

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

package client

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io/fs"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// testCA is a CA that signs server certificates for 127.0.0.1.
type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

func newTestCA(t *testing.T, name string) *testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate CA key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: name},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create CA: %v", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parse CA: %v", err)
	}
	return &testCA{cert: cert, key: key}
}

// writeFile writes the CA certificate to a PEM file and returns its path.
func (ca *testCA) writeFile(t *testing.T) string {
	t.Helper()
	return writeTestFile(t, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.cert.Raw}))
}

func (ca *testCA) serverCert(t *testing.T) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate server key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "provider"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		IPAddresses:  []net.IP{net.IPv4(127, 0, 0, 1)},
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatalf("create server certificate: %v", err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func writeTestFile(t *testing.T, data []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "file.pem")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}
	return path
}

type tlsTestProvider struct {
	providerv1.UnimplementedProviderServer
}

func (tlsTestProvider) GetCapabilities(context.Context, *providerv1.GetCapabilitiesRequest) (*providerv1.GetCapabilitiesResponse, error) {
	return &providerv1.GetCapabilitiesResponse{}, nil
}

// startTLSProvider serves a provider over TLS with a certificate signed by ca
// and returns its address.
func startTLSProvider(t *testing.T, ca *testCA) string {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv := grpc.NewServer(grpc.Creds(credentials.NewTLS(&tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{ca.serverCert(t)},
	})))
	providerv1.RegisterProviderServer(srv, tlsTestProvider{})
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	return lis.Addr().String()
}

// TestClient_CAFile verifies the server certificate is checked against CAFile,
// or against the system trust store when CAFile is empty.
func TestClient_CAFile(t *testing.T) {
	ca := newTestCA(t, "the provider's CA")
	address := startTLSProvider(t, ca)

	for name, tc := range map[string]struct {
		caFile  string
		trusted bool
	}{
		"the server's CA":          {caFile: ca.writeFile(t), trusted: true},
		"another CA":               {caFile: newTestCA(t, "another CA").writeFile(t)},
		"no CA file, system roots": {},
	} {
		t.Run(name, func(t *testing.T) {
			config := DefaultConfig(address)
			config.TLS = &TLSConfig{Enabled: true, CAFile: tc.caFile}
			c, err := New(config)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			defer func() { _ = c.Close() }()

			_, err = c.GetCapabilities(context.Background(), &providerv1.GetCapabilitiesRequest{})
			if tc.trusted {
				if err != nil {
					t.Fatalf("GetCapabilities with the server's CA: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("a server certificate from an untrusted CA was accepted")
			}
			if !strings.Contains(err.Error(), "unknown authority") {
				t.Errorf("error = %v, want an unknown authority", err)
			}
		})
	}
}

// TestNew_InvalidCAFile verifies that a CA file that cannot be used is an
// error, never a fallback to the system trust store.
func TestNew_InvalidCAFile(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing.pem")
	for name, path := range map[string]string{
		"missing":             missing,
		"a directory":         t.TempDir(),
		"empty":               writeTestFile(t, nil),
		"not PEM":             writeTestFile(t, []byte("not a certificate")),
		"corrupt certificate": writeTestFile(t, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("x")})),
	} {
		t.Run(name, func(t *testing.T) {
			for _, skipVerify := range []bool{false, true} {
				config := DefaultConfig("127.0.0.1:1")
				config.TLS = &TLSConfig{Enabled: true, CAFile: path, InsecureSkipVerify: skipVerify}
				c, err := New(config)
				if err == nil {
					_ = c.Close()
					t.Fatalf("New accepted the CA file (InsecureSkipVerify=%t)", skipVerify)
				}
				if path == missing && !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("error = %v, want it to wrap fs.ErrNotExist", err)
				}
			}
		})
	}
}

// TestNew_HalfClientKeyPair verifies that a client certificate without its key,
// or a key without its certificate, is refused rather than dropped.
func TestNew_HalfClientKeyPair(t *testing.T) {
	for name, tlsConfig := range map[string]*TLSConfig{
		"certificate only": {Enabled: true, CertFile: "tls.crt"},
		"key only":         {Enabled: true, KeyFile: "tls.key"},
	} {
		t.Run(name, func(t *testing.T) {
			config := DefaultConfig("127.0.0.1:1")
			config.TLS = tlsConfig
			c, err := New(config)
			if err == nil {
				_ = c.Close()
				t.Fatal("New accepted half of a client key pair")
			}
			if !strings.Contains(err.Error(), "CertFile and KeyFile") {
				t.Errorf("error = %v, want it to name CertFile and KeyFile", err)
			}
		})
	}
}
