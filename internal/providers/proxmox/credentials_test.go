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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/projectbeskar/virtrigaud/internal/providers/proxmox/pveapi"
	"github.com/projectbeskar/virtrigaud/internal/providers/proxmox/pvefake"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// setPVEEnv sets the provider's connection environment to env, with every
// other connection variable empty.
func setPVEEnv(t *testing.T, env map[string]string) {
	t.Helper()
	for _, key := range []string{
		"PROVIDER_ENDPOINT", "PVE_ENDPOINT",
		"PROVIDER_TOKEN_ID", "PVE_TOKEN_ID", "PROVIDER_TOKEN_SECRET", "PVE_TOKEN_SECRET",
		"PROVIDER_USERNAME", "PVE_USERNAME", "PROVIDER_PASSWORD", "PVE_PASSWORD",
	} {
		t.Setenv(key, env[key])
	}
}

// TestValidate_WithoutAPIToken: a Provider whose credentials hold a username
// and password, or nothing, is told that it needs an API token.
func TestValidate_WithoutAPIToken(t *testing.T) {
	const password = "not-a-real-password"
	for name, env := range map[string]map[string]string{
		"username and password": {"PVE_USERNAME": "root@pam", "PVE_PASSWORD": password},
		"no credentials":        {},
	} {
		t.Run(name, func(t *testing.T) {
			env["PVE_ENDPOINT"] = "https://pve.example.com:8006"
			setPVEEnv(t, env)
			p := New()
			require.Nil(t, p.client, "no client that would send unauthenticated requests")

			resp, err := p.Validate(context.Background(), &providerv1.ValidateRequest{})
			require.NoError(t, err)
			assert.False(t, resp.Ok)
			assert.Contains(t, resp.Message, pveapi.ErrAPITokenRequired.Error())
			assert.NotContains(t, resp.Message, password)
		})
	}
}

// TestValidate_OtherClientErrorStaysInTheLog: a client error that can carry a
// configured value is not put in the answer.
func TestValidate_OtherClientErrorStaysInTheLog(t *testing.T) {
	setPVEEnv(t, map[string]string{
		"PVE_ENDPOINT": "https://admin:hunter2@pve example.com:8006", "PVE_TOKEN_ID": "user@pve!t", "PVE_TOKEN_SECRET": "s",
	})
	p := New()
	require.Nil(t, p.client)

	resp, err := p.Validate(context.Background(), &providerv1.ValidateRequest{})
	require.NoError(t, err)
	assert.False(t, resp.Ok)
	assert.Equal(t, "PVE client not configured", resp.Message)
}

// TestNew_APITokenWinsOverLeftoverPassword: username and password left next to
// a token do not matter.
func TestNew_APITokenWinsOverLeftoverPassword(t *testing.T) {
	_, endpoint, err := pvefake.StartFakeServer()
	require.NoError(t, err)
	setPVEEnv(t, map[string]string{
		"PVE_ENDPOINT": endpoint, "PVE_TOKEN_ID": "user@pve!t", "PVE_TOKEN_SECRET": "s",
		"PVE_USERNAME": "root@pam", "PVE_PASSWORD": "not-a-real-password",
	})
	resp, err := New().Validate(context.Background(), &providerv1.ValidateRequest{})
	require.NoError(t, err)
	assert.True(t, resp.Ok, resp.Message)
}
