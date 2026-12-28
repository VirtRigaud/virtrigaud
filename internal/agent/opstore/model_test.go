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
	"encoding/binary"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"sort"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal/journaltest"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// The reference-model test drives the store and a small, independent model of
// the operation state machine with the same randomized schedule (deliveries,
// duplicates, mutated re-deliveries, reordered attempts, executions, scripted
// failures, crashes at every crash point, compaction, re-enrolment and freeze
// confirmation), and compares them after every step. It also checks the
// invariants directly on the executor's ground truth:
//
//   - no once or irreversible step runs more than once per operation;
//   - a retired operation never had a step intent nor an effect;
//   - a terminal operation never changes state again;
//   - at most one operation holds a VM;
//   - the irrev flag survives compaction and re-enrolment.
//
// Every second seed runs under host-scoped fencing instead of re-enrolling:
// deliveries at the activated or an older epoch, activations of later epochs
// (with their inherited lists), adoptions by re-delivery, and approved
// releases, of gone and of existing VirtualMachines, at stale, current and
// not yet activated epochs, repeated ones included. There it also checks
// that:
//
//   - an operation starts no step while its epoch is not the activated one;
//   - a release ends an accepted or executing operation only then, and no
//     step of a released operation runs afterwards.
//
// Each seed also draws the store's maintenance knobs: a small anchor
// rotation size, a small discard chunk and a small compaction batch, so that
// the schedule reaches a crash in the middle of an anchor rotation, of a
// compaction and of a confirmed discard, as well as the commit points. The
// model predicts an anchor rotation from the anchor log's size (read from the
// file system, as the commits it walks add to it) and a compaction batch by
// walking the same bounded scan. It does not track how many records a
// confirmed discard removes, so for a crash in the middle of one it takes the
// store's word on whether the point was reached; every state it compares
// afterwards is still its own.
//
// Runs: VIRTRIGAUD_MODEL_RUNS (default 15000, 3000 with -short, so that a
// normal go test stays short). make test-agent-model runs 100000 seeds and
// make test-agent-model-long 10 million. One seed: VIRTRIGAUD_MODEL_SEED.
// Events per history: VIRTRIGAUD_MODEL_EVENTS (default 14); make
// test-agent-ageing runs a few long histories.

const (
	modelRunsEnv     = "VIRTRIGAUD_MODEL_RUNS"
	modelSeedEnv     = "VIRTRIGAUD_MODEL_SEED"
	modelEventsEnv   = "VIRTRIGAUD_MODEL_EVENTS"
	modelDefaultRuns = 15000
	modelShortRuns   = 3000
	// modelDefaultEvents is the length of one history unless
	// VIRTRIGAUD_MODEL_EVENTS sets another.
	modelDefaultEvents = 14
)

// modelEventCount is the number of events of one history.
func modelEventCount() int {
	if v, err := strconv.Atoi(os.Getenv(modelEventsEnv)); err == nil && v > 0 {
		return v
	}
	return modelDefaultEvents
}

// modelStats counts what the runs exercised, to show the schedule reaches
// every path; it is logged at the end of the test.
var modelStats struct {
	sync.Mutex
	n map[string]int
}

func stat(name string) {
	modelStats.Lock()
	if modelStats.n == nil {
		modelStats.n = map[string]int{}
	}
	modelStats.n[name]++
	modelStats.Unlock()
}

var modelVMs = []string{"vm-a", "vm-b"}

var modelKinds = []providerv1.OperationKind{kCreate, kPowerOn, kPowerOff, kReconfig, kDelete}

var modelPoints = []journal.Point{
	opstore.PointBeforeAccept, journal.PointAfterStoreCommit, journal.PointAfterAnchor, opstore.PointAfterIntent,
	opstore.PointAfterWitness, opstore.PointAfterEffect, opstore.PointAfterLastDone, opstore.PointAfterTerminal,
	opstore.PointMidReenrolment, opstore.PointMidFreeze,
	opstore.PointMidCompaction, opstore.PointMidDiscard, journal.PointMidAnchorRotation,
}

func TestReferenceModel(t *testing.T) {
	runs := modelDefaultRuns
	if testing.Short() {
		runs = modelShortRuns
	}
	if v, err := strconv.Atoi(os.Getenv(modelRunsEnv)); err == nil && v > 0 {
		runs = v
	}
	if v, err := strconv.ParseUint(os.Getenv(modelSeedEnv), 10, 64); err == nil {
		if err := runModel(v); err != nil {
			t.Fatalf("seed %d: %v", v, err)
		}
		return
	}
	// The runs allocate heavily and briefly; a higher GC target halves the
	// wall time without changing what is tested.
	defer debug.SetGCPercent(debug.SetGCPercent(800))
	workers := runtime.GOMAXPROCS(0)
	if workers > runs {
		workers = runs
	}
	start := time.Now()
	for w := 0; w < workers; w++ {
		t.Run(fmt.Sprintf("worker-%d", w), func(t *testing.T) {
			t.Parallel()
			for seed := uint64(w); seed < uint64(runs); seed += uint64(workers) {
				if err := runModel(seed); err != nil {
					t.Fatalf("seed %d (reproduce with %s=%d): %v", seed, modelSeedEnv, seed, err)
				}
			}
		})
	}
	t.Cleanup(func() {
		modelStats.Lock()
		defer modelStats.Unlock()
		t.Logf("%d seeded runs in %v; exercised: %v", runs, time.Since(start), modelStats.n)
	})
}

// modelFailure stops a run.
type modelFailure struct{ msg string }

func (f *modelFailure) Error() string { return f.msg }

// tb adapts the harness's testing.TB use inside a model run: Fatal stops the
// run with an error.
type tb struct {
	testing.TB
}

func (t *tb) Helper() {}
func (t *tb) Fatalf(format string, args ...any) {
	panic(&modelFailure{msg: fmt.Sprintf(format, args...)})
}
func (t *tb) Fatal(args ...any)            { panic(&modelFailure{msg: fmt.Sprint(args...)}) }
func (t *tb) Cleanup(func())               {}
func (t *tb) Errorf(f string, args ...any) { t.Fatalf(f, args...) }

type mStep struct{ once, irr, intent, done, witness bool }

type mOp struct {
	r        opstore.Request
	recorded bool
	state    opstore.OpState
	reason   string
	irrev    bool
	steps    []mStep
	compact  bool
	runs     map[int]int
	present  map[int]bool
	gone     bool // discarded by a confirmed freeze
	// epoch is the epoch counter the operation was last accepted or adopted
	// at (fenced runs).
	epoch uint64
	// releasedRuns are the runs of its steps when it was released, -1 before.
	releasedRuns int
}

type mVM struct {
	binding  []byte
	busy     string
	present  bool
	creating bool
}

type model struct {
	h         *harness
	rnd       *rand.Rand
	active    []byte
	start     uint64
	lastStart uint64
	frozen    [][]byte
	// pending is the enrolment whose freeze a crash left incomplete; the
	// next recovery finishes it.
	pending  []byte
	chunk    int
	ops      map[string]*mOp
	order    []string
	vms      map[string]*mVM
	vmTomb   map[string]bool
	attempts map[string]uint64
	bindings map[string][]byte
	crash    *journaltest.Crasher // the model's own counter, armed like the store's
	crashed  bool
	// rotate is the anchor log size that rotates it, dchunk the records one
	// discard transaction removes, cbatch the compaction batch; anchor is the
	// model's count of the anchor log's size, read from the file system when
	// a crash is armed and grown by the commits the model walks.
	rotate, anchor int64
	dchunk, cbatch int
	ids            uint64
	// fenced runs under host-scoped fencing: hw is the activated epoch's
	// counter, session the attestation session, eal the last authority log
	// position, and used the release requests applied, by uid.
	fenced  bool
	hw, eal uint64
	session []byte
	used    map[string]*mOp
	// waited reports that the last run stopped at the epoch fence.
	waited bool
}

// epochAt is the epoch with the given counter; the holder is always the same.
func (m *model) epochAt(counter uint64) opstore.Epoch {
	return opstore.Epoch{Counter: counter, Holder: m.h.holder}
}

// stopped reports whether the epoch fence has stopped op.
func (m *model) stopped(op *mOp) bool { return m.fenced && op.epoch != m.hw }

func (m *model) fail(format string, args ...any) {
	panic(&modelFailure{msg: fmt.Sprintf(format, args...)})
}

func (m *model) newID() []byte {
	m.ids++
	b := make([]byte, 16)
	binary.BigEndian.PutUint64(b, m.rnd.Uint64())
	binary.BigEndian.PutUint64(b[8:], m.ids)
	return b
}

func runModel(seed uint64) (err error) {
	dir, derr := os.MkdirTemp(fastDir(), "vrtg-model-")
	if derr != nil {
		return derr
	}
	defer func() { _ = os.RemoveAll(dir) }()
	t := &tb{}
	h := &harness{t: t, dir: dir, mem: journaltest.NewMemFS(), exec: newTestExec(), provider: "provider-model"}
	m := &model{h: h, rnd: rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15)), ops: map[string]*mOp{},
		vms: map[string]*mVM{}, vmTomb: map[string]bool{}, attempts: map[string]uint64{}, bindings: map[string][]byte{}}
	h.enrol, h.holder, h.start = m.newID(), m.newID(), 2
	m.chunk = 1 + m.rnd.IntN(3)
	m.rotate = int64(3+m.rnd.IntN(10)) * journal.AnchorRecordSize
	if m.rnd.IntN(4) > 0 {
		m.dchunk = 1 + m.rnd.IntN(6)
	}
	m.cbatch = 1 << 20
	if m.rnd.IntN(3) > 0 {
		m.cbatch = 1 + m.rnd.IntN(3)
	}
	h.opts = func(o *opstore.Options) {
		o.FreezeChunk, o.FreezeScanCap = m.chunk, 1<<30 // the scan cap has its own tests
		o.DiscardChunk, o.Journal.AnchorRotateBytes = m.dchunk, m.rotate
	}
	defer func() {
		if h.s != nil {
			_ = h.s.Close()
		}
		if r := recover(); r != nil {
			if f, ok := r.(*modelFailure); ok {
				err = f
				return
			}
			panic(r)
		}
	}()
	m.fenced, m.used = seed%2 == 1, map[string]*mOp{}
	if m.fenced {
		identity := h.opts
		h.opts = func(o *opstore.Options) { identity(o); o.Fencing = true }
		h.boot()
		if err := h.s.Enrol(context.Background(), opstore.Enrolment{HostID: "host-1", ID: h.enrol, ProviderUID: h.provider,
			InstallID: testInstall, StartEpoch: h.start, FenceFloor: testFloor}); err != nil {
			t.Fatalf("enrol: %v", err)
		}
		m.hw = testFloor
		m.attest()
		m.activate()
	} else {
		h.fresh()
	}
	m.active, m.start, m.lastStart = h.enrol, h.start, h.start
	for i, n := 0, modelEventCount(); i < n; i++ {
		m.step()
		m.check()
	}
	h.verifyChain()
	return nil
}

func fastDir() string {
	if st, err := os.Stat("/dev/shm"); err == nil && st.IsDir() {
		return "/dev/shm"
	}
	return os.TempDir()
}

// arm arms a crash, for the store and the model alike, with probability p.
func (m *model) arm(p float64) {
	m.h.crash, m.crash, m.crashed = nil, nil, false
	m.anchor = m.anchorSize()
	if m.rnd.Float64() >= p {
		return
	}
	pt := modelPoints[m.rnd.IntN(len(modelPoints))]
	n := 1 + m.rnd.IntN(3)
	m.h.crash = &journaltest.Crasher{Point: pt, N: n}
	m.crash = &journaltest.Crasher{Point: pt, N: n}
}

// anchorSize is the size of the anchor log on the file system.
func (m *model) anchorSize() int64 {
	b, err := m.h.mem.ReadFile(filepath.Join(m.h.dir, journal.AnchorFile))
	if err != nil {
		m.fail("read the anchor log: %v", err)
	}
	return int64(len(b))
}

// armOnly arms the crash point pt, for the store and the model alike, with
// probability p.
func (m *model) armOnly(p float64, pt journal.Point) {
	m.h.crash, m.crash, m.crashed = nil, nil, false
	m.anchor = m.anchorSize()
	if m.rnd.Float64() >= p {
		return
	}
	n := 1 + m.rnd.IntN(3)
	m.h.crash = &journaltest.Crasher{Point: pt, N: n}
	m.crash = &journaltest.Crasher{Point: pt, N: n}
}

// point is a crash point in the model's own walk of an action.
func (m *model) point(p journal.Point) bool {
	if m.crashed {
		return true
	}
	if m.crash.At(p) {
		m.crashed = true
	}
	return m.crashed
}

// commit applies a durable change and walks the commit's journal points: the
// store commit, the anchor append, the anchor rotation when the append takes
// the log to its rotation size, and the end of the commit.
func (m *model) commit(apply func()) bool {
	if m.crashed {
		return true
	}
	apply()
	if m.point(journal.PointAfterStoreCommit) {
		return true
	}
	m.anchor += journal.AnchorRecordSize
	if m.anchor >= m.rotate {
		if m.point(journal.PointMidAnchorRotation) {
			return true
		}
		m.anchor = journal.AnchorRecordSize
		stat("rotation")
	}
	return m.point(journal.PointAfterAnchor)
}

// settle restarts both after a crash, or disarms.
func (m *model) settle() {
	storeCrashed, modelCrashed := m.h.crash.Fired(), m.crashed
	if storeCrashed != modelCrashed {
		m.fail("crash at %v #%d: store crashed %v, model %v", m.h.crash.Point, m.h.crash.N, storeCrashed, modelCrashed)
	}
	m.h.exec.fail = map[string]error{}
	if storeCrashed {
		stat("crash:" + string(m.h.crash.Point))
	}
	m.h.crash, m.crash = nil, nil
	if !storeCrashed {
		return
	}
	m.crashed = false
	if m.fenced {
		m.restartFenced()
		return
	}
	m.h.restart()
	m.recoverAll()
}

// restartFenced restarts the store: recovery, the runs of what it returns
// (a stopped operation waits), and the attestation at the activated epoch.
func (m *model) restartFenced() {
	ctx := context.Background()
	_ = m.h.s.Close()
	m.h.mem.Crash()
	m.h.crash = nil
	s := m.h.open()
	if err := s.EstablishContinuity(ctx); err != nil {
		m.fail("continuity: %v", err)
	}
	refs, err := s.Recover(ctx)
	if err != nil {
		m.fail("recover: %v", err)
	}
	for _, r := range refs {
		if _, err := s.Execute(ctx, r, nil); err != nil && !errors.Is(err, opstore.ErrAwaitingEpoch) {
			m.fail("resume %s: %v", r, err)
		}
	}
	m.recoverAll()
	m.attest()
}

// attest attests the store at its activated epoch, in a new session.
func (m *model) attest() {
	ctx := context.Background()
	st, ok, err := m.h.s.Fencing(ctx)
	if err != nil || !ok || st.HW.Counter != m.hw {
		m.fail("fencing state %+v (%v, %v), model epoch %d", st, ok, err, m.hw)
	}
	c := m.newID()
	m.session, m.eal = c, m.eal+1
	_, reattest := m.h.s.Attestation()
	res, err := m.h.s.Attest(ctx, opstore.AttestRequest{Session: c, Ledger: m.h.s.Position(), Reattest: reattest,
		Fencing: &opstore.AttestFencing{Grant: grant(m.h, st.HW.Counter, st.HW.Holder, 1, m.eal), IssuedFloor: st.HW.Counter, HWAcked: st.HW}})
	if err != nil || res.Quarantined != "" {
		m.fail("attest: %+v %v", res, err)
	}
}

// activate raises the activated epoch and compares the inherited list: the
// open operations the new epoch has not adopted, and those held unknown.
func (m *model) activate() {
	next := m.hw + 1 + m.rnd.Uint64N(2)
	m.eal++
	m.arm(0.2)
	res, err := m.h.s.Activate(context.Background(), opstore.ActivateRequest{Session: m.session,
		Grant: grant(m.h, next, m.h.holder, 1, m.eal)})
	m.commit(func() { m.hw = next })
	if m.crashed != (err != nil) {
		m.fail("activate: model crashed %v, store err %v", m.crashed, err)
	}
	if err == nil {
		want := 0
		for _, op := range m.ops {
			if op.recorded && !terminal(op.state) && m.stopped(op) {
				want++
			}
		}
		if len(res.Inherited) != want || res.Truncated {
			m.fail("inherited %d operations, model %d", len(res.Inherited), want)
		}
		stat("activated")
	}
	m.settle()
}

// release applies an approved release of a random operation and compares
// the answer.
func (m *model) release() {
	var known []*mOp
	for _, k := range m.order {
		if m.ops[k].recorded {
			known = append(known, m.ops[k])
		}
	}
	if len(known) == 0 {
		m.deliver()
		return
	}
	op := known[m.rnd.IntN(len(known))]
	if open := m.openOps(); len(open) > 0 && m.rnd.IntN(100) < 70 {
		op = open[m.rnd.IntN(len(open))]
	}
	uid := fmt.Sprintf("req-%d", m.rnd.IntN(12))
	counter := m.hw + m.rnd.Uint64N(8)/6 - m.rnd.Uint64N(8)/6 // mostly the activated epoch, or one off
	id := m.h.s.Position().StoreID
	r := opstore.OperationAdminRequest{Admin: opstore.AdminRequest{EnrolmentID: m.h.enrol, Epoch: m.epochAt(counter), Generation: 1,
		Action: opstore.AdminActionOperationRelease, RequestUID: uid, StoreID: id[:]}, OpID: op.r.OpID, BindingID: op.r.BindingID,
		VMUID: op.r.VMUID, Kind: op.r.Kind, Attempt: op.r.Attempt, VMGone: m.rnd.IntN(100) < 85}

	out, reason, refusal := opstore.OperationAdminNotApplicable, "", ""
	open := op.state == opstore.StateAccepted || op.state == opstore.StateExecuting
	switch {
	case m.used[uid] != nil && op.state == opstore.StateFailedDirty && op.reason == opstore.ReasonOperationRelease:
		out, reason = opstore.OperationAdminAlreadyApplied, opstore.ReasonOperationRelease
	case m.used[uid] != nil:
		refusal = opstore.ReasonRequestConsumed
	case counter < m.hw:
		refusal = opstore.ReasonStaleEpoch
	case op.state == opstore.StateOutcomeUnknown:
		out, reason = opstore.OperationAdminApplied, opstore.ReasonOperationRelease
	case !open || !r.VMGone:
	case counter > m.hw:
		refusal = opstore.ReasonEpochNotActivated
	case !m.stopped(op):
		reason = opstore.ReasonOperationRunnable
	default:
		out, reason = opstore.OperationAdminApplied, opstore.ReasonOperationRelease
	}
	state := op.state
	m.arm(0.3)
	res, err := m.h.s.OperationAdmin(context.Background(), r)
	if refusal == "" && out == opstore.OperationAdminApplied {
		m.commit(func() {
			m.finish(op, opstore.StateFailedDirty, opstore.ReasonOperationRelease)
			m.used[uid], op.releasedRuns = op, op.total()
		})
		state = opstore.StateFailedDirty
	}
	switch {
	case m.crashed:
		if err == nil {
			m.fail("release: the model crashed, the store answered %+v", res)
		}
	case refusal != "":
		if got := opstore.FencingReason(err); got != refusal {
			m.fail("release: store %+v %v, model refusal %s", res, err, refusal)
		}
		stat("release:" + refusal)
	case err != nil || res.Outcome != out || res.State != state || res.Reason != reason:
		m.fail("release at %d (activated %d) of %v at %d: store %+v %v, model %v %v{%s}", counter, m.hw, op.r.Kind, op.epoch, res, err, out,
			state, reason)
	default:
		stat(fmt.Sprintf("release:%d/%s", out, reason))
	}
	m.settle()
}

// total is the number of runs of op's steps.
func (op *mOp) total() int {
	n := 0
	for _, c := range op.runs {
		n += c
	}
	return n
}

func (m *model) step() {
	switch x := m.rnd.IntN(100); {
	case m.fenced && x < 15:
		m.activate()
	case m.fenced && x < 35:
		m.release()
	case x < 45:
		m.deliver()
	case x < 85:
		if !m.execute() {
			m.deliver()
		}
	case x < 92:
		m.compact()
	case m.fenced:
		m.activate()
	case x < 97:
		// Leave several operations open, so that the freeze takes chunks.
		for i, n := 0, m.rnd.IntN(6); i < n; i++ {
			m.deliver()
		}
		m.reenrol()
	default:
		m.confirm()
	}
}

func key(enrol, op []byte) string { return string(enrol) + string(op) }

func (m *model) tombKey(vm string, binding []byte) string {
	return vm + "|" + string(binding)
}

func (m *model) attemptKey(enrol []byte, vm string, k providerv1.OperationKind) string {
	return fmt.Sprintf("%x|%s|%d", enrol, vm, k)
}

// request generates a delivery: a new operation or a re-delivery.
func (m *model) request() opstore.Request {
	if len(m.order) > 0 && m.rnd.IntN(100) < 40 {
		op := m.ops[m.order[m.rnd.IntN(len(m.order))]]
		r := op.r
		if m.rnd.IntN(100) < 15 {
			r.IntentDigest = append([]byte{^r.IntentDigest[0]}, r.IntentDigest[1:]...)
		}
		return r
	}
	vm := modelVMs[m.rnd.IntN(len(modelVMs))]
	rec := m.vms[vm]
	kind := kCreate
	if rec != nil && m.rnd.IntN(100) >= 10 || rec == nil && m.rnd.IntN(100) >= 70 {
		kind = modelKinds[1+m.rnd.IntN(len(modelKinds)-1)]
	}
	binding := m.bindings[vm]
	switch {
	case binding == nil || m.rnd.IntN(100) < 20:
		binding = m.newID()
	case rec != nil && m.rnd.IntN(100) < 80:
		binding = rec.binding
	}
	m.bindings[vm] = binding
	enrol := m.h.enrol
	maxA := m.attempts[m.attemptKey(enrol, vm, kind)]
	attempt := maxA + 1
	switch x := m.rnd.IntN(100); {
	case x < 15 && maxA > 0:
		attempt = 1 + m.rnd.Uint64N(maxA)
	case x < 25:
		attempt = maxA + 2
	}
	mint := m.h.start
	if m.rnd.IntN(100) < 8 {
		mint = m.h.start - 1
	}
	d := sha256.Sum256(m.newID())
	r := opstore.Request{ProviderUID: m.h.provider, EnrolmentID: enrol, OpID: m.newID(), VMUID: vm, BindingID: binding,
		Kind: kind, Attempt: attempt, IntentDigest: d[:], MintEpoch: opstore.Epoch{Counter: mint, Holder: m.h.holder}}
	return r
}

func sameRequest(a, b opstore.Request) bool {
	return a.ProviderUID == b.ProviderUID && bytes.Equal(a.EnrolmentID, b.EnrolmentID) && bytes.Equal(a.OpID, b.OpID) &&
		a.VMUID == b.VMUID && bytes.Equal(a.BindingID, b.BindingID) && a.Kind == b.Kind && a.Attempt == b.Attempt &&
		bytes.Equal(a.IntentDigest, b.IntentDigest) && a.MintEpoch.Counter == b.MintEpoch.Counter &&
		bytes.Equal(a.MintEpoch.Holder, b.MintEpoch.Holder)
}

// expect is the model's admission table.
func (m *model) expect(r opstore.Request) (opstore.Outcome, opstore.Refusal, *mOp) {
	if m.fenced && r.FencingEpoch.Counter < m.hw {
		return opstore.OutcomeRefused, opstore.RefusalStaleEpoch, nil
	}
	// A known op_id is answered from its record, whatever its enrolment.
	if op := m.ops[key(r.EnrolmentID, r.OpID)]; op != nil && op.recorded && !op.gone {
		if !sameRequest(op.r, r) {
			return opstore.OutcomeRefused, opstore.RefusalOpIDConflict, nil
		}
		return opstore.OutcomeKnown, opstore.RefusalNone, op
	}
	if m.active == nil || !bytes.Equal(m.active, r.EnrolmentID) {
		for _, f := range m.frozen {
			if bytes.Equal(f, r.EnrolmentID) {
				return opstore.OutcomeRefused, opstore.RefusalGrantMismatch, nil
			}
		}
		return opstore.OutcomeRefused, opstore.RefusalUnknownToAgent, nil
	}
	if r.MintEpoch.Counter < m.start {
		return opstore.OutcomeRefused, opstore.RefusalGrantMismatch, nil
	}
	vm := m.vms[r.VMUID]
	if vm != nil && vm.busy != "" && (r.Kind != kDelete || m.ops[vm.busy].reason != opstore.ReasonOperationRelease) {
		return opstore.OutcomeRefused, opstore.RefusalVMBusy, nil
	}
	if r.Kind == kCreate {
		if vm != nil && (!bytes.Equal(vm.binding, r.BindingID) || vm.present) || m.vmTomb[m.tombKey(r.VMUID, r.BindingID)] {
			return opstore.OutcomeRefused, opstore.RefusalVMBindingStale, nil
		}
	} else {
		if vm == nil {
			return opstore.OutcomeRefused, opstore.RefusalVMNotOwned, nil
		}
		if !bytes.Equal(vm.binding, r.BindingID) {
			return opstore.OutcomeRefused, opstore.RefusalVMBindingStale, nil
		}
	}
	if r.Attempt <= m.attempts[m.attemptKey(r.EnrolmentID, r.VMUID, r.Kind)] {
		return opstore.OutcomeRefused, opstore.RefusalOpIDConflict, nil
	}
	return opstore.OutcomeAccepted, opstore.RefusalNone, nil
}

func (m *model) track(r opstore.Request) *mOp {
	k := key(r.EnrolmentID, r.OpID)
	op := m.ops[k]
	if op == nil {
		op = &mOp{r: r, runs: map[int]int{}, present: map[int]bool{}, releasedRuns: -1}
		m.ops[k] = op
		m.order = append(m.order, k)
	}
	return op
}

func (m *model) deliver() {
	r := m.request()
	if m.fenced {
		e := m.epochAt(m.hw)
		if m.rnd.IntN(100) < 10 {
			e.Counter--
		}
		r.FencingEpoch, r.Session, r.FencingGeneration = &e, m.session, 1
	}
	outcome, refusal, known := m.expect(r)
	m.arm(0.3)
	d, err := m.h.s.Admit(context.Background(), r)
	// The model's walk of the admission.
	if outcome == opstore.OutcomeAccepted && !m.point(opstore.PointBeforeAccept) {
		m.commit(func() { m.accept(r) })
	} else if outcome == opstore.OutcomeAccepted {
		_ = m.track(r) // crashed before recording: tracked as unrecorded
	} else if outcome == opstore.OutcomeKnown && !terminal(known.state) && known.state != opstore.StateOutcomeUnknown && m.stopped(known) {
		m.commit(func() { known.epoch = m.hw })
		stat("adopted")
	}
	if m.crashed {
		if err == nil {
			m.fail("admission: model crashed, store answered %+v", d)
		}
		m.settle()
		return
	}
	if err != nil {
		m.fail("admit: %v", err)
	}
	m.settle()
	if d.Outcome != outcome || d.Refusal != refusal {
		m.fail("admit %v attempt %d: store %v/%v, model %v/%v", r.Kind, r.Attempt, d.Outcome, d.Refusal, outcome, refusal)
	}
	if outcome == opstore.OutcomeKnown && (d.Op.State != known.state || d.Op.Reason != known.reason) {
		m.fail("known op: store %v{%s}, model %v{%s}", d.Op.State, d.Op.Reason, known.state, known.reason)
	}
	switch outcome {
	case opstore.OutcomeRefused:
		m.track(r)
		stat("refused:" + refusal.String())
	case opstore.OutcomeKnown:
		stat("known:" + known.state.String())
	default:
		stat("accepted")
	}
}

// accept is the accept transaction.
func (m *model) accept(r opstore.Request) {
	op := m.track(r)
	op.r, op.recorded, op.state, op.reason, op.epoch = r, true, opstore.StateAccepted, "", m.hw
	op.steps = nil
	for _, st := range testPlans[r.Kind] {
		op.steps = append(op.steps, mStep{once: st.Once, irr: st.Irreversible})
	}
	vm := m.vms[r.VMUID]
	if vm == nil {
		vm = &mVM{}
		m.vms[r.VMUID] = vm
	}
	vm.binding, vm.busy = r.BindingID, key(r.EnrolmentID, r.OpID)
	if r.Kind == kCreate && !vm.present {
		vm.creating = true
	}
	m.attempts[m.attemptKey(r.EnrolmentID, r.VMUID, r.Kind)] = r.Attempt
}

func terminal(s opstore.OpState) bool { return opstore.Terminal(s) }

// holds: every non-terminal state, and a dirty failure unless its step was
// definitely not performed.
func holds(s opstore.OpState, reason string) bool {
	if s == opstore.StateFailedDirty {
		return reason != opstore.ReasonNotPerformed
	}
	return !terminal(s)
}

// finish is the terminal transaction's writes.
func (m *model) finish(op *mOp, state opstore.OpState, reason string) {
	op.state, op.reason = state, reason
	k := key(op.r.EnrolmentID, op.r.OpID)
	vm := m.vms[op.r.VMUID]
	if vm == nil || vm.busy != k {
		return
	}
	if !holds(state, reason) {
		vm.busy = ""
	}
	switch {
	case op.r.Kind == kDelete && state == opstore.StateCompleted:
		delete(m.vms, op.r.VMUID)
		m.vmTomb[m.tombKey(op.r.VMUID, op.r.BindingID)] = true
	case op.r.Kind == kCreate && state == opstore.StateCompleted:
		vm.present, vm.creating = true, false
	case op.r.Kind == kCreate && vm.creating && (state == opstore.StateFailedClean || state == opstore.StateRetired):
		delete(m.vms, op.r.VMUID)
	}
}

func (m *model) openOps() []*mOp {
	var out []*mOp
	for _, k := range m.order {
		op := m.ops[k]
		if op.recorded && !op.gone && (op.state == opstore.StateAccepted || op.state == opstore.StateExecuting) {
			out = append(out, op)
		}
	}
	return out
}

func (m *model) execute() bool {
	open := m.openOps()
	if len(open) == 0 {
		return false
	}
	op := open[m.rnd.IntN(len(open))]
	failAt := -1
	if m.rnd.IntN(100) < 10 {
		failAt = m.rnd.IntN(len(op.steps))
		m.h.exec.fail[testPlans[op.r.Kind][failAt].Name] = errDefinite
	}
	m.arm(0.35)
	_, err := m.h.s.Execute(context.Background(), ref(op.r), nil)
	m.run(op, failAt)
	if m.waited != errors.Is(err, opstore.ErrAwaitingEpoch) {
		m.fail("execute: the model waits for the epoch %v, store err %v", m.waited, err)
	}
	if m.waited {
		stat("stopped")
		err = nil
	}
	if m.crashed != (err != nil && errors.Is(err, journal.ErrCrashed)) {
		m.fail("execute: model crashed %v, store err %v", m.crashed, err)
	}
	if err != nil && !m.crashed {
		m.fail("execute: %v", err)
	}
	m.settle()
	return true
}

// run is the model's walk of Execute.
func (m *model) run(op *mOp, failAt int) {
	m.waited = false
	if op.state != opstore.StateAccepted && op.state != opstore.StateExecuting {
		return
	}
	for i := range op.steps {
		st := &op.steps[i]
		if st.done {
			continue
		}
		if st.intent && st.irr && !st.once {
			if op.present[i] {
				m.commit(func() { st.done = true })
			} else {
				m.commit(func() { m.finish(op, failState(op), opstore.ReasonGoalNotObserved) })
				return
			}
			continue
		}
		if m.stopped(op) {
			// Neither a new step nor a resumed one starts.
			m.waited = true
			return
		}
		if !st.intent {
			if m.commit(func() {
				st.intent = true
				if st.once || st.irr {
					op.irrev = true
				}
				op.state = opstore.StateExecuting
			}) {
				return
			}
			if m.point(opstore.PointAfterIntent) {
				return
			}
		}
		if st.once {
			if st.witness {
				if op.present[i] {
					m.commit(func() { st.done = true })
					continue
				}
				m.commit(func() { op.state, op.reason = opstore.StateOutcomeUnknown, opstore.ReasonWitnessNoEffect })
				return
			}
			st.witness = true
			if m.point(opstore.PointAfterWitness) {
				return
			}
		}
		ok := i != failAt
		if ok {
			op.runs[i]++
			op.present[i] = true
		}
		if m.point(opstore.PointAfterEffect) {
			return
		}
		if !ok {
			m.commit(func() { m.finish(op, failState(op), opstore.ReasonNotPerformed) })
			return
		}
		if m.commit(func() { st.done = true }) {
			return
		}
	}
	if m.point(opstore.PointAfterLastDone) {
		return
	}
	if m.commit(func() { m.finish(op, opstore.StateCompleted, "") }) {
		return
	}
	m.point(opstore.PointAfterTerminal)
}

func failState(op *mOp) opstore.OpState {
	if op.irrev {
		return opstore.StateFailedDirty
	}
	return opstore.StateFailedClean
}

// recoverAll is the model's recovery, then the runners for the active
// enrolment (the harness's boot runs them).
func (m *model) recoverAll() {
	if m.pending != nil {
		// Recovery finishes an interrupted freeze before it classifies anything.
		for m.pending != nil {
			m.freezeChunk(m.pending, 1<<30)
		}
	}
	var runnable []*mOp
	for _, op := range m.openOps() {
		still := true
	steps:
		for i := range op.steps {
			st := &op.steps[i]
			switch {
			case st.done, !st.intent:
				continue
			case st.once && !st.witness:
				continue // run once
			case st.once && op.present[i]:
				st.done = true
			case st.once:
				op.state, op.reason, still = opstore.StateOutcomeUnknown, opstore.ReasonWitnessNoEffect, false
				break steps
			case st.irr && op.present[i]:
				st.done = true
			case st.irr:
				op.state, op.reason, still = opstore.StateOutcomeUnknown, opstore.ReasonGoalNotObserved, false
				break steps
			}
		}
		if still && bytes.Equal(op.r.EnrolmentID, m.active) {
			runnable = append(runnable, op)
		}
	}
	for _, op := range runnable {
		m.run(op, -1)
	}
}

func (m *model) compact() {
	if m.h.s.Discarding() {
		// Compaction first finishes the confirmed discard, one transaction
		// per chunk; the model does not count those, so only a crash in the
		// middle of the discard is armed, and the store says whether it was
		// reached. Nothing else of the compaction ran if it was.
		m.armOnly(0.3, opstore.PointMidDiscard)
		_, err := m.h.s.Compact(context.Background(), m.cbatch)
		if m.h.crash != nil {
			m.crashed = m.h.crash.Fired()
		}
		if !m.crashed {
			if err != nil {
				m.fail("compact: %v", err)
			}
			m.compactModel()
		}
		m.settle()
		return
	}
	m.arm(0.3)
	_, err := m.h.s.Compact(context.Background(), m.cbatch)
	m.compactModel()
	if err != nil && !m.crashed {
		m.fail("compact: %v", err)
	}
	m.settle()
}

// compactModel is the model's walk of the batches of a compaction.
func (m *model) compactModel() {
	after := ""
	for {
		keys, more, last := m.compactScan(after)
		if len(keys) > 0 && m.commit(func() {
			for _, op := range keys {
				op.compact = true
			}
		}) {
			return
		}
		if !more {
			return
		}
		after = last
		if m.point(opstore.PointMidCompaction) {
			return
		}
	}
}

// compactScan is one batch's scan: the records after the key after, in key
// order, until the batch holds m.cbatch droppable ones or the scan has read
// its share of records and one record more is left (more).
func (m *model) compactScan(after string) (keys []*mOp, more bool, last string) {
	var recs []*mOp
	for _, k := range m.order {
		op := m.ops[k]
		if op.recorded && !op.gone && !op.compact && k > after {
			recs = append(recs, op)
		}
	}
	sort.Slice(recs, func(i, j int) bool {
		return key(recs[i].r.EnrolmentID, recs[i].r.OpID) < key(recs[j].r.EnrolmentID, recs[j].r.OpID)
	})
	visited := 0
	for _, op := range recs {
		if len(keys) == m.cbatch || visited == m.cbatch*opstore.CompactScanFactor {
			return keys, true, last
		}
		visited++
		last = key(op.r.EnrolmentID, op.r.OpID)
		if terminal(op.state) && !holds(op.state, op.reason) {
			keys = append(keys, op)
		}
	}
	return keys, false, last
}

func (m *model) reenrol() {
	next := opstore.Enrolment{HostID: "host-1", ID: m.newID(), ProviderUID: m.h.provider, StartEpoch: m.lastStart + 1}
	m.arm(0.5)
	if m.h.crash != nil && m.rnd.IntN(2) == 0 {
		// Aim at the freeze: a crash between its chunks.
		n := 1 + m.rnd.IntN(3)
		m.h.crash = &journaltest.Crasher{Point: opstore.PointMidFreeze, N: n}
		m.crash = &journaltest.Crasher{Point: opstore.PointMidFreeze, N: n}
	}
	err := m.h.s.Reenrol(context.Background(), next)
	prev := m.active
	crashed := false
	if prev != nil {
		// The freeze commits in chunks, with a crash point between them.
		chunks := (len(m.openOpsOf(prev)) + m.chunk - 1) / m.chunk
		if chunks == 0 {
			chunks = 1
		}
		for i := 0; i < chunks && !crashed; i++ {
			crashed = m.commit(func() { m.freezeChunk(prev, m.chunk) })
			if !crashed && i < chunks-1 {
				crashed = m.point(opstore.PointMidFreeze)
			}
		}
		crashed = crashed || m.point(opstore.PointMidReenrolment)
	}
	if !crashed {
		m.commit(func() {
			m.active, m.start, m.lastStart = next.ID, next.StartEpoch, next.StartEpoch
			m.h.enrol, m.h.start = next.ID, next.StartEpoch
		})
	}
	if err != nil && !m.crashed {
		m.fail("re-enrol: %v", err)
	}
	m.settle()
}

// openOpsOf is the open operations of one enrolment, in the store's key
// order (op id).
func (m *model) openOpsOf(enrol []byte) []*mOp {
	var out []*mOp
	for _, op := range m.openOps() {
		if bytes.Equal(op.r.EnrolmentID, enrol) {
			out = append(out, op)
		}
	}
	sort.Slice(out, func(i, j int) bool { return bytes.Compare(out[i].r.OpID, out[j].r.OpID) < 0 })
	return out
}

// freezeChunk is one freeze transaction: the first one freezes the
// enrolment, each freezes at most limit open operations, and the one that
// leaves none open completes the freeze.
func (m *model) freezeChunk(prev []byte, limit int) {
	if m.pending == nil {
		m.frozen = append(m.frozen, prev)
		m.active = nil
		m.pending = prev
	}
	open := m.openOpsOf(prev)
	if len(open) > limit {
		open = open[:limit]
	} else {
		m.pending = nil
	}
	for _, op := range open {
		intent := false
		for _, st := range op.steps {
			intent = intent || st.intent
		}
		if intent {
			op.state, op.reason = opstore.StateOutcomeUnknown, opstore.ReasonProviderChanged
			continue
		}
		m.finish(op, opstore.StateRetired, opstore.ReasonProviderChanged)
	}
}

func (m *model) confirm() {
	if len(m.frozen) == 0 || m.active == nil {
		return
	}
	prev := m.frozen[0]
	if m.h.s.Discarding() {
		// A confirmation is refused while too many discards are pending:
		// finish them first, without a crash.
		m.armOnly(0, opstore.PointMidDiscard)
		if _, err := m.h.s.Compact(context.Background(), m.cbatch); err != nil {
			m.fail("compact before a confirmation: %v", err)
		}
		m.compactModel()
		m.settle()
	}
	m.arm(0.3)
	err := m.h.s.ConfirmFreeze(context.Background(), prev)
	m.commit(func() {
		m.frozen = m.frozen[1:]
		for _, op := range m.ops {
			if bytes.Equal(op.r.EnrolmentID, prev) {
				op.gone = true
			}
		}
		for vmUID, vm := range m.vms {
			if vm.busy != "" && m.ops[vm.busy] != nil && bytes.Equal(m.ops[vm.busy].r.EnrolmentID, prev) {
				m.vms[vmUID].busy = ""
			}
		}
		for k := range m.attempts {
			if len(k) > 32 && k[:32] == fmt.Sprintf("%x", prev) {
				delete(m.attempts, k)
			}
		}
	})
	if !m.crashed && m.h.crash != nil && m.h.crash.Point == opstore.PointMidDiscard {
		// The first discard transaction removes at most a chunk of records,
		// and whether more are left is not tracked: the store says whether the
		// point was reached.
		m.crashed = m.h.crash.Fired()
	}
	if err != nil && !m.crashed {
		m.fail("confirm freeze: %v", err)
	}
	m.settle()
}

// check compares every operation and the invariants.
func (m *model) check() {
	holders := map[string]int{}
	for _, k := range m.order {
		op := m.ops[k]
		v, found, err := m.h.s.Lookup(context.Background(), ref(op.r))
		if err != nil {
			m.fail("lookup: %v", err)
		}
		want := op.recorded && !op.gone
		if found != want {
			m.fail("op %x %v: found %v, model %v", op.r.OpID, op.r.Kind, found, want)
		}
		if found {
			if v.State != op.state || v.Reason != op.reason || v.Irrev != op.irrev || v.Tombstoned != op.compact {
				m.fail("op %x %v: store %v{%s} irrev=%v tomb=%v, model %v{%s} irrev=%v tomb=%v", op.r.OpID, op.r.Kind,
					v.State, v.Reason, v.Irrev, v.Tombstoned, op.state, op.reason, op.irrev, op.compact)
			}
			// A released operation gives way to a Delete of its VM.
			vm := m.vms[op.r.VMUID]
			if holds(v.State, v.Reason) && (v.Reason != opstore.ReasonOperationRelease || vm != nil && vm.busy == k) {
				holders[op.r.VMUID]++
			}
		}
		for i, st := range testPlans[op.r.Kind] {
			got := m.h.exec.effects(op.r.OpID, st.Name)
			if got != op.runs[i] {
				m.fail("op %x step %s: %d runs, model %d", op.r.OpID, st.Name, got, op.runs[i])
			}
			if (st.Once || st.Irreversible) && got > 1 {
				m.fail("op %x step %s ran %d times", op.r.OpID, st.Name, got)
			}
			if op.state == opstore.StateRetired && got > 0 {
				m.fail("retired op %x had an effect", op.r.OpID)
			}
		}
		if op.releasedRuns >= 0 && op.total() != op.releasedRuns {
			m.fail("released op %x ran afterwards: %d runs, %d at the release", op.r.OpID, op.total(), op.releasedRuns)
		}
		if op.state == opstore.StateRetired {
			for _, st := range op.steps {
				if st.intent {
					m.fail("retired op %x had a step intent", op.r.OpID)
				}
			}
		}
	}
	if len(m.order) > 0 {
		last := m.ops[m.order[len(m.order)-1]]
		if last.recorded {
			stat("state:" + last.state.String() + "/" + last.reason)
		}
	}
	for vm, n := range holders {
		if n > 1 {
			m.fail("%d operations hold %s", n, vm)
		}
	}
}
