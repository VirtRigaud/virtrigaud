package opstore_test

import (
	"context"
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal/journaltest"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
)

// TestStepCrashPoint_Names: the step-qualified name is the plain point, "@",
// the lower-case dashed kind, "/" and the step.
func TestStepCrashPoint_Names(t *testing.T) {
	for _, c := range []struct {
		p    journal.Point
		want string
	}{
		{opstore.PointAfterIntent, "after-intent@delete/kill"},
		{opstore.PointAfterWitness, "after-witness@delete/kill"},
		{opstore.PointAfterEffect, "after-effect@delete/kill"},
	} {
		if got := opstore.StepCrashPoint(c.p, kDelete, "kill"); string(got) != c.want {
			t.Errorf("got %q, want %q", got, c.want)
		}
	}
	if got := opstore.StepCrashPoint(opstore.PointAfterEffect, kPowerOn, "boot"); got != "after-effect@power-on/boot" {
		t.Errorf("got %q", got)
	}
}

// TestStepCrashPoints_Delete: a crash at a step-qualified point stops the
// store at exactly that step's boundary (before its effect, between witness
// and effect, or between effect and completion record), and recovery then
// leaves at most one effect per step.
func TestStepCrashPoints_Delete(t *testing.T) {
	cases := []crashCase{
		{name: "after intent of the irreversible stop step", kind: kDelete,
			point: opstore.StepCrashPoint(opstore.PointAfterIntent, kDelete, "stop"), n: 1,
			want: opstore.StateOutcomeUnknown, wantReason: opstore.ReasonGoalNotObserved},
		{name: "after effect of the irreversible stop step", kind: kDelete,
			point: opstore.StepCrashPoint(opstore.PointAfterEffect, kDelete, "stop"), n: 1,
			want: opstore.StateCompleted, wantEffects: 1},
		{name: "after witness of the once remove step", kind: kDelete,
			point: opstore.StepCrashPoint(opstore.PointAfterWitness, kDelete, "remove"), n: 1,
			want: opstore.StateOutcomeUnknown, wantReason: opstore.ReasonWitnessNoEffect},
		{name: "after effect of the once remove step", kind: kDelete,
			point: opstore.StepCrashPoint(opstore.PointAfterEffect, kDelete, "remove"), n: 1,
			want: opstore.StateCompleted, wantEffects: 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t)
			h.fresh()
			b := rid()
			h.do(h.req("vm", b, kCreate, 1))
			r := h.req("vm", b, c.kind, 2)
			h.crash = &journaltest.Crasher{Point: c.point, N: c.n}
			if d, err := h.s.Admit(context.Background(), r); err == nil && d.Outcome == opstore.OutcomeAccepted {
				if _, err = h.s.Execute(context.Background(), ref(r), nil); err == nil {
					t.Fatalf("no crash at %s", c.point)
				}
			}
			if !h.crash.Fired() {
				t.Fatalf("crash point %s never reached", c.point)
			}
			h.restart()
			checkAfterCrash(t, h, r, c)
		})
	}
}

// TestStepCrashPoint_OtherStepOrKindDoesNotFire: a point qualified for one
// kind or step never fires for another, and a plain hook is not advanced by
// the qualified points.
func TestStepCrashPoint_OtherStepOrKindDoesNotFire(t *testing.T) {
	h := newHarness(t)
	h.fresh()
	b := rid()
	h.crash = &journaltest.Crasher{Point: opstore.StepCrashPoint(opstore.PointAfterEffect, kDelete, "stop"), N: 1}
	h.do(h.req("vm", b, kCreate, 1))
	if h.crash.Fired() {
		t.Fatal("a delete-qualified point fired during a create")
	}
	h.crash = &journaltest.Crasher{Point: opstore.StepCrashPoint(opstore.PointAfterEffect, kDelete, "no-such-step"), N: 1}
	h.do(h.req("vm", b, kDelete, 2))
	if h.crash.Fired() {
		t.Fatal("a point qualified for another step fired")
	}
}
