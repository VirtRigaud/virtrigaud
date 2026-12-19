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

package authtime

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The floor file round-trips, is mode 0600, and a missing file is no
// floor.
func TestFileFloorStore(t *testing.T) {
	p := filepath.Join(t.TempDir(), "floor")
	s := &FileFloorStore{Path: p}
	f, err := s.Load()
	require.NoError(t, err)
	assert.True(t, f.IsZero())
	t0 := time.Date(2026, 12, 17, 12, 0, 0, 123, time.UTC)
	require.NoError(t, s.Store(t0))
	fi, err := os.Stat(p)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), fi.Mode().Perm())
	f, err = s.Load()
	require.NoError(t, err)
	assert.True(t, t0.Equal(f))
}

// A floor file that was edited (its checksum no longer matches) or does
// not parse is refused, and so is a clock built on it.
func TestFileFloorStore_Corrupt(t *testing.T) {
	p := filepath.Join(t.TempDir(), "floor")
	s := &FileFloorStore{Path: p}
	require.NoError(t, s.Store(time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)))
	data, err := os.ReadFile(p)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(p, bytes.Replace(data, []byte("2030"), []byte("2020"), 1), 0o600))
	_, err = s.Load()
	require.ErrorIs(t, err, ErrCorruptFloor)
	w := newWorld(t, 2)
	_, err = NewClock(w.cfg, ClockOptions{Store: s})
	require.ErrorIs(t, err, ErrCorruptFloor)

	require.NoError(t, os.WriteFile(p, []byte("not json"), 0o600))
	_, err = s.Load()
	require.ErrorIs(t, err, ErrCorruptFloor)
}
