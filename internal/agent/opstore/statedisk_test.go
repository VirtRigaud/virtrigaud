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

package opstore_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
)

const (
	diskBytes  = opstore.DefaultStateDiskReserveBytes
	diskInodes = opstore.DefaultStateDiskReserveInodes
)

// fakeDisk is the state filesystem of the tests: nothing real is filled.
type fakeDisk struct {
	mu    sync.Mutex
	space opstore.DiskSpace
	err   error
	calls int
}

func (d *fakeDisk) StateDisk() (opstore.DiskSpace, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.calls++
	return d.space, d.err
}

// free sets the free bytes and inodes of a filesystem with fixed inodes, and
// makes the measurement succeed.
func (d *fakeDisk) free(b, inodes uint64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.space, d.err = opstore.DiskSpace{FreeBytes: b, TotalBytes: 1 << 40, FreeInodes: inodes, TotalInodes: 1 << 26}, nil
}

func (d *fakeDisk) plenty() { d.free(1<<39, 1<<25) }

func (d *fakeDisk) fail(err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.err = err
}

func (d *fakeDisk) measured() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.calls
}

// diskShort are the ways the state filesystem admits no new operation.
var diskShort = []struct {
	name    string
	set     func(d *fakeDisk)
	refusal opstore.Refusal
	level   opstore.StateDiskLevel
}{
	{"too few bytes", func(d *fakeDisk) { d.free(diskBytes-1, 1<<25) }, opstore.RefusalStateDiskLow, opstore.StateDiskLow},
	{"too few inodes", func(d *fakeDisk) { d.free(1<<39, diskInodes-1) }, opstore.RefusalStateDiskLow, opstore.StateDiskLow},
	{"no bytes", func(d *fakeDisk) { d.free(0, 1<<25) }, opstore.RefusalStateDiskLow, opstore.StateDiskLow},
	{"no inodes", func(d *fakeDisk) { d.free(1<<39, 0) }, opstore.RefusalStateDiskLow, opstore.StateDiskLow},
	{"not measured", func(d *fakeDisk) { d.fail(errors.New("statfs: input/output error")) },
		opstore.RefusalStateDiskUnmeasured, opstore.StateDiskUnmeasured},
}

// TestStateDisk_AdmitRefusesDefinitelyAndWritesNothing: with too few free
// bytes, too few free inodes or a failed measurement, a new operation of any
// kind, a Delete included, is refused definitely not performed and nothing is
// written; a known op_id is answered as ever; the same delivery is accepted
// once space is free.
func TestStateDisk_AdmitRefusesDefinitelyAndWritesNothing(t *testing.T) {
	for _, tc := range diskShort {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.fresh()
			b := rid()
			done := h.req("vm", b, kCreate, 1)
			h.do(done)
			open := h.req("vm-open", rid(), kCreate, 1)
			h.mustAccept(open)

			tc.set(h.disk)
			before := h.s.Position()
			create, del := h.req("vm-new", rid(), kCreate, 1), h.req("vm", b, kDelete, 1)
			for _, r := range []opstore.Request{create, del} {
				d := h.admit(r)
				wantRefusal(t, d, tc.refusal)
				if !d.Refusal.DefiniteNotPerformed() || d.Refusal.Reason() != "" {
					t.Fatalf("%v: definite %v, contract reason %q", d.Refusal, d.Refusal.DefiniteNotPerformed(), d.Refusal.Reason())
				}
				if _, ok := h.lookup(r); ok {
					t.Fatal("the refused operation left a record")
				}
			}
			if d := h.admit(done); d.Outcome != opstore.OutcomeKnown || d.Op.State != opstore.StateCompleted {
				t.Fatalf("a finished op_id: %+v, want its state", d)
			}
			if d := h.admit(open); d.Outcome != opstore.OutcomeKnown || d.Op.State != opstore.StateAccepted {
				t.Fatalf("an accepted op_id: %+v, want its state", d)
			}
			other := done
			other.Attempt = 9
			wantRefusal(t, h.admit(other), opstore.RefusalOpIDConflict)
			if h.s.Position() != before {
				t.Fatal("a refusal or a re-delivery wrote to the store")
			}
			if v := h.run(open); v.State != opstore.StateCompleted {
				t.Fatalf("an operation accepted before: %v, want completed", v.State)
			}

			h.disk.plenty()
			h.do(create)
			h.do(del)
		})
	}
}

// TestStateDisk_RetireAndPlacementDelete: a retire-if-unknown and a placement
// delete, which record something too, are refused the same way and write
// nothing.
func TestStateDisk_RetireAndPlacementDelete(t *testing.T) {
	for _, tc := range diskShort {
		t.Run(tc.name, func(t *testing.T) {
			h, c := gateHarness(t, nil)
			known, r := reqP(h, "vm-1", rid(), kCreate, 1), reqP(h, "vm-2", rid(), kCreate, 1)
			wantRetire(t, h, c, known, opstore.RetireApplied)
			tc.set(h.disk)
			before := h.s.Position()
			if _, err := retire(t, h, c, r); !errors.Is(err, opstore.ErrStateDiskLow) || errors.Is(err, opstore.ErrStoreFull) {
				t.Fatalf("retire: %v, want ErrStateDiskLow", err)
			}
			wantRetire(t, h, c, known, opstore.RetireAlreadyApplied)
			if h.tombstoned(r) || h.s.Position() != before {
				t.Fatal("the refused retirement wrote")
			}
			h.disk.plenty()
			wantRetire(t, h, c, r, opstore.RetireApplied)

			p := newPlacement(t, nil)
			tc.set(p.h.disk)
			before = p.h.s.Position()
			pr := p.req("req-1")
			if res, err := p.apply(pr); err != nil || !isRefusal(res, tc.refusal) {
				t.Fatalf("placement delete: %+v %v, want %v", res, err, tc.refusal)
			}
			if p.h.s.Position() != before {
				t.Fatal("the refused placement delete wrote")
			}
			p.nothingRecorded(pr, 0)
			p.h.disk.plenty()
			p.mustAccept(pr)
			tc.set(p.h.disk)
			if res, err := p.apply(pr); err != nil || res.Outcome != opstore.AdminDeleteKnown {
				t.Fatalf("the admitted placement delete again: %+v %v, want known", res, err)
			}
			p.run(pr)
			p.deleted(pr)
		})
	}
}

// TestStateDisk_Hysteresis: exactly the reserve is enough; once below it, one
// byte or inode less than twice the reserve is not, and twice is. The two
// dimensions are judged apart: one that was never low does not have to reach
// twice its reserve.
func TestStateDisk_Hysteresis(t *testing.T) {
	const plentyBytes, plentyInodes = 1 << 39, 1 << 25
	type step struct {
		bytes, inodes uint64
		refused       bool
	}
	for _, tc := range []struct {
		name  string
		steps []step
	}{
		{"bytes", []step{{diskBytes, plentyInodes, false}, {diskBytes - 1, plentyInodes, true}, {diskBytes, plentyInodes, true},
			{2*diskBytes - 1, plentyInodes, true}, {2 * diskBytes, plentyInodes, false}, {diskBytes, plentyInodes, false}}},
		{"inodes", []step{{plentyBytes, diskInodes, false}, {plentyBytes, diskInodes - 1, true}, {plentyBytes, diskInodes, true},
			{plentyBytes, 2*diskInodes - 1, true}, {plentyBytes, 2 * diskInodes, false}, {plentyBytes, diskInodes, false}}},
		{"each on its own", []step{{diskBytes - 1, diskInodes, true}, {2 * diskBytes, diskInodes, false},
			{diskBytes, diskInodes - 1, true}, {diskBytes, 2 * diskInodes, false}}},
		{"both", []step{{diskBytes - 1, diskInodes - 1, true}, {2 * diskBytes, diskInodes, true}, {diskBytes, 2 * diskInodes, false}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.fresh()
			for i, st := range tc.steps {
				h.disk.free(st.bytes, st.inodes)
				d := h.admit(h.req(fmt.Sprintf("vm-%d", i), rid(), kCreate, 1))
				if st.refused {
					wantRefusal(t, d, opstore.RefusalStateDiskLow)
				} else if d.Outcome != opstore.OutcomeAccepted {
					t.Fatalf("step %d (%d bytes, %d inodes free): %+v, want accepted", i, st.bytes, st.inodes, d)
				}
			}
		})
	}
}

// TestStateDisk_NoInodeLimit: a filesystem that reports no inodes at all
// (Btrfs) is judged by its bytes only.
func TestStateDisk_NoInodeLimit(t *testing.T) {
	h := newHarness(t)
	h.fresh()
	h.disk.space = opstore.DiskSpace{FreeBytes: diskBytes, TotalBytes: 1 << 40}
	h.mustAccept(h.req("vm-1", rid(), kCreate, 1))
	h.disk.space.FreeBytes--
	wantRefusal(t, h.admit(h.req("vm-2", rid(), kCreate, 1)), opstore.RefusalStateDiskLow)
}

// TestStateDisk_FailedMeasurement: a failure refuses, the next measurement
// that succeeds decides again by itself: it accepts at the reserve when the
// filesystem was not low before, and still asks for twice the reserve when it
// was. OnStateDisk hears each change once, not each refusal.
func TestStateDisk_FailedMeasurement(t *testing.T) {
	h := newHarness(t)
	var levels []opstore.StateDiskLevel
	h.opts = func(o *opstore.Options) {
		o.OnStateDisk = func(st opstore.StateDiskState) {
			if (st.Err != nil) != (st.Level == opstore.StateDiskUnmeasured) || st.ReserveBytes != diskBytes || st.ReserveInodes != diskInodes {
				t.Errorf("state %+v", st)
			}
			levels = append(levels, st.Level)
		}
	}
	h.fresh()
	try := func(want opstore.Refusal) {
		t.Helper()
		for range 3 {
			d := h.admit(h.req(fmt.Sprintf("vm-%x", rid()), rid(), kCreate, 1))
			if want == opstore.RefusalNone && d.Outcome != opstore.OutcomeAccepted || want != opstore.RefusalNone && !d.IsRefusal(want) {
				t.Fatalf("%+v, want %v", d, want)
			}
		}
	}
	try(opstore.RefusalNone)
	h.disk.fail(errors.New("statfs"))
	try(opstore.RefusalStateDiskUnmeasured)
	h.disk.free(diskBytes, diskInodes)
	try(opstore.RefusalNone)
	h.disk.free(diskBytes-1, diskInodes)
	try(opstore.RefusalStateDiskLow)
	h.disk.fail(errors.New("statfs"))
	try(opstore.RefusalStateDiskUnmeasured)
	h.disk.free(2*diskBytes-1, diskInodes)
	try(opstore.RefusalStateDiskLow)
	h.disk.free(2*diskBytes, diskInodes)
	try(opstore.RefusalNone)
	want := []opstore.StateDiskLevel{opstore.StateDiskUnmeasured, opstore.StateDiskOK, opstore.StateDiskLow,
		opstore.StateDiskUnmeasured, opstore.StateDiskLow, opstore.StateDiskOK}
	if !slices.Equal(levels, want) {
		t.Fatalf("changes %v, want %v", levels, want)
	}
}

// TestStateDisk_Order: a store above its size threshold on a low filesystem
// is refused STORE_FULL, and the filesystem comes before the ledger gate.
func TestStateDisk_Order(t *testing.T) {
	h := newHarness(t)
	h.opts = func(o *opstore.Options) { o.MaxStoreBytes = 1 }
	h.fresh()
	h.disk.free(0, 0)
	wantRefusal(t, h.admit(h.req("vm", rid(), kCreate, 1)), opstore.RefusalStoreFull)

	g, _ := gateHarness(t, func(o *opstore.Options) { o.MaxPendingReceipts = 1 })
	g.mustAccept(reqP(g, "vm-1", rid(), kCreate, 1))
	next := reqP(g, "vm-2", rid(), kCreate, 1)
	wantRefusal(t, g.admit(next), opstore.RefusalLedgerBehind)
	g.disk.free(0, 0)
	wantRefusal(t, g.admit(next), opstore.RefusalStateDiskLow)
}

// TestStateDisk_ConfiguredReserve: the reserve comes from the options, and is
// bounded so that twice it does not overflow.
func TestStateDisk_ConfiguredReserve(t *testing.T) {
	h := newHarness(t)
	h.opts = func(o *opstore.Options) { o.StateDiskReserveBytes, o.StateDiskReserveInodes = 1000, 10 }
	h.fresh()
	h.disk.free(1000, 10)
	h.mustAccept(h.req("vm-1", rid(), kCreate, 1))
	h.disk.free(1000, 9)
	wantRefusal(t, h.admit(h.req("vm-2", rid(), kCreate, 1)), opstore.RefusalStateDiskLow)

	h.opts = func(o *opstore.Options) { o.StateDiskReserveBytes = 1<<63 - 1 }
	h.restart()
	h.disk.free(opstore.MaxStateDiskReserve, 1<<25)
	if st := h.s.MeasureStateDisk(); st.Level != opstore.StateDiskOK || st.ReserveBytes != opstore.MaxStateDiskReserve {
		t.Fatalf("%+v", st)
	}
}

// TestStateDisk_MeasuresAtEachAdmission: every new operation is judged by a
// measurement of its own, and a re-delivery needs none.
func TestStateDisk_MeasuresAtEachAdmission(t *testing.T) {
	h := newHarness(t)
	h.fresh()
	r := h.req("vm", rid(), kCreate, 1)
	n := h.disk.measured()
	h.mustAccept(r)
	if got := h.disk.measured(); got != n+1 {
		t.Fatalf("%d measurements for one admission", got-n)
	}
	h.admit(r)
	if got := h.disk.measured(); got != n+1 {
		t.Fatal("a re-delivery measured the state filesystem")
	}
}

// TestStateDisk_QuarantineBelowReserve: a quarantine writes its records below
// the reserve and stays after a restart.
func TestStateDisk_QuarantineBelowReserve(t *testing.T) {
	h := newHarness(t)
	h.fresh()
	h.disk.free(0, 0)
	h.s.Journal().Quarantine(journal.LostInconsistentStore, "test")
	if file, anchor := quarantineEvidence(h.mem, h.dir); !file || !anchor {
		t.Fatalf("quarantine records below the reserve: file %v, anchor log %v", file, anchor)
	}
	wantRefusal(t, h.admit(h.req("vm", rid(), kCreate, 1)), opstore.RefusalQuarantined)
	_ = h.s.Close()
	s := h.open()
	defer func() { _ = s.Close() }()
	if st, why := s.Journal().State(); st != journal.StateLost || why != journal.LostInconsistentStore {
		t.Fatalf("after a restart: %v %v", st, why)
	}
	if _, err := s.Recover(context.Background()); err == nil {
		t.Fatal("a quarantined store recovered")
	}
}
