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
	"math/rand"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"

	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal/journaltest"
)

// openPaged opens the store of pagedStore in dir as an agent does.
func openPaged(t *testing.T, dir string, edit ...func(o *journal.Options)) *journal.Store {
	t.Helper()
	o := journal.Options{Dir: dir, Buckets: []string{"a", "b"}}
	for _, f := range edit {
		f(&o)
	}
	s, err := journal.Open(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// lostCorrupt wants the store lost{journal_corrupt} and its quarantine
// recorded beside the store, where the offline look finds it.
func lostCorrupt(t *testing.T, s *journal.Store, dir string) {
	t.Helper()
	if st, why := s.State(); st != journal.StateLost || why != journal.LostJournalCorrupt {
		t.Fatalf("state %v (%s)", st, why)
	}
	if b, err := os.ReadFile(filepath.Join(dir, journal.QuarantineFile)); err != nil || string(b) != string(journal.LostJournalCorrupt) {
		t.Errorf("the quarantine file: %q %v", b, err)
	}
	if st, err := journal.Inspect(nil, dir, nil); err != nil || !st.Quarantined || st.Reason != journal.LostJournalCorrupt {
		t.Errorf("beside the store: %+v %v", st, err)
	}
}

// TestOpen_SelfReferencingPage: an agent's start on a store with a page that
// refers to itself ends in a quarantine, recorded beside the store, which is
// not written to. The buckets that are whole are still read, unless the
// damaged one is needed for the host's answer about itself.
func TestOpen_SelfReferencingPage(t *testing.T) {
	if !journaltest.InChild(t, 2*time.Minute) {
		return
	}
	get := func(s *journal.Store, bucket, key string) (v []byte, err error) {
		err = s.View(context.Background(), func(tx *journal.Tx) error {
			v, err = tx.Get(bucket, []byte(key))
			return err
		})
		return v, err
	}
	for _, tc := range []struct {
		name, bucket string
		quarantined  bool
		served       bool
		edit         func(o *journal.Options)
	}{
		{name: "a record bucket", bucket: "a", served: true},
		{name: "a needed bucket", bucket: "a", edit: func(o *journal.Options) { o.HostBuckets = []string{"a"} }},
		{name: "the chain", bucket: journal.BucketChainForTest},
		{name: "the root", bucket: ""},
		{name: "the root of a quarantined store", bucket: "", quarantined: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := pagedStore(t, 5000, 200)
			path := filepath.Join(dir, journal.StoreFile)
			if tc.bucket == journal.BucketChainForTest { // more commits: pages of its own
				s := openPaged(t, dir)
				if err := s.EstablishContinuity(context.Background()); err != nil {
					t.Fatal(err)
				}
				for i := range 100 {
					if _, err := s.Update(context.Background(), func(tx *journal.Tx) error { return tx.Put("b", []byte("n"), []byte{byte(i)}) }); err != nil {
						t.Fatal(err)
					}
				}
				_ = s.Close()
			}
			if tc.quarantined {
				s := openPaged(t, dir)
				s.Quarantine(journal.LostJournalCorrupt, "test")
				_ = s.Close()
			}
			journaltest.SelfReference(t, path, tc.bucket)
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			for range 2 { // a restart finds the same
				var events []journal.Event
				s := openPaged(t, dir, func(o *journal.Options) {
					o.Events = func(e journal.Event) { events = append(events, e) }
					if tc.edit != nil {
						tc.edit(o)
					}
				})
				lostCorrupt(t, s, dir)
				v, err := get(s, "b", "one")
				if tc.served && (err != nil || string(v) != "inline") || !tc.served && !errors.Is(err, journal.ErrLost) {
					t.Errorf("a whole bucket: %q %v, served %v", v, err, tc.served)
				}
				if v, err := get(s, "a", "x"); err == nil || v != nil || tc.served && !errors.Is(err, journal.ErrCorruptRecord) {
					t.Errorf("the damaged bucket: %q %v", v, err)
				}
				if tc.served {
					if err := s.View(context.Background(), func(tx *journal.Tx) error {
						return tx.ForEach("a", nil, func(_, _ []byte) error { return errors.New("a record") })
					}); !errors.Is(err, journal.ErrCorruptRecord) {
						t.Errorf("ForEach of the damaged bucket: %v", err)
					}
				}
				// Nothing of these reads the damaged pages, or commits.
				_, _, _ = s.LiveSize(), s.Size(), s.BucketStats()
				s.Quarantine(journal.LostRolledBack, "again")
				if _, err := s.Update(context.Background(), func(tx *journal.Tx) error { return tx.Put("b", []byte("k"), nil) }); !errors.Is(err, journal.ErrLost) {
					t.Errorf("Update: %v", err)
				}
				if len(events) == 0 {
					t.Error("no quarantine event")
				}
				if err := s.Close(); err != nil {
					t.Error(err)
				}
			}
			if after, err := os.ReadFile(path); err != nil || string(after) != string(before) {
				t.Errorf("the store file was written to (%v)", err)
			}
		})
	}
}

// freeListPage is the page of the free list of a store file: the one the newer
// meta page names.
func freeListPage(b []byte, size uint64) uint64 {
	const freelist, txid = 32, 48
	m0, m1 := b[pgHeader:], b[size+pgHeader:]
	if ne.Uint64(m1[txid:]) > ne.Uint64(m0[txid:]) {
		m0 = m1
	}
	return ne.Uint64(m0[freelist:])
}

// TestOpen_DamagedFreeList: a damaged free list is found before the writable
// open loads it. It no longer tells which trees are current, so nothing of the
// store is read.
func TestOpen_DamagedFreeList(t *testing.T) {
	if !journaltest.InChild(t, 2*time.Minute) {
		return
	}
	dir := pagedStore(t, 5000, 200)
	path := filepath.Join(dir, journal.StoreFile)
	healthy, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	anchor, err := os.ReadFile(filepath.Join(dir, journal.AnchorFile))
	if err != nil {
		t.Fatal(err)
	}
	size := uint64(os.Getpagesize()) // #nosec G115 -- positive
	id := freeListPage(healthy, size)
	if id == 0 {
		t.Fatal("no free list page")
	}
	for name, damage := range map[string]func(p []byte){
		"a huge count": func(p []byte) {
			ne.PutUint16(p[pgCount:], 0xffff)
			ne.PutUint64(p[pgHeader:], 1<<33)
		},
		"another type":           func(p []byte) { ne.PutUint16(p[pgFlags:], 2) },
		"another id":             func(p []byte) { ne.PutUint64(p, 3) },
		"a page beyond the file": func(p []byte) { ne.PutUint64(p[pgHeader:], 1<<40) },
		"a meta page":            func(p []byte) { ne.PutUint64(p[pgHeader:], 1) },
		"a page twice":           func(p []byte) { copy(p[pgHeader+8:pgHeader+16], p[pgHeader:]) },
	} {
		t.Run(name, func(t *testing.T) {
			b := append([]byte(nil), healthy...)
			damage(b[id*size : (id+1)*size])
			_ = os.Remove(filepath.Join(dir, journal.QuarantineFile))
			if err := os.WriteFile(filepath.Join(dir, journal.AnchorFile), anchor, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, b, 0o600); err != nil {
				t.Fatal(err)
			}
			s := openPaged(t, dir)
			defer func() { _ = s.Close() }()
			lostCorrupt(t, s, dir)
			if err := s.View(context.Background(), func(*journal.Tx) error { return nil }); !errors.Is(err, journal.ErrLost) {
				t.Errorf("a read: %v", err)
			}
		})
	}
}

// TestOpen_RandomDamage: whatever happened to the store file, Open ends, and
// what it calls sound holds every record.
func TestOpen_RandomDamage(t *testing.T) {
	if !journaltest.InChild(t, 4*time.Minute) {
		return
	}
	const records = 3000
	dir := pagedStore(t, records, 200)
	files := map[string][]byte{}
	for _, n := range []string{journal.StoreFile, journal.AnchorFile, journal.MarkerFile} {
		b, err := os.ReadFile(filepath.Join(dir, n))
		if err != nil {
			t.Fatal(err)
		}
		files[n] = b
	}
	lost, sound := 0, 0
	for seed := range int64(5) {
		rng := rand.New(rand.NewSource(100 + seed)) // #nosec G404 -- a seeded test
		b := files[journal.StoreFile]
		for i := range 200 {
			if i%4 == 0 || len(b) < 4*os.Getpagesize() {
				b = files[journal.StoreFile]
			}
			b = journaltest.DamageFile(rng, b, os.Getpagesize())
			_ = os.Remove(filepath.Join(dir, journal.QuarantineFile))
			for n, c := range files {
				if n == journal.StoreFile {
					c = b
				}
				if err := os.WriteFile(filepath.Join(dir, n), c, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			s, err := journal.Open(context.Background(), journal.Options{Dir: dir, Buckets: []string{"a", "b"}})
			if err != nil { // a store of a newer agent, or a damaged version number that says so
				if !errors.Is(err, journal.ErrSchemaTooNew) && len(b) != 0 {
					t.Fatalf("seed %d, file %d: %v", seed, i, err)
				}
				continue
			}
			n := 0
			rerr := s.View(context.Background(), func(tx *journal.Tx) error {
				return tx.ForEach("a", nil, func(_, _ []byte) error { n++; return nil })
			})
			if st, _ := s.State(); st == journal.StateLost {
				lost++
			} else if sound++; rerr != nil || n != records {
				t.Fatalf("seed %d, file %d: sound with %d of %d records: %v", seed, i, n, records, rerr)
			}
			_ = s.Close()
		}
	}
	t.Logf("%d lost, %d sound", lost, sound)
	if lost < 300 {
		t.Error("too few files were found damaged")
	}
}

// TestOpen_NewerAgentsStoreKeepsItsRefusal: a healthy store of a newer agent is
// refused as such, before anything else is looked at, also when it nests
// buckets or holds something this agent would call damaged.
func TestOpen_NewerAgentsStoreKeepsItsRefusal(t *testing.T) {
	if !journaltest.InChild(t, time.Minute) {
		return
	}
	dir := pagedStore(t, 3000, 200)
	path := filepath.Join(dir, journal.StoreFile)
	withBolt(t, dir, func(tx *bolt.Tx) error {
		b, err := tx.CreateBucket([]byte("future"))
		if err != nil {
			return err
		}
		for i := range 300 {
			n, err := b.CreateBucket(fmt.Appendf(nil, "nested-%03d", i))
			if err != nil {
				return err
			}
			if err := n.Put([]byte("k"), make([]byte, 3000)); err != nil {
				return err
			}
		}
		return nil
	})
	rewriteMeta(t, dir, func(m *journalpb.StoreMeta) { m.MinReaderVersion = 99 })
	journaltest.SelfReference(t, path, "a")
	if _, err := journal.Open(context.Background(), journal.Options{Dir: dir, Buckets: []string{"a", "b"}}); !errors.Is(err, journal.ErrSchemaTooNew) {
		t.Fatalf("Open: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(dir, journal.QuarantineFile)); !os.IsNotExist(err) {
		t.Errorf("the refused open recorded a quarantine: %v", err)
	}
}

// TestOpen_UnreadablePage: a page that the disk fails to read says nothing
// about the store. A store with a quarantine record is lost with its reason; one
// without is refused, and nothing is recorded, until the disk reads again. An
// error that goes away at once is not noticed.
func TestOpen_UnreadablePage(t *testing.T) {
	open := func(dir string, d *journaltest.FailingDisk) (*journal.Store, error) {
		return journal.Open(context.Background(), journal.Options{Dir: dir, Buckets: []string{"a", "b"}, FS: d})
	}
	for _, page := range []int64{0, 1, 5, 40} {
		t.Run(fmt.Sprintf("page %d", page), func(t *testing.T) {
			dir := pagedStore(t, 3000, 200)
			d := &journaltest.FailingDisk{Page: page}

			d.Fails.Store(2) // transient
			s, err := open(dir, d)
			if err != nil {
				t.Fatalf("an error that goes away: %v", err)
			}
			if st, why := s.State(); st != journal.StateUnattested {
				t.Fatalf("an error that goes away: %v (%s)", st, why)
			}
			_ = s.Close()

			d.Fails.Store(-1)
			before, err := os.ReadDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := open(dir, d); !errors.Is(err, journal.ErrUnreadable) || !errors.Is(err, syscall.EIO) {
				t.Fatalf("Open on a failing disk: %v", err)
			}
			if after, err := os.ReadDir(dir); err != nil || len(after) != len(before) {
				t.Errorf("the refused open left %v", after)
			}
			st, err := journal.Inspect(d, dir, nil)
			if err != nil || st.Quarantined || !errors.Is(st.Unreadable, journal.ErrUnreadable) || errors.Is(st.StoreErr, journal.ErrPages) {
				t.Errorf("the offline look on a failing disk: %+v %v", st, err)
			}

			d.Fails.Store(0) // the disk reads again
			if s, err = open(dir, d); err != nil {
				t.Fatal(err)
			}
			if st, why := s.State(); st != journal.StateUnattested {
				t.Fatalf("the next open: %v (%s)", st, why)
			}
			s.Quarantine(journal.LostRolledBack, "test")
			_ = s.Close()

			d.Fails.Store(-1)
			for _, remove := range []string{"", journal.QuarantineFile} { // the anchor log's record alone will do
				if remove != "" {
					if err := os.Remove(filepath.Join(dir, remove)); err != nil {
						t.Fatal(err)
					}
				}
				if s, err = open(dir, d); err != nil {
					t.Fatalf("a quarantined store on a failing disk (without %q): %v", remove, err)
				}
				if st, why := s.State(); st != journal.StateLost || why != journal.LostRolledBack {
					t.Errorf("a quarantined store on a failing disk: %v (%s)", st, why)
				}
				if err := s.View(context.Background(), func(*journal.Tx) error { return nil }); !errors.Is(err, journal.ErrLost) {
					t.Errorf("a read of it: %v", err)
				}
				_ = s.Close()
			}
		})
	}
}

// TestOpen_UnreadableFileBesideTheStore: the same for the anchor log and the
// store marker.
func TestOpen_UnreadableFileBesideTheStore(t *testing.T) {
	for _, name := range []string{journal.AnchorFile, journal.MarkerFile} {
		t.Run(name, func(t *testing.T) {
			dir := pagedStore(t, 100, 200)
			d := &journaltest.FailingDisk{}
			d.File.Store(&name)
			o := journal.Options{Dir: dir, Buckets: []string{"a", "b"}, FS: d}
			if _, err := journal.Open(context.Background(), o); !errors.Is(err, journal.ErrUnreadable) {
				t.Fatalf("Open: %v", err)
			}
			if st, err := journal.Inspect(d, dir, nil); err != nil || st.Quarantined || !errors.Is(st.Unreadable, journal.ErrUnreadable) {
				t.Errorf("the offline look: %+v %v", st, err)
			}
			if err := os.WriteFile(filepath.Join(dir, journal.QuarantineFile), []byte("io_error"), 0o600); err != nil {
				t.Fatal(err)
			}
			s, err := journal.Open(context.Background(), o)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = s.Close() }()
			if st, why := s.State(); st != journal.StateLost || why != journal.LostIOError {
				t.Errorf("quarantined: %v (%s)", st, why)
			}
		})
	}
}

// TestOpen_StaleTree: a bucket, or the root, that names a whole tree of an
// earlier state is found by its pages: the free list names them as unused. Such
// a tree would answer "absent" for every record since.
func TestOpen_StaleTree(t *testing.T) {
	if !journaltest.InChild(t, 2*time.Minute) {
		return
	}
	for _, bucket := range []string{"a", ""} {
		t.Run("bucket "+bucket, func(t *testing.T) {
			dir := pagedStore(t, 3000, 200)
			path := filepath.Join(dir, journal.StoreFile)
			old := journaltest.RootPage(t, path, bucket)
			s := openPaged(t, dir)
			if err := s.EstablishContinuity(context.Background()); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Update(context.Background(), func(tx *journal.Tx) error { return tx.Put("a", []byte("new"), []byte("record")) }); err != nil {
				t.Fatal(err)
			}
			_ = s.Close()
			journaltest.StaleRoot(t, path, bucket, old)
			s = openPaged(t, dir)
			defer func() { _ = s.Close() }()
			lostCorrupt(t, s, dir)
			read := func(b, k string) error {
				return s.View(context.Background(), func(tx *journal.Tx) error { _, err := tx.Get(b, []byte(k)); return err })
			}
			if err := read("a", "new"); !errors.Is(err, journal.ErrCorruptRecord) && !errors.Is(err, journal.ErrLost) {
				t.Errorf("a record that the stale tree lacks: %v", err)
			}
			if err := read("b", "one"); (err == nil) != (bucket != "") {
				t.Errorf("another bucket: %v", err)
			}
		})
	}
}
