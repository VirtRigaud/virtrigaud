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

// Package answersigner is the per-host agent's host answer signer
// (development builds): a process of its own (vrtg-agent answer-signer),
// running as its own user, that holds the host answer key, a key separate
// from the host key that TLS uses, and signs host answers with it over a
// Unix socket that serves the agent's user only.
//
// Unlike the host key signer (package signer), which is a digest oracle,
// the answer signer is handed the whole message: a body type from the closed
// set of host-signed messages and the body. It refuses a body type outside
// that set, a body that is larger than a host answer may be, that does not
// decode as that type, that carries an unknown field anywhere, or that is
// not in the canonical (deterministic) encoding the agent signs; it then
// builds the domain-separated signature input itself
// (hostidentity.AnswerSignatureInput) and signs it. It never signs a digest,
// so the answer key cannot sign a TLS handshake, a certificate request or
// anything that is not a well-formed host answer, and the host key the TLS
// stack uses cannot sign an answer for an enrolment bound to an answer key
// (the manager verifies those under the answer key only).
//
// # What this does not protect against
//
// The answer signer cannot tell a true answer from a false one: it signs
// any well-formed answer the agent's user asks for. A compromise that runs
// code as the agent's user can therefore still have answers signed while it
// runs. What the separation buys is narrower: the TLS stack's signing path
// (the host key, reachable by unauthenticated peers through handshakes, and
// a digest oracle) cannot produce an answer signature; the answer key cannot
// be copied out of the agent process or used after it is gone; and only
// well-formed, domain-separated answers can be obtained, at a bounded rate,
// counted by body type. A compromise of root or of the answer signer's user
// defeats it. See docs/per-host-agent-development.md.
//
// # Protocol
//
// A connection carries one request and one response, each a frame: a 4-byte
// big-endian length N (at most MaxFrameBytes) and N payload bytes. A request
// is the protocol version byte, an operation byte and the operation's body;
// a response is the protocol version byte, a status byte and the body.
//
//	OpPublicKey  no body                                         -> the PKIX DER public key
//	OpSign       2-byte body type length, body type, the body   -> the ASN.1 DER low-S ECDSA signature
//
// Both ends check the peer's uid with SO_PEERCRED on every connection.
//
// It imports no Kubernetes package.
package answersigner

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
)

// Wire constants.
const (
	// Version is the protocol version byte.
	Version byte = 1
	// OpPublicKey asks for the public key.
	OpPublicKey byte = 1
	// OpSign asks for a signature over a host answer.
	OpSign byte = 2
	// MaxBodyTypeBytes bounds the body type.
	MaxBodyTypeBytes = hostidentity.MaxAnswerBodyTypeBytes
	// MaxBodyBytes bounds the body.
	MaxBodyBytes = hostidentity.MaxAnswerBodyBytes
	// MaxFrameBytes bounds the payload of a frame: a sign request with the
	// largest body type and body. A frame announcing more closes the
	// connection unread.
	MaxFrameBytes = 2 + 2 + MaxBodyTypeBytes + MaxBodyBytes
	// frameHeaderBytes is the size of the length prefix.
	frameHeaderBytes = 4
)

// Status is the status byte of a response.
type Status byte

// The response statuses.
const (
	// StatusOK: the request succeeded; the body is the answer.
	StatusOK Status = 0
	// StatusBadRequest: the request is malformed, names an operation that
	// does not exist, or asks for a signature over something that is not a
	// well-formed host answer.
	StatusBadRequest Status = 1
	// StatusRateLimited: the rate limit refused the request.
	StatusRateLimited Status = 2
	// StatusInternal: the signer could not sign. The body is empty.
	StatusInternal Status = 3
)

// String returns the status's name.
func (s Status) String() string {
	switch s {
	case StatusOK:
		return "ok"
	case StatusBadRequest:
		return "bad request"
	case StatusRateLimited:
		return "rate limited"
	case StatusInternal:
		return "internal error"
	}
	return fmt.Sprintf("status %d", byte(s))
}

// Timing, size and rate defaults.
const (
	// DefaultCallTimeout bounds one client call: connect, request, response.
	DefaultCallTimeout = 5 * time.Second
	// DefaultIOTimeout bounds the signer's work on one connection.
	DefaultIOTimeout = 5 * time.Second
	// DefaultMaxConns bounds the connections the signer serves at once.
	DefaultMaxConns = 16
	// DefaultSignsPerSecond is the sustained rate of signatures.
	DefaultSignsPerSecond = 50.0
	// DefaultSignBurst is the burst size.
	DefaultSignBurst = 100
	// DefaultLogInterval is the period of the activity summary.
	DefaultLogInterval = time.Minute
)

// Errors.
var (
	// ErrSigner is wrapped by every failure to sign with the answer signer:
	// it is down, refused the request, answered wrongly, or answered with a
	// signature that does not verify. A caller treats it as "no signature";
	// nothing is signed with another key instead.
	ErrSigner = errors.New("host answer signer")
	// ErrKey is wrapped when the signer's public key is not usable.
	ErrKey = errors.New("host answer signer serves an unusable key")
	// ErrUnavailable is wrapped, with ErrSigner, when the signer cannot be
	// reached or does not answer, or the peer is not the signer's user.
	ErrUnavailable = errors.New("host answer signer unavailable")
	// ErrRefused is wrapped, with ErrSigner, when the signer answered and
	// refused.
	ErrRefused = errors.New("host answer signer refused")
	// ErrDigest is returned by Client.Sign: the answer key never signs a
	// digest.
	ErrDigest = errors.New("the host answer key signs whole host answers only, never a digest")
	// ErrFrameTooLarge is returned for a frame longer than MaxFrameBytes.
	ErrFrameTooLarge = errors.New("frame too large")
)

// writeFrame writes payload as one frame.
func writeFrame(w io.Writer, payload []byte) error {
	if len(payload) > MaxFrameBytes {
		return ErrFrameTooLarge
	}
	buf := make([]byte, frameHeaderBytes+len(payload))
	binary.BigEndian.PutUint32(buf, uint32(len(payload))) // #nosec G115 -- bounded by MaxFrameBytes above
	copy(buf[frameHeaderBytes:], payload)
	_, err := w.Write(buf)
	return err
}

// readFrame reads one frame. A length above MaxFrameBytes is refused before
// any payload is read; a short payload is an error.
func readFrame(r io.Reader) ([]byte, error) {
	var hdr [frameHeaderBytes]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	n := binary.BigEndian.Uint32(hdr[:])
	if n > MaxFrameBytes {
		return nil, ErrFrameTooLarge
	}
	payload := make([]byte, n)
	if _, err := io.ReadFull(r, payload); err != nil {
		return nil, err
	}
	return payload, nil
}

// SignRequest returns the body of an OpSign request for body of bodyType.
func SignRequest(bodyType string, body []byte) ([]byte, error) {
	if len(bodyType) == 0 || len(bodyType) > MaxBodyTypeBytes || len(body) > MaxBodyBytes {
		return nil, fmt.Errorf("%w: a body type of %d bytes and a body of %d bytes", ErrSigner, len(bodyType), len(body))
	}
	req := make([]byte, 0, 4+len(bodyType)+len(body))
	req = append(req, Version, OpSign)
	req = binary.BigEndian.AppendUint16(req, uint16(len(bodyType))) // #nosec G115 -- bounded above
	req = append(req, bodyType...)
	return append(req, body...), nil
}
