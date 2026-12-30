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
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal/journaltest"
)

// quarantineFile returns the content of the quarantine file.
func quarantineFile(t *testing.T, e *env) string {
	t.Helper()
	b, err := e.mem.ReadFile(filepath.Join(e.dir, journal.QuarantineFile))
	require.NoError(t, err)
	return string(b)
}

// inspectReason is the reason Inspect reports, which must be a quarantine.
func inspectReason(t *testing.T, e *env) journal.LostReason {
	t.Helper()
	// Inspect looks for the files on the disk; the test's are in memory.
	for _, n := range []string{journal.AnchorFile, journal.MarkerFile, journal.QuarantineFile} {
		if b, err := e.mem.ReadFile(filepath.Join(e.dir, n)); err == nil {
			require.NoError(t, os.WriteFile(filepath.Join(e.dir, n), b, 0o600))
		}
	}
	out, err := journal.Inspect(nil, e.dir, nil)
	require.NoError(t, err)
	require.True(t, out.Quarantined)
	return out.Reason
}

// A full disk lets the quarantine file be created and fails its write. The
// empty file keeps the store quarantined, not as a corrupt store, over any
// number of restarts and a power cut. The stand-in for the reason is never
// recorded, and nothing is written into the store.
func TestUnnamedQuarantine_FullDiskKeepsTheReason(t *testing.T) {
	e := newEnv(t)
	s := e.ready()
	put(t, s, "a", "1")
	for _, f := range []string{journal.AnchorFile, journal.QuarantineFile} {
		e.mem.Inject(journaltest.Fault{Op: journaltest.OpWrite, Match: journaltest.HasSuffix(f), Err: syscall.ENOSPC})
	}
	s.Quarantine(journal.LostIOError, "test")
	e.powerCut(s)
	require.Zero(t, e.mem.Pending(), "a fault did not fire")
	require.Empty(t, quarantineFile(t, e))
	require.False(t, hasAnchorRecord(t, e))

	assert.Equal(t, journal.LostIOError, inspectReason(t, e))
	for range 3 {
		s = e.open()
		wantLost(t, s, journal.LostIOError)
		require.NoError(t, s.Close())
		assert.Empty(t, quarantineFile(t, e), "the stand-in was recorded")
		assert.False(t, hasAnchorRecord(t, e), "the stand-in was recorded")
		assert.False(t, hasStoreRecord(t, e), "written into a store whose loss is not known")
	}
}

// A loss found later in a store whose quarantine names no reason never leads to
// a write into the store, then or at the next start. It names the quarantine
// only when it forbids such a write itself.
func TestUnnamedQuarantine_LaterLoss(t *testing.T) {
	for later, want := range map[journal.LostReason]journal.LostReason{
		journal.LostJournalCorrupt:  journal.LostJournalCorrupt,
		journal.LostUnknownOpTrace:  journal.LostIOError,
		journal.LostAdminQuarantine: journal.LostIOError,
		journal.LostIOError:         journal.LostIOError,
	} {
		t.Run(string(later), func(t *testing.T) { laterLoss(t, later, want) })
	}
}

func laterLoss(t *testing.T, later, want journal.LostReason) {
	e := newEnv(t)
	s := e.ready()
	put(t, s, "a", "1")
	require.NoError(t, s.Close())
	e.mem.Put(filepath.Join(e.dir, journal.QuarantineFile), nil)
	s = e.open()
	wantLost(t, s, journal.LostIOError)
	s.Quarantine(later, "test")
	for range 3 {
		wantLost(t, s, want)
		require.NoError(t, s.Close())
		assert.False(t, hasStoreRecord(t, e))
		s = e.open()
	}
}

// One start on which the disk fails to read the only file that names the reason
// does not replace it. When both name it, the other one does at that start.
func TestUnnamedQuarantine_UnreadableRecordKeepsTheReason(t *testing.T) {
	for name, tc := range map[string]struct {
		unreadable string
		emptyFile  bool
		meanwhile  journal.LostReason
	}{
		"the anchor log, the file is empty": {journal.AnchorFile, true, journal.LostIOError},
		"the file":                          {journal.QuarantineFile, false, journal.LostRolledBack},
	} {
		t.Run(name, func(t *testing.T) { unreadableRecord(t, tc.unreadable, tc.emptyFile, tc.meanwhile) })
	}
}

func unreadableRecord(t *testing.T, name string, emptyFile bool, meanwhile journal.LostReason) {
	dir := journaltest.FastTempDir(t)
	disk := &journaltest.FailingDisk{}
	open := func() *journal.Store {
		s, err := journal.Open(t.Context(), journal.Options{Dir: dir, Buckets: []string{testBucket}, FS: disk})
		require.NoError(t, err)
		return s
	}
	s := open()
	require.NoError(t, s.EstablishContinuity(t.Context()))
	s.Quarantine(journal.LostRolledBack, "test")
	require.NoError(t, s.Close())
	if emptyFile {
		require.NoError(t, os.WriteFile(filepath.Join(dir, journal.QuarantineFile), nil, 0o600))
	}

	disk.File.Store(&name)
	s = open()
	wantLost(t, s, meanwhile)
	require.NoError(t, s.Close())
	disk.File.Store(nil)
	s = open()
	wantLost(t, s, journal.LostRolledBack)
	require.NoError(t, s.Close())
	b, err := os.ReadFile(filepath.Join(dir, journal.QuarantineFile))
	require.NoError(t, err)
	assert.Equal(t, string(journal.LostRolledBack), string(b))
	st, err := journal.Inspect(nil, dir, nil)
	require.NoError(t, err)
	assert.False(t, st.ReasonUnrecorded)
}

// The anchor log's reason is used when the quarantine file is empty.
func TestUnnamedQuarantine_AnchorNamesTheReason(t *testing.T) {
	e := newEnv(t)
	s := e.ready()
	put(t, s, "a", "1")
	e.mem.Inject(journaltest.Fault{Op: journaltest.OpWrite, Match: journaltest.HasSuffix(journal.QuarantineFile), Err: syscall.ENOSPC})
	s.Quarantine(journal.LostRolledBack, "test")
	require.NoError(t, s.Close())
	require.Empty(t, quarantineFile(t, e))

	assert.Equal(t, journal.LostRolledBack, inspectReason(t, e))
	s = e.open()
	wantLost(t, s, journal.LostRolledBack)
	require.NoError(t, s.Close())
	assert.Equal(t, string(journal.LostRolledBack), quarantineFile(t, e))
}

// The store's own record names the reason when it is the only one that took.
func TestUnnamedQuarantine_StoreNamesTheReason(t *testing.T) {
	e := newEnv(t)
	s := e.ready()
	put(t, s, "a", "1")
	for _, f := range []string{journal.AnchorFile, journal.QuarantineFile} {
		e.mem.Inject(journaltest.Fault{Op: journaltest.OpWrite, Match: journaltest.HasSuffix(f), Err: syscall.ENOSPC})
	}
	s.Quarantine(journal.LostJournalCorrupt, "test")
	require.NoError(t, s.Close())
	require.True(t, hasStoreRecord(t, e))

	assert.Equal(t, journal.LostJournalCorrupt, inspectReason(t, e))
	wantLost(t, e.open(), journal.LostJournalCorrupt)
}

// A damaged anchor log names the loss at the open, but need not be why the store
// was lost: nothing is written into the store at that open. Later ones see a
// recorded reason, and the policy for a damaged anchor log applies.
func TestUnnamedQuarantine_DamagedAnchorWritesNothingIntoTheStore(t *testing.T) {
	e := newEnv(t)
	s := e.ready()
	put(t, s, "a", "1")
	put(t, s, "a", "2")
	require.NoError(t, s.Close())
	p := filepath.Join(e.dir, journal.AnchorFile)
	raw, err := e.mem.ReadFile(p)
	require.NoError(t, err)
	raw[journal.AnchorRecordSize/2] ^= 0xff // not the last record
	e.mem.Put(p, raw)
	e.mem.Put(filepath.Join(e.dir, journal.QuarantineFile), nil)
	s = e.open()
	wantLost(t, s, journal.LostAnchorCorrupt)
	require.NoError(t, s.Close())
	assert.False(t, hasStoreRecord(t, e))
}

// Two losses on a disk that stays full, on a store whose quarantine names no
// reason: the store never becomes the last place for the record.
func TestUnnamedQuarantine_TwoLossesOnAFullDisk(t *testing.T) {
	e := newEnv(t)
	s := e.ready()
	put(t, s, "a", "1")
	require.NoError(t, s.Close())
	e.mem.Put(filepath.Join(e.dir, journal.QuarantineFile), nil)
	s = e.open()
	for range 2 {
		e.mem.Inject(journaltest.Fault{Op: journaltest.OpWrite, Match: journaltest.HasSuffix(journal.QuarantineFile), Err: syscall.ENOSPC})
		s.Quarantine(journal.LostInconsistentStore, "test")
	}
	require.NoError(t, s.Close())
	require.Zero(t, e.mem.Pending())
	assert.False(t, hasStoreRecord(t, e))
}

// A check that fails at the open names the loss when no record does.
func TestUnnamedQuarantine_OpenFindsTheReason(t *testing.T) {
	e := newEnv(t)
	s := e.ready()
	put(t, s, "a", "1")
	require.NoError(t, s.Close())
	e.mem.Put(filepath.Join(e.dir, journal.QuarantineFile), nil)
	require.NoError(t, e.mem.Remove(filepath.Join(e.dir, journal.AnchorFile)))
	wantLost(t, e.open(), journal.LostAnchorMissing)
	assert.Equal(t, string(journal.LostAnchorMissing), quarantineFile(t, e))
}

// Garbage in the file is still a corrupt store, never a lifted quarantine.
func TestUnnamedQuarantine_GarbageStaysCorrupt(t *testing.T) {
	e := newEnv(t)
	s := e.ready()
	put(t, s, "a", "1")
	require.NoError(t, s.Close())
	e.mem.Put(filepath.Join(e.dir, journal.QuarantineFile), []byte("io_e"))
	wantLost(t, e.open(), journal.LostJournalCorrupt)
}
