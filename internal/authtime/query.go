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

package authtime

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"time"

	"github.com/cloudflare/roughtime/protocol"
)

// Query bounds.
const (
	// NonceSize is the size of an IETF Roughtime nonce and blind.
	NonceSize = 32
	// GoogleNonceSize is the size of a Google-Roughtime nonce and blind.
	GoogleNonceSize = 64
	// MaxReplySize bounds a reply: a server never answers with more than
	// the request (protocol.MinRequestSize), and a reply above this is
	// refused, not truncated.
	MaxReplySize = 2048
	// DefaultQueryTimeout bounds a query whose context has no deadline.
	DefaultQueryTimeout = 5 * time.Second
)

// Versions are the IETF Roughtime versions VirtRigaud speaks, most
// preferred first: the framing of draft-11 and draft-08 (ProtocolIETF).
var Versions = []protocol.Version{protocol.VersionDraft11, protocol.VersionDraft08}

// Result labels of virtrigaud_authtime_queries_total: why a query failed,
// or ResultOK.
const (
	// ResultOK: the reply verified and met every bound.
	ResultOK = "ok"
	// ResultUnreachable: no reply (a network error, a timeout, an oversized
	// datagram).
	ResultUnreachable = "unreachable"
	// ResultInvalid: the reply does not verify under the pinned key for the
	// request's nonce (a bad signature, a wrong key, another nonce, a
	// malformed reply, a midpoint outside the delegation).
	ResultInvalid = "invalid"
	// ResultRadius: the reply's radius is above the maximum.
	ResultRadius = "radius"
	// ResultRoundTrip: the reply took longer than the maximum round trip.
	ResultRoundTrip = "round_trip"
	// ResultBelowFloor: the reply lies wholly before the persisted floor.
	ResultBelowFloor = "below_floor"
)

// QueryError is a failed query of one source.
type QueryError struct {
	// Source names the source.
	Source string
	// Result is the failure's result label.
	Result string
	// Err is the cause.
	Err error
}

// Error implements error.
func (e *QueryError) Error() string {
	return fmt.Sprintf("time source %s: %s: %v", e.Source, e.Result, e.Err)
}

// Unwrap returns the cause.
func (e *QueryError) Unwrap() error { return e.Err }

// Exchange is one request and its reply.
type Exchange struct {
	// Reply is the datagram received.
	Reply []byte
	// Peer is the address the reply came from.
	Peer string
	// RoundTrip is the time from sending the request to receiving the
	// reply, on the monotonic clock.
	RoundTrip time.Duration
}

// Transport sends a Roughtime request and returns the reply.
type Transport interface {
	// Exchange sends request to address and returns the reply.
	Exchange(ctx context.Context, address string, request []byte) (Exchange, error)
}

// UDPTransport is the Roughtime transport over UDP.
type UDPTransport struct{}

// Exchange implements Transport: one datagram out and one back on a
// connected socket (the kernel drops datagrams from any other address),
// within the context's deadline or DefaultQueryTimeout, measuring the round
// trip on the monotonic clock. A reply above MaxReplySize is refused.
func (UDPTransport) Exchange(ctx context.Context, address string, request []byte) (Exchange, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "udp", address)
	if err != nil {
		return Exchange{}, err
	}
	defer func() { _ = conn.Close() }()
	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(DefaultQueryTimeout)
	}
	if err := conn.SetDeadline(deadline); err != nil {
		return Exchange{}, err
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Now()) })
	defer stop()
	start := time.Now()
	if _, err := conn.Write(request); err != nil {
		return Exchange{}, err
	}
	buf := make([]byte, MaxReplySize+1)
	n, err := conn.Read(buf)
	rtt := time.Since(start)
	if err != nil {
		return Exchange{}, err
	}
	if n > MaxReplySize {
		return Exchange{}, fmt.Errorf("a reply of more than %d bytes", MaxReplySize)
	}
	return Exchange{Reply: buf[:n], Peer: conn.RemoteAddr().String(), RoundTrip: rtt}, nil
}

// Evidence is one verified Roughtime exchange, kept so that anyone holding
// the source's public key can verify it again (VerifyEvidence): the
// previous reply of its chain and the blind the nonce is derived from, the
// nonce and the server's signed reply.
type Evidence struct {
	// Source names the source; Operator is its independence domain.
	Source   string `json:"source"`
	Operator string `json:"operator"`
	// Protocol is the source's protocol (ProtocolIETF or ProtocolGoogle).
	Protocol string `json:"protocol"`
	// PublicKey is the source's long-term public key.
	PublicKey []byte `json:"publicKey"`
	// Prev is the previous reply of the chain (empty for the first).
	Prev []byte `json:"prev,omitempty"`
	// Blind is the blinding value; Nonce = ChainNonce(Prev, Blind).
	Blind []byte `json:"blind"`
	// Nonce is the request's nonce.
	Nonce []byte `json:"nonce"`
	// Reply is the server's reply, as received.
	Reply []byte `json:"reply"`
	// Midpoint and Radius are what the reply signs.
	Midpoint time.Time     `json:"midpoint"`
	Radius   time.Duration `json:"radius"`
	// RoundTrip is the measured round trip (not signed: the client's
	// measurement).
	RoundTrip time.Duration `json:"roundTrip"`
	// Peer is the address the reply came from.
	Peer string `json:"peer"`

	// received is when the reply was received, on the monotonic clock.
	received time.Duration
}

// ChainNonce is the nonce of a request chained to prev (empty for the first
// of a chain) with blind: SHA-512(SHA-512(prev) || blind), truncated to the
// blind's size (the Roughtime chaining rule).
func ChainNonce(prev, blind []byte) []byte {
	n := make([]byte, len(blind))
	protocol.CalculateChainNonce(n, prev, blind)
	return n
}

// Query asks src for the time with a request chained to prev, blinded with
// blind (random when nil; NonceSizeOf the source's protocol), and verifies the reply under src's pinned key
// for that request's nonce. It checks neither radius nor round trip (the
// Clock does); mono reads the monotonic clock.
func Query(ctx context.Context, t Transport, src Source, blind, prev []byte, mono func() time.Duration) (Evidence, error) {
	fail := func(result string, err error) (Evidence, error) {
		return Evidence{}, &QueryError{Source: src.Name, Result: result, Err: err}
	}
	if len(src.key) == 0 {
		return fail(ResultInvalid, errors.New("the source has no validated key"))
	}
	if src.Protocol == "" {
		src.Protocol = ProtocolIETF
	}
	size := NonceSizeOf(src.Protocol)
	if blind == nil {
		blind = make([]byte, size)
		if _, err := rand.Read(blind); err != nil {
			return fail(ResultUnreachable, fmt.Errorf("draw a blind: %w", err))
		}
	}
	if len(blind) != size {
		return fail(ResultInvalid, fmt.Errorf("a blind of %d bytes, %d expected", len(blind), size))
	}
	nonce, _, req, err := protocol.CreateRequest(src.versions(), bytes.NewReader(blind), prev, src.key)
	if err != nil {
		return fail(ResultInvalid, fmt.Errorf("build the request: %w", err))
	}
	x, err := t.Exchange(ctx, src.Address, req)
	if err != nil {
		return fail(ResultUnreachable, err)
	}
	received := mono()
	if len(x.Reply) > MaxReplySize {
		return fail(ResultUnreachable, fmt.Errorf("a reply of more than %d bytes", MaxReplySize))
	}
	mid, rad, err := protocol.VerifyReply(src.versions(), x.Reply, src.key, nonce)
	if err != nil {
		return fail(ResultInvalid, err)
	}
	return Evidence{Source: src.Name, Operator: src.Operator, Protocol: src.Protocol, PublicKey: append([]byte(nil), src.key...),
		Prev: append([]byte(nil), prev...), Blind: append([]byte(nil), blind...), Nonce: nonce,
		Reply: append([]byte(nil), x.Reply...), Midpoint: mid.UTC(), Radius: rad, RoundTrip: x.RoundTrip, Peer: x.Peer,
		received: received}, nil
}
