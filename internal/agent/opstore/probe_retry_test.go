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
	"testing"
	"time"

	"github.com/projectbeskar/virtrigaud/internal/agent/journal/journaltest"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// probeRetryHarness is a harness whose step deadline for kind is short and
// whose probe retry waits are short.
func probeRetryHarness(t *testing.T, kind providerv1.OperationKind, attempts int) *harness {
	t.Helper()
	h := newHarness(t)
	h.opts = func(o *opstore.Options) {
		o.StepDeadlines = map[providerv1.OperationKind]time.Duration{kind: 20 * time.Millisecond}
		o.InspectAttempts = attempts
		o.InspectBudget = 5 * time.Second
	}
	h.fresh()
	return h
}

// A probe that fails transiently and then answers decides the step by its
// answer, not OutcomeUnknown.
func TestExecute_TransientProbeErrorIsRetried(t *testing.T) {
	cases := []struct {
		name    string
		present bool
		want    opstore.OpState
		reason  string
	}{
		{name: "effect present", present: true, want: opstore.StateCompleted},
		{name: "effect absent", want: opstore.StateFailedClean, reason: opstore.ReasonStepDeadline},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := probeRetryHarness(t, kReconfig, 5)
			b := rid()
			h.do(h.req("vm", b, kCreate, 1))
			r := h.req("vm", b, kReconfig, 1)
			h.mustAccept(r)
			h.exec.block = make(chan struct{})
			h.exec.probeFailures, h.exec.probeErr = 2, errors.New("VM scope not verified")
			if c.present {
				h.exec.present[effKey(r.OpID, "apply")] = true
			}
			v := h.run(r)
			if v.State != c.want || v.Reason != c.reason {
				t.Fatalf("state %v{%s}, want %v{%s}", v.State, v.Reason, c.want, c.reason)
			}
			if h.exec.probes != 3 {
				t.Fatalf("%d probes, want 3", h.exec.probes)
			}
		})
	}
}

// A probe that keeps failing is tried a bounded number of times, then the
// operation is OutcomeUnknown{probe_error}.
func TestExecute_PersistentProbeErrorIsBoundedThenUnknown(t *testing.T) {
	h := probeRetryHarness(t, kReconfig, 4)
	b := rid()
	h.do(h.req("vm", b, kCreate, 1))
	r := h.req("vm", b, kReconfig, 1)
	h.mustAccept(r)
	h.exec.block = make(chan struct{})
	h.exec.probe = errors.New("VM scope not verified")
	v := h.run(r)
	if v.State != opstore.StateOutcomeUnknown || v.Reason != opstore.ReasonProbeError {
		t.Fatalf("state %v{%s}", v.State, v.Reason)
	}
	if h.exec.probes != 4 {
		t.Fatalf("%d probes, want 4", h.exec.probes)
	}
}

// A probe that returns no error is conclusive and is never retried: an
// indeterminate answer keeps its reason.
func TestExecute_ConclusiveProbeIsNotRetried(t *testing.T) {
	h := probeRetryHarness(t, kPowerOn, 5)
	b := rid()
	h.do(h.req("vm", b, kCreate, 1))
	r := h.req("vm", b, kPowerOn, 1)
	h.mustAccept(r)
	h.exec.block = make(chan struct{})
	v := h.run(r)
	if v.State != opstore.StateOutcomeUnknown || v.Reason != opstore.ReasonStepDeadline {
		t.Fatalf("state %v{%s}", v.State, v.Reason)
	}
	if h.exec.probes != 1 {
		t.Fatalf("%d probes, want 1", h.exec.probes)
	}
}

// Cancelling the context ends the retry wait at once: the operation is left
// in doubt for recovery, not recorded OutcomeUnknown.
func TestExecute_ProbeRetryStopsOnContextCancel(t *testing.T) {
	h := newHarness(t)
	h.opts = func(o *opstore.Options) {
		o.StepDeadlines = map[providerv1.OperationKind]time.Duration{kPowerOff: 20 * time.Millisecond}
		o.InspectBackoff = time.Minute
		o.InspectBudget = time.Hour
	}
	h.fresh()
	b := rid()
	h.do(h.req("vm", b, kCreate, 1))
	r := h.req("vm", b, kPowerOff, 1)
	h.mustAccept(r)
	h.exec.block = make(chan struct{})
	h.exec.probe = errors.New("VM scope not verified")
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(200*time.Millisecond, cancel)
	start := time.Now()
	_, err := h.s.Execute(ctx, ref(r), nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("execute: %v, want context canceled", err)
	}
	if time.Since(start) > 10*time.Second {
		t.Fatal("cancel did not end the retry wait")
	}
	v, _ := h.lookup(r)
	if v.State != opstore.StateExecuting {
		t.Fatalf("cancelled operation recorded %v{%s}, want Executing", v.State, v.Reason)
	}
	if !v.Irrev {
		t.Fatal("the step's intent was not kept")
	}
}

// An irreversible step is decided by its goal check, which is retried too.
func TestExecute_TransientGoalErrorIsRetried(t *testing.T) {
	h := probeRetryHarness(t, kPowerOff, 5)
	b := rid()
	h.do(h.req("vm", b, kCreate, 1))
	r := h.req("vm", b, kPowerOff, 1)
	h.mustAccept(r)
	h.exec.block = make(chan struct{})
	h.exec.probeFailures, h.exec.probeErr = 2, errors.New("VM scope not verified")
	v := h.run(r)
	if v.State != opstore.StateFailedDirty || v.Reason != opstore.ReasonStepDeadline {
		t.Fatalf("state %v{%s}", v.State, v.Reason)
	}
	if h.exec.probes != 3 {
		t.Fatalf("%d probes, want 3", h.exec.probes)
	}
}

// The budget, not the attempt cap, ends the retries of a probe that keeps
// failing.
func TestExecute_ProbeRetryBudgetExpiry(t *testing.T) {
	h := newHarness(t)
	h.opts = func(o *opstore.Options) {
		o.StepDeadlines = map[providerv1.OperationKind]time.Duration{kReconfig: 20 * time.Millisecond}
		o.InspectAttempts = 100000
		o.InspectBackoff = 10 * time.Millisecond
		o.InspectBudget = 150 * time.Millisecond
	}
	h.fresh()
	b := rid()
	h.do(h.req("vm", b, kCreate, 1))
	r := h.req("vm", b, kReconfig, 1)
	h.mustAccept(r)
	h.exec.block = make(chan struct{})
	h.exec.probe = errors.New("VM scope not verified")
	v := h.run(r)
	if v.State != opstore.StateOutcomeUnknown || v.Reason != opstore.ReasonProbeError {
		t.Fatalf("state %v{%s}", v.State, v.Reason)
	}
	if h.exec.probes < 2 || h.exec.probes >= 100000 {
		t.Fatalf("%d probes", h.exec.probes)
	}
}

// A probe that notices its context ended but returns no error is not
// evidence: the budget's end makes it a probe error.
func TestExecute_ProbeThatEndsWithItsContextIsAnError(t *testing.T) {
	h := newHarness(t)
	h.opts = func(o *opstore.Options) {
		o.StepDeadlines = map[providerv1.OperationKind]time.Duration{kReconfig: 20 * time.Millisecond}
		o.InspectAttempts = 2
		o.InspectBudget = 100 * time.Millisecond
	}
	h.fresh()
	b := rid()
	h.do(h.req("vm", b, kCreate, 1))
	r := h.req("vm", b, kReconfig, 1)
	h.mustAccept(r)
	h.exec.block = make(chan struct{})
	h.exec.probeHang = 1
	v := h.run(r)
	if v.State != opstore.StateOutcomeUnknown || v.Reason != opstore.ReasonProbeError {
		t.Fatalf("state %v{%s}, want OutcomeUnknown{probe_error} and not a clean failure", v.State, v.Reason)
	}
}

// Restart recovery probes once; a transient error leaves the step in doubt
// and the run's retry decides it.
func TestRecover_TransientProbeErrorIsLeftToTheRun(t *testing.T) {
	h := newHarness(t)
	h.fresh()
	r := h.req("vm", rid(), kCreate, 1)
	h.mustAccept(r)
	h.crash = &journaltest.Crasher{Point: opstore.PointAfterEffect, N: 2}
	_, _ = h.s.Execute(context.Background(), ref(r), nil)
	// One failure for recovery's single probe, one for the run's first try.
	h.exec.probeFailures, h.exec.probeErr = 2, errors.New("VM scope not verified")
	refs := h.restart()
	if len(refs) != 1 {
		t.Fatalf("%d runnable operations, want 1", len(refs))
	}
	v, _ := h.lookup(r)
	if v.State != opstore.StateCompleted {
		t.Fatalf("op %v{%s}", v.State, v.Reason)
	}
}

// Cancelling Recover returns the error and records nothing about the
// operation in doubt.
func TestRecover_CancelLeavesTheOperationInDoubt(t *testing.T) {
	h := newHarness(t)
	h.fresh()
	r := h.req("vm", rid(), kCreate, 1)
	h.mustAccept(r)
	h.crash = &journaltest.Crasher{Point: opstore.PointAfterEffect, N: 2}
	_, _ = h.s.Execute(context.Background(), ref(r), nil)
	_ = h.s.Close()
	h.mem.Crash()
	h.crash = nil
	h.exec.probeHang = 2
	s := h.open()
	if err := s.EstablishContinuity(context.Background()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	if _, err := s.Recover(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("recover: %v, want context canceled", err)
	}
	h.exec.probeHang = 0
	v, _ := h.lookup(r)
	if v.State == opstore.StateOutcomeUnknown {
		t.Fatalf("op recorded %v{%s}", v.State, v.Reason)
	}
}
