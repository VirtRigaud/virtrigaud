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
	"time"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostcheck"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
)

// Options is what Run needs.
type Options struct {
	// StateDir is the agent's state directory; PKIDir its key material
	// directory. The caller has checked that they are private directories of
	// UID on persistent storage.
	StateDir, PKIDir string
	// UID is the agent's user, which must run the command.
	UID uint32
	// HostURI is the host's URI identity and Staged the enrolment record of
	// the new certificate, which the caller has verified (enrol.Check).
	HostURI string
	Staged  hostidentity.Record
	// ScopeEmpty returns nil only when no process of a VM or of a VM's
	// helper lives on the host (ScopeEmpty in production).
	ScopeEmpty func() error
	// MountOf returns the mount a path is on (hostcheck.Probe).
	MountOf func(path string) (hostcheck.Mount, error)
	// Now is the clock.
	Now func() time.Time
	// AcceptUnreadable also sets a store aside that has no quarantine record,
	// when the disk fails now to read one of its files. It changes nothing for
	// any other store.
	AcceptUnreadable bool
	// JournalFS is the file system the store's files are looked at through, as
	// journal.Options.FS; nil uses the system's.
	JournalFS journal.FS
	// DryRun makes every check and changes nothing.
	DryRun bool

	// fs replaces the file system calls (the package's own tests inject
	// faults and crashes); nil uses the system's.
	fs fileSystem
}

// Check is one check Run made.
type Check struct {
	// Name says what was checked, Detail what was found; Err is the refusal,
	// or nil.
	Name, Detail string
	Err          error
}

// Result says what Run found and did.
type Result struct {
	// Checks are the checks, in order.
	Checks []Check
	// Reason is the quarantine's reason.
	Reason string
	// Archive is the archive directory (the one it would be, in a dry run).
	Archive string
	// Moved are the entries moved by this run (that would be moved, in a dry
	// run), in order; Kept those that stay.
	Moved, Kept []string
	// Resumed is set when this run finished an earlier one, AlreadyDone when
	// there was nothing left to do.
	Resumed, AlreadyDone bool
	// Installed is set when the new certificate is installed already.
	Installed bool
	// Notes are facts an operator should know that refused nothing.
	Notes []string
}

// fileSystem is every change Run makes to the file system, on names inside
// open directories.
type fileSystem interface {
	// Free returns the bytes the caller may still write on dir's file system.
	Free(dir int) (uint64, error)
	// SyncAll writes everything pending on dir's file system.
	SyncAll(dir int) error
	// SyncDir makes the directory's entries durable.
	SyncDir(dir int) error
	// Mkdir creates a directory, mode 0700; an existing name is an error.
	Mkdir(dir int, name string) error
	// Rmdir removes an empty directory.
	Rmdir(dir int, name string) error
	// Move renames an entry to another directory and never replaces one.
	Move(from int, name string, to int, toName string) error
	// WriteFile creates a new file, mode 0600, with data, and syncs it.
	WriteFile(dir int, name string, data []byte) error
	// Replace renames a file over another in the same directory.
	Replace(dir int, name, over string) error
}
