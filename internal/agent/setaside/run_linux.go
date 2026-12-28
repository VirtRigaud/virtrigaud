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
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostcheck"
	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
)

// minFree is the free space Run asks for before it changes anything: a few
// directory blocks and the record, with room to spare.
const minFree = 1 << 20

// maxPasses bounds how often the state directory is listed until nothing is
// left to move: something else may create an entry meanwhile.
const maxPasses = 3

// recordTempPrefix names the record's temporary files. One left by a crash is
// moved with the rest.
const recordTempPrefix = "." + RecordFile + "."

// lostFound is the recovery directory of a file system whose root is the
// state directory.
const lostFound = "lost+found"

// keep are the entries that stay in the state directory: the host's
// provisioning marker, the key material directory, the lock Run holds, the
// record and the archives.
func keep(name string) bool {
	return slices.Contains([]string{hostcheck.HostMarkerFile, pkiName, journal.LockFile, RecordFile, ArchiveRoot, lostFound}, name)
}

// pkiName is the key material directory's name in the state directory.
const pkiName = "pki"

// Run sets the quarantined store in Options.StateDir aside: it makes every
// check, writes the record, and moves every entry but the kept ones into a
// new archive directory. It takes the state directory's lock first and holds
// it throughout. Run again after an interruption, it goes on with the same
// archive. An error that wraps ErrRefused changed nothing; one that wraps
// ErrIncomplete says that the command must be run again, and that the agent
// does not start until then.
func Run(o Options) (Result, error) {
	var res Result
	if o.fs == nil {
		o.fs = osFS{}
	}
	check := func(name, detail string, err error) {
		res.Checks = append(res.Checks, Check{Name: name, Detail: detail, Err: err})
	}
	if !guard.Off(guard.SetAsideLock) {
		lock, err := journal.LockDir(o.StateDir)
		if errors.Is(err, journal.ErrLocked) {
			err = fmt.Errorf("an agent runs on %s (%w); stop it first", o.StateDir, err)
		}
		check("no agent holds the store", "", err)
		if err != nil {
			return res, refused(res)
		}
		defer func() { _ = lock.Release() }()
	}
	rec, found, err := ReadRecord(o.StateDir, o.UID)
	if err != nil {
		check("the record of an earlier set-aside can be read", "", err)
		return res, refused(res)
	}
	resume := found && rec.Phase == phaseMoving
	st, hist, err := opstore.InspectOffline(o.JournalFS, o.StateDir)
	switch {
	case resume:
		res.Reason = rec.Reason
		check("the store is quarantined", "an earlier run began to set it aside: "+rec.Reason, nil)
	case err != nil:
		check("the store is quarantined", "", err)
	case found && !st.Exists:
		res.AlreadyDone, res.Archive = true, filepath.Join(o.StateDir, ArchiveRoot, rec.Archive)
		return res, o.syncDone()
	case !st.Quarantined && (o.AcceptUnreadable || guard.Off(guard.SetAsideUnreadableAsked)) &&
		(st.Unreadable != nil || guard.Off(guard.SetAsideUnreadableOnly)):
		// The record names this reason before the first file moves: a later run
		// goes on without asking again.
		res.Reason = ReasonUnreadable
		check("the store is quarantined", fmt.Sprintf("no, but the disk fails to read it now (%v), and %s was given", st.Unreadable, UnreadableFlag), nil)
	case !st.Quarantined && !guard.Off(guard.SetAsideQuarantinedOnly):
		check("the store is quarantined", "", errors.New(notQuarantined(st)))
	default:
		res.Reason = string(st.Reason)
		check("the store is quarantined", res.Reason, nil)
	}
	check("no VM process runs on this host", "", o.ScopeEmpty())

	var earlier *Record
	if found {
		earlier = &rec
	}
	ev, err := gather(o, st, hist, earlier)
	if err == nil {
		err = ev.checkStaged(o.Staged)
	}
	res.Installed, res.Notes = ev.installed, append(ev.notes, unitNote)
	if o.AcceptUnreadable && res.Reason != ReasonUnreadable {
		res.Notes = append(res.Notes, UnreadableFlag+" changed nothing: it is only for a store without a quarantine record that the disk fails to read")
	}
	if st.ReasonUnrecorded || mayBeRestored(journal.LostReason(res.Reason)) {
		res.Notes = append(res.Notes, restoredNote)
	}
	check("the new certificate is of a later enrolment", fmt.Sprintf("enrolment %x, start epoch %d; the last one before: %d",
		o.Staged.EnrolmentID, o.Staged.Epoch(), ev.used.LastStartEpoch), err)

	dir, err := openDir(unix.AT_FDCWD, o.StateDir)
	if err != nil {
		check("the state directory can be moved from", "", err)
		return res, refused(res)
	}
	defer func() { _ = unix.Close(dir) }()
	entries, err := o.toMove(dir)
	check("every entry can be moved by a rename", "", err)
	res.Moved, res.Kept = entries.move, entries.keep
	check("there is room for the move", "", enoughRoom(o.fs, dir))
	if err := refused(res); err != nil {
		return res, err
	}

	if !resume {
		rec = Record{Version: recordVersion, Phase: phaseMoving, Reason: res.Reason, Enrolments: ev.used.Enrolments,
			LastStartEpoch: ev.used.LastStartEpoch, StartedAt: o.Now().UTC().Format(time.RFC3339)}
		id := "unreadable"
		if st.StoreRead || st.MarkerRead {
			rec.StoreID = hex.EncodeToString(st.StoreID[:])
			id = rec.StoreID[:8]
		}
		rec.Archive = o.Now().UTC().Format("20060102T150405Z") + "-" + id
	}
	res.Resumed, res.Archive = resume, filepath.Join(o.StateDir, ArchiveRoot, rec.Archive)
	if o.DryRun {
		return res, nil
	}
	// The checks took a while (a large store is read whole): look again just
	// before the first write.
	if err := o.ScopeEmpty(); err != nil && !guard.Off(guard.SetAsideScopeTwice) {
		check("no VM process runs on this host, just before the move", "", err)
		return res, refused(res)
	}
	// Whatever this run found counts from now on, in a resumed one too.
	rec.Enrolments, rec.LastStartEpoch = ev.used.Enrolments, ev.used.LastStartEpoch
	archive, err := o.begin(dir, rec, resume)
	if err != nil {
		return res, err
	}
	defer func() { _ = unix.Close(archive) }()
	if res.Moved, err = o.moveAll(dir, archive); err != nil {
		return res, fmt.Errorf("%w (%d entries moved to %s by this run; nothing is lost, and the agent does not start until the move is finished): %w. Fix the cause, for a full disk free some space outside %s, and run %q again",
			ErrIncomplete, len(res.Moved), res.Archive, err, o.StateDir, Command)
	}
	rec.Phase = phaseMoved
	err = o.writeCopy(dir, rec)
	if err == nil {
		err = o.writeRecord(dir, RecordFile, rec)
	}
	if err != nil {
		return res, fmt.Errorf("%w: every entry is in %s, but the record could not be finished: %w. Run %q again",
			ErrIncomplete, res.Archive, err, Command)
	}
	return res, nil
}

// syncDone makes a finished set-aside durable once more: the run that finished
// it may have failed at its last sync.
func (o Options) syncDone() error {
	if o.DryRun {
		return nil
	}
	dir, err := openDir(unix.AT_FDCWD, o.StateDir)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(dir) }()
	if err := o.fs.SyncDir(dir); err != nil {
		return fmt.Errorf("%w: sync %s: %w. Run %q again", ErrIncomplete, o.StateDir, err, Command)
	}
	return nil
}

// unitNote reminds of what the lock does not show.
const unitNote = "check that the agent's unit is stopped: systemctl is-active vrtg-agent must not say active or activating. An agent that still waits for its signer does not hold the lock, and is not seen here"

// restoredNote says what no file on the host can show.
const restoredNote = "the state directory may be an older copy that was restored: this quarantine can mean that, and for a store that the disk fails to read it was not checked. The files of a restored copy all agree and know nothing of enrolments made after the copy. Go on only with a certificate from a re-key made after the quarantine"

// mayBeRestored reports whether a store lost for reason can be a restored
// older copy: it went back, it does not fit what the manager knows, or it was
// never checked.
func mayBeRestored(reason journal.LostReason) bool {
	switch reason {
	case journal.LostRolledBack, journal.LostInconsistentStore, ReasonUnreadable:
		return true
	case journal.LostAdminQuarantine:
		return false
	}
	return journal.IsLedgerReason(reason)
}

// refused joins the refusals of res, or returns nil.
func refused(res Result) error {
	var errs []error
	for _, c := range res.Checks {
		if c.Err != nil {
			errs = append(errs, c.Err)
		}
	}
	if len(errs) == 0 {
		return nil
	}
	return fmt.Errorf("%w: %w", ErrRefused, errors.Join(errs...))
}

// notQuarantined says why a store without a quarantine record is refused.
func notQuarantined(st journal.OfflineState) string {
	switch {
	case !st.Exists:
		return "there is no operation store here"
	case errors.Is(st.StoreErr, journal.ErrStoreAccess):
		return fmt.Sprintf("it has no quarantine record, and its file cannot be opened (%v). Correct that and start the agent: the store may be sound", st.StoreErr)
	case st.Unreadable != nil:
		return fmt.Sprintf("it has no quarantine record, and the disk fails to read it now (%v). Check the disk first, and start the agent once more: if it reads again, the store is used. If the error stays, run this command again with %s", st.Unreadable, UnreadableFlag)
	}
	return "it has no quarantine record. Start the agent: a store that is damaged is quarantined at the start, and one that passes the checks is used"
}

// moveList is what is in the state directory.
type moveList struct{ move, keep []string }

// toMove lists the state directory: what stays, and what moves, in the order
// in which it moves (the store's own files last, see journal.StoreFiles). It
// refuses an entry that a rename could not move or that would not stay whole:
// a mount point, an entry on another file system, one of another user, or a
// directory its owner may not write.
func (o Options) toMove(dir int) (moveList, error) {
	var out moveList
	var self unix.Stat_t
	if err := unix.Fstat(dir, &self); err != nil {
		return out, fmt.Errorf("stat %s: %w", o.StateDir, err)
	}
	names, err := list(dir)
	if err != nil {
		return out, fmt.Errorf("list %s: %w", o.StateDir, err)
	}
	// Mount points are named without symbolic links.
	real, err := filepath.EvalSymlinks(o.StateDir)
	if err != nil {
		return out, err
	}
	var errs []error
	for _, name := range names {
		if keep(name) {
			out.keep = append(out.keep, name)
			if name != ArchiveRoot {
				continue
			}
		} else {
			out.move = append(out.move, name)
		}
		path := filepath.Join(o.StateDir, name)
		var s unix.Stat_t
		if err := unix.Fstatat(dir, name, &s, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			errs = append(errs, fmt.Errorf("stat %s: %w", path, err))
			continue
		}
		isDir := s.Mode&unix.S_IFMT == unix.S_IFDIR
		var m hostcheck.Mount
		var merr error
		if s.Mode&unix.S_IFMT != unix.S_IFLNK { // a link moves as a link: its target is never looked at
			m, merr = o.MountOf(filepath.Join(real, name))
		}
		switch {
		case name == ArchiveRoot && !isDir:
			errs = append(errs, fmt.Errorf("%s is not a directory", path))
		case s.Dev != self.Dev:
			errs = append(errs, fmt.Errorf("%s is on another file system than %s", path, o.StateDir))
		case merr != nil:
			errs = append(errs, fmt.Errorf("the mount of %s cannot be read: %w", path, merr))
		case m.MountPoint == filepath.Join(real, name):
			errs = append(errs, fmt.Errorf("%s is a mount point; unmount it first", path))
		case s.Uid != o.UID:
			errs = append(errs, fmt.Errorf("%s belongs to uid %d, not to the agent's user (uid %d)", path, s.Uid, o.UID))
		case isDir && s.Mode&0o300 != 0o300:
			errs = append(errs, fmt.Errorf("the directory %s has mode %04o: its owner must be able to write it for the move", path, s.Mode&0o7777))
		}
	}
	if !guard.Off(guard.SetAsideStoreFilesLast) {
		slices.SortFunc(out.move, func(a, b string) int { return rank(a) - rank(b) })
	}
	return out, errors.Join(errs...)
}

// rank orders the entries: everything else first (all alike), then the
// store's own files in journal.StoreFiles' order.
func rank(name string) int { return slices.Index(journal.StoreFiles(), name) }

// enoughRoom refuses a file system too full to take the few blocks a move
// needs, before anything is changed.
func enoughRoom(f fileSystem, dir int) error {
	free, err := f.Free(dir)
	if err != nil {
		return fmt.Errorf("read the free space: %w", err)
	}
	if free < minFree {
		return fmt.Errorf("only %d bytes are free, and the move needs %d (it copies nothing, but it writes directory entries and a record); free some space, never by deleting anything of the store", free, minFree)
	}
	return nil
}

// begin makes the archive directory and then the record, each durable before
// it returns the open archive directory. Nothing has moved yet: when it
// fails, the store is as it was, and an empty archive directory is removed
// again.
func (o Options) begin(dir int, rec Record, resume bool) (int, error) {
	fail := func(err error) (int, error) {
		if resume {
			return -1, fmt.Errorf("%w: %w", ErrIncomplete, err)
		}
		return -1, fmt.Errorf("%w: %w", ErrRefused, err)
	}
	// What the store's last writers left pending goes to the disk first, so
	// that a failing disk refuses here and not half way.
	if err := o.fs.SyncAll(dir); err != nil {
		return fail(fmt.Errorf("sync the file system of %s: %w", o.StateDir, err))
	}
	if err := o.fs.Mkdir(dir, ArchiveRoot); err != nil && !errors.Is(err, unix.EEXIST) {
		return fail(fmt.Errorf("create %s: %w", filepath.Join(o.StateDir, ArchiveRoot), err))
	}
	if err := o.fs.SyncDir(dir); err != nil {
		return fail(fmt.Errorf("sync %s: %w", o.StateDir, err))
	}
	root, err := openDir(dir, ArchiveRoot)
	if err != nil {
		return fail(err)
	}
	defer func() { _ = unix.Close(root) }()
	path := filepath.Join(o.StateDir, ArchiveRoot, rec.Archive)
	if !resume {
		if err := o.fs.Mkdir(root, rec.Archive); err != nil {
			return fail(fmt.Errorf("create the archive %s (an existing one is never written to; run the command again for another name): %w", path, err))
		}
		if err := o.fs.SyncDir(root); err != nil {
			return fail(errors.Join(fmt.Errorf("sync %s: %w", filepath.Join(o.StateDir, ArchiveRoot), err), o.fs.Rmdir(root, rec.Archive)))
		}
	}
	archive, err := openDir(root, rec.Archive)
	if err != nil {
		return fail(err)
	}
	if !guard.Off(guard.SetAsideRecordFirst) {
		if err := o.writeRecord(dir, RecordFile, rec); err != nil {
			_ = unix.Close(archive)
			if resume {
				return fail(fmt.Errorf("write the record: %w", err))
			}
			// The record may have replaced the old one and only its sync
			// have failed: the archive directory is then in use.
			if cur, ok, rerr := ReadRecord(o.StateDir, o.UID); rerr != nil || (ok && cur.Archive == rec.Archive) {
				return -1, fmt.Errorf("%w: write the record: %w. Run %q again", ErrIncomplete, err, Command)
			}
			return fail(errors.Join(fmt.Errorf("write the record: %w", err), o.fs.Rmdir(root, rec.Archive)))
		}
		if err := o.writeCopy(dir, rec); err != nil {
			_ = unix.Close(archive)
			return -1, fmt.Errorf("%w: write the copy of the record: %w. Run %q again", ErrIncomplete, err, Command)
		}
	}
	return archive, nil
}

// copyName is the name in ArchiveRoot of the copy of the record that set the
// archive aside. Nothing reads it: it is there for an operator whose record
// is damaged.
func copyName(archive string) string { return archive + ".json" }

// writeCopy writes the record beside its archive too.
func (o Options) writeCopy(dir int, rec Record) error {
	root, err := openDir(dir, ArchiveRoot)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(root) }()
	return o.writeRecord(root, copyName(rec.Archive), rec)
}

// moveAll moves every entry that does not stay into the archive, one rename
// at a time, each durable (the archive's directory first, then the state
// directory's) before the next. An entry is in exactly one of the two at any
// time. It lists the directory again until nothing is left.
func (o Options) moveAll(dir, archive int) ([]string, error) {
	var moved []string
	for range maxPasses {
		l, err := o.toMove(dir)
		if err != nil {
			return moved, err
		}
		if len(l.move) == 0 {
			return moved, nil
		}
		for _, name := range l.move {
			if err := o.moveOne(dir, archive, name); err != nil {
				return moved, err
			}
			moved = append(moved, name)
		}
	}
	return moved, fmt.Errorf("something keeps creating entries in %s; stop the agent's unit", o.StateDir)
}

// moveOne moves one entry. A name the archive has already (an executor
// directory that a refused start of the agent made again, say) is kept, and
// the entry goes beside it under a numbered name.
func (o Options) moveOne(dir, archive int, name string) error {
	to := name
	for n := 2; ; n++ {
		err := o.fs.Move(dir, name, archive, to)
		if err == nil {
			break
		}
		if !errors.Is(err, unix.EEXIST) || n > 1000 {
			return fmt.Errorf("move %s: %w", filepath.Join(o.StateDir, name), err)
		}
		to = fmt.Sprintf("%s.%d", name, n)
	}
	if err := o.fs.SyncDir(archive); err != nil {
		return fmt.Errorf("sync the archive directory: %w", err)
	}
	if err := o.fs.SyncDir(dir); err != nil {
		return fmt.Errorf("sync %s: %w", o.StateDir, err)
	}
	return nil
}

// writeRecord replaces the file name of dir by the record: a new file, synced,
// renamed over it, and the directory synced.
func (o Options) writeRecord(dir int, name string, rec Record) error {
	b, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return fmt.Errorf("encode the record: %w", err)
	}
	tmp := fmt.Sprintf("%s%d", recordTempPrefix, o.Now().UnixNano())
	if err := o.fs.WriteFile(dir, tmp, append(b, '\n')); err != nil {
		return err
	}
	if err := o.fs.Replace(dir, tmp, name); err != nil {
		return err
	}
	return o.fs.SyncDir(dir)
}

// openDir opens the directory name in the open directory at, never through a
// symbolic link.
func openDir(at int, name string) (int, error) {
	fd, err := unix.Openat(at, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, fmt.Errorf("open the directory %s: %w", name, err)
	}
	return fd, nil
}

// list returns the names in the open directory dir, sorted.
func list(dir int) ([]string, error) {
	fd, err := openDir(dir, ".")
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), ".") // #nosec G115 -- a file descriptor
	defer func() { _ = f.Close() }()
	names, err := f.Readdirnames(-1)
	if err != nil {
		return nil, err
	}
	slices.Sort(names)
	return names, nil
}

// osFS is the system's fileSystem.
type osFS struct{}

func (osFS) Free(dir int) (uint64, error) {
	var st unix.Statfs_t
	if err := unix.Fstatfs(dir, &st); err != nil {
		return 0, err
	}
	return st.Bavail * uint64(st.Bsize), nil // #nosec G115 -- a block size is positive
}

func (osFS) SyncAll(dir int) error { return unix.Syncfs(dir) }

func (osFS) SyncDir(dir int) error { return unix.Fsync(dir) }

func (osFS) Mkdir(dir int, name string) error { return unix.Mkdirat(dir, name, 0o700) }

func (osFS) Rmdir(dir int, name string) error { return unix.Unlinkat(dir, name, unix.AT_REMOVEDIR) }

func (osFS) Move(from int, name string, to int, toName string) error {
	flags := uint(unix.RENAME_NOREPLACE)
	if guard.Off(guard.SetAsideNoReplace) {
		flags = 0
	}
	err := unix.Renameat2(from, name, to, toName, flags)
	if flags == 0 || !errors.Is(err, unix.EINVAL) && !errors.Is(err, unix.ENOSYS) {
		return err
	}
	// A file system without RENAME_NOREPLACE: nothing else writes the
	// archive, so a look before the rename is enough.
	var st unix.Stat_t
	if err := unix.Fstatat(to, toName, &st, unix.AT_SYMLINK_NOFOLLOW); err == nil {
		return unix.EEXIST
	} else if !errors.Is(err, unix.ENOENT) {
		return err
	}
	return unix.Renameat(from, name, to, toName)
}

func (osFS) WriteFile(dir int, name string, data []byte) error {
	fd, err := unix.Openat(dir, name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return fmt.Errorf("create %s: %w", name, err)
	}
	f := os.NewFile(uintptr(fd), name) // #nosec G115 -- a file descriptor
	_, werr := f.Write(data)
	serr := f.Sync()
	cerr := f.Close()
	if err := errors.Join(werr, serr, cerr); err != nil {
		_ = unix.Unlinkat(dir, name, 0) // the half-written record, never a file of the store
		return fmt.Errorf("write %s: %w", name, err)
	}
	return nil
}

func (osFS) Replace(dir int, name, over string) error { return unix.Renameat(dir, name, dir, over) }

// InStateDir reports whether path names something in stateDir that a
// set-aside would move away: a hand-off file an operator put there.
func InStateDir(stateDir, path string) bool {
	abs, err := filepath.Abs(path)
	if err != nil {
		return true
	}
	rel, err := filepath.Rel(stateDir, abs)
	if err != nil || rel == ".." || strings.HasPrefix(rel, "../") {
		return false
	}
	first, _, _ := strings.Cut(rel, "/")
	return !keep(first)
}
