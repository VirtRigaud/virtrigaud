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

package systemd

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeUnits is a service manager with some units; it answers steps, the last
// one from then on.
type fakeUnits struct {
	steps []map[string]UnitState
	err   error
	reads int
}

func (f *fakeUnits) UnitState(_ context.Context, unit string) (UnitState, error) {
	if unit == VMShutdownUnit {
		f.reads++
	}
	if f.err != nil {
		return UnitState{}, f.err
	}
	step := f.steps[min(max(f.reads-1, 0), len(f.steps)-1)]
	if u, ok := step[unit]; ok {
		return u, nil
	}
	return UnitState{Load: "not-found", Active: "inactive"}, nil
}

// The states a host can be in. After systemd-sysext unmerge the manager has
// lost the files of units that go on running.
func TestShutdownUnitArmed(t *testing.T) {
	st := func(shutdown, agent UnitState) map[string]UnitState {
		return map[string]UnitState{VMShutdownUnit: shutdown, AgentUnit: agent}
	}
	running := UnitState{"loaded", "active"}
	for name, tc := range map[string]struct {
		units map[string]UnitState
		ok    bool
	}{
		"installed and active":                   {st(running, running), true},
		"no packaged unit on the host":           {nil, true},
		"the agent under its unit, none other":   {map[string]UnitState{AgentUnit: running}, true},
		"unmerged":                               {st(UnitState{"not-found", "active"}, UnitState{"not-found", "active"}), false},
		"unmerged, the agent's unit still there": {st(UnitState{"not-found", "active"}, running), false},
		"unmerged after the unit was stopped":    {st(UnitState{"not-found", "inactive"}, UnitState{"not-found", "active"}), false},
		"unmerged, the agent reloading":          {st(UnitState{"not-found", "inactive"}, UnitState{"not-found", "reloading"}), false},
		"installed, never started":               {st(UnitState{"loaded", "inactive"}, running), false},
		"failed":                                 {st(UnitState{"loaded", "failed"}, running), false},
		"stopping":                               {st(UnitState{"loaded", "deactivating"}, running), false},
		"masked":                                 {st(UnitState{"masked", "inactive"}, running), false},
		"masked while active":                    {st(UnitState{"masked", "active"}, running), false},
	} {
		err := ShutdownUnitArmed(context.Background(), &fakeUnits{steps: []map[string]UnitState{tc.units}})
		if (err == nil) != tc.ok || (err != nil && !errors.Is(err, ErrShutdownUnit)) {
			t.Errorf("%s: %v", name, err)
		}
		// Only a unit that runs without its file says that files were lost.
		if lost := strings.HasPrefix(name, "unmerged"); errors.Is(err, ErrUnitsLost) != lost {
			t.Errorf("%s: units lost %v: %v", name, !lost, err)
		}
	}
	boom := errors.New("boom")
	if err := ShutdownUnitArmed(context.Background(), &fakeUnits{err: boom}); !errors.Is(err, boom) || errors.Is(err, ErrUnitsLost) {
		t.Errorf("an unreadable state: %v", err)
	}
}

// The check asks again before it says no, says no when it cannot read, and
// tells of a change once.
func TestVMStopCheck(t *testing.T) {
	good := map[string]UnitState{VMShutdownUnit: {"loaded", "active"}}
	bad := map[string]UnitState{VMShutdownUnit: {"loaded", "inactive"}}
	var logged []error
	check := func(f *fakeUnits) *VMStopCheck {
		logged = nil
		c := NewVMStopCheck(f, func(err error) { logged = append(logged, err) })
		c.pause = time.Millisecond
		return c
	}
	f := &fakeUnits{steps: []map[string]UnitState{good}}
	if c := check(f); !c.Armed(context.Background()) || f.reads != 1 || len(logged) != 0 {
		t.Errorf("a good host: %d reads, logged %v", f.reads, logged)
	}
	f = &fakeUnits{steps: []map[string]UnitState{bad, good}}
	if c := check(f); !c.Armed(context.Background()) || f.reads != 2 || len(logged) != 0 {
		t.Errorf("a passing state: %d reads, logged %v", f.reads, logged)
	}
	f = &fakeUnits{steps: []map[string]UnitState{bad}}
	c := check(f)
	for range 2 {
		if c.Armed(context.Background()) {
			t.Error("a host with an inactive unit is armed")
		}
	}
	if f.reads != 2*vmStopAttempts || len(logged) != 1 || !errors.Is(logged[0], ErrShutdownUnit) {
		t.Errorf("an inactive unit: %d reads, logged %v", f.reads, logged)
	}
	f.steps = []map[string]UnitState{good}
	if !c.Armed(context.Background()) || len(logged) != 2 || logged[1] != nil {
		t.Errorf("active again: logged %v", logged)
	}
	if check(&fakeUnits{err: errors.New("no bus")}).Armed(context.Background()) || len(logged) != 1 {
		t.Errorf("an unreadable state counts as armed, or is not logged: %v", logged)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if check(&fakeUnits{steps: []map[string]UnitState{bad}}).Armed(ctx) || len(logged) != 0 {
		t.Errorf("a stopping agent: logged %v", logged)
	}
}

// An answer that a unit's file is gone lasts as long as the check: the merge
// brings the file back, not the helper sockets. Every other no ends with its
// cause.
func TestVMStopCheckLatch(t *testing.T) {
	good := map[string]UnitState{VMShutdownUnit: {"loaded", "active"}, AgentUnit: {"loaded", "active"}}
	ctx := context.Background()
	for name, gone := range map[string]map[string]UnitState{
		"the shutdown unit":        {VMShutdownUnit: {"not-found", "active"}, AgentUnit: {"not-found", "active"}},
		"the agent's unit, active": {AgentUnit: {"not-found", "active"}},
	} {
		var logged []error
		f := &fakeUnits{steps: []map[string]UnitState{gone, good}}
		c := NewVMStopCheck(f, func(err error) { logged = append(logged, err) })
		c.pause = time.Millisecond
		for i := range 3 {
			if c.Armed(ctx) {
				t.Errorf("%s: call %d after the file was gone is armed", name, i+1)
			}
		}
		if len(logged) != 1 || !errors.Is(logged[0], ErrUnitsLost) || !mergeThenReadme(logged[0].Error()) {
			t.Errorf("%s: logged %v", name, logged)
		}
		// A restarted agent has a new check.
		if !NewVMStopCheck(f, func(error) {}).Armed(ctx) {
			t.Errorf("%s: a new check does not start clean", name)
		}
	}
	for name, f := range map[string]*fakeUnits{
		"an error":          {err: errors.New("timeout")},
		"an inactive unit":  {steps: []map[string]UnitState{{VMShutdownUnit: {"loaded", "inactive"}}}},
		"a masked unit":     {steps: []map[string]UnitState{{VMShutdownUnit: {"masked", "inactive"}}}},
		"a bad unit file":   {steps: []map[string]UnitState{{VMShutdownUnit: {"error", "active"}}}},
		"a deactivated one": {steps: []map[string]UnitState{{VMShutdownUnit: {"loaded", "deactivating"}}}},
	} {
		c := NewVMStopCheck(f, func(error) {})
		c.pause = time.Millisecond
		if c.Armed(ctx) {
			t.Errorf("%s is armed", name)
		}
		f.err, f.steps = nil, []map[string]UnitState{good}
		if !c.Armed(ctx) {
			t.Errorf("%s does not clear by itself", name)
		}
	}
}

// mergeThenReadme reports whether text tells to merge the image before it names
// the README, which is in the image.
func mergeThenReadme(text string) bool {
	merge, readme := strings.Index(text, "merge the image first"), strings.Index(text, "/usr/share/doc/virtrigaud-host-dev/README")
	return merge >= 0 && merge < readme
}

// Calls at the same time share the state (run with -race): once one of them
// saw the file gone, no later one is armed.
func TestVMStopCheckConcurrent(t *testing.T) {
	good := map[string]UnitState{VMShutdownUnit: {"loaded", "active"}}
	f := &fakeUnits{steps: []map[string]UnitState{good, good, {VMShutdownUnit: {"not-found", "active"}}, good}}
	var mu sync.Mutex
	armed, logged := 0, 0
	c := NewVMStopCheck(f, func(error) { logged++ })
	c.pause = time.Millisecond
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			if c.Armed(context.Background()) {
				mu.Lock()
				armed++
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if armed != 2 || logged != 1 || c.Armed(context.Background()) {
		t.Errorf("%d of 16 calls armed, logged %d times", armed, logged)
	}
}

// UnitState reads both properties whatever their order, and refuses an output
// without them.
func TestSystemctlUnitState(t *testing.T) {
	for name, tc := range map[string]struct {
		script string
		want   UnitState
		ok     bool
	}{
		"both":           {`[ "$*" = "show --property=LoadState,ActiveState x.service" ] && printf 'ActiveState=active\nLoadState=not-found\n'`, UnitState{"not-found", "active"}, true},
		"one":            {`echo ActiveState=active`, UnitState{}, false},
		"nothing":        {`:`, UnitState{}, false},
		"a failing call": {`printf 'ActiveState=active\nLoadState=loaded\n'; exit 1`, UnitState{}, false},
	} {
		bin := filepath.Join(t.TempDir(), "systemctl")
		if err := os.WriteFile(bin, []byte("#!/bin/sh\n"+tc.script+"\n"), 0o755); err != nil { // #nosec G306 -- a test's stub
			t.Fatal(err)
		}
		got, err := Systemctl{Path: bin}.UnitState(context.Background(), "x.service")
		if got != tc.want || (err == nil) != tc.ok {
			t.Errorf("%s: %v, %v", name, got, err)
		}
	}
}
