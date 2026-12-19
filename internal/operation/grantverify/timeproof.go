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

package grantverify

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha512"
	"encoding/binary"
	"time"

	"github.com/cloudflare/roughtime/protocol"

	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// Time proofs (host-scoped fencing, development builds): an authenticated
// time source's Ed25519 signature over a host's time challenge nonce and
// its time, carried beside a time synchronisation grant
// (TimeSyncRequest.time_proofs). A host in clock probation after a reset
// leaves it only on a proof from a current pinned source that the reset's
// time sources do not include.
//
// A proof takes one of two forms. A Roughtime proof carries the reply of a
// Roughtime server (IETF draft-08 or draft-11 framing) to a request whose
// nonce is bound to the host's challenge (RoughtimeProofNonce): the host
// verifies the server's own signatures under the pinned long-term key, so
// the manager that relays the proof cannot make one up. A signed proof is
// the development stand-in: one Ed25519 signature by the pinned key over
// TimeProofSignatureInput, made by a key file on the manager.

// Time proof constants.
const (
	// TimeProofDomain starts the signature input of every time proof.
	TimeProofDomain = "virtrigaud.time-proof.v1\x00"
	// MaxTimeProofs bounds the proofs one time synchronisation carries.
	MaxTimeProofs = 4
	// MaxTimeProofRadius is the largest radius a proof may have.
	MaxTimeProofRadius = 10 * time.Second
	// RoughtimeProofDomain starts the input of a Roughtime proof's blind.
	RoughtimeProofDomain = "virtrigaud.roughtime-proof.v1\x00"
	// MaxRoughtimeReply bounds a Roughtime proof's reply.
	MaxRoughtimeReply = 2048
	// roughtimeNonceSize is the size of an IETF Roughtime nonce and blind.
	roughtimeNonceSize = 32
	// RoughtimeProtocolIETF and RoughtimeProtocolGoogle are the values of
	// TimeProof.roughtime_protocol.
	RoughtimeProtocolIETF   = "ietf"
	RoughtimeProtocolGoogle = "google"
)

// roughtimeVersions are the IETF Roughtime versions a proof may answer in;
// a proof may also answer in Google-Roughtime (googleVersions).
var (
	roughtimeVersions = []protocol.Version{protocol.VersionDraft11, protocol.VersionDraft08}
	googleVersions    = []protocol.Version{protocol.VersionGoogle}
)

// RoughtimeProofBlind is the blind of the Roughtime request a proof for
// source and the host's time challenge nonce is fetched with: SHA-512 over
// RoughtimeProofDomain, source's length (1 byte) and source, and nonce (all
// 64 bytes for Google-Roughtime; the first 32 for the IETF framing).
func RoughtimeProofBlind(source string, nonce []byte) []byte {
	h := sha512.New()
	h.Write([]byte(RoughtimeProofDomain))
	h.Write([]byte{byte(len(source))}) // #nosec G115 -- a time source name is at most 64 bytes (ValidTimeSourceName)
	h.Write([]byte(source))
	h.Write(nonce)
	return h.Sum(nil)
}

// RoughtimeProofNonce is the IETF nonce of that request: the Roughtime
// chain nonce of no previous reply and the first 32 bytes of
// RoughtimeProofBlind. A reply for it was signed after the host drew its
// challenge.
func RoughtimeProofNonce(source string, nonce []byte) []byte {
	n := make([]byte, roughtimeNonceSize)
	protocol.CalculateChainNonce(n, nil, RoughtimeProofBlind(source, nonce)[:roughtimeNonceSize])
	return n
}

// GoogleRoughtimeProofNonce is the Google-Roughtime nonce of that request:
// the chain nonce of no previous reply and all 64 bytes of
// RoughtimeProofBlind.
func GoogleRoughtimeProofNonce(source string, nonce []byte) []byte {
	n := make([]byte, sha512.Size)
	protocol.CalculateChainNonce(n, nil, RoughtimeProofBlind(source, nonce))
	return n
}

// RoughtimeRadiusMs is a signed radius as a proof's radius_ms: rounded up
// to a whole millisecond.
func RoughtimeRadiusMs(r time.Duration) uint32 {
	return uint32((r + time.Millisecond - 1) / time.Millisecond) // #nosec G115 -- callers bound r by MaxTimeProofRadius
}

// RuleTimeProof is the rule of a time proof that does not verify.
const RuleTimeProof Rule = "time_proof"

// TimeProofSignatureInput is the input a time source signs: TimeProofDomain,
// the source's length (1 byte) and name, the nonce, the midpoint as Unix
// nanoseconds (8 bytes, big-endian) and the radius in milliseconds (4
// bytes, big-endian).
func TimeProofSignatureInput(source string, nonce []byte, midpoint time.Time, radiusMs uint32) []byte {
	m := make([]byte, 0, len(TimeProofDomain)+1+len(source)+len(nonce)+12)
	m = append(m, TimeProofDomain...)
	m = append(m, byte(len(source))) // #nosec G115 -- a time source name is at most 64 bytes (ValidTimeSourceName)
	m = append(m, source...)
	m = append(m, nonce...)
	m = binary.BigEndian.AppendUint64(m, uint64(midpoint.UnixNano())) // #nosec G115 -- two's complement by definition
	return binary.BigEndian.AppendUint32(m, radiusMs)
}

// VerifiedTimeProof is a verified time proof.
type VerifiedTimeProof struct {
	// Source names the time source.
	Source string
	// Midpoint and Radius bound the proven time.
	Midpoint time.Time
	Radius   time.Duration
}

// VerifyTimeProof verifies p as a proof for the time challenge nonce by a
// time source pinned in pins and current at wall: a valid source name, the
// nonce, a valid midpoint, a radius of at most MaxTimeProofRadius and an
// Ed25519 signature by the pinned key over TimeProofSignatureInput. The
// agreement of the proven time with the host's clocks is the caller's.
func VerifyTimeProof(p *providerv1.TimeProof, pins []ClockPin, nonce []byte, wall time.Time) (VerifiedTimeProof, *Refusal) {
	if r := walkMessage(p.ProtoReflect(), "TimeProof"); r != nil {
		return VerifiedTimeProof{}, r
	}
	src := p.GetSource()
	switch {
	case !ValidTimeSourceName(src):
		return VerifiedTimeProof{}, mismatch(RuleTimeProof, "the time proof names no valid time source")
	case len(nonce) != IDLen || !bytes.Equal(p.GetNonce(), nonce):
		return VerifiedTimeProof{}, mismatch(RuleTimeProof, "the time proof is for another challenge")
	case p.GetMidpoint() == nil || p.GetMidpoint().CheckValid() != nil:
		return VerifiedTimeProof{}, mismatch(RuleTimeProof, "the time proof has no valid midpoint")
	case time.Duration(p.GetRadiusMs())*time.Millisecond > MaxTimeProofRadius && !mutationOff(guardTimeProofRadius):
		return VerifiedTimeProof{}, mismatch(RuleTimeProof, "the time proof's radius is above %s", MaxTimeProofRadius)
	}
	var key []byte
	for _, pin := range pins {
		if pin.Name == src && pin.Current(wall) && len(pin.Key) == ed25519.PublicKeySize {
			key = pin.Key
		}
	}
	if key == nil {
		return VerifiedTimeProof{}, unauthenticated(RuleTimeProof, "the time proof's source is not a current pinned time source")
	}
	if len(p.GetRoughtimeReply()) > 0 {
		return verifyRoughtimeProof(p, ed25519.PublicKey(key))
	}
	in := TimeProofSignatureInput(src, p.GetNonce(), p.GetMidpoint().AsTime(), p.GetRadiusMs())
	if !ed25519.Verify(ed25519.PublicKey(key), in, p.GetSignature()) {
		return VerifiedTimeProof{}, unauthenticated(RuleTimeProof, "the time proof's signature does not verify")
	}
	return VerifiedTimeProof{Source: src, Midpoint: p.GetMidpoint().AsTime(),
		Radius: time.Duration(p.GetRadiusMs()) * time.Millisecond}, nil
}

// verifyRoughtimeProof verifies a Roughtime proof p under the pinned key:
// no signature beside the reply, a reply of at most MaxRoughtimeReply bytes
// that verifies under key for RoughtimeProofNonce of the proof's source and
// challenge (the delegation, its window, the response signature and the
// Merkle path) in the IETF framing when the proof names "ietf", or for
// GoogleRoughtimeProofNonce in Google-Roughtime when it names "google" (one
// protocol, never a fallback), a signed radius of at most
// MaxTimeProofRadius, and the proof's midpoint exactly the signed one and
// its radius_ms the signed radius rounded up (RoughtimeRadiusMs).
func verifyRoughtimeProof(p *providerv1.TimeProof, key ed25519.PublicKey) (VerifiedTimeProof, *Refusal) {
	reply := p.GetRoughtimeReply()
	switch {
	case len(p.GetSignature()) != 0:
		return VerifiedTimeProof{}, mismatch(RuleTimeProof, "the time proof carries both a Roughtime reply and a signature")
	case len(reply) > MaxRoughtimeReply:
		return VerifiedTimeProof{}, mismatch(RuleTimeProof, "the time proof's Roughtime reply is above %d bytes", MaxRoughtimeReply)
	}
	var versions []protocol.Version
	var nonce []byte
	switch p.GetRoughtimeProtocol() {
	case RoughtimeProtocolIETF:
		versions, nonce = roughtimeVersions, RoughtimeProofNonce(p.GetSource(), p.GetNonce())
	case RoughtimeProtocolGoogle:
		versions, nonce = googleVersions, GoogleRoughtimeProofNonce(p.GetSource(), p.GetNonce())
	default:
		return VerifiedTimeProof{}, mismatch(RuleTimeProof, "the time proof names no Roughtime protocol")
	}
	if mutationOff(guardTimeProofRoughtimeBinding) {
		nonce = roughtimeReplyNonce(reply)
	}
	mid, rad, err := protocol.VerifyReply(versions, reply, key, nonce)
	if err != nil {
		return VerifiedTimeProof{}, unauthenticated(RuleTimeProof, "the time proof's Roughtime reply does not verify for the "+
			"challenge under the pinned key")
	}
	if rad > MaxTimeProofRadius && !mutationOff(guardTimeProofRadius) {
		return VerifiedTimeProof{}, mismatch(RuleTimeProof, "the time proof's radius is above %s", MaxTimeProofRadius)
	}
	if (!mid.Equal(p.GetMidpoint().AsTime()) || p.GetRadiusMs() != RoughtimeRadiusMs(rad)) &&
		!mutationOff(guardTimeProofRoughtimeFields) {
		return VerifiedTimeProof{}, mismatch(RuleTimeProof, "the time proof's midpoint or radius is not the one its Roughtime "+
			"reply signs")
	}
	return VerifiedTimeProof{Source: p.GetSource(), Midpoint: mid.UTC(), Radius: rad}, nil
}

// roughtimeReplyNonce is the nonce a reply names (nil when it names none);
// only a mutation test build reads it, in place of the challenge's.
func roughtimeReplyNonce(reply []byte) []byte {
	const frame = 12 // "ROUGHTIM" and a 4-byte length
	if len(reply) >= frame && bytes.HasPrefix(reply, []byte("ROUGHTIM")) {
		reply = reply[frame:]
	}
	msg, err := protocol.Decode(reply)
	if err != nil {
		return nil
	}
	return msg[binary.LittleEndian.Uint32([]byte("NONC"))]
}
