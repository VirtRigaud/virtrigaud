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
	"sync"
	"testing"
	"time"

	"github.com/projectbeskar/virtrigaud/internal/agent/executor"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// errPoolNotReady is a storage step's refusal while its pool's recovery has
// not finished: definite, and not ready yet.
var errPoolNotReady = fmt.Errorf("storage step not performed: STORAGE_NOT_READY: %w: %w", executor.ErrNotPerformed,
	executor.ErrHostNotReady)

// notReadyDeletePlan is the Cloud Hypervisor executor's Delete: a stop, then
// two irreversible steps.
var notReadyDeletePlan = []executor.Step{{Name: "stop"}, {Name: "kill", Irreversible: true},
	{Name: "storage-delete", Irreversible: true}}

// notReadyHarness is a harness whose Delete has notReadyDeletePlan and
// which records the step trace.
type notReadyHarness struct {
	*harness
	mu     sync.Mutex
	events []opstore.StepEvent
}

func newNotReadyHarness(t *testing.T, attempts int) *notReadyHarness {
	t.Helper()
	h := &notReadyHarness{harness: newHarness(t)}
	h.exec.plans = map[providerv1.OperationKind][]executor.Step{kDelete: notReadyDeletePlan}
	h.exec.refuse, h.exec.refuseErr = map[string]int{}, errPoolNotReady
	h.opts = func(o *opstore.Options) {
		o.NotReadyAttempts = attempts
		o.InspectBackoff = time.Millisecond
		o.StepTrace = func(ev opstore.StepEvent) {
			h.mu.Lock()
			h.events = append(h.events, ev)
			h.mu.Unlock()
		}
	}
	h.fresh()
	return h
}

// starts returns, per retry number, how many times step was traced starting.
func (h *notReadyHarness) starts(step string) map[int]int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := map[int]int{}
	for _, ev := range h.events {
		if ev.Kind == kDelete && ev.Step == step && !ev.End && !ev.Inspection {
			n[ev.Retry]++
		}
	}
	return n
}

// deleteOf admits a Create of a new VM, runs it, and admits its Delete.
func (h *notReadyHarness) deleteOf() opstore.Request {
	h.t.Helper()
	b := rid()
	h.do(h.req("vm", b, kCreate, 1))
	r := h.req("vm", b, kDelete, 1)
	h.mustAccept(r)
	return r
}

// runAsRunner calls Execute as the runner does: again after every
// ErrAwaitingHost (without waiting), until the run ends. It returns the
// final view and the waits the store asked for.
func (h *notReadyHarness) runAsRunner(r opstore.Request) (opstore.OpView, []time.Duration) {
	h.t.Helper()
	var waits []time.Duration
	for range 1000 {
		v, err := h.s.Execute(context.Background(), ref(r), nil)
		if err == nil {
			return v, waits
		}
		after, ok := opstore.NotReadyAfter(err)
		if !ok || !errors.Is(err, opstore.ErrAwaitingHost) {
			h.t.Fatalf("execute: %v", err)
		}
		waits = append(waits, after)
	}
	h.t.Fatal("the run never ended")
	return opstore.OpView{}, nil
}

// stepRecord returns the stored record of step name of r.
func (h *notReadyHarness) stepRecord(r opstore.Request, name string) *pb.Step {
	h.t.Helper()
	steps, err := opstore.StepRecords(context.Background(), h.s, ref(r))
	if err != nil {
		h.t.Fatal(err)
	}
	for _, st := range steps {
		if st.GetName() == name {
			return st
		}
	}
	h.t.Fatalf("no step %s", name)
	return nil
}

// A Delete whose storage-delete is refused not ready after its kill (the
// pool's recovery has not finished after a power loss) runs the step again
// until the pool is ready and completes; it does not end
// FAILED_DIRTY{not_performed} with no new attempt. Each refusal ends the
// run (no runner held during the wait) with a doubling wait. Every step's
// effect happens once.
func TestExecute_DeleteStepRefusedNotReadyIsRunAgain(t *testing.T) {
	h := newNotReadyHarness(t, 0)
	r := h.deleteOf()
	h.exec.refuse["storage-delete"] = 5
	v, waits := h.runAsRunner(r)
	if v.State != opstore.StateCompleted {
		t.Fatalf("state %v{%s}, want completed", v.State, v.Reason)
	}
	want := []time.Duration{2 * time.Second, 4 * time.Second, 8 * time.Second, 15 * time.Second, 15 * time.Second}
	if fmt.Sprint(waits) != fmt.Sprint(want) {
		t.Fatalf("waits %v, want %v", waits, want)
	}
	if got := h.exec.refusals["storage-delete"]; got != 5 {
		t.Fatalf("%d refusals, want 5", got)
	}
	for _, st := range notReadyDeletePlan {
		if n := h.exec.runs[effKey(r.OpID, st.Name)]; n != 1 {
			t.Fatalf("step %s performed %d times, want 1", st.Name, n)
		}
	}
	got := h.starts("storage-delete")
	for i := 0; i <= 5; i++ {
		if got[i] != 1 {
			t.Fatalf("storage-delete starts by retry %v, want one each for 0..5", got)
		}
	}
	if got := h.starts("kill"); got[0] != 1 || len(got) != 1 {
		t.Fatalf("kill starts %v, want one first run", got)
	}
}

// A refusal is durable: the step is committed with its intent cleared and
// its refused runs counted, so a restart (a drain, a crash or a power cut)
// during the wait runs the step again once the pool is ready, instead of
// deciding the irreversible step by its goal (FAILED_DIRTY{goal_not_observed}
// with the binding still there). Each effect happens once.
func TestExecute_NotReadyRefusalSurvivesARestart(t *testing.T) {
	h := newNotReadyHarness(t, 0)
	r := h.deleteOf()
	h.exec.refuse["storage-delete"] = 1
	if _, err := h.s.Execute(context.Background(), ref(r), nil); !errors.Is(err, opstore.ErrAwaitingHost) {
		t.Fatalf("execute: %v, want ErrAwaitingHost", err)
	}
	if st := h.stepRecord(r, "storage-delete"); st.GetIntent() || st.GetNotReadyRuns() != 1 {
		t.Fatalf("refused step stored intent=%v runs=%d, want no intent and 1 run", st.GetIntent(), st.GetNotReadyRuns())
	}
	// The pool is ready after the restart; recovery resumes the Delete.
	h.restart()
	v, ok, err := h.s.Lookup(context.Background(), ref(r))
	if err != nil || !ok || v.State != opstore.StateCompleted {
		t.Fatalf("after the restart %v{%s} %v %v, want completed", v.State, v.Reason, ok, err)
	}
	for _, st := range notReadyDeletePlan {
		if n := h.exec.runs[effKey(r.OpID, st.Name)]; n != 1 {
			t.Fatalf("step %s performed %d times, want 1", st.Name, n)
		}
	}
	if got := h.starts("storage-delete"); got[0] != 1 || got[1] != 1 || len(got) != 2 {
		t.Fatalf("storage-delete starts %v, want the first run and one run again", got)
	}
}

// A Delete step still refused not ready when its runs run out ends
// OutcomeUnknown{step_not_ready}: the Delete keeps holding its VM for an
// operator's operation_release, never a terminal FAILED_DIRTY. The bound
// counts runs across restarts.
func TestExecute_DeleteStepNotReadyIsBoundedThenUnknown(t *testing.T) {
	h := newNotReadyHarness(t, 4)
	r := h.deleteOf()
	h.exec.refuse["storage-delete"] = 1 << 30
	if _, err := h.s.Execute(context.Background(), ref(r), nil); !errors.Is(err, opstore.ErrAwaitingHost) {
		t.Fatalf("execute: %v", err)
	}
	if _, err := h.s.Execute(context.Background(), ref(r), nil); !errors.Is(err, opstore.ErrAwaitingHost) {
		t.Fatalf("execute: %v", err)
	}
	// A restart in between does not reset the count. The harness's boot
	// runs every resumed operation once: the third refusal.
	_ = h.s.Close()
	h.mem.Crash()
	h.crash = nil
	s := h.open()
	if err := s.EstablishContinuity(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Recover(context.Background()); err != nil {
		t.Fatal(err)
	}
	v, waits := h.runAsRunner(r)
	if v.State != opstore.StateOutcomeUnknown || v.Reason != opstore.ReasonStepNotReady {
		t.Fatalf("state %v{%s}, want OutcomeUnknown{%s}", v.State, v.Reason, opstore.ReasonStepNotReady)
	}
	if got := h.exec.refusals["storage-delete"]; got != 4 || len(waits) != 1 {
		t.Fatalf("%d refused runs (%d after the restart), want 4 in all", got, len(waits)+1)
	}
	if h.exec.runs[effKey(r.OpID, "storage-delete")] != 0 {
		t.Fatal("a refused step had an effect")
	}
	if st := h.stepRecord(r, "storage-delete"); st.GetIntent() {
		t.Fatal("the refused step is recorded started")
	}
	// The VM is held: a further operation of it is refused.
	if d := h.admit(h.req("vm", r.BindingID, kPowerOff, 1)); d.Outcome == opstore.OutcomeAccepted {
		t.Fatal("an operation was admitted while the unknown Delete holds the VM")
	}
}

// A not-ready refusal that would not fail a Delete dirty is not run again,
// and the operation ends as before: a Delete's first (stop) step refused
// fails clean (the manager sends a new attempt), another kind fails as its
// own rule says, and a not-ready error that is not definite is in doubt and
// decided by inspection, never run again.
func TestExecute_NotReadyRunAgainOnlyForADirtyDelete(t *testing.T) {
	t.Run("delete before any irreversible step", func(t *testing.T) {
		h := newNotReadyHarness(t, 0)
		r := h.deleteOf()
		h.exec.refuse["stop"] = 1 << 30
		v := h.run(r)
		if v.State != opstore.StateFailedClean || v.Reason != opstore.ReasonNotPerformed {
			t.Fatalf("state %v{%s}, want FailedClean{not_performed}", v.State, v.Reason)
		}
		if got := h.exec.refusals["stop"]; got != 1 {
			t.Fatalf("%d runs, want 1", got)
		}
	})
	t.Run("another kind", func(t *testing.T) {
		h := newNotReadyHarness(t, 0)
		b := rid()
		h.do(h.req("vm", b, kCreate, 1))
		r := h.req("vm", b, kPowerOff, 1)
		h.mustAccept(r)
		h.exec.refuse["off"] = 1 << 30
		v := h.run(r)
		if v.State != opstore.StateFailedDirty || v.Reason != opstore.ReasonNotPerformed {
			t.Fatalf("state %v{%s}, want FailedDirty{not_performed}", v.State, v.Reason)
		}
		if got := h.exec.refusals["off"]; got != 1 {
			t.Fatalf("%d runs, want 1", got)
		}
	})
	t.Run("not definite", func(t *testing.T) {
		h := newNotReadyHarness(t, 0)
		r := h.deleteOf()
		h.exec.refuseErr = fmt.Errorf("pool: %w", executor.ErrHostNotReady)
		h.exec.refuse["storage-delete"] = 1 << 30
		v := h.run(r)
		if v.State == opstore.StateCompleted || v.Reason == opstore.ReasonStepNotReady {
			t.Fatalf("state %v{%s}: an in-doubt step was treated as not performed", v.State, v.Reason)
		}
		if got := h.exec.refusals["storage-delete"]; got != 1 {
			t.Fatalf("%d runs, want 1", got)
		}
	})
}

// The run again after a refusal starts the step afresh, under every check a
// step start has: an operation another writer moved on meanwhile runs
// nothing more, and a freeze in progress refuses the run (the store is not
// ready); no runner is held during the wait, so neither is blocked by it.
func TestExecute_NotReadyRunAgainRechecksTheOperation(t *testing.T) {
	t.Run("moved on", func(t *testing.T) {
		h := newNotReadyHarness(t, 0)
		r := h.deleteOf()
		h.exec.refuse["storage-delete"] = 1 << 30
		if _, err := h.s.Execute(context.Background(), ref(r), nil); !errors.Is(err, opstore.ErrAwaitingHost) {
			t.Fatalf("execute: %v", err)
		}
		if err := opstore.ForceOpState(context.Background(), h.s, ref(r), opstore.StateOutcomeUnknown,
			opstore.ReasonProviderChanged); err != nil {
			t.Fatal(err)
		}
		v := h.run(r)
		if v.State != opstore.StateOutcomeUnknown || v.Reason != opstore.ReasonProviderChanged {
			t.Fatalf("record %v{%s}, want the other writer's", v.State, v.Reason)
		}
		if got := h.exec.refusals["storage-delete"]; got != 1 {
			t.Fatalf("%d runs, want 1: a step ran again for an operation that moved on", got)
		}
	})
	t.Run("freezing", func(t *testing.T) {
		h := newNotReadyHarness(t, 0)
		r := h.deleteOf()
		h.exec.refuse["storage-delete"] = 1 << 30
		if _, err := h.s.Execute(context.Background(), ref(r), nil); !errors.Is(err, opstore.ErrAwaitingHost) {
			t.Fatalf("execute: %v", err)
		}
		opstore.SetFreezing(h.s, true)
		_, err := h.s.Execute(context.Background(), ref(r), nil)
		opstore.SetFreezing(h.s, false)
		if !errors.Is(err, opstore.ErrNotReady) {
			t.Fatalf("execute: %v, want ErrNotReady", err)
		}
		if got := h.exec.refusals["storage-delete"]; got != 1 {
			t.Fatalf("%d runs, want 1: a step ran again during a freeze", got)
		}
	})
}

// A re-enrolment while a refused Delete waits is not held up (no runner is
// held) and freezes the Delete OutcomeUnknown{provider_changed}, never
// Retired: its kill began (its intent and done stay recorded; only the
// refused step's intent is cleared), so its effect is on the host. The
// Delete is not run again afterwards.
func TestExecute_ReenrolWhileANotReadyDeleteWaits(t *testing.T) {
	h := newNotReadyHarness(t, 0)
	r := h.deleteOf()
	h.exec.refuse["storage-delete"] = 1 << 30
	if _, err := h.s.Execute(context.Background(), ref(r), nil); !errors.Is(err, opstore.ErrAwaitingHost) {
		t.Fatalf("execute: %v, want ErrAwaitingHost", err)
	}
	next := rid()
	if err := h.s.Reenrol(context.Background(), opstore.Enrolment{HostID: "host-1", ID: next, ProviderUID: h.provider,
		InstallID: rid(), StartEpoch: h.start + 1}); err != nil {
		t.Fatalf("re-enrol while the Delete waits: %v", err)
	}
	v, ok, err := h.s.Lookup(context.Background(), ref(r))
	if err != nil || !ok {
		t.Fatalf("lookup: %v %v", ok, err)
	}
	if v.State != opstore.StateOutcomeUnknown || v.Reason != opstore.ReasonProviderChanged {
		t.Fatalf("frozen as %v{%s}, want OutcomeUnknown{%s}", v.State, v.Reason, opstore.ReasonProviderChanged)
	}
	if _, err := h.s.Execute(context.Background(), ref(r), nil); err != nil {
		t.Fatalf("execute after the freeze: %v", err)
	}
	if got := h.exec.refusals["storage-delete"]; got != 1 {
		t.Fatalf("%d runs, want 1: the frozen Delete ran again", got)
	}
}

// The resumed Delete after a power loss on a slow host: the stop step's
// run fails in doubt because the VM scope is not verified yet, its
// inspection fails the same way and then reads the VM stopped, the kill
// runs (on verified evidence), and the storage-delete is refused not ready
// until the pool's recovery finishes. The Delete completes; nothing runs
// on unverified evidence and nothing has an effect twice.
func TestExecute_ResumedDeleteOnASlowHostCompletes(t *testing.T) {
	h := newNotReadyHarness(t, 0)
	r := h.deleteOf()
	h.exec.fail["stop"] = errors.New("vmmfence: no-VMM evidence unknown: the VM scope is not verified")
	h.exec.probeFailures, h.exec.probeErr = 2, errors.New("vmmfence: no-VMM evidence unknown: the VM scope is not verified")
	h.exec.present[effKey(r.OpID, "stop")] = true // the VM is found stopped once the scope is verified
	h.exec.refuse["storage-delete"] = 2
	v, _ := h.runAsRunner(r)
	if v.State != opstore.StateCompleted {
		t.Fatalf("state %v{%s}, want completed", v.State, v.Reason)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	var order []string
	for _, ev := range h.events {
		switch {
		case ev.Kind != kDelete:
		case ev.Inspection:
			order = append(order, ev.Step+":inspection:"+ev.Evidence)
		case !ev.End:
			order = append(order, fmt.Sprintf("%s:start:%d", ev.Step, ev.Retry))
		}
	}
	want := []string{"stop:start:0", "stop:inspection:present", "kill:start:0", "storage-delete:start:0",
		"storage-delete:start:1", "storage-delete:start:2"}
	if fmt.Sprint(order) != fmt.Sprint(want) {
		t.Fatalf("trace %v, want %v", order, want)
	}
	for _, st := range []string{"kill", "storage-delete"} {
		if n := h.exec.runs[effKey(r.OpID, st)]; n != 1 {
			t.Fatalf("step %s performed %d times, want 1", st, n)
		}
	}
}
