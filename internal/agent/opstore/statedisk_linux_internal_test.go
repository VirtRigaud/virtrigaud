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
	"math"
	"path/filepath"
	"syscall"
	"testing"
)

// TestDiskSpaceOf: what an unprivileged user can write is counted (not the
// blocks reserved for root), in fragments; a filesystem that reports no size
// cannot be measured; a size beyond uint64 does not wrap round to a small
// one.
func TestDiskSpaceOf(t *testing.T) {
	for name, tc := range map[string]struct {
		st   syscall.Statfs_t
		want DiskSpace
		bad  bool
	}{
		"ext4": {syscall.Statfs_t{Bsize: 4096, Frsize: 4096, Blocks: 1000, Bfree: 100, Bavail: 50, Files: 640, Ffree: 600},
			DiskSpace{FreeBytes: 50 * 4096, TotalBytes: 1000 * 4096, FreeInodes: 600, TotalInodes: 640}, false},
		"fragments": {syscall.Statfs_t{Bsize: 1 << 20, Frsize: 512, Blocks: 1000, Bavail: 50},
			DiskSpace{FreeBytes: 50 * 512, TotalBytes: 1000 * 512}, false},
		"no fragment size": {syscall.Statfs_t{Bsize: 4096, Blocks: 1000, Bavail: 50},
			DiskSpace{FreeBytes: 50 * 4096, TotalBytes: 1000 * 4096}, false},
		"full": {syscall.Statfs_t{Bsize: 4096, Frsize: 4096, Blocks: 1000, Bfree: 40, Files: 10},
			DiskSpace{TotalBytes: 1000 * 4096, TotalInodes: 10}, false},
		"huge": {syscall.Statfs_t{Bsize: 4096, Frsize: 4096, Blocks: math.MaxUint64, Bavail: math.MaxUint64 / 2},
			DiskSpace{FreeBytes: math.MaxUint64, TotalBytes: math.MaxUint64}, false},
		"no size": {syscall.Statfs_t{Bsize: 4096, Frsize: 4096}, DiskSpace{}, true},
	} {
		got, err := diskSpaceOf(&tc.st)
		if got != tc.want || (err != nil) != tc.bad {
			t.Errorf("%s: %+v %v, want %+v (an error: %v)", name, got, err, tc.want, tc.bad)
		}
	}
}

// TestStateDisk_DefaultSourceIsTheStateDirectory: without a source of its own
// a store measures the filesystem of its directory: a reserve no filesystem
// has is low, and a directory that is gone is not measured.
func TestStateDisk_DefaultSourceIsTheStateDirectory(t *testing.T) {
	dir := t.TempDir()
	o := Options{StateDiskReserveBytes: MaxStateDiskReserve}
	o.Journal.Dir = dir
	d := newStateDisk(o)
	if st := d.measure(); st.Level != StateDiskLow || st.Err != nil || st.Space.TotalBytes == 0 {
		t.Fatalf("%+v, want low", st)
	}
	o.Journal.Dir = filepath.Join(dir, "gone")
	d = newStateDisk(o)
	if st := d.measure(); st.Level != StateDiskUnmeasured || st.Err == nil {
		t.Fatalf("%+v, want not measured", st)
	}
}
