//go:build virtrigaud_dev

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

package daemon_test

import (
	"bytes"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

const (
	stateDiskLowLog        = "is low on free space or inodes; new operations are refused"
	stateDiskUnmeasuredLog = "cannot be measured; new operations are refused"
	stateDiskSmallLog      = "is smaller than the operation store may need"
)

// fixedDisk is a state filesystem that never changes.
type fixedDisk struct {
	space opstore.DiskSpace
	err   error
}

func (d fixedDisk) StateDisk() (opstore.DiskSpace, error) { return d.space, d.err }

// TestAgentReportsItsStateDisk: the agent measures its state filesystem at
// start and logs once when it is low, cannot be measured, or is smaller than
// the store's size threshold plus twice the reserve (or has fewer inodes than
// twice the reserve). It starts all the same.
func TestAgentReportsItsStateDisk(t *testing.T) {
	const need = opstore.DefaultMaxStoreBytes + 2*opstore.DefaultStateDiskReserveBytes
	const free = uint64(4 * opstore.DefaultStateDiskReserveBytes)
	const inodes = uint64(2 * opstore.DefaultStateDiskReserveInodes)
	for _, tc := range []struct {
		name string
		disk fixedDisk
		want string
	}{
		{"large enough", fixedDisk{space: opstore.DiskSpace{FreeBytes: free, TotalBytes: need, FreeInodes: inodes, TotalInodes: inodes}}, ""},
		{"no inode limit", fixedDisk{space: opstore.DiskSpace{FreeBytes: free, TotalBytes: need}}, ""},
		{"too small", fixedDisk{space: opstore.DiskSpace{FreeBytes: free, TotalBytes: need - 1}}, stateDiskSmallLog},
		{"too few inodes", fixedDisk{space: opstore.DiskSpace{FreeBytes: free, TotalBytes: need, FreeInodes: inodes - 1, TotalInodes: inodes - 1}},
			stateDiskSmallLog},
		{"low", fixedDisk{space: opstore.DiskSpace{TotalBytes: need}}, stateDiskLowLog},
		{"not measured", fixedDisk{err: errors.New("statfs: input/output error")}, stateDiskUnmeasuredLog},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, _ := newFakeHost(t)
			h.stateDisk = tc.disk
			r, _ := h.run()
			if err := r.stop(); err != nil {
				t.Fatal(err)
			}
			text := h.logs.text()
			for _, line := range []string{stateDiskLowLog, stateDiskUnmeasuredLog, stateDiskSmallLog} {
				want := 0
				if line == tc.want {
					want = 1
				}
				if got := strings.Count(text, line); got != want {
					t.Errorf("%q logged %d times, want %d", line, got, want)
				}
			}
			if tc.disk.err != nil && !strings.Contains(text, tc.disk.err.Error()) {
				t.Error("the log does not name why the measurement failed")
			}
		})
	}
}

// TestAgentMeasuresItsStateDirectory: without an override the agent measures
// the real filesystem of its state directory against the configured reserve
// (nothing is filled: no filesystem has the largest reserve free).
func TestAgentMeasuresItsStateDirectory(t *testing.T) {
	h, _ := newFakeHost(t)
	h.realStateDisk = true
	h.cfg.StateDiskReserveBytes, h.cfg.StateDiskReserveInodes = opstore.MaxStateDiskReserve, 7
	r, _ := h.run()
	if err := r.stop(); err != nil {
		t.Fatal(err)
	}
	if text := h.logs.text(); !hasLine(text, stateDiskLowLog, `"reserveBytes"=1125899906842624`, `"reserveInodes"=7`) ||
		!strings.Contains(text, stateDiskSmallLog) {
		t.Fatalf("no low state filesystem in the log:\n%s", text)
	}
}

// changingDisk is a state filesystem a test fills and frees.
type changingDisk struct {
	free atomic.Uint64
	fail atomic.Bool
}

func (d *changingDisk) StateDisk() (opstore.DiskSpace, error) {
	if d.fail.Load() {
		return opstore.DiskSpace{}, errors.New("statfs: input/output error")
	}
	return opstore.DiskSpace{FreeBytes: d.free.Load(), TotalBytes: 1 << 40}, nil
}

// TestAgentSignsItsStateDisk: the signed host answer of a running agent
// follows its state filesystem without any operation: OK, nearly low below
// four times the reserve, low below the reserve and until twice it, and not
// measured when the measurement fails. A store that is lost afterwards is
// reported as not measured however much is free.
func TestAgentSignsItsStateDisk(t *testing.T) {
	const reserve = uint64(opstore.DefaultStateDiskReserveBytes)
	h, _ := newFakeHost(t)
	disk, store := &changingDisk{}, &fullDiskFS{}
	disk.free.Store(1 << 39)
	h.stateDisk, h.journalFS = disk, store
	r, _ := h.run()
	pc := providerv1.NewProviderClient(r.conn()) // one connection: new ones are throttled
	want := func(what string, l providerv1.StateDiskLevel) {
		t.Helper()
		var a providerv1.HostAnswer
		pollUntil(t, "a signed answer within the answer rate", func() bool {
			info, err := pc.GetHostInfo(callCtx(t), &providerv1.GetHostInfoRequest{AnswerNonce: bytes.Repeat([]byte{7}, 16),
				StoreCapacityVersion: hostidentity.StateDiskCapacityVersion})
			if err != nil {
				t.Fatalf("%s: %v", what, err)
			}
			return info.GetHostAnswer() != nil && proto.Unmarshal(info.GetHostAnswer().GetBody(), &a) == nil
		})
		d := a.GetStoreCapacity().GetStateDisk()
		if d.GetLevel() != l {
			t.Fatalf("%s: %v, want %s", what, d, l)
		}
	}
	for _, s := range []struct {
		what string
		free uint64
		l    providerv1.StateDiskLevel
	}{
		{"four times the reserve", 4 * reserve, providerv1.StateDiskLevel_STATE_DISK_LEVEL_OK},
		{"below four times", 4*reserve - 1, providerv1.StateDiskLevel_STATE_DISK_LEVEL_NEARLY_LOW},
		{"below twice, never low", 2*reserve - 1, providerv1.StateDiskLevel_STATE_DISK_LEVEL_NEARLY_LOW},
		{"at the reserve", reserve, providerv1.StateDiskLevel_STATE_DISK_LEVEL_NEARLY_LOW},
		{"below the reserve", reserve - 1, providerv1.StateDiskLevel_STATE_DISK_LEVEL_LOW},
		{"back at the reserve", reserve, providerv1.StateDiskLevel_STATE_DISK_LEVEL_LOW},
		{"back below twice", 2*reserve - 1, providerv1.StateDiskLevel_STATE_DISK_LEVEL_LOW},
		{"back at twice", 2 * reserve, providerv1.StateDiskLevel_STATE_DISK_LEVEL_NEARLY_LOW},
		{"plenty", 1 << 39, providerv1.StateDiskLevel_STATE_DISK_LEVEL_OK},
	} {
		disk.free.Store(s.free)
		want(s.what, s.l)
	}
	disk.fail.Store(true)
	want("the measurement fails", providerv1.StateDiskLevel_STATE_DISK_LEVEL_NOT_MEASURED)
	disk.fail.Store(false)
	want("measured again", providerv1.StateDiskLevel_STATE_DISK_LEVEL_OK)
	r.loseStore(store)
	want("the store is lost", providerv1.StateDiskLevel_STATE_DISK_LEVEL_NOT_MEASURED)
	if err := r.stop(); err != nil {
		t.Fatal(err)
	}
}
