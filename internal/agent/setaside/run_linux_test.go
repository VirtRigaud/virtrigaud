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
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/enrol"
	"github.com/projectbeskar/virtrigaud/internal/agent/executor/none"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostcheck"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
)

const testHostURI = "spiffe://test.example/virtrigaud/host/ns/host-a"

// oldEpoch is the start epoch of the old store's enrolment.
const oldEpoch = 5

func id(b byte) []byte { return slices.Repeat([]byte{b}, 16) }

// record is an enrolment record with id b at a start epoch.
func record(b byte, epoch uint64) hostidentity.Record {
	return hostidentity.Record{EnrolmentID: id(b), ProviderUID: "p", InstallID: id(9), Mode: hostidentity.ModeIdentity, StartEpoch: epoch}
}

// env is a state directory with a store of enrolment 1 at oldEpoch.
type env struct {
	t   *testing.T
	dir string
	o   Options
}

func newEnv(t *testing.T) *env {
	t.Helper()
	e := &env{t: t, dir: filepath.Join(t.TempDir(), "state")}
	must(t, os.MkdirAll(filepath.Join(e.dir, pkiName), 0o700))
	e.write(hostcheck.HostMarkerFile, testHostURI, 0o600)
	e.withStore(func(st *opstore.Store) {
		must(t, st.EstablishContinuity(context.Background()))
		must(t, st.Enrol(context.Background(), opstore.Enrolment{ID: id(1), ProviderUID: "p", HostID: "host-a", InstallID: id(9), StartEpoch: oldEpoch}))
	})
	must(t, enrol.WriteStartEpoch(filepath.Join(e.dir, pkiName), oldEpoch))
	// What an executor and the binding locks leave beside the store.
	must(t, os.MkdirAll(filepath.Join(e.dir, "witness", "0101", "ab"), 0o700))
	e.write("witness/0101/ab/w1", "witness", 0o600)
	must(t, os.MkdirAll(filepath.Join(e.dir, "cloudhypervisor-executor", "vms"), 0o700))
	e.write("cloudhypervisor-executor/vms/vm-1.json", "{}", 0o640)
	must(t, os.Mkdir(filepath.Join(e.dir, "locks"), 0o750))
	e.write("locks/bindings.lock", "", 0o600)
	clock := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	e.o = Options{StateDir: e.dir, PKIDir: filepath.Join(e.dir, pkiName), UID: uint32(os.Getuid()), HostURI: testHostURI, // #nosec G115 -- a uid
		Staged: record(2, oldEpoch+1), ScopeEmpty: func() error { return nil },
		MountOf: func(string) (hostcheck.Mount, error) { return hostcheck.Mount{MountPoint: "/"}, nil },
		Now:     func() time.Time { clock = clock.Add(time.Second); return clock }}
	return e
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func (e *env) write(name, content string, mode fs.FileMode) {
	e.t.Helper()
	p := filepath.Join(e.dir, name)
	must(e.t, os.WriteFile(p, []byte(content), mode))
	must(e.t, os.Chmod(p, mode))
}

// withStore opens the store as the agent would, without the start check.
func (e *env) withStore(fn func(st *opstore.Store)) {
	e.t.Helper()
	st, err := opstore.Open(context.Background(), opstore.Options{Journal: journal.Options{Dir: e.dir}, Executor: none.Executor{}})
	must(e.t, err)
	defer func() { _ = st.Close() }()
	fn(st)
}

func (e *env) quarantine() *env {
	e.t.Helper()
	e.withStore(func(st *opstore.Store) { st.Journal().Quarantine(journal.LostIOError, "test") })
	return e
}

// tree describes every entry below dir but those in skip: type, mode, owner,
// content or link target.
func tree(t *testing.T, dir string, skip ...string) map[string]string {
	t.Helper()
	out := map[string]string{}
	must(t, filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || p == dir {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		if slices.Contains(skip, rel) || strings.HasPrefix(rel, recordTempPrefix) {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		fi, err := os.Lstat(p)
		if err != nil {
			return err
		}
		st, ok := fi.Sys().(*syscall.Stat_t)
		if !ok {
			return errors.New("no stat")
		}
		desc := fmt.Sprintf("%v uid=%d ino=%d", fi.Mode(), st.Uid, st.Ino)
		switch {
		case fi.Mode().IsRegular():
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			desc += fmt.Sprintf(" %x", sha256.Sum256(b))
		case fi.Mode()&fs.ModeSymlink != 0:
			l, _ := os.Readlink(p)
			desc += " -> " + l
		}
		out[rel] = desc
		return nil
	}))
	return out
}

// kept are the entries that stay, for tree's skip.
var kept = []string{hostcheck.HostMarkerFile, pkiName, journal.LockFile, RecordFile, ArchiveRoot, lostFound}

func (e *env) old() map[string]string { return tree(e.t, e.dir, kept...) }

func sameTree(t *testing.T, when string, got, want map[string]string) {
	t.Helper()
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: %s is %q, want %q", when, k, got[k], v)
		}
	}
	for k := range got {
		if _, ok := want[k]; !ok {
			t.Errorf("%s: unexpected %s", when, k)
		}
	}
}

// archives lists the archive directories.
func (e *env) archives() []string {
	entries, err := os.ReadDir(filepath.Join(e.dir, ArchiveRoot))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		e.t.Fatal(err)
	}
	var out []string
	for _, en := range entries {
		if en.IsDir() { // the rest are copies of the record
			out = append(out, en.Name())
		}
	}
	return out
}

// checkSetAside verifies the finished state: the archive is the old store,
// inode for inode, nothing but the kept entries is left, and the agent starts
// a fresh store with the new certificate only.
func (e *env) checkSetAside(archive string, want map[string]string) {
	t := e.t
	t.Helper()
	sameTree(t, "archive", tree(t, archive), want)
	if left := e.old(); len(left) != 0 {
		t.Errorf("left in the state directory: %v", left)
	}
	for _, name := range []string{hostcheck.HostMarkerFile, pkiName + "/" + enrol.FileStartEpoch} {
		if _, err := os.Lstat(filepath.Join(e.dir, name)); err != nil {
			t.Errorf("%s did not stay: %v", name, err)
		}
	}
	if err := e.start(record(1, oldEpoch)); !errors.Is(err, ErrOldEnrolment) {
		t.Errorf("start with the old certificate: %v", err)
	}
	if err := e.start(record(3, oldEpoch)); !errors.Is(err, ErrOldEnrolment) {
		t.Errorf("start with another enrolment at the old epoch: %v", err)
	}
	if err := e.start(e.o.Staged); err != nil {
		t.Errorf("start with the new certificate: %v", err)
	}
	st, err := journal.Inspect(nil, e.dir, nil)
	if err != nil || st.Quarantined || !st.StoreRead {
		t.Errorf("the fresh store: %+v %v", st, err)
	}
}

// start opens the store as the agent does with a certificate of cert.
func (e *env) start(cert hostidentity.Record) error {
	st, err := journal.Open(context.Background(), journal.Options{Dir: e.dir,
		BeforeOpen: func() error { return CheckStart(e.dir, e.o.UID, cert) }})
	if err != nil {
		return err
	}
	return st.Close()
}

func TestSetAsideMovesTheWholeStore(t *testing.T) {
	e := newEnv(t).quarantine()
	outside := filepath.Join(t.TempDir(), "outside")
	must(t, os.WriteFile(outside, []byte("x"), 0o600))
	must(t, os.Symlink(outside, filepath.Join(e.dir, "a-link")))
	must(t, os.Symlink("/nonexistent/dir", filepath.Join(e.dir, "a-dangling-link")))
	must(t, unix.Mkfifo(filepath.Join(e.dir, "a-fifo"), 0o600))
	e.write("state.db.unfinished-12", "", 0o400)
	want := e.old()

	dry := e.o
	dry.DryRun = true
	res, err := Run(dry)
	must(t, err)
	if res.Reason != "io_error" || len(res.Moved) != len(topLevel(want)) || res.Moved[len(res.Moved)-1] != journal.QuarantineFile {
		t.Errorf("dry run: %+v", res)
	}
	sameTree(t, "after the dry run", e.old(), want)
	if a := e.archives(); len(a) != 0 {
		t.Errorf("the dry run made %v", a)
	}

	res, err = Run(e.o)
	must(t, err)
	if fi, err := os.Lstat(res.Archive); err != nil || fi.Mode() != fs.ModeDir|0o700 {
		t.Errorf("the archive: %v %v", fi, err)
	}
	if b, err := os.ReadFile(outside); err != nil || string(b) != "x" {
		t.Errorf("a link's target was touched: %q %v", b, err)
	}
	// Again, before the agent started: nothing to do.
	name := filepath.Base(res.Archive)
	rec, err := os.ReadFile(filepath.Join(e.dir, RecordFile))
	must(t, err)
	if b, err := os.ReadFile(filepath.Join(e.dir, ArchiveRoot, copyName(name))); err != nil || string(b) != string(rec) {
		t.Errorf("the copy of the record: %q %v, want %q", b, err, rec)
	}
	again, err := Run(e.o)
	if err != nil || !again.AlreadyDone || again.Archive != res.Archive {
		t.Errorf("a second run: %+v %v", again, err)
	}
	e.checkSetAside(res.Archive, want)
	// The fresh store is not quarantined: it is not set aside.
	if _, err := Run(e.o); !errors.Is(err, ErrRefused) {
		t.Errorf("a healthy fresh store was set aside: %v", err)
	}
	// Later it is quarantined itself. The enrolments of both stores count.
	e.quarantine()
	if _, err := Run(e.o); err != nil {
		t.Errorf("the second store never had the enrolment of the staged certificate: %v", err)
	}
	if err := CheckStart(e.dir, e.o.UID, record(1, 99)); !errors.Is(err, ErrOldEnrolment) {
		t.Errorf("the first store's enrolment is forgotten: %v", err)
	}
	if a := e.archives(); len(a) != 2 {
		t.Errorf("archives: %v", a)
	}
	sameTree(t, "the first archive after the second run", tree(t, res.Archive), want)
}

// topLevel counts the entries at the top of a tree.
func topLevel(tr map[string]string) []string {
	var out []string
	for k := range tr {
		if !strings.Contains(k, "/") {
			out = append(out, k)
		}
	}
	return out
}

// TestSetAsideRefusals: each refusal says why, and changes nothing.
func TestSetAsideRefusals(t *testing.T) {
	corrupt := func(e *env, name string) {
		p := filepath.Join(e.dir, name)
		fi, err := os.Stat(p)
		must(e.t, err)
		must(e.t, os.WriteFile(p, slices.Repeat([]byte{0xff}, int(fi.Size())), 0o600))
	}
	for name, tc := range map[string]struct {
		healthy bool
		edit    func(e *env)
		want    string
	}{
		"not quarantined": {healthy: true, want: "no quarantine record"},
		"no store": {edit: func(e *env) {
			for _, n := range journal.StoreFiles() {
				must(e.t, os.RemoveAll(filepath.Join(e.dir, n)))
			}
		}, want: "no operation store"},
		"a VM process":                        {edit: func(e *env) { e.o.ScopeEmpty = func() error { return errScopeBusy } }, want: "VM scope is not empty"},
		"the same enrolment":                  {edit: func(e *env) { e.o.Staged = record(1, oldEpoch) }, want: "used before"},
		"the same enrolment at a later epoch": {edit: func(e *env) { e.o.Staged = record(1, oldEpoch+1) }, want: "used before"},
		"the store's epoch": {edit: func(e *env) {
			must(e.t, os.Remove(filepath.Join(e.o.PKIDir, enrol.FileStartEpoch)))
			e.o.Staged = record(2, oldEpoch)
		}, want: "last start epoch is 5"},
		"the recorded epoch of an unreadable store": {edit: func(e *env) {
			corrupt(e, journal.StoreFile)
			e.o.Staged = record(2, oldEpoch)
		}, want: "last start epoch is 5"},
		"the marker's enrolment of an unreadable store": {edit: func(e *env) {
			corrupt(e, journal.StoreFile)
			e.o.Staged = record(1, oldEpoch+1)
		}, want: "used before"},
		"an unreadable store without a marker": {edit: func(e *env) {
			corrupt(e, journal.StoreFile)
			must(e.t, os.Remove(filepath.Join(e.dir, journal.MarkerFile)))
		}, want: "cannot be shown"},
		"no epoch is known": {edit: func(e *env) {
			corrupt(e, journal.StoreFile)
			must(e.t, os.Remove(filepath.Join(e.o.PKIDir, enrol.FileStartEpoch)))
		}, want: "cannot be shown"},
		"an unreadable record":     {edit: func(e *env) { e.write(RecordFile, "{}", 0o600) }, want: ErrRecord.Error()},
		"a record others can read": {edit: func(e *env) { e.write(RecordFile, "{}", 0o644) }, want: ErrRecord.Error()},
		"a mount point": {edit: func(e *env) {
			e.o.MountOf = func(p string) (hostcheck.Mount, error) {
				if filepath.Base(p) == "locks" {
					return hostcheck.Mount{MountPoint: p}, nil
				}
				return hostcheck.Mount{MountPoint: "/"}, nil
			}
		}, want: "is a mount point"},
		"an unreadable mount table": {edit: func(e *env) {
			e.o.MountOf = func(string) (hostcheck.Mount, error) { return hostcheck.Mount{}, errors.New("no table") }
		}, want: "no table"},
		"a directory that cannot move": {edit: func(e *env) {
			p := filepath.Join(e.dir, "locks")
			must(e.t, os.Chmod(p, 0o500))                  // #nosec G302 -- the point of the test
			e.t.Cleanup(func() { _ = os.Chmod(p, 0o700) }) // #nosec G302 -- a directory
		}, want: "mode 0500"},
		"a linked archive root": {edit: func(e *env) { must(e.t, os.Symlink(e.t.TempDir(), filepath.Join(e.dir, ArchiveRoot))) }, want: "is not a directory"},
		"another user's file":   {edit: func(e *env) { e.o.UID++ }, want: "not"},
		"a full disk":           {edit: func(e *env) { e.o.fs = &faultFS{free: minFree - 1} }, want: "bytes are free"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			if !tc.healthy {
				e.quarantine()
			}
			if tc.edit != nil {
				tc.edit(e)
			}
			want := tree(t, e.dir)
			for _, dry := range []bool{true, false} {
				e.o.DryRun = dry
				_, err := Run(e.o)
				if !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), tc.want) {
					t.Errorf("dry run %v: %v, want %q", dry, err, tc.want)
				}
			}
			sameTree(t, "after the refusal", tree(t, e.dir), want)
		})
	}
}

// TestSetAsideHoldsTheLock: a running agent refuses the command, and nothing
// can open the store while the command works.
func TestSetAsideHoldsTheLock(t *testing.T) {
	e := newEnv(t).quarantine()
	e.withStore(func(*opstore.Store) {
		if _, err := Run(e.o); !errors.Is(err, ErrRefused) || !errors.Is(err, journal.ErrLocked) {
			t.Errorf("with an agent: %v", err)
		}
	})
	want := e.old()
	e.o.ScopeEmpty = func() error {
		if err := e.start(e.o.Staged); !errors.Is(err, journal.ErrLocked) {
			t.Errorf("the store opened during the command: %v", err)
		}
		return nil
	}
	res, err := Run(e.o)
	must(t, err)
	e.checkSetAside(res.Archive, want)
}

// TestSetAsideDamagedStore: a store that cannot be read is set aside on the
// evidence beside it, and one whose store file is gone too.
func TestSetAsideDamagedStore(t *testing.T) {
	for name, edit := range map[string]func(e *env){
		"corrupt": func(e *env) {
			must(e.t, os.WriteFile(filepath.Join(e.dir, journal.StoreFile), slices.Repeat([]byte{0xff}, 1<<16), 0o600))
		},
		"missing": func(e *env) { must(e.t, os.Remove(filepath.Join(e.dir, journal.StoreFile))) },
		"only the anchor log's record": func(e *env) {
			must(e.t, os.Remove(filepath.Join(e.dir, journal.QuarantineFile)))
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t).quarantine()
			edit(e)
			want := e.old()
			res, err := Run(e.o)
			must(t, err)
			e.checkSetAside(res.Archive, want)
		})
	}
}

// TestSetAsideAfterTheCertificateWasInstalled: a host on which the re-key's
// certificate was put on the quarantined store already can be recovered: the
// store never had that enrolment. It is not, when nothing shows that.
func TestSetAsideAfterTheCertificateWasInstalled(t *testing.T) {
	st := journal.OfflineState{StoreErr: errors.New("damaged")}
	e := newEnv(t)
	ev, err := gather(e.o, st, opstore.EnrolmentHistory{}, nil)
	must(t, err)
	ev.installed = true
	if err := ev.checkStaged(e.o.Staged); err == nil || !strings.Contains(err.Error(), "cannot be shown") {
		t.Errorf("an installed certificate without evidence: %v", err)
	}
	st.MarkerRead, st.Marker.EnrolmentID = true, id(1)
	ev, err = gather(e.o, st, opstore.EnrolmentHistory{}, nil)
	must(t, err)
	ev.installed = true
	if err := ev.checkStaged(e.o.Staged); err != nil {
		t.Errorf("an installed certificate the store never had: %v", err)
	}
}

// errCrash stands for the process being killed.
var errCrash = errors.New("crash")

// faultFS fails, or crashes before or after, the n-th change.
type faultFS struct {
	osFS
	free       uint64
	at, n      int
	err        error
	crashAfter bool
	log        []string
}

func (f *faultFS) step(what string, do func() error) error {
	f.n++
	f.log = append(f.log, what)
	if f.n != f.at {
		return do()
	}
	if f.err != nil {
		return f.err
	}
	if f.crashAfter {
		_ = do()
	}
	panic(errCrash)
}

func (f *faultFS) Free(dir int) (uint64, error) {
	if f.free != 0 {
		return f.free, nil
	}
	return f.osFS.Free(dir)
}
func (f *faultFS) SyncAll(d int) error {
	return f.step("syncfs", func() error { return f.osFS.SyncAll(d) })
}
func (f *faultFS) SyncDir(d int) error {
	return f.step("sync", func() error { return f.osFS.SyncDir(d) })
}
func (f *faultFS) Mkdir(d int, n string) error {
	return f.step("mkdir "+n, func() error { return f.osFS.Mkdir(d, n) })
}
func (f *faultFS) Move(d int, n string, to int, tn string) error {
	return f.step("move "+n, func() error { return f.osFS.Move(d, n, to, tn) })
}
func (f *faultFS) WriteFile(d int, n string, b []byte) error {
	return f.step("write", func() error { return f.osFS.WriteFile(d, n, b) })
}
func (f *faultFS) Replace(d int, n, over string) error {
	return f.step("replace", func() error { return f.osFS.Replace(d, n, over) })
}

// runCrashing runs with a crash at a step, and reports whether it crashed.
func runCrashing(o Options, f *faultFS) (crashed bool, err error) {
	defer func() {
		if r := recover(); r != nil {
			if r != errCrash {
				panic(r)
			}
			crashed = true
		}
	}()
	o.fs = f
	_, err = Run(o)
	return false, err
}

// copyDir copies dir as it is, for a look that changes it.
func copyDir(t *testing.T, dir string) string {
	t.Helper()
	to := filepath.Join(t.TempDir(), "copy")
	if out, err := exec.Command("cp", "-a", dir, to).CombinedOutput(); err != nil {
		t.Fatalf("cp: %v\n%s", err, out)
	}
	return to
}

// checkBetween verifies a state the command left before it finished: no
// fresh store can start there, with any certificate, and even an agent that
// knew nothing of the record would find a lost store, as long as any of the
// old store's own files is left.
func (e *env) checkBetween(when string) {
	t := e.t
	t.Helper()
	_, found, err := ReadRecord(e.dir, e.o.UID)
	if err != nil {
		t.Fatalf("%s: %v", when, err)
	}
	copied := copyDir(t, e.dir)
	st, err := journal.Open(context.Background(), journal.Options{Dir: copied,
		BeforeOpen: func() error { return CheckStart(copied, e.o.UID, e.o.Staged) }})
	if found != errors.Is(err, ErrIncomplete) {
		t.Errorf("%s: a start with the new certificate, record %v: %v", when, found, err)
	}
	if err == nil {
		if s, _ := st.State(); s != journal.StateLost {
			t.Errorf("%s: the store starts %v, want lost", when, s)
		}
		_ = st.Close()
	}
	files := false
	for _, n := range journal.StoreFiles() {
		if _, err := os.Lstat(filepath.Join(e.dir, n)); err == nil {
			files = true
		}
	}
	if left := e.old(); !files && len(left) != 0 {
		t.Errorf("%s: the store's own files are gone and %v is left", when, left)
	}
	if files {
		copied = copyDir(t, e.dir)
		st, err := journal.Open(context.Background(), journal.Options{Dir: copied})
		must(t, err)
		if s, _ := st.State(); s != journal.StateLost {
			t.Errorf("%s: without the record the store starts %v, want lost", when, s)
		}
		_ = st.Close()
	}
}

// TestSetAsideCrashAtEveryStep: the process dies before or after each change
// it makes. No agent can start on what is left as on a fresh store, and
// running the command again finishes, with everything in one archive.
func TestSetAsideCrashAtEveryStep(t *testing.T) {
	for _, quarantineFile := range []bool{true, false} {
		for _, after := range []bool{false, true} {
			for at := 1; ; at++ {
				e := newEnv(t).quarantine()
				if !quarantineFile { // only the anchor log and the store hold the reason
					must(t, os.Remove(filepath.Join(e.dir, journal.QuarantineFile)))
				}
				want := e.old()
				f := &faultFS{at: at, crashAfter: after}
				crashed, err := runCrashing(e.o, f)
				if !crashed {
					must(t, err)
					if at < 20 {
						t.Fatalf("only %d steps: %v", at, f.log)
					}
					break
				}
				when := fmt.Sprintf("crash at %d (%s, after %v, quarantine file %v)", at, f.log[at-1], after, quarantineFile)
				rec, found, _ := ReadRecord(e.dir, e.o.UID)
				if !found || rec.Phase != phaseMoved {
					e.checkBetween(when)
				}
				res, err := Run(e.o)
				if err != nil {
					t.Fatalf("%s: run again: %v", when, err)
				}
				if found && !res.Resumed && !res.AlreadyDone {
					t.Errorf("%s: the second run did not go on with the first: %+v", when, res)
				}
				got := tree(t, res.Archive)
				for k := range got { // a record that was being written
					if strings.HasPrefix(k, recordTempPrefix) {
						delete(got, k)
					}
				}
				sameTree(t, when, got, want)
				if left := e.old(); len(left) != 0 {
					t.Errorf("%s: left: %v", when, left)
				}
				if err := e.start(e.o.Staged); err != nil {
					t.Errorf("%s: start: %v", when, err)
				}
				if err := e.start(record(1, oldEpoch)); !errors.Is(err, ErrOldEnrolment) {
					t.Errorf("%s: start with the old certificate: %v", when, err)
				}
			}
		}
	}
}

// TestSetAsideFaultAtEveryStep: a full or failing disk at each change. The
// command either refuses with the store as it was, or says that it must be
// run again, and then finishes.
func TestSetAsideFaultAtEveryStep(t *testing.T) {
	for _, fault := range []error{unix.ENOSPC, unix.EIO} {
		for at := 1; ; at++ {
			e := newEnv(t).quarantine()
			want := e.old()
			o := e.o
			f := &faultFS{at: at, err: fault}
			o.fs = f
			_, err := Run(o)
			if err == nil {
				break
			}
			when := fmt.Sprintf("%v at %d (%s)", fault, at, f.log[at-1])
			rec, found, rerr := ReadRecord(e.dir, e.o.UID)
			must(t, rerr)
			switch {
			case !errors.Is(err, fault):
				t.Errorf("%s: the cause is not named: %v", when, err)
			case errors.Is(err, ErrRefused):
				if found || errors.Is(err, ErrIncomplete) {
					t.Errorf("%s: refused, but record %v: %v", when, found, err)
				}
				sameTree(t, when, e.old(), want)
				if a := e.archives(); len(a) != 0 {
					t.Errorf("%s: a refusal left %v", when, a)
				}
			case !errors.Is(err, ErrIncomplete) || !found || !strings.Contains(err.Error(), Command):
				t.Errorf("%s: record %v: %v", when, found, err)
			}
			if rec.Phase != phaseMoved { // only the last sync failed
				e.checkBetween(when)
			}
			res, err := Run(e.o)
			if err != nil {
				t.Fatalf("%s: run again: %v", when, err)
			}
			got := tree(t, res.Archive)
			sameTree(t, when, got, want)
		}
	}
}

// TestSetAsideNeverReplacesInTheArchive: what a refused start of the agent
// made again in the meantime goes beside what the archive has, and an archive
// directory that exists is not written to.
func TestSetAsideNeverReplacesInTheArchive(t *testing.T) {
	e := newEnv(t).quarantine()
	e.write("aaa-file", "first", 0o600)
	want := e.old()
	// 18 steps in: past the record, a few entries have moved.
	f := &faultFS{at: 18}
	if crashed, err := runCrashing(e.o, f); !crashed {
		t.Fatalf("no crash: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(e.dir, "aaa-file")); err == nil {
		t.Fatalf("the crash came before the first moves: %v", f.log)
	}
	e.write("aaa-file", "second", 0o600)
	res, err := Run(e.o)
	must(t, err)
	got := tree(t, res.Archive)
	if b, err := os.ReadFile(filepath.Join(res.Archive, "aaa-file.2")); err != nil || string(b) != "second" {
		t.Errorf("the second file: %q %v", b, err)
	}
	delete(got, "aaa-file.2")
	sameTree(t, "archive", got, want)

	// An archive of the same name.
	e = newEnv(t).quarantine()
	fixed := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	e.o.Now = func() time.Time { return fixed }
	dry := e.o
	dry.DryRun = true
	res, err = Run(dry)
	must(t, err)
	must(t, os.MkdirAll(res.Archive, 0o700))
	must(t, os.WriteFile(filepath.Join(res.Archive, "evidence"), []byte("old"), 0o600))
	before := tree(t, e.dir)
	if _, err := Run(e.o); !errors.Is(err, ErrRefused) || !errors.Is(err, unix.EEXIST) {
		t.Errorf("an existing archive: %v", err)
	}
	sameTree(t, "after the refusal", tree(t, e.dir), before)
}

// TestCheckInstall: a certificate is not installed on a quarantined store, or
// on one that is half set aside; a store that is sound, set aside or not there
// does not stop it. The store of a running agent is judged by the files.
func TestCheckInstall(t *testing.T) {
	e := newEnv(t)
	uid := e.o.UID
	must(t, CheckInstall(nil, e.dir, uid))
	e.withStore(func(st *opstore.Store) {
		must(t, CheckInstall(nil, e.dir, uid))
		st.Journal().Quarantine(journal.LostRolledBack, "test")
		if err := CheckInstall(nil, e.dir, uid); !errors.Is(err, ErrQuarantined) || !strings.Contains(err.Error(), Command) {
			t.Errorf("a quarantine of a running agent: %v", err)
		}
	})
	if err := CheckInstall(nil, e.dir, uid); !errors.Is(err, ErrQuarantined) {
		t.Errorf("a quarantined store: %v", err)
	}
	if crashed, err := runCrashing(e.o, &faultFS{at: 18}); !crashed {
		t.Fatal(err)
	}
	if err := CheckInstall(nil, e.dir, uid); !errors.Is(err, ErrIncomplete) {
		t.Errorf("half set aside: %v", err)
	}
	if _, err := Run(e.o); err != nil {
		t.Fatal(err)
	}
	must(t, CheckInstall(nil, e.dir, uid))
	must(t, CheckInstall(nil, t.TempDir(), uid))
}

func TestInStateDir(t *testing.T) {
	for path, want := range map[string]bool{
		"/var/lib/agent/new.pem": true, "/var/lib/agent/x/new.pem": true, "/var/lib/agent": true,
		"/var/lib/agent/pki/new.pem": false, "/var/lib/agent2/new.pem": false, "/run/new.pem": false,
	} {
		if got := InStateDir("/var/lib/agent", path); got != want {
			t.Errorf("%s: %v", path, got)
		}
	}
}
