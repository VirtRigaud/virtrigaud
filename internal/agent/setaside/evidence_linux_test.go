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
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/projectbeskar/virtrigaud/internal/agent/enrol"
	"github.com/projectbeskar/virtrigaud/internal/agent/executor/none"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal/journaltest"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
)

// oldCertificates are staged records that a host whose last enrolment was 1
// at oldEpoch must never accept.
var oldCertificates = map[string]hostidentity.Record{
	"the old certificate":                record(1, oldEpoch),
	"the old enrolment at a later epoch": record(1, oldEpoch+4),
}

// TestSetAsideDamagedPages: a damaged store file (a page copied over another,
// flipped bytes, a damaged page header, a cut file), which the database may
// still open, proves nothing. Whatever is left beside
// it, a certificate the host used before is never accepted; with the marker and
// the recorded start epoch, the re-key's certificate always is.
func TestSetAsideDamagedPages(t *testing.T) {
	if !journaltest.InChild(t, 3*time.Minute) {
		return
	}
	const files = 400                         // for each combination
	rng := rand.New(rand.NewSource(20261228)) // #nosec G404 -- a seeded test
	e := newEnv(t).quarantine()
	db := filepath.Join(e.dir, journal.StoreFile)
	marker := filepath.Join(e.dir, journal.MarkerFile)
	epoch := filepath.Join(e.o.PKIDir, enrol.FileStartEpoch)
	read := func(p string) []byte { b, err := os.ReadFile(p); must(t, err); return b }
	whole, wholeMarker, wholeEpoch := read(db), read(marker), read(epoch)
	e.o.DryRun = true
	run := func(staged hostidentity.Record) error { o := e.o; o.Staged = staged; _, err := Run(o); return err }
	for _, hasMarker := range []bool{true, false} {
		for _, hasEpoch := range []bool{true, false} {
			name := fmt.Sprintf("marker %v, start epoch %v", hasMarker, hasEpoch)
			must(t, os.RemoveAll(marker))
			must(t, os.RemoveAll(epoch))
			if hasMarker {
				must(t, os.WriteFile(marker, wholeMarker, 0o600))
			}
			if hasEpoch {
				must(t, os.WriteFile(epoch, wholeEpoch, 0o600))
			}
			accepted := map[string]int{}
			for i := range files {
				b := journaltest.DamageFile(rng, whole, os.Getpagesize())
				must(t, os.WriteFile(db, b, 0o600))
				for what, staged := range oldCertificates {
					switch err := run(staged); {
					case err == nil:
						accepted[what]++
					case !errors.Is(err, ErrRefused):
						t.Fatalf("%s: %v", name, err)
					}
				}
				if hasMarker && hasEpoch {
					if err := run(record(2, oldEpoch+1)); err != nil {
						t.Fatalf("%s: file %d: the re-key's certificate: %v", name, i, err)
					}
				}
			}
			for what, n := range accepted {
				t.Errorf("%s: %s was accepted for %d of %d damaged stores", name, what, n, files)
			}
		}
	}
}

// TestSetAsideStoreIsVerified: the store file proves the host's enrolments only
// when it passes the checks the agent makes when it opens it: with the
// recorded start epoch gone, a store that fails one of them is refused.
func TestSetAsideStoreIsVerified(t *testing.T) {
	for name, tc := range map[string]struct {
		edit func(e *env)
		ok   bool
	}{
		"sound but for the failed write": {edit: func(*env) {}, ok: true},
		"no anchor log":                  {edit: func(e *env) { must(e.t, os.Remove(filepath.Join(e.dir, journal.AnchorFile))) }},
		"an empty anchor log":            {edit: func(e *env) { must(e.t, os.Truncate(filepath.Join(e.dir, journal.AnchorFile), 0)) }},
		"no marker":                      {edit: func(e *env) { must(e.t, os.Remove(filepath.Join(e.dir, journal.MarkerFile))) }},
		"another store's marker": {edit: func(e *env) {
			b, err := os.ReadFile(filepath.Join(newEnv(e.t).dir, journal.MarkerFile))
			must(e.t, err)
			must(e.t, os.WriteFile(filepath.Join(e.dir, journal.MarkerFile), b, 0o600))
		}},
		"rolled back": {edit: func(e *env) {
			// The store file from before the last enrolment, and the other files
			// from after it.
			e2 := newEnv(e.t)
			before, err := os.ReadFile(filepath.Join(e2.dir, journal.StoreFile))
			must(e.t, err)
			e2.withStore(func(st *opstore.Store) {
				must(e.t, st.EstablishContinuity(context.Background()))
				must(e.t, st.Reenrol(context.Background(), opstore.Enrolment{ID: id(4), ProviderUID: "p", HostID: "host-a", InstallID: id(9), StartEpoch: oldEpoch + 1}))
			})
			e2.quarantine()
			for _, n := range []string{journal.AnchorFile, journal.MarkerFile, journal.QuarantineFile} {
				b, err := os.ReadFile(filepath.Join(e2.dir, n))
				must(e.t, err)
				must(e.t, os.WriteFile(filepath.Join(e.dir, n), b, 0o600))
			}
			must(e.t, os.WriteFile(filepath.Join(e.dir, journal.StoreFile), before, 0o600))
			e.o.Staged = record(2, oldEpoch+1) // the epoch the lost commit used
		}},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t).quarantine()
			must(t, os.Remove(filepath.Join(e.o.PKIDir, enrol.FileStartEpoch)))
			tc.edit(e)
			e.o.DryRun = true
			_, err := Run(e.o)
			if tc.ok && err != nil {
				t.Errorf("refused: %v", err)
			}
			if !tc.ok && (!errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "cannot be shown")) {
				t.Errorf("%v, want a refusal", err)
			}
		})
	}
}

// TestSetAsideNeverEnrolled: a store that names no enrolment proves nothing.
func TestSetAsideNeverEnrolled(t *testing.T) {
	e := newEnv(t)
	for _, n := range append(journal.StoreFiles(), pkiName+"/"+enrol.FileStartEpoch) {
		must(t, os.RemoveAll(filepath.Join(e.dir, n)))
	}
	st, err := opstore.Open(context.Background(), opstore.Options{Journal: journal.Options{Dir: e.dir}, Executor: none.Executor{}})
	must(t, err)
	st.Journal().Quarantine(journal.LostIOError, "test")
	must(t, st.Close())
	if _, err := Run(e.o); !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "cannot be shown") {
		t.Errorf("a store without a history: %v", err)
	}
	e.write(pkiName+"/"+enrol.FileStartEpoch, "0\n", 0o600)
	if _, err := Run(e.o); !errors.Is(err, ErrRefused) {
		t.Errorf("start epoch 0 counts as known: %v", err)
	}
}

// TestSetAsideResumeKeepsWhatWasRefused: what a later run learns of the host's
// enrolments goes into the record too.
func TestSetAsideResumeKeepsWhatWasRefused(t *testing.T) {
	e := newEnv(t).quarantine()
	if crashed, err := runCrashing(e.o, &faultFS{at: 18}); !crashed {
		t.Fatal(err)
	}
	must(t, enrol.WriteStartEpoch(e.o.PKIDir, oldEpoch+2))
	if _, err := Run(e.o); !errors.Is(err, ErrRefused) {
		t.Fatalf("a certificate that is not later than the recorded start epoch: %v", err)
	}
	e.o.Staged = record(3, oldEpoch+3)
	_, err := Run(e.o)
	must(t, err)
	if err := CheckStart(e.dir, e.o.UID, record(2, oldEpoch+1)); !errors.Is(err, ErrOldEnrolment) {
		t.Errorf("a certificate that was refused starts the agent: %v", err)
	}
}

// TestSetAsideChecksTheScopeAgain: a VM process that appears after the checks
// stops the command before anything is written.
func TestSetAsideChecksTheScopeAgain(t *testing.T) {
	e := newEnv(t).quarantine()
	want := tree(t, e.dir)
	calls := 0
	e.o.ScopeEmpty = func() error {
		if calls++; calls > 1 {
			return errScopeBusy
		}
		return nil
	}
	if _, err := Run(e.o); !errors.Is(err, ErrRefused) || !errors.Is(err, errScopeBusy) {
		t.Errorf("%v", err)
	}
	sameTree(t, "after the refusal", tree(t, e.dir), want)
}

// TestUnreadableRecordNamesTheWayOut: an unusable record names the guide.
func TestUnreadableRecordNamesTheWayOut(t *testing.T) {
	e := newEnv(t)
	e.write(RecordFile, "{", 0o600)
	for what, err := range map[string]error{"start": CheckStart(e.dir, e.o.UID, e.o.Staged), "install": CheckInstall(nil, e.dir, e.o.UID)} {
		if !errors.Is(err, ErrRecord) || !strings.Contains(err.Error(), "do not delete it") || !strings.Contains(err.Error(), Guide) {
			t.Errorf("%s: %v", what, err)
		}
	}
}

// TestSetAsideNotesARestoredStore: for a reason that a restored older copy of
// the state directory can have, the operator is told what the files cannot
// show.
func TestSetAsideNotesARestoredStore(t *testing.T) {
	for reason, want := range map[journal.LostReason]bool{
		journal.LostRolledBack: true, journal.LostInconsistentStore: true, journal.LostLedgerAhead: true, journal.LostHWRegressed: true,
		journal.LostIOError: false, journal.LostAdminQuarantine: false, journal.LostJournalCorrupt: false,
	} {
		e := newEnv(t)
		e.withStore(func(st *opstore.Store) { st.Journal().Quarantine(reason, "test") })
		e.o.DryRun = true
		res, err := Run(e.o)
		must(t, err)
		if got := slices.Contains(res.Notes, restoredNote); got != want {
			t.Errorf("%s: note %v, want %v", reason, got, want)
		}
	}
}

// TestSetAsideNotesAnUnrecordedReason: an empty quarantine file does not say why
// the store was lost, so it may be a restored one.
func TestSetAsideNotesAnUnrecordedReason(t *testing.T) {
	e := newEnv(t)
	must(t, os.WriteFile(filepath.Join(e.dir, journal.QuarantineFile), nil, 0o600))
	e.o.DryRun = true
	res, err := Run(e.o)
	must(t, err)
	if res.Reason != string(journal.LostIOError) || !slices.Contains(res.Notes, restoredNote) {
		t.Errorf("reason %q, notes %q", res.Reason, res.Notes)
	}
}

// TestSetAsideUnreadableStore: a store without a quarantine record that the
// disk fails to read is set aside only when that is asked for, with every other
// check, and without reading it. The flag is worth nothing for a store that
// can be read.
func TestSetAsideUnreadableStore(t *testing.T) {
	failing := func(e *env) *journaltest.FailingDisk {
		d := &journaltest.FailingDisk{Page: 3}
		d.Fails.Store(-1)
		e.o.JournalFS = d
		return d
	}
	refused := func(t *testing.T, e *env, want string) {
		t.Helper()
		before := tree(t, e.dir)
		if _, err := Run(e.o); !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), want) {
			t.Errorf("%v, want a refusal %q", err, want)
		}
		sameTree(t, "after the refusal", tree(t, e.dir), before)
	}
	t.Run("without the flag", func(t *testing.T) {
		e := newEnv(t)
		d := failing(e)
		refused(t, e, UnreadableFlag)
		if err := CheckInstall(d, e.dir, e.o.UID); err == nil || !strings.Contains(err.Error(), UnreadableFlag) {
			t.Errorf("enroll install: %v", err)
		}
	})
	t.Run("a store that reads again", func(t *testing.T) {
		e := newEnv(t)
		failing(e).Fails.Store(2)
		e.o.AcceptUnreadable = true
		refused(t, e, "no quarantine record")
	})
	t.Run("a sound store", func(t *testing.T) {
		e := newEnv(t)
		e.o.AcceptUnreadable = true
		refused(t, e, "no quarantine record")
	})
	t.Run("a damaged store", func(t *testing.T) {
		e := newEnv(t)
		must(t, os.WriteFile(filepath.Join(e.dir, journal.StoreFile), slices.Repeat([]byte{0xff}, 1<<16), 0o600))
		e.o.AcceptUnreadable = true
		refused(t, e, "Start the agent")
	})
	for name, tc := range map[string]struct {
		edit func(e *env)
		want string
	}{
		"a VM process":      {func(e *env) { e.o.ScopeEmpty = func() error { return errScopeBusy } }, "VM scope"},
		"the old enrolment": {func(e *env) { e.o.Staged = record(1, oldEpoch) }, "used before"},
		"an earlier epoch":  {func(e *env) { e.o.Staged = record(2, oldEpoch) }, "last start epoch"},
		"no start epoch":    {func(e *env) { must(e.t, os.Remove(filepath.Join(e.o.PKIDir, enrol.FileStartEpoch))) }, "cannot be shown"},
		"no marker":         {func(e *env) { must(e.t, os.Remove(filepath.Join(e.dir, journal.MarkerFile))) }, "cannot be shown"},
	} {
		t.Run("with the flag, "+name, func(t *testing.T) {
			e := newEnv(t)
			failing(e)
			e.o.AcceptUnreadable = true
			tc.edit(e)
			refused(t, e, tc.want)
		})
	}
	t.Run("with a quarantine record", func(t *testing.T) {
		e := newEnv(t).quarantine()
		want := e.old()
		d := failing(e)
		res, err := Run(e.o)
		must(t, err)
		if res.Reason != string(journal.LostIOError) || slices.Contains(res.Notes, restoredNote) {
			t.Errorf("reason %q, notes %q", res.Reason, res.Notes)
		}
		d.Fails.Store(0)
		e.checkSetAside(res.Archive, want)
	})
	t.Run("the anchor log", func(t *testing.T) {
		e := newEnv(t)
		want := e.old()
		d, name := &journaltest.FailingDisk{}, journal.AnchorFile
		d.File.Store(&name)
		e.o.JournalFS = d
		refused(t, e, UnreadableFlag)
		e.o.AcceptUnreadable = true
		res, err := Run(e.o)
		must(t, err)
		if !slices.Contains(res.Notes, restoredNote) {
			t.Error("a store that could not be checked may be a restored one, and the notes do not say so")
		}
		e.checkSetAside(res.Archive, want)
	})
}

// TestSetAsideUnreadableStoreCrash: the process dies at each step of setting
// such a store aside. The reason is recorded before the first move: running the
// command again finishes, without the flag, and no agent starts before.
func TestSetAsideUnreadableStoreCrash(t *testing.T) {
	for _, after := range []bool{false, true} {
		for at := 1; ; at++ {
			e := newEnv(t)
			want := e.old()
			d := &journaltest.FailingDisk{Page: 3}
			d.Fails.Store(-1)
			o := e.o
			o.JournalFS, o.AcceptUnreadable = d, true
			crashed, err := runCrashing(o, &faultFS{at: at, crashAfter: after})
			if !crashed {
				must(t, err)
				if at < 20 {
					t.Fatalf("only %d steps", at)
				}
				break
			}
			rec, found, err := ReadRecord(e.dir, e.o.UID)
			must(t, err)
			if found && rec.Reason != ReasonUnreadable {
				t.Errorf("crash at %d: the record says %q", at, rec.Reason)
			}
			if found && rec.Phase == phaseMoving {
				if err := CheckStart(e.dir, e.o.UID, e.o.Staged); !errors.Is(err, ErrIncomplete) {
					t.Errorf("crash at %d: start: %v", at, err)
				}
			}
			o.AcceptUnreadable = !found // nothing was recorded yet: it must be asked for again
			res, err := Run(o)
			if err != nil {
				t.Fatalf("crash at %d (after %v): run again: %v", at, after, err)
			}
			got := tree(t, res.Archive)
			for k := range got {
				if strings.HasPrefix(k, recordTempPrefix) {
					delete(got, k)
				}
			}
			sameTree(t, fmt.Sprintf("crash at %d", at), got, want)
			if err := e.start(record(1, oldEpoch)); !errors.Is(err, ErrOldEnrolment) {
				t.Errorf("crash at %d: start with the old certificate: %v", at, err)
			}
			if err := e.start(e.o.Staged); err != nil {
				t.Errorf("crash at %d: start: %v", at, err)
			}
		}
	}
}

// TestSetAsideStoreFileMode: a store file that may not be opened is neither
// quarantined nor unreadable: the refusal says what to correct.
func TestSetAsideStoreFileMode(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root opens every file")
	}
	e := newEnv(t)
	path := filepath.Join(e.dir, journal.StoreFile)
	must(t, os.Chmod(path, 0))
	defer func() { _ = os.Chmod(path, 0o600) }()
	for _, accept := range []bool{false, true} {
		e.o.AcceptUnreadable = accept
		if _, err := Run(e.o); !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "owner and the mode") || strings.Contains(err.Error(), UnreadableFlag) {
			t.Errorf("accept %v: %v", accept, err)
		}
	}
}
