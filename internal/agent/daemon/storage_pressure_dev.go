//go:build virtrigaud_dev && linux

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

package daemon

import (
	"context"
	"sort"
	"sync"
	"time"

	"github.com/go-logr/logr"
)

// Bounds of the eviction a refused create asks for. The pass of a pool runs
// at most once per storageSpaceEvictEvery, and one pass of all the pools is
// bounded as a whole by storageSpaceEvictPass, so a Create retried by the
// manager never turns into a loop of scans.
const (
	storageSpaceEvictEvery = time.Minute
	storageSpaceEvictPass  = 5 * time.Minute
)

// spacePressure collects the pools whose create was refused for want of
// space, with the most free space any refused create needed, and hands them
// out at most once per period each. It is safe for concurrent use.
type spacePressure struct {
	mu      sync.Mutex
	every   time.Duration
	pending map[string]uint64
	last    map[string]time.Time
	wake    chan struct{}
}

// newSpacePressure returns a spacePressure that hands a pool out at most
// once per every.
func newSpacePressure(every time.Duration) *spacePressure {
	return &spacePressure{every: every, pending: map[string]uint64{}, last: map[string]time.Time{}, wake: make(chan struct{}, 1)}
}

// note records that a create on pool was refused for want of space, needing
// need bytes free (0 when unknown), and wakes the maintenance loop. It never
// blocks.
func (p *spacePressure) note(pool string, need uint64) {
	p.mu.Lock()
	if cur, ok := p.pending[pool]; !ok || need > cur {
		p.pending[pool] = need
	}
	p.mu.Unlock()
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

// spaceRequest is a pool whose eviction was asked for, and the free space
// asked for.
type spaceRequest struct {
	pool string
	need uint64
}

// due returns the pools whose last pass was at least every ago, and clears
// them. A pool asked for again within the period stays pending: the next
// call after the period returns it, and its wake is re-armed.
func (p *spacePressure) due(now time.Time) []spaceRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []spaceRequest
	for pool, need := range p.pending {
		if last, ok := p.last[pool]; ok && now.Sub(last) < p.every {
			continue
		}
		out = append(out, spaceRequest{pool: pool, need: need})
		p.last[pool] = now
		delete(p.pending, pool)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].pool < out[j].pool })
	return out
}

// deferred reports how long until the earliest pool still pending may be
// handed out, or 0 when none is pending.
func (p *spacePressure) deferred(now time.Time) time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()
	var wait time.Duration
	for pool := range p.pending {
		w := max(p.every-now.Sub(p.last[pool]), 0)
		if wait == 0 || w < wait {
			wait = w
		}
	}
	return wait
}

// spaceEvicter is the part of the image cache a pressure pass uses;
// *cache.Cache satisfies it.
type spaceEvicter interface {
	EvictForSpace(ctx context.Context, pool string, need uint64) (int, error)
	CollectTrash(ctx context.Context, pool string) (int, error)
}

// evictForSpace runs one bounded eviction pass for each request: the cache's
// eviction (which never evicts an entry an operation holds) up to the free
// space asked for, then the trash it left. A pass ends at its bound; what it
// did not reach waits for the next refusal.
func evictForSpace(ctx context.Context, c spaceEvicter, reqs []spaceRequest, log logr.Logger) {
	ctx, cancel := context.WithTimeout(ctx, storageSpaceEvictPass)
	defer cancel()
	for _, r := range reqs {
		if ctx.Err() != nil {
			log.Info("a space eviction pass reached its deadline; the rest waits for the next refusal", "pool", r.pool, "deadline", storageSpaceEvictPass)
			return
		}
		n, err := c.EvictForSpace(ctx, r.pool, r.need)
		if err != nil && ctx.Err() == nil {
			log.Error(err, "cache eviction after a refusal for space failed", "pool", r.pool)
		}
		if _, err := c.CollectTrash(ctx, r.pool); err != nil && ctx.Err() == nil {
			log.Error(err, "cache trash collection after a refusal for space failed", "pool", r.pool)
		}
		log.Info("a create was refused for want of space; the cache was evicted", "pool", r.pool, "evicted", n, "need", r.need)
	}
}

// runPressure hands out the pools whose eviction is due, runs the pass for
// those that are ready, and arms retry for a pool asked for again within its
// period, so that the request is not lost until the next refusal.
func runPressure(ctx context.Context, log logr.Logger, p *spacePressure, ready func(pool string) bool, ev spaceEvicter, retry *time.Timer) {
	var due []spaceRequest
	for _, r := range p.due(time.Now()) {
		if ready(r.pool) {
			due = append(due, r)
		}
	}
	evictForSpace(ctx, ev, due, log)
	if wait := p.deferred(time.Now()); wait > 0 {
		retry.Reset(wait)
	}
}
