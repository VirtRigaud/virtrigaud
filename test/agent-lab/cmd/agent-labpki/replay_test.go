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
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/operation/grantcapture"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
	"github.com/projectbeskar/virtrigaud/test/agent-lab/internal/capread"
	"github.com/projectbeskar/virtrigaud/test/agent-lab/internal/labpki"
)

// TestReplayMint_WritesAReadableCapture: mint writes a 0600 capture of an
// envelope whose grant is signed and whose request is the kind's, for the
// kind's RPC, and never overwrites a file.
func TestReplayMint_WritesAReadableCapture(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "id")
	_, err := labpki.Generate(dir, labpki.Options{Host: labpki.DefaultHost, TrustDomain: labpki.DefaultTrustDomain})
	require.NoError(t, err)
	for kind, method := range map[string]string{
		"create":    providerv1.Provider_Create_FullMethodName,
		"delete":    providerv1.Provider_Delete_FullMethodName,
		"power-off": providerv1.Provider_Power_FullMethodName,
	} {
		out := filepath.Join(t.TempDir(), kind+grantcapture.FileSuffix)
		require.NoError(t, replay([]string{"mint", "-dir", dir, "-out", out, "-kind", kind}), kind)
		st, err := os.Stat(out)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o600), st.Mode().Perm())

		rec, err := grantcapture.Read(out)
		require.NoError(t, err, kind)
		assert.Equal(t, method, rec.FullMethod)
		env, err := capread.Decode(rec)
		require.NoError(t, err)
		assert.NotEmpty(t, env.GetRequest())
		body := &providerv1.GrantBody{}
		require.NoError(t, proto.Unmarshal(env.GetGrant().GetBody(), body))
		assert.NotEmpty(t, env.GetGrant().GetSignature())
		assert.Len(t, body.GetOpId(), 16)

		assert.Error(t, replay([]string{"mint", "-dir", dir, "-out", out, "-kind", kind}), "an existing capture is never overwritten")
	}
}

// TestReplay_Usage: unknown subcommands, a missing flag and a bad kind are
// refused.
func TestReplay_Usage(t *testing.T) {
	assert.Error(t, replay(nil))
	assert.Error(t, replay([]string{"nope"}))
	assert.Error(t, replay([]string{"mint", "-dir", t.TempDir(), "-out", filepath.Join(t.TempDir(), "x"), "-kind", "reboot"}))
	assert.Error(t, replay([]string{"mint", "-kind", "create"}))
	assert.Error(t, replay([]string{"send", "-dir", t.TempDir()}))
	_, err := idOrRandom("zz")
	assert.Error(t, err)
	b, err := idOrRandom("")
	require.NoError(t, err)
	assert.Len(t, b, 16)
}
