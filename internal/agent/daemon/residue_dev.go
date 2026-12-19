//go:build virtrigaud_dev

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
	"errors"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"

	"github.com/projectbeskar/virtrigaud/internal/agent/executor"
	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/agent/residue"
	"github.com/projectbeskar/virtrigaud/internal/agent/server"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// The residue snapshot: what the host holds for VM placements, classified
// against the operation store, taken off the request path. It reads only.
const (
	// residueEvery is the least time between two snapshots.
	residueEvery = time.Minute
	// residuePoll is how often the collector looks whether a snapshot is
	// due (a first snapshot, or one that failed, is tried again within it).
	residuePoll = 10 * time.Second
	// residueAttempts is how many times one collection takes a snapshot
	// again when an executor step ended while it was taken.
	residueAttempts = 3
	// residueTimeout bounds one collection.
	residueTimeout = 30 * time.Second
	// residueCollectPerPass bounds the items of tombstoned residue one pass
	// collects (a pass follows each snapshot, so at most once a minute).
	residueCollectPerPass = 16
)

// errResidueUnstable is a collection whose every attempt saw an executor
// step end while it was taken.
var errResidueUnstable = errors.New("an executor step ended during every residue snapshot attempt")

// residueStore is the operation store's read of a residue snapshot, its
// proof that a placement's residue may be collected, and the collection's
// audit.
type residueStore interface {
	ResidueView(ctx context.Context, uids []string, also func(tx *journal.Tx) ([]string, error)) (opstore.ResidueView, error)
	ResidueReady() error
	ResidueCollectIntent(ctx context.Context, vm string, binding []byte, kind string) error
	RecordResidueCollected(ctx context.Context, vm string, binding []byte, kind string, n int) error
}

// residueCollector takes the residue snapshots and serves their report.
type residueCollector struct {
	scanner executor.ResidueScanner
	store   residueStore
	now     func() time.Time
	log     logr.Logger
	snap    atomic.Pointer[residueSnapshot]
	// listBindings reads the storage bindings (storage.ListBindings; tests
	// set their own).
	listBindings func(tx *journal.Tx) ([]storage.BindingRef, error)
	// collector removes tombstoned residue (nil: the executor collects
	// none, and the snapshot is only reported).
	collector executor.ResidueCollector
	// collected counts the objects removed so far, by kind, and skipped the
	// TOMBSTONED items left in place, by reason; only run's goroutine uses
	// them, and each pass that did anything logs them.
	collected, skipped map[string]uint64
	// checkClaims, when set, reads the executor's uid claims in full and
	// says why they cannot be read ("" when they can): the host-level
	// claim state, which the executor logs when it begins and ends. It
	// runs at every look of run, so the state is reported even while no
	// Create arrives.
	checkClaims func() string
}

// residueSnapshot is one snapshot and when it was taken.
type residueSnapshot struct {
	at time.Time
	s  residue.Snapshot
}

// collect takes one snapshot: the executor's scan, then the store's VM
// records, the tombstones of every VM the scan or the storage bindings
// name, and the storage bindings, in one read transaction. A snapshot
// during which an executor step ended (the step sequence moved) may have
// seen a VM mid-change: it is discarded and taken again, at most
// residueAttempts times. Any read error keeps the previous snapshot, whose
// age then grows.
func (c *residueCollector) collect(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, residueTimeout)
	defer cancel()
	for attempt := 0; attempt < residueAttempts; attempt++ {
		seq := c.scanner.MutationSeq()
		scan, err := c.scanner.ResidueScan(ctx)
		if err != nil {
			return err
		}
		var bindings []residue.Item
		view, err := c.store.ResidueView(ctx, opstore.ResidueUIDs(scan.Items), func(tx *journal.Tx) ([]string, error) {
			refs, err := c.listBindings(tx)
			if err != nil {
				return nil, err
			}
			bindings = bindings[:0]
			uids := make([]string, 0, len(refs))
			for _, r := range refs {
				bindings = append(bindings, residue.Item{Kind: residue.KindStorageBinding, VMUID: r.VMUID, Binding: r.Binding})
				uids = append(uids, r.VMUID)
			}
			return uids, nil
		})
		if err != nil {
			return err
		}
		if c.scanner.MutationSeq() != seq && !guard.Off(guard.ResidueStableSnapshot) {
			continue
		}
		c.snap.Store(&residueSnapshot{at: c.now(), s: residue.Classify(view.Facts(scan, bindings))})
		return nil
	}
	return errResidueUnstable
}

// ResidueReport implements server.ResidueSource: the report of the latest
// snapshot (nil before the first, which the answer makes NOT_MEASURED).
func (c *residueCollector) ResidueReport(requested uint32) *providerv1.ResidueReport {
	sn := c.snap.Load()
	if sn == nil {
		return nil
	}
	age := c.now().Sub(sn.at)
	secs := uint32(hostidentity.MaxResidueSnapshotAgeSeconds + 1)
	if age < 0 {
		secs = 0
	} else if age < time.Duration(hostidentity.MaxResidueSnapshotAgeSeconds)*time.Second {
		secs = uint32(age / time.Second) // #nosec G115 -- below MaxResidueSnapshotAgeSeconds
	}
	return residue.Report(&sn.s, requested, secs)
}

// run takes a snapshot at most every residueEvery until ctx ends, looking
// every residuePoll; a failed collection is logged (once per kind of
// failure in a row) and tried again at the next look.
func (c *residueCollector) run(ctx context.Context) {
	t := time.NewTicker(residuePoll)
	defer t.Stop()
	var last time.Time
	var lastErr string
	for {
		if last.IsZero() || c.now().Sub(last) >= residueEvery {
			err := c.collect(ctx)
			switch {
			case err == nil:
				last, lastErr = c.now(), ""
				c.collectTombstoned(ctx)
			case ctx.Err() != nil:
				return
			case err.Error() != lastErr:
				lastErr = err.Error()
				c.log.Info("no residue snapshot was taken; the last one is kept", "error", lastErr)
			}
		}
		if c.checkClaims != nil {
			c.checkClaims()
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// claimStateChecker is an executor that reads its uid claims in full and
// reports why it cannot (the cloudhypervisor executor).
type claimStateChecker interface {
	CheckClaimState() string
}

// residueAdapter is the agent's residue collector as the server's
// ResidueSource, read at each call (the collector starts with the storage,
// after the server is made).
type residueAdapter struct{ s *agentStorage }

// ResidueReport implements server.ResidueSource.
func (a residueAdapter) ResidueReport(requested uint32) *providerv1.ResidueReport {
	c := a.s.residue.Load()
	if c == nil {
		return nil
	}
	return c.ResidueReport(requested)
}

// residueSource is the residue report as the server's ResidueSource; nil
// when the executor takes no residue snapshot (the answers then carry a
// NOT_MEASURED report).
func (s *agentStorage) residueSource() server.ResidueSource {
	if s == nil {
		return nil
	}
	if _, ok := s.exec.(executor.ResidueScanner); !ok {
		return nil
	}
	return residueAdapter{s}
}

// startResidue starts the residue collector of an executor that scans its
// residue, on the operation store st; it does nothing for another executor.
// The goroutine ends with ctx.
func (s *agentStorage) startResidue(ctx context.Context, st *opstore.Store, log logr.Logger) {
	scanner, ok := s.exec.(executor.ResidueScanner)
	if !ok {
		return
	}
	c := &residueCollector{scanner: scanner, store: st, now: time.Now, log: log, listBindings: storage.ListBindings}
	if rc, ok := s.exec.(executor.ResidueCollector); ok {
		c.collector = rc
	}
	if cc, ok := s.exec.(claimStateChecker); ok {
		c.checkClaims = cc.CheckClaimState
	}
	s.residue.Store(c)
	s.residueDone = make(chan struct{})
	go func() {
		defer close(s.residueDone)
		c.run(ctx)
	}()
}

// residueUnit is one item of tombstoned residue a pass collects: a TAP and
// its filter chain are one (the TAP goes, its chain with it), and so are
// every TAP of one placement (CollectResidue releases all of them).
type residueUnit struct {
	kind    providerv1.ResidueKind
	vm      string
	binding string
}

// collectTombstoned collects the tombstoned residue of the latest snapshot,
// at most residueCollectPerPass items, each through the executor, which
// takes the item's VM lock and reads every condition of the rule again
// under it, the last of them the store's proof, committed with an intent
// audit record before anything is removed: the snapshot only nominates
// candidates. It does nothing when
// the executor collects nothing or the store would not admit operations.
// Each removal is logged and audited; a removal that failed is left for
// the next pass, and so is what a pass that ran past residueTimeout did not
// reach. A pass that removed anything takes the snapshot again, so the
// report counts what is left.
func (c *residueCollector) collectTombstoned(ctx context.Context) {
	sn := c.snap.Load()
	if c.collector == nil || sn == nil {
		return
	}
	if c.collected == nil {
		c.collected, c.skipped = map[string]uint64{}, map[string]uint64{}
	}
	if err := c.store.ResidueReady(); err != nil {
		c.skipped["store_not_ready"]++
		return
	}
	// The pass is bounded in time too: a net or VMM helper that does not
	// answer ends it, and what is left waits for the next pass.
	pctx, cancel := context.WithTimeout(ctx, residueTimeout)
	defer cancel()
	seen := map[residueUnit]bool{}
	removed, tried, left := 0, 0, 0
	for _, it := range sn.s.Items {
		if it.Class != residue.ClassTombstoned {
			continue
		}
		kind := it.Kind
		if kind == residue.KindFilterChain {
			kind = residue.KindTAP
		}
		u := residueUnit{kind: kind, vm: it.VMUID, binding: string(it.Binding)}
		if seen[u] {
			continue
		}
		seen[u] = true
		if tried >= residueCollectPerPass && !guard.Off(guard.ResidueCollectBounded) {
			c.skipped["pass_bound"]++
			left++
			continue
		}
		if pctx.Err() != nil {
			left++
			continue
		}
		tried++
		item := it.Item
		item.Kind = kind
		name := kind.String()
		// The proof, and the intent record before any removal.
		intent := func(ctx context.Context, vm string, binding []byte) error {
			return c.store.ResidueCollectIntent(ctx, vm, binding, name)
		}
		out, err := c.collector.CollectResidue(pctx, item, intent)
		switch {
		case err != nil:
			left++
			c.log.Info("tombstoned residue was not removed; it is tried again at the next pass", "kind", name,
				"vm", it.VMUID, "error", err.Error())
		case out.Skipped != "":
			left++
			c.skipped[out.Skipped]++
		}
		if out.Removed == 0 {
			continue
		}
		removed += out.Removed
		c.collected[name] += uint64(out.Removed) // #nosec G115 -- a count of removed objects
		c.log.Info("tombstoned residue removed", "kind", name, "vm", it.VMUID, "removed", out.Removed)
		if aerr := c.store.RecordResidueCollected(context.WithoutCancel(ctx), it.VMUID, it.Binding, name, out.Removed); aerr != nil {
			c.log.Info("the residue removal was not audited in the store", "kind", name, "vm", it.VMUID, "error", aerr.Error())
		}
	}
	if (removed == 0 && left == 0) || ctx.Err() != nil {
		return
	}
	c.log.Info("tombstoned residue pass", "removed", removed, "left", left, "collectedTotal", c.collected,
		"skippedTotal", c.skipped)
	if removed > 0 {
		if err := c.collect(ctx); err != nil {
			c.log.Info("no residue snapshot was taken after the removals; the last one is kept", "error", err.Error())
		}
	}
}
