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
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/projectbeskar/virtrigaud/internal/agent/signer"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// bodyTypes is the closed set of messages a host signs, each with a
// constructor of its message: the answers to a request, an operation
// receipt and a certificate renewal request.
var bodyTypes = map[string]func() proto.Message{
	hostidentity.BodyTypeOperationAnswer:  func() proto.Message { return &providerv1.OperationAnswer{} },
	hostidentity.BodyTypeVMAnswer:         func() proto.Message { return &providerv1.VMAnswer{} },
	hostidentity.BodyTypeHostAnswer:       func() proto.Message { return &providerv1.HostAnswer{} },
	hostidentity.BodyTypeChallengeAnswer:  func() proto.Message { return &providerv1.ChallengeAnswer{} },
	hostidentity.BodyTypeAuthorityAnswer:  func() proto.Message { return &providerv1.AuthorityAnswer{} },
	hostidentity.BodyTypeOperationReceipt: func() proto.Message { return &providerv1.OperationReceipt{} },
	hostidentity.BodyTypeRenewalRequest:   func() proto.Message { return &providerv1.RenewalRequest{} },
}

// BodyTypes returns the body types the answer signer signs.
func BodyTypes() []string {
	out := make([]string, 0, len(bodyTypes))
	for t := range bodyTypes {
		out = append(out, t)
	}
	return out
}

// ServerOptions configures a Server.
type ServerOptions struct {
	// Key is the host answer key. Required; ECDSA P-256.
	Key *ecdsa.PrivateKey
	// AllowedUID is the only uid served: the agent's.
	AllowedUID uint32
	// Log receives structured events. Bodies, signatures and key material
	// are never logged; only counts are.
	Log logr.Logger
	// SignsPerSecond and SignBurst set the rate limit (DefaultSignsPerSecond
	// and DefaultSignBurst when zero).
	SignsPerSecond float64
	// SignBurst is the burst size.
	SignBurst int
	// MaxConns bounds the connections served at once (DefaultMaxConns when
	// zero).
	MaxConns int
	// IOTimeout bounds the work on one connection (DefaultIOTimeout when
	// zero).
	IOTimeout time.Duration
	// LogInterval is the period of the activity summary (DefaultLogInterval
	// when zero).
	LogInterval time.Duration
}

// Server is the answer signer: it signs well-formed host answers with the
// host answer key, over a Unix socket, for one uid.
type Server struct {
	o       ServerOptions
	log     logr.Logger
	key     *ecdsa.PrivateKey
	pubDER  []byte
	limiter *bucket
	now     func() time.Time
	// peerUID reads a connection's peer uid (signer.PeerUID; tests replace
	// it).
	peerUID func(net.Conn) (uint32, error)

	signed, limited, rejected, denied, overloaded atomic.Uint64
	byType                                        sync.Map // body type -> *atomic.Uint64
}

// NewServer returns a Server for o.
func NewServer(o ServerOptions) (*Server, error) {
	if o.Key == nil || o.Key.Curve != elliptic.P256() {
		return nil, errors.New("the host answer key must be an ECDSA P-256 private key")
	}
	if o.SignsPerSecond == 0 {
		o.SignsPerSecond = DefaultSignsPerSecond
	}
	if o.SignBurst == 0 {
		o.SignBurst = DefaultSignBurst
	}
	if o.SignsPerSecond < 0 || o.SignBurst < 1 {
		return nil, errors.New("the signing rate limit must be positive")
	}
	if o.MaxConns == 0 {
		o.MaxConns = DefaultMaxConns
	}
	if o.IOTimeout == 0 {
		o.IOTimeout = DefaultIOTimeout
	}
	if o.LogInterval == 0 {
		o.LogInterval = DefaultLogInterval
	}
	der, err := x509.MarshalPKIXPublicKey(&o.Key.PublicKey)
	if err != nil {
		return nil, fmt.Errorf("encode the public key: %w", err)
	}
	s := &Server{o: o, log: o.Log, key: o.Key, pubDER: der, now: time.Now, peerUID: signer.PeerUID}
	s.limiter = newBucket(o.SignsPerSecond, o.SignBurst, s.now())
	return s, nil
}

// Serve serves connections from lis until ctx ends or lis fails. It closes
// lis and returns after every connection is done; a stop returns nil. Every
// goroutine it starts ends with ctx or with its connection's deadline, and at
// most MaxConns run at once.
func (s *Server) Serve(ctx context.Context, lis net.Listener) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { _ = lis.Close() })
	defer stop()
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		s.summaries(ctx)
	}()
	sem := make(chan struct{}, s.o.MaxConns)
	var err error
	for {
		conn, aerr := lis.Accept()
		if aerr != nil {
			if ctx.Err() == nil {
				err = fmt.Errorf("accept: %w", aerr)
			}
			break
		}
		select {
		case sem <- struct{}{}:
		default:
			s.overloaded.Add(1)
			_ = conn.Close()
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			s.handle(conn)
		}()
	}
	cancel()
	_ = lis.Close()
	wg.Wait()
	s.log.Info("answer signer stopped", "signedTotal", s.signed.Load(), "rateLimitedTotal", s.limited.Load(),
		"rejectedTotal", s.rejected.Load(), "peerRefusedTotal", s.denied.Load(), "overloadedTotal", s.overloaded.Load())
	return err
}

// handle serves one connection: the peer check, one request, one response.
func (s *Server) handle(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	if err := conn.SetDeadline(s.now().Add(s.o.IOTimeout)); err != nil {
		return
	}
	uid, err := s.peerUID(conn)
	if err == nil {
		err = signer.CheckPeer(uid, s.o.AllowedUID)
	}
	if err != nil {
		s.denied.Add(1)
		s.log.V(1).Info("connection refused", "reason", "peer")
		return
	}
	req, err := readFrame(conn)
	if err != nil {
		s.rejected.Add(1)
		return
	}
	status, body := s.dispatch(req)
	if err := writeFrame(conn, append([]byte{Version, byte(status)}, body...)); err != nil {
		s.log.V(1).Info("response not delivered")
	}
}

// dispatch answers one request. It refuses anything it does not know.
func (s *Server) dispatch(req []byte) (Status, []byte) {
	if len(req) < 2 || req[0] != Version {
		s.rejected.Add(1)
		return StatusBadRequest, nil
	}
	switch req[1] {
	case OpPublicKey:
		if len(req) != 2 {
			s.rejected.Add(1)
			return StatusBadRequest, nil
		}
		return StatusOK, s.pubDER
	case OpSign:
		bodyType, body, err := ParseSignRequest(req[2:])
		if err != nil {
			s.rejected.Add(1)
			s.log.V(1).Info("sign request refused", "reason", err.Error())
			return StatusBadRequest, nil
		}
		if !s.limiter.allow(s.now()) {
			s.limited.Add(1)
			return StatusRateLimited, nil
		}
		sig, err := SignAnswer(s.key, bodyType, body)
		if err != nil {
			s.log.Error(errors.New("signing failed"), "sign")
			return StatusInternal, nil
		}
		s.signed.Add(1)
		s.count(bodyType)
		return StatusOK, sig
	}
	s.rejected.Add(1)
	return StatusBadRequest, nil
}

// count adds one signature of bodyType.
func (s *Server) count(bodyType string) {
	v, _ := s.byType.LoadOrStore(bodyType, &atomic.Uint64{})
	if c, ok := v.(*atomic.Uint64); ok {
		c.Add(1)
	}
}

// ParseSignRequest parses the body of an OpSign request and returns the body
// type and the body when they are a well-formed host answer: the body type
// is in the closed set, the body is at most MaxBodyBytes, decodes as that
// type with no unknown field in it or in any nested message, and is in the
// canonical (deterministic) encoding.
func ParseSignRequest(b []byte) (string, []byte, error) {
	if len(b) < 2 {
		return "", nil, errors.New("no body type")
	}
	n := int(binary.BigEndian.Uint16(b))
	if n == 0 || n > MaxBodyTypeBytes || len(b) < 2+n {
		return "", nil, errors.New("a body type of the wrong length")
	}
	bodyType, body := string(b[2:2+n]), b[2+n:]
	if err := CheckAnswer(bodyType, body); err != nil {
		return "", nil, err
	}
	return bodyType, body, nil
}

// CheckAnswer reports why body of bodyType is not a well-formed host answer
// (nil: it is). See ParseSignRequest.
func CheckAnswer(bodyType string, body []byte) error {
	mk, ok := bodyTypes[bodyType]
	if !ok {
		return fmt.Errorf("%q is not a host-signed body type", bodyType)
	}
	if len(body) > MaxBodyBytes {
		return fmt.Errorf("a body of %d bytes exceeds %d", len(body), MaxBodyBytes)
	}
	m := mk()
	if err := proto.Unmarshal(body, m); err != nil {
		return fmt.Errorf("the body does not decode as %s", bodyType)
	}
	if hasUnknown(m.ProtoReflect()) {
		return errors.New("the body carries an unknown field")
	}
	again, err := proto.MarshalOptions{Deterministic: true}.Marshal(m)
	if err != nil || !bytes.Equal(again, body) {
		return errors.New("the body is not in its canonical encoding")
	}
	return nil
}

// hasUnknown reports whether m or any message nested in it carries unknown
// fields.
func hasUnknown(m protoreflect.Message) bool {
	if len(m.GetUnknown()) != 0 {
		return true
	}
	found := false
	m.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		switch {
		case fd.IsList() && fd.Message() != nil:
			l := v.List()
			for i := 0; i < l.Len() && !found; i++ {
				found = hasUnknown(l.Get(i).Message())
			}
		case fd.IsMap() && fd.MapValue().Message() != nil:
			v.Map().Range(func(_ protoreflect.MapKey, mv protoreflect.Value) bool {
				found = hasUnknown(mv.Message())
				return !found
			})
		case !fd.IsList() && !fd.IsMap() && fd.Message() != nil:
			found = hasUnknown(v.Message())
		}
		return !found
	})
	return found
}

// SignAnswer signs body of bodyType with key: an ECDSA P-256 signature over
// SHA-256 of hostidentity.AnswerSignatureInput, ASN.1 DER, low-S, verified
// before it is returned. The caller has checked the answer (CheckAnswer).
func SignAnswer(key *ecdsa.PrivateKey, bodyType string, body []byte) ([]byte, error) {
	m, err := hostidentity.AnswerSignatureInput(bodyType, body)
	if err != nil {
		return nil, err
	}
	d := sha256.Sum256(m)
	sig, err := ecdsa.SignASN1(rand.Reader, key, d[:])
	if err != nil {
		return nil, err
	}
	if sig, err = grantverify.NormalizeLowS(sig, elliptic.P256()); err != nil {
		return nil, err
	}
	if !ecdsa.VerifyASN1(&key.PublicKey, d[:], sig) {
		return nil, errors.New("the signature does not verify")
	}
	return sig, nil
}

// summaries logs the counters every LogInterval while they change, and
// nothing about what was signed besides its body type.
func (s *Server) summaries(ctx context.Context) {
	t := time.NewTicker(s.o.LogInterval)
	defer t.Stop()
	var last [5]uint64
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			cur := [5]uint64{s.signed.Load(), s.limited.Load(), s.rejected.Load(), s.denied.Load(), s.overloaded.Load()}
			if cur == last {
				continue
			}
			kv := []any{"windowSeconds", int(s.o.LogInterval.Seconds()), "signed", cur[0] - last[0],
				"rateLimited", cur[1] - last[1], "rejected", cur[2] - last[2], "peerRefused", cur[3] - last[3],
				"overloaded", cur[4] - last[4], "signedTotal", cur[0]}
			s.byType.Range(func(k, v any) bool {
				if c, ok := v.(*atomic.Uint64); ok {
					if name, ok := k.(string); ok {
						kv = append(kv, "signedTotal/"+name, c.Load())
					}
				}
				return true
			})
			s.log.Info("answer signer activity", kv...)
			last = cur
		}
	}
}

// bucket is a token bucket: capacity burst, refilled at rate tokens per
// second, one token per signature.
type bucket struct {
	mu     sync.Mutex
	rate   float64
	burst  float64
	tokens float64
	last   time.Time
}

// newBucket returns a full bucket.
func newBucket(rate float64, burst int, now time.Time) *bucket {
	return &bucket{rate: rate, burst: float64(burst), tokens: float64(burst), last: now}
}

// allow takes a token at now and reports whether there was one.
func (b *bucket) allow(now time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if el := now.Sub(b.last).Seconds(); el > 0 {
		b.tokens = min(b.burst, b.tokens+el*b.rate)
		b.last = now
	}
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}
