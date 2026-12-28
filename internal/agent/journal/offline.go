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

package journal

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	bolt "go.etcd.io/bbolt"
	berrors "go.etcd.io/bbolt/errors"
)

// This file looks at a store that no agent runs, without opening it: nothing
// in the state directory is written, repaired or tidied, so a quarantined
// store that is kept as evidence is not changed by the look.

// offlineLockWait bounds the wait for the store file's lock in an offline
// read: a running agent holds it for as long as it runs.
const offlineLockWait = 100 * time.Millisecond

// DirLock is the held single-writer lock of a state directory.
type DirLock struct{ l *fileLock }

// LockDir takes the single-writer lock of the state directory dir, the one
// Open takes, without waiting. An agent that holds it is ErrLocked. Nothing
// but the lock file is created. While it is held no agent opens the store.
func LockDir(dir string) (*DirLock, error) {
	l, err := acquireLock(filepath.Join(dir, LockFile))
	if err != nil {
		return nil, err
	}
	return &DirLock{l: l}, nil
}

// Release drops the lock.
func (d *DirLock) Release() error {
	if d == nil {
		return nil
	}
	return d.l.release()
}

// OfflineState is what the files of a store say about it, read by Inspect.
type OfflineState struct {
	// Exists is set when any of the store's own files is there.
	Exists bool
	// Quarantined is set when a durable quarantine record exists (the
	// quarantine file, a record in the anchor log or one in the store), the
	// rule Open applies; Reason is its reason.
	Quarantined bool
	Reason      LostReason
	// Marker is the store marker's binding, when MarkerRead.
	Marker     MarkerBinding
	MarkerRead bool
	// StoreRead is set when the store file could be opened and read; StoreID
	// is its identity then, or the marker's.
	StoreRead bool
	StoreID   [16]byte
	// StoreErr says why the store file could not be read: ErrLocked while an
	// agent runs it, fs.ErrNotExist when there is none.
	StoreErr error
}

// Inspect reads what the files in dir say about the store there. It changes
// nothing. fn, when not nil, is run in a read transaction of the store file if
// that can be read; its error is returned in OfflineState.StoreErr with
// StoreRead false. An error is returned only when a file that could hold a
// quarantine record cannot be read, so that it is unknown whether there is
// one.
func Inspect(dir string, fn func(tx *Tx) error) (OfflineState, error) {
	var out OfflineState
	s := &Store{opts: Options{Dir: dir, OpenTimeout: offlineLockWait}, fsys: OSFS{}}
	exists := map[string]bool{}
	for _, name := range StoreFiles() {
		_, err := os.Lstat(s.path(name))
		switch {
		case err == nil:
			exists[name], out.Exists = true, true
		case !errors.Is(err, os.ErrNotExist):
			return out, fmt.Errorf("inspect the store: %w", err)
		}
	}
	if r, ok := s.readQuarantineFile(); ok {
		out.Quarantined, out.Reason = true, r
	}
	if exists[AnchorFile] {
		raw, _, err := s.readAnchor()
		if err != nil {
			return out, fmt.Errorf("inspect the store: %w", err)
		}
		if r, ok := s.scanAnchorQuarantine(raw); ok && !out.Quarantined {
			out.Quarantined, out.Reason = true, r
		}
	}
	if exists[MarkerFile] {
		if err := s.readMarker(); err == nil && s.marker != nil {
			out.Marker, out.MarkerRead = s.Marker(), true
			copy(out.StoreID[:], s.marker.GetStoreId())
		}
	}
	if !exists[StoreFile] {
		out.StoreErr = os.ErrNotExist
		return out, nil
	}
	q, err := s.readOffline(&out, fn)
	if err != nil {
		out.StoreErr = err
		return out, nil
	}
	out.StoreRead = true
	if q != nil && !out.Quarantined {
		out.Quarantined, out.Reason = true, *q
	}
	return out, nil
}

// StoreFiles names the store's own files in the state directory, in the order
// in which they are taken away from it: each prefix of the list, once gone,
// leaves files behind on which Open reports a loss, never a fresh store. The
// quarantine file is the last one for that reason, and the anchor log, which
// tells a store that had committed from a first open, the one before it.
func StoreFiles() []string {
	return []string{StoreFile, MarkerFile, anchorNextFile, AnchorFile, QuarantineFile}
}

// readOffline opens the store file read-only and runs fn in a read
// transaction. It returns the store's own quarantine reason, if it has one.
// A panic on a damaged page is an error, and releases the file.
func (s *Store) readOffline(out *OfflineState, fn func(tx *Tx) error) (q *LostReason, err error) {
	defer panicOnFault()()
	var f *os.File
	defer func() {
		if r := recover(); r != nil {
			if f != nil {
				unlockFile(f)
				_ = f.Close()
			}
			q, err = nil, errors.New("the store file is damaged: reading it failed")
		}
	}()
	db, err := bolt.Open(s.path(StoreFile), 0o600, &bolt.Options{Timeout: s.opts.OpenTimeout, ReadOnly: true,
		OpenFile: func(name string, flag int, perm os.FileMode) (*os.File, error) {
			file, oerr := os.OpenFile(name, flag|noFollow, perm) // #nosec G304 -- the store file of the state directory
			if oerr == nil {
				f = file
			}
			return file, oerr
		}})
	if err != nil {
		if errors.Is(err, berrors.ErrTimeout) {
			return nil, ErrLocked
		}
		return nil, fmt.Errorf("open the store file: %w", err)
	}
	s.db = db
	meta, _, quarantine, _, err := s.readMeta()
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("read the store file: %w", err)
	}
	copy(s.storeID[:], meta.GetStoreId())
	if fn != nil {
		if err := s.dbView(db, func(btx *bolt.Tx) error {
			tx := &Tx{btx: btx, storeID: s.storeID}
			if err := fn(tx); err != nil {
				return err
			}
			return tx.bad
		}); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("read the store file: %w", err)
		}
	}
	if err := db.Close(); err != nil {
		return nil, fmt.Errorf("close the store file: %w", err)
	}
	out.StoreID = s.storeID
	if quarantine != nil {
		r := parseReason(quarantine.GetReason())
		q = &r
	}
	return q, nil
}
