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
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestNewClient_RequiresAPIToken: a client without a complete API token would
// send unauthenticated requests, so it is not made.
func TestNewClient_RequiresAPIToken(t *testing.T) {
	const endpoint = "https://pve.example.com:8006"
	for name, cfg := range map[string]*Config{
		"no credentials":  {Endpoint: endpoint},
		"no token secret": {Endpoint: endpoint, TokenID: "user@pve!t"},
		"no token id":     {Endpoint: endpoint, TokenSecret: "s3cret"},
	} {
		t.Run(name, func(t *testing.T) {
			c, err := NewClient(cfg)
			require.ErrorIs(t, err, ErrAPITokenRequired)
			assert.Nil(t, c)
			assert.NotContains(t, err.Error(), "s3cret")
		})
	}
}

// TestClient_SendsAPIToken: requests carry the API token, and the client acts
// as it.
func TestClient_SendsAPIToken(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"data":[]}`))
	}))
	defer srv.Close()

	c, err := NewClient(&Config{Endpoint: srv.URL, TokenID: "user@pve!t", TokenSecret: "s"})
	require.NoError(t, err)
	_, err = c.ListVMs(context.Background(), "pve1")
	require.NoError(t, err)
	assert.Equal(t, "PVEAPIToken=user@pve!t=s", got)
	assert.Equal(t, "user@pve!t", c.Identity())
}
