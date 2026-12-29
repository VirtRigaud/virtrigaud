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

package journal

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"

	bolt "go.etcd.io/bbolt"
)

// ErrPages reports a store file whose pages are not the trees of whole pages
// bbolt writes: nothing may be read from it through bbolt.
var ErrPages = errors.New("the store file's pages are damaged")

// The layout of a bbolt file, as far as checkPages needs it: file format 2 of
// go.etcd.io/bbolt v1.5.0 (internal/common: page.go, bucket.go), which bbolt
// itself checks when it opens the file. Numbers are in the byte order of the
// machine.
//
//	page     id u64, flags u16, count u16, overflow u32, then count elements
//	branch   element: pos u32, ksize u32, child page u64
//	leaf     element: flags u32, pos u32, ksize u32, vsize u32
//	bucket   (the value of a leaf element with flag 1) root page u64,
//	         sequence u64, then, when the root is 0, its one leaf page inline
//
// An element's pos counts from the element. TestInspectHealthyStore compares
// the pages checkPages reaches with bbolt's own count: a bbolt release with
// another layout fails it.
const (
	pageHeaderSize = 16
	pageElemSize   = 16
	pageBranch     = 0x01
	pageLeaf       = 0x02
	elemBucket     = 0x01
	bucketHeader   = 16
	firstTreePage  = 2 // after the two meta pages
	// maxPageDepth bounds the levels of one tree. bbolt's trees of this store
	// have a handful.
	maxPageDepth = 64
)

// pageCheck is the state of checkPages.
type pageCheck struct {
	r        io.ReaderAt
	pageSize uint64
	pages    uint64   // the page ids in use are below it
	seen     []uint64 // one bit for each page id
	reached  int
	// bufs holds one page for each level, so that a parent's keys stay valid
	// while its children are read.
	bufs [][]byte
}

// checkPages walks every page that a cursor of tx could reach, from the root
// bucket through its buckets, reading them from r, the store file, and not
// through bbolt: bbolt trusts the page references of a file. A damaged branch
// page that refers to itself or to a page above it makes a cursor descend for
// ever and use up the memory, or the stack, and no context or recover ends that.
//
// It accepts only trees in which every page is reached once, lies within the
// file, says its own id and is a branch or a leaf page, every element and key
// lies within its page, and the keys are in order: on such a file every cursor
// ends and finds each key that is there. The work and the memory are bounded by
// the file's size. The free list is not looked at: a read-only bbolt handle
// does not load it. It returns the number of pages reached; its errors wrap
// ErrPages.
func checkPages(r io.ReaderAt, fileSize int64, tx *bolt.Tx) (int, error) {
	size := tx.DB().Info().PageSize
	// The size comes from a meta page: one with a valid checksum can still
	// claim any number of pages, and the product may overflow.
	if size < pageHeaderSize+pageElemSize || tx.Size() < 0 || tx.Size() > fileSize {
		return 0, fmt.Errorf("%w: %d bytes of %d-byte pages in a file of %d bytes", ErrPages, tx.Size(), size, fileSize)
	}
	c := &pageCheck{r: r, pageSize: uint64(size)}
	c.pages = uint64(tx.Size()) / c.pageSize // #nosec G115 -- between 0 and the file's size
	c.seen = make([]uint64, c.pages/64+1)
	err := c.tree(uint64(tx.Cursor().Bucket().Root()), 0, 0, nil, nil, true)
	if err != nil {
		return c.reached, fmt.Errorf("%w: %w", ErrPages, err)
	}
	return c.reached, nil
}

// load claims the page id with its overflow pages and reads it into the
// buffer of level.
func (c *pageCheck) load(id uint64, level int) ([]byte, error) {
	if id < firstTreePage || id >= c.pages {
		return nil, fmt.Errorf("page %d is out of range", id)
	}
	for len(c.bufs) <= level {
		c.bufs = append(c.bufs, make([]byte, c.pageSize))
	}
	b := c.bufs[level][:c.pageSize]
	if _, err := c.r.ReadAt(b, int64(id*c.pageSize)); err != nil { // #nosec G115 -- within the file
		return nil, fmt.Errorf("read page %d: %w", id, err)
	}
	over := uint64(binary.NativeEndian.Uint32(b[12:]))
	switch {
	case binary.NativeEndian.Uint64(b) != id:
		return nil, fmt.Errorf("page %d says it is another page", id)
	case over >= c.pages-id:
		return nil, fmt.Errorf("page %d goes beyond the file", id)
	}
	for i := id; i <= id+over; i++ {
		if c.seen[i/64]&(1<<(i%64)) != 0 {
			return nil, fmt.Errorf("page %d is reached twice", i)
		}
		c.seen[i/64] |= 1 << (i % 64)
		c.reached++
	}
	if over > 0 {
		whole := (over + 1) * c.pageSize
		if uint64(cap(c.bufs[level])) < whole {
			c.bufs[level] = make([]byte, whole)
		}
		b = c.bufs[level][:whole]
		if _, err := c.r.ReadAt(b, int64(id*c.pageSize)); err != nil { // #nosec G115 -- within the file
			return nil, fmt.Errorf("read page %d: %w", id, err)
		}
	}
	return b, nil
}

// tree checks the tree below page id: its keys are at or above lo and below
// hi (nil: no bound). depth is its depth in its own tree and level that from
// the root bucket's, which numbers the buffers. Only the root bucket (top) may
// hold buckets.
func (c *pageCheck) tree(id uint64, depth, level int, lo, hi []byte, top bool) error {
	if depth >= maxPageDepth {
		return fmt.Errorf("page %d is more than %d levels deep", id, maxPageDepth)
	}
	p, err := c.load(id, level)
	if err != nil {
		return err
	}
	switch flags := binary.NativeEndian.Uint16(p[8:]); flags {
	case pageLeaf:
		return c.leaf(p, id, level, lo, hi, top)
	case pageBranch:
	default:
		return fmt.Errorf("page %d has the type %#x", id, flags)
	}
	count := int(binary.NativeEndian.Uint16(p[10:]))
	if count == 0 {
		return fmt.Errorf("branch page %d is empty", id)
	}
	var key []byte
	for i := range count {
		e, err := element(p, id, i, count, 0)
		if err != nil {
			return err
		}
		if err := inOrder(id, i, key, e.key, lo, hi); err != nil {
			return err
		}
		key = e.key
		next := hi
		if i+1 < count {
			n, err := element(p, id, i+1, count, 0)
			if err != nil {
				return err
			}
			next = n.key
		}
		if err := c.tree(e.child, depth+1, level+1, e.key, next, top); err != nil {
			return err
		}
	}
	return nil
}

// leaf checks the leaf page p and, in the root bucket (top), the buckets it
// holds.
func (c *pageCheck) leaf(p []byte, id uint64, level int, lo, hi []byte, top bool) error {
	count := int(binary.NativeEndian.Uint16(p[10:]))
	var key []byte
	for i := range count {
		e, err := element(p, id, i, count, 4)
		if err != nil {
			return err
		}
		if err := inOrder(id, i, key, e.key, lo, hi); err != nil {
			return err
		}
		key = e.key
		switch {
		case e.flags == 0:
			continue
		case e.flags != elemBucket || !top || len(e.value) < bucketHeader:
			return fmt.Errorf("page %d, element %d: not a record, nor a bucket of the root", id, i)
		}
		if root := binary.NativeEndian.Uint64(e.value); root != 0 {
			if err := c.tree(root, 0, level+1, nil, nil, false); err != nil {
				return err
			}
			continue
		}
		inline := e.value[bucketHeader:]
		if len(inline) < pageHeaderSize || binary.NativeEndian.Uint16(inline[8:]) != pageLeaf {
			return fmt.Errorf("page %d, element %d: the bucket's inline page is not a leaf page", id, i)
		}
		if err := c.leaf(inline, id, level, nil, nil, false); err != nil {
			return err
		}
	}
	return nil
}

// pageElem is one element of a page.
type pageElem struct {
	flags      uint32 // a leaf's
	child      uint64 // a branch's
	key, value []byte
}

// element decodes element i of the count elements of page p (named id in
// errors), with bounds: its key and value lie behind the elements and within
// the page. off is where pos stands in it: 0 on a branch page, 4 on a leaf.
func element(p []byte, id uint64, i, count, off int) (pageElem, error) {
	at := pageHeaderSize + i*pageElemSize
	end := pageHeaderSize + count*pageElemSize
	if end > len(p) {
		return pageElem{}, fmt.Errorf("page %d has no room for %d elements", id, count)
	}
	var e pageElem
	from := uint64(at) + uint64(binary.NativeEndian.Uint32(p[at+off:])) // #nosec G115 -- an offset in the page
	ksize := uint64(binary.NativeEndian.Uint32(p[at+off+4:]))
	var vsize uint64
	if off == 0 {
		e.child = binary.NativeEndian.Uint64(p[at+8:])
	} else {
		e.flags = binary.NativeEndian.Uint32(p[at:])
		vsize = uint64(binary.NativeEndian.Uint32(p[at+12:]))
	}
	if from < uint64(end) || from+ksize+vsize > uint64(len(p)) { // #nosec G115 -- an offset in the page
		return pageElem{}, fmt.Errorf("page %d, element %d lies outside its page", id, i)
	}
	e.key, e.value = p[from:from+ksize], p[from+ksize:from+ksize+vsize]
	return e, nil
}

// inOrder checks the key of element i against the one before it (prev) and
// the bounds of its page, as bbolt's own consistency check does.
func inOrder(id uint64, i int, prev, key, lo, hi []byte) error {
	switch {
	case i > 0 && bytes.Compare(key, prev) <= 0, lo != nil && bytes.Compare(key, lo) < 0, hi != nil && bytes.Compare(key, hi) >= 0:
		return fmt.Errorf("page %d, element %d is out of order", id, i)
	}
	return nil
}
