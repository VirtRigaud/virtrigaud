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
	"context"
	"crypto/ed25519"
	"crypto/x509"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"
)

// Errors of the clock.
var (
	// ErrNoAgreement: no agreement has been reached since the process
	// started (the monotonic anchor of an agreement does not survive a
	// restart).
	ErrNoAgreement = errors.New("no authenticated time agreement has been reached since the manager started")
	// ErrStale: the last agreement is older than the maximum offline
	// duration; authenticated time is unavailable until the sources agree
	// again.
	ErrStale = errors.New("the last authenticated time agreement is older than the maximum offline duration")
	// ErrRollback: the sources agree on a time before the persisted floor.
	// Either the sources are wrong (or impersonated with their keys) or
	// the floor is: the clock refuses rather than lowering the floor.
	ErrRollback = errors.New("the authenticated time sources agree on a time before the persisted floor")
	// ErrPersist: the raised floor could not be persisted.
	ErrPersist = errors.New("the authenticated time floor could not be persisted")
)

// ClockOptions are a Clock's dependencies; every one has a default.
type ClockOptions struct {
	// Transport carries the queries (default UDPTransport).
	Transport Transport
	// Store persists the floor (default an in-memory store).
	Store FloorStore
	// Mono reads the monotonic clock (default the time since the clock was
	// built, on the process's monotonic clock).
	Mono func() time.Duration
	// Wall reads the wall clock, for diagnostics only (default time.Now).
	Wall func() time.Time
	// Metrics, when set, are updated.
	Metrics *Metrics
}

// Sample is one agreement of the reset sources.
type Sample struct {
	// Agreement is the agreed time at the sample's reference instant.
	Agreement Interval
	// Evidence is the chained, verified evidence of every reset source
	// that answered, in chain order (VerifyChain verifies it again).
	Evidence []Evidence

	readings map[string]Reading
	at       time.Duration
}

// Clock is the manager's authenticated time: agreements of the configured
// reset sources, a persisted floor that only rises, and a bounded
// extrapolation of the last agreement on the monotonic clock while no new
// agreement can be reached. The wall clock is never authenticated time.
type Clock struct {
	cfg       *Config
	transport Transport
	store     FloorStore
	mono      func() time.Duration
	wall      func() time.Time
	metrics   *Metrics

	// mu serialises samples and guards floor and last.
	mu    sync.Mutex
	floor time.Time
	last  *Sample
	// floorNs mirrors floor (Unix nanoseconds, 0 for none) for readers that
	// must not wait for a sample in progress (Floor, Prove).
	floorNs atomic.Int64
}

// NewClock returns a clock for the validated configuration cfg, loading the
// persisted floor (a corrupt floor is an error: the clock does not start).
func NewClock(cfg *Config, o ClockOptions) (*Clock, error) {
	if cfg == nil {
		return nil, errors.New("authenticated time: no configuration")
	}
	if len(cfg.ResetSources()) < MinResetSources || cfg.ResetQuorum < MinResetSources {
		return nil, errors.New("authenticated time: the configuration is not validated")
	}
	if o.Transport == nil {
		o.Transport = UDPTransport{}
	}
	if o.Store == nil {
		o.Store = &MemFloorStore{}
	}
	if o.Mono == nil {
		start := time.Now()
		o.Mono = func() time.Duration { return time.Since(start) }
	}
	if o.Wall == nil {
		o.Wall = time.Now
	}
	floor, err := o.Store.Load()
	if err != nil {
		return nil, fmt.Errorf("authenticated time: %w", err)
	}
	c := &Clock{cfg: cfg, transport: o.Transport, store: o.Store, mono: o.Mono, wall: o.Wall, metrics: o.Metrics}
	c.setFloorLocked(floor)
	return c, nil
}

// setFloorLocked sets the floor (c.mu held, or c not yet shared).
func (c *Clock) setFloorLocked(t time.Time) {
	c.floor = t
	if t.IsZero() {
		c.floorNs.Store(0)
		return
	}
	c.floorNs.Store(t.UnixNano())
}

// RaiseFloor raises the persisted floor to t (persisted first; a t not
// after the floor changes nothing): for an authenticated time the clock
// learns from elsewhere, such as the latest reset floor in the authority
// log when the floor file was lost.
func (c *Clock) RaiseFloor(t time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !t.After(c.floor) {
		return nil
	}
	if err := c.store.Store(t); err != nil {
		return fmt.Errorf("%w: %w", ErrPersist, err)
	}
	c.setFloorLocked(t.UTC())
	return nil
}

// Config is the clock's configuration.
func (c *Clock) Config() *Config { return c.cfg }

// Floor is the persisted floor. It does not wait for a sample in progress.
func (c *Clock) Floor() time.Time {
	ns := c.floorNs.Load()
	if ns == 0 {
		return time.Time{}
	}
	return time.Unix(0, ns).UTC()
}

// drift is the most the local oscillator can drift over d.
func (c *Clock) drift(d time.Duration) time.Duration {
	return d / 1_000_000 * time.Duration(c.cfg.MaxDriftPPM)
}

// extrapolate moves i forward by e of monotonic time, widened by the drift
// bound.
func (c *Clock) extrapolate(i Interval, e time.Duration) Interval {
	if e < 0 {
		e = 0
	}
	d := c.drift(e)
	return Interval{Lower: i.Lower.Add(e - d), Upper: i.Upper.Add(e + d)}
}

// queryTimeout bounds one query.
func (c *Clock) queryTimeout() time.Duration { return 2 * time.Duration(c.cfg.MaxRoundTrip) }

// checkBounds is the result label of a verified reply outside the radius or
// round trip bound ("" when within both).
func (c *Clock) checkBounds(ev Evidence) string {
	if ev.Radius > time.Duration(c.cfg.MaxRadius) && !mutationOff(guardRadius) {
		return ResultRadius
	}
	if ev.RoundTrip > time.Duration(c.cfg.MaxRoundTrip) && !mutationOff(guardRoundTrip) {
		return ResultRoundTrip
	}
	return ""
}

// interval is the time ev proves at its receipt: the server read its clock
// between sending and receiving, so true time at receipt lies within
// [midpoint - radius, midpoint + radius + round trip].
func interval(ev Evidence) Interval {
	return Interval{Lower: ev.Midpoint.Add(-ev.Radius), Upper: ev.Midpoint.Add(ev.Radius + ev.RoundTrip)}
}

// Sample queries every reset source, chaining each request to the previous
// reply, and returns their agreement (Agree, with the configured quorum and
// tolerance) after checking the chain for a misbehaving source, refusing an
// agreement before the persisted floor (ErrRollback), and persisting the
// raised floor (ErrPersist). A source that does not answer, or answers
// outside the bounds, is left out (the quorum decides); every failure is
// counted in the metrics and returned within the error.
func (c *Clock) Sample(ctx context.Context) (*Sample, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sampleLocked(ctx)
}

// Fresh returns the last sample while it is at most the maximum evidence
// age old, and a new one otherwise.
func (c *Clock) Fresh(ctx context.Context) (*Sample, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.last != nil && (c.mono()-c.last.at <= time.Duration(c.cfg.MaxEvidenceAge) || mutationOff(guardEvidenceFresh)) {
		return c.last, nil
	}
	return c.sampleLocked(ctx)
}

func (c *Clock) sampleLocked(ctx context.Context) (*Sample, error) {
	var evs []Evidence
	var failures []error
	var prev []byte
	for _, src := range c.cfg.ResetSources() {
		qctx, cancel := context.WithTimeout(ctx, c.queryTimeout())
		ev, err := Query(qctx, c.transport, src, nil, prev, c.mono)
		cancel()
		if err != nil {
			var qe *QueryError
			r := ResultUnreachable
			if errors.As(err, &qe) {
				r = qe.Result
			}
			c.metrics.query(src.Name, r)
			failures = append(failures, err)
			continue
		}
		if r := c.checkBounds(ev); r != "" {
			c.metrics.query(src.Name, r)
			failures = append(failures, &QueryError{Source: src.Name, Result: r,
				Err: fmt.Errorf("radius %s, round trip %s", ev.Radius, ev.RoundTrip)})
			continue
		}
		c.metrics.query(src.Name, ResultOK)
		evs = append(evs, ev)
		prev = ev.Reply
	}
	s, err := c.agreeLocked(evs)
	c.metrics.sample(err)
	if err != nil {
		return nil, errors.Join(append([]error{err}, failures...)...)
	}
	c.last = s
	c.metrics.agreed(s.Agreement, c.floor, c.wall())
	return s, nil
}

// agreeLocked combines the evidence of one sample, checks it against the
// floor and persists the raised floor.
func (c *Clock) agreeLocked(evs []Evidence) (*Sample, error) {
	ref := c.mono()
	rs := make([]Reading, 0, len(evs))
	byName := make(map[string]Reading, len(evs))
	keys := make(map[string]ed25519.PublicKey, len(evs))
	for _, ev := range evs {
		r := Reading{Source: ev.Source, Operator: ev.Operator, Peer: ev.Peer, Interval: c.extrapolate(interval(ev), ref-ev.received)}
		rs = append(rs, r)
		byName[ev.Source] = r
		keys[ev.Source] = ev.PublicKey
	}
	tol := time.Duration(c.cfg.Tolerance)
	agreed, err := Agree(rs, c.cfg.ResetQuorum, tol)
	if err != nil {
		return nil, err
	}
	if err := VerifyChain(evs, keys); err != nil {
		return nil, err
	}
	if agreed.Upper.Add(tol).Before(c.floor) && !mutationOff(guardRollback) {
		return nil, fmt.Errorf("%w: they agree on [%s, %s], the floor is %s", ErrRollback,
			agreed.Lower.UTC().Format(time.RFC3339), agreed.Upper.UTC().Format(time.RFC3339), c.floor.UTC().Format(time.RFC3339))
	}
	if agreed.Lower.After(c.floor) {
		if err := c.store.Store(agreed.Lower); err != nil && !mutationOff(guardFloorPersistFirst) {
			return nil, fmt.Errorf("%w: %w", ErrPersist, err)
		}
		c.setFloorLocked(agreed.Lower)
	}
	return &Sample{Agreement: agreed, Evidence: evs, readings: byName, at: ref}, nil
}

// Now is the authenticated time: the last agreement extrapolated on the
// monotonic clock, widened by the drift bound. It is ErrNoAgreement before
// the first agreement since the process started, and ErrStale once the
// last one is older than the maximum offline duration: an operation that
// needs authenticated time then fails closed until the sources agree again.
func (c *Clock) Now() (Interval, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.last == nil {
		return Interval{}, ErrNoAgreement
	}
	e := c.mono() - c.last.at
	if e > time.Duration(c.cfg.MaxOffline) && !mutationOff(guardOfflineBound) {
		return Interval{}, fmt.Errorf("%w (%s old, at most %s)", ErrStale, e.Round(time.Second),
			time.Duration(c.cfg.MaxOffline))
	}
	return c.extrapolate(c.last.Agreement, e), nil
}

// CheckCertificate reports whether cert is valid at every time of the
// authenticated time Now (Interval.CheckValidity); it fails closed when no
// authenticated time is available.
func (c *Clock) CheckCertificate(cert *x509.Certificate) error {
	if cert == nil {
		return errors.New("no certificate")
	}
	now, err := c.Now()
	if err != nil {
		return err
	}
	return now.CheckValidity(cert.NotBefore, cert.NotAfter)
}

// SourceInterval is the time reset source name proved in a fresh sample
// (Fresh), extrapolated to now. A source that did not answer within bounds
// in that sample has no interval.
func (c *Clock) SourceInterval(ctx context.Context, name string) (Interval, error) {
	s, err := c.Fresh(ctx)
	if err != nil {
		return Interval{}, err
	}
	i, ok := c.SampleInterval(s, name)
	if !ok {
		return Interval{}, fmt.Errorf("time source %s did not answer within bounds in the latest sample", name)
	}
	return i, nil
}

// SampleInterval is the time reset source name proved in sample s,
// extrapolated to now; ok is false when it did not answer within bounds in
// s.
func (c *Clock) SampleInterval(s *Sample, name string) (Interval, bool) {
	if s == nil {
		return Interval{}, false
	}
	r, ok := s.readings[name]
	if !ok {
		return Interval{}, false
	}
	return c.extrapolate(r.Interval, c.mono()-s.at), true
}

// Prove queries proof source name once, unchained, with blind (the binding
// of a host's challenge: GoogleNonceSize bytes, of which an IETF source
// takes the first NonceSize), and returns the verified evidence: within the
// radius and round trip bounds, and not wholly before the floor (such a
// proof is not relayed).
func (c *Clock) Prove(ctx context.Context, name string, blind []byte) (Evidence, error) {
	src, ok := c.cfg.Source(name)
	if !ok || src.Role != RoleProof {
		return Evidence{}, fmt.Errorf("%s is not a configured proof time source", name)
	}
	if len(blind) != GoogleNonceSize {
		return Evidence{}, fmt.Errorf("a proof blind of %d bytes, %d expected", len(blind), GoogleNonceSize)
	}
	blind = blind[:NonceSizeOf(src.Protocol)]
	qctx, cancel := context.WithTimeout(ctx, c.queryTimeout())
	defer cancel()
	ev, err := Query(qctx, c.transport, src, blind, nil, c.mono)
	if err != nil {
		var qe *QueryError
		r := ResultUnreachable
		if errors.As(err, &qe) {
			r = qe.Result
		}
		c.metrics.query(name, r)
		return Evidence{}, err
	}
	if r := c.checkBounds(ev); r != "" {
		c.metrics.query(name, r)
		return Evidence{}, &QueryError{Source: name, Result: r, Err: fmt.Errorf("radius %s, round trip %s", ev.Radius, ev.RoundTrip)}
	}
	floor := c.Floor()
	if interval(ev).Upper.Add(time.Duration(c.cfg.Tolerance)).Before(floor) && !mutationOff(guardProofFloor) {
		c.metrics.query(name, ResultBelowFloor)
		return Evidence{}, &QueryError{Source: name, Result: ResultBelowFloor,
			Err: fmt.Errorf("its time %s lies before the floor %s", ev.Midpoint.Format(time.RFC3339), floor.Format(time.RFC3339))}
	}
	c.metrics.query(name, ResultOK)
	return ev, nil
}
