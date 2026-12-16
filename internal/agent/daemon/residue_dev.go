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
)

// errResidueUnstable is a collection whose every attempt saw an executor
// step end while it was taken.
var errResidueUnstable = errors.New("an executor step ended during every residue snapshot attempt")

// residueStore is the operation store's read of a residue snapshot.
type residueStore interface {
	ResidueView(ctx context.Context, uids []string, also func(tx *journal.Tx) ([]string, error)) (opstore.ResidueView, error)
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
			case ctx.Err() != nil:
				return
			case err.Error() != lastErr:
				lastErr = err.Error()
				c.log.Info("no residue snapshot was taken; the last one is kept", "error", lastErr)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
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
	s.residue.Store(c)
	s.residueDone = make(chan struct{})
	go func() {
		defer close(s.residueDone)
		c.run(ctx)
	}()
}
