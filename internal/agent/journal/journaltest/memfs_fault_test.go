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

package journaltest_test

import (
	"errors"
	"os"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/projectbeskar/virtrigaud/internal/agent/journal/journaltest"
)

func openAppend(t *testing.T, m *journaltest.MemFS, name string) interface {
	Write([]byte) (int, error)
	Sync() error
	Close() error
} {
	t.Helper()
	f, err := m.OpenFile(name, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	require.NoError(t, err)
	return f
}

// An injected fault carries the errno the test chose, fires once at the
// chosen call, and the calls are counted.
func TestMemFS_InjectChoosesTheError(t *testing.T) {
	m := journaltest.NewMemFS()
	f := openAppend(t, m, "/d/a")
	m.Inject(journaltest.Fault{Op: journaltest.OpWrite, Match: journaltest.HasSuffix("/a"), Skip: 1, Err: syscall.ENOSPC})
	_, err := f.Write([]byte("one"))
	require.NoError(t, err)
	n, err := f.Write([]byte("two"))
	require.ErrorIs(t, err, syscall.ENOSPC)
	assert.Zero(t, n)
	_, err = f.Write([]byte("three"))
	require.NoError(t, err, "a fault fires once")
	assert.Zero(t, m.Pending())
	assert.Equal(t, 3, m.Calls(journaltest.OpWrite, journaltest.HasSuffix("/a")))
	assert.Equal(t, []string{"/d/a"}, m.Paths(journaltest.OpWrite))
	got, err := m.ReadFile("/d/a")
	require.NoError(t, err)
	assert.Equal(t, "onethree", string(got))
}

// A partial write stores half of the data and returns the count with the error.
func TestMemFS_PartialWrite(t *testing.T) {
	m := journaltest.NewMemFS()
	f := openAppend(t, m, "/d/a")
	m.Inject(journaltest.Fault{Op: journaltest.OpWrite, Err: syscall.ENOSPC, Partial: true})
	n, err := f.Write([]byte("abcdefgh"))
	require.ErrorIs(t, err, syscall.ENOSPC)
	assert.Equal(t, 4, n)
	got, _ := m.ReadFile("/d/a")
	assert.Equal(t, "abcd", string(got))
}

// A sticky fault fails every later write, creation and fsync until Heal, and
// leaves renames, removals and directory syncs alone.
func TestMemFS_StickyUntilHeal(t *testing.T) {
	m := journaltest.NewMemFS()
	f := openAppend(t, m, "/d/a")
	m.Inject(journaltest.Fault{Op: journaltest.OpWrite, Match: journaltest.HasSuffix("/a"), Err: syscall.EIO, Sticky: true})
	_, err := f.Write([]byte("x"))
	require.ErrorIs(t, err, syscall.EIO)
	_, err = f.Write([]byte("y"))
	require.ErrorIs(t, err, syscall.EIO)
	require.ErrorIs(t, f.Sync(), syscall.EIO)
	_, err = m.OpenFile("/d/b", os.O_CREATE|os.O_WRONLY, 0o600)
	require.ErrorIs(t, err, syscall.EIO)
	require.NoError(t, m.SyncDir("/d"))
	require.NoError(t, m.Rename("/d/a", "/d/c"))
	require.NoError(t, m.Remove("/d/c"))
	m.Heal()
	_, err = f.Write([]byte("z"))
	require.NoError(t, err)
}

// A removal and a rename can be failed, and the error is not the default one.
func TestMemFS_InjectRemoveAndDefaultError(t *testing.T) {
	m := journaltest.NewMemFS()
	m.Put("/d/a", []byte("x"))
	m.Inject(journaltest.Fault{Op: journaltest.OpRemove})
	err := m.RemoveAll("/d")
	require.True(t, errors.Is(err, journaltest.ErrInjected))
	require.NoError(t, m.RemoveAll("/d"))
	ok, _ := m.Exists("/d/a")
	assert.False(t, ok)
}
