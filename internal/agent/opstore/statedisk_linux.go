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
	"fmt"
	"math"
	"math/bits"
	"syscall"
)

// dirStateDisk measures the filesystem that holds a directory, with statfs.
type dirStateDisk string

// StateDisk implements StateDiskSource.
func (d dirStateDisk) StateDisk() (DiskSpace, error) {
	var st syscall.Statfs_t
	for {
		err := syscall.Statfs(string(d), &st)
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if err != nil {
			return DiskSpace{}, fmt.Errorf("statfs of the state directory: %w", err)
		}
		return diskSpaceOf(&st)
	}
}

// diskSpaceOf reads a statfs answer: blocks are counted in fragments, and in
// the block size where the filesystem reports no fragment size. A filesystem
// that reports no size at all cannot be measured.
func diskSpaceOf(st *syscall.Statfs_t) (DiskSpace, error) {
	unit := int64(st.Frsize) //nolint:unconvert // int32 or int64 depending on the architecture
	if unit <= 0 {
		unit = int64(st.Bsize) //nolint:unconvert // as above
	}
	if unit <= 0 || st.Blocks == 0 {
		return DiskSpace{}, errors.New("statfs of the state directory: the filesystem reports no size")
	}
	return DiskSpace{FreeBytes: mulBytes(st.Bavail, uint64(unit)), TotalBytes: mulBytes(st.Blocks, uint64(unit)),
		FreeInodes: st.Ffree, TotalInodes: st.Files}, nil
}

// mulBytes is blocks times unit, at most the largest uint64.
func mulBytes(blocks, unit uint64) uint64 {
	if hi, lo := bits.Mul64(blocks, unit); hi == 0 {
		return lo
	}
	return math.MaxUint64
}
