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
	"encoding/binary"
	"errors"
	"fmt"
	"hash/fnv"
	"math/rand"
	"os"
	"path/filepath"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"

	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal/journaltest"
)

// pagedStore makes a store with n records of size bytes in bucket "a" and
// returns its directory.
func pagedStore(t *testing.T, n, size int) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "state")
	st, err := journal.Open(context.Background(), journal.Options{Dir: dir, Buckets: []string{"a", "b"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.EstablishContinuity(context.Background()); err != nil {
		t.Fatal(err)
	}
	const batch = 1000
	for i := 0; i < n; i += batch {
		if _, err := st.Update(context.Background(), func(tx *journal.Tx) error {
			for j := i; j < min(n, i+batch); j++ {
				// Keys out of order: pages split and are freed.
				if err := tx.Put("a", fmt.Appendf(nil, "%08x", uint32(j)*2654435761), make([]byte, size+j%7)); err != nil { // #nosec G115 -- small
					return err
				}
			}
			return tx.Put("b", []byte("one"), []byte("inline"))
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	return dir
}

// inspect is journal.Inspect with a read of every record.
func inspect(t *testing.T, dir string) (journal.OfflineState, int) {
	t.Helper()
	n := 0
	st, err := journal.Inspect(nil, dir, func(tx *journal.Tx) error {
		return tx.ForEach("a", nil, func(_, _ []byte) error { n++; return nil })
	})
	if err != nil {
		t.Fatal(err)
	}
	return st, n
}

// TestInspectHealthyStore: the page check passes a store of tens of MiB with
// branch, leaf, overflow and freed pages, nested and inline buckets, and
// reaches exactly the pages bbolt counts.
func TestInspectHealthyStore(t *testing.T) {
	dir := pagedStore(t, 60_000, 500)
	path := filepath.Join(dir, journal.StoreFile)
	// Records larger than a page, in a store of their own.
	big := pagedStore(t, 200, 20_000)
	for _, d := range []string{dir, big} {
		if st, n := inspect(t, d); !st.StoreRead || !st.Verified || n == 0 {
			t.Fatalf("a healthy store: %+v, %d records", st, n)
		}
	}
	for _, p := range []string{path, filepath.Join(big, journal.StoreFile)} {
		db, err := bolt.Open(p, 0o600, &bolt.Options{ReadOnly: true})
		if err != nil {
			t.Fatal(err)
		}
		var want int
		if err := db.View(func(tx *bolt.Tx) error {
			s := tx.Cursor().Bucket().Stats() // the root's pages and every bucket's
			want = s.BranchPageN + s.BranchOverflowN + s.LeafPageN + s.LeafOverflowN
			got, err := journal.CheckPagesForTest(p, tx)
			if err != nil || got != want {
				t.Errorf("%s: %d pages checked, bbolt counts %d: %v", filepath.Base(filepath.Dir(p)), got, want, err)
			}
			if want < 100 {
				t.Errorf("only %d pages: the store is too small for this test", want)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

var ne = binary.NativeEndian

// Offsets of the bbolt page layout, for the crafted pages.
const (
	pgHeader, pgFlags, pgCount, pgOverflow = 16, 8, 10, 12
	elemSize, branchChild                  = 16, 8
	branchFlag                             = 1
)

// TestInspectDamagedPageTree: a store whose page tree refers to itself, or is
// not a tree of whole pages, is not verified and is read no further. bbolt
// follows such a tree for ever, or until the stack is full, which nothing in
// the process can stop: hence the child process.
func TestInspectDamagedPageTree(t *testing.T) {
	if !journaltest.InChild(t, 2*time.Minute) {
		return
	}
	dir := pagedStore(t, 5000, 200)
	path := filepath.Join(dir, journal.StoreFile)
	healthy, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var size, top, a, leafOfA uint64
	db, err := bolt.Open(path, 0o600, &bolt.Options{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	size = uint64(db.Info().PageSize) // #nosec G115 -- positive
	if err := db.View(func(tx *bolt.Tx) error {
		top = uint64(tx.Cursor().Bucket().Root())
		a = uint64(tx.Bucket([]byte("a")).Root())
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	page := func(b []byte, id uint64) []byte { return b[id*size : (id+1)*size] }
	if ne.Uint16(page(healthy, a)[pgFlags:]) != branchFlag {
		t.Fatal("bucket a has no branch page")
	}
	leafOfA = ne.Uint64(page(healthy, a)[pgHeader+branchChild:])
	// branchTo makes page id a branch page with one child.
	branchTo := func(b []byte, id, child uint64) {
		p := page(b, id)
		clear(p[pgFlags:])
		ne.PutUint16(p[pgFlags:], branchFlag)
		ne.PutUint16(p[pgCount:], 1)
		ne.PutUint32(p[pgHeader:], elemSize)
		ne.PutUint64(p[pgHeader+branchChild:], child)
	}
	for name, damage := range map[string]func(b []byte){
		"a branch that refers to itself":            func(b []byte) { ne.PutUint64(page(b, a)[pgHeader+branchChild:], a) },
		"a later element that refers to the branch": func(b []byte) { ne.PutUint64(page(b, a)[pgHeader+3*elemSize+branchChild:], a) },
		"a child that refers to its ancestor":       func(b []byte) { branchTo(b, leafOfA, a) },
		"the root's page refers to itself":          func(b []byte) { branchTo(b, top, top) },
		"one leaf twice":                            func(b []byte) { ne.PutUint64(page(b, a)[pgHeader+elemSize+branchChild:], leafOfA) },
		"a child beyond the file":                   func(b []byte) { ne.PutUint64(page(b, a)[pgHeader+branchChild:], 1<<40) },
		"a meta page as a child":                    func(b []byte) { ne.PutUint64(page(b, a)[pgHeader+branchChild:], 1) },
		"another page's id":                         func(b []byte) { ne.PutUint64(page(b, leafOfA), a) },
		"no page type":                              func(b []byte) { ne.PutUint16(page(b, leafOfA)[pgFlags:], 0) },
		"two page types":                            func(b []byte) { ne.PutUint16(page(b, leafOfA)[pgFlags:], 3) },
		"an empty branch":                           func(b []byte) { ne.PutUint16(page(b, a)[pgCount:], 0) },
		"more elements than fit":                    func(b []byte) { ne.PutUint16(page(b, leafOfA)[pgCount:], 0xffff) },
		"overflow beyond the file":                  func(b []byte) { ne.PutUint32(page(b, leafOfA)[pgOverflow:], 1<<31) },
		"overflow into other pages":                 func(b []byte) { ne.PutUint32(page(b, leafOfA)[pgOverflow:], uint32(len(healthy)/int(size))/2) },
		"an element beyond its page":                func(b []byte) { ne.PutUint32(page(b, leafOfA)[pgHeader+8:], 1<<30) },
		"an element inside the header":              func(b []byte) { ne.PutUint32(page(b, leafOfA)[pgHeader+4:], 0) },
		"keys out of order": func(b []byte) {
			p := page(b, leafOfA)
			k0 := pgHeader + ne.Uint32(p[pgHeader+4:])
			p[k0] = 'z'
		},
	} {
		t.Run(name, func(t *testing.T) {
			b := append([]byte(nil), healthy...)
			damage(b)
			if err := os.WriteFile(path, b, 0o600); err != nil {
				t.Fatal(err)
			}
			st, n := inspect(t, dir)
			if st.Verified || st.StoreRead || n != 0 || !errors.Is(st.StoreErr, journal.ErrPages) {
				t.Errorf("%+v, %d records read; want a refusal by the page check", st, n)
			}
			if !st.MarkerRead {
				t.Error("the marker beside the store was not read")
			}
			if _, err := journal.Inspect(nil, dir, nil); err != nil {
				t.Error(err)
			}
		})
	}
}

// TestInspectRandomDamage: whatever happened to the store file, the offline
// look ends, and calls a store verified only with every record there. The
// damage of one file adds to that of the last few.
func TestInspectRandomDamage(t *testing.T) {
	if !journaltest.InChild(t, 4*time.Minute) {
		return
	}
	const records = 3000
	dir := pagedStore(t, records, 200)
	path := filepath.Join(dir, journal.StoreFile)
	healthy, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	refused := 0
	for seed := range int64(5) {
		rng := rand.New(rand.NewSource(seed)) // #nosec G404 -- a seeded test
		b := healthy
		for i := range 300 {
			if i%4 == 0 {
				b = healthy
			}
			if b = journaltest.DamageFile(rng, b, os.Getpagesize()); len(b) < 4*os.Getpagesize() {
				b = healthy
			}
			if err := os.WriteFile(path, b, 0o600); err != nil {
				t.Fatal(err)
			}
			st, n := inspect(t, dir)
			if st.Verified && n != records {
				t.Fatalf("seed %d, file %d: verified with %d of %d records", seed, i, n, records)
			}
			if errors.Is(st.StoreErr, journal.ErrPages) {
				refused++
			}
		}
	}
	t.Logf("the page check refused %d of 1500 files", refused)
	if refused < 300 {
		t.Error("too few files reached the page check")
	}
}

// craftMeta sets the page high-water mark of both meta pages of a store file,
// with the checksum bbolt wants.
func craftMeta(b []byte, page int, pages uint64) {
	const highWater, checksum = 40, 56 // in the meta, behind the page's header
	for i := range 2 {
		m := b[i*page+pgHeader:]
		binary.NativeEndian.PutUint64(m[highWater:], pages)
		h := fnv.New64a()
		_, _ = h.Write(m[:checksum])
		binary.NativeEndian.PutUint64(m[checksum:], h.Sum64())
	}
}

// TestInspectCraftedSize: a meta page that is valid but claims more pages than
// the file has, or so many that the size overflows, is refused before
// anything is allocated for them.
func TestInspectCraftedSize(t *testing.T) {
	if !journaltest.InChild(t, time.Minute) {
		return
	}
	dir := pagedStore(t, 100, 20)
	path := filepath.Join(dir, journal.StoreFile)
	healthy, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	page := os.Getpagesize()
	for name, pages := range map[string]uint64{
		"negative":          1<<63/uint64(page) + 1,     // #nosec G115 -- positive
		"below 0 by a page": (1<<63/uint64(page))*2 - 1, // #nosec G115 -- positive
		"beyond the file":   1 << 40,
		"none":              0,
	} {
		b := append([]byte(nil), healthy...)
		craftMeta(b, page, pages)
		if err := os.WriteFile(path, b, 0o600); err != nil {
			t.Fatal(err)
		}
		if st, _ := inspect(t, dir); !errors.Is(st.StoreErr, journal.ErrPages) {
			t.Errorf("%s: %v, want a refusal by the page check", name, st.StoreErr)
		}
	}
}
