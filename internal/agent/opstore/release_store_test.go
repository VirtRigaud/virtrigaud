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
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// These tests open the stores that released agents wrote
// (testdata/release-stores) with the current code. A failure means that an
// agent upgraded from that release would misread its host's store: fix the
// code, never the stored files.

const releaseStoresDir = "testdata/release-stores"

// plentyDisk keeps the free space of the machine that runs the tests out of
// them.
func plentyDisk(h *harness, o *opstore.Options) { o.StateDisk = h.disk }

// TestReleaseStores_Complete: every directory of release stores is one that
// the other tests open, with every shape.
func TestReleaseStores_Complete(t *testing.T) {
	entries, err := os.ReadDir(releaseStoresDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if !strings.HasPrefix(e.Name(), "v") {
			t.Errorf("%s/%s is not named after a release (v...): no test opens it", releaseStoresDir, e.Name())
			continue
		}
		for _, shape := range []string{storeBase, storeFull, storeQuarantined} {
			if _, err := os.Stat(filepath.Join(releaseStoresDir, e.Name(), shape, expectedFile)); err != nil {
				t.Error(err)
			}
		}
	}
}

// eachReleaseStore runs fn for the store of the given shape of every release.
func eachReleaseStore(t *testing.T, shape string, fn func(t *testing.T, dir string, want releaseStore)) {
	t.Helper()
	releases, err := filepath.Glob(filepath.Join(releaseStoresDir, "v*"))
	if err != nil || len(releases) == 0 {
		t.Fatalf("no release stores in %s: %v", releaseStoresDir, err)
	}
	for _, rel := range releases {
		t.Run(filepath.Base(rel)+"/"+shape, func(t *testing.T) {
			b, err := os.ReadFile(filepath.Join(rel, shape, expectedFile)) // #nosec G304 -- a test's own files
			if err != nil {
				t.Fatal(err)
			}
			var want releaseStore
			dec := json.NewDecoder(bytes.NewReader(b))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&want); err != nil {
				t.Fatal(err)
			}
			if len(want.Ops) == 0 {
				t.Fatal("the expectations name no operation")
			}
			fn(t, filepath.Join(rel, shape, storeSubdir), want)
		})
	}
}

// readableShapes are the shapes this build can open.
func readableShapes() []string {
	if scopeRecords {
		return []string{storeBase, storeFull}
	}
	return []string{storeBase}
}

func wantView(t *testing.T, name string, got, want opstore.OpView) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s:\n got %+v\nwant %+v", name, got, want)
	}
}

// wantPosition asserts the store's position and recorded schema.
func wantPosition(t *testing.T, s *opstore.Store, want releaseStore) {
	t.Helper()
	pos := s.Position()
	if !bytes.Equal(pos.StoreID[:], want.StoreID) || pos.Seq != want.Seq || !bytes.Equal(pos.Head[:], want.Head) {
		t.Fatalf("position %x/%d/%x, want %x/%d/%x", pos.StoreID, pos.Seq, pos.Head, want.StoreID, want.Seq, want.Head)
	}
	info, err := s.Journal().Schema(t.Context())
	if err != nil || info.SchemaVersion != want.Schema || info.MinReaderVersion != want.MinReader {
		t.Fatalf("schema %+v %v, want %d with min reader %d", info, err, want.Schema, want.MinReader)
	}
}

// wantReplay asserts that opening the store replayed its audit events, each
// of which decoded, and that they name what the release did.
func wantReplay(t *testing.T, h *harness, want releaseStore) {
	t.Helper()
	h.auditMu.Lock()
	defer h.auditMu.Unlock()
	terminal := map[string]bool{}
	var admin []opstore.AuditEvent
	replayed := map[uint64]bool{}
	for _, ev := range h.audit {
		if ev.Event == opstore.EventAuditReplayFailed || ev.Event == opstore.EventReplaySkipped {
			t.Fatalf("the audit replay: %+v", ev)
		}
		if !ev.Replayed {
			continue
		}
		replayed[ev.Seq] = true
		switch ev.Event {
		case "terminal":
			terminal[hex.EncodeToString(ev.Ref.OpID)] = true
		case "admin":
			admin = append(admin, ev)
		}
	}
	if len(replayed) == 0 {
		t.Fatal("no audit event was replayed")
	}
	for name, op := range want.Ops {
		if op.View.State == opstore.StateCompleted && !terminal[hex.EncodeToString(op.Request.OpID)] {
			t.Errorf("%s: completed, but no terminal audit event of it was replayed", name)
		}
	}
	released, ok := want.Ops["released/on"]
	if !ok {
		return
	}
	for _, ev := range admin {
		if bytes.Equal(ev.Ref.OpID, released.Request.OpID) && ev.State == opstore.StateFailedDirty && ev.VMUID == released.Request.VMUID {
			return
		}
	}
	t.Errorf("no admin event of the released operation was replayed: %+v", admin)
}

// wantRecords asserts that every record of want is in the store, unchanged.
func wantRecords(t *testing.T, s *opstore.Store, want map[string]map[string]string) {
	t.Helper()
	got := releaseRecords(t, s)
	for bucket, recs := range want {
		if !maps.Equal(got[bucket], recs) {
			t.Errorf("bucket %s: %d records that differ from the release's %d", bucket, len(got[bucket]), len(recs))
		}
	}
}

// TestReleaseStore_Read: opening a released store commits nothing to it, and
// everything in it reads as it did in its own release.
func TestReleaseStore_Read(t *testing.T) {
	for _, shape := range readableShapes() {
		eachReleaseStore(t, shape, func(t *testing.T, dir string, want releaseStore) {
			h := releaseHarness(t, shape, copyStore(t, dir))
			s := h.open()
			if st, reason := s.Journal().State(); st != journal.StateUnattested {
				t.Fatalf("state %v{%s}, want unattested", st, reason)
			}
			wantPosition(t, s, want)
			wantReplay(t, h, want)
			wantRecords(t, s, want.Records)
			for name, op := range want.Ops {
				v, ok := h.lookup(op.Request)
				if !ok {
					t.Fatalf("%s: not found", name)
				}
				wantView(t, name, v, op.View)
			}
			h.verifyChain()
			if err := s.Journal().Scrub(t.Context()); err != nil {
				t.Fatalf("scrub: %v", err)
			}
			if shape == storeFull {
				wantFullRecords(t, h, want)
			}
		})
	}
}

// wantFullRecords reads the records only storeFull has, through the packages
// that own them.
func wantFullRecords(t *testing.T, h *harness, want releaseStore) {
	t.Helper()
	st := fencingState(t, h)
	if st.HW.Counter != testFloor+1 || !bytes.Equal(st.HW.Holder, holderOf(1)) || st.FenceFloor != testFloor || st.MinGeneration != 1 ||
		len(st.HWGrant) == 0 {
		t.Errorf("fencing state %+v", st)
	}
	if rec, found, err := h.s.LoadClockFloor(t.Context()); err != nil || !found || !bytes.Equal(rec, releaseFloor) {
		t.Errorf("clock floor %q %v %v", rec, found, err)
	}
	j := h.s.Journal()
	checkScope(t, j)
	create := want.Ops["kept/create"].Request
	if err := j.View(t.Context(), func(tx *journal.Tx) error {
		p, ok, err := storage.GetPool(tx, releasePool)
		if err != nil || !ok || p.GetEpochHw() != 9 || p.GetState() != pb.StoragePoolState_STORAGE_POOL_STATE_READY ||
			!bytes.Equal(p.GetLastMarker().GetOpId(), create.OpID) {
			t.Errorf("pool %v %v %v", p, ok, err)
		}
		b, ok, err := storage.GetBinding(tx, create.VMUID, releaseBinding)
		if err != nil || !ok || b.GetState() != pb.StorageBindingState_STORAGE_BINDING_STATE_LIVE || len(b.GetFiles()) != 1 ||
			b.GetFiles()[0].GetSizeMin() != 1<<30 {
			t.Errorf("binding %v %v %v", b, ok, err)
		}
		c, ok, err := storage.GetCache(tx, releasePool, releaseDigest, 1)
		if err != nil || !ok || c.GetState() != pb.StorageCacheState_STORAGE_CACHE_STATE_PUBLISHED || c.GetRawSize() != 1<<20 {
			t.Errorf("cache entry %v %v %v", c, ok, err)
		}
		deleted := want.Ops["deleted/delete"].Request
		op, ok, err := storage.GetOp(tx, ref(create), releaseSubKey)
		if err != nil || !ok || op.GetSubStep() != pb.StorageSubStep_STORAGE_SUB_STEP_DONE || op.GetVmUid() != create.VMUID {
			t.Errorf("storage operation %v %v %v", op, ok, err)
		}
		in, ok, err := storage.GetInternalOp(tx, releaseInternal)
		if err != nil || !ok || in.GetSubStep() != pb.StorageSubStep_STORAGE_SUB_STEP_STAGED || in.GetStagingName() != "staging-1" {
			t.Errorf("internal storage operation %v %v %v", in, ok, err)
		}
		if gone, err := storage.Tombstoned(tx, deleted.VMUID, releaseBinding); err != nil || !gone {
			t.Errorf("storage tombstone: %v %v", gone, err)
		}
		id, pr, ok, err := storage.ProjectOfBinding(tx, create.VMUID, releaseBinding)
		if err != nil || !ok || !releaseProject.Contains(id) || pr.GetHardBytes() != 1<<30 {
			t.Errorf("project %d %v %v %v", id, pr, ok, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// TestReleaseStore_Resume: an agent upgraded on a host that lost power while
// steps were running resolves every operation as its own release would have,
// runs no once or irreversible step a second time, answers a repeated
// delivery from the record, admits by what the release recorded, and takes
// new work.
func TestReleaseStore_Resume(t *testing.T) {
	for _, shape := range readableShapes() {
		eachReleaseStore(t, shape, func(t *testing.T, dir string, want releaseStore) {
			for _, done := range []bool{true, false} {
				t.Run(fmt.Sprintf("running steps done=%v", done), func(t *testing.T) {
					h := restartRelease(t, shape, dir, want, done, plentyDisk)
					for name, op := range want.Ops {
						after := op.IfNotDone
						if done {
							after = op.IfDone
						}
						v, ok := h.lookup(op.Request)
						if !ok {
							t.Fatalf("%s: not found", name)
						}
						wantView(t, name, v, after)
						wantRuns(t, h, name, op)
					}
					redeliver(t, h, want)
					n := newWorker(t, h, shape, want)
					n.refusals()
					n.work()
					h.verifyChain()
					if refs := h.restart(); len(refs) != 0 {
						t.Errorf("%d operations still runnable after a second restart", len(refs))
					}
				})
			}
		})
	}
}

// wantRuns asserts how often the steps of op ran after the restart: not at
// all when they were done before, and at most once when they had not started.
// The step that was running may have had its effect, so only a repeatable one
// may run again.
func wantRuns(t *testing.T, h *harness, name string, op releaseOp) {
	t.Helper()
	open := op.View.State == opstore.StateAccepted
	for _, st := range testPlans[op.Request.Kind] {
		most := 0
		running := op.RunningStep == st.Name
		if open || (running && !st.Once && !st.Irreversible) {
			most = 1
		}
		if n := h.exec.effects(op.Request.OpID, st.Name); n > most {
			t.Errorf("%s: step %s ran %d times after the restart, want at most %d", name, st.Name, n, most)
		}
		open = open || running
	}
}

// redeliver delivers every operation again, and runs it as the server would:
// the store knows each one, and nothing happens on the host.
func redeliver(t *testing.T, h *harness, want releaseStore) {
	t.Helper()
	before := maps.Clone(h.exec.runs)
	for name, op := range want.Ops {
		if !bytes.Equal(op.Request.EnrolmentID, want.EnrolmentID) {
			continue // the frozen enrolment's
		}
		d := h.admit(op.Request)
		if d.Outcome != opstore.OutcomeKnown {
			t.Errorf("%s delivered again: outcome %v refusal %v, want known", name, d.Outcome, d.Refusal)
			continue
		}
		if op.View.Tombstoned {
			// Compacted: there is no record left to run.
			if _, err := h.s.Execute(t.Context(), ref(op.Request), nil); !errors.Is(err, opstore.ErrUnknownOperation) {
				t.Errorf("%s run again: %v, want ErrUnknownOperation", name, err)
			}
			continue
		}
		if v := h.run(op.Request); v.State != d.Op.State {
			t.Errorf("%s run again ended %v{%s}, was %v", name, v.State, v.Reason, d.Op.State)
		}
	}
	if !maps.Equal(before, h.exec.runs) {
		t.Error("a repeated delivery ran a step")
	}
}

// releaseWorker sends new operations to a resumed store, attested again if it is
// a fencing one.
type releaseWorker struct {
	t       *testing.T
	h       *harness
	want    releaseStore
	mint    opstore.Epoch
	epoch   *opstore.Epoch
	session []byte
}

func newWorker(t *testing.T, h *harness, shape string, want releaseStore) *releaseWorker {
	t.Helper()
	w := &releaseWorker{t: t, h: h, want: want, mint: want.Ops["kept/create"].Request.MintEpoch}
	if shape != storeBase {
		w.session = fencingAttest(t, h, nil)
		w.epoch = &opstore.Epoch{Counter: testFloor + 1, Holder: holderOf(1)}
	}
	return w
}

func (w *releaseWorker) req(vm string, binding []byte, kind providerv1.OperationKind, attempt uint64) opstore.Request {
	r := w.h.req(vm, binding, kind, attempt)
	r.MintEpoch = w.mint
	if w.epoch != nil {
		r.FencingEpoch, r.Session, r.FencingGeneration = w.epoch, w.session, 1
	}
	return r
}

// refusals sends operations that only what the release recorded forbids.
func (w *releaseWorker) refusals() {
	w.t.Helper()
	of := func(name string, kind providerv1.OperationKind, attempt uint64) opstore.Request {
		r := w.want.Ops[name].Request
		return w.req(r.VMUID, r.BindingID, kind, attempt)
	}
	old := of("kept/off", kPowerOff, 7)
	old.MintEpoch.Counter--
	for _, c := range []struct {
		name string
		req  opstore.Request
		want opstore.Refusal
	}{
		{"a create for a deleted VM", of("deleted/create", kCreate, 7), opstore.RefusalVMBindingStale},
		{"a create for a deleted VM whose records are compacted", of("compacted/create", kCreate, 7), opstore.RefusalVMBindingStale},
		{"an operation on a VM whose last outcome is unknown", of("unknown/on", kPowerOff, 7), opstore.RefusalVMBusy},
		{"another operation with a used attempt number", of("kept/off", kPowerOff, 1), opstore.RefusalOpIDConflict},
		{"an operation minted before the enrolment", old, opstore.RefusalGrantMismatch},
	} {
		if d := w.h.admit(c.req); !d.IsRefusal(c.want) {
			w.t.Errorf("%s: outcome %v refusal %v, want refusal %v", c.name, d.Outcome, d.Refusal, c.want)
		}
	}
}

// work powers off a VM the release created and runs a new VM's whole life.
func (w *releaseWorker) work() {
	w.t.Helper()
	kept := w.want.Ops["kept/create"].Request
	w.h.do(w.req(kept.VMUID, kept.BindingID, kPowerOff, 7))
	b := rid()
	for _, kind := range []providerv1.OperationKind{kCreate, kPowerOff, kDelete} {
		w.h.do(w.req("vm-new", b, kind, 7))
	}
}

// TestReleaseStore_Migrate: a store without the storage, fencing and scope
// records gets them when an agent that has them opens it, and keeps every
// record it had.
func TestReleaseStore_Migrate(t *testing.T) {
	if !scopeRecords {
		t.Skip("this build adds no records to a base store")
	}
	eachReleaseStore(t, storeBase, func(t *testing.T, dir string, want releaseStore) {
		h := releaseHarness(t, storeFull, copyStore(t, dir))
		h.enrol = want.EnrolmentID
		s := h.open()
		if info, err := s.Journal().Schema(t.Context()); err != nil || info.SchemaVersion != want.Schema {
			t.Fatalf("schema before continuity %+v %v, want %d still", info, err, want.Schema)
		}
		if err := s.EstablishContinuity(t.Context()); err != nil {
			t.Fatal(err)
		}
		info, err := s.Journal().Schema(t.Context())
		if err != nil || info.SchemaVersion != journal.SchemaVMScope || info.MinReaderVersion != journal.SchemaStorage {
			t.Fatalf("schema %+v %v, want %d with min reader %d", info, err, journal.SchemaVMScope, journal.SchemaStorage)
		}
		wantRecords(t, s, want.Records)
		h.verifyChain()
		_ = s.Close()
		h.s = nil
		h.boot()
		for name, op := range want.Ops {
			v, _ := h.lookup(op.Request)
			wantView(t, name, v, op.IfNotDone)
		}
	})
}

// TestReleaseStore_ConfirmFreeze: the enrolment a release froze can be
// confirmed and discarded after the upgrade, and its successor's operations
// stay.
func TestReleaseStore_ConfirmFreeze(t *testing.T) {
	eachReleaseStore(t, storeBase, func(t *testing.T, dir string, want releaseStore) {
		h := restartRelease(t, storeBase, dir, want, true)
		if err := h.s.ConfirmFreeze(t.Context(), want.FrozenID); err != nil {
			t.Fatalf("confirm the freeze: %v", err)
		}
		for name, op := range want.Ops {
			v, ok := h.lookup(op.Request)
			if old := bytes.Equal(op.Request.EnrolmentID, want.FrozenID); ok == old {
				t.Errorf("%s: found %v after the discard of the old enrolment", name, ok)
			} else if ok {
				wantView(t, name, v, op.IfDone)
			}
		}
		h.verifyChain()
	})
}

// TestReleaseStore_Quarantined: a store its release quarantined stays
// quarantined for the same reason, never recovers, and still answers reads.
func TestReleaseStore_Quarantined(t *testing.T) {
	if !scopeRecords {
		t.Skip("this build refuses the store (TestReleaseStore_TooNew)")
	}
	eachReleaseStore(t, storeQuarantined, func(t *testing.T, dir string, want releaseStore) {
		h := releaseHarness(t, storeQuarantined, copyStore(t, dir))
		h.enrol = want.EnrolmentID
		for range 2 {
			s := h.open()
			if st, reason := s.Journal().State(); st != journal.StateLost || string(reason) != want.Lost || want.Lost == "" {
				t.Fatalf("state %v{%s}, want lost{%s}", st, reason, want.Lost)
			}
			wantPosition(t, s, want)
			if err := s.EstablishContinuity(t.Context()); !errors.Is(err, journal.ErrLost) {
				t.Fatalf("continuity: %v, want lost", err)
			}
			if _, err := s.Recover(t.Context()); !errors.Is(err, journal.ErrLost) {
				t.Fatalf("recover: %v, want lost", err)
			}
			for name, op := range want.Ops {
				v, ok := h.lookup(op.Request)
				if !ok {
					t.Fatalf("%s: not found", name)
				}
				wantView(t, name, v, op.View)
			}
			_ = s.Close()
		}
	})
}

// TestReleaseStore_TooNew: the current code, opened without the kinds of
// record storeFull has, refuses it and leaves every byte of it alone.
func TestReleaseStore_TooNew(t *testing.T) {
	for _, shape := range []string{storeFull, storeQuarantined} {
		eachReleaseStore(t, shape, func(t *testing.T, dir string, _ releaseStore) {
			d := copyStore(t, dir)
			before := storeFiles(t, d)
			s, err := opstore.Open(t.Context(), releaseOptions(storeBase, d, newTestExec()))
			if !errors.Is(err, journal.ErrSchemaTooNew) {
				if s != nil {
					_ = s.Close()
				}
				t.Fatalf("open: %v, want ErrSchemaTooNew", err)
			}
			if after := storeFiles(t, d); !reflect.DeepEqual(before, after) {
				t.Fatalf("a refused open changed the store: %v, had %v", slices.Sorted(maps.Keys(after)), slices.Sorted(maps.Keys(before)))
			}
		})
	}
}

// storeFiles returns the content of every file under dir.
func storeFiles(t *testing.T, dir string) map[string][]byte {
	t.Helper()
	out := map[string][]byte{}
	if err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(p) // #nosec G304,G122 -- a test's own files
		out[p] = b
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return out
}
