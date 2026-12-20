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
	"crypto/sha256"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"time"

	"github.com/projectbeskar/virtrigaud/internal/agent/signer"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
)

// ClientOptions configures a Client.
type ClientOptions struct {
	// Socket is the path of the answer signer's Unix socket.
	Socket string
	// ServerUID is the only uid the answer signer may have: its user's.
	ServerUID uint32
	// Lifetime is the context of the Client: when it ends every call fails.
	// Nil uses the context given to Connect.
	Lifetime context.Context //nolint:containedctx // the signing interface carries no context; this is the Client's lifetime
	// Timeout bounds one call (DefaultCallTimeout when zero).
	Timeout time.Duration
	// peerUID reads a connection's peer uid (signer.PeerUID; tests replace
	// it).
	peerUID func(net.Conn) (uint32, error)
}

// Client is the agent's view of the host answer key. SignMessage sends a
// whole host answer to the answer signer and returns its verified
// signature; Sign, the crypto.Signer method, refuses every digest, so a
// Client in the place of a host key never signs a TLS handshake or anything
// else. It never holds the private key.
//
// Each call opens its own connection, checks the signer's uid, sends one
// request, reads one response and closes the connection: a signer that
// restarts is reached again on the next call, and one that is away fails
// the call (ErrSigner, ErrUnavailable). Nothing is ever signed locally.
type Client struct {
	ctx context.Context //nolint:containedctx // the signing interface carries no context; this is the Client's lifetime
	o   ClientOptions
	pub *ecdsa.PublicKey
}

var _ crypto.Signer = (*Client)(nil)

// Connect returns a Client for the answer signer at o.Socket after fetching
// and checking its public key (ECDSA P-256).
func Connect(ctx context.Context, o ClientOptions) (*Client, error) {
	if o.Timeout == 0 {
		o.Timeout = DefaultCallTimeout
	}
	if o.peerUID == nil {
		o.peerUID = signer.PeerUID
	}
	if o.Lifetime == nil {
		o.Lifetime = ctx
	}
	c := &Client{ctx: o.Lifetime, o: o}
	body, err := c.call(ctx, []byte{Version, OpPublicKey})
	if err != nil {
		return nil, err
	}
	pk, err := x509.ParsePKIXPublicKey(body)
	if err != nil {
		return nil, fmt.Errorf("%w: %w: the public key does not decode", ErrSigner, ErrKey)
	}
	pub, ok := pk.(*ecdsa.PublicKey)
	if !ok || pub.Curve != elliptic.P256() {
		return nil, fmt.Errorf("%w: %w: the public key is not ECDSA P-256", ErrSigner, ErrKey)
	}
	c.pub = pub
	return c, nil
}

// ConnectWithRetry is Connect, tried again every retryEvery until it
// succeeds or ctx ends (the start-up, when the signer may still be
// starting). A failure that waiting cannot cure (the key is unusable, or the
// peer is not the signer's user) ends it at once.
func ConnectWithRetry(ctx context.Context, o ClientOptions, retryEvery time.Duration, onRetry func(error)) (*Client, error) {
	for {
		c, err := Connect(ctx, o)
		if err == nil {
			return c, nil
		}
		if errors.Is(err, ErrKey) || errors.Is(err, signer.ErrPeer) {
			return nil, err
		}
		if onRetry != nil && ctx.Err() == nil {
			onRetry(err)
		}
		t := time.NewTimer(retryEvery)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, err
		case <-t.C:
		}
	}
}

// Public implements crypto.Signer: the host answer key.
func (c *Client) Public() crypto.PublicKey { return c.pub }

// Sign implements crypto.Signer and refuses: the answer key signs whole
// host answers only (SignMessage).
func (c *Client) Sign(io.Reader, []byte, crypto.SignerOpts) ([]byte, error) {
	return nil, fmt.Errorf("%w: %w", ErrSigner, ErrDigest)
}

// SignMessage returns the answer signer's signature over body of bodyType
// (ASN.1 DER, low-S), verified against the answer key over the signature
// input the manager verifies.
func (c *Client) SignMessage(bodyType string, body []byte) ([]byte, error) {
	if err := c.ctx.Err(); err != nil {
		return nil, fmt.Errorf("%w: %w: %v", ErrSigner, ErrUnavailable, err)
	}
	req, err := SignRequest(bodyType, body)
	if err != nil {
		return nil, err
	}
	sig, err := c.call(c.ctx, req)
	if err != nil {
		return nil, err
	}
	m, err := hostidentity.AnswerSignatureInput(bodyType, body)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrSigner, err)
	}
	d := sha256.Sum256(m)
	if !grantverify.IsLowS(sig, elliptic.P256()) || !ecdsa.VerifyASN1(c.pub, d[:], sig) {
		return nil, fmt.Errorf("%w: the signature does not verify", ErrSigner)
	}
	return sig, nil
}

// call sends one request and returns the body of an OK response.
func (c *Client) call(ctx context.Context, req []byte) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, c.o.Timeout)
	defer cancel()
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", c.o.Socket)
	if err != nil {
		return nil, fmt.Errorf("%w: %w: connect: %v", ErrSigner, ErrUnavailable, err)
	}
	defer func() { _ = conn.Close() }()
	if dl, ok := ctx.Deadline(); ok {
		if err := conn.SetDeadline(dl); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrSigner, err)
		}
	}
	uid, err := c.o.peerUID(conn)
	if err == nil {
		err = signer.CheckPeer(uid, c.o.ServerUID)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %w: %w", ErrSigner, ErrUnavailable, err)
	}
	if err := writeFrame(conn, req); err != nil {
		return nil, fmt.Errorf("%w: %w: send: %v", ErrSigner, ErrUnavailable, err)
	}
	resp, err := readFrame(conn)
	if err != nil {
		return nil, fmt.Errorf("%w: %w: receive: %v", ErrSigner, ErrUnavailable, err)
	}
	if len(resp) < 2 || resp[0] != Version {
		return nil, fmt.Errorf("%w: malformed response", ErrSigner)
	}
	if st := Status(resp[1]); st != StatusOK {
		return nil, fmt.Errorf("%w: %w: the answer signer answered: %s", ErrSigner, ErrRefused, st)
	}
	return resp[2:], nil
}
