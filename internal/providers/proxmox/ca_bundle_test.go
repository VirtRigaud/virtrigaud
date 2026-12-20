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

package proxmox

import (
	"context"
	"encoding/pem"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/projectbeskar/virtrigaud/internal/providers/proxmox/pveapi"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// setCABundleEnv sets the CA bundle variables to env and unsets the others.
func setCABundleEnv(t *testing.T, env map[string]string) {
	t.Helper()
	for _, key := range []string{"PROVIDER_CA_BUNDLE", "PVE_CA_BUNDLE"} {
		t.Setenv(key, "") // restores the variable when the test ends
		if value, set := env[key]; set {
			t.Setenv(key, value)
		} else {
			require.NoError(t, os.Unsetenv(key))
		}
	}
}

// TestCABundleFromEnv: PROVIDER_CA_BUNDLE wins over PVE_CA_BUNDLE, and only two
// unset variables mean that no bundle is configured.
func TestCABundleFromEnv(t *testing.T) {
	for name, tc := range map[string]struct {
		env  map[string]string
		want []byte
	}{
		"unset":            {},
		"standard":         {env: map[string]string{"PROVIDER_CA_BUNDLE": "a"}, want: []byte("a")},
		"legacy":           {env: map[string]string{"PVE_CA_BUNDLE": "b"}, want: []byte("b")},
		"both":             {env: map[string]string{"PROVIDER_CA_BUNDLE": "a", "PVE_CA_BUNDLE": "b"}, want: []byte("a")},
		"empty and legacy": {env: map[string]string{"PROVIDER_CA_BUNDLE": "", "PVE_CA_BUNDLE": "b"}, want: []byte("b")},
		"empty standard":   {env: map[string]string{"PROVIDER_CA_BUNDLE": ""}, want: []byte{}},
		"empty legacy":     {env: map[string]string{"PVE_CA_BUNDLE": ""}, want: []byte{}},
	} {
		t.Run(name, func(t *testing.T) {
			setCABundleEnv(t, tc.env)
			assert.Equal(t, tc.want, caBundleFromEnv())
		})
	}
}

// TestValidate_CABundle: the bundle in the environment decides whether the
// provider connects, and an unusable one is reported.
func TestValidate_CABundle(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":[{"node":"pve1","status":"online"}]}`))
	}))
	srv.Config.ErrorLog = log.New(io.Discard, "", 0) // refused handshakes are expected
	srv.StartTLS()
	defer srv.Close()
	serverCA := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}))

	for name, tc := range map[string]struct {
		env     map[string]string
		ok      bool
		message string
	}{
		"standard variable": {env: map[string]string{"PROVIDER_CA_BUNDLE": serverCA}, ok: true, message: "ready"},
		"legacy variable":   {env: map[string]string{"PVE_CA_BUNDLE": serverCA}, ok: true, message: "ready"},
		"no bundle":         {message: "unknown authority"},
		"invalid bundle":    {env: map[string]string{"PVE_CA_BUNDLE": "not-a-bundle"}, message: pveapi.ErrInvalidCABundle.Error()},
		"empty bundle":      {env: map[string]string{"PVE_CA_BUNDLE": ""}, message: pveapi.ErrInvalidCABundle.Error()},
	} {
		t.Run(name, func(t *testing.T) {
			setPVEEnv(t, map[string]string{"PVE_ENDPOINT": srv.URL, "PVE_TOKEN_ID": "user@pve!t", "PVE_TOKEN_SECRET": "s"})
			t.Setenv("TLS_INSECURE_SKIP_VERIFY", "false")
			t.Setenv("PVE_INSECURE_SKIP_VERIFY", "false")
			setCABundleEnv(t, tc.env)

			resp, err := New().Validate(context.Background(), &providerv1.ValidateRequest{})
			require.NoError(t, err)
			assert.Equal(t, tc.ok, resp.Ok, resp.Message)
			assert.Contains(t, resp.Message, tc.message)
			assert.NotContains(t, resp.Message, "not-a-bundle")
		})
	}
}
