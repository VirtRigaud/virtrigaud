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

package answersigner

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/agent/signer"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// The uids the tests pretend the peers have.
const (
	agentUID  = 1001
	signerUID = 1002
)

// env is an answer signer serving on a socket in a temporary directory.
type env struct {
	key    *ecdsa.PrivateKey
	srv    *Server
	socket string
	// peerOfClient is the uid the server sees for every connection.
	peerOfClient uint32
}

// newEnv starts a signer whose peers appear as peerOfClient.
func newEnv(t *testing.T, o ServerOptions, peerOfClient uint32) *env {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	o.Key, o.AllowedUID, o.Log = key, agentUID, logr.Discard()
	srv, err := NewServer(o)
	require.NoError(t, err)
	e := &env{key: key, srv: srv, peerOfClient: peerOfClient}
	srv.peerUID = func(net.Conn) (uint32, error) { return e.peerOfClient, nil }
	dir, err := os.MkdirTemp("", "as")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	e.socket = filepath.Join(dir, "s.sock")
	lis, err := net.Listen("unix", e.socket)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx, lis) }()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	return e
}

// client connects to e as a client that sees the server as serverUID.
func (e *env) client(t *testing.T, serverUID uint32) (*Client, error) {
	t.Helper()
	return Connect(context.Background(), ClientOptions{Socket: e.socket, ServerUID: signerUID,
		peerUID: func(net.Conn) (uint32, error) { return serverUID, nil }})
}

// hostAnswer is a canonical HostAnswer body.
func hostAnswer(t *testing.T) []byte {
	t.Helper()
	b, err := proto.MarshalOptions{Deterministic: true}.Marshal(&providerv1.HostAnswer{
		Context: &providerv1.AnswerContext{Nonce: make([]byte, 16), ProviderUid: "p", HostId: "h"}, AgentVersion: "dev",
		GrantVersions: []uint32{2}})
	require.NoError(t, err)
	return b
}

// A well-formed answer is signed under the answer key over the
// domain-separated signature input the manager verifies; the client checks
// the signature; the public key is the server's.
func TestSignMessage(t *testing.T) {
	e := newEnv(t, ServerOptions{}, agentUID)
	c, err := e.client(t, signerUID)
	require.NoError(t, err)
	assert.True(t, e.key.PublicKey.Equal(c.Public()))
	body := hostAnswer(t)
	for _, bt := range []string{hostidentity.BodyTypeHostAnswer} {
		sig, err := c.SignMessage(bt, body)
		require.NoError(t, err)
		m, err := hostidentity.AnswerSignatureInput(bt, body)
		require.NoError(t, err)
		d := sha256.Sum256(m)
		assert.True(t, ecdsa.VerifyASN1(&e.key.PublicKey, d[:], sig))
		raw := sha256.Sum256(body)
		assert.False(t, ecdsa.VerifyASN1(&e.key.PublicKey, raw[:], sig), "the body alone is never what is signed")
	}
	// Every body type of the closed set is accepted when well formed.
	for _, bt := range BodyTypes() {
		_, err := c.SignMessage(bt, nil)
		require.NoError(t, err, bt)
	}
}

// The signer serves the agent's uid only: a connection from any other uid is
// closed unanswered; and a client refuses a signer of another uid.
func TestPeerChecks(t *testing.T) {
	e := newEnv(t, ServerOptions{}, 4242)
	_, err := e.client(t, signerUID)
	require.ErrorIs(t, err, ErrUnavailable, "the signer refuses another uid than the agent's")

	e = newEnv(t, ServerOptions{}, agentUID)
	_, err = e.client(t, 4243)
	require.ErrorIs(t, err, ErrUnavailable)
	require.ErrorIs(t, err, signer.ErrPeer, "the client refuses a signer of another uid")
}

// The answer key never signs a digest, and a client whose signer is gone
// fails closed: nothing is signed locally.
func TestClientFailsClosed(t *testing.T) {
	e := newEnv(t, ServerOptions{}, agentUID)
	c, err := e.client(t, signerUID)
	require.NoError(t, err)
	d := sha256.Sum256([]byte("a TLS 1.3 handshake transcript"))
	_, err = c.Sign(rand.Reader, d[:], crypto.SHA256)
	require.ErrorIs(t, err, ErrDigest)

	require.NoError(t, os.Remove(e.socket))
	_, err = c.SignMessage(hostidentity.BodyTypeHostAnswer, hostAnswer(t))
	require.ErrorIs(t, err, ErrSigner)
	require.ErrorIs(t, err, ErrUnavailable)
	_, err = Connect(context.Background(), ClientOptions{Socket: e.socket, ServerUID: signerUID})
	require.ErrorIs(t, err, ErrUnavailable)
}

// Every request that is not a well-formed host answer is refused.
func TestParseSignRequest_Refusals(t *testing.T) {
	body := hostAnswer(t)
	unknown := protowire.AppendVarint(protowire.AppendTag(append([]byte(nil), body...), 999, protowire.VarintType), 1)
	// A nested unknown field: inside the context message (field 1).
	ctx, err := proto.Marshal(&providerv1.AnswerContext{Nonce: make([]byte, 16)})
	require.NoError(t, err)
	ctx = protowire.AppendVarint(protowire.AppendTag(ctx, 77, protowire.VarintType), 5)
	nested := protowire.AppendBytes(protowire.AppendTag(nil, 1, protowire.BytesType), ctx)
	// Not canonical: the agent version (field 2) before the context (1).
	ver := protowire.AppendString(protowire.AppendTag(nil, 2, protowire.BytesType), "dev")
	reordered := append(ver, protowire.AppendBytes(protowire.AppendTag(nil, 1, protowire.BytesType), mustMarshal(t,
		&providerv1.AnswerContext{Nonce: make([]byte, 16)}))...)
	req := func(bt string, b []byte) []byte {
		out := binary.BigEndian.AppendUint16(nil, uint16(len(bt))) //nolint:gosec // test input, bounded
		return append(append(out, bt...), b...)
	}
	for name, r := range map[string][]byte{
		"empty":                        nil,
		"one byte":                     {0},
		"no body type":                 req("", body),
		"type length beyond the frame": append(binary.BigEndian.AppendUint16(nil, 60), "provider.v1"...),
		"not a host-signed type":       req("provider.v1.EALRecord", body),
		"a grant":                      req("provider.v1.GrantBody", body),
		"a raw digest":                 req("sha256", make([]byte, 32)),
		"oversized":                    req(hostidentity.BodyTypeHostAnswer, make([]byte, MaxBodyBytes+1)),
		"does not decode":              req(hostidentity.BodyTypeHostAnswer, []byte{0xff, 0xff, 0xff}),
		"unknown field":                req(hostidentity.BodyTypeHostAnswer, unknown),
		"nested unknown field":         req(hostidentity.BodyTypeHostAnswer, nested),
		"not canonical":                req(hostidentity.BodyTypeHostAnswer, reordered),
		"type of another case":         req("Provider.v1.HostAnswer", body),
		"type with a trailing zero":    req(hostidentity.BodyTypeHostAnswer+"\x00", body),
		"a TLS handshake transcript":   req(hostidentity.BodyTypeHostAnswer, []byte("\x20\x20\x20\x20TLS 1.3, server CertificateVerify\x00")),
		"an authority-signed prefix":   req(hostidentity.BodyTypeHostAnswer, []byte("virtrigaud.authority-signed.v1\x00")),
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := ParseSignRequest(r)
			require.Error(t, err)
		})
	}
	bt, b, err := ParseSignRequest(req(hostidentity.BodyTypeHostAnswer, body))
	require.NoError(t, err)
	assert.Equal(t, hostidentity.BodyTypeHostAnswer, bt)
	assert.Equal(t, body, b)
}

// The wire refusals: another version, an unknown operation, a public key
// request with a body, and a malformed sign request; and the rate limit.
func TestDispatch(t *testing.T) {
	e := newEnv(t, ServerOptions{SignsPerSecond: 0.001, SignBurst: 1}, agentUID)
	for name, r := range map[string][]byte{
		"empty": nil, "version 2": {2, OpPublicKey}, "unknown op": {Version, 9}, "public key with a body": {Version, OpPublicKey, 0},
		"sign without body": {Version, OpSign},
	} {
		st, _ := e.srv.dispatch(r)
		assert.Equal(t, StatusBadRequest, st, name)
	}
	ok, err := SignRequest(hostidentity.BodyTypeHostAnswer, hostAnswer(t))
	require.NoError(t, err)
	st, _ := e.srv.dispatch(ok)
	require.Equal(t, StatusOK, st)
	st, _ = e.srv.dispatch(ok)
	assert.Equal(t, StatusRateLimited, st)
	assert.Equal(t, uint64(1), e.srv.signed.Load())
	_, err = SignRequest("", nil)
	require.Error(t, err)
}

// A frame announcing more than MaxFrameBytes is refused unread.
func TestFrames(t *testing.T) {
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], MaxFrameBytes+1)
	_, err := readFrame(bytesReader(hdr[:]))
	require.ErrorIs(t, err, ErrFrameTooLarge)
	require.ErrorIs(t, writeFrame(discard{}, make([]byte, MaxFrameBytes+1)), ErrFrameTooLarge)
}

// Keygen makes the key once and writes its public half; a second run keeps
// the key and refuses to replace the public key file.
func TestKeygen(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0o700))
	uid := signer.EUID()
	pub, created, err := Keygen(filepath.Join(dir, "answer.key"), filepath.Join(dir, "answer.pub"), uid)
	require.NoError(t, err)
	assert.True(t, created)
	again, created, err := Keygen(filepath.Join(dir, "answer.key"), "", uid)
	require.NoError(t, err)
	assert.False(t, created)
	assert.True(t, pub.Equal(again))
	_, _, err = Keygen(filepath.Join(dir, "answer.key"), filepath.Join(dir, "answer.pub"), uid)
	require.Error(t, err, "the public key file is never replaced")
}

func mustMarshal(t *testing.T, m proto.Message) []byte {
	t.Helper()
	b, err := proto.Marshal(m)
	require.NoError(t, err)
	return b
}

// bytesReader is a reader over b.
type bytesReader []byte

func (b bytesReader) Read(p []byte) (int, error) {
	if len(b) == 0 {
		return 0, errors.New("eof")
	}
	return copy(p, b), nil
}

// discard is a writer that drops everything.
type discard struct{}

func (discard) Write(p []byte) (int, error) { return len(p), nil }
