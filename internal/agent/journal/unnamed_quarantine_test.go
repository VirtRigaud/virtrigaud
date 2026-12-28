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
// empty file keeps the store quarantined after the restart, with the reason of
// the loss and not as a corrupt store, and the file is written again.
func TestUnnamedQuarantine_FullDiskKeepsTheReason(t *testing.T) {
	e := newEnv(t)
	s := e.ready()
	put(t, s, "a", "1")
	for _, f := range []string{journal.AnchorFile, journal.QuarantineFile} {
		e.mem.Inject(journaltest.Fault{Op: journaltest.OpWrite, Match: journaltest.HasSuffix(f), Err: syscall.ENOSPC})
	}
	s.Quarantine(journal.LostIOError, "test")
	require.NoError(t, s.Close())
	require.Zero(t, e.mem.Pending(), "a fault did not fire")
	require.Empty(t, quarantineFile(t, e))
	require.False(t, hasAnchorRecord(t, e))

	assert.Equal(t, journal.LostIOError, inspectReason(t, e))
	s = e.open()
	wantLost(t, s, journal.LostIOError)
	require.NoError(t, s.Close())
	assert.Equal(t, string(journal.LostIOError), quarantineFile(t, e))
	assert.True(t, hasAnchorRecord(t, e))
	assert.False(t, hasStoreRecord(t, e), "written into a store whose loss is not known")
	wantLost(t, e.open(), journal.LostIOError)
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
