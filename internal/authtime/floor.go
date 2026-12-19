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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// FloorStore persists the authenticated time floor: the latest lower bound
// of an agreement. It only rises.
type FloorStore interface {
	// Load returns the persisted floor (zero when none was persisted).
	Load() (time.Time, error)
	// Store persists floor durably before it returns.
	Store(floor time.Time) error
}

// ErrCorruptFloor reports a persisted floor that does not match its checksum. The
// clock refuses to start; an operator decides (see the documentation)
// whether to remove the file.
var ErrCorruptFloor = errors.New("the persisted authenticated time floor is corrupt")

// floorFileVersion is the version of the floor file.
const floorFileVersion = 1

// floorFile is the floor file's content.
type floorFile struct {
	Version  int    `json:"version"`
	Floor    string `json:"floor"`
	Checksum string `json:"checksum"`
}

// floorChecksum is the checksum of a floor file: SHA-256 of its version and
// floor.
func floorChecksum(version int, floor string) string {
	d := sha256.Sum256(fmt.Appendf(nil, "virtrigaud.authtime-floor.v%d\x00%s", version, floor))
	return hex.EncodeToString(d[:])
}

// FileFloorStore persists the floor in one file (mode 0600), replaced
// atomically: a temporary file in the same directory, synced, renamed over
// the file, and the directory synced.
type FileFloorStore struct {
	// Path is the floor file.
	Path string
}

var _ FloorStore = (*FileFloorStore)(nil)

// Load implements FloorStore. A missing file is no floor; a file that does
// not parse or whose checksum does not match is ErrCorruptFloor.
func (s *FileFloorStore) Load() (time.Time, error) {
	data, err := os.ReadFile(s.Path)
	if errors.Is(err, fs.ErrNotExist) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, fmt.Errorf("read the authenticated time floor: %w", err)
	}
	var f floorFile
	if err := json.Unmarshal(data, &f); err != nil || f.Version != floorFileVersion {
		return time.Time{}, fmt.Errorf("%w: %s does not parse", ErrCorruptFloor, s.Path)
	}
	if f.Checksum != floorChecksum(f.Version, f.Floor) && !mutationOff(guardFloorChecksum) {
		return time.Time{}, fmt.Errorf("%w: %s fails its checksum", ErrCorruptFloor, s.Path)
	}
	t, err := time.Parse(time.RFC3339Nano, f.Floor)
	if err != nil {
		return time.Time{}, fmt.Errorf("%w: %s holds no valid time", ErrCorruptFloor, s.Path)
	}
	return t.UTC(), nil
}

// Store implements FloorStore.
func (s *FileFloorStore) Store(floor time.Time) error {
	v := floor.UTC().Format(time.RFC3339Nano)
	data, err := json.Marshal(floorFile{Version: floorFileVersion, Floor: v, Checksum: floorChecksum(floorFileVersion, v)})
	if err != nil {
		return err
	}
	dir := filepath.Dir(s.Path)
	tmp, err := os.CreateTemp(dir, ".authtime-floor-*")
	if err != nil {
		return fmt.Errorf("persist the authenticated time floor: %w", err)
	}
	name := tmp.Name()
	defer func() { _ = os.Remove(name) }()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("persist the authenticated time floor: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("persist the authenticated time floor: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("persist the authenticated time floor: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("persist the authenticated time floor: %w", err)
	}
	if err := os.Rename(name, s.Path); err != nil {
		return fmt.Errorf("persist the authenticated time floor: %w", err)
	}
	d, err := os.Open(dir) // #nosec G304 -- the floor file's own directory
	if err != nil {
		return fmt.Errorf("persist the authenticated time floor: %w", err)
	}
	defer func() { _ = d.Close() }()
	if err := d.Sync(); err != nil {
		return fmt.Errorf("persist the authenticated time floor: %w", err)
	}
	return nil
}

// MemFloorStore keeps the floor in memory only: a restart forgets it (for
// tests, and for a manager given no state file).
type MemFloorStore struct {
	mu    sync.Mutex
	floor time.Time
	// Fail, when set, is returned by Store (tests).
	Fail error
}

var _ FloorStore = (*MemFloorStore)(nil)

// Load implements FloorStore.
func (s *MemFloorStore) Load() (time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.floor, nil
}

// Store implements FloorStore.
func (s *MemFloorStore) Store(floor time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Fail != nil {
		return s.Fail
	}
	s.floor = floor
	return nil
}
