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
		o.InspectBackoff = time.Millisecond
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
		o.StepDeadlines = map[providerv1.OperationKind]time.Duration{kReconfig: 20 * time.Millisecond}
		o.InspectBackoff = time.Minute
		o.InspectBudget = time.Hour
	}
	h.fresh()
	b := rid()
	h.do(h.req("vm", b, kCreate, 1))
	r := h.req("vm", b, kReconfig, 1)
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
	if v, _ := h.lookup(r); v.State == opstore.StateOutcomeUnknown {
		t.Fatalf("cancelled operation recorded %v{%s}", v.State, v.Reason)
	}
}
