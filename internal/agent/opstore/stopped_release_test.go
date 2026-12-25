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
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/agent/executor"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal/journaltest"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// The release of an operation the epoch fence has stopped: accepted or
// executing, of a VirtualMachine that is gone, neither accepted nor adopted
// at the activated epoch.

// stopCase leaves an operation of kind accepted or executing in one
// position.
type stopCase struct {
	name string
	kind providerv1.OperationKind
	// step and err, when set, make the first run of that step end in err,
	// and every inspection unanswered.
	step string
	err  error
	// open is the first step not done; state the operation's state.
	open  string
	state opstore.OpState
}

// errNotPerformedHelper is a refusal before a step's first effect because no
// helper answers.
var errNotPerformedHelper = fmt.Errorf("%w: %w", executor.ErrNotPerformed, errHelperGone)

// stopCases are the positions an operation can be stopped in: every kind
// accepted, a resumable step, a once-only step in doubt, and a Delete
// between two steps (its refused step's intent is cleared). An irreversible
// step in doubt is not one: its goal check decides it without the epoch.
func stopCases() []stopCase {
	var out []stopCase
	for _, k := range []providerv1.OperationKind{kCreate, kPowerOn, kPowerOff, kReconfig, kDelete} {
		out = append(out, stopCase{name: "accepted " + k.String(), kind: k, state: opstore.StateAccepted})
	}
	ex := opstore.StateExecuting
	return append(out,
		stopCase{"resumable step of a Reconfigure", kReconfig, "apply", errHelperGone, "apply", ex},
		stopCase{"resumable step of a Create", kCreate, "prepare", errHelperGone, "prepare", ex},
		stopCase{"once step of a Create in doubt", kCreate, "start", errors.New("the answer was lost"), "start", ex},
		stopCase{"once step of a power on in doubt", kPowerOn, "power", errors.New("the answer was lost"), "power", ex},
		stopCase{"Delete before its first step", kDelete, "stop", errNotPerformedHelper, "stop", ex},
		stopCase{"once and irreversible step of a Delete in doubt", kDelete, "remove", errors.New("the answer was lost"), "remove", ex})
}

// stoppedOp is an operation left in a stopCase, accepted under e1.
type stoppedOp struct {
	h  *harness
	c  []byte
	r  opstore.Request
	e1 opstore.Epoch
}

func newStoppedOp(t *testing.T, sc stopCase) *stoppedOp {
	t.Helper()
	h, c := fencingHarness(t)
	atGeneration(t, h, c, 1, 1)
	o := &stoppedOp{h: h, c: c, e1: opstore.Epoch{Counter: testFloor + 1, Holder: holderOf(1)}}
	b := rid()
	if sc.kind != kCreate {
		h.do(o.req(b, kCreate, 1, o.e1))
	}
	o.r = o.req(b, sc.kind, 2, o.e1)
	h.mustAccept(o.r)
	if sc.step != "" {
		h.exec.refuse, h.exec.refuseErr = map[string]int{sc.step: 1}, sc.err
		h.exec.probe = errHelperGone
		if _, err := h.s.Execute(t.Context(), ref(o.r), nil); !errors.Is(err, opstore.ErrAwaitingHost) {
			t.Fatalf("setup: %v, want ErrAwaitingHost", err)
		}
		h.exec.probe = nil
	}
	o.wantState(t, sc.state, "")
	return o
}

// req is a request of kind for the VM at epoch e in the current session.
func (o *stoppedOp) req(b []byte, kind providerv1.OperationKind, attempt uint64, e opstore.Epoch) opstore.Request {
	r := o.h.req("vm", b, kind, attempt)
	r.FencingEpoch, r.Session, r.FencingGeneration = &e, o.c, 1
	return r
}

// raise activates the n-th epoch and returns it.
func (o *stoppedOp) raise(t *testing.T, n uint64) opstore.Epoch {
	t.Helper()
	g := grant(o.h, testFloor+n, holderOf(byte(n)), 1, n)
	if res, err := activate(t, o.h, o.c, g); err != nil || res.Outcome != opstore.ActivateApplied {
		t.Fatalf("activate %d: %+v %v", n, res, err)
	}
	return g.Epoch
}

// reboot restarts the agent without running anything and attests it again.
func (o *stoppedOp) reboot(t *testing.T) {
	t.Helper()
	_ = o.h.s.Close()
	o.h.mem.Crash()
	o.h.crash = nil
	s := o.h.open()
	if err := s.EstablishContinuity(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Recover(t.Context()); err != nil {
		t.Fatal(err)
	}
	o.c = fencingAttest(t, o.h, nil)
}

// release is a release request uid at epoch e of the gone VM's operation.
func (o *stoppedOp) release(uid string, e opstore.Epoch) opstore.OperationAdminRequest {
	a := adminReq(o.h, opstore.AdminActionOperationRelease, uid, e.Counter)
	a.Epoch = e
	return opstore.OperationAdminRequest{Admin: a, OpID: o.r.OpID, BindingID: o.r.BindingID, VMUID: o.r.VMUID, Kind: o.r.Kind,
		Attempt: o.r.Attempt, VMGone: true}
}

func (o *stoppedOp) wantState(t *testing.T, state opstore.OpState, reason string) {
	t.Helper()
	if v, ok := o.h.lookup(o.r); !ok || v.State != state || v.Reason != reason {
		t.Fatalf("state %v{%s}, want %v{%s}", v.State, v.Reason, state, reason)
	}
}

// apply applies r and fails unless it has the outcome, state and reason.
func (o *stoppedOp) apply(t *testing.T, r opstore.OperationAdminRequest, out opstore.OperationAdminOutcome, state opstore.OpState, reason string) {
	t.Helper()
	res, err := o.h.s.OperationAdmin(t.Context(), r)
	if err != nil || res.Outcome != out || res.State != state || res.Reason != reason {
		t.Fatalf("release: %+v %v, want outcome %d %v{%s}", res, err, out, state, reason)
	}
}

func (o *stoppedOp) applied(t *testing.T, r opstore.OperationAdminRequest) {
	t.Helper()
	o.apply(t, r, opstore.OperationAdminApplied, opstore.StateFailedDirty, opstore.ReasonOperationRelease)
}

// effectsOf counts the runs with an effect of every step of the operation.
func (o *stoppedOp) effectsOf() map[string]int {
	out := map[string]int{}
	for _, st := range testPlans[o.r.Kind] {
		out[st.Name] = o.h.exec.effects(o.r.OpID, st.Name)
	}
	return out
}

func sameCounts(a, b map[string]int) bool {
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return len(a) == len(b)
}

// In every position: a runnable operation is never ended; once a later epoch
// is activated the release ends it, no step of it runs afterwards (a late
// adoption, a run, a restart and a further epoch included), its step flags
// stay as they were, the request is applied once, and the VM admits a Delete
// and nothing else.
func TestStoppedRelease_EveryPosition(t *testing.T) {
	for _, sc := range stopCases() {
		t.Run(sc.name, func(t *testing.T) {
			o := newStoppedOp(t, sc)
			seq := o.h.s.Position().Seq
			o.apply(t, o.release("req", o.e1), opstore.OperationAdminNotApplicable, sc.state, opstore.ReasonOperationRunnable)
			if got := o.h.s.Position().Seq; got != seq {
				t.Fatalf("a refused release committed (seq %d to %d)", seq, got)
			}
			e2 := o.raise(t, 2)
			if _, err := o.h.s.Execute(t.Context(), ref(o.r), nil); !errors.Is(err, opstore.ErrAwaitingEpoch) {
				t.Fatalf("the operation is not stopped: %v", err)
			}
			before, steps := o.effectsOf(), stepFlags(t, o)
			o.applied(t, o.release("req", e2))
			if got := stepFlags(t, o); !slices.Equal(got, steps) {
				t.Fatalf("step flags %v, were %v", got, steps)
			}
			if !o.h.tombstoned(o.r) {
				t.Fatal("no tombstone")
			}
			o.wantReleaseAudit(t, sc)

			late := o.r
			late.FencingEpoch = &e2
			if d := o.h.admit(late); d.Outcome != opstore.OutcomeKnown || d.Op.State != opstore.StateFailedDirty {
				t.Fatalf("a late adoption: %+v", d)
			}
			o.h.run(o.r)
			o.reboot(t)
			e3 := o.raise(t, 3)
			o.h.run(o.r)
			o.wantState(t, opstore.StateFailedDirty, opstore.ReasonOperationRelease)
			o.apply(t, o.release("req", e3), opstore.OperationAdminAlreadyApplied, opstore.StateFailedDirty, opstore.ReasonOperationRelease)
			o.apply(t, o.release("req-2", e3), opstore.OperationAdminNotApplicable, opstore.StateFailedDirty, "")
			for _, k := range []providerv1.OperationKind{kCreate, kPowerOn, kPowerOff, kReconfig} {
				if d := o.h.admit(o.req(o.r.BindingID, k, 9, e3)); !d.IsRefusal(opstore.RefusalVMBusy) {
					t.Fatalf("the released VM admitted %v: %+v", k, d)
				}
			}
			o.h.do(o.req(o.r.BindingID, kDelete, 9, e3))
			if got := o.effectsOf(); !sameCounts(got, before) {
				t.Fatalf("effects %v, were %v at the release", got, before)
			}
			o.h.verifyChain()
		})
	}
}

// stepFlags are the operation's journalled step flags, one text per step.
func stepFlags(t *testing.T, o *stoppedOp) []string {
	t.Helper()
	steps, err := opstore.StepRecords(t.Context(), o.h.s, ref(o.r))
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, st := range steps {
		out = append(out, fmt.Sprintf("%s intent=%v done=%v evidence=%s", st.GetName(), st.GetIntent(), st.GetDone(), st.GetEvidence()))
	}
	return out
}

// wantReleaseAudit checks the audit event of the release "req": what the
// operation was before it. The store replays the same event after a restart.
func (o *stoppedOp) wantReleaseAudit(t *testing.T, sc stopCase) {
	t.Helper()
	check := func(replayed bool) {
		t.Helper()
		o.h.auditMu.Lock()
		defer o.h.auditMu.Unlock()
		for _, ev := range o.h.audit {
			if ev.Event != "admin" || ev.Replayed != replayed {
				continue
			}
			if ev.PriorState != sc.state || ev.Step != sc.open || ev.State != opstore.StateFailedDirty || ev.Actor != "recovery-request/req" ||
				ev.AcceptedEpoch == nil || ev.AcceptedEpoch.Counter != o.e1.Counter || ev.AdoptedEpoch != nil {
				t.Fatalf("audit event %+v", ev)
			}
			return
		}
		t.Fatalf("no admin audit event (replayed=%v)", replayed)
	}
	check(false)
	o.h.auditMu.Lock()
	o.h.audit = nil
	o.h.auditMu.Unlock()
	o.reboot(t)
	check(true)
}

// The release is decided by the epochs: a deposed term is stale, an epoch
// the host has not activated is refused, and only the release of a gone
// VirtualMachine's operation, never a reinspection, is considered at all.
func TestStoppedRelease_EpochAndForm(t *testing.T) {
	o := newStoppedOp(t, stopCases()[5])
	e2 := o.raise(t, 2)
	above := opstore.Epoch{Counter: e2.Counter + 1, Holder: holderOf(9)}
	for e, reason := range map[*opstore.Epoch]string{&o.e1: opstore.ReasonStaleEpoch, &above: opstore.ReasonEpochNotActivated} {
		_, err := o.h.s.OperationAdmin(t.Context(), o.release("req", *e))
		wantFencingRefusal(t, err, reason)
	}
	exists := o.release("req", e2)
	exists.VMGone = false
	o.apply(t, exists, opstore.OperationAdminNotApplicable, opstore.StateExecuting, "")
	re := exists
	re.Admin.Action = opstore.AdminActionOperationReinspect
	o.apply(t, re, opstore.OperationAdminNotApplicable, opstore.StateExecuting, "")
	re.VMGone = true
	if _, err := o.h.s.OperationAdmin(t.Context(), re); !errors.Is(err, opstore.ErrInvalidRequest) {
		t.Fatalf("a reinspection of a gone VirtualMachine: %v", err)
	}
	other := o.release("req", e2)
	other.Attempt++
	if _, err := o.h.s.OperationAdmin(t.Context(), other); !errors.Is(err, opstore.ErrOperationIdentity) {
		t.Fatalf("another attempt: %v", err)
	}
	o.wantState(t, opstore.StateExecuting, "")
	// Nothing above spent the request.
	o.applied(t, o.release("req", e2))
}

// An adoption that comes first makes the release not applicable, and the
// operation runs to its end.
func TestStoppedRelease_AdoptionFirst(t *testing.T) {
	o := newStoppedOp(t, stopCases()[5])
	e2 := o.raise(t, 2)
	o.r.FencingEpoch = &e2
	if d := o.h.admit(o.r); d.Outcome != opstore.OutcomeKnown {
		t.Fatalf("adoption: %+v", d)
	}
	o.apply(t, o.release("req", e2), opstore.OperationAdminNotApplicable, opstore.StateExecuting, opstore.ReasonOperationRunnable)
	if v := o.h.run(o.r); v.State != opstore.StateCompleted {
		t.Fatalf("after the adoption: %+v", v)
	}
	// Stopped again by the next term, an adopted operation can be released.
	p := newStoppedOp(t, stopCases()[5])
	e2 = p.raise(t, 2)
	p.r.FencingEpoch = &e2
	p.h.admit(p.r)
	p.applied(t, p.release("req", p.raise(t, 3)))
}

// Adoption, run and release race: exactly one of adoption and release wins,
// a release never turns a run away, and the operation is never both released
// and run.
func TestStoppedRelease_Race(t *testing.T) {
	for i := range 60 {
		o := newStoppedOp(t, stopCases()[5])
		e2 := o.raise(t, 2)
		late := o.r
		late.FencingEpoch = &e2
		var wg sync.WaitGroup
		var res opstore.OperationAdminResult
		var rerr, xerr error
		start := make(chan struct{})
		wg.Add(3)
		go func() { defer wg.Done(); <-start; _, _ = o.h.s.Admit(t.Context(), late) }()
		go func() { defer wg.Done(); <-start; res, rerr = o.h.s.OperationAdmin(t.Context(), o.release("req", e2)) }()
		go func() { defer wg.Done(); <-start; _, xerr = o.h.s.Execute(t.Context(), ref(o.r), nil) }()
		close(start)
		wg.Wait()
		if errors.Is(xerr, opstore.ErrRunning) {
			t.Fatalf("round %d: the release turned a run away", i)
		}
		if errors.Is(rerr, opstore.ErrRunning) {
			continue // the run held the operation; nothing changed
		}
		if rerr != nil {
			t.Fatalf("round %d: %v", i, rerr)
		}
		n := o.h.exec.effects(o.r.OpID, "apply")
		if v := o.h.run(o.r); res.Outcome == opstore.OperationAdminApplied && (n != 0 || v.State != opstore.StateFailedDirty) {
			t.Fatalf("round %d: released, with %d runs and state %v", i, n, v.State)
		} else if res.Outcome == opstore.OperationAdminNotApplicable && v.State != opstore.StateCompleted {
			t.Fatalf("round %d: adopted first, but ended %v{%s}", i, v.State, v.Reason)
		}
	}
}

// A release never takes the operation's run marker, seen from inside its
// commit: a run that wants to start meanwhile would be turned away for good.
func TestStoppedRelease_NoRunMarker(t *testing.T) {
	o := newStoppedOp(t, stopCases()[5])
	// Reopen with a hook that reads the marker during a commit, which the
	// store makes under its lock.
	var watch, marked bool
	commits := 0
	base := o.h.opts
	o.h.opts = func(opts *opstore.Options) {
		base(opts)
		opts.Journal.Hooks.Crash = func(journal.Point) bool {
			if watch {
				commits++
				marked = marked || opstore.RunMarked(o.h.s, ref(o.r))
			}
			return false
		}
	}
	o.reboot(t)
	e2 := o.raise(t, 2)
	watch = true
	o.applied(t, o.release("req", e2))
	watch = false
	if commits == 0 || marked {
		t.Fatalf("%d points of the commit seen, run marker held: %v", commits, marked)
	}
}

// With the ledger gate, a release drops the request bytes the store holds for
// the parked operation and returns their budget at once, before any run of it.
func TestStoppedRelease_ReturnsRequestBudget(t *testing.T) {
	h := newHarness(t)
	h.opts = func(opts *opstore.Options) {
		opts.Fencing, opts.LedgerGate, opts.ParkedRequestBudget = true, true, 10
	}
	h.boot()
	if err := h.s.Enrol(t.Context(), opstore.Enrolment{HostID: "host-1", ID: h.enrol, ProviderUID: h.provider, InstallID: testInstall,
		StartEpoch: h.start, FenceFloor: testFloor}); err != nil {
		t.Fatal(err)
	}
	o := &stoppedOp{h: h, c: fencingAttest(t, h, nil)}
	o.e1 = o.raise(t, 1)
	o.r = withRequest(o.req(rid(), kCreate, 1, o.e1), make([]byte, 6))
	h.mustAccept(o.r)
	if _, err := h.s.Execute(t.Context(), ref(o.r), nil); !errors.Is(err, opstore.ErrAwaitingLedger) {
		t.Fatalf("setup: %v, want ErrAwaitingLedger", err)
	}
	e2 := o.raise(t, 2)
	next := o.req(rid(), kCreate, 1, e2)
	next.VMUID, next.RequestBytes = "vm-2", make([]byte, 6)
	if d := h.admit(next); !d.IsRefusal(opstore.RefusalLedgerBehind) {
		t.Fatalf("over the budget: %+v", d)
	}
	if b := h.s.Backlog(); b.ParkedRequestBytes != 6 {
		t.Fatalf("backlog before the release: %+v", b)
	}
	o.applied(t, o.release("req", e2))
	if b := h.s.Backlog(); b.ParkedRequestBytes != 0 {
		t.Fatalf("the request bytes stayed parked: %+v", b)
	}
	h.mustAccept(next)
}

// A step that still runs when the later epoch is activated: the release is
// refused while it runs. Then its last step ends the operation, or the next
// step does not start and the release goes through.
func TestStoppedRelease_RunningStep(t *testing.T) {
	for _, tc := range []struct {
		kind  providerv1.OperationKind
		first string
		end   opstore.OpState
	}{{kReconfig, "apply", opstore.StateCompleted}, {kCreate, "prepare", opstore.StateExecuting}} {
		t.Run(tc.kind.String(), func(t *testing.T) {
			o := newStoppedOp(t, stopCase{kind: tc.kind, state: opstore.StateAccepted})
			o.h.exec.block, o.h.exec.started = make(chan struct{}), make(chan struct{}, 1)
			done := make(chan error, 1)
			go func() { _, err := o.h.s.Execute(t.Context(), ref(o.r), nil); done <- err }()
			<-o.h.exec.started
			e2 := o.raise(t, 2)
			_, err := o.h.s.OperationAdmin(t.Context(), o.release("req", e2))
			close(o.h.exec.block)
			runErr := <-done
			if !errors.Is(err, opstore.ErrRunning) {
				t.Fatalf("release while a step runs: %v", err)
			}
			o.wantState(t, tc.end, "")
			if tc.end == opstore.StateCompleted {
				o.apply(t, o.release("req", e2), opstore.OperationAdminNotApplicable, opstore.StateCompleted, "")
				return
			}
			if !errors.Is(runErr, opstore.ErrAwaitingEpoch) {
				t.Fatalf("the next step: %v", runErr)
			}
			o.applied(t, o.release("req", e2))
			if n := o.h.exec.effects(o.r.OpID, "start"); n != 0 {
				t.Fatalf("the next step ran %d times", n)
			}
		})
	}
}

// A power cut around the release's one commit leaves the operation as it
// was, or released with its request journalled; the same request then
// completes or is answered as applied.
func TestStoppedRelease_Crash(t *testing.T) {
	for _, sc := range stopCases() {
		for _, pt := range []journal.Point{journal.PointAfterStoreCommit, journal.PointAfterAnchor} {
			t.Run(sc.name+"/"+string(pt), func(t *testing.T) {
				o := newStoppedOp(t, sc)
				e2 := o.raise(t, 2)
				before := o.effectsOf()
				o.h.crash = &journaltest.Crasher{Point: pt, N: 1}
				if _, err := o.h.s.OperationAdmin(t.Context(), o.release("req", e2)); err == nil || !o.h.crash.Fired() {
					t.Fatalf("the crash point did not fire: %v", err)
				}
				o.reboot(t)
				o.apply(t, o.release("req", e2), opstore.OperationAdminAlreadyApplied, opstore.StateFailedDirty, opstore.ReasonOperationRelease)
				o.h.run(o.r)
				if got := o.effectsOf(); !sameCounts(got, before) {
					t.Fatalf("effects %v, were %v", got, before)
				}
			})
		}
	}
	// A restart before the release: recovery may settle a once-only step in
	// doubt as unknown; both are released.
	for _, sc := range stopCases() {
		t.Run(sc.name+"/restart first", func(t *testing.T) {
			o := newStoppedOp(t, sc)
			o.raise(t, 2)
			o.reboot(t)
			before := o.effectsOf()
			o.applied(t, o.release("req", o.raise(t, 3)))
			o.h.run(o.r)
			if got := o.effectsOf(); !sameCounts(got, before) {
				t.Fatalf("effects %v, were %v", got, before)
			}
		})
	}
}

// A released operation may commit no storage effect any more, and its parked
// run is woken and its request bytes dropped.
func TestStoppedRelease_StorageAndParkedRun(t *testing.T) {
	o := newStoppedOp(t, stopCases()[6])
	runnable := func() bool {
		t.Helper()
		var ok bool
		if err := o.h.s.Journal().View(t.Context(), func(tx *journal.Tx) error {
			var err error
			ok, err = opstore.OpRunnableTx(tx, o.r.EnrolmentID, o.r.OpID)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return ok
	}
	if !runnable() {
		t.Fatal("an executing operation may commit")
	}
	e2 := o.raise(t, 2)
	wake := o.h.s.LedgerWake()
	o.applied(t, o.release("req", e2))
	if runnable() {
		t.Fatal("a released operation may still commit a storage effect")
	}
	select {
	case <-wake:
	default:
		t.Fatal("the parked runs were not woken")
	}
}
