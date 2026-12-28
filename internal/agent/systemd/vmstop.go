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
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// VMShutdownUnit is the unit whose stop action stops the host's VMs when the
// host shuts down.
const VMShutdownUnit = "vrtg-vm-shutdown.service"

// The unit states ShutdownUnitArmed tells apart (systemd's LoadState and
// ActiveState).
const (
	loadLoaded     = "loaded"
	loadNotFound   = "not-found"
	activeActive   = "active"
	activeInactive = "inactive"
)

// UnitState is a unit's state as the service manager has it.
type UnitState struct {
	// Load is the LoadState: loaded, not-found, masked, ...
	Load string
	// Active is the ActiveState: active, inactive, failed, ...
	Active string
}

func (u UnitState) String() string { return u.Load + "/" + u.Active }

// gone reports whether the unit's file was taken away while the unit ran.
func (u UnitState) gone() bool { return u.Load == loadNotFound && u.Active != activeInactive }

// UnitReader reads a unit's state from the service manager.
type UnitReader interface {
	// UnitState returns the state of unit; a unit that does not exist is
	// not-found and inactive.
	UnitState(ctx context.Context, unit string) (UnitState, error)
}

var _ UnitReader = Systemctl{}

// UnitState implements UnitReader with systemctl show, which any user may run.
func (s Systemctl) UnitState(ctx context.Context, unit string) (UnitState, error) {
	out, err := exec.CommandContext(ctx, s.bin(), "show", "--property=LoadState,ActiveState", unit).Output() // #nosec G204 -- fixed binary, a unit name of ours
	if err != nil {
		return UnitState{}, fmt.Errorf("systemctl show %s: %w", unit, err)
	}
	var u UnitState
	for _, l := range strings.Split(string(out), "\n") {
		switch k, v, _ := strings.Cut(strings.TrimSpace(l), "="); k {
		case "LoadState":
			u.Load = v
		case "ActiveState":
			u.Active = v
		}
	}
	if u.Load == "" || u.Active == "" {
		return UnitState{}, fmt.Errorf("systemctl show %s: no LoadState and ActiveState in its output", unit)
	}
	return u, nil
}

// ErrShutdownUnit means that a shutdown of the host would not stop its VMs
// cleanly.
var ErrShutdownUnit = errors.New("a host shutdown would not stop the VMs cleanly")

// ShutdownUnitArmed returns nil when the shutdown unit is loaded and active, so
// that systemd runs its stop action when the host shuts down, and an error
// that says why otherwise. It does not look at what the stop action does: with
// no executor in the unit's flags it stops nothing.
//
// It asks the service manager, not the file system: the agent has its own
// mount namespace, which keeps a system extension that was unmerged from the
// host. The unmerge takes the unit files away, and the manager then says that
// the running units are not-found.
//
// A host that never had the shutdown unit (not-found and inactive) is not an
// error: it is not set up from the packaged units, and something else may stop
// its VMs. The agent's own unit tells it from a host that lost the units.
func ShutdownUnitArmed(ctx context.Context, r UnitReader) error {
	u, err := r.UnitState(ctx, VMShutdownUnit)
	if err != nil {
		return err
	}
	switch {
	case u.Load == loadLoaded && u.Active == activeActive:
		return nil
	case u.Load != loadNotFound || u.gone():
		return fmt.Errorf("%w: %s is %s, not %s/%s", ErrShutdownUnit, VMShutdownUnit, u, loadLoaded, activeActive)
	}
	a, err := r.UnitState(ctx, AgentUnit)
	if err != nil {
		return err
	}
	if a.gone() {
		return fmt.Errorf("%w: %s is %s and %s is %s", ErrShutdownUnit, VMShutdownUnit, u, AgentUnit, a)
	}
	return nil
}

// Bounds of one VMStopCheck.
const (
	// vmStopAttempts is how often the state is read while it is not good: a
	// daemon-reload, or the restart of a unit an operator stopped, passes.
	vmStopAttempts = 3
	vmStopPause    = 2 * time.Second
)

// VMStopCheck tells the host inventory whether the unit that stops the VMs at a
// host shutdown is loaded and active (ShutdownUnitArmed). Unlike ShutdownWatch, it fails closed: a
// state that cannot be read counts as no.
type VMStopCheck struct {
	r     UnitReader
	pause time.Duration
	// log receives the outcome when it changes: nil once it is good.
	log func(error)

	mu   sync.Mutex
	last string
}

// NewVMStopCheck returns a check that reads r and tells log when the outcome
// changes: nil is good, an error says why it is not.
func NewVMStopCheck(r UnitReader, log func(error)) *VMStopCheck {
	return &VMStopCheck{r: r, pause: vmStopPause, log: log}
}

// Armed reports whether the unit is loaded and active. It reads again
// while the answer is no, a few seconds at most.
func (c *VMStopCheck) Armed(ctx context.Context) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	var err error
	for i := range vmStopAttempts {
		if i > 0 {
			t := time.NewTimer(c.pause)
			select {
			case <-ctx.Done():
				t.Stop()
				return false
			case <-t.C:
			}
		}
		if err = c.read(ctx); err == nil {
			break
		}
	}
	if ctx.Err() != nil {
		return false
	}
	now := ""
	if err != nil {
		now = err.Error()
	}
	if now != c.last {
		c.last = now
		c.log(err)
	}
	return err == nil
}

func (c *VMStopCheck) read(ctx context.Context) error {
	rctx, cancel := context.WithTimeout(ctx, shutdownReadTimeout)
	defer cancel()
	return ShutdownUnitArmed(rctx, c.r)
}
