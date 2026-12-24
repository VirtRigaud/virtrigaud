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
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/sys/unix"

	pb "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/hostsuppb"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
	"github.com/projectbeskar/virtrigaud/internal/agent/launcher/profile"
)

// CHECK_RUNTIME, the vmm role's read-only check of the files its workloads
// run from. The agent cannot make it itself: the programs are mode 0711, so
// that a process running one cannot be read or dumped by its own uid, and
// only their owner, root, can read them.
//
// The request carries nothing. The paths, the modes and the bound are
// compiled in, and the answer names each file only by its number in the
// protocol, with a closed outcome and, for a file that passes, its SHA-256.
//
// The checks are the ones the launcher makes before it runs a workload:
// every directory from the root down is a real directory owned by root and
// writable by root only, the file is a regular file of root's with the mode
// it must have, and it is reached without a symbolic link. The path is walked
// one component at a time on descriptors (O_PATH, O_NOFOLLOW), so nothing is
// opened by a path that can change between a check and its use; only a file
// already known to be regular is opened for reading, through its own
// descriptor, so a FIFO or a device is never opened. That descriptor is then
// checked and hashed, and refused when its timestamps or size show a change
// meanwhile (best effort, see withFile). The answer describes the files at the
// time of the check. The launcher checks them again, on its own descriptors,
// before every start: this verb reports, the launcher enforces.
//
// It takes no lock another verb holds while it works, and changes no state:
// it neither starts a drain nor records that the launcher verified. One check
// runs at a time and another is answered BUSY at once, so checks hold at most
// one of the connections SPAWN can use while they read. A drain or a stop of
// the helper ends a running check and refuses a new one, so a check does not
// hold the helper back for longer than one read.

// runtimeMaxBytes bounds a file hashed, and what is read of one that grows.
const runtimeMaxBytes = 64 << 20

// The modes the launcher accepts (its workload and asset checks).
var (
	workloadModes = []uint32{0o711}
	assetModes    = []uint32{0o644, 0o444}
)

// errRuntimeAbsent: the file, or a directory above it, does not exist.
var errRuntimeAbsent = errors.New("not installed")

// errRequesterGone: the agent closed the connection.
var errRequesterGone = errors.New("the requester is gone")

// errHelperStopping: the helper drains for a restart or stops.
var errHelperStopping = errors.New("the helper drains or stops")

// fileRefusal is a failed check of a file, with its closed reason.
type fileRefusal struct {
	reason pb.RuntimeFileReason
	err    error
}

// refuseFile returns err as a refusal for reason; its text is err's.
func refuseFile(reason pb.RuntimeFileReason, err error) error {
	return &fileRefusal{reason: reason, err: err}
}

func (e *fileRefusal) Error() string { return e.err.Error() }
func (e *fileRefusal) Unwrap() error { return e.err }

// refusalReason is the closed reason of err; an error without one is a file
// that could not be opened or read.
func refusalReason(err error) pb.RuntimeFileReason {
	var r *fileRefusal
	if errors.As(err, &r) {
		return r.reason
	}
	return pb.RuntimeFileReason_RUNTIME_FILE_REASON_UNREADABLE
}

// runtimeFile is a file CHECK_RUNTIME reports besides the launcher.
type runtimeFile struct {
	path  string
	modes []uint32
}

// runtimeCheck checks the runtime files.
type runtimeCheck struct {
	// running is held by the one check that runs.
	running sync.Mutex
	// launcher is the check SPAWN uses; its owner and chainRoot are the
	// other files' too.
	launcher launcherCheck
	files    map[pb.RuntimeFile]runtimeFile
	// walked, in tests, runs once the walk reached a regular file, before
	// that file is opened for reading.
	walked func(pb.RuntimeFile)
	// opened, in tests, runs once a file is open, before it is read.
	opened func(pb.RuntimeFile)
}

// newRuntimeCheck returns the check of the compiled paths.
func newRuntimeCheck(lc launcherCheck) *runtimeCheck {
	return &runtimeCheck{launcher: lc, files: map[pb.RuntimeFile]runtimeFile{
		pb.RuntimeFile_RUNTIME_FILE_CLOUD_HYPERVISOR:          {path: profile.CloudHypervisorPath, modes: workloadModes},
		pb.RuntimeFile_RUNTIME_FILE_CLOUD_HYPERVISOR_FIRMWARE: {path: profile.CloudHypervisorFirmwarePath, modes: assetModes},
		pb.RuntimeFile_RUNTIME_FILE_QEMU_IMG:                  {path: profile.QemuImgPath, modes: workloadModes},
	}}
}

// runtimeOutcome is CHECK_RUNTIME's answer.
type runtimeOutcome struct {
	status pb.Status
	reason string
	err    error
	report *pb.RuntimeReport
	// refusals are the causes of the refused files, for the helper's log.
	refusals []error
}

// checkRuntime serves CHECK_RUNTIME.
func (v *vmmBackend) checkRuntime(ctx context.Context) runtimeOutcome {
	r := v.o.runtime
	if !r.running.TryLock() {
		return runtimeOutcome{status: pb.Status_BUSY, reason: role.ReasonCheckRunning}
	}
	defer r.running.Unlock()
	ctx = withStopping(ctx, func() bool { return v.draining.Load() || v.stopping.Load() })
	if err := interrupted(ctx); err != nil {
		return interruptedOutcome(err)
	}
	out := runtimeOutcome{status: pb.Status_OK, reason: role.ReasonNone, report: &pb.RuntimeReport{}}
	for _, file := range role.RuntimeFiles() {
		var sum []byte
		var err error
		if file == pb.RuntimeFile_RUNTIME_FILE_LAUNCHER {
			sum, err = v.launcherState(ctx)
		} else {
			sum, err = r.fileState(ctx, file)
		}
		// An interrupted check says nothing about the files.
		if ierr := interrupted(ctx); ierr != nil {
			return interruptedOutcome(ierr)
		}
		res := &pb.RuntimeFileResult{File: file}
		switch {
		case err == nil:
			res.State, res.Sha256 = pb.RuntimeFileState_RUNTIME_FILE_STATE_OK, sum
		case errors.Is(err, errRuntimeAbsent):
			res.State = pb.RuntimeFileState_RUNTIME_FILE_STATE_ABSENT
		default:
			res.State, res.Reason = pb.RuntimeFileState_RUNTIME_FILE_STATE_REFUSED, refusalReason(err)
			out.refusals = append(out.refusals, fmt.Errorf("%s: %w", runtimeFileName(file), err))
		}
		out.report.Files = append(out.report.Files, res)
	}
	return out
}

// interruptedOutcome is the answer of a check that did not finish: BUSY
// (draining) when the helper drains or stops, else TIMEOUT.
func interruptedOutcome(err error) runtimeOutcome {
	if errors.Is(err, errHelperStopping) {
		return runtimeOutcome{status: pb.Status_BUSY, reason: role.ReasonDraining, err: err}
	}
	return runtimeOutcome{status: pb.Status_TIMEOUT, reason: role.ReasonDeadline, err: err}
}

// launcherState checks the launcher as a SPAWN would find it: the helper's own
// binary, and the launcher file against the pinned digest.
func (v *vmmBackend) launcherState(ctx context.Context) ([]byte, error) {
	sum, err := v.o.runtime.launcherFile(ctx)
	switch {
	case errors.Is(err, errRuntimeAbsent):
		return nil, err
	case v.selfErr != nil:
		return nil, refuseFile(pb.RuntimeFileReason_RUNTIME_FILE_REASON_HELPER_IDENTITY, v.selfErr)
	case v.self.changed():
		return nil, refuseFile(pb.RuntimeFileReason_RUNTIME_FILE_REASON_HELPER_CHANGED, errors.New("the helper's binary changed on disk"))
	case err != nil:
		return nil, err
	}
	return sum, nil
}

// launcherFile checks the launcher's file: SPAWN's check of the pin and of the
// open file, on a descriptor opened without following or waiting on anything.
// The digest of a launcher that passes is the pinned one.
func (r *runtimeCheck) launcherFile(ctx context.Context) ([]byte, error) {
	err := r.withFile(pb.RuntimeFile_RUNTIME_FILE_LAUNCHER, r.launcher.path, nil, func(f *os.File, _ *unix.Stat_t) error {
		if err := r.launcher.checkPin(); err != nil {
			return err
		}
		return r.launcher.checkFile(ctx, f)
	})
	if err != nil {
		return nil, err
	}
	return slices.Clone(r.launcher.pin), nil
}

// fileState checks a file the launcher runs or hands over.
func (r *runtimeCheck) fileState(ctx context.Context, file pb.RuntimeFile) ([]byte, error) {
	rf, ok := r.files[file]
	if !ok {
		return nil, fmt.Errorf("no path is compiled in for %s", file)
	}
	var sum []byte
	status := func(st *unix.Stat_t) error { return checkFileStatus(st, rf.modes, r.launcher.owner) }
	err := r.withFile(file, rf.path, status, func(f *os.File, st *unix.Stat_t) error {
		if err := status(st); err != nil {
			return err
		}
		// At most one byte more than the size found is read, so a file that
		// grows neither runs past the bound nor passes for the one checked.
		h := sha256.New()
		n, err := io.Copy(h, interruptible(ctx, io.NewSectionReader(f, 0, st.Size+1)))
		if err != nil {
			return fmt.Errorf("read: %w", err)
		}
		if n != st.Size {
			return refuseFile(pb.RuntimeFileReason_RUNTIME_FILE_REASON_CHANGED, fmt.Errorf("read %d bytes of a file of %d", n, st.Size))
		}
		sum = h.Sum(nil)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return sum, nil
}

// checkFileStatus checks the owner, the exact mode and the size of a regular file.
func checkFileStatus(st *unix.Stat_t, modes []uint32, owner uint32) error {
	mode := st.Mode & 0o7777
	switch {
	case st.Uid != owner:
		return refuseFile(pb.RuntimeFileReason_RUNTIME_FILE_REASON_OWNER, fmt.Errorf("owned by uid %d", st.Uid))
	case !slices.Contains(modes, mode):
		return refuseFile(pb.RuntimeFileReason_RUNTIME_FILE_REASON_MODE, fmt.Errorf("mode %#o", mode))
	case st.Size > runtimeMaxBytes:
		return refuseFile(pb.RuntimeFileReason_RUNTIME_FILE_REASON_TOO_LARGE, fmt.Errorf("larger than %d bytes", runtimeMaxBytes))
	}
	return nil
}

// withFile opens the file at path (openTrusted) and runs check on it with its
// status, then refuses it when its size, mtime or ctime differ from that
// status. This is best effort: it misses a change within the same tick of the
// file system's clock as the one before it, a write through a mapping made
// writable before, and a directory above the file replaced after the file was
// opened (the file itself did not change). Only root, or a process with a
// capability that gives it the same access, can make such a change.
func (r *runtimeCheck) withFile(file pb.RuntimeFile, path string, status func(*unix.Stat_t) error, check func(*os.File, *unix.Stat_t) error) error {
	f, before, err := openTrusted(r.launcher.chainRoot, path, r.launcher.owner, func(st *unix.Stat_t) error {
		if r.walked != nil {
			r.walked(file)
		}
		if status == nil {
			return nil
		}
		return status(st)
	})
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	if r.opened != nil {
		r.opened(file)
	}
	err = check(f, before)
	var after unix.Stat_t
	if serr := unix.Fstat(int(f.Fd()), &after); serr != nil { // #nosec G115 -- a descriptor number
		return fmt.Errorf("stat after reading: %w", serr)
	}
	if after.Ctim != before.Ctim || after.Mtim != before.Mtim || after.Size != before.Size {
		return refuseFile(pb.RuntimeFileReason_RUNTIME_FILE_REASON_CHANGED, errors.New("changed while it was read"))
	}
	return err
}

// openTrusted opens the regular file at the clean absolute path for reading,
// with the status of the opened descriptor. Every directory from root ("" for
// "/") down is opened by name under the one before it, never following a
// symbolic link, and must be owned by owner and writable by it only. status
// checks the file before it is opened (one its owner may not read has a wrong
// mode, and is not merely unreadable).
func openTrusted(root, path string, owner uint32, status func(*unix.Stat_t) error) (*os.File, *unix.Stat_t, error) {
	if root == "" {
		root = "/"
	}
	rel, err := filepath.Rel(root, path)
	if err != nil || filepath.Clean(path) != path || rel == "." || rel == ".." || strings.HasPrefix(rel, "../") {
		return nil, nil, fmt.Errorf("%q is not a clean absolute path below %s", path, root)
	}
	fd, st, err := openStep(unix.AT_FDCWD, root)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", root, err)
	}
	defer func() { _ = unix.Close(fd) }()
	at := root
	for _, name := range strings.Split(rel, "/") {
		if err := checkDir(st, owner); err != nil {
			return nil, nil, fmt.Errorf("%s: %w", at, err)
		}
		at = filepath.Join(at, name)
		next, nst, err := openStep(fd, name)
		if err != nil {
			return nil, nil, fmt.Errorf("%s: %w", at, err)
		}
		_ = unix.Close(fd)
		fd, st = next, nst
	}
	switch st.Mode & unix.S_IFMT {
	case unix.S_IFREG:
	case unix.S_IFLNK:
		return nil, nil, refuseFile(pb.RuntimeFileReason_RUNTIME_FILE_REASON_SYMLINK, fmt.Errorf("%s: a symbolic link", path))
	default:
		return nil, nil, refuseFile(pb.RuntimeFileReason_RUNTIME_FILE_REASON_NOT_REGULAR, fmt.Errorf("%s: not a regular file", path))
	}
	if err := status(st); err != nil {
		return nil, nil, fmt.Errorf("%s: %w", path, err)
	}
	// The descriptor is a regular file: opening it again for reading, through
	// the helper's own entry for it, opens that inode and no other, so it
	// cannot wait on a FIFO or act on a device.
	rfd, err := retryEINTR(func() (int, error) {
		return unix.Open(procSelfFD+strconv.Itoa(fd), unix.O_RDONLY|unix.O_NONBLOCK|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	})
	if err != nil {
		return nil, nil, fmt.Errorf("open %s: %w", path, err)
	}
	var rst unix.Stat_t
	if err := unix.Fstat(rfd, &rst); err != nil {
		_ = unix.Close(rfd)
		return nil, nil, fmt.Errorf("stat %s: %w", path, err)
	}
	return os.NewFile(uintptr(rfd), path), &rst, nil
}

// openStep opens name under dirfd as a path descriptor, a symbolic link
// itself and not its target, and reads its status. O_PATH does not open the
// object: it has no effect on a FIFO or a device.
func openStep(dirfd int, name string) (int, *unix.Stat_t, error) {
	fd, err := retryEINTR(func() (int, error) {
		return unix.Openat(dirfd, name, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	})
	if errors.Is(err, unix.ENOENT) {
		return -1, nil, errRuntimeAbsent
	}
	if err != nil {
		return -1, nil, fmt.Errorf("open: %w", err)
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		_ = unix.Close(fd)
		return -1, nil, fmt.Errorf("stat: %w", err)
	}
	return fd, &st, nil
}

// checkDir refuses anything but a directory that only owner can change.
func checkDir(st *unix.Stat_t, owner uint32) error {
	switch {
	case st.Mode&unix.S_IFMT == unix.S_IFLNK:
		return refuseFile(pb.RuntimeFileReason_RUNTIME_FILE_REASON_SYMLINK, errors.New("a symbolic link"))
	case st.Mode&unix.S_IFMT != unix.S_IFDIR:
		return refuseFile(pb.RuntimeFileReason_RUNTIME_FILE_REASON_DIRECTORY, errors.New("not a directory"))
	case !trustedDir(st, owner):
		return refuseFile(pb.RuntimeFileReason_RUNTIME_FILE_REASON_DIRECTORY, fmt.Errorf("not owned and writable by uid %d only", owner))
	}
	return nil
}

// retryEINTR runs open again while a signal interrupts it (the Go runtime
// signals its own threads).
func retryEINTR(open func() (int, error)) (int, error) {
	for {
		fd, err := open()
		if !errors.Is(err, unix.EINTR) {
			return fd, err
		}
	}
}

// stoppingKey carries a check for a helper that drains or stops in a context.
type stoppingKey struct{}

// withStopping returns ctx with stopping, which reports whether the helper
// drains or stops.
func withStopping(ctx context.Context, stopping func() bool) context.Context {
	return context.WithValue(ctx, stoppingKey{}, stopping)
}

// interrupted is why a request's work must stop: the helper drains or stops,
// the request's deadline passed, or the peer that asked for it is gone.
func interrupted(ctx context.Context) error {
	if stopping, ok := ctx.Value(stoppingKey{}).(func() bool); ok && stopping() {
		return errHelperStopping
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if gone := requesterGone(ctx); gone != nil && gone() {
		return errRequesterGone
	}
	return nil
}

// interruptible is r, failing once ctx is interrupted (checked before every
// read).
func interruptible(ctx context.Context, r io.Reader) io.Reader {
	return readerFunc(func(p []byte) (int, error) {
		if err := interrupted(ctx); err != nil {
			return 0, err
		}
		return r.Read(p)
	})
}

// readerFunc is a function as an io.Reader.
type readerFunc func(p []byte) (int, error)

// Read implements io.Reader.
func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

// Prefixes of the runtime enums' value names, left out of the log.
const (
	runtimeFilePrefix   = "RUNTIME_FILE_"
	runtimeStatePrefix  = "RUNTIME_FILE_STATE_"
	runtimeReasonPrefix = "RUNTIME_FILE_REASON_"
)

// runtimeFileName is a runtime file's name in the helper's log.
func runtimeFileName(f pb.RuntimeFile) string { return logName(f.String(), runtimeFilePrefix) }

// runtimeTarget renders a report for the audit record: every file with its
// outcome, all from closed sets.
func runtimeTarget(r *pb.RuntimeReport) string {
	parts := make([]string, 0, len(r.GetFiles()))
	for _, f := range r.GetFiles() {
		s := runtimeFileName(f.GetFile()) + "=" + logName(f.GetState().String(), runtimeStatePrefix)
		if f.GetState() == pb.RuntimeFileState_RUNTIME_FILE_STATE_REFUSED {
			s += "/" + logName(f.GetReason().String(), runtimeReasonPrefix)
		}
		parts = append(parts, s)
	}
	return strings.Join(parts, " ")
}

// logName is an enum value's name without its prefix, in lower case.
func logName(value, prefix string) string {
	return strings.ToLower(strings.TrimPrefix(value, prefix))
}
