//go:build linux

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

package opstore_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal/journaltest"
)

// Write faults with real errnos, without a privilege and without filling a
// file system. The in-memory matrix (maintenance_fault_test.go) injects the
// error it chooses; here the kernel returns it:
//
//   - an open descriptor of the store file or of the anchor log is replaced
//     by /dev/full, where every write fails with ENOSPC (as the fsync test of
//     the journal replaces one by /dev/null);
//   - in a child process that ends itself, RLIMIT_FSIZE is lowered so that
//     an append is cut short (a real short write, then EFBIG), or so that
//     the store file cannot take its pages.
//
// Every maintenance operation of the matrix runs against both files, then the
// restart and the oracle of the matrix follow. No unprivileged source of EIO
// exists, and the real files that maintenance creates (the rotation file, the
// marker, a witness, the quarantine file) have no descriptor to replace in
// advance: those cells are the in-memory matrix's.

// osDisk is the real file system under the store.
type osDisk struct{ heal func() }

func (d osDisk) Heal() {
	if d.heal != nil {
		d.heal()
	}
}
func (osDisk) Crash() {}
func (osDisk) ReadFile(name string) ([]byte, error) {
	return os.ReadFile(name) // #nosec G304 -- a path of the test's own directory
}
func (osDisk) ReadDir(name string) ([]string, error) {
	es, err := os.ReadDir(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	var out []string
	for _, e := range es {
		out = append(out, e.Name())
	}
	return out, err
}

// Real targets.
const (
	realDatabase = tgDatabase
	realAnchor   = tgAnchor
)

// The ways a real fault is made.
const (
	hwDevFull       = "ENOSPC from /dev/full"
	hwShortAppend   = "short write (RLIMIT_FSIZE)"
	hwRefusedAppend = "write refused with EFBIG (RLIMIT_FSIZE)"
	hwRefusedPages  = "page writes refused with EFBIG (RLIMIT_FSIZE)"
)

// fcRealSkips lists what the real layer does not cover, and why.
var fcRealSkips = []string{
	"EIO on write or fsync: no unprivileged source of a real EIO; the in-memory matrix injects it (the journal's own fsync test uses /dev/null for a real EINVAL)",
	"anchor rotation, marker, witness and quarantine file: created during the operation, so there is no descriptor to replace beforehand; the in-memory matrix covers them",
	"a short write of a database page: bbolt chooses the page offsets, so the limit cannot be put inside a given write; the database variant refuses the writes beyond the limit and cuts the first page",
}

// newRealCase builds a store on the real file system.
func newRealCase(t *testing.T, op fcOp) *fcCase {
	c := newFcCase(t, op.fenced)
	c.real, c.disk = true, osDisk{}
	c.build(op, false)
	return c
}

// runReal injects with how, runs the operation and compares with the oracle.
func runReal(t *testing.T, op fcOp, target, how string, inject func(c *fcCase) (heal func()), after func(c *fcCase)) {
	c := newRealCase(t, op)
	s := cellSpec{op: op, target: target, fault: how, mode: modeOnce}
	c.disk = osDisk{heal: inject(c)}
	res := fcResult{}
	res.err = op.act(c)
	require.Error(t, res.err, "%s: the operation was acknowledged although the file refused its writes", s)
	st, why := c.h.s.Journal().State()
	require.Equal(t, journal.StateLost, st, "%s: the store is not quarantined (err %v)", s, res.err)
	require.Equal(t, journal.LostIOError, why, "%s", s)
	require.ErrorIs(t, res.err, journal.ErrLost, "%s", s)
	require.Error(t, c.h.s.Journal().View(context.Background(), func(*journal.Tx) error { return nil }),
		"%s: a read was served through the store after its I/O failure", s)
	res.lostNow = why
	if after != nil {
		after(c)
	}
	c.verify(s, res, c.baseSeq+uint64(c.afterAnchor))
}

// devFull points the descriptor of the target at /dev/full.
func devFull(target string) func(c *fcCase) func() {
	return func(c *fcCase) func() {
		name := journal.StoreFile
		if target == realAnchor {
			name = journal.AnchorFile
		}
		journaltest.ReplaceFDWith(c.t, filepath.Join(c.h.dir, name), "/dev/full")
		return nil
	}
}

func TestMaintenanceWriteFaults_DevFull(t *testing.T) {
	n := 0
	for _, op := range fcOps {
		for _, target := range []string{realDatabase, realAnchor} {
			n++
			t.Run(op.name+"/"+target, func(t *testing.T) {
				t.Parallel()
				runReal(t, op, target, hwDevFull, devFull(target), nil)
			})
		}
	}
	require.Equal(t, 2*len(fcOps), n)
	for _, skip := range fcRealSkips {
		t.Log("not covered by the real layer: " + skip)
	}
	require.NotEmpty(t, fcRealSkips)
}

// childEnv marks the child process of the file size limit test.
const childEnv = "VIRTRIGAUD_FAULT_FSIZE_CHILD"

// fsizeLimit lowers RLIMIT_FSIZE and returns what puts it back.
func fsizeLimit(t *testing.T, limit uint64) (restore func()) {
	t.Helper()
	var old unix.Rlimit
	require.NoError(t, unix.Getrlimit(unix.RLIMIT_FSIZE, &old))
	require.NoError(t, unix.Setrlimit(unix.RLIMIT_FSIZE, &unix.Rlimit{Cur: limit, Max: old.Max}))
	return func() { _ = unix.Setrlimit(unix.RLIMIT_FSIZE, &old) }
}

func fileSize(t *testing.T, path string) uint64 {
	t.Helper()
	fi, err := os.Stat(path)
	require.NoError(t, err)
	return uint64(fi.Size()) // #nosec G115 -- a file size is not negative
}

// The child's cells: one line "CELL <name> ok" each, counted by the parent.
var fsizeCells = []struct {
	target, how string
	limit       func(t *testing.T, dir string) uint64
}{
	// half a record fits: the append is cut short, then refused
	{realAnchor, hwShortAppend, func(t *testing.T, dir string) uint64 {
		return fileSize(t, filepath.Join(dir, journal.AnchorFile)) + journal.AnchorRecordSize/2
	}},
	// nothing fits
	{realAnchor, hwRefusedAppend, func(t *testing.T, dir string) uint64 { return fileSize(t, filepath.Join(dir, journal.AnchorFile)) }},
	// the anchor log and the small files fit, the pages of the store do not
	{realDatabase, hwRefusedPages, func(t *testing.T, dir string) uint64 {
		return fileSize(t, filepath.Join(dir, journal.AnchorFile)) + 8*journal.AnchorRecordSize
	}},
}

// TestMaintenanceWriteFaults_FileSizeLimitChild runs in the child process
// only: the limit stays with the process, which ends when the test does.
func TestMaintenanceWriteFaults_FileSizeLimitChild(t *testing.T) {
	if os.Getenv(childEnv) == "" {
		t.Skip("runs as the child of TestMaintenanceWriteFaults_FileSizeLimit")
	}
	signal.Ignore(syscall.SIGXFSZ) // the write fails with EFBIG instead
	for _, op := range fcOps {
		for _, cell := range fsizeCells {
			runReal(t, op, cell.target, cell.how, func(c *fcCase) func() {
				return fsizeLimit(t, cell.limit(t, c.h.dir))
			}, func(c *fcCase) {
				// the cut-short append really left half a record in the file
				if cell.how == hwShortAppend {
					require.EqualValues(t, journal.AnchorRecordSize/2, fileSize(t, filepath.Join(c.h.dir, journal.AnchorFile))%journal.AnchorRecordSize)
				}
			})
			fmt.Println("CELL", op.name+"/"+cell.target+"/"+cell.how, "ok") // the parent counts these lines
		}
	}
}

func TestMaintenanceWriteFaults_FileSizeLimit(t *testing.T) {
	if os.Getenv(childEnv) != "" {
		t.Skip("the child runs the cells")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestMaintenanceWriteFaults_FileSizeLimitChild$", "-test.count=1") // #nosec G204 -- the test binary itself
	cmd.Env = append(os.Environ(), childEnv+"=1")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "the child process failed:\n%s", out)
	lines := 0
	for _, l := range strings.Split(string(out), "\n") {
		if strings.HasPrefix(l, "CELL ") && strings.HasSuffix(l, " ok") {
			lines++
		}
	}
	require.Equal(t, len(fcOps)*len(fsizeCells), lines, "the child did not run every cell:\n%s", out)
}
