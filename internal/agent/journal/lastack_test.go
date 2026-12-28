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

package journal_test

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal/journaltest"
)

// anchorFS is a MemFS whose anchor log writes go through hook.
type anchorFS struct {
	*journaltest.MemFS
	hook atomic.Pointer[func() error]
}

func (a *anchorFS) OpenFile(name string, flag int, perm fs.FileMode) (journal.File, error) {
	f, err := a.MemFS.OpenFile(name, flag, perm)
	if err != nil || !strings.HasSuffix(name, journal.AnchorFile) {
		return f, err
	}
	return &anchorFile{File: f, fs: a}, nil
}

type anchorFile struct {
	journal.File
	fs *anchorFS
}

func (f *anchorFile) Write(p []byte) (int, error) {
	if h := f.fs.hook.Load(); h != nil {
		if err := (*h)(); err != nil {
			return 0, err
		}
	}
	return f.File.Write(p)
}

// openAnchorEnv opens a ready store of e on an anchorFS, with a Summary that
// reads key k, and collects its events.
func openAnchorEnv(t *testing.T, e *env, events *[]journal.Event) (*journal.Store, *anchorFS) {
	t.Helper()
	afs := &anchorFS{MemFS: e.mem}
	o := e.opts
	o.Dir, o.FS = e.dir, afs
	o.Summary = func(tx *journal.Tx) (any, error) {
		v, err := tx.Get(testBucket, []byte("k"))
		return string(v), err
	}
	if events != nil {
		o.Events = func(ev journal.Event) { *events = append(*events, ev) }
	}
	s, err := journal.Open(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if err := s.EstablishContinuity(context.Background()); err != nil {
		t.Fatal(err)
	}
	return s, afs
}

func diskFull() error {
	return &fs.PathError{Op: "write", Path: journal.AnchorFile, Err: syscall.ENOSPC}
}

// A failed anchor append is reported with its cause, in the error and in the
// quarantine event, and is still a loss.
func TestAnchorAppendFailureNamesItsCause(t *testing.T) {
	e := newEnv(t)
	var events []journal.Event
	s, afs := openAnchorEnv(t, e, &events)
	put(t, s, "k", "1")
	hook := diskFull
	afs.hook.Store(&hook)
	_, err := s.Update(context.Background(), func(tx *journal.Tx) error { return tx.Put(testBucket, []byte("k"), []byte("2")) })
	var lost *journal.LostError
	if !errors.Is(err, journal.ErrLost) || !errors.As(err, &lost) || lost.Reason != journal.LostIOError {
		t.Fatalf("err = %v, want lost{io_error}", err)
	}
	if !errors.Is(err, syscall.ENOSPC) {
		t.Errorf("err = %v: the cause is lost", err)
	}
	if len(events) != 1 || events[0].Reason != journal.LostIOError || !strings.Contains(events[0].Detail, syscall.ENOSPC.Error()) {
		t.Errorf("events = %+v: the cause is lost", events)
	}
}

// After a loss that closed the database, the store remembers exactly its last
// acknowledged commit: the position, the summary and the heads up to it, and
// nothing of the commit whose anchor append failed. It still serves no read.
func TestAfterLoss(t *testing.T) {
	e := newEnv(t)
	s, _ := openAnchorEnv(t, e, nil)
	heads := map[uint64][32]byte{}
	for i := 0; i < 5; i++ {
		p := put(t, s, "k", string(rune('a'+i)))
		heads[p.Seq] = p.Head
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	// The heads from before this open are read back from the chain.
	s, afs := openAnchorEnv(t, e, nil)
	last := put(t, s, "k", "last")
	heads[last.Seq] = last.Head
	if _, ok := s.AfterLoss(); ok {
		t.Fatal("a store that is not lost remembers a loss")
	}
	hook := diskFull
	afs.hook.Store(&hook)
	if _, err := s.Update(context.Background(), func(tx *journal.Tx) error {
		return tx.Put(testBucket, []byte("k"), []byte("never acknowledged"))
	}); err == nil {
		t.Fatal("the commit did not fail")
	}
	r, ok := s.AfterLoss()
	if !ok || r.Reason != journal.LostIOError || r.Position != last || r.Summary != "last" {
		t.Fatalf("after the loss: %+v (%v), want position %+v", r, ok, last)
	}
	for seq, want := range heads {
		if h, ok := r.HeadAt(seq); !ok || h != want {
			t.Errorf("head at %d = %x (%v), want %x", seq, h, ok, want)
		}
	}
	if _, ok := r.HeadAt(last.Seq + 1); ok {
		t.Error("a head beyond the last acknowledged position")
	}
	if _, ok := r.HeadAt(0); ok {
		t.Error("a head at 0")
	}
	if err := s.View(context.Background(), func(*journal.Tx) error { return nil }); !errors.Is(err, journal.ErrLost) {
		t.Errorf("a read after the loss: %v", err)
	}
	wantLost(t, s, journal.LostIOError)
	_ = s.Close()
	if _, ok := s.AfterLoss(); ok {
		t.Error("a closed store remembers")
	}
	// A store that is lost already at open remembers nothing.
	if s = e.open(); func() bool { _, ok := s.AfterLoss(); return ok }() {
		t.Error("a store lost at open remembers")
	}
}

// A read that sees a commit whose anchor record is not written yet does not
// return before the commit is acknowledged, and fails when it is not: no
// caller can report a position that the loss then takes back.
func TestViewWaitsForTheAcknowledgement(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{{"acknowledged", nil}, {"failed", diskFull()}} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			s, afs := openAnchorEnv(t, e, nil)
			before := put(t, s, "k", "1")

			// The read passes the store's lock before the commit takes it, and
			// begins between the database commit and the anchor append.
			view := s.StartViewForTest()
			appending, release := make(chan struct{}), make(chan struct{})
			hook := func() error { close(appending); <-release; return tc.err }
			afs.hook.Store(&hook)
			done := make(chan error, 1)
			go func() {
				_, err := s.Update(context.Background(), func(tx *journal.Tx) error { return tx.Put(testBucket, []byte("k"), []byte("2")) })
				done <- err
			}()
			<-appending
			none := func() error { return nil }
			afs.hook.Store(&none)
			var saw uint64
			read := make(chan error, 1)
			go func() {
				read <- view(func(tx *journal.Tx) error {
					p, _ := tx.CommittedPosition()
					saw = p.Seq
					return nil
				})
			}()
			select {
			case err := <-read:
				close(release) // the store cannot be closed while the commit hangs
				<-done
				t.Fatalf("the read returned (%v) before the commit was acknowledged", err)
			case <-time.After(100 * time.Millisecond):
			}
			close(release)
			uerr, rerr := <-done, <-read
			if saw != before.Seq+1 {
				t.Fatalf("the read saw %d, want the commit in progress (%d)", saw, before.Seq+1)
			}
			if tc.err == nil && (uerr != nil || rerr != nil) {
				t.Fatalf("update %v, read %v", uerr, rerr)
			}
			if tc.err != nil && (!errors.Is(uerr, journal.ErrLost) || !errors.Is(rerr, journal.ErrLost)) {
				t.Fatalf("update %v, read %v, want both lost", uerr, rerr)
			}
		})
	}
}

// A damaged page that makes bbolt panic while Open scans the store: the store
// is journal_corrupt, and what is not on that page is still read.
func TestOpen_DamagedPageStillServesReads(t *testing.T) {
	e := newEnv(t)
	s := e.ready()
	for i := 0; i < 200; i++ {
		put(t, s, fmt.Sprintf("k%03d", i), strings.Repeat("v", 100))
	}
	want := s.Position()
	_ = s.Close()
	journaltest.ZeroLeafPage(t, filepath.Join(e.dir, journal.StoreFile), testBucket)

	s = e.open()
	wantLost(t, s, journal.LostJournalCorrupt)
	err := s.View(context.Background(), func(tx *journal.Tx) error {
		if p, ok := tx.CommittedPosition(); !ok || p != want {
			t.Errorf("position %+v (%v), want %+v", p, ok, want)
		}
		if v, err := tx.Get(testBucket, []byte("k199")); err != nil || len(v) != 100 {
			t.Errorf("a record on another page: %q, %v", v, err)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("a store damaged on one page serves no read: %v", err)
	}
	if _, ok := s.AfterLoss(); ok {
		t.Error("a store lost at open remembers")
	}
}

// Reading the summary at open panics, as a damaged page makes it: the store is
// lost like any other store that open finds damaged, and still serves reads.
func TestOpen_PanicInSummaryStillServesReads(t *testing.T) {
	e := newEnv(t)
	s := e.ready()
	put(t, s, "k", "1")
	_ = s.Close()
	e.opts.Summary = func(*journal.Tx) (any, error) { panic("damaged page") }
	s = e.open()
	wantLost(t, s, journal.LostJournalCorrupt)
	if err := s.View(context.Background(), func(*journal.Tx) error { return nil }); err != nil {
		t.Fatalf("no read is served: %v", err)
	}
	if _, ok := s.AfterLoss(); ok {
		t.Error("a store lost at open remembers")
	}
}
