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

package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/client"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/hostsuppb"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/wire"
	"github.com/projectbeskar/virtrigaud/internal/agent/launcher/profile"
)

// Short names of the runtime enums.
const (
	fLauncher = pb.RuntimeFile_RUNTIME_FILE_LAUNCHER
	fCH       = pb.RuntimeFile_RUNTIME_FILE_CLOUD_HYPERVISOR
	fFirmware = pb.RuntimeFile_RUNTIME_FILE_CLOUD_HYPERVISOR_FIRMWARE
	fQemuImg  = pb.RuntimeFile_RUNTIME_FILE_QEMU_IMG

	rDirectory  = pb.RuntimeFileReason_RUNTIME_FILE_REASON_DIRECTORY
	rSymlink    = pb.RuntimeFileReason_RUNTIME_FILE_REASON_SYMLINK
	rNotRegular = pb.RuntimeFileReason_RUNTIME_FILE_REASON_NOT_REGULAR
	rOwner      = pb.RuntimeFileReason_RUNTIME_FILE_REASON_OWNER
	rMode       = pb.RuntimeFileReason_RUNTIME_FILE_REASON_MODE
	rTooLarge   = pb.RuntimeFileReason_RUNTIME_FILE_REASON_TOO_LARGE
	rChanged    = pb.RuntimeFileReason_RUNTIME_FILE_REASON_CHANGED
	rDigest     = pb.RuntimeFileReason_RUNTIME_FILE_REASON_LAUNCHER_DIGEST
	rHelper     = pb.RuntimeFileReason_RUNTIME_FILE_REASON_HELPER_CHANGED
	rIdentity   = pb.RuntimeFileReason_RUNTIME_FILE_REASON_HELPER_IDENTITY
)

// runtimeTree is an installation of the runtime files below a test-owned
// root, at their compiled paths.
type runtimeTree struct {
	t     *testing.T
	root  string
	check *runtimeCheck
	paths map[pb.RuntimeFile]string
	sums  map[pb.RuntimeFile][]byte
}

func newRuntimeTree(t *testing.T) *runtimeTree {
	t.Helper()
	tr := &runtimeTree{t: t, root: t.TempDir(), paths: map[pb.RuntimeFile]string{}, sums: map[pb.RuntimeFile][]byte{}}
	tr.do(os.Chmod(tr.root, 0o755))
	tr.check = newRuntimeCheck(launcherCheck{path: LauncherPath})
	place := func(f pb.RuntimeFile, path string, mode uint32) string {
		p := filepath.Join(tr.root, path)
		tr.do(os.MkdirAll(filepath.Dir(p), 0o755))
		for d := filepath.Dir(p); d != tr.root; d = filepath.Dir(d) {
			tr.do(os.Chmod(d, 0o755)) // whatever the umask
		}
		content := []byte("content of " + f.String())
		tr.do(os.WriteFile(p, content, 0o600))
		tr.do(unix.Chmod(p, mode))
		sum := sha256.Sum256(content)
		tr.paths[f], tr.sums[f] = p, sum[:]
		return p
	}
	launcher := place(fLauncher, LauncherPath, 0o755)
	tr.check.launcher = launcherCheck{path: launcher, pin: tr.sums[fLauncher], owner: uint32(os.Getuid()), chainRoot: tr.root} // #nosec G115 -- a uid
	for f, rf := range tr.check.files {
		rf.path = place(f, rf.path, rf.modes[0])
		tr.check.files[f] = rf
	}
	return tr
}

func (tr *runtimeTree) do(err error) {
	tr.t.Helper()
	if err != nil {
		tr.t.Fatal(err)
	}
}

// tick waits until the file system's clock is past the last change of path, so
// that another change of it shows in its ctime.
func (tr *runtimeTree) tick(path string) {
	tr.t.Helper()
	var st unix.Stat_t
	tr.do(unix.Lstat(path, &st))
	scratch := filepath.Join(tr.t.TempDir(), "scratch")
	waitFor(tr.t, "the file system clock", func() bool {
		tr.do(os.WriteFile(scratch, []byte("x"), 0o600))
		var now unix.Stat_t
		tr.do(unix.Stat(scratch, &now))
		return now.Ctim.Nano() > st.Ctim.Nano()
	})
}

// backend returns a vmm backend that checks this tree, its SPAWN included.
func (tr *runtimeTree) backend(omod func(*VMMOptions)) *spawnHarness {
	return newSpawnHarnessOpts(tr.t, nil, func(o *VMMOptions) {
		o.runtime = tr.check
		o.verifyLauncher = tr.check.launcher.open
		if omod != nil {
			omod(o)
		}
	})
}

// result is one file's outcome.
type result struct {
	state  pb.RuntimeFileState
	reason pb.RuntimeFileReason
}

var (
	resOK     = result{state: pb.RuntimeFileState_RUNTIME_FILE_STATE_OK}
	resAbsent = result{state: pb.RuntimeFileState_RUNTIME_FILE_STATE_ABSENT}
)

func resRefused(r pb.RuntimeFileReason) result {
	return result{state: pb.RuntimeFileState_RUNTIME_FILE_STATE_REFUSED, reason: r}
}

// expectRuntime checks a report: every file once and in order, each result
// well formed, OK with its digest except for the files in want.
func (tr *runtimeTree) expectRuntime(o runtimeOutcome, want map[pb.RuntimeFile]result) {
	tr.t.Helper()
	if o.status != pb.Status_OK || o.reason != "" {
		tr.t.Fatalf("CHECK_RUNTIME: %s/%q (%v)", o.status, o.reason, o.err)
	}
	files := role.RuntimeFiles()
	if len(o.report.GetFiles()) != len(files) {
		tr.t.Fatalf("%d files reported", len(o.report.GetFiles()))
	}
	refused := 0
	for i, f := range o.report.GetFiles() {
		w, ok := want[f.GetFile()]
		if !ok {
			w = resOK
		}
		if w.state == pb.RuntimeFileState_RUNTIME_FILE_STATE_REFUSED {
			refused++
		}
		if f.GetFile() != files[i] || !role.ValidRuntimeResult(f) || f.GetState() != w.state || f.GetReason() != w.reason {
			tr.t.Errorf("%v, want %s %v (causes %v)", f, files[i], w, o.refusals)
		}
		if w == resOK && !bytes.Equal(f.GetSha256(), tr.sums[f.GetFile()]) {
			tr.t.Errorf("%s: digest %x", f.GetFile(), f.GetSha256())
		}
	}
	if len(o.refusals) != refused {
		tr.t.Errorf("%d causes for %d refused files: %v", len(o.refusals), refused, o.refusals)
	}
}

// TestCheckRuntimeCoversProfiles: the files checked are exactly the ones the
// compiled profiles run or hand over, at their paths, with the modes the
// launcher accepts; the selftest and test-only profiles are left out.
func TestCheckRuntimeCoversProfiles(t *testing.T) {
	want := map[string][]uint32{}
	for _, p := range profile.All() {
		if p.TestOnly || p.ID == profile.IDSelftest {
			continue
		}
		want[p.Workload.Path] = []uint32{0o711}
		for _, a := range p.Assets {
			want[a.Path] = []uint32{0o644, 0o444}
		}
	}
	h := newSpawnHarness(t, nil)
	c := h.b.o.runtime
	if len(c.files) != len(want) || len(c.files) != len(role.RuntimeFiles())-1 {
		t.Fatalf("%d files checked, %d in the profiles", len(c.files), len(want))
	}
	for f, rf := range c.files {
		if !slices.Equal(rf.modes, want[rf.path]) {
			t.Errorf("%s: %s with modes %o, want %o", f, rf.path, rf.modes, want[rf.path])
		}
	}
	// By default the owner is root and the check starts at "/".
	if c.launcher.path != LauncherPath || c.launcher.owner != 0 || c.launcher.chainRoot != "" {
		t.Errorf("launcher check %+v", c.launcher)
	}
}

// TestCheckRuntimeFiles: a good installation is OK with its digests; each
// defect of each file is reported for that file alone, and nothing about the
// helper changes.
func TestCheckRuntimeFiles(t *testing.T) {
	tr := newRuntimeTree(t)
	h := tr.backend(nil)
	tr.expectRuntime(h.b.checkRuntime(context.Background()), nil)

	only := func(r result) func(pb.RuntimeFile) map[pb.RuntimeFile]result {
		return func(f pb.RuntimeFile) map[pb.RuntimeFile]result { return map[pb.RuntimeFile]result{f: r} }
	}
	mode := func(m uint32) func(*runtimeTree, string) {
		return func(tr *runtimeTree, p string) { tr.do(unix.Chmod(p, m)) }
	}
	type tcase struct {
		name  string
		files []pb.RuntimeFile // nil: all
		mod   func(tr *runtimeTree, path string)
		want  func(f pb.RuntimeFile) map[pb.RuntimeFile]result
	}
	programs := []pb.RuntimeFile{fCH, fQemuImg}
	for _, tc := range []tcase{
		{"absent", nil, func(tr *runtimeTree, p string) { tr.do(os.Remove(p)) }, only(resAbsent)},
		{"symbolic link to a good file", nil, func(tr *runtimeTree, p string) {
			tr.do(os.Rename(p, p+".real"))
			tr.do(os.Symlink(p+".real", p))
		}, only(resRefused(rSymlink))},
		{"dangling symbolic link", nil, func(tr *runtimeTree, p string) {
			tr.do(os.Remove(p))
			tr.do(os.Symlink(p+".none", p))
		}, only(resRefused(rSymlink))},
		{"FIFO", nil, func(tr *runtimeTree, p string) {
			tr.do(os.Remove(p))
			tr.do(unix.Mkfifo(p, 0o711))
		}, only(resRefused(rNotRegular))},
		{"directory", nil, func(tr *runtimeTree, p string) {
			tr.do(os.Remove(p))
			tr.do(os.Mkdir(p, 0o711))
		}, only(resRefused(rNotRegular))},
		{"group writable", nil, mode(0o731), only(resRefused(rMode))},
		{"set-user-id", nil, mode(0o4711), only(resRefused(rMode))},
		{"program readable by its uid", programs, mode(0o755), only(resRefused(rMode))},
		{"program not readable by its owner", programs, mode(0o311), only(resRefused(rMode))},
		{"firmware executable", []pb.RuntimeFile{fFirmware}, mode(0o755), only(resRefused(rMode))},
		{"firmware read-only", []pb.RuntimeFile{fFirmware}, mode(0o444), only(resOK)},
		{"over the bound", nil, func(tr *runtimeTree, p string) {
			tr.do(os.Truncate(p, runtimeMaxBytes+1))
		}, only(resRefused(rTooLarge))},
		{"launcher over its bound", []pb.RuntimeFile{fLauncher}, func(tr *runtimeTree, p string) {
			tr.do(os.Truncate(p, launcherMaxBytes+1))
		}, only(resRefused(rTooLarge))},
		{"other launcher", []pb.RuntimeFile{fLauncher}, func(tr *runtimeTree, p string) {
			tr.do(os.WriteFile(p, []byte("another"), 0o600))
		}, only(resRefused(rDigest))},
	} {
		files := tc.files
		if files == nil {
			files = role.RuntimeFiles()
		}
		for _, f := range files {
			t.Run(tc.name+"/"+runtimeFileName(f), func(t *testing.T) {
				tr := newRuntimeTree(t)
				h := tr.backend(nil)
				tc.mod(tr, tr.paths[f])
				tr.expectRuntime(h.b.checkRuntime(context.Background()), tc.want(f))
				if h.b.draining.Load() {
					t.Error("the check started a drain")
				}
			})
		}
	}
}

// TestCheckRuntimeAtBound: a file of exactly the bound is hashed.
func TestCheckRuntimeAtBound(t *testing.T) {
	tr := newRuntimeTree(t)
	tr.do(os.Truncate(tr.paths[fQemuImg], 0))
	tr.do(os.Truncate(tr.paths[fQemuImg], runtimeMaxBytes))
	h := sha256.New()
	zero := make([]byte, 1<<20)
	for range runtimeMaxBytes >> 20 {
		_, _ = h.Write(zero)
	}
	tr.sums[fQemuImg] = h.Sum(nil)
	tr.expectRuntime(tr.backend(nil).b.checkRuntime(context.Background()), nil)
}

// TestCheckRuntimeDirectories: a component above a file that is writable by
// others, a symbolic link, not a directory or missing decides for every file
// below it.
func TestCheckRuntimeDirectories(t *testing.T) {
	all := func(r result) map[pb.RuntimeFile]result {
		return map[pb.RuntimeFile]result{fLauncher: r, fCH: r, fFirmware: r, fQemuImg: r}
	}
	below := func(r result) map[pb.RuntimeFile]result {
		return map[pb.RuntimeFile]result{fCH: r, fFirmware: r, fQemuImg: r}
	}
	for _, tc := range []struct {
		name, dir string
		mod       func(tr *runtimeTree, dir string)
		want      map[pb.RuntimeFile]result
	}{
		{"root writable by its group", "", func(tr *runtimeTree, d string) { tr.do(os.Chmod(d, 0o775)) }, all(resRefused(rDirectory))},
		{"parent writable by others", "usr/lib", func(tr *runtimeTree, d string) { tr.do(os.Chmod(d, 0o757)) }, all(resRefused(rDirectory))},
		{"sticky world-writable parent", "usr/lib/virtrigaud/runtimes", func(tr *runtimeTree, d string) {
			tr.do(unix.Chmod(d, 0o1777))
		}, below(resRefused(rDirectory))},
		{"linked parent", "usr/lib/virtrigaud/runtimes", func(tr *runtimeTree, d string) {
			tr.do(os.Rename(d, d+".real"))
			tr.do(os.Symlink(d+".real", d))
		}, below(resRefused(rSymlink))},
		{"parent is a file", "usr/lib/virtrigaud/runtimes", func(tr *runtimeTree, d string) {
			tr.do(os.RemoveAll(d))
			tr.do(os.WriteFile(d, nil, 0o600))
		}, below(resRefused(rDirectory))},
		{"missing parent", "usr/lib/virtrigaud/runtimes", func(tr *runtimeTree, d string) { tr.do(os.RemoveAll(d)) }, below(resAbsent)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr := newRuntimeTree(t)
			tc.mod(tr, filepath.Join(tr.root, tc.dir))
			tr.expectRuntime(tr.backend(nil).b.checkRuntime(context.Background()), tc.want)
		})
	}
	t.Run("other owner", func(t *testing.T) {
		tr := newRuntimeTree(t)
		tr.check.launcher.owner++
		tr.expectRuntime(tr.backend(nil).b.checkRuntime(context.Background()), all(resRefused(rDirectory)))
	})
}

// TestCheckRuntimeStatus: the owner, mode and size of a file, on statuses an
// unprivileged test cannot make (a file of another owner below directories of
// the right one).
func TestCheckRuntimeStatus(t *testing.T) {
	const reg = unix.S_IFREG
	for _, tc := range []struct {
		st   unix.Stat_t
		want pb.RuntimeFileReason
	}{
		{unix.Stat_t{Mode: reg | 0o711, Size: runtimeMaxBytes}, 0},
		{unix.Stat_t{Mode: reg | 0o711, Uid: 1000}, rOwner},
		{unix.Stat_t{Mode: reg | 0o2711}, rMode},
		{unix.Stat_t{Mode: reg | 0o1711}, rMode},
		{unix.Stat_t{Mode: reg | 0o710}, rMode},
		{unix.Stat_t{Mode: reg | 0o711, Size: runtimeMaxBytes + 1}, rTooLarge},
	} {
		err := checkFileStatus(&tc.st, workloadModes, 0)
		if (err == nil) != (tc.want == 0) || (err != nil && refusalReason(err) != tc.want) {
			t.Errorf("mode %o uid %d size %d: %v, want %s", tc.st.Mode, tc.st.Uid, tc.st.Size, err, tc.want)
		}
	}
	// The launcher's owner check, on its open file.
	tr := newRuntimeTree(t)
	f, err := os.Open(tr.paths[fLauncher])
	tr.do(err)
	defer func() { _ = f.Close() }()
	lc := tr.check.launcher
	lc.owner++
	if err := lc.checkFile(context.Background(), f); refusalReason(err) != rOwner || !errors.Is(err, ErrLauncherUnverified) {
		t.Errorf("launcher of another owner: %v", err)
	}
}

// TestCheckRuntimeLauncherAsSpawn: whatever is done to the launcher, the check
// accepts it exactly when SPAWN's own check does.
func TestCheckRuntimeLauncherAsSpawn(t *testing.T) {
	type state struct {
		name string
		mod  func(tr *runtimeTree, p string)
	}
	states := []state{{"good", func(*runtimeTree, string) {}}}
	for _, m := range []uint32{0o700, 0o711, 0o755, 0o500, 0o444, 0o775, 0o757, 0o4755, 0o2755, 0o1755} {
		states = append(states, state{"mode " + os.FileMode(m).String(), func(tr *runtimeTree, p string) { tr.do(unix.Chmod(p, m)) }})
	}
	states = append(states,
		state{"absent", func(tr *runtimeTree, p string) { tr.do(os.Remove(p)) }},
		state{"other content", func(tr *runtimeTree, p string) { tr.do(os.WriteFile(p, []byte("x"), 0o600)) }},
		state{"linked", func(tr *runtimeTree, p string) { tr.do(os.Rename(p, p+"2")); tr.do(os.Symlink(p+"2", p)) }},
		state{"linked parent", func(tr *runtimeTree, p string) {
			d := filepath.Dir(p)
			tr.do(os.Rename(d, d+"2"))
			tr.do(os.Symlink(d+"2", d))
		}},
		state{"writable parent", func(tr *runtimeTree, p string) { tr.do(os.Chmod(filepath.Dir(p), 0o775)) }},
		state{"no pin", func(tr *runtimeTree, _ string) { tr.check.launcher.pin = nil }},
		state{"other pin", func(tr *runtimeTree, _ string) { tr.check.launcher.pin = make([]byte, 32) }},
		state{"other owner", func(tr *runtimeTree, _ string) { tr.check.launcher.owner++ }},
	)
	accepted := 0
	for _, s := range states {
		tr := newRuntimeTree(t)
		s.mod(tr, tr.paths[fLauncher])
		f, serr := tr.check.launcher.open()
		if serr == nil {
			accepted++
			_ = f.Close()
		}
		sum, cerr := tr.check.launcherFile(context.Background())
		if (serr == nil) != (cerr == nil) {
			t.Errorf("%s: SPAWN's check %v, CHECK_RUNTIME's %v", s.name, serr, cerr)
		}
		if cerr == nil && !bytes.Equal(sum, tr.sums[fLauncher]) {
			t.Errorf("%s: digest %x", s.name, sum)
		}
	}
	if accepted == 0 || accepted == len(states) {
		t.Errorf("%d of %d states accepted", accepted, len(states))
	}
}

// TestCheckRuntimeHelperState: the launcher is refused while a SPAWN would be
// refused for the helper's own sake (binary changed or not identified); the
// other files do not depend on it. The check itself starts no drain, and a
// draining helper refuses the whole check.
func TestCheckRuntimeHelperState(t *testing.T) {
	ctx := context.Background()
	launcher := func(r result) map[pb.RuntimeFile]result { return map[pb.RuntimeFile]result{fLauncher: r} }

	tr := newRuntimeTree(t)
	h := tr.backend(nil)
	h.self.set(true)
	tr.expectRuntime(h.b.checkRuntime(ctx), launcher(resRefused(rHelper)))
	if h.b.draining.Load() {
		t.Error("the check started a drain")
	}
	h.self.set(false)
	h.b.selfErr = errFake
	tr.expectRuntime(h.b.checkRuntime(ctx), launcher(resRefused(rIdentity)))
	h.b.selfErr = nil

	// A launcher that changed: the check reports it, SPAWN refuses it and
	// drains; the draining helper then refuses the check.
	good, err := os.ReadFile(tr.paths[fLauncher])
	tr.do(err)
	tr.do(os.WriteFile(tr.paths[fLauncher], []byte("changed"), 0o600))
	tr.expectRuntime(h.b.checkRuntime(ctx), launcher(resRefused(rDigest)))
	if h.b.draining.Load() {
		t.Error("the check started a drain")
	}
	expectSpawn(t, "changed launcher", h.spawn(testOpID(1)), pb.Status_LAUNCHER_UNVERIFIED, role.ReasonLauncherDigest)
	tr.do(os.WriteFile(tr.paths[fLauncher], good, 0o600))
	tr.check.opened = func(f pb.RuntimeFile) { t.Errorf("a draining helper opened %s", f) }
	expectStopped(t, "draining", h.b.checkRuntime(ctx))

	// A check that finds the launcher good does not record it as verified: a
	// launcher no SPAWN and no start verified is no change that drains.
	tr = newRuntimeTree(t)
	p := tr.paths[fLauncher]
	tr.do(os.Rename(p, p+".later"))
	h = tr.backend(nil)
	tr.do(os.Rename(p+".later", p))
	tr.expectRuntime(h.b.checkRuntime(ctx), nil)
	if h.b.launcherVerified.Load() {
		t.Error("the check recorded the launcher as verified")
	}
}

// TestCheckRuntimeChangedWhileRead: a file that grows, shrinks, is rewritten,
// changes mode or is replaced after it was opened is refused, never hashed as
// if it were one file; and no more of it is read than its first size allows.
func TestCheckRuntimeChangedWhileRead(t *testing.T) {
	for name, mod := range map[string]func(tr *runtimeTree, p string){
		"grows": func(tr *runtimeTree, p string) {
			f, err := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0)
			tr.do(err)
			_, err = f.Write(make([]byte, 1<<20))
			tr.do(err)
			tr.do(f.Close())
		},
		"shrinks": func(tr *runtimeTree, p string) { tr.do(os.Truncate(p, 3)) },
		"rewritten in place": func(tr *runtimeTree, p string) {
			f, err := os.OpenFile(p, os.O_WRONLY, 0)
			tr.do(err)
			_, err = f.Write([]byte("CONTENT"))
			tr.do(err)
			tr.do(f.Close())
		},
		"mode": func(tr *runtimeTree, p string) { tr.do(unix.Chmod(p, 0o700)) },
		"replaced": func(tr *runtimeTree, p string) {
			tr.do(os.WriteFile(p+".new", []byte("new"), 0o600))
			tr.do(os.Rename(p+".new", p))
		},
		"replaced by a FIFO": func(tr *runtimeTree, p string) {
			tr.do(os.Remove(p))
			tr.do(unix.Mkfifo(p, 0o711))
		},
		"removed": func(tr *runtimeTree, p string) { tr.do(os.Remove(p)) },
	} {
		for _, f := range role.RuntimeFiles() {
			t.Run(name+"/"+runtimeFileName(f), func(t *testing.T) {
				tr := newRuntimeTree(t)
				h := tr.backend(nil)
				tr.do(unix.Chmod(tr.paths[f], map[bool]uint32{true: 0o711, false: 0o644}[f != fFirmware]))
				tr.check.opened = func(got pb.RuntimeFile) {
					if got == f {
						tr.tick(tr.paths[f])
						tr.do(unix.Chmod(filepath.Dir(tr.paths[f]), 0o755))
						mod(tr, tr.paths[f])
					}
				}
				tr.expectRuntime(h.b.checkRuntime(context.Background()), map[pb.RuntimeFile]result{f: resRefused(rChanged)})
			})
		}
	}
}

// expectStopped checks the answer of a helper that drains or stops.
func expectStopped(t *testing.T, what string, o runtimeOutcome) {
	t.Helper()
	if o.status != pb.Status_BUSY || o.reason != role.ReasonDraining || o.report != nil || !role.ValidReason(o.status, o.reason) {
		t.Errorf("%s: %+v", what, o)
	}
}

// TestCheckRuntimeParentSwapped: when the directory above a file is swapped
// for one with another good file, between the walk that checked it and the
// open, the file read is the one that was checked: the other's digest is never
// answered.
func TestCheckRuntimeParentSwapped(t *testing.T) {
	for _, f := range role.RuntimeFiles() {
		t.Run(runtimeFileName(f), func(t *testing.T) {
			tr := newRuntimeTree(t)
			h := tr.backend(nil)
			dir := filepath.Dir(tr.paths[f])
			other := dir + ".other"
			tr.do(os.Mkdir(other, 0o755))
			swapped := []byte("the swapped file")
			p := filepath.Join(other, filepath.Base(tr.paths[f]))
			tr.do(os.WriteFile(p, swapped, 0o600))
			mode := uint32(0o711)
			if f == fFirmware {
				mode = 0o644
			}
			tr.do(unix.Chmod(p, mode))
			exchange := func() {
				tr.do(unix.Renameat2(unix.AT_FDCWD, dir, unix.AT_FDCWD, other, unix.RENAME_EXCHANGE))
			}
			swaps := 0
			tr.check.walked = func(got pb.RuntimeFile) {
				if got == f {
					swaps++
					exchange()
				}
			}
			tr.check.opened = func(got pb.RuntimeFile) {
				if got == f {
					exchange()
				}
			}
			o := h.b.checkRuntime(context.Background())
			if swaps != 1 {
				t.Fatalf("%d swaps", swaps)
			}
			tr.expectRuntime(o, nil)
			sum := sha256.Sum256(swapped)
			for _, r := range o.report.GetFiles() {
				if bytes.Equal(r.GetSha256(), sum[:]) {
					t.Errorf("%s: the swapped file's digest is answered", r.GetFile())
				}
			}
		})
	}
}

// TestInterruptibleStopsReading: a reader stops at the next read once the
// helper drains or stops.
func TestInterruptibleStopsReading(t *testing.T) {
	reads := 0
	src := readerFunc(func(p []byte) (int, error) { reads++; return len(p), nil })
	ctx := withStopping(context.Background(), func() bool { return reads >= 3 })
	if _, err := io.Copy(io.Discard, interruptible(ctx, src)); !errors.Is(err, errHelperStopping) || reads != 3 {
		t.Errorf("%d reads, %v", reads, err)
	}
}

// parkedCheck serves a tree's backend and sends a CHECK_RUNTIME that parks on
// its first open file until release; any later file it opens is an error.
type parkedCheck struct {
	path    string
	sh      *spawnHarness
	srv     *restartServer
	release func()
	answer  func() (*pb.Response, error)
}

func parkCheck(t *testing.T) *parkedCheck {
	t.Helper()
	tr := newRuntimeTree(t)
	parked, gate := make(chan struct{}), make(chan struct{})
	var first, once sync.Once
	release := func() { once.Do(func() { close(gate) }) }
	tr.check.opened = func(f pb.RuntimeFile) {
		if f != fLauncher {
			t.Errorf("the check went on to %s", f)
		}
		first.Do(func() {
			close(parked)
			<-gate
		})
	}
	sh := tr.backend(nil)
	path := filepath.Join(t.TempDir(), "vmm.sock")
	shared, err := net.ListenUnix("unixpacket", &net.UnixAddr{Name: path, Net: "unixpacket"})
	tr.do(err)
	t.Cleanup(func() { _ = shared.Close() })
	pc := &parkedCheck{path: path, sh: sh, release: release, srv: runVMMServer(t, shared, sh, time.Minute)}
	t.Cleanup(release) // before the server's own cleanup waits for it
	type result struct {
		resp *pb.Response
		err  error
	}
	got := make(chan result, 1)
	go func() {
		r, _, err := tryExchange(path, verbs()[role.VerbCheckRuntime], nil)
		got <- result{r, err}
	}()
	pc.answer = func() (*pb.Response, error) { r := <-got; return r.resp, r.err }
	select {
	case <-parked:
	case r := <-got:
		t.Fatalf("answered %v, %v", r.resp, r.err)
	}
	return pc
}

// TestServerCheckRuntimeEndsForDrain: a SPAWN that finds the helper changed is
// answered as ever while a check runs; the check then ends without reading
// another file, is answered BUSY (draining), and the helper restarts.
func TestServerCheckRuntimeEndsForDrain(t *testing.T) {
	pc := parkCheck(t)
	op := testOpID(1)
	resp, _ := exchangeOn(t, pc.path, reserveReq(op), nil)
	expect(t, "reserve", resp, pb.Status_OK, "")
	pc.sh.self.set(true)
	sfds := pc.sh.spawnFDs()
	resp, _ = exchangeOn(t, pc.path, spawnRequest(op, pc.sh.gen, spawnReq(op, resp.GetSlot().GetReservationId(), len(sfds))), sfds)
	expect(t, "SPAWN", resp, pb.Status_LAUNCHER_UNVERIFIED, role.ReasonHelperChanged)
	pc.release()
	resp, err := pc.answer()
	if err != nil {
		t.Fatal(err)
	}
	expect(t, "the running check", resp, pb.Status_BUSY, role.ReasonDraining)
	if resp.GetRuntime() != nil {
		t.Errorf("a refusal with a report: %v", resp)
	}
	if err, ok := pc.srv.result(t, 10*time.Second); !ok || !errors.Is(err, ErrRestart) {
		t.Errorf("Serve: %v (returned %v), want ErrRestart", err, ok)
	}
}

// TestServerCheckRuntimeEndsForStop: the end of Serve's context (SIGTERM) ends
// a running check the same way.
func TestServerCheckRuntimeEndsForStop(t *testing.T) {
	pc := parkCheck(t)
	pc.srv.stop()
	waitFor(t, "the stop", pc.sh.b.stopping.Load)
	pc.release()
	resp, err := pc.answer()
	if err != nil {
		t.Fatal(err)
	}
	expect(t, "the running check", resp, pb.Status_BUSY, role.ReasonDraining)
	if err, ok := pc.srv.result(t, 10*time.Second); !ok || err != nil {
		t.Errorf("Serve: %v (returned %v)", err, ok)
	}
}

// TestCheckRuntimeInterrupted: a check whose request ran out of time, or whose
// peer hung up, stops reading and answers TIMEOUT with no report, and the next
// check runs.
func TestCheckRuntimeInterrupted(t *testing.T) {
	tr := newRuntimeTree(t)
	h := tr.backend(nil)
	tr.do(os.Truncate(tr.paths[fCH], 32<<20))
	expired := func(what string, o runtimeOutcome) {
		t.Helper()
		if o.status != pb.Status_TIMEOUT || o.reason != role.ReasonDeadline || o.report != nil || !role.ValidReason(o.status, o.reason) {
			t.Errorf("%s: %+v", what, o)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	tr.check.opened = func(f pb.RuntimeFile) {
		if f == fCH {
			cancel()
		}
		if f == fFirmware {
			t.Error("the check went on")
		}
	}
	expired("cancelled", h.b.checkRuntime(ctx))

	// The peer hangs up while a large file is read: a few more reads at most.
	asked := 0
	reading := false
	tr.check.opened = func(f pb.RuntimeFile) { reading = f == fCH }
	gone := func() bool {
		if reading {
			asked++
		}
		return asked > 3
	}
	expired("peer gone", h.b.checkRuntime(withRequester(context.Background(), gone)))
	if asked > 8 {
		t.Errorf("%d reads after the peer hung up", asked)
	}

	tr.check.opened = nil
	if o := h.b.checkRuntime(context.Background()); o.status != pb.Status_OK {
		t.Errorf("the next check: %s/%q (%v)", o.status, o.reason, o.err)
	}
}

// runtimeServer serves a tree's backend, and returns a client of it (which
// takes the test's server for root's).
func runtimeServer(t *testing.T, tr *runtimeTree) (*harness, *spawnHarness, *client.Client) {
	t.Helper()
	sh := tr.backend(nil)
	h := start(t, role.VMM, func(o *Options) { o.VMM = &VMMOptions{}; o.vmmBackend = sh.b })
	dir := t.TempDir()
	tr.do(os.Symlink(h.path, filepath.Join(dir, role.NameVMM+".sock")))
	return h, sh, client.New(client.Options{Dir: dir,
		ServerUID:   func(*net.UnixConn) (uint32, error) { return 0, nil },
		ServerLabel: func(*net.UnixConn) (string, error) { return "", nil }})
}

// TestServerCheckRuntime: over the socket, the agent's client gets every
// file's outcome and digest and nothing else of the host; the request is
// audited as one that changes nothing; the rate is 1/s after a burst of 4,
// and SPAWN's own bucket is not touched.
func TestServerCheckRuntime(t *testing.T) {
	tr := newRuntimeTree(t)
	tr.do(unix.Chmod(tr.paths[fCH], 0o755))
	tr.do(os.Remove(tr.paths[fQemuImg]))
	h, _, c := runtimeServer(t, tr)
	got, err := c.CheckRuntime(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := []client.RuntimeFile{
		{File: fLauncher, State: resOK.state, SHA256: tr.sums[fLauncher]},
		{File: fCH, State: resRefused(rMode).state, Reason: rMode},
		{File: fFirmware, State: resOK.state, SHA256: tr.sums[fFirmware]},
		{File: fQemuImg, State: resAbsent.state},
	}
	if !slices.EqualFunc(got, want, func(a, b client.RuntimeFile) bool {
		return a.File == b.File && a.State == b.State && a.Reason == b.Reason && bytes.Equal(a.SHA256, b.SHA256)
	}) {
		t.Errorf("CheckRuntime = %v, want %v", got, want)
	}
	resp := h.call(t, role.VerbCheckRuntime, nil)
	raw, err := proto.Marshal(resp)
	tr.do(err)
	if bytes.Contains(raw, []byte("virtrigaud/")) {
		t.Error("the answer names a path")
	}
	recs := h.logs.records(msgRequest)
	if len(recs) != 2 {
		t.Fatalf("%d audit records", len(recs))
	}
	rec := recs[0]
	if rec["verb"] != "CHECK_RUNTIME" || rec["state_changing"] != false || rec["status"] != "OK" || rec["message_id"] != messageIDs[role.VerbCheckRuntime] || rec["message_id"] == "" ||
		rec["target"] != "launcher=ok cloud_hypervisor=refused/mode cloud_hypervisor_firmware=ok qemu_img=absent" {
		t.Errorf("audit record %v", rec)
	}
	// The cause, with the path, is in the helper's log only.
	if causes := h.logs.records("runtime file refused"); len(causes) != 2 || !strings.Contains(fmt.Sprint(causes[0]["cause"]), tr.paths[fCH]) {
		t.Errorf("causes %v", causes)
	}
	// Two of the burst are used.
	for range role.CheckRuntimeRate.Burst - 2 {
		expect(t, "within the burst", h.call(t, role.VerbCheckRuntime, nil), pb.Status_OK, "")
	}
	expect(t, "over the burst", h.call(t, role.VerbCheckRuntime, nil), pb.Status_BUSY, role.ReasonRateLimited)
	if _, err := c.CheckRuntime(context.Background()); !client.IsStatus(err, pb.Status_BUSY, role.ReasonRateLimited) || errors.Is(err, client.ErrNotSupported) {
		t.Errorf("rate limited: %v", err)
	}
	expect(t, "SPAWN", h.call(t, role.VerbSpawn, nil), pb.Status_BAD_REQUEST, role.ReasonInvalid)
	h.clock.add(time.Second)
	expect(t, "after a second", h.call(t, role.VerbCheckRuntime, nil), pb.Status_OK, "")
	expect(t, "over the rate", h.call(t, role.VerbCheckRuntime, nil), pb.Status_BUSY, role.ReasonRateLimited)
}

// TestServerCheckRuntimeFlood: while a check is stuck reading, further checks
// are refused at once (one runs at a time, then the rate limit), and a SPAWN,
// its WAIT and the kills are served as usual.
func TestServerCheckRuntimeFlood(t *testing.T) {
	tr := newRuntimeTree(t)
	parked, gate := make(chan struct{}), make(chan struct{})
	var once, release sync.Once
	open := func() { release.Do(func() { close(gate) }) }
	defer open()
	tr.check.opened = func(pb.RuntimeFile) {
		once.Do(func() {
			close(parked)
			<-gate
		})
	}
	h, sh, _ := runtimeServer(t, tr)
	type answer struct {
		resp *pb.Response
		err  error
	}
	first := make(chan answer, 1)
	go func() {
		r, err := h.try(role.VerbCheckRuntime, nil)
		first <- answer{r, err}
	}()
	select {
	case <-parked:
	case a := <-first:
		t.Fatalf("answered %v, %v", a.resp, a.err)
	}
	var flood sync.WaitGroup
	for range 40 {
		flood.Go(func() {
			r, err := h.try(role.VerbCheckRuntime, nil)
			if err != nil {
				return // over the connection budget: reset
			}
			if r.GetStatus() != pb.Status_BUSY || !role.ValidReason(r.GetStatus(), r.GetReason()) {
				t.Errorf("a check beside another: %s/%q", r.GetStatus(), r.GetReason())
			}
		})
	}
	flood.Wait()
	waitFor(t, "the flood to leave only the first check's connection", func() bool {
		h.s.mu.Lock()
		defer h.s.mu.Unlock()
		return h.s.active == 1 && h.s.data == 1
	})

	op := testOpID(1)
	resp, _ := exchangeOn(t, h.path, reserveReq(op), nil)
	expect(t, "reserve", resp, pb.Status_OK, "")
	sfds := sh.spawnFDs()
	resp, fds := exchangeOn(t, h.path, spawnRequest(op, sh.gen, spawnReq(op, resp.GetSlot().GetReservationId(), len(sfds))), sfds)
	expect(t, "SPAWN", resp, pb.Status_OK, "")
	wire.CloseFDs(fds)
	resp, _ = exchangeOn(t, h.path, waitReq(op, 10), nil)
	expect(t, "WAIT", resp, pb.Status_OK, "")
	resp, _ = exchangeOn(t, h.path, &pb.Request{ScopeGeneration: sh.gen, Verb: &pb.Request_KillHelpers{KillHelpers: &pb.KillHelpers{}}}, nil)
	expect(t, "KILL_HELPERS", resp, pb.Status_OK, "")
	select {
	case a := <-first:
		t.Errorf("the stuck check answered %v, %v", a.resp, a.err)
	default:
	}
	open()
	a := <-first
	if a.err != nil {
		t.Fatal(a.err)
	}
	expect(t, "the first check", a.resp, pb.Status_OK, "")
}

// TestServerCheckRuntimePeerGone: a client that hangs up ends its check.
func TestServerCheckRuntimePeerGone(t *testing.T) {
	tr := newRuntimeTree(t)
	reading, closed := make(chan struct{}), make(chan struct{})
	var once sync.Once
	tr.check.opened = func(pb.RuntimeFile) {
		once.Do(func() {
			close(reading)
			<-closed
		})
	}
	h, _, _ := runtimeServer(t, tr)
	c, err := net.DialUnix("unixpacket", nil, &net.UnixAddr{Name: h.path, Net: "unixpacket"})
	tr.do(err)
	req := verbs()[role.VerbCheckRuntime]
	req.RequestId = make([]byte, wire.IDLen)
	b, err := wire.EncodeRequest(req)
	tr.do(err)
	tr.do(wire.Send(c, b, nil))
	select {
	case <-reading:
	case <-time.After(20 * time.Second):
		t.Error("the check did not start")
	}
	_ = c.Close()
	close(closed)
	waitFor(t, "the audit record", func() bool { return len(h.logs.records(msgRequest)) == 1 })
	if rec := h.logs.records(msgRequest)[0]; rec["status"] != "TIMEOUT" || rec["reason"] != role.ReasonDeadline {
		t.Errorf("record %v", rec)
	}
}

// TestServerUnknownVerbAnswer: what a helper answers to a verb it does not
// know (here a number no version uses) is what the client takes for a helper
// too old for the request: BAD_REQUEST, decode, with no request id.
func TestServerUnknownVerbAnswer(t *testing.T) {
	h := start(t, role.VMM, nil)
	c, err := net.DialUnix("unixpacket", nil, &net.UnixAddr{Name: h.path, Net: "unixpacket"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	b, err := proto.Marshal(&pb.Request{RequestId: make([]byte, wire.IDLen)})
	if err != nil {
		t.Fatal(err)
	}
	b = protowire.AppendBytes(protowire.AppendTag(b, 49, protowire.BytesType), nil)
	if err := wire.Send(c, append([]byte{wire.ProtocolVersion}, b...), nil); err != nil {
		t.Fatal(err)
	}
	msg, _, err := wire.Recv(c, wire.MaxResponse, 0)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := wire.DecodeResponse(msg)
	if err != nil {
		t.Fatal(err)
	}
	expect(t, "unknown verb", resp, pb.Status_BAD_REQUEST, role.ReasonDecode)
	if len(resp.GetRequestId()) != 0 {
		t.Errorf("request id %x", resp.GetRequestId())
	}
}
