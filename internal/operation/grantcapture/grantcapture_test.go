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

package grantcapture

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

func testEnvelope() *providerv1.OperationEnvelope {
	return &providerv1.OperationEnvelope{Request: []byte("request"),
		Grant: &providerv1.OperationGrant{Body: []byte("body"), Signature: []byte("sig"), SignerCertChain: [][]byte{[]byte("cert")}}}
}

// TestRecord_RoundTrip: a capture written to a file and read back holds the
// envelope byte for byte, and its name carries the time, the RPC and a digest.
func TestRecord_RoundTrip(t *testing.T) {
	at := time.Date(2026, 12, 20, 10, 11, 12, 13, time.UTC)
	rec, err := NewRecord(providerv1.Provider_Delete_FullMethodName, testEnvelope(), at)
	require.NoError(t, err)
	data, err := rec.Encode()
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), rec.FileName())
	require.NoError(t, os.WriteFile(path, data, 0o600))
	assert.True(t, strings.HasPrefix(rec.FileName(), "20261220T101112.000000013Z-delete-"))
	assert.True(t, strings.HasSuffix(rec.FileName(), FileSuffix))

	got, err := Read(path)
	require.NoError(t, err)
	assert.Equal(t, providerv1.Provider_Delete_FullMethodName, got.FullMethod)
	env := &providerv1.OperationEnvelope{}
	err = proto.Unmarshal(got.Envelope, env)
	require.NoError(t, err)
	assert.True(t, proto.Equal(testEnvelope(), env))
}

// TestNewRecord_Refusals: a capture needs a method and a grant.
func TestNewRecord_Refusals(t *testing.T) {
	_, err := NewRecord("", testEnvelope(), time.Now())
	assert.ErrorIs(t, err, ErrCapture)
	_, err = NewRecord("/x", nil, time.Now())
	assert.ErrorIs(t, err, ErrCapture)
	_, err = NewRecord("/x", &providerv1.OperationEnvelope{Request: []byte("r")}, time.Now())
	assert.ErrorIs(t, err, ErrCapture)
}

// TestRead_Refusals: an unreadable, malformed or grantless file is refused.
func TestRead_Refusals(t *testing.T) {
	dir := t.TempDir()
	_, err := Read(filepath.Join(dir, "missing"))
	assert.ErrorIs(t, err, ErrCapture)
	_, err = Read(dir)
	assert.ErrorIs(t, err, ErrCapture)
	for name, content := range map[string]string{"junk": "not json", "nomethod": `{"envelope":""}`,
		"nogrant": `{"fullMethod":"/x","envelope":""}`} {
		p := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(p, []byte(content), 0o600))
		_, err = Read(p)
		assert.ErrorIs(t, err, ErrCapture, name)
	}
}
