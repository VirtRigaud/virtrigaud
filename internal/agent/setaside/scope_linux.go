//go:build virtrigaud_dev && linux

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

package setaside

import (
	"errors"
	"fmt"
	"io/fs"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/cgroupfs"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/layout"
	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
)

// ScopeEmpty returns nil only when no process lives in the VM scope besides
// the scope's own anchor: no VM and no helper of one. open opens the root of
// the cgroup v2 tree (nil: the system's). Nothing but the cgroup tree is asked:
// on a host that was rebooted with a quarantined store, nothing has made the
// scope again, and that it is not there is then the evidence: a cgroup with a
// process in it, or below it, cannot be removed. Anything that cannot be read
// is an error, never "empty".
func ScopeEmpty(open func() (cgroupfs.Dir, error)) error {
	if open == nil {
		open = func() (cgroupfs.Dir, error) { return cgroupfs.Open(layout.CgroupRoot, cgroupfs.Options{}) }
	}
	err := scopeEmpty(open)
	if err != nil && guard.Off(guard.SetAsideScopeReadable) && !errors.Is(err, errScopeBusy) {
		return nil
	}
	return err
}

// errScopeBusy is wrapped by the refusal for a process in the VM scope.
var errScopeBusy = errors.New("the VM scope is not empty")

func scopeEmpty(open func() (cgroupfs.Dir, error)) error {
	unknown := func(err error) error { return fmt.Errorf("the VM scope cannot be read: %w", err) }
	d, err := open()
	if err != nil {
		return unknown(err)
	}
	for _, name := range []string{layout.SliceUnit, layout.ScopeUnit} {
		next, err := d.Open(name)
		_ = d.Close()
		if errors.Is(err, fs.ErrNotExist) {
			return nil // no scope: no process in it
		}
		if err != nil {
			return unknown(err)
		}
		d = next
	}
	defer func() { _ = d.Close() }()
	if _, err := cgroupfs.ReadEvents(d); err != nil {
		return unknown(err)
	}
	busy := func(where string) error {
		if guard.Off(guard.SetAsideScopeEmpty) {
			return nil
		}
		return fmt.Errorf("%w: a process lives in %s. Stop every VM first; a reboot of the host does it (%s)", errScopeBusy, where, Guide)
	}
	// The anchor process is alone in anchor/; the scope itself holds none.
	if err := noProcs(d, 0); err != nil {
		if errors.Is(err, errScopeBusy) {
			return busy(layout.ScopeUnit)
		}
		return unknown(err)
	}
	children, err := d.Children()
	if err != nil {
		return unknown(err)
	}
	for _, name := range children {
		err := childEmpty(d, name)
		if errors.Is(err, errScopeBusy) {
			return busy(layout.ScopeUnit + "/" + name)
		}
		if err != nil {
			return unknown(err)
		}
	}
	return nil
}

// childEmpty looks at one directory of the scope: the anchor's may hold the
// one anchor process, any other none, at any depth.
func childEmpty(scope cgroupfs.Dir, name string) error {
	c, err := scope.Open(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil // removed meanwhile: empty
	}
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	if name == layout.AnchorDir {
		below, err := c.Children()
		if err != nil {
			return err
		}
		if len(below) != 0 {
			return errScopeBusy
		}
		return noProcs(c, 1)
	}
	ev, err := cgroupfs.ReadEvents(c)
	if err != nil {
		return err
	}
	if ev.Populated {
		return errScopeBusy
	}
	return nil
}

// noProcs refuses more than limit processes directly in d.
func noProcs(d cgroupfs.Dir, limit int) error {
	procs, err := cgroupfs.ReadProcs(d)
	if err != nil {
		return err
	}
	if len(procs) > limit {
		return errScopeBusy
	}
	return nil
}
