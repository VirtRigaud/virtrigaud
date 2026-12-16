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
	"testing"
	"time"

	"github.com/go-logr/logr"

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
	audited  []string
}

func (f *fakeResidueStore) ResidueReady() error { return f.notReady }

func (f *fakeResidueStore) ResidueTombstoned(context.Context, string, []byte) error {
	return f.notReady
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
