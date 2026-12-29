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

// Package setaside takes a quarantined operation store away from the agent's
// state directory, whole, so that the host can start a fresh one under a new
// enrolment (development builds only).
//
// A quarantine is never lifted in place. The only recovery is a fresh store
// on a host that runs no VM, and the old store is evidence: its operation
// records, attempts, tombstones, witnesses and fencing state are what shows
// that nothing ran twice. Run therefore moves it, by rename, into an archive
// directory inside the state directory (ArchiveRoot): the only place that is
// always on the same file system, on persistent storage and private to the
// agent's user. Nothing is deleted, copied, converted or read back.
//
// # The record
//
// A fresh store must never start beside a part of the old one, or under an
// enrolment the old one had: the manager would then see an empty store
// where it expects the old one's history. Run writes a record (RecordFile)
// before it moves the first file, and the agent checks it at every start
// (CheckStart), under the state directory's lock and before it looks at any
// file of the store:
//
//   - while the record says that the move is not finished, the agent does not
//     start. Running the command again finishes the move from wherever it
//     stopped.
//   - afterwards the agent starts only with a certificate of an enrolment that
//     the old store never had, at a later start epoch. The record stays for
//     good, so that an old certificate put back later is refused too.
//
// Beneath the record there is a second line: the store's own files leave in an
// order (journal.StoreFiles) in which every part of them that is left makes
// the store open as lost, never as fresh.
package setaside

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	"github.com/projectbeskar/virtrigaud/internal/agent/trust"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
)

// Names inside the state directory.
const (
	// RecordFile is the record of the last set-aside.
	RecordFile = "store-set-aside.json"
	// ArchiveRoot is the directory that holds one directory for each store
	// that was set aside.
	ArchiveRoot = "set-aside-stores"
)

// Command is the command an operator runs, for messages.
const Command = "vrtg-agent store set-aside"

// Guide names the section of the guide an operator follows, for messages.
const Guide = "docs/per-host-agent-development.md, Recovering a quarantined host"

// UnreadableFlag is the flag that asks for a store without a quarantine record
// that the disk fails to read to be set aside (Options.AcceptUnreadable).
const UnreadableFlag = "--accept-unreadable-store"

// ReasonUnreadable is the reason a record gives for such a store.
const ReasonUnreadable = "store_unreadable"

// Errors.
var (
	// ErrRefused is wrapped by every refusal of Run; nothing was changed.
	ErrRefused = errors.New("the operation store was not set aside")
	// ErrIncomplete is wrapped when Run stopped after it began to move, or
	// when a later step meets such a state: the command must be run again.
	ErrIncomplete = errors.New("the operation store is only partly set aside")
	// ErrOldEnrolment refuses a start with a certificate of an enrolment the
	// store that was set aside had, or one that is not later than it.
	ErrOldEnrolment = errors.New("the host certificate is not later than the operation store that was set aside")
	// ErrRecord is wrapped when the record is there and cannot be used.
	ErrRecord = errors.New("the record of a store set-aside cannot be used")
	// ErrQuarantined refuses to install a certificate on a quarantined store.
	ErrQuarantined = errors.New("the operation store is quarantined")
)

// recordVersion is the record's format.
const recordVersion = 1

// Phases of a set-aside.
const (
	// phaseMoving: files may be in the state directory and in the archive.
	phaseMoving = "moving"
	// phaseMoved: the whole store is in the archive.
	phaseMoved = "moved"
)

// Record is the content of RecordFile.
type Record struct {
	Version int    `json:"version"`
	Phase   string `json:"phase"`
	// Archive is the archive directory's name inside ArchiveRoot.
	Archive string `json:"archive"`
	// Reason is the quarantine's reason, or ReasonUnreadable.
	Reason string `json:"reason"`
	// StoreID is the old store's identity, hexadecimal, when it was readable.
	StoreID string `json:"storeID,omitempty"`
	// Enrolments are the enrolment ids known to have been used on this host
	// before, hexadecimal; LastStartEpoch is the highest start epoch.
	Enrolments     []string `json:"enrolments"`
	LastStartEpoch uint64   `json:"lastStartEpoch"`
	// StartedAt is when the move began, RFC 3339, for the operator.
	StartedAt string `json:"startedAt"`
}

// has reports whether the record names the enrolment id.
func (r Record) has(id []byte) bool {
	want := hex.EncodeToString(id)
	for _, e := range r.Enrolments {
		if e == want {
			return true
		}
	}
	return false
}

// ReadRecord reads the record in stateDir, which must be a private file of
// the agent's user uid. found is false when there is none. A record that
// cannot be read or understood is an error, never "none".
func ReadRecord(stateDir string, uid uint32) (rec Record, found bool, err error) {
	path := filepath.Join(stateDir, RecordFile)
	if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
		return Record{}, false, nil
	}
	unusable := func(err error) (Record, bool, error) {
		return Record{}, false, fmt.Errorf("%w: %s: %w; do not delete it, see \"When the record cannot be used\" in %s", ErrRecord, path, err, Guide)
	}
	b, err := trust.KeyFileReader(uid)(path)
	if err != nil {
		return unusable(err)
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&rec); err != nil {
		return unusable(err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return unusable(errors.New("data after the record"))
	}
	if rec.Version != recordVersion || (rec.Phase != phaseMoving && rec.Phase != phaseMoved) ||
		rec.Archive == "" || rec.Archive == "." || rec.Archive == ".." || filepath.Base(rec.Archive) != rec.Archive {
		return unusable(errors.New("this agent does not understand it"))
	}
	return rec, true, nil
}

// CheckStart is the agent's check at start, made while it holds the state
// directory's lock and before it opens the store: it refuses while a
// set-aside is not finished, and refuses a certificate whose enrolment record
// is not later than the store that was set aside. A state directory from
// which no store was set aside passes.
func CheckStart(stateDir string, uid uint32, cert hostidentity.Record) error {
	rec, found, err := ReadRecord(stateDir, uid)
	switch {
	case err != nil:
		return err
	case !found:
		return nil
	case rec.Phase != phaseMoved && !guard.Off(guard.SetAsideStartFinished):
		return fmt.Errorf("%w: run %q again until it reports success", ErrIncomplete, Command)
	case (rec.has(cert.EnrolmentID) || cert.Epoch() <= rec.LastStartEpoch) && !guard.Off(guard.SetAsideStartNewEnrolment):
		return fmt.Errorf("%w: it names enrolment %x at start epoch %d, and the last start epoch before was %d; install the re-key's certificate (vrtg-agent enroll install --replace)",
			ErrOldEnrolment, cert.EnrolmentID, cert.Epoch(), rec.LastStartEpoch)
	}
	return nil
}

// CheckInstall is the check vrtg-agent enroll install makes before it installs
// a certificate: it refuses on a quarantined store, on which a certificate of
// another enrolment leaves the host without signed answers, and while a
// set-aside is not finished, or on a store the disk fails to read. The store of a running agent is not opened: the
// quarantine file and the anchor log are read.
func CheckInstall(fsys journal.FS, stateDir string, uid uint32) error {
	rec, found, err := ReadRecord(stateDir, uid)
	if err != nil {
		return err
	}
	if found && rec.Phase != phaseMoved {
		return fmt.Errorf("%w: run %q again until it reports success, then install the certificate", ErrIncomplete, Command)
	}
	st, err := journal.Inspect(fsys, stateDir, nil)
	if err != nil {
		return err
	}
	if !st.Quarantined && st.Unreadable != nil {
		return fmt.Errorf("the agent cannot start on this store: %w. Check the disk first; if the error stays, set the store aside with %q and %s (%s)",
			st.Unreadable, Command, UnreadableFlag, Guide)
	}
	if st.Quarantined && !guard.Off(guard.SetAsideInstallQuarantined) {
		return fmt.Errorf("%w (%s): a certificate installed on it would leave the host without signed answers. Set the store aside first with %q, on a host that runs no VM (%s)",
			ErrQuarantined, st.Reason, Command, Guide)
	}
	return nil
}
