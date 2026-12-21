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
	"testing"

	"github.com/go-logr/logr"

	"github.com/projectbeskar/virtrigaud/internal/agent/config"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
)

// TestCrashSequence: the hook fires once, at the last point of the
// sequence, only after the earlier points were reached in order.
func TestCrashSequence(t *testing.T) {
	kills := 0
	c := parseCrashSequence(" before-accept , after-store-commit ", func() { kills++ })
	if c == nil || len(c.points) != 2 {
		t.Fatalf("parsed %+v", c)
	}
	for _, p := range []journal.Point{"after-store-commit", "after-anchor", "before-accept", "after-anchor"} {
		if c.at(p) {
			t.Fatalf("fired early at %s", p)
		}
	}
	if !c.at("after-store-commit") || kills != 1 {
		t.Fatalf("did not fire at the end of the sequence (kills %d)", kills)
	}
	if c.at("after-store-commit") || kills != 1 {
		t.Fatal("fired twice")
	}
	if parseCrashSequence("  ", nil) != nil || parseCrashSequence(",", nil) != nil {
		t.Fatal("an empty sequence arms a hook")
	}
}

// TestReleaseBuildRefusesTheCrashEnvironment: only a development build arms
// the crash hook; a release build refuses to start with either variable set
// and arms nothing.
func TestReleaseBuildRefusesTheCrashEnvironment(t *testing.T) {
	for _, env := range []struct{ name, value string }{{DevCrashEnv, "before-accept"}, {DevAnchorRotateEnv, "128"}} {
		t.Run(env.name, func(t *testing.T) {
			t.Setenv(env.name, env.value)
			hooks, rotate, err := devJournalHooks(logr.Discard(), nil)
			if config.DevBuild {
				if err != nil {
					t.Fatalf("a development build refused %s=%s: %v", env.name, env.value, err)
				}
				if env.name == DevCrashEnv && hooks.Crash == nil || env.name == DevAnchorRotateEnv && rotate != 128 {
					t.Fatalf("not armed: crash hook %v, rotation %d", hooks.Crash != nil, rotate)
				}
				return
			}
			if err == nil || hooks.Crash != nil || rotate != 0 {
				t.Fatalf("a release build must refuse %s and arm nothing: err %v, hook %v, rotation %d", env.name, err,
					hooks.Crash != nil, rotate)
			}
		})
	}
	// Unset: a release build arms nothing and refuses nothing.
	hooks, rotate, err := devJournalHooks(logr.Discard(), nil)
	if err != nil || hooks.Crash != nil || rotate != 0 {
		t.Fatalf("with nothing set: err %v, hook %v, rotation %d", err, hooks.Crash != nil, rotate)
	}
}

// TestJournalPointHook: in a development build the journal point hook sees
// every crash point and never crashes the store by itself, and the crash
// environment still decides; a release build ignores the hook.
func TestJournalPointHook(t *testing.T) {
	var seen []journal.Point
	point := func(p journal.Point) { seen = append(seen, p) }
	hooks, _, err := devJournalHooks(logr.Discard(), point)
	if err != nil {
		t.Fatal(err)
	}
	if !config.DevBuild {
		if hooks.Crash != nil {
			t.Fatal("a release build installed the journal point hook")
		}
		return
	}
	if hooks.Crash == nil {
		t.Fatal("the journal point hook is not installed")
	}
	for _, p := range []journal.Point{journal.PointBeforeStoreCommit, journal.PointAfterStoreCommit, journal.PointAfterAnchor} {
		if hooks.Crash(p) {
			t.Fatalf("the point hook alone crashed the store at %s", p)
		}
	}
	if len(seen) != 3 || seen[0] != journal.PointBeforeStoreCommit || seen[2] != journal.PointAfterAnchor {
		t.Fatalf("seen %v", seen)
	}

	kills := 0
	seen = nil
	crash := observePoints(point, parseCrashSequence("after-anchor", func() { kills++ }).at)
	if crash(journal.PointAfterStoreCommit) || !crash(journal.PointAfterAnchor) || kills != 1 || len(seen) != 2 {
		t.Fatalf("with a crash sequence: kills %d, seen %v", kills, seen)
	}
	if observePoints(nil, nil) != nil {
		t.Fatal("no point and no crash installs a hook")
	}
}
