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
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/go-logr/logr"

	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
)

// devJournalHooks returns the crash hook and the anchor rotation size of
// DevCrashEnv and DevAnchorRotateEnv, and runs point (Hooks.JournalPoint)
// at every journal crash point before the crash hook decides (development
// builds only).
//
// It refuses an unknown crash point name (a typo would otherwise arm
// nothing and the test would wait for a crash that never comes).
func devJournalHooks(log logr.Logger, point func(journal.Point)) (journal.Hooks, int64, error) {
	var hooks journal.Hooks
	kill := func(points []journal.Point) {
		log.Info("DEVELOPMENT: exiting at an armed crash point", "env", DevCrashEnv, "points", points)
		killProcess()
	}
	c := parseCrashSequence(os.Getenv(DevCrashEnv), nil)
	if c != nil {
		for _, p := range c.points {
			if err := validCrashPoint(p); err != nil {
				return journal.Hooks{}, 0, fmt.Errorf("%s: %w", DevCrashEnv, err)
			}
		}
		c.kill = func() { kill(c.points) }
		log.Info("development crash hook armed", "points", c.points)
		hooks.Crash = c.at
	}
	hooks.Crash = observePoints(point, hooks.Crash)
	var rotate int64
	if v := os.Getenv(DevAnchorRotateEnv); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n > 0 {
			rotate = n
		}
	}
	return hooks, rotate, nil
}

// DevCrashPointNames are the plain crash point names DevCrashEnv accepts: the
// journal's and the operation store's. The step points among them
// (DevCrashStepPoints) also take a step qualifier.
func DevCrashPointNames() []string {
	names := []string{
		string(journal.PointBeforeStoreCommit), string(journal.PointAfterStoreCommit), string(journal.PointAfterAnchor),
		string(journal.PointMidAnchorRotation),
		string(opstore.PointBeforeAccept), string(opstore.PointAfterIntent), string(opstore.PointAfterWitness),
		string(opstore.PointAfterEffect), string(opstore.PointAfterLastDone), string(opstore.PointAfterTerminal),
		string(opstore.PointMidCompaction), string(opstore.PointMidReenrolment), string(opstore.PointMidFreeze),
		string(opstore.PointMidDiscard), string(opstore.PointBeforeAdminQuarantine),
	}
	return names
}

// DevCrashStepPoints are the plain points that also exist step-qualified, as
// "<point>@<kind>/<step>" (opstore.StepCrashPoint): after the step's intent
// is durable, after a once step's witness is durable, and after the executor
// returned.
func DevCrashStepPoints() []string {
	return []string{string(opstore.PointAfterIntent), string(opstore.PointAfterWitness), string(opstore.PointAfterEffect)}
}

// validCrashPoint reports whether p names a crash point DevCrashEnv accepts:
// a plain name, or a step point with a non-empty "<kind>/<step>" qualifier.
func validCrashPoint(p journal.Point) error {
	name, qualifier, qualified := strings.Cut(string(p), opstore.StepPointSeparator)
	if !qualified {
		if !slices.Contains(DevCrashPointNames(), name) {
			return fmt.Errorf("unknown crash point %q (one of %s)", name, strings.Join(DevCrashPointNames(), ", "))
		}
		return nil
	}
	if !slices.Contains(DevCrashStepPoints(), name) {
		return fmt.Errorf("crash point %q cannot be step-qualified (only %s)", name, strings.Join(DevCrashStepPoints(), ", "))
	}
	kind, step, ok := strings.Cut(qualifier, "/")
	if !ok || kind == "" || step == "" || strings.Contains(step, "/") {
		return fmt.Errorf("crash point %q: the qualifier must be <kind>/<step>, for example %s%sdelete/kill", p, name,
			opstore.StepPointSeparator)
	}
	return nil
}

// killSelf kills the process as a crash would: no deferred call, no flush.
func killSelf() { _ = syscall.Kill(os.Getpid(), syscall.SIGKILL) }

// killProcess is what an armed crash point runs (tests replace it).
var killProcess = killSelf
