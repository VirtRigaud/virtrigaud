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
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/projectbeskar/virtrigaud/internal/agent/executor"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/agent/residue"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

const residueVM = "7d1e0000-0000-4000-8000-00000000000a"

var residueBinding = bytes.Repeat([]byte{7}, 16)

// fakeResidueScanner scans a fixed set of items; stepsDuring is how many
// scans see an executor step end while they are taken.
type fakeResidueScanner struct {
	scan        executor.ResidueScan
	err         error
	seq         uint64
	stepsDuring int
	scans       int
}

func (f *fakeResidueScanner) ResidueScan(context.Context) (executor.ResidueScan, error) {
	f.scans++
	if f.stepsDuring > 0 {
		f.stepsDuring--
		f.seq++
	}
	return f.scan, f.err
}

func (f *fakeResidueScanner) MutationSeq() uint64 { return f.seq }

// fakeResidueStore answers a fixed view, after calling also; notReady is
// its readiness, and audited the residue removals it recorded.
type fakeResidueStore struct {
	view     opstore.ResidueView
	asked    []string
	notReady error
	intents  []string
	audited  []string
}

func (f *fakeResidueStore) ResidueReady() error { return f.notReady }

func (f *fakeResidueStore) ResidueCollectIntent(_ context.Context, vm string, _ []byte, kind string) error {
	if f.notReady != nil {
		return f.notReady
	}
	f.intents = append(f.intents, kind+"/"+vm)
	return nil
}

func (f *fakeResidueStore) RecordResidueCollected(_ context.Context, vm string, _ []byte, kind string, _ int) error {
	f.audited = append(f.audited, kind+"/"+vm)
	return nil
}

func (f *fakeResidueStore) ResidueView(_ context.Context, uids []string, also func(*journal.Tx) ([]string, error)) (opstore.ResidueView, error) {
	extra, err := also(nil)
	f.asked = append(append([]string(nil), uids...), extra...)
	return f.view, err
}

func newTestCollector(sc *fakeResidueScanner, st *fakeResidueStore, now *time.Time) *residueCollector {
	return &residueCollector{scanner: sc, store: st, now: func() time.Time { return *now }, log: logr.Discard(),
		listBindings: func(*journal.Tx) ([]storage.BindingRef, error) {
			return []storage.BindingRef{{VMUID: residueVM, Binding: residueBinding}}, nil
		}}
}

// TestResidueCollector: a snapshot holds the executor's items, the storage
// bindings (whose VMs' tombstones are read) and the store's records; its
// report ages; nothing is served before the first one.
func TestResidueCollector(t *testing.T) {
	now := time.Unix(1700000000, 0)
	sc := &fakeResidueScanner{scan: executor.ResidueScan{Items: []residue.Item{{Kind: residue.KindTAP, VMUID: residueVM, Binding: residueBinding}}}}
	st := &fakeResidueStore{view: opstore.ResidueView{Tombstones: map[string][][]byte{residueVM: {residueBinding}}}}
	c := newTestCollector(sc, st, &now)
	if c.ResidueReport(1) != nil {
		t.Fatal("a report before the first snapshot")
	}
	if err := c.collect(context.Background()); err != nil {
		t.Fatal(err)
	}
	now = now.Add(42 * time.Second)
	r := c.ResidueReport(1)
	if err := hostidentity.VerifyResidue(r, 1); err != nil {
		t.Fatal(err)
	}
	if r.GetSnapshotAgeSeconds() != 42 {
		t.Errorf("age = %d, want 42", r.GetSnapshotAgeSeconds())
	}
	if got := r.GetCounts(); len(got) != 2 || got[0].GetKind() != residue.KindStorageBinding || got[1].GetKind() != residue.KindTAP ||
		got[0].GetClass() != residue.ClassTombstoned {
		t.Errorf("counts = %v, want one tombstoned storage binding and one tombstoned TAP", got)
	}
	if len(st.asked) != 2 || st.asked[0] != residueVM {
		t.Errorf("tombstones asked for %v", st.asked)
	}
	// Too old: not measured.
	now = now.Add(time.Duration(hostidentity.MaxResidueSnapshotAgeSeconds) * time.Second)
	if r := c.ResidueReport(1); r.GetState() != providerv1.ResidueReportState_RESIDUE_REPORT_STATE_NOT_MEASURED {
		t.Errorf("a day-old snapshot: %v", r)
	}
}

// TestResidueCollector_UnstableSnapshotDiscarded: a snapshot during which
// an executor step ended is taken again, and never published when every
// attempt saw one; the previous snapshot is kept, and so it is on a scan
// error.
func TestResidueCollector_UnstableSnapshotDiscarded(t *testing.T) {
	now := time.Unix(1700000000, 0)
	sc := &fakeResidueScanner{stepsDuring: 1}
	st := &fakeResidueStore{}
	c := newTestCollector(sc, st, &now)
	if err := c.collect(context.Background()); err != nil {
		t.Fatalf("one unstable attempt, then a stable one: %v", err)
	}
	if sc.scans != 2 {
		t.Errorf("scans = %d, want 2", sc.scans)
	}
	first := c.snap.Load()
	sc.stepsDuring = residueAttempts
	sc.scan.Items = []residue.Item{{Kind: residue.KindTAP, Unparsed: true}}
	if err := c.collect(context.Background()); !errors.Is(err, errResidueUnstable) {
		t.Fatalf("every attempt unstable: %v", err)
	}
	if c.snap.Load() != first {
		t.Error("an unstable snapshot was published")
	}
	sc.err = errors.New("helper down")
	if err := c.collect(context.Background()); err == nil || c.snap.Load() != first {
		t.Errorf("a scan error: %v; the previous snapshot must be kept", err)
	}
}

// fakeResidueCollector records what it is asked to collect and removes one
// object per item the proof passes; it fails the items whose VM is in fail,
// and onCall runs at each call with the number of calls so far.
type fakeResidueCollector struct {
	asked  []residue.Item
	fail   map[string]bool
	onCall func(n int)
}

func (f *fakeResidueCollector) CollectResidue(ctx context.Context, it residue.Item, proof executor.ResidueProof) (executor.ResidueOutcome, error) {
	f.asked = append(f.asked, it)
	if f.onCall != nil {
		f.onCall(len(f.asked))
	}
	if f.fail[it.VMUID] {
		return executor.ResidueOutcome{}, errors.New("fake: the removal failed")
	}
	if err := proof(ctx, it.VMUID, it.Binding); err != nil {
		return executor.ResidueOutcome{Skipped: "store"}, nil
	}
	return executor.ResidueOutcome{Removed: 1}, nil
}

// tombstonedScan is a scan of n deleted VMs' leftovers (a TAP with its
// filter chain, and a runtime directory each), an UNRECORDED TAP and an
// unstamped one, and the store view that tombstones the n VMs.
func tombstonedScan(n int) (executor.ResidueScan, opstore.ResidueView) {
	var scan executor.ResidueScan
	view := opstore.ResidueView{Tombstones: map[string][][]byte{}}
	for i := 0; i < n; i++ {
		vm := fmt.Sprintf("7d1e0000-0000-4000-8000-%012d", i)
		scan.Items = append(scan.Items,
			residue.Item{Kind: residue.KindTAP, VMUID: vm, Binding: residueBinding},
			residue.Item{Kind: residue.KindFilterChain, VMUID: vm, Binding: residueBinding},
			residue.Item{Kind: residue.KindRuntimeDir, VMUID: vm})
		view.Tombstones[vm] = [][]byte{residueBinding}
	}
	scan.Items = append(scan.Items, residue.Item{Kind: residue.KindTAP, VMUID: "vm-unrecorded", Binding: residueBinding},
		residue.Item{Kind: residue.KindTAP, Unparsed: true})
	return scan, view
}

func newCollectingCollector(n int) (*residueCollector, *fakeResidueScanner, *fakeResidueStore, *fakeResidueCollector) {
	now := time.Unix(1700000000, 0)
	scan, view := tombstonedScan(n)
	sc := &fakeResidueScanner{scan: scan}
	st := &fakeResidueStore{view: view}
	c := newTestCollector(sc, st, &now)
	c.listBindings = func(*journal.Tx) ([]storage.BindingRef, error) { return nil, nil }
	fc := &fakeResidueCollector{}
	c.collector = fc
	return c, sc, st, fc
}

// TestCollectTombstoned: a pass asks the executor about the TOMBSTONED
// items only (a TAP and its filter chain once), never an UNRECORDED or
// unparsed one, with the store's proof; each removal is audited; a pass
// that removed anything takes the snapshot again.
func TestCollectTombstoned(t *testing.T) {
	c, sc, st, fc := newCollectingCollector(2)
	require.NoError(t, c.collect(context.Background()))
	scans := sc.scans
	c.collectTombstoned(context.Background())
	require.Len(t, fc.asked, 4, "two TAPs (each with its chain) and two runtime directories")
	for _, it := range fc.asked {
		assert.NotEqual(t, "vm-unrecorded", it.VMUID)
		assert.False(t, it.Unparsed)
		assert.NotEqual(t, residue.KindFilterChain, it.Kind)
	}
	assert.Len(t, st.audited, 4)
	assert.Equal(t, st.audited, st.intents, "an intent before each removal")
	assert.Equal(t, uint64(2), c.collected[residue.KindTAP.String()])
	assert.Equal(t, scans+1, sc.scans, "the snapshot is taken again after the removals")
}

// TestCollectTombstoned_Bounded: one pass collects at most
// residueCollectPerPass items; the rest waits for the next pass.
func TestCollectTombstoned_Bounded(t *testing.T) {
	c, _, _, fc := newCollectingCollector(residueCollectPerPass)
	require.NoError(t, c.collect(context.Background()))
	c.collectTombstoned(context.Background())
	assert.Len(t, fc.asked, residueCollectPerPass)
	assert.Equal(t, uint64(residueCollectPerPass), c.skipped["pass_bound"])
}

// TestCollectTombstoned_StoreNotReady: nothing is asked of the executor
// while the store would not admit operations.
func TestCollectTombstoned_StoreNotReady(t *testing.T) {
	c, _, st, fc := newCollectingCollector(2)
	require.NoError(t, c.collect(context.Background()))
	st.notReady = opstore.ErrNotReady
	c.collectTombstoned(context.Background())
	assert.Empty(t, fc.asked)
	assert.Empty(t, st.audited)
}

// TestCollectTombstoned_Interrupted: a removal that fails, and a pass whose
// context ends, leave the rest for the next pass, which collects it.
func TestCollectTombstoned_Interrupted(t *testing.T) {
	c, _, st, fc := newCollectingCollector(3)
	require.NoError(t, c.collect(context.Background()))
	fc.fail = map[string]bool{"7d1e0000-0000-4000-8000-000000000000": true}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fc.onCall = func(n int) {
		if n == 3 {
			cancel()
		}
	}
	c.collectTombstoned(ctx)
	assert.Len(t, fc.asked, 3, "the pass stops once its context ends")
	assert.Len(t, st.audited, 1, "only the removal that succeeded is audited")
	fc.fail, fc.onCall, fc.asked = nil, nil, nil
	c.collectTombstoned(context.Background())
	assert.Len(t, fc.asked, 6, "the next pass asks about every item again")
	assert.Len(t, st.audited, 7)
}
