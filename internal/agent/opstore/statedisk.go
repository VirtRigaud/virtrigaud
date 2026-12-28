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

package opstore

import (
	"errors"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
)

// The reserve of the state filesystem, the one that holds the state directory
// (the store file, the anchor log, the markers, the quarantine file and the
// witness files). A write that fails there quarantines the store for good, so
// new operations are refused while the free space is below the reserve, and
// what remains is left to the operations already accepted, a re-enrolment, a
// discard and the store's own records, which are never refused for it. It is
// a check, not a guarantee: another writer on the same filesystem can use the
// reserve up.
const (
	// DefaultStateDiskReserveBytes is the default free space below which new
	// operations are refused (RefusalStateDiskLow).
	DefaultStateDiskReserveBytes = 128 << 20
	// DefaultStateDiskReserveInodes is the default number of free inodes
	// below which new operations are refused. A witness file takes one per
	// once-only step.
	DefaultStateDiskReserveInodes = 16_384
	// MaxStateDiskReserve is the largest accepted reserve, of bytes and of
	// inodes, so that a multiple of it never overflows.
	MaxStateDiskReserve = 1 << 50
	// stateDiskResume is how many times the reserve must be free again
	// before new operations are accepted.
	stateDiskResume = 2
)

// ErrStateDiskLow is returned by RetireIfUnknown while admission refuses new
// operations for the state filesystem (RefusalStateDiskLow,
// RefusalStateDiskUnmeasured): nothing is written, and the retirement may pass
// once space is free again.
var ErrStateDiskLow = errors.New("the state filesystem is low on free space, or its free space cannot be measured")

// DiskSpace is one measurement of the state filesystem.
type DiskSpace struct {
	// FreeBytes is what an unprivileged user can still write: the blocks
	// reserved for root are not in it.
	FreeBytes uint64
	// TotalBytes is the filesystem's size.
	TotalBytes uint64
	// FreeInodes is the number of free inodes. It means nothing when
	// TotalInodes is 0.
	FreeInodes uint64
	// TotalInodes is the filesystem's number of inodes; 0 when it has no
	// fixed number (Btrfs), which is no limit.
	TotalInodes uint64
}

// StateDiskSource measures the state filesystem. It is called under the store
// lock, at each admission of a new operation: it must not call back into the
// store.
type StateDiskSource interface {
	StateDisk() (DiskSpace, error)
}

// StateDiskLevel is what admission makes of the state filesystem.
type StateDiskLevel int

// The levels.
const (
	// StateDiskOK: new operations are accepted.
	StateDiskOK StateDiskLevel = iota
	// StateDiskLow: new operations are refused (RefusalStateDiskLow).
	StateDiskLow
	// StateDiskUnmeasured: the last measurement failed; new operations are
	// refused (RefusalStateDiskUnmeasured) until one succeeds.
	StateDiskUnmeasured
)

// StateDiskState is a level with the measurement it was decided on, for
// Options.OnStateDisk.
type StateDiskState struct {
	// Level is the level.
	Level StateDiskLevel
	// Space is the measurement (the zero DiskSpace at StateDiskUnmeasured).
	Space DiskSpace
	// ReserveBytes and ReserveInodes are the store's reserve.
	ReserveBytes, ReserveInodes uint64
	// Err is why the measurement failed, at StateDiskUnmeasured.
	Err error
}

// stateDisk decides on the reserve. It is guarded by Store.mu.
type stateDisk struct {
	source                      StateDiskSource
	reserveBytes, reserveInodes uint64
	onChange                    func(StateDiskState)

	// bytesLow and inodesLow are kept apart: a filesystem short of one is
	// accepted again once that one is back at twice its reserve, whatever
	// the other, which was never low, is at. A failed measurement leaves
	// both as they were.
	bytesLow, inodesLow bool
	level               StateDiskLevel
}

// newStateDisk returns the check with o's source and reserve, or their
// defaults.
func newStateDisk(o Options) stateDisk {
	d := stateDisk{source: o.StateDisk, reserveBytes: DefaultStateDiskReserveBytes, reserveInodes: DefaultStateDiskReserveInodes,
		onChange: o.OnStateDisk}
	if d.source == nil {
		d.source = dirStateDisk(o.Journal.Dir)
	}
	if o.StateDiskReserveBytes > 0 {
		d.reserveBytes = uint64(min(o.StateDiskReserveBytes, MaxStateDiskReserve))
	}
	if o.StateDiskReserveInodes > 0 {
		d.reserveInodes = uint64(min(o.StateDiskReserveInodes, MaxStateDiskReserve))
	}
	return d
}

// belowReserve reports whether free is too little: below the reserve, or,
// once it was, below stateDiskResume times the reserve.
func belowReserve(free, reserve uint64, low bool) bool {
	if low && !guard.Off(guard.StateDiskHysteresis) {
		reserve *= stateDiskResume
	}
	return free < reserve
}

// measure measures the state filesystem, decides the level and calls onChange
// when it changed.
func (d *stateDisk) measure() StateDiskState {
	st := StateDiskState{ReserveBytes: d.reserveBytes, ReserveInodes: d.reserveInodes}
	if space, err := d.source.StateDisk(); err != nil {
		st.Level, st.Err = StateDiskUnmeasured, err
	} else {
		st.Space = space
		d.bytesLow = belowReserve(space.FreeBytes, d.reserveBytes, d.bytesLow)
		d.inodesLow = space.TotalInodes > 0 && belowReserve(space.FreeInodes, d.reserveInodes, d.inodesLow) &&
			!guard.Off(guard.StateDiskInodes)
		if d.bytesLow || d.inodesLow {
			st.Level = StateDiskLow
		}
	}
	if st.Level != d.level {
		d.level = st.Level
		if d.onChange != nil {
			d.onChange(st)
		}
	}
	return st
}

// stateDiskRefusalLocked measures the state filesystem and returns why it
// admits no new operation (RefusalNone when it does). s.mu is held.
func (s *Store) stateDiskRefusalLocked() Refusal {
	switch s.disk.measure().Level {
	case StateDiskLow:
		return RefusalStateDiskLow
	case StateDiskUnmeasured:
		if !guard.Off(guard.StateDiskUnmeasured) {
			return RefusalStateDiskUnmeasured
		}
	}
	return RefusalNone
}

// MeasureStateDisk measures the state filesystem as the admission of a new
// operation does, and returns what it decided: a state below the reserve
// counts for the next admission too. The agent calls it at start and for each
// signed host answer that reports the state filesystem.
func (s *Store) MeasureStateDisk() StateDiskState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.disk.measure()
}
