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

// notReadyHarness is a harness whose Delete has notReadyDeletePlan, whose
// runs again of a step refused not ready wait briefly, and which records the
// step trace.
type notReadyHarness struct {
	*harness
	mu     sync.Mutex
	events []opstore.StepEvent
}

func newNotReadyHarness(t *testing.T, backoff, budget time.Duration, attempts int) *notReadyHarness {
	t.Helper()
	h := &notReadyHarness{harness: newHarness(t)}
	h.exec.plans = map[providerv1.OperationKind][]executor.Step{kDelete: notReadyDeletePlan}
	h.exec.refuse, h.exec.refuseErr = map[string]int{}, errPoolNotReady
	h.opts = func(o *opstore.Options) {
		o.NotReadyBackoff = backoff
		o.NotReadyBudget = budget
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
		if ev.Step == step && !ev.End && !ev.Inspection {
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

// A Delete whose storage-delete is refused not ready after its kill (the
// pool's recovery has not finished after a power loss) runs the step again
// until the pool is ready and completes; it does not end
// FAILED_DIRTY{not_performed} with no new attempt. Every step's effect
// happens once.
func TestExecute_DeleteStepRefusedNotReadyIsRunAgain(t *testing.T) {
	h := newNotReadyHarness(t, time.Millisecond, 10*time.Second, 0)
	r := h.deleteOf()
	h.exec.refuse["storage-delete"] = 3
	v := h.run(r)
	if v.State != opstore.StateCompleted {
		t.Fatalf("state %v{%s}, want completed", v.State, v.Reason)
	}
	if got := h.exec.refusals["storage-delete"]; got != 3 {
		t.Fatalf("%d refusals, want 3", got)
	}
	for _, st := range notReadyDeletePlan {
		if n := h.exec.runs[effKey(r.OpID, st.Name)]; n != 1 {
			t.Fatalf("step %s performed %d times, want 1", st.Name, n)
		}
	}
	got := h.starts("storage-delete")
	if got[0] != 1 || got[1] != 1 || got[2] != 1 || got[3] != 1 || len(got) != 4 {
		t.Fatalf("storage-delete starts by retry %v, want one first run and runs again 1..3", got)
	}
	if got := h.starts("kill"); got[0] != 1 || len(got) != 1 {
		t.Fatalf("kill starts %v, want one first run", got)
	}
}

// The resumed Delete after a power loss on a slow host: the stop step's
// run fails in doubt because the VM scope is not verified yet, its
// inspection fails the same way and then reads the VM stopped, the kill
// runs (on verified evidence), and the storage-delete is refused not ready
// until the pool's recovery finishes. The Delete completes; nothing runs
// on unverified evidence and nothing has an effect twice.
func TestExecute_ResumedDeleteOnASlowHostCompletes(t *testing.T) {
	h := newNotReadyHarness(t, time.Millisecond, 10*time.Second, 0)
	r := h.deleteOf()
	h.exec.fail["stop"] = errors.New("vmmfence: no-VMM evidence unknown: the VM scope is not verified")
	h.exec.probeFailures, h.exec.probeErr = 2, errors.New("vmmfence: no-VMM evidence unknown: the VM scope is not verified")
	h.exec.present[effKey(r.OpID, "stop")] = true // the VM is found stopped once the scope is verified
	h.exec.refuse["storage-delete"] = 2
	v := h.run(r)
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

// A Delete step still refused not ready when its runs again run out ends
// OutcomeUnknown{step_not_ready}: the Delete keeps holding its VM for an
// operator's operation_release or operation_reinspect, never a terminal
// FAILED_DIRTY. The bound is the budget and the attempt cap.
func TestExecute_DeleteStepNotReadyIsBoundedThenUnknown(t *testing.T) {
	t.Run("budget", func(t *testing.T) {
		h := newNotReadyHarness(t, time.Millisecond, 100*time.Millisecond, 1000)
		r := h.deleteOf()
		h.exec.refuse["storage-delete"] = 1 << 30
		v := h.run(r)
		if v.State != opstore.StateOutcomeUnknown || v.Reason != opstore.ReasonStepNotReady {
			t.Fatalf("state %v{%s}, want OutcomeUnknown{%s}", v.State, v.Reason, opstore.ReasonStepNotReady)
		}
		if h.exec.refusals["storage-delete"] < 2 {
			t.Fatalf("%d refusals, want the step run again", h.exec.refusals["storage-delete"])
		}
		if h.exec.runs[effKey(r.OpID, "storage-delete")] != 0 {
			t.Fatal("a refused step had an effect")
		}
		// The VM is held: a further operation of it is refused busy.
		if d := h.admit(h.req("vm", r.BindingID, kPowerOff, 1)); d.Outcome == opstore.OutcomeAccepted {
			t.Fatal("an operation was admitted while the unknown Delete holds the VM")
		}
	})
	t.Run("attempts", func(t *testing.T) {
		h := newNotReadyHarness(t, time.Millisecond, time.Minute, 4)
		r := h.deleteOf()
		h.exec.refuse["storage-delete"] = 1 << 30
		v := h.run(r)
		if v.State != opstore.StateOutcomeUnknown || v.Reason != opstore.ReasonStepNotReady {
			t.Fatalf("state %v{%s}", v.State, v.Reason)
		}
		if got := h.exec.refusals["storage-delete"]; got != 4 {
			t.Fatalf("%d runs, want 4", got)
		}
	})
}

// A not-ready refusal that would not fail a Delete dirty is not run again,
// and the operation ends as before: a Delete's first (stop) step refused
// fails clean (the manager sends a new attempt), another kind fails as its
// own rule says, and a not-ready error that is not definite is in doubt and
// decided by inspection, never run again.
func TestExecute_NotReadyRunAgainOnlyForADirtyDelete(t *testing.T) {
	t.Run("delete before any irreversible step", func(t *testing.T) {
		h := newNotReadyHarness(t, time.Millisecond, 10*time.Second, 0)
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
		h := newNotReadyHarness(t, time.Millisecond, 10*time.Second, 0)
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
		h := newNotReadyHarness(t, time.Millisecond, 10*time.Second, 0)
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

// Before each run again the store reads the Delete afresh: one that another
// writer moved on, or a freeze in progress, runs nothing more, and the run
// ends with an error that leaves the step to the runner or recovery.
func TestExecute_NotReadyRunAgainRechecksTheOperation(t *testing.T) {
	t.Run("moved on", func(t *testing.T) {
		h := newNotReadyHarness(t, time.Millisecond, 10*time.Second, 0)
		r := h.deleteOf()
		h.exec.refuse["storage-delete"] = 1 << 30
		h.exec.refuseHook = func(_ string, n int) {
			if n == 1 {
				if err := opstore.ForceOpState(context.Background(), h.s, ref(r), opstore.StateOutcomeUnknown,
					opstore.ReasonProviderChanged); err != nil {
					t.Error(err)
				}
			}
		}
		_, err := h.s.Execute(context.Background(), ref(r), nil)
		if !errors.Is(err, opstore.ErrConcurrentChange) {
			t.Fatalf("execute: %v, want ErrConcurrentChange", err)
		}
		if got := h.exec.refusals["storage-delete"]; got != 1 {
			t.Fatalf("%d runs, want 1: a step ran again for an operation that moved on", got)
		}
		v, ok, err := h.s.Lookup(context.Background(), ref(r))
		if err != nil || !ok || v.State != opstore.StateOutcomeUnknown || v.Reason != opstore.ReasonProviderChanged {
			t.Fatalf("record %v{%s} %v %v, want the other writer's", v.State, v.Reason, ok, err)
		}
	})
	t.Run("freezing", func(t *testing.T) {
		h := newNotReadyHarness(t, time.Millisecond, 10*time.Second, 0)
		r := h.deleteOf()
		h.exec.refuse["storage-delete"] = 1 << 30
		h.exec.refuseHook = func(_ string, n int) {
			if n == 1 {
				opstore.SetFreezing(h.s, true)
			}
		}
		_, err := h.s.Execute(context.Background(), ref(r), nil)
		opstore.SetFreezing(h.s, false)
		if !errors.Is(err, opstore.ErrNotReady) {
			t.Fatalf("execute: %v, want ErrNotReady", err)
		}
		if got := h.exec.refusals["storage-delete"]; got != 1 {
			t.Fatalf("%d runs, want 1: a step ran again during a freeze", got)
		}
		v, _, _ := h.s.Lookup(context.Background(), ref(r))
		if v.State != opstore.StateExecuting {
			t.Fatalf("state %v, want executing (left to recovery)", v.State)
		}
	})
}

// Cancelling the context ends the wait between runs at once: nothing is
// committed and the step stays to recovery (which decides an irreversible
// step by its goal only and never runs it again).
func TestExecute_NotReadyRunAgainStopsOnContextCancel(t *testing.T) {
	h := newNotReadyHarness(t, time.Hour, 2*time.Hour, 0)
	r := h.deleteOf()
	h.exec.refuse["storage-delete"] = 1 << 30
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	start := time.Now()
	_, err := h.s.Execute(ctx, ref(r), nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("execute: %v, want context canceled", err)
	}
	if time.Since(start) > 10*time.Second {
		t.Fatal("cancel did not end the wait")
	}
	v, _, _ := h.s.Lookup(context.Background(), ref(r))
	if v.State != opstore.StateExecuting {
		t.Fatalf("state %v, want executing", v.State)
	}
}
