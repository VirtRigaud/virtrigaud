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

package journaltest

import (
	"encoding/binary"
	"math/rand"
	"os"
	"testing"

	bolt "go.etcd.io/bbolt"
)

// Layout of a bbolt page: a header of 16 bytes (flags at 8), then, on a branch
// page, elements of 16 bytes with the child's page at 8.
const (
	pageHeaderSize  = 16
	pageFlagsOffset = 8
	branchPageFlag  = 0x01
	branchElemChild = 8
)

// ZeroLeafPage overwrites the first leaf page of bucket, in the closed store
// file at path, with zeros. The file still opens, and bbolt panics when it reads
// the page. The bucket must be too large to be stored inline in its parent.
func ZeroLeafPage(t testing.TB, path, bucket string) {
	t.Helper()
	db, err := bolt.Open(path, 0o600, &bolt.Options{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	var root uint64
	size := uint64(db.Info().PageSize) // #nosec G115 -- a page size is positive
	err = db.View(func(tx *bolt.Tx) error {
		root = uint64(tx.Bucket([]byte(bucket)).Root())
		return nil
	})
	if cerr := db.Close(); err != nil || cerr != nil {
		t.Fatal(err, cerr)
	}
	if root == 0 {
		t.Fatalf("bucket %s has no page of its own: write more records", bucket)
	}
	raw, err := os.ReadFile(path) // #nosec G304 -- a test's own file
	if err != nil {
		t.Fatal(err)
	}
	page := root // the only page of a small bucket
	for binary.LittleEndian.Uint16(raw[page*size+pageFlagsOffset:])&branchPageFlag != 0 {
		page = binary.LittleEndian.Uint64(raw[page*size+pageHeaderSize+branchElemChild:])
	}
	clear(raw[page*size : (page+1)*size])
	if err := os.WriteFile(path, raw, 0o600); err != nil { // #nosec G703 -- a test's own file
		t.Fatal(err)
	}
}

// DamageFile makes one of the ways a store file gets damaged, at random: a page
// copied over another, flipped bytes, a damaged page header, a cut file. b is the
// file, page its page size; b itself is not changed.
func DamageFile(rng *rand.Rand, b []byte, page int) []byte {
	b = append([]byte(nil), b...)
	pages := len(b) / page
	switch rng.Intn(4) {
	case 0:
		from, to := rng.Intn(pages), rng.Intn(pages)
		copy(b[to*page:(to+1)*page], b[from*page:(from+1)*page])
	case 1:
		for range 1 + rng.Intn(20) {
			b[rng.Intn(len(b))] ^= byte(1 + rng.Intn(255)) // #nosec G115 -- below 256
		}
	case 2:
		at := rng.Intn(pages) * page
		for range 1 + rng.Intn(4) {
			b[at+rng.Intn(3*pageHeaderSize)] = byte(rng.Intn(8)) // #nosec G115 -- below 8
		}
	default:
		b = b[:rng.Intn(len(b))]
	}
	return b
}

// SelfReference makes the root page of bucket, or with "" the page that holds
// the store's buckets, a branch page whose only child is itself, in the closed
// store file at path. A cursor of bbolt descends such a tree until the memory
// or the stack is used up: read the file only in a child process (InChild).
func SelfReference(t testing.TB, path, bucket string) {
	t.Helper()
	db, err := bolt.Open(path, 0o600, &bolt.Options{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	var root uint64
	size := uint64(db.Info().PageSize) // #nosec G115 -- a page size is positive
	err = db.View(func(tx *bolt.Tx) error {
		if root = uint64(tx.Cursor().Bucket().Root()); bucket != "" {
			root = uint64(tx.Bucket([]byte(bucket)).Root())
		}
		return nil
	})
	if cerr := db.Close(); err != nil || cerr != nil {
		t.Fatal(err, cerr)
	}
	if root == 0 {
		t.Fatalf("bucket %s has no page of its own: write more records", bucket)
	}
	f, err := os.OpenFile(path, os.O_RDWR, 0) // #nosec G304 -- a test's own file
	if err != nil {
		t.Fatal(err)
	}
	page := make([]byte, size)
	binary.NativeEndian.PutUint64(page, root)
	binary.NativeEndian.PutUint16(page[pageFlagsOffset:], branchPageFlag)
	binary.NativeEndian.PutUint16(page[pageFlagsOffset+2:], 1)
	binary.NativeEndian.PutUint32(page[pageHeaderSize:], 16) // its empty key, behind the element
	binary.NativeEndian.PutUint64(page[pageHeaderSize+branchElemChild:], root)
	_, err = f.WriteAt(page, int64(root*size)) // #nosec G115 -- within the file
	if cerr := f.Close(); err != nil || cerr != nil {
		t.Fatal(err, cerr)
	}
}
