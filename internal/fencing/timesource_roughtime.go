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

package fencing

import (
	"context"
	"fmt"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/projectbeskar/virtrigaud/internal/authtime"
	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// Roughtime time sources: the authenticated time clock's reset sources as
// ResetTimeSources (the reset floor is read from a fresh agreement of the
// configured quorum) and its proof sources as time provers (a reply bound
// to the host's time challenge, relayed for the host to verify).

// RoughtimeTimeSource is a reset time source read through the
// authenticated time clock.
type RoughtimeTimeSource struct {
	clock *authtime.Clock
	src   authtime.Source
}

var _ IndependentTimeSource = (*RoughtimeTimeSource)(nil)

// Name implements ResetTimeSource.
func (s *RoughtimeTimeSource) Name() string { return s.src.Name }

// KeyDigest implements ResetTimeSource: the SHA-256 digest of the server's
// long-term public key, the key hosts pin for it.
func (s *RoughtimeTimeSource) KeyDigest() []byte { return s.src.KeyDigest() }

// IndependenceDomain implements IndependentTimeSource: the configured
// operator.
func (s *RoughtimeTimeSource) IndependenceDomain() string { return s.src.Operator }

// ReadTime implements ResetTimeSource: the source's verified reading in a
// fresh agreement of the reset sources, extrapolated to now. It fails when
// the sources do not agree, when the agreement lies before the persisted
// floor, or when this source did not answer within bounds.
func (s *RoughtimeTimeSource) ReadTime(ctx context.Context) (TimeReading, error) {
	i, err := s.clock.SourceInterval(ctx, s.src.Name)
	if err != nil {
		return TimeReading{}, err
	}
	return TimeReading{Midpoint: i.Midpoint().UTC(), Radius: i.Radius()}, nil
}

// RoughtimeProver proves the time to a host in clock probation with a
// Roughtime reply bound to the host's time challenge.
type RoughtimeProver struct {
	clock *authtime.Clock
	name  string
}

// Name names the source as hosts pin it.
func (p *RoughtimeProver) Name() string { return p.name }

// Prove queries the proof source with the blind of the host's challenge
// nonce (grantverify.RoughtimeProofBlind) and returns the time proof that
// carries the reply.
func (p *RoughtimeProver) Prove(ctx context.Context, nonce []byte) (*providerv1.TimeProof, error) {
	if len(nonce) != grantverify.IDLen {
		return nil, fmt.Errorf("time source %s: a time challenge nonce of %d bytes", p.name, len(nonce))
	}
	ev, err := p.clock.Prove(ctx, p.name, grantverify.RoughtimeProofBlind(p.name, nonce))
	if err != nil {
		return nil, err
	}
	if ev.Radius < 0 || ev.Radius > grantverify.MaxTimeProofRadius {
		return nil, fmt.Errorf("time source %s: a radius of %s", p.name, ev.Radius)
	}
	radius := uint32(ev.Radius / time.Millisecond) // #nosec G115 -- at most grantverify.MaxTimeProofRadius
	return &providerv1.TimeProof{Source: p.name, Nonce: append([]byte(nil), nonce...), Midpoint: timestamppb.New(ev.Midpoint),
		RadiusMs: radius, RoughtimeReply: ev.Reply}, nil
}

// RoughtimeSources returns the clock's reset sources and its proof sources.
func RoughtimeSources(clock *authtime.Clock) (reset []*RoughtimeTimeSource, proof []*RoughtimeProver) {
	cfg := clock.Config()
	for _, s := range cfg.ResetSources() {
		reset = append(reset, &RoughtimeTimeSource{clock: clock, src: s})
	}
	for _, s := range cfg.ProofSources() {
		proof = append(proof, &RoughtimeProver{clock: clock, name: s.Name})
	}
	return reset, proof
}
