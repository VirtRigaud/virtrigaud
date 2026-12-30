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
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/projectbeskar/virtrigaud/internal/agent/executor"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// This file writes the stores under testdata/release-stores, and holds what
// the writer shares with the tests that read them (release_store_test.go).
//
// A release's stores are written once, by the code of that release, and never
// again: see testdata/release-stores/README.md. This file uses only what the
// packages offered at the oldest release it writes stores for, because it is
// copied into that release's tree to write them.

const (
	// releaseStoresEnv names the directory TestWriteReleaseStores writes to.
	releaseStoresEnv = "VRTG_WRITE_RELEASE_STORES"
	// expectedFile describes a store: what its own release read from it.
	expectedFile = "expected.json"
	// storeSubdir holds the store's files, as they lie in a state directory.
	storeSubdir = "state"

	// storeBase is a store without fencing, storage or scope records
	// (journal schema 2), with a frozen earlier enrolment.
	storeBase = "base"
	// storeFull is a store with fencing, storage and scope records (journal
	// schema 5).
	storeFull = "full"
	// storeQuarantined is a store like storeFull that was quarantined by an
	// approved request.
	storeQuarantined = "quarantined"

	releasePool = "pool-a"
	// releaseSubKey is the sub-key of the storage operation of a Create.
	releaseSubKey uint16 = 1
)

// Values the writer puts into the storage and scope records of storeFull.
var (
	releaseDigest  = bytes.Repeat([]byte{0xd1}, storage.DigestLen)
	releaseBinding = bytes.Repeat([]byte{0xb1}, 16)
	// releaseInternal is the id of an agent-internal storage operation.
	releaseInternal = bytes.Repeat([]byte{0xa1}, 16)
	releaseFloor    = []byte("a clock floor record, opaque to the store")
	releaseProject  = storage.ProjectRange{Base: 100_000, Count: 100}
)

// releaseStore is the content of expectedFile.
type releaseStore struct {
	// EnrolmentID is the active enrolment; FrozenID a frozen earlier one.
	EnrolmentID, FrozenID []byte
	// StoreID, Seq and Head are the store's position.
	StoreID, Head []byte
	Seq           uint64
	// Schema and MinReader are the recorded schema numbers.
	Schema, MinReader uint32
	// Lost is the reason the store is quarantined with, if it is.
	Lost string
	// Ops are the operations, by name.
	Ops map[string]releaseOp
	// Records holds the SHA-256 of every record of every client bucket, by
	// bucket and hexadecimal key.
	Records map[string]map[string]string
}

// releaseOp is one operation of a releaseStore.
type releaseOp struct {
	// Request is the operation's request.
	Request opstore.Request
	// View is what the store said of it when it was copied.
	View opstore.OpView
	// Running is the effect of the step that was running when the store was
	// copied, and RunningStep its name: the journal cannot say whether it
	// happened. Empty when none was.
	Running, RunningStep string
	// IfDone and IfNotDone are what the store said after a restart that ran
	// every runnable operation, when the running steps had, and had not, had
	// their effect.
	IfDone, IfNotDone opstore.OpView
}

// releaseOptions returns the options of a store of the given shape in dir.
func releaseOptions(shape, dir string, x executor.Executor) opstore.Options {
	jo := journal.Options{Dir: dir, OpenTimeout: 200 * time.Millisecond, LedgerRetention: true, CheckpointEvery: 8, AnchorRotateBytes: 2048}
	if shape != storeBase {
		jo = scopeOptions(storage.JournalOptions(jo))
	}
	return opstore.Options{Journal: jo, Executor: x, Fencing: shape != storeBase, ReplayAudit: true,
		InspectAttempts: 2, InspectBackoff: time.Millisecond}
}

// releaseHarness is a harness on a store of the given shape in dir, on the
// real file system. Its host shows no effect of any earlier step, so that what
// is known of them comes from the store alone. Each of edits then changes the
// store's options.
func releaseHarness(t *testing.T, shape, dir string, edits ...func(*harness, *opstore.Options)) *harness {
	t.Helper()
	h := newHarness(t)
	h.dir = dir
	h.opts = func(o *opstore.Options) {
		audit := o.Audit
		*o = releaseOptions(shape, dir, h.exec)
		o.Audit = audit
		for _, edit := range edits {
			edit(h, o)
		}
	}
	return h
}

// copyStore copies the files of a store into a new directory, with the modes
// the agent gives them, and returns it.
func copyStore(t *testing.T, src string) string {
	t.Helper()
	dst := filepath.Join(t.TempDir(), storeSubdir)
	copyStoreTo(t, src, dst)
	return dst
}

func copyStoreTo(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		to := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(to, 0o700)
		}
		b, err := os.ReadFile(p) // #nosec G304 -- a test's own files
		if err != nil {
			return err
		}
		return os.WriteFile(to, b, 0o600)
	})
	if err != nil {
		t.Fatalf("copy the store: %v", err)
	}
}

// releaseRecords hashes every record of the store's client buckets. Reading a
// record verifies its trailer.
func releaseRecords(t *testing.T, s *opstore.Store) map[string]map[string]string {
	t.Helper()
	out := map[string]map[string]string{}
	stats := s.Journal().BucketStats()
	if err := s.Journal().View(t.Context(), func(tx *journal.Tx) error {
		for b := range stats {
			if strings.HasPrefix(b, "journal.") {
				continue
			}
			out[b] = map[string]string{}
			if err := tx.ForEach(b, nil, func(k, v []byte) error {
				sum := sha256.Sum256(v)
				out[b][hex.EncodeToString(k)] = hex.EncodeToString(sum[:])
				return nil
			}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("read the records: %v", err)
	}
	return out
}

// restartRelease starts a copy of the store in dir as an agent would, with
// or without the effects of the steps that were running, runs every runnable
// operation to its end, and returns the harness, still open.
func restartRelease(t *testing.T, shape, dir string, want releaseStore, done bool, edits ...func(*harness, *opstore.Options)) *harness {
	t.Helper()
	h := releaseHarness(t, shape, copyStore(t, dir), edits...)
	for _, op := range want.Ops {
		if done && op.Running != "" {
			h.exec.present[op.Running] = true
		}
	}
	h.enrol = want.EnrolmentID
	h.boot()
	return h
}

// TestWriteReleaseStores writes the stores of the release it is compiled in,
// into the directory named by the environment variable releaseStoresEnv. It
// is skipped without it: no test run writes into the source tree.
func TestWriteReleaseStores(t *testing.T) {
	root := os.Getenv(releaseStoresEnv)
	if root == "" {
		t.Skipf("%s is not set", releaseStoresEnv)
	}
	if !scopeRecords {
		t.Fatal("the stores are written by a development build, which has every kind of record")
	}
	for _, shape := range []string{storeBase, storeFull, storeQuarantined} {
		t.Run(shape, func(t *testing.T) {
			dir := filepath.Join(root, shape)
			if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("%s exists (%v): the stores of a release are written once", dir, err)
			}
			writeReleaseStore(t, shape, dir)
		})
	}
}

// writeReleaseStore writes one store and its expectedFile into dir.
func writeReleaseStore(t *testing.T, shape, dir string) {
	live := filepath.Join(t.TempDir(), storeSubdir)
	if err := os.Mkdir(live, 0o700); err != nil {
		t.Fatal(err)
	}
	w := &releaseWriter{t: t, shape: shape, ops: map[string]releaseOp{}, hold: map[string]string{},
		held: make(chan struct{}), resume: make(chan struct{})}
	w.h = releaseHarness(t, shape, live, func(h *harness, o *opstore.Options) { o.Executor = &holdingExec{testExec: h.exec, w: w} })
	w.h.boot()
	if shape == storeBase {
		w.base()
	} else {
		w.full()
	}
	state := filepath.Join(dir, storeSubdir)
	if shape == storeQuarantined {
		res, err := w.h.s.Admin(t.Context(), adminReq(w.h, opstore.AdminActionQuarantine, "request-quarantine", testFloor+1))
		if err != nil || res.Quarantined == "" {
			t.Fatalf("quarantine: %+v %v", res, err)
		}
		if err := w.h.s.Close(); err != nil {
			t.Fatal(err)
		}
		copyStoreTo(t, w.h.dir, state)
	} else {
		w.interrupt(state)
	}

	// What this release itself reads from the copy.
	want := releaseStore{EnrolmentID: w.h.enrol, FrozenID: w.frozen, Ops: w.ops}
	r := releaseHarness(t, shape, copyStore(t, state))
	s := r.open()
	if _, reason := s.Journal().State(); reason != "" {
		want.Lost = string(reason)
	}
	pos := s.Position()
	want.StoreID, want.Seq, want.Head = pos.StoreID[:], pos.Seq, pos.Head[:]
	info, err := s.Journal().Schema(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	want.Schema, want.MinReader = info.SchemaVersion, info.MinReaderVersion
	if want.Lost == "" {
		want.Records = releaseRecords(t, s)
	}
	views := func(h *harness, set func(*releaseOp, opstore.OpView)) {
		for name, op := range want.Ops {
			v, ok := h.lookup(op.Request)
			if !ok {
				t.Fatalf("%s: not in the store", name)
			}
			set(&op, v)
			want.Ops[name] = op
		}
	}
	views(r, func(op *releaseOp, v opstore.OpView) { op.View = v })
	if want.Lost == "" {
		views(restartRelease(t, shape, state, want, true), func(op *releaseOp, v opstore.OpView) { op.IfDone = v })
		views(restartRelease(t, shape, state, want, false), func(op *releaseOp, v opstore.OpView) { op.IfNotDone = v })
	}
	b, err := json.MarshalIndent(want, "", " ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, expectedFile), append(b, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
}

// releaseWriter fills one store.
type releaseWriter struct {
	t     *testing.T
	shape string
	h     *harness
	// epoch and session are the fencing epoch and attestation session of
	// new operations; nil without fencing.
	epoch   *opstore.Epoch
	session []byte
	frozen  []byte
	ops     map[string]releaseOp
	// hold names, by VM, the step that waits in its run: the run sends on
	// held, then waits until resume is closed.
	hold         map[string]string
	held, resume chan struct{}
}

// holdingExec is the test executor whose steps wait as its writer says.
type holdingExec struct {
	*testExec
	w *releaseWriter
}

func (e *holdingExec) Run(ctx context.Context, op executor.Operation, st executor.Step) error {
	if e.w.hold[op.VMUID] == st.Name {
		e.w.held <- struct{}{}
		<-e.w.resume
	}
	return e.testExec.Run(ctx, op, st)
}

// req returns a new request and remembers it under name.
func (w *releaseWriter) req(name string, binding []byte, kind providerv1.OperationKind) opstore.Request {
	r := w.h.req("vm-"+strings.SplitN(name, "/", 2)[0], binding, kind, 1)
	r.FencingEpoch, r.Session = w.epoch, w.session
	if w.epoch != nil {
		r.FencingGeneration = 1
	}
	r.OwnerNamespace, r.OwnerName = "default", r.VMUID
	w.ops[name] = releaseOp{Request: r}
	return r
}

// vm creates a VM and returns its binding.
func (w *releaseWriter) vm(name string) []byte {
	b := rid()
	w.h.do(w.req(name+"/create", b, kCreate))
	return b
}

// base fills a store without fencing: an enrolment with an operation that
// never ran, frozen by a second enrolment that then does the common work.
func (w *releaseWriter) base() {
	ctx := w.t.Context()
	e := opstore.Enrolment{HostID: "host-1", ID: w.h.enrol, ProviderUID: w.h.provider, InstallID: rid(), StartEpoch: w.h.start}
	if err := w.h.s.Enrol(ctx, e); err != nil {
		w.t.Fatal(err)
	}
	b := w.vm("before")
	w.h.mustAccept(w.req("before/off", b, kPowerOff))
	w.frozen, w.h.enrol = w.h.enrol, rid()
	e.ID, e.StartEpoch = w.h.enrol, w.h.start+1
	w.h.start++
	if err := w.h.s.Reenrol(ctx, e); err != nil {
		w.t.Fatal(err)
	}
	w.common()
}

// full fills a store with fencing, storage and scope records.
func (w *releaseWriter) full() {
	ctx, h := w.t.Context(), w.h
	if err := h.s.Enrol(ctx, opstore.Enrolment{HostID: "host-1", ID: h.enrol, ProviderUID: h.provider, InstallID: testInstall,
		StartEpoch: h.start, FenceFloor: testFloor}); err != nil {
		w.t.Fatal(err)
	}
	w.session = fencingAttest(w.t, h, nil)
	atGeneration(w.t, h, w.session, 1, 1)
	w.epoch = &opstore.Epoch{Counter: testFloor + 1, Holder: holderOf(1)}
	w.common()

	// An operation held OutcomeUnknown that an approved release ended: its
	// audit event is the one kind whose fields grew after the first release.
	r := w.unknown("released")
	res, err := h.s.OperationAdmin(ctx, opstore.OperationAdminRequest{
		Admin: adminReq(h, opstore.AdminActionOperationRelease, "request-release", testFloor+1),
		OpID:  r.OpID, BindingID: r.BindingID, VMUID: r.VMUID, Kind: r.Kind, Attempt: r.Attempt})
	if err != nil || res.Outcome != opstore.OperationAdminApplied {
		w.t.Fatalf("release: %+v %v", res, err)
	}
	if err := h.s.UpdateClockFloor(ctx, func([]byte) ([]byte, error) { return releaseFloor, nil }); err != nil {
		w.t.Fatal(err)
	}
	putScope(w.t, h.s.Journal())
	create, deleted := w.ops["kept/create"].Request, w.ops["deleted/delete"].Request
	op := &pb.StorageOpRef{EnrolmentId: create.EnrolmentID, OpId: create.OpID}
	if _, err := h.s.Journal().Update(ctx, func(tx *journal.Tx) error {
		_, err := storage.AllocateProject(tx, releaseProject, &pb.StorageProject{Pool: releasePool, VmUid: create.VMUID,
			BindingId: releaseBinding, CreateOp: op, HardBytes: 1 << 30})
		return errors.Join(err,
			storage.PutPool(tx, releasePool, &pb.StoragePool{PoolUuid: "pool-uuid-1", State: pb.StoragePoolState_STORAGE_POOL_STATE_READY,
				FsType: "xfs", MountPath: "/pool-a", EpochHw: 9, RegisteredSeq: 1, CacheQuotaBytes: 1 << 40,
				LastMarker: &pb.StorageMarker{Epoch: 9, EnrolmentId: op.GetEnrolmentId(), OpId: op.GetOpId(), JournalSeq: 3}}),
			storage.PutBinding(tx, create.VMUID, releaseBinding, &pb.StorageBinding{Pool: releasePool, CreateOp: op,
				CreateEnrolment: op.GetEnrolmentId(), ReadyGen: 1, State: pb.StorageBindingState_STORAGE_BINDING_STATE_LIVE,
				Files: []*pb.StorageBindingFile{{Name: "root.raw", Ino: 11, BtimeNs: 12, Stamp: "stamp", SizeMin: 1 << 30}}}),
			storage.PutCache(tx, releasePool, releaseDigest, 1, &pb.StorageCacheEntry{State: pb.StorageCacheState_STORAGE_CACHE_STATE_PUBLISHED,
				RawSha256: releaseDigest, RawSize: 1 << 20, SourceSize: 1 << 19, LastUsedUnix: 1_700_000_000}),
			storage.PutOp(tx, ref(create), releaseSubKey, &pb.StorageOp{Kind: pb.StorageOpKind_STORAGE_OP_KIND_CREATE, Pool: releasePool,
				VmUid: create.VMUID, BindingId: releaseBinding, SubStep: pb.StorageSubStep_STORAGE_SUB_STEP_DONE, LastSeq: 5}),
			storage.PutInternalOp(tx, releaseInternal, &pb.StorageOp{Kind: pb.StorageOpKind_STORAGE_OP_KIND_CACHE_PUBLISH, Pool: releasePool,
				SubStep: pb.StorageSubStep_STORAGE_SUB_STEP_STAGED, StagingName: "staging-1", ReservedBytes: 1 << 20}),
			storage.PutTombstone(tx, deleted.VMUID, releaseBinding, &pb.StorageTombstone{DeleteOpId: deleted.OpID,
				EnrolmentId: deleted.EnrolmentID, IntentSeq: 7}),
		)
	}); err != nil {
		w.t.Fatal(err)
	}
}

// common does the work of every store: VMs with operations in each lasting
// state, first some whose records a compaction then replaces by tombstones.
func (w *releaseWriter) common() {
	h := w.h
	h.do(w.req("compacted/delete", w.vm("compacted"), kDelete))
	if _, err := h.s.Compact(w.t.Context(), 100); err != nil {
		w.t.Fatal(err)
	}
	b := w.vm("kept")
	h.do(w.req("kept/off", b, kPowerOff))
	h.do(w.req("deleted/delete", w.vm("deleted"), kDelete))
	h.exec.fail["prepare"] = errDefinite
	refused := w.req("refused/create", rid(), kCreate)
	h.mustAccept(refused)
	if v := h.run(refused); v.State == opstore.StateCompleted {
		w.t.Fatalf("a refused create ended %+v", v)
	}
	w.unknown("unknown")
}

// unknown leaves a power-on whose outcome is unknown.
func (w *releaseWriter) unknown(name string) opstore.Request {
	h := w.h
	r := w.req(name+"/on", w.vm(name), kPowerOn)
	h.mustAccept(r)
	h.exec.fail["power"], h.exec.probe = errors.New("connection reset"), errors.New("probe failed")
	defer func() { h.exec.probe = nil }()
	if v := h.run(r); v.State != opstore.StateOutcomeUnknown {
		w.t.Fatalf("%s ended %+v, want OutcomeUnknown", name, v)
	}
	return r
}

// interrupt accepts one operation that does not start, starts one of each
// class of step and one Delete whose first step is done and whose second
// runs, and copies the store into dst while these steps run: the files a host
// holds after a power cut at that moment.
func (w *releaseWriter) interrupt(dst string) {
	h := w.h
	h.mustAccept(w.req("accepted/off", w.vm("accepted"), kPowerOff))
	running := []struct {
		name string
		kind providerv1.OperationKind
		step string
	}{
		{"irreversible", kDelete, "stop"},
		{"later", kDelete, "remove"},
		{"once", kPowerOn, "power"},
		{"repeatable", kReconfig, "apply"},
	}
	bindings := map[string][]byte{}
	for _, r := range running {
		bindings[r.name] = w.vm(r.name)
		w.hold["vm-"+r.name] = r.step
	}

	ended := make(chan error, len(running))
	for _, run := range running {
		name := run.name + "/interrupted"
		r := w.req(name, bindings[run.name], run.kind)
		op := w.ops[name]
		op.Running, op.RunningStep = effKey(r.OpID, run.step), run.step
		w.ops[name] = op
		h.mustAccept(r)
		go func() {
			_, err := h.s.Execute(context.Background(), ref(r), nil)
			ended <- err
		}()
		// The step's intent, and its witness if it has one, are durable once
		// it runs.
		select {
		case <-w.held:
		case err := <-ended:
			w.t.Fatalf("%s ended before its step %s: %v", name, run.step, err)
		}
	}
	copyStoreTo(w.t, h.dir, dst)
	close(w.resume)
	for range running {
		if err := <-ended; err != nil {
			w.t.Fatal(err)
		}
	}
}
