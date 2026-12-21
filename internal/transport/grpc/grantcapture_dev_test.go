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

package grpc

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/operation/grantcapture"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// captureDir returns a fresh capture directory (mode 0700) and sets it for
// the test.
func captureDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "captures")
	require.NoError(t, os.Mkdir(dir, 0o700))
	require.NoError(t, SetGrantCaptureDir(dir))
	t.Cleanup(func() { require.NoError(t, SetGrantCaptureDir("")) })
	return dir
}

// TestGrantCapture_WritesTheDeliveredEnvelope: with a capture directory set,
// a signed send leaves one 0600 file whose envelope is byte-equal to what the
// Provider received, and which can be read back for a later re-delivery.
func TestGrantCapture_WritesTheDeliveredEnvelope(t *testing.T) {
	dir := captureDir(t)
	signer := newDevSigner(t)
	srv := &opRecorderServer{}
	cli := identityClient(t, srv, signer)
	ctx := context.Background()
	p, err := cli.BuildOperation(ctx, opTestIdentity(), opTestRequest(contracts.OperationKindPowerOn))
	require.NoError(t, err)
	_, err = cli.SendOperation(ctx, p)
	require.NoError(t, err)

	files, err := filepath.Glob(filepath.Join(dir, "*"+grantcapture.FileSuffix))
	require.NoError(t, err)
	require.Len(t, files, 1)
	st, err := os.Stat(files[0])
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), st.Mode().Perm())

	rec, err := grantcapture.Read(files[0])
	require.NoError(t, err)
	assert.Equal(t, providerv1.Provider_Power_FullMethodName, rec.FullMethod)
	env := &providerv1.OperationEnvelope{}
	err = proto.Unmarshal(rec.Envelope, env)
	require.NoError(t, err)
	sent, ok := srv.last(t, providerv1.Provider_Power_FullMethodName).(*providerv1.PowerRequest)
	require.True(t, ok)
	assert.True(t, proto.Equal(sent.GetOperationEnvelope(), env), "the capture is what the Provider received")
}

// TestGrantCapture_UnarmedWritesNothing: without a capture directory nothing
// is written, and an empty directory turns the capture off again.
func TestGrantCapture_UnarmedWritesNothing(t *testing.T) {
	dir := captureDir(t)
	require.NoError(t, SetGrantCaptureDir(""))
	signer := newDevSigner(t)
	cli := identityClient(t, &opRecorderServer{}, signer)
	ctx := context.Background()
	p, err := cli.BuildOperation(ctx, opTestIdentity(), opTestRequest(contracts.OperationKindPowerOn))
	require.NoError(t, err)
	_, err = cli.SendOperation(ctx, p)
	require.NoError(t, err)
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Empty(t, entries)
}

// TestSetGrantCaptureDir_Refusals: a missing directory, a file and a
// directory others can use are refused.
func TestSetGrantCaptureDir_Refusals(t *testing.T) {
	base := t.TempDir()
	assert.Error(t, SetGrantCaptureDir(filepath.Join(base, "missing")))
	file := filepath.Join(base, "f")
	require.NoError(t, os.WriteFile(file, nil, 0o600))
	assert.Error(t, SetGrantCaptureDir(file))
	open := filepath.Join(base, "open")
	require.NoError(t, os.Mkdir(open, 0o755))
	require.NoError(t, os.Chmod(open, 0o755)) // #nosec G302 -- the test needs a directory others can use
	assert.Error(t, SetGrantCaptureDir(open))
}
