//go:build virtrigaud_dev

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

package daemon

import (
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"

	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// TestValidCrashPoint: every plain point and every step-qualified step point
// is accepted; a typo, a qualified non-step point and a malformed qualifier
// are refused (never silently armed).
func TestValidCrashPoint(t *testing.T) {
	for _, n := range DevCrashPointNames() {
		if err := validCrashPoint(journal.Point(n)); err != nil {
			t.Errorf("%s: %v", n, err)
		}
	}
	for _, n := range DevCrashStepPoints() {
		for _, q := range []string{"delete/kill", "delete/storage-delete", "delete/forget", "power-on/boot"} {
			if err := validCrashPoint(journal.Point(n + "@" + q)); err != nil {
				t.Errorf("%s@%s: %v", n, q, err)
			}
		}
	}
	for _, bad := range []string{"after-sent", "AFTER-EFFECT", "after-effect@", "after-effect@delete", "after-effect@/kill",
		"after-effect@delete/", "after-effect@delete/a/b", "before-accept@delete/kill", "after-anchor@delete/kill"} {
		if err := validCrashPoint(journal.Point(bad)); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}

// TestDevCrashStepPointsMatchTheStore: the qualified names the store reaches
// are accepted by the hook's validator.
func TestDevCrashStepPointsMatchTheStore(t *testing.T) {
	for _, p := range []journal.Point{opstore.PointAfterIntent, opstore.PointAfterWitness, opstore.PointAfterEffect} {
		q := opstore.StepCrashPoint(p, providerv1.OperationKind_OPERATION_KIND_DELETE, "forget")
		if err := validCrashPoint(q); err != nil {
			t.Errorf("%s: %v", q, err)
		}
	}
}

// TestDevJournalHooks_ExitsAtTheQualifiedPointWithALogLine: armed with a
// step-qualified point, the hook logs the distinctive line and kills the
// process at that point only; an unknown point refuses start.
func TestDevJournalHooks_ExitsAtTheQualifiedPointWithALogLine(t *testing.T) {
	var lines []string
	log := funcr.New(func(prefix, args string) { lines = append(lines, prefix+args) }, funcr.Options{})
	t.Setenv(DevCrashEnv, "after-effect@delete/forget")
	hooks, _, err := devJournalHooks(log, nil)
	if err != nil {
		t.Fatal(err)
	}
	if hooks.Crash == nil {
		t.Fatal("not armed")
	}
	kills := 0
	oldKill := killProcess
	killProcess = func() { kills++ }
	t.Cleanup(func() { killProcess = oldKill })
	// Unarmed points: no effect, no exit line.
	if hooks.Crash("after-effect") || hooks.Crash("after-effect@delete/kill") || hooks.Crash("after-intent@delete/forget") {
		t.Fatal("crashed at another point")
	}
	if kills != 0 || strings.Contains(strings.Join(lines, "\n"), "exiting at an armed crash point") {
		t.Fatalf("exit before the armed point: kills %d, log %v", kills, lines)
	}
	// The armed point: the log line, then the kill.
	if !hooks.Crash("after-effect@delete/forget") || kills != 1 {
		t.Fatalf("did not exit at the armed point (kills %d)", kills)
	}
	if !strings.Contains(strings.Join(lines, "\n"), "DEVELOPMENT: exiting at an armed crash point") {
		t.Fatalf("no distinctive log line: %v", lines)
	}

	t.Setenv(DevCrashEnv, "after-effect@delete")
	if _, _, err := devJournalHooks(logr.Discard(), nil); err == nil {
		t.Fatal("a malformed qualifier armed the hook")
	}
	t.Setenv(DevCrashEnv, "after-sent")
	if _, _, err := devJournalHooks(logr.Discard(), nil); err == nil {
		t.Fatal("an unknown point armed the hook")
	}
}
