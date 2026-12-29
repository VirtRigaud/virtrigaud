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
	"math"
	"syscall"
	"time"

	bolt "go.etcd.io/bbolt"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
)

// ErrPages reports a store file whose pages are not the trees of whole pages
// bbolt writes: nothing may be read through bbolt from the damaged ones.
var ErrPages = errors.New("the store file's pages are damaged")

// The layout of a bbolt file, as far as checkPages needs it: file format 2 of
// go.etcd.io/bbolt v1.5.0 (internal/common: page.go, bucket.go), which bbolt
// itself checks when it opens the file. Numbers are in the byte order of the
// machine.
//
//	page     id u64, flags u16, count u16, overflow u32, then count elements
//	branch   element: pos u32, ksize u32, child page u64
//	leaf     element: flags u32, pos u32, ksize u32, vsize u32
//	freelist elements: page ids u64; with count 0xffff the first is the count
//	meta     (pages 0 and 1; the one of transaction n is page n modulo 2)
//	         free list page u64 at 32, transaction u64 at 48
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
	pageMeta       = 0x04
	pageFreelist   = 0x10
	metaFreelist   = 32 // in the meta, behind the page's header
	metaTxid       = 48
	noFreelist     = math.MaxUint64
	rootOwner      = 1 // in pageCheck.owner
	freelistOwner  = math.MaxUint32
	// maxPageDepth bounds the levels of one tree. bbolt's trees of this store
	// have a handful.
	maxPageDepth = 64
)

// ErrUnreadable reports that a file of the store could not be read: the disk,
// not the store, is at fault. It says nothing about what is in the file.
var ErrUnreadable = errors.New("a file of the store cannot be read from the disk")

// ErrStoreAccess reports that the store file could not be opened, read or
// mapped for a reason that is neither the store's nor the disk's: its owner or
// mode, or a limit of this process or of the host. It says nothing about what is
// in the file.
var ErrStoreAccess = errors.New("the store file cannot be opened")

// systemError tells an error of the operating system on the store file at
// path, which says nothing about the content, from one of bbolt about the
// content (invalid, another version, a wrong checksum, too small a file): it
// returns ErrUnreadable or ErrStoreAccess with err, or nil for the latter.
func systemError(path string, err error) error {
	var no syscall.Errno
	switch {
	case !errors.As(err, &no) || no == syscall.EISDIR:
		return nil
	case diskError(err):
		return fmt.Errorf("%w: %w", ErrUnreadable, err)
	case no == syscall.EACCES || no == syscall.EPERM:
		return fmt.Errorf("%w: %w; check the owner and the mode of %s: it must belong to the agent's user, with mode 0600", ErrStoreAccess, err, path)
	}
	return fmt.Errorf("%w: %w; check the limits of the agent's unit and the free memory of the host", ErrStoreAccess, err)
}

// A read that fails is tried again: an error that goes away says nothing.
const (
	pageReadTries = 3
	pageReadPause = 50 * time.Millisecond
)

// StoreFileReader is implemented by an Options.FS that reads the store file's
// pages itself: the check of the pages, before the store is opened, reads them
// through the reader it returns for r, the store file. Tests use it for a disk
// that fails.
type StoreFileReader interface {
	StoreFileReader(r io.ReaderAt) io.ReaderAt
}

// pageReader is the reader of the pages of the store file r.
func pageReader(fsys FS, r io.ReaderAt) io.ReaderAt {
	if o, ok := fsys.(StoreFileReader); ok {
		r = o.StoreFileReader(r)
	}
	return retryReader{r}
}

// retryReader tries a read that fails again, a few times.
type retryReader struct{ r io.ReaderAt }

// ReadAt implements io.ReaderAt.
func (r retryReader) ReadAt(p []byte, off int64) (n int, err error) {
	for try := 1; ; try++ {
		n, err = r.r.ReadAt(p, off)
		if err == nil || errors.Is(err, io.EOF) || errors.Is(err, syscall.EISDIR) || try == pageReadTries {
			return n, err
		}
		time.Sleep(pageReadPause)
	}
}

// diskError reports whether err, of opening or reading a file, is the disk's:
// not a file that is missing, is not one, or may not be opened, and not a limit
// of this process or the host.
func diskError(err error) bool {
	var no syscall.Errno
	if !errors.As(err, &no) {
		return false
	}
	switch no {
	case syscall.ENOENT, syscall.ENOTDIR, syscall.EISDIR, syscall.ELOOP, syscall.EACCES, syscall.EPERM,
		syscall.EMFILE, syscall.ENFILE, syscall.ENOMEM, syscall.EINTR, syscall.EINVAL,
		syscall.EAGAIN, syscall.ENOLCK, syscall.ENODEV, syscall.ENOSYS, syscall.EOPNOTSUPP, syscall.EOVERFLOW,
		syscall.EROFS, syscall.ETXTBSY, syscall.ENOSPC, syscall.EDQUOT, syscall.EFBIG, syscall.ENAMETOOLONG:
		return false
	}
	return true
}

// bucketPages says what may be read of a bucket through bbolt.
type bucketPages uint8

const (
	// pagesWhole: its pages are a tree of whole pages, none of them freed: every
	// cursor ends, and finds each key that is in the tree. Whether a record is
	// missing from it, only the live-state digest tells.
	pagesWhole bucketPages = iota
	// pagesHoled: as whole, but for pages that bbolt itself refuses to read
	// (another page's id, or no page type): a cursor ends or panics there. A
	// record that is found is a record; one that is not may be on a missing
	// page.
	pagesHoled
	// pagesUnsafe: anything else. A cursor may never end.
	pagesUnsafe
)

// bucketTree is a bucket of the store file and what the walk found.
type bucketTree struct {
	name   string
	root   uint64 // 0: inline
	inline []byte // its page, when inline
	pages  bucketPages
	err    error // the first damage
}

// pageCheck walks the pages of a store file that a cursor could reach, tree by
// tree. It reads them from r, the store file, and not through bbolt: bbolt
// trusts the page references of a file. A damaged branch page that refers to
// itself or to a page above it makes a cursor descend for ever and use up the
// memory, or the stack, and no context or recover ends that.
//
// It accepts only trees in which every page is reached once, lies within the
// file, says its own id and is a branch or a leaf page, every element and key
// lies within its page, and the keys are in order. The work and the memory are
// bounded by the file's size.
type pageCheck struct {
	r        io.ReaderAt
	pageSize uint64
	pages    uint64 // the page ids in use are below it
	// owner is the tree that reached each page: 0 none, 1 the root's, then
	// buckets[owner-2]'s.
	owner   []uint32
	tree    uint32 // the tree being walked
	reached int
	// bufs holds one page for each level, so that a parent's keys stay valid
	// while its children are read.
	bufs    [][]byte
	buckets []bucketTree
	holes   error // the first page of the tree being walked that bbolt refuses
}

// errHole marks a page that bbolt itself refuses to read.
type errHole struct{ error }

// newPageCheck starts the check of the store file r of fileSize bytes, open in
// tx, with the tree of the root bucket: it fills buckets. An error wraps
// ErrPages (the root is damaged: nothing can be read) or ErrUnreadable.
func newPageCheck(r io.ReaderAt, fileSize int64, tx *bolt.Tx) (*pageCheck, error) {
	size := tx.DB().Info().PageSize
	// The size comes from a meta page: one with a valid checksum can still
	// claim any number of pages, and the product may overflow.
	if size < pageHeaderSize+pageElemSize || tx.Size() < 0 || tx.Size() > fileSize {
		return nil, fmt.Errorf("%w: %d bytes of %d-byte pages in a file of %d bytes", ErrPages, tx.Size(), size, fileSize)
	}
	c := &pageCheck{r: r, pageSize: uint64(size), tree: rootOwner}
	c.pages = uint64(tx.Size()) / c.pageSize // #nosec G115 -- between 0 and the file's size
	c.owner = make([]uint32, c.pages)
	err := c.walk(uint64(tx.Cursor().Bucket().Root()), 0, nil, nil)
	if err == nil {
		err = c.holes
	}
	if err != nil {
		return nil, pageError(err)
	}
	return c, nil
}

// pageError wraps the error of a walk in ErrPages, unless the disk failed.
func pageError(err error) error {
	if errors.Is(err, ErrUnreadable) {
		return err
	}
	return fmt.Errorf("%w: %w", ErrPages, err)
}

// bucket walks the pages of buckets[i], once, and records what it found. Only a
// disk that cannot be read is an error.
func (c *pageCheck) bucket(i int) error {
	b := &c.buckets[i]
	c.tree, c.holes = uint32(i)+2, nil // #nosec G115 -- fewer buckets than pages times 65536
	var err error
	if b.root == 0 {
		if len(b.inline) < pageHeaderSize || binary.NativeEndian.Uint16(b.inline[8:]) != pageLeaf {
			err = errors.New("its inline page is not a leaf page")
		} else {
			err = c.leaf(b.inline, 0, nil, nil)
		}
	} else {
		err = c.walk(b.root, 0, nil, nil)
	}
	switch {
	case errors.Is(err, ErrUnreadable):
		return err
	case err != nil:
		b.damaged(pagesUnsafe, err)
	case c.holes != nil:
		b.damaged(pagesHoled, c.holes)
	}
	return nil
}

// damaged records damage of a bucket; the worst, and its first error, stay.
func (b *bucketTree) damaged(p bucketPages, err error) {
	if p > b.pages {
		b.pages = p
	}
	if b.err == nil {
		b.err = fmt.Errorf("bucket %q: %w", b.name, err)
	}
}

// checkPages walks the root bucket and every bucket in it and fails unless all
// are whole. The free list is not looked at: a read-only bbolt handle does not
// load it. It returns the number of pages reached.
func checkPages(r io.ReaderAt, fileSize int64, tx *bolt.Tx) (int, error) {
	c, err := newPageCheck(r, fileSize, tx)
	if err != nil {
		return 0, err
	}
	for i := range c.buckets {
		if err := c.bucket(i); err != nil {
			return c.reached, err
		}
	}
	for _, b := range c.buckets {
		if b.err != nil {
			return c.reached, pageError(b.err)
		}
	}
	return c.reached, nil
}

// read reads page id, whose first pages pages are in the file, into the buffer
// of level.
func (c *pageCheck) read(id, pages uint64, level int) ([]byte, error) {
	for len(c.bufs) <= level {
		c.bufs = append(c.bufs, make([]byte, c.pageSize))
	}
	size := pages * c.pageSize
	if uint64(cap(c.bufs[level])) < size {
		c.bufs[level] = make([]byte, size)
	}
	b := c.bufs[level][:size]
	_, err := c.r.ReadAt(b, int64(id*c.pageSize)) // #nosec G115 -- within the file
	switch {
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return nil, fmt.Errorf("page %d is cut off", id)
	case err != nil:
		return nil, fmt.Errorf("%w: page %d: %w", ErrUnreadable, id, err)
	}
	return b, nil
}

// load reads the page id with its overflow pages into the buffer of level and
// claims them for the tree being walked.
func (c *pageCheck) load(id uint64, level int) ([]byte, error) {
	if id < firstTreePage || id >= c.pages {
		return nil, fmt.Errorf("page %d is out of range", id)
	}
	b, err := c.read(id, 1, level)
	if err != nil {
		return nil, err
	}
	over := uint64(binary.NativeEndian.Uint32(b[12:]))
	flags := binary.NativeEndian.Uint16(b[8:])
	switch {
	case binary.NativeEndian.Uint64(b) != id:
		return nil, errHole{fmt.Errorf("page %d says it is another page", id)}
	case flags != pageBranch && flags != pageLeaf && flags != pageMeta && flags != pageFreelist:
		return nil, errHole{fmt.Errorf("page %d has the type %#x", id, flags)}
	case over >= c.pages-id:
		return nil, fmt.Errorf("page %d goes beyond the file", id)
	}
	for i := id; i <= id+over; i++ {
		if by := c.owner[i]; by != 0 {
			err := fmt.Errorf("page %d is reached twice", i)
			// Which of the two trees is wrong cannot be told.
			if by >= 2 {
				c.buckets[by-2].damaged(pagesUnsafe, err)
			}
			return nil, err
		}
		c.owner[i] = c.tree
		c.reached++
	}
	if over > 0 {
		return c.read(id, over+1, level)
	}
	return b, nil
}

// walk checks the tree below page id, at depth in its tree: its keys are at or
// above lo and below hi (nil: no bound). A page that bbolt refuses is noted in
// holes and passed over.
func (c *pageCheck) walk(id uint64, depth int, lo, hi []byte) error {
	if depth >= maxPageDepth {
		return fmt.Errorf("page %d is more than %d levels deep", id, maxPageDepth)
	}
	p, err := c.load(id, depth)
	if hole := (errHole{}); errors.As(err, &hole) {
		if c.holes == nil {
			c.holes = hole.error
		}
		return nil
	}
	if err != nil {
		return err
	}
	switch flags := binary.NativeEndian.Uint16(p[8:]); flags {
	case pageLeaf:
		return c.leaf(p, id, lo, hi)
	case pageBranch:
	default:
		return fmt.Errorf("page %d has the type %#x", id, flags)
	}
	count := int(binary.NativeEndian.Uint16(p[10:]))
	if count == 0 {
		return fmt.Errorf("branch page %d is empty", id)
	}
	e, err := element(p, id, 0, count, 0)
	if err != nil {
		return err
	}
	var prev []byte
	for i := range count {
		if err := inOrder(id, i, prev, e.key, lo, hi); err != nil {
			return err
		}
		next, below := pageElem{}, hi
		if i+1 < count {
			if next, err = element(p, id, i+1, count, 0); err != nil {
				return err
			}
			below = next.key
		}
		if err := c.walk(e.child, depth+1, e.key, below); err != nil {
			return err
		}
		prev, e = e.key, next
	}
	return nil
}

// leaf checks the leaf page p. In the root bucket's tree it collects the
// buckets; a bucket inside another one is only passed over: this store writes
// none, a cursor of its bucket does not enter it, and the scan at open reports
// it.
func (c *pageCheck) leaf(p []byte, id uint64, lo, hi []byte) error {
	count := int(binary.NativeEndian.Uint16(p[10:]))
	var prev []byte
	for i := range count {
		e, err := element(p, id, i, count, 4)
		if err != nil {
			return err
		}
		if err := inOrder(id, i, prev, e.key, lo, hi); err != nil {
			return err
		}
		prev = e.key
		if e.flags != 0 && e.flags != elemBucket {
			return fmt.Errorf("page %d, element %d has the flags %#x", id, i, e.flags)
		}
		if c.tree != rootOwner || e.flags != elemBucket {
			continue
		}
		if len(e.value) < bucketHeader || binary.NativeEndian.Uint64(e.value) == 0 && len(e.value) < bucketHeader+pageHeaderSize {
			return fmt.Errorf("page %d, element %d is too short for a bucket", id, i)
		}
		b := bucketTree{name: string(e.key), root: binary.NativeEndian.Uint64(e.value)}
		if b.root == 0 {
			b.inline = bytes.Clone(e.value[bucketHeader:])
		}
		c.buckets = append(c.buckets, b)
	}
	return nil
}

// freelist checks the free list that a writable bbolt handle on the state of tx
// would load, once every bucket was walked: a damaged count makes bbolt
// allocate without limit, which no recover ends. The meta page names its page;
// bbolt keeps that from its API.
//
// The free list also says which trees are current. bbolt never frees a page
// that is in use, so a tree with a page on the list is a whole tree of an
// earlier state, or one of the two is damaged: its bucket is marked unsafe,
// for it would answer "absent" for every record since. When the page is the
// root's, and when the list is not whole itself and so proves nothing of any
// tree, freelist returns an error: nothing of the store may be read then. Such
// an error wraps ErrPages, or ErrUnreadable for a disk that cannot be read.
func (c *pageCheck) freelist(tx *bolt.Tx) error {
	txid := uint64(tx.ID()) // #nosec G115 -- as bbolt counts
	m, err := c.read(txid%2, 1, 0)
	if err != nil {
		return pageError(err)
	}
	m = m[pageHeaderSize:]
	if len(m) < metaTxid+8 || binary.NativeEndian.Uint64(m[metaTxid:]) != txid {
		return fmt.Errorf("%w: the meta page of transaction %d is not where it belongs", ErrPages, txid)
	}
	id := binary.NativeEndian.Uint64(m[metaFreelist:])
	if id == noFreelist {
		return fmt.Errorf("%w: the store has no free list, which this agent always writes", ErrPages)
	}
	c.tree = freelistOwner
	p, err := c.load(id, 0)
	if err != nil {
		return pageError(fmt.Errorf("the free list: %w", err))
	}
	bad := func(what string) error { return fmt.Errorf("%w: the free list on page %d %s", ErrPages, id, what) }
	if binary.NativeEndian.Uint16(p[8:]) != pageFreelist {
		return bad("is another kind of page")
	}
	p, count := p[pageHeaderSize:], uint64(binary.NativeEndian.Uint16(p[10:]))
	if count == 0xffff { // the count is the first entry
		if len(p) < 8 {
			return bad("has no count")
		}
		p, count = p[8:], binary.NativeEndian.Uint64(p)
	}
	if count > uint64(len(p)/8) { // #nosec G115 -- positive
		return bad("has no room for its entries")
	}
	last, root := uint64(firstTreePage-1), uint64(0)
	for ; count > 0; p, count = p[8:], count-1 {
		free := binary.NativeEndian.Uint64(p)
		if free <= last || free >= c.pages {
			return bad(fmt.Sprintf("names page %d, which is out of order", free))
		}
		last = free
		switch by := c.owner[free]; {
		case by == 0 || guard.Off(guard.StaleTreesFound):
		case by == freelistOwner:
			return bad("names its own page")
		case by == rootOwner:
			root = free
		default:
			c.buckets[by-2].damaged(pagesUnsafe, fmt.Errorf("page %d is not in use: the tree is an older one", free))
		}
	}
	if root != 0 {
		return fmt.Errorf("%w: page %d of the root is not in use: the tree is an older one", ErrPages, root)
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
