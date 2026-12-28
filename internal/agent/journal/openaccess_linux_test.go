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

package journal_test

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"context"

	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal/journaltest"
)

// refusedThenSound wants Open refused with cause while the store file cannot
// be opened, nothing recorded, and the same store sound after repair. With a
// quarantine record the store is lost with that reason instead.
func refusedThenSound(t *testing.T, dir string, cause error, hinder func() (repair func())) {
	t.Helper()
	o := journal.Options{Dir: dir, Buckets: []string{"a", "b"}}
	repair := hinder()
	_, err := journal.Open(context.Background(), o)
	repair()
	if !errors.Is(err, journal.ErrStoreAccess) || !errors.Is(err, cause) || errors.Is(err, journal.ErrUnreadable) {
		t.Errorf("Open: %v, want a refusal for %v", err, cause)
	}
	if st, err := journal.Inspect(nil, dir, nil); err != nil || st.Quarantined || st.StoreErr != nil {
		t.Errorf("after the refusal: %+v %v", st, err)
	}
	s := openPaged(t, dir)
	if st, why := s.State(); st != journal.StateUnattested {
		t.Fatalf("the next open: %v (%s)", st, why)
	}
	s.Quarantine(journal.LostRolledBack, "test")
	_ = s.Close()
	repair = hinder()
	s, err = journal.Open(context.Background(), o)
	repair()
	if err != nil {
		t.Fatalf("a quarantined store: %v", err)
	}
	defer func() { _ = s.Close() }()
	if st, why := s.State(); st != journal.StateLost || why != journal.LostRolledBack {
		t.Errorf("a quarantined store: %v (%s)", st, why)
	}
}

// TestOpen_StoreFileMode: a store file that the agent's user may not read, or
// not write, is not a damaged one.
func TestOpen_StoreFileMode(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root opens every file")
	}
	for _, mode := range []os.FileMode{0, 0o400} {
		t.Run(mode.String(), func(t *testing.T) {
			dir := pagedStore(t, 100, 100)
			path := filepath.Join(dir, journal.StoreFile)
			refusedThenSound(t, dir, syscall.EACCES, func() func() {
				if err := os.Chmod(path, mode); err != nil {
					t.Fatal(err)
				}
				return func() { _ = os.Chmod(path, 0o600) }
			})
		})
	}
}

// TestOpen_NoAddressSpace: the store file cannot be mapped.
func TestOpen_NoAddressSpace(t *testing.T) {
	if !journaltest.InChild(t, time.Minute) {
		return
	}
	dir := pagedStore(t, 100, 100)
	// bbolt maps the whole file, however little of it is used.
	if err := os.Truncate(filepath.Join(dir, journal.StoreFile), 400<<20); err != nil {
		t.Fatal(err)
	}
	refusedThenSound(t, dir, syscall.ENOMEM, func() func() {
		var old unix.Rlimit
		if err := unix.Getrlimit(unix.RLIMIT_AS, &old); err != nil {
			t.Fatal(err)
		}
		if err := journaltest.LimitAddressSpace(150<<20, old.Max); err != nil {
			t.Fatal(err)
		}
		return func() { _ = unix.Setrlimit(unix.RLIMIT_AS, &old) }
	})
}

// TestOpen_NoFileDescriptors: with only a few descriptors left, Open is refused
// at whichever file is one too many, and records nothing.
func TestOpen_NoFileDescriptors(t *testing.T) {
	if !journaltest.InChild(t, time.Minute) {
		return
	}
	dir := pagedStore(t, 100, 100)
	if err := unix.Setrlimit(unix.RLIMIT_NOFILE, &unix.Rlimit{Cur: 128, Max: 128}); err != nil {
		t.Fatal(err)
	}
	atStore := 0
	for left := range 12 {
		var fds []int
		for {
			fd, err := unix.Open("/dev/null", unix.O_RDONLY|unix.O_CLOEXEC, 0)
			if err != nil {
				break
			}
			fds = append(fds, fd)
		}
		for _, fd := range fds[len(fds)-left:] {
			_ = unix.Close(fd)
		}
		s, err := journal.Open(context.Background(), journal.Options{Dir: dir, Buckets: []string{"a", "b"}})
		for _, fd := range fds[:len(fds)-left] {
			_ = unix.Close(fd)
		}
		switch {
		case err == nil:
			if st, why := s.State(); st != journal.StateUnattested {
				t.Fatalf("%d descriptors left: %v (%s)", left, st, why)
			}
			_ = s.Close()
		case !errors.Is(err, syscall.EMFILE):
			t.Errorf("%d descriptors left: %v", left, err)
		case errors.Is(err, journal.ErrStoreAccess):
			atStore++
		}
		if st, err := journal.Inspect(nil, dir, nil); err != nil || st.Quarantined || st.StoreErr != nil {
			t.Fatalf("%d descriptors left: afterwards %+v %v", left, st, err)
		}
	}
	if atStore == 0 {
		t.Error("the limit was never met at the store file")
	}
}
