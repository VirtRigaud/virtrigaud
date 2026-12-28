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

package daemon_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
)

const (
	stateDiskLowLog        = "is low on free space or inodes; new operations are refused"
	stateDiskUnmeasuredLog = "cannot be measured; new operations are refused"
	stateDiskSmallLog      = "is smaller than the operation store may need"
)

// fixedDisk is a state filesystem that never changes.
type fixedDisk struct {
	space opstore.DiskSpace
	err   error
}

func (d fixedDisk) StateDisk() (opstore.DiskSpace, error) { return d.space, d.err }

// TestAgentReportsItsStateDisk: the agent measures its state filesystem at
// start and logs once when it is low, cannot be measured, or is smaller than
// the store's size threshold plus twice the reserve (or has fewer inodes than
// twice the reserve). It starts all the same.
func TestAgentReportsItsStateDisk(t *testing.T) {
	const need = opstore.DefaultMaxStoreBytes + 2*opstore.DefaultStateDiskReserveBytes
	const free = uint64(4 * opstore.DefaultStateDiskReserveBytes)
	const inodes = uint64(2 * opstore.DefaultStateDiskReserveInodes)
	for _, tc := range []struct {
		name string
		disk fixedDisk
		want string
	}{
		{"large enough", fixedDisk{space: opstore.DiskSpace{FreeBytes: free, TotalBytes: need, FreeInodes: inodes, TotalInodes: inodes}}, ""},
		{"no inode limit", fixedDisk{space: opstore.DiskSpace{FreeBytes: free, TotalBytes: need}}, ""},
		{"too small", fixedDisk{space: opstore.DiskSpace{FreeBytes: free, TotalBytes: need - 1}}, stateDiskSmallLog},
		{"too few inodes", fixedDisk{space: opstore.DiskSpace{FreeBytes: free, TotalBytes: need, FreeInodes: inodes - 1, TotalInodes: inodes - 1}},
			stateDiskSmallLog},
		{"low", fixedDisk{space: opstore.DiskSpace{TotalBytes: need}}, stateDiskLowLog},
		{"not measured", fixedDisk{err: errors.New("statfs: input/output error")}, stateDiskUnmeasuredLog},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, _ := newFakeHost(t)
			h.stateDisk = tc.disk
			r, _ := h.run()
			if err := r.stop(); err != nil {
				t.Fatal(err)
			}
			text := h.logs.text()
			for _, line := range []string{stateDiskLowLog, stateDiskUnmeasuredLog, stateDiskSmallLog} {
				want := 0
				if line == tc.want {
					want = 1
				}
				if got := strings.Count(text, line); got != want {
					t.Errorf("%q logged %d times, want %d", line, got, want)
				}
			}
			if tc.disk.err != nil && !strings.Contains(text, tc.disk.err.Error()) {
				t.Error("the log does not name why the measurement failed")
			}
		})
	}
}

// TestAgentMeasuresItsStateDirectory: without an override the agent measures
// the real filesystem of its state directory against the configured reserve
// (nothing is filled: no filesystem has the largest reserve free).
func TestAgentMeasuresItsStateDirectory(t *testing.T) {
	h, _ := newFakeHost(t)
	h.realStateDisk = true
	h.cfg.StateDiskReserveBytes, h.cfg.StateDiskReserveInodes = opstore.MaxStateDiskReserve, 7
	r, _ := h.run()
	if err := r.stop(); err != nil {
		t.Fatal(err)
	}
	if text := h.logs.text(); !hasLine(text, stateDiskLowLog, `"reserveBytes"=1125899906842624`, `"reserveInodes"=7`) ||
		!strings.Contains(text, stateDiskSmallLog) {
		t.Fatalf("no low state filesystem in the log:\n%s", text)
	}
}
