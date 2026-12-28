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
	"encoding/binary"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal/journaltest"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// The ageing test ages one operation store through simulated days: lifecycles
// of the soak mix, operations left accepted, failed dirty and in doubt,
// compaction and audit trim with a crash armed at a point inside them,
// restarts, clock floor commits and re-keys that are confirmed at once, late
// and twice; with the ledger gate and its marks (and a stretch of days
// without one), RetireIfUnknown, a full store, and host-scoped fencing. Small
// store options (checkpoint interval, anchor rotation size, audit window,
// discard and freeze chunks) make a day's worth of history cheap.
//
// The oracle is kept outside the store and the executor: it records every
// operation it issued with the outcome its scenario allows, the placements it
// deleted, the highest attempt per VM and kind, the highest clock floor and
// the epoch it activated, and it re-asks the store at every re-key and at the
// end (every op_id of a held enrolment is answered with the same result, every
// discarded one UNKNOWN_TO_AGENT and never definitely not performed, a
// changed identity is a conflict, old attempts and deleted placements are
// refused, once and irreversible steps ran at most once in the executor's own
// records, the witness files of once steps are still there, scrub and chain
// verify, and the buckets that must stay constant do). The test counts every
// kind of event it meant to produce and fails when one did not happen.
//
// Seeds are fixed. A failure names the seed and the simulated day; one seed
// runs with VIRTRIGAUD_AGEING_SEED. VIRTRIGAUD_AGEING_DAYS sets the length
// (24 days by default, 10 with -short); make test-agent-ageing runs 360.

const (
	ageingDaysEnv           = "VIRTRIGAUD_AGEING_DAYS"
	ageingSeedEnv           = "VIRTRIGAUD_AGEING_SEED"
	ageingLifecyclesEnv     = "VIRTRIGAUD_AGEING_LIFECYCLES"
	ageingDefaultDays       = 24
	ageingShortDays         = 10
	ageingLongDays          = 100 // from this many days the re-key gap and the no-mark window are the long ones
	ageingDefaultLifecycles = 25

	ageingHost           = "host-1"
	ageingCheckpointEach = 64
	ageingRotateRecords  = 40
	ageingAuditWindow    = 400
	ageingDiscardChunk   = 48
	ageingFreezeChunk    = 3
	ageingCompactBatch   = 16
	ageingPendingCap     = 48
	ageingParkedPerRekey = 5
	ageingFloorStride    = 7
	// ageingMaxDrain bounds the compactions a confirmed discard may need.
	ageingMaxDrain = 400
)

// ageingRuns are the fixed seeds, each with the mode it runs in: identity
// with the ledger gate, host-scoped fencing with the gate, and identity
// without the gate.
var ageingRuns = []ageingConfig{
	{seed: 101, gate: true},
	{seed: 202, fenced: true, gate: true},
	{seed: 303},
}

// ageingConfig is one run.
type ageingConfig struct {
	seed         uint64
	fenced, gate bool
}

func (c ageingConfig) String() string {
	mode := "identity"
	if c.fenced {
		mode = "fencing"
	}
	if c.gate {
		mode += "+gate"
	}
	return fmt.Sprintf("seed-%d-%s", c.seed, mode)
}

func ageingEnvInt(name string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(name)); err == nil && v > 0 {
		return v
	}
	return def
}

// TestAgeing ages a store through simulated days on each fixed seed.
func TestAgeing(t *testing.T) {
	days := ageingDefaultDays
	if testing.Short() {
		days = ageingShortDays
	}
	days = ageingEnvInt(ageingDaysEnv, days)
	lifecycles := ageingEnvInt(ageingLifecyclesEnv, ageingDefaultLifecycles)
	runs := ageingRuns
	if v, err := strconv.ParseUint(os.Getenv(ageingSeedEnv), 10, 64); err == nil {
		runs = nil
		for _, c := range ageingRuns {
			if c.seed == v {
				runs = append(runs, c)
			}
		}
		if len(runs) == 0 {
			t.Fatalf("%s=%d names no seed of the test", ageingSeedEnv, v)
		}
	}
	for _, c := range runs {
		t.Run(c.String(), func(t *testing.T) {
			t.Parallel()
			start := time.Now()
			a := newAgeing(t, c, days, lifecycles)
			a.age()
			t.Logf("%s: %d days in %v; events: %v", c, days, time.Since(start).Round(time.Millisecond), a.cov)
		})
	}
}

// ageTB is the testing.TB the harness is given: a failure names the seed and
// the simulated day.
type ageTB struct {
	testing.TB
	a *ageing
}

func (t *ageTB) Fatalf(format string, args ...any) {
	t.Helper()
	t.TB.Fatalf("seed %d day %d: %s", t.a.cfg.seed, t.a.day, fmt.Sprintf(format, args...))
}

func (t *ageTB) Fatal(args ...any) {
	t.Helper()
	t.Fatalf("%s", fmt.Sprint(args...))
}

func (t *ageTB) Errorf(format string, args ...any) { t.Fatalf(format, args...) }

// ageState is the oracle's name for an operation's state.
type ageState int

const (
	ageAccepted ageState = iota + 1
	ageCompleted
	ageFailedClean
	ageFailedDirty
	ageUnknown
	ageRetired
)

func (s ageState) store() opstore.OpState {
	switch s {
	case ageAccepted:
		return opstore.StateAccepted
	case ageCompleted:
		return opstore.StateCompleted
	case ageFailedClean:
		return opstore.StateFailedClean
	case ageFailedDirty:
		return opstore.StateFailedDirty
	case ageUnknown:
		return opstore.StateOutcomeUnknown
	}
	return opstore.StateRetired
}

// ageEnrol is one enrolment as the oracle knows it.
type ageEnrol struct {
	id         []byte
	start      uint64
	floor      uint64
	frozen     bool
	discarded  bool
	confirmDay int // late confirmation: the day it is due; 0 when none
	ops        []*ageOp
}

// ageOp is one operation the oracle issued.
type ageOp struct {
	r      opstore.Request
	enrol  *ageEnrol
	state  ageState
	reason string // the reason the scenario fixes, "" when it fixes none
	ran    bool   // a step ran (a step intent was durable)
	accSeq uint64 // the chain position of its acceptance under the ledger gate
}

// ageVM is a VM as the oracle knows it.
type ageVM struct {
	binding []byte
	present bool
	held    *ageOp // the operation that holds it
	enrol   *ageEnrol
}

// agePlacement is a deleted VM placement.
type agePlacement struct {
	vm      string
	binding []byte
}

// ageLife is a lifecycle of one VM.
type ageLife struct {
	vm        string
	binding   []byte
	plan      []providerv1.OperationKind
	idx       int
	deleteDay int // the day the delete may start
	waiting   *ageOp
	dead      bool
}

// scenario is what is done to an operation.
type scenario int

const (
	scNormal scenario = iota
	scFailClean
	scFailDirty
	scCrashUnknown
	scPark
)

// ageing is one run.
type ageing struct {
	t   testing.TB
	cfg ageingConfig
	rnd *rand.Rand
	h   *harness

	days, perDay int
	day          int
	maxStore     int64
	long         bool

	// the oracle
	enrols     []*ageEnrol
	cur        *ageEnrol
	ops        map[string]*ageOp
	vms        map[string]*ageVM
	deleted    []agePlacement
	attempts   map[string]uint64
	lives      []*ageLife
	parked     map[string]bool
	floorHi    uint64
	floorMaybe uint64
	retired    int // enrolments confirmed discarded
	minGen     uint64
	fresh      int // operations finished since the last compaction that compaction may drop

	// ledger and fencing
	session  []byte
	ledger   journal.Position
	cp       journal.Position // the manager's checkpoint at or below the ledger
	haveMark bool
	hw       uint64
	eal      uint64
	gen      uint64

	// the schedule
	nextRekey int
	rekeys    int
	forced    int
	forcedDay int
	noMark    bool
	full      bool

	cov map[string]int
}

func newAgeing(t *testing.T, cfg ageingConfig, days, perDay int) *ageing {
	a := &ageing{t: t, cfg: cfg, days: days, perDay: perDay, long: days >= ageingLongDays,
		rnd: rand.New(rand.NewPCG(cfg.seed, cfg.seed^0x9e3779b97f4a7c15)),
		ops: map[string]*ageOp{}, vms: map[string]*ageVM{}, attempts: map[string]uint64{}, parked: map[string]bool{},
		cov: map[string]int{}, gen: 1}
	h := newHarness(&ageTB{TB: t, a: a})
	h.provider = uid()
	h.dir = journaltest.FastTempDir(t)
	h.opts = func(o *opstore.Options) {
		o.AuditRetainEvents, o.DiscardChunk, o.FreezeChunk = ageingAuditWindow, ageingDiscardChunk, ageingFreezeChunk
		o.Journal.CheckpointEvery = ageingCheckpointEach
		o.Journal.AnchorRotateBytes = ageingRotateRecords * journal.AnchorRecordSize
		o.MaxStoreBytes = a.maxStore
		o.LedgerGate, o.Fencing = cfg.gate, cfg.fenced
		o.MaxPendingReceipts = ageingPendingCap
		o.Now = a.now
	}
	a.h = h
	a.nextRekey = a.gap()
	return a
}

// now is the simulated clock: the store's only use of time is the wait for a
// request delivery, counted in days here.
func (a *ageing) now() time.Time {
	return time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(a.day) * 24 * time.Hour)
}

func (a *ageing) fatalf(format string, args ...any) {
	a.t.Helper()
	a.t.Fatalf("seed %d day %d: %s", a.cfg.seed, a.day, fmt.Sprintf(format, args...))
}

// count records one event of a kind the test must have produced.
func (a *ageing) count(event string) { a.cov[event]++ }

// gap is the days to the next re-key: 20 to 45 in a long run, 3 to 5 in a short one.
func (a *ageing) gap() int {
	if a.long {
		return 20 + a.rnd.IntN(26)
	}
	return 3 + a.rnd.IntN(3)
}

// ---------------------------------------------------------------- the store

func isCrash(err error) bool { return errors.Is(err, journal.ErrCrashed) }

// boot opens the store, establishes continuity, recovers and attests, then
// runs the operations recovery returns that the oracle did not park. A wait
// the store imposes (the ledger, the request bytes, the epoch) is not an
// error.
func (a *ageing) boot() {
	ctx := context.Background()
	h := a.h
	s := h.open()
	if st, r := s.Journal().State(); st != journal.StateUnattested {
		a.fatalf("journal state at open = %v{%s}", st, r)
	}
	if err := s.EstablishContinuity(ctx); err != nil {
		a.fatalf("continuity: %v", err)
	}
	refs, err := s.Recover(ctx)
	if err != nil {
		a.fatalf("recover: %v", err)
	}
	if a.cur != nil && (a.cfg.gate || a.cfg.fenced) {
		a.attest()
	}
	for _, r := range refs {
		if a.parked[opKey(r.EnrolmentID, r.OpID)] {
			continue
		}
		if _, err := s.Execute(ctx, r, nil); err != nil && !a.isWait(err) {
			a.fatalf("resume %s: %v", r, err)
		}
	}
}

// isWait reports whether err is a wait the store imposes, not a fault.
func (a *ageing) isWait(err error) bool {
	var nr *opstore.NotReadyWait
	return errors.Is(err, opstore.ErrAwaitingLedger) || errors.Is(err, opstore.ErrAwaitingRequest) ||
		errors.Is(err, opstore.ErrAwaitingEpoch) || errors.As(err, &nr)
}

// restart simulates a crash or a power cut: the files that were not synced are
// gone, and the store boots again.
func (a *ageing) restart() {
	_ = a.h.s.Close()
	a.h.mem.Crash()
	a.h.crash = nil
	a.count("restart")
	a.boot()
}

// attest attests the store in a new session; in fencing mode it carries the
// grant of the activated epoch.
func (a *ageing) attest() {
	ctx := context.Background()
	s := a.h.s
	a.session = rid()
	_, reattest := s.Attestation()
	pos := a.ledger
	if !a.haveMark {
		pos = s.Position()
	}
	r := opstore.AttestRequest{Session: a.session, Ledger: pos, Reattest: reattest}
	if a.cp.Seq != 0 {
		cp := a.cp
		r.Checkpoint = &cp
	}
	if a.cfg.fenced {
		st, ok, err := s.Fencing(ctx)
		if err != nil || !ok {
			a.fatalf("fencing state: %v %v", ok, err)
		}
		a.checkFencing(st)
		a.eal++
		r.Fencing = &opstore.AttestFencing{Grant: grant(a.h, st.HW.Counter, st.HW.Holder, a.gen, a.eal), IssuedFloor: st.HW.Counter, HWAcked: st.HW}
	}
	res, err := s.Attest(ctx, r)
	if err != nil || res.Quarantined != "" {
		a.fatalf("attest: %+v %v", res, err)
	}
	a.ledger, a.haveMark = pos, true
	a.keepCheckpoint(pos)
}

// keepCheckpoint is what the manager does with a position of the ledger: it
// keeps the newest chain checkpoint at or below it, which it sends with an
// attestation when the store no longer holds the head at the position itself.
func (a *ageing) keepCheckpoint(pos journal.Position) {
	seq := pos.Seq - pos.Seq%ageingCheckpointEach
	if seq == 0 || seq == a.cp.Seq {
		return
	}
	v, err := a.h.s.HostView(context.Background(), seq)
	if err != nil || len(v.ContinuityHead) != len(a.cp.Head) {
		return // not held any more: the manager keeps the older checkpoint
	}
	a.cp = journal.Position{Seq: seq}
	copy(a.cp.Head[:], v.ContinuityHead)
}

// checkFencing compares the store's fencing state with the epoch the oracle
// activated; the minimum generation never goes down.
func (a *ageing) checkFencing(st opstore.FencingState) {
	if st.HW.Counter != a.hw {
		a.fatalf("activated epoch %d, the oracle activated %d", st.HW.Counter, a.hw)
	}
	if st.MinGeneration < a.minGen {
		a.fatalf("minimum generation went down: %d after %d", st.MinGeneration, a.minGen)
	}
	a.minGen = st.MinGeneration
}

// activate raises the activated epoch of the active enrolment above its
// floor.
func (a *ageing) activate() {
	next := a.cur.floor + 1
	a.eal++
	_, err := a.h.s.Activate(context.Background(), opstore.ActivateRequest{Session: a.session,
		Grant: grant(a.h, next, a.h.holder, a.gen, a.eal)})
	if err != nil {
		a.fatalf("activate: %v", err)
	}
	a.hw = next
}

// ---------------------------------------------------------------- the oracle

func opKey(enrol, op []byte) string { return fmt.Sprintf("%x/%x", enrol, op) }

func vmKind(vm string, k providerv1.OperationKind) string { return fmt.Sprintf("%s|%d", vm, k) }

func (a *ageing) attemptKey(e *ageEnrol, vm string, k providerv1.OperationKind) string {
	return fmt.Sprintf("%x|%s", e.id, vmKind(vm, k))
}

// request is a new delivery of kind for vm in the active enrolment, at the
// next attempt the oracle knows.
func (a *ageing) request(vm string, binding []byte, kind providerv1.OperationKind) opstore.Request {
	r := a.h.req(vm, binding, kind, a.attempts[a.attemptKey(a.cur, vm, kind)]+1)
	a.dress(&r)
	return r
}

// dress adds what the mode needs to a request: the epoch and session under
// fencing, request bytes under the ledger gate.
func (a *ageing) dress(r *opstore.Request) {
	if a.cfg.fenced {
		e := opstore.Epoch{Counter: a.hw, Holder: a.h.holder}
		r.FencingEpoch, r.Session, r.FencingGeneration = &e, a.session, a.gen
	}
	if a.cfg.gate {
		r.RequestBytes = []byte("request " + opKey(r.EnrolmentID, r.OpID))
	}
}

func (a *ageing) track(r opstore.Request, state ageState) *ageOp {
	op := &ageOp{r: r, enrol: a.cur, state: state}
	a.ops[opKey(r.EnrolmentID, r.OpID)] = op
	a.cur.ops = append(a.cur.ops, op)
	return op
}

// admit asks the store, with no crash armed.
func (a *ageing) admit(r opstore.Request) opstore.Decision {
	d, err := a.h.s.Admit(context.Background(), r)
	if err != nil {
		a.fatalf("admit %v: %v", r.Kind, err)
	}
	return d
}

// ---------------------------------------------------------------- operations

var ageingPlans = [][]providerv1.OperationKind{
	{kCreate, kDelete},
	{kCreate, kPowerOff, kPowerOn, kDelete},
	{kCreate, kPowerOff, kDelete},
	{kCreate, kPowerOff, kPowerOn, kDelete}, // kept for days before the delete
}

// startLives starts a day's lifecycles.
func (a *ageing) startLives() {
	for i := 0; i < a.perDay; i++ {
		l := &ageLife{vm: uid(), binding: rid(), plan: ageingPlans[i%len(ageingPlans)]}
		if i%len(ageingPlans) == 3 {
			l.deleteDay = a.day + 1 + a.rnd.IntN(6)
		}
		a.lives = append(a.lives, l)
		a.advance(l)
	}
}

// advanceLives takes every living lifecycle as far as it can go.
func (a *ageing) advanceLives() {
	kept := a.lives[:0]
	for _, l := range a.lives {
		a.advance(l)
		if !l.dead && l.idx < len(l.plan) {
			kept = append(kept, l)
		}
	}
	a.lives = kept
}

// pick chooses what is done to the next operation of a lifecycle.
func (a *ageing) pick(kind providerv1.OperationKind) scenario {
	// The first Creates of the first days take each failure once, so that a
	// short run has them all; after that chance decides.
	if kind == kCreate && a.day >= 2 && a.forced < len(ageingForced) && a.forcedDay != a.day {
		a.forced, a.forcedDay = a.forced+1, a.day
		return ageingForced[a.forced-1]
	}
	x := a.rnd.IntN(100)
	switch {
	case x < 3:
		return scPark
	case x < 6 && kind == kCreate:
		return scFailClean
	case x < 9 && kind == kCreate:
		return scFailDirty
	case x < 12 && kind == kCreate:
		return scCrashUnknown
	}
	return scNormal
}

// ageingForced are the scenarios each run takes once, on its first days.
var ageingForced = []scenario{scCrashUnknown, scFailDirty, scFailClean}

// advance takes lifecycle l through as many of its remaining operations as it
// can today.
func (a *ageing) advance(l *ageLife) {
	for !l.dead && l.idx < len(l.plan) {
		if l.waiting != nil {
			if !a.finishWaiting(l) {
				return
			}
			continue
		}
		kind := l.plan[l.idx]
		if kind == kDelete && a.day < l.deleteDay {
			return
		}
		if !a.step(l, kind, a.pick(kind)) {
			return
		}
	}
}

// step delivers and runs one operation of l; it reports whether l may go on.
func (a *ageing) step(l *ageLife, kind providerv1.OperationKind, sc scenario) bool {
	vm := a.vms[l.vm]
	r := a.request(l.vm, l.binding, kind)
	held := vm != nil && vm.held != nil
	d := a.admit(r)
	if d.Outcome != opstore.OutcomeAccepted {
		a.refused(l, r, d, held)
		return false
	}
	if held {
		a.fatalf("%v accepted for %s while the oracle holds it", kind, l.vm)
	}
	a.attempts[a.attemptKey(a.cur, l.vm, kind)] = r.Attempt
	op := a.track(r, ageAccepted)
	if d.Acceptance != nil {
		op.accSeq = d.Acceptance.Position.Seq
	}
	if vm == nil {
		vm = &ageVM{binding: l.binding, enrol: a.cur}
		a.vms[l.vm] = vm
	}
	vm.held = op
	switch {
	case sc == scPark:
		a.parked[opKey(r.EnrolmentID, r.OpID)] = true
		l.waiting = op
		a.count("parked")
		return false
	case a.cfg.gate && a.noMark:
		if _, err := a.h.s.Execute(context.Background(), ref(r), r.RequestBytes); !errors.Is(err, opstore.ErrAwaitingLedger) {
			a.fatalf("an operation above the ledger mark ran or failed otherwise: %v", err)
		}
		a.count("awaiting-ledger")
		l.waiting = op
		return false
	}
	if a.cfg.gate {
		a.mark(d.Acceptance)
	}
	a.run(l, op, sc)
	return !l.dead
}

// refused handles a refusal of a delivery the oracle expected to be accepted
// or to be refused for a reason it knows.
func (a *ageing) refused(l *ageLife, r opstore.Request, d opstore.Decision, held bool) {
	switch {
	case held && d.Refusal == opstore.RefusalVMBusy:
		l.dead = true
		a.count("refused:VM_BUSY")
	case d.Refusal == opstore.RefusalStoreFull && a.full:
		a.count("refused:STORE_FULL")
		l.dead = l.idx == 0
	case d.Refusal == opstore.RefusalLedgerBehind && a.cfg.gate && a.pendingAbove() >= ageingPendingCap:
		a.count("refused:LEDGER_BEHIND")
		l.dead = l.idx == 0
	default:
		a.fatalf("%v of %s refused %v, the oracle expected accepted (held %v, full %v, above the mark %d)", r.Kind, l.vm, d.Refusal, held, a.full, a.pendingAbove())
	}
}

// mark tells the store the manager's ledger covers acceptance acc.
func (a *ageing) mark(acc *opstore.Acceptance) {
	if acc == nil {
		a.fatalf("no acceptance receipt under the ledger gate")
	}
	a.markAt(acc.Position)
}

func (a *ageing) markAt(pos journal.Position) {
	r := opstore.LedgerMarkRequest{Session: a.session, Ledger: pos}
	if a.cfg.fenced {
		e := opstore.Epoch{Counter: a.hw, Holder: a.h.holder}
		r.Epoch, r.Generation = &e, a.gen
	}
	res, err := a.h.s.LedgerMark(context.Background(), r)
	if err != nil || (res.Outcome != opstore.LedgerMarkApplied && res.Outcome != opstore.LedgerMarkAlreadyApplied) {
		a.fatalf("ledger mark at %d: %+v %v", pos.Seq, res, err)
	}
	if pos.Seq > a.ledger.Seq {
		a.ledger = pos
		a.keepCheckpoint(pos)
	}
	a.count("mark")
}

// run executes op to the end its scenario fixes and records it.
func (a *ageing) run(l *ageLife, op *ageOp, sc scenario) {
	r, h := op.r, a.h
	switch sc {
	case scFailClean:
		h.exec.fail["prepare"] = errDefinite
	case scFailDirty:
		h.exec.fail["start"] = errDefinite
	case scCrashUnknown:
		h.crash = &journaltest.Crasher{Point: opstore.PointAfterWitness, N: 1}
	}
	v, err := h.s.Execute(context.Background(), ref(r), r.RequestBytes)
	h.exec.fail = map[string]error{}
	vm := a.vms[l.vm]
	switch sc {
	case scCrashUnknown:
		if !h.crash.Fired() || !isCrash(err) {
			a.fatalf("the crash after the witness of %v never came: %v", r.Kind, err)
		}
		a.count("crash:" + string(opstore.PointAfterWitness))
		a.restart()
		op.state, op.reason, op.ran = ageUnknown, opstore.ReasonWitnessNoEffect, true
		a.count("unknown")
		l.dead = true
	case scFailClean:
		a.want(v, err, opstore.StateFailedClean, opstore.ReasonNotPerformed)
		op.state, op.reason, op.ran = ageFailedClean, opstore.ReasonNotPerformed, true
		vm.held = nil
		delete(a.vms, l.vm)
		a.count("failed-clean")
		l.dead = true
	case scFailDirty:
		a.want(v, err, opstore.StateFailedDirty, opstore.ReasonNotPerformed)
		op.state, op.reason, op.ran = ageFailedDirty, opstore.ReasonNotPerformed, true
		vm.held = nil
		a.count("failed-dirty")
		l.dead = true
	default:
		a.want(v, err, opstore.StateCompleted, "")
		op.state, op.ran = ageCompleted, true
		vm.held = nil
		l.idx++
		switch r.Kind {
		case kCreate:
			vm.present = true
		case kDelete:
			delete(a.vms, l.vm)
			a.deleted = append(a.deleted, agePlacement{l.vm, l.binding})
		}
		a.count("completed")
	}
	delete(a.parked, opKey(r.EnrolmentID, r.OpID))
}

// want expects the execution's answer.
func (a *ageing) want(v opstore.OpView, err error, state opstore.OpState, reason string) {
	if err != nil || v.State != state || (reason != "" && v.Reason != reason) {
		a.fatalf("execution ended %v{%s} (%v), the scenario fixes %v{%s}", v.State, v.Reason, err, state, reason)
	}
}

// finishWaiting runs the operation lifecycle l waits for, if it may run now.
func (a *ageing) finishWaiting(l *ageLife) bool {
	op := l.waiting
	if op.state != ageAccepted {
		// The enrolment froze: the operation was retired (or is in doubt).
		l.waiting, l.dead = nil, true
		return false
	}
	if a.cfg.gate && a.noMark {
		return false
	}
	if a.parked[opKey(op.r.EnrolmentID, op.r.OpID)] && a.rnd.IntN(100) >= 30 {
		return false // left accepted a while longer
	}
	if a.cfg.gate {
		a.markAt(a.h.s.Position())
	}
	l.waiting = nil
	a.run(l, op, scNormal)
	return !l.dead
}

// ---------------------------------------------------------------- maintenance

// ageingFloorRecord is a clock floor record of the test: the floor, big-endian.
func ageingFloorRecord(n uint64) []byte { return binary.BigEndian.AppendUint64(nil, n) }

func ageingFloorOf(b []byte) uint64 {
	if len(b) != 8 {
		return 0
	}
	return binary.BigEndian.Uint64(b)
}

// commitFloor commits a higher clock floor. The stored record is the highest
// the oracle knows (or the one a crash left in doubt); a lower one is never
// written.
func (a *ageing) commitFloor() error {
	next := a.floorHi + 1 + uint64(a.rnd.IntN(ageingFloorStride))
	err := a.h.s.UpdateClockFloor(context.Background(), func(stored []byte) ([]byte, error) {
		if got := ageingFloorOf(stored); got != a.floorHi && got != a.floorMaybe {
			return nil, fmt.Errorf("the stored clock floor is %d, the oracle knows %d", got, a.floorHi)
		}
		return ageingFloorRecord(next), nil
	})
	switch {
	case err == nil:
		a.floorHi, a.floorMaybe = next, 0
	case isCrash(err):
		a.floorMaybe = next
	default:
		a.fatalf("clock floor commit: %v", err)
	}
	return err
}

// checkFloor reads the clock floor back: it is the highest acknowledged one,
// or the one whose commit a crash left in doubt, never lower.
func (a *ageing) checkFloor() {
	rec, found, err := a.h.s.LoadClockFloor(context.Background())
	if err != nil {
		a.fatalf("load clock floor: %v", err)
	}
	got := ageingFloorOf(rec)
	switch {
	case !found && a.floorHi == 0 && a.floorMaybe == 0:
	case found && (got == a.floorHi || (a.floorMaybe != 0 && got == a.floorMaybe)):
		a.floorHi, a.floorMaybe = got, 0
	default:
		a.fatalf("clock floor %d (found %v), the oracle holds %d (in doubt: %d)", got, found, a.floorHi, a.floorMaybe)
	}
}

// drain compacts until no confirmed discard has records left.
func (a *ageing) drain() {
	for i := 0; a.h.s.Discarding(); i++ {
		if i >= ageingMaxDrain {
			a.fatalf("a confirmed discard still has records left after %d compactions", ageingMaxDrain)
		}
		if _, err := a.h.s.Compact(context.Background(), ageingCompactBatch); err != nil {
			a.fatalf("compact: %v", err)
		}
	}
}

// crashPlan picks the crash point of today's maintenance: the one the run has
// reached the fewest times.
func (a *ageing) crashPlan(points []journal.Point) journal.Point {
	best := points[0]
	for _, p := range points[1:] {
		if a.cov["crash:"+string(p)] < a.cov["crash:"+string(best)] {
			best = p
		}
	}
	return best
}

// crashed reports whether the armed crash fired, and counts it.
func (a *ageing) crashed(err error) bool {
	h := a.h
	if h.crash == nil || !h.crash.Fired() {
		if isCrash(err) {
			a.fatalf("a crash with no armed point fired: %v", err)
		}
		return false
	}
	if !isCrash(err) {
		a.fatalf("the armed crash at %v fired but the call returned %v", h.crash.Point, err)
	}
	a.count("crash:" + string(h.crash.Point))
	return true
}

// maintain runs the day's compaction, audit trim and clock floor commits with
// a crash armed at one of the maintenance points, restarts after it and runs
// them again to the end.
func (a *ageing) maintain() {
	ctx := context.Background()
	h := a.h
	a.drain()
	pt := a.crashPlan([]journal.Point{journal.PointAfterStoreCommit, journal.PointAfterAnchor, journal.PointMidAnchorRotation, opstore.PointMidCompaction})
	h.crash = &journaltest.Crasher{Point: pt, N: 1 + a.rnd.IntN(2)}
	var err error
	switch pt {
	case journal.PointAfterStoreCommit:
		_, err = h.s.Compact(ctx, ageingCompactBatch)
	case journal.PointAfterAnchor:
		_, err = h.s.TrimAudit(ctx, ageingCompactBatch)
	case opstore.PointMidCompaction:
		_, err = h.s.Compact(ctx, ageingCompactBatch)
	default:
		for i := 0; err == nil && i < 3*ageingRotateRecords; i++ {
			err = a.commitFloor()
		}
	}
	if a.crashed(err) {
		a.restart()
		a.checkFloor()
	} else if err != nil {
		a.fatalf("maintenance at %v: %v", pt, err)
	}
	h.crash = nil
	n, err := h.s.Compact(ctx, 0)
	if err != nil {
		a.fatalf("compact: %v", err)
	}
	a.cov["compacted"] += n
	a.fresh = 0
	n, err = h.s.TrimAudit(ctx, 0)
	if err != nil {
		a.fatalf("trim audit: %v", err)
	}
	a.cov["trimmed"] += n
	days := 1
	if a.noMark {
		days = 150 // a floor commit a minute for a while, without a mark
	}
	for i := 0; i < days; i++ {
		if err := a.commitFloor(); err != nil {
			a.fatalf("clock floor commit: %v", err)
		}
	}
	a.cov["floor-commits"] += days
}

// ---------------------------------------------------------------- RetireIfUnknown

// retireProbe retires operations the store never received, and asks for
// operations it did receive.
func (a *ageing) retireProbe() {
	ctx := context.Background()
	s := a.h.s
	req := func(r opstore.Request) opstore.RetireRequest {
		rr := opstore.RetireRequest{Session: a.session, Op: r}
		if a.cfg.fenced {
			e := opstore.Epoch{Counter: a.hw, Holder: a.h.holder}
			rr.Epoch, rr.Generation = &e, a.gen
		}
		return rr
	}
	vm, binding := uid(), rid()
	r := a.request(vm, binding, kCreate)
	if a.full {
		before := s.Position()
		if _, err := s.RetireIfUnknown(ctx, req(r)); !errors.Is(err, opstore.ErrStoreFull) {
			a.fatalf("retire on a full store: %v, want ErrStoreFull", err)
		}
		if s.Position() != before {
			a.fatalf("a retirement on a full store wrote")
		}
		a.count("retire:full")
		return
	}
	res, err := s.RetireIfUnknown(ctx, req(r))
	if err != nil || res.Outcome != opstore.RetireApplied || res.State != opstore.StateRetired {
		a.fatalf("retire of an operation never received: %+v %v", res, err)
	}
	a.count("retire:applied")
	op := a.track(r, ageRetired)
	op.reason = opstore.ReasonNeverReceived
	a.attempts[a.attemptKey(a.cur, vm, kCreate)] = r.Attempt
	if res, err = s.RetireIfUnknown(ctx, req(r)); err != nil || res.Outcome != opstore.RetireAlreadyApplied {
		a.fatalf("second retire: %+v %v", res, err)
	}
	a.count("retire:already")
	d := a.admit(r)
	if d.Outcome != opstore.OutcomeKnown || d.Op.State != opstore.StateRetired {
		a.fatalf("delivery of a retired operation: %+v", d)
	}
	if _, err := s.Execute(ctx, ref(r), r.RequestBytes); err == nil {
		a.fatalf("a retired operation ran")
	}
	// The attempt mark rose: the same attempt of another op_id is refused, the next accepted.
	again := a.h.req(vm, binding, kCreate, r.Attempt)
	a.dress(&again)
	if d := a.admit(again); !d.IsRefusal(opstore.RefusalOpIDConflict) {
		a.fatalf("a lower attempt after a retirement: %+v", d)
	}
	// An operation the store holds is not retired.
	for _, o := range a.cur.ops {
		if o.state == ageCompleted {
			if res, err := s.RetireIfUnknown(ctx, req(o.r)); err != nil || res.Outcome != opstore.RetireNotApplicable || res.State != opstore.StateCompleted {
				a.fatalf("retire of a completed operation: %+v %v", res, err)
			}
			a.count("retire:not-applicable")
			break
		}
	}
}

// ---------------------------------------------------------------- the run

func (a *ageing) age() {
	a.start()
	for a.day = 1; a.day <= a.days; a.day++ {
		a.runDay()
	}
	a.day = a.days
	a.finish()
}
