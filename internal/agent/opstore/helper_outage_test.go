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
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/agent/executor"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// errHelperGone is a call no host helper answered.
var errHelperGone = fmt.Errorf("scan: %w", executor.ErrHelperUnavailable)

// longOutage is more runs than any bound of the store.
const longOutage = 2 * opstore.DefaultNotReadyAttempts

// admitted returns an admitted operation of kind (on a VM that exists, unless
// it is a Create).
func admitted(h *harness, kind providerv1.OperationKind) opstore.Request {
	h.t.Helper()
	b := rid()
	if kind != kCreate {
		h.do(h.req("vm", b, kCreate, 1))
	}
	r := h.req("vm", b, kind, 1)
	h.mustAccept(r)
	return r
}

// waits drives r n times and fails unless each run waits for the host with
// the operation still executing.
func waits(h *harness, r opstore.Request, n int) {
	h.t.Helper()
	for range n {
		_, err := h.s.Execute(context.Background(), ref(r), nil)
		if after, ok := opstore.NotReadyAfter(err); !ok || after <= 0 || !errors.Is(err, opstore.ErrAwaitingHost) {
			h.t.Fatalf("execute: %v, want ErrAwaitingHost", err)
		}
		if v, _ := h.lookup(r); v.State != opstore.StateExecuting {
			h.t.Fatalf("state %v{%s}, want Executing", v.State, v.Reason)
		}
	}
}

// A step whose inspection no helper answers stays in doubt however long the
// outage lasts, and is then decided by its inspection, for every class of
// step. It is never run again: a run that failed for another reason may have
// had its effect.
func TestExecute_UnansweredInspectionWaits(t *testing.T) {
	for _, c := range []struct {
		name, step string
		kind       providerv1.OperationKind
		present    bool
		want       opstore.OpState
		reason     string
	}{
		{"idempotent, present", "apply", kReconfig, true, opstore.StateCompleted, ""},
		{"idempotent, absent", "apply", kReconfig, false, opstore.StateFailedClean, opstore.ReasonEffectError},
		{"irreversible, present", "off", kPowerOff, true, opstore.StateCompleted, ""},
		{"irreversible, absent", "off", kPowerOff, false, opstore.StateFailedDirty, opstore.ReasonGoalNotObserved},
		{"once, present", "power", kPowerOn, true, opstore.StateCompleted, ""},
		{"once, absent", "power", kPowerOn, false, opstore.StateOutcomeUnknown, opstore.ReasonEffectError},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t)
			h.fresh()
			r := admitted(h, c.kind)
			h.exec.fail[c.step] = errors.New("the answer was lost")
			h.exec.probe = errHelperGone
			waits(h, r, longOutage)
			if h.exec.probes != longOutage {
				t.Fatalf("%d probes, want one per run (%d)", h.exec.probes, longOutage)
			}
			h.exec.probe = nil
			h.exec.present[effKey(r.OpID, c.step)] = c.present
			v := h.run(r)
			if v.State != c.want || v.Reason != c.reason {
				t.Fatalf("state %v{%s}, want %v{%s}", v.State, v.Reason, c.want, c.reason)
			}
			if n := h.exec.effects(r.OpID, c.step); n != 0 {
				t.Fatalf("the step in doubt was run again (%d)", n)
			}
		})
	}
}

// A run that no helper answered: an idempotent step runs again once the
// helper is back, but never a storage preparation, a once-only or an
// irreversible one, which are inspected.
func TestExecute_UnansweredRun(t *testing.T) {
	for _, c := range []struct {
		name, step string
		kind       providerv1.OperationKind
		again      bool
	}{
		{"idempotent", "apply", kReconfig, true},
		{"irreversible", "off", kPowerOff, false},
		{"once", "power", kPowerOn, false},
		{"storage preparation", executor.StepPrepareStorage, kCreate, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t)
			if c.kind == kCreate {
				h.exec.plans = map[providerv1.OperationKind][]executor.Step{kCreate: {{Name: c.step}, {Name: "start", Once: true}}}
			}
			h.fresh()
			r := admitted(h, c.kind)
			h.exec.refuse, h.exec.refuseErr = map[string]int{c.step: 1}, errHelperGone
			h.exec.probe = errHelperGone
			waits(h, r, 1)
			h.exec.probe = nil
			v := h.run(r)
			want := 0
			if c.again {
				want = 1
			}
			if done := v.State == opstore.StateCompleted; done != c.again {
				t.Fatalf("state %v{%s}", v.State, v.Reason)
			}
			if n := h.exec.effects(r.OpID, c.step); n != want {
				t.Fatalf("%d runs with an effect, want %d", n, want)
			}
		})
	}
}

// A Delete's irreversible step refused, not performed, because the helper is
// down starts afresh for as long as it takes; the refusals are not counted
// against the bound of a step refused not ready, and a restart changes
// nothing. Every step has its effect once.
func TestExecute_IrreversibleStepWaitsForTheHelperUnbounded(t *testing.T) {
	h := newNotReadyHarness(t, 2)
	r := h.deleteOf()
	h.exec.refuseErr = fmt.Errorf("%w: %w", executor.ErrNotPerformed, errHelperGone)
	h.exec.refuse["kill"] = 1 << 30
	waits(h.harness, r, longOutage)
	if st := h.stepRecord(r, "kill"); st.GetIntent() || st.GetNotReadyRuns() != 0 {
		t.Fatalf("stored intent=%v runs=%d, want none", st.GetIntent(), st.GetNotReadyRuns())
	}
	h.exec.refuse["kill"] = 0 // the helper is back; recovery resumes the Delete
	h.restart()
	v := h.run(r)
	if v.State != opstore.StateCompleted {
		t.Fatalf("state %v{%s}, want completed", v.State, v.Reason)
	}
	for _, st := range notReadyDeletePlan {
		if n := h.exec.effects(r.OpID, st.Name); n != 1 {
			t.Fatalf("step %s performed %d times, want 1", st.Name, n)
		}
	}
}

// Another kind's step definitely not performed because the helper is down
// still fails clean at once: the manager sends a new attempt.
func TestExecute_NotPerformedWithoutTheHelperFailsClean(t *testing.T) {
	h := newHarness(t)
	h.fresh()
	r := admitted(h, kReconfig)
	h.exec.refuse = map[string]int{"apply": 1 << 30}
	h.exec.refuseErr = fmt.Errorf("%w: %w", executor.ErrNotPerformed, errHelperGone)
	if v := h.run(r); v.State != opstore.StateFailedClean || v.Reason != opstore.ReasonNotPerformed {
		t.Fatalf("state %v{%s}, want FailedClean{not_performed}", v.State, v.Reason)
	}
}

// An operation already recorded OutcomeUnknown stays so when its evidence can
// be read again, across a restart too: it runs nothing and holds its VM until
// an operator settles it.
func TestExecute_RecordedUnknownIsNotResumed(t *testing.T) {
	h := newHarness(t)
	h.opts = func(o *opstore.Options) { o.InspectAttempts = 1 }
	h.fresh()
	r := admitted(h, kReconfig)
	h.exec.fail["apply"] = errors.New("the answer was lost")
	h.exec.probe = errors.New("the VM scope is not verified")
	if v := h.run(r); v.State != opstore.StateOutcomeUnknown || v.Reason != opstore.ReasonProbeError {
		t.Fatalf("state %v{%s}", v.State, v.Reason)
	}
	h.exec.probe = nil
	h.restart()
	if v := h.run(r); v.State != opstore.StateOutcomeUnknown {
		t.Fatalf("state %v{%s}", v.State, v.Reason)
	}
	if n := h.exec.effects(r.OpID, "apply"); n != 0 {
		t.Fatalf("the step ran again (%d)", n)
	}
	if d := h.admit(h.req("vm", r.BindingID, kDelete, 1)); d.Outcome == opstore.OutcomeAccepted {
		t.Fatal("the VM is not held")
	}
}
