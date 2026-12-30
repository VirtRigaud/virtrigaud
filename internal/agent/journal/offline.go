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
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	bolt "go.etcd.io/bbolt"
	berrors "go.etcd.io/bbolt/errors"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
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
	// ReasonUnrecorded is set when the quarantine file is empty, or cannot
	// be read, and no other record names the reason: Reason is then a stand-in, and the store may be
	// lost for any reason.
	ReasonUnrecorded bool
	// Marker is the store marker's binding, when MarkerRead.
	Marker     MarkerBinding
	MarkerRead bool
	// StoreID is the store's identity: the store file's when it could be
	// read, or the marker's.
	StoreID [16]byte
	// StoreRead is set when the store file could be opened and its meta
	// read. That alone proves nothing: a damaged store may still open.
	// StoreErr says why it could not be read: ErrLocked while an agent runs
	// it, fs.ErrNotExist when there is none, ErrPages when its pages are
	// damaged, ErrStoreAccess when it cannot be opened, ErrUnreadable when the
	// disk fails.
	StoreRead bool
	StoreErr  error
	// Verified is set when the store passed the checks Open makes, whatever
	// its quarantine says: the marker, the chain, the anchor log and every
	// record against the live-state digest. Only then are the records fn
	// read all there and as they were committed. VerifyErr says which check
	// failed. Both are set only when fn was given.
	Verified  bool
	VerifyErr error
	// Unreadable is set when the disk fails, now, to read a file that the store
	// cannot be opened without: the store file, the anchor log or the marker. It
	// wraps ErrUnreadable. Nothing is known then of what is in that file, a
	// quarantine record included.
	Unreadable error
}

// Inspect reads what the files in dir say about the store there. It changes
// nothing. When fn is not nil and the store file can be read, the store is
// verified (OfflineState.Verified) and fn run, in one read transaction. fn runs
// for a store that fails too: what it reads is then a hint, never a proof. Its
// error, or a panic on a damaged page, leaves Verified false. An error is
// returned only when it cannot be told whether a file holds a quarantine
// record, for another reason than a disk that fails (OfflineState.Unreadable).
//
// fsys is the file system of every file but the store file, as Options.FS; nil
// uses OSFS.
func Inspect(fsys FS, dir string, fn func(tx *Tx) error) (OfflineState, error) {
	var out OfflineState
	if fsys == nil {
		fsys = OSFS{}
	}
	s := &Store{opts: Options{Dir: dir, OpenTimeout: offlineLockWait}, fsys: fsys}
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
	r, fileThere, _ := s.readQuarantineFile()
	if fileThere && r != "" {
		out.Quarantined, out.Reason = true, r
	}
	if exists[AnchorFile] {
		raw, _, err := s.readAnchor()
		if err != nil && diskError(err) {
			out.Unreadable = fmt.Errorf("%w: %w", ErrUnreadable, err)
		} else if err != nil {
			return out, fmt.Errorf("inspect the store: %w", err)
		}
		if r, ok := s.scanAnchorQuarantine(raw); ok && !out.Quarantined {
			out.Quarantined, out.Reason = true, r
		}
	}
	// The marker file is empty or unreadable and the anchor log names no reason, as
	// applyUnnamedQuarantine.
	unnamed := fileThere && !out.Quarantined
	if unnamed {
		out.Quarantined, out.Reason, out.ReasonUnrecorded = true, LostIOError, true
	}
	if exists[MarkerFile] {
		err := s.readMarker()
		switch {
		case err == nil && s.marker != nil:
			out.Marker, out.MarkerRead = s.Marker(), true
			copy(out.StoreID[:], s.marker.GetStoreId())
		case err != nil && diskError(err):
			out.Unreadable = fmt.Errorf("%w: %w", ErrUnreadable, err)
		}
	}
	if !exists[StoreFile] {
		out.StoreErr = os.ErrNotExist
		return out, nil
	}
	q := s.readOffline(&out, fn)
	if errors.Is(out.StoreErr, ErrUnreadable) {
		out.Unreadable = out.StoreErr
	}
	if q != nil && (!out.Quarantined || unnamed) {
		out.Quarantined, out.Reason, out.ReasonUnrecorded = true, *q, false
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

// readOffline opens the store file read-only, checks its pages (checkPages:
// a store that fails is read no further), reads its meta and, with fn, verifies it and runs fn, all in read transactions. It fills out's fields of
// the store file and returns the store's own quarantine reason, if it has
// one. A panic on a damaged page is an error, and releases the file.
func (s *Store) readOffline(out *OfflineState, fn func(tx *Tx) error) (q *LostReason) {
	defer panicOnFault()()
	var f *os.File
	defer func() {
		if r := recover(); r != nil {
			if f != nil {
				unlockFile(f)
				_ = f.Close()
			}
			err := errors.New("the store file is damaged: reading it failed")
			if !out.StoreRead {
				out.StoreErr = err
			}
			out.Verified, out.VerifyErr = false, err
		}
	}()
	if _, err := probeFile(s.fsys, s.path(StoreFile)); err != nil {
		out.StoreErr = err
		return nil
	}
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
			err = ErrLocked
		} else if serr := systemError(s.path(StoreFile), err); serr != nil {
			err = serr
		}
		out.StoreErr = fmt.Errorf("open the store file: %w", err)
		return nil
	}
	defer func() { _ = db.Close() }()
	// Before anything is read through bbolt.
	if err := db.View(func(btx *bolt.Tx) error {
		fi, err := f.Stat()
		if err != nil {
			return err
		}
		_, err = checkPages(pageReader(s.fsys, f), fi.Size(), btx)
		return err
	}); err != nil && !guard.Off(guard.OfflinePagesChecked) {
		out.StoreErr = fmt.Errorf("check the store file: %w", err)
		return nil
	}
	s.db = db
	meta, pos, quarantine, hasState, err := s.readMeta()
	if err != nil {
		out.StoreErr = fmt.Errorf("read the store file: %w", err)
		return nil
	}
	copy(s.storeID[:], meta.GetStoreId())
	out.StoreRead, out.StoreID = true, s.storeID
	if quarantine != nil {
		r := parseReason(quarantine.GetReason())
		q = &r
	}
	if fn == nil {
		return q
	}
	err = s.dbView(db, func(btx *bolt.Tx) error {
		tx := &Tx{btx: btx, storeID: s.storeID}
		ferr := fn(tx)
		verr := s.verifyOffline(tx, meta, pos, hasState)
		return errors.Join(verr, ferr, tx.bad)
	})
	out.Verified, out.VerifyErr = err == nil, err
	return q
}

// verifyOffline makes the checks of open on the store of tx, in the same
// order: the schema, the marker, the chain, the anchor log, and every record
// against the live-state digest. The quarantine records do not count.
func (s *Store) verifyOffline(tx *Tx, meta *journalpb.StoreMeta, pos Position, hasState bool) error {
	switch {
	case meta.GetSchemaVersion() < recordSchema || !hasState:
		return errors.New("the store cannot be verified: it has no live-state digest")
	case s.marker == nil || !bytes.Equal(s.marker.GetStoreId(), s.storeID[:]):
		return errors.New("the store marker is missing or of another store")
	}
	prevHead, err := verifyChain(tx.btx, pos)
	if err != nil {
		return fmt.Errorf("the chain does not verify: %w", err)
	}
	if err := s.anchorAgrees(pos, prevHead); err != nil {
		return err
	}
	return tx.scan(context.Background())
}
