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

package pveapi

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"log"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newTLSPVE starts an HTTPS server that answers every request with an empty
// list, and returns it with the PEM of its certificate.
func newTLSPVE(t *testing.T) (srv *httptest.Server, certPEM []byte) {
	t.Helper()
	srv = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":[]}`))
	}))
	srv.Config.ErrorLog = log.New(io.Discard, "", 0) // refused handshakes are expected
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
}

// otherCA returns the PEM of a CA that signed none of the test servers.
func otherCA(t *testing.T) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "another CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func tlsConfigFor(endpoint string, bundle []byte) *Config {
	return &Config{Endpoint: endpoint, TokenID: "user@pve!t", TokenSecret: "s", CABundle: bundle}
}

// TestClient_CABundle: the PVE server certificate is verified against the CA
// bundle, or against the system trust store when there is none.
func TestClient_CABundle(t *testing.T) {
	srv, serverCA := newTLSPVE(t)
	for name, tc := range map[string]struct {
		bundle  []byte
		trusted bool
	}{
		"the server's CA":               {bundle: serverCA, trusted: true},
		"the server's CA among others":  {bundle: append(otherCA(t), serverCA...), trusted: true},
		"another CA":                    {bundle: otherCA(t)},
		"no bundle, system trust store": {},
	} {
		t.Run(name, func(t *testing.T) {
			c, err := NewClient(tlsConfigFor(srv.URL, tc.bundle))
			require.NoError(t, err)
			_, err = c.ListVMs(context.Background(), "pve1")
			if tc.trusted {
				require.NoError(t, err)
				return
			}
			var unknown x509.UnknownAuthorityError
			require.ErrorAs(t, err, &unknown)
		})
	}
}

// TestNewClient_CABundleReplacesSystemRoots: the trusted roots are exactly the
// bundle's certificates.
func TestNewClient_CABundleReplacesSystemRoots(t *testing.T) {
	bundle := otherCA(t)
	c, err := NewClient(tlsConfigFor("https://pve.example.com:8006", bundle))
	require.NoError(t, err)
	want := x509.NewCertPool()
	require.True(t, want.AppendCertsFromPEM(bundle))
	transport, ok := c.httpClient.Transport.(*http.Transport)
	require.True(t, ok)
	require.NotNil(t, transport.TLSClientConfig.RootCAs)
	assert.True(t, want.Equal(transport.TLSClientConfig.RootCAs))
	assert.False(t, transport.TLSClientConfig.InsecureSkipVerify)
}

// TestNewClient_InvalidCABundle: a bundle with no certificate gives no client,
// also when verification is off.
func TestNewClient_InvalidCABundle(t *testing.T) {
	for name, bundle := range map[string][]byte{
		"empty":               {},
		"white space":         []byte(" \n"),
		"a file path":         []byte("/etc/ssl/pve-root-ca.pem"),
		"not a certificate":   pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: []byte("x")}),
		"corrupt certificate": pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("x")}),
	} {
		t.Run(name, func(t *testing.T) {
			for _, skipVerify := range []bool{false, true} {
				cfg := tlsConfigFor("https://pve.example.com:8006", bundle)
				cfg.InsecureSkipVerify = skipVerify
				c, err := NewClient(cfg)
				require.ErrorIs(t, err, ErrInvalidCABundle)
				assert.Nil(t, c)
			}
		})
	}
}
