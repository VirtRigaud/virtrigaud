//go:build linux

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

package journaltest

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"golang.org/x/sys/unix"
)

// ReplaceFDWith makes this process's open descriptor of path refer to the
// device file dev (for example /dev/full, where every write fails with
// ENOSPC, or /dev/null, where fsync fails with EINVAL), so that the code that
// holds the descriptor meets a real errno without any privilege and without
// a full file system. The file at path is not touched. It fails the test when
// the process holds no descriptor of path.
func ReplaceFDWith(t testing.TB, path, dev string) {
	t.Helper()
	d, err := os.OpenFile(dev, os.O_RDWR, 0)
	if err != nil {
		t.Skipf("no %s: %v", dev, err)
	}
	defer func() { _ = d.Close() }()
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Skipf("no /proc/self/fd: %v", err)
	}
	want, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatalf("resolve %s: %v", path, err)
	}
	for _, e := range entries {
		target, err := os.Readlink(filepath.Join("/proc/self/fd", e.Name()))
		if err != nil || target != want {
			continue
		}
		fd, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		if err := unix.Dup2(int(d.Fd()), fd); err != nil { // #nosec G115 -- a file descriptor fits in int
			t.Fatalf("replace descriptor %d of %s: %v", fd, path, err)
		}
		return
	}
	t.Fatalf("%s", fmt.Sprintf("no open descriptor of %s", path))
}
