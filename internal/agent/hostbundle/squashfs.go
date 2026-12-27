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

package hostbundle

import (
	"bytes"
	"compress/zlib"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"path"
	"time"
)

// ErrImage means the file is not a squashfs image of the kind hack/host-sysext.sh writes.
var ErrImage = errors.New("a malformed system extension image")

// The squashfs 4.0 format, as far as the image uses it: gzip compression, one
// data block size, no fragments, no duplicate or sparse detection, no extended
// attributes and no export table. The reader refuses everything else.
const (
	squashMagic       = "hsqs"
	squashSuperSize   = 96
	squashBlockSize   = 128 << 10
	squashGzip        = 1
	squashFlags       = 0x0210 // no fragments, no extended attributes
	squashPadding     = 4 << 10
	squashMetaSize    = 8 << 10
	squashMetaRaw     = 1 << 15 // in a metadata block's header: stored uncompressed
	squashDataRaw     = 1 << 24 // in a data block's size: stored uncompressed
	squashNone        = 1<<64 - 1
	squashNoFragment  = 1<<32 - 1
	squashDirBase     = 3 // what a directory's size counts beyond its listing
	squashMaxInodes   = 512
	squashMaxIDs      = 16
	squashMaxListing  = 64 << 10
	squashDirInode    = 1
	squashFileInode   = 2
	squashSymlink     = 3
	squashBlockDevice = 4
	squashCharDevice  = 5
	squashFIFO        = 6
	squashSocket      = 7
)

// squashTypes name the inode types an image never has.
var squashTypes = map[uint16]string{squashSymlink: "a symbolic link", squashBlockDevice: "a block device",
	squashCharDevice: "a character device", squashFIFO: "a FIFO", squashSocket: "a socket"}

// squashReader reads an untrusted image held in memory. Every inode is read
// once, and no table or file is unpacked beyond its bound.
type squashReader struct {
	img        []byte
	inodes     uint64
	dirs       uint64
	mtime      uint32
	ids        []uint32
	seen       map[uint64]bool
	blocks     map[uint64]metaBlock
	items      []item
	unpacked   int
	inodeCount uint32
}

// metaBlock is one unpacked metadata block and the offset of the next.
type metaBlock struct {
	data []byte
	next uint64
}

func badImage(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrImage, fmt.Sprintf(format, args...))
}

// isImage reports whether data is a squashfs image rather than a tarball.
func isImage(data []byte) bool { return bytes.HasPrefix(data, []byte(squashMagic)) }

// readImage reads the image and refuses, by its inode alone, any entry that is
// not a plain file or directory with a safe name owned by root, and any name
// or inode that occurs twice. The root directory is checked and is not an
// item.
func readImage(img []byte) ([]item, error) {
	if len(img) < squashSuperSize || !isImage(img) {
		return nil, badImage("no squashfs superblock")
	}
	le := binary.LittleEndian
	u16 := func(off int) uint16 { return le.Uint16(img[off:]) }
	u64 := func(off int) uint64 { return le.Uint64(img[off:]) }
	r := &squashReader{img: img, inodeCount: le.Uint32(img[4:]), mtime: le.Uint32(img[8:]), inodes: u64(64), dirs: u64(72),
		seen: map[uint64]bool{}, blocks: map[uint64]metaBlock{}}
	switch {
	case u16(28) != 4 || u16(30) != 0:
		return nil, badImage("format version %d.%d, not 4.0", u16(28), u16(30))
	case u16(20) != squashGzip:
		return nil, badImage("compression %d is not gzip", u16(20))
	case le.Uint32(img[12:]) != squashBlockSize || u16(22) != 17:
		return nil, badImage("block size %d, not %d", le.Uint32(img[12:]), squashBlockSize)
	case u64(56) != squashNone:
		return nil, badImage("it has extended attributes")
	case le.Uint32(img[16:]) != 0 || u16(24) != squashFlags || u64(88) != squashNone:
		return nil, badImage("it has options (flags %#04x) the packer does not use", u16(24))
	case u16(26) == 0 || u16(26) > squashMaxIDs:
		return nil, badImage("%d owner ids", u16(26))
	}
	used := u64(40)
	if used < squashSuperSize || !within(0, used, len(img)) || uint64(len(img)) != (used+squashPadding-1)/squashPadding*squashPadding ||
		len(bytes.Trim(img[used:], "\x00")) != 0 {
		return nil, badImage("%d bytes used of %d: it is truncated or has trailing data", used, len(img))
	}
	if err := r.readIDs(u64(48), int(u16(26))); err != nil {
		return nil, err
	}
	if err := r.inode("", u64(32), true); err != nil {
		return nil, err
	}
	if uint64(r.inodeCount) != uint64(len(r.seen)) {
		return nil, badImage("%d inodes, %d of them in a directory", r.inodeCount, len(r.seen))
	}
	return r.items, nil
}

// inflate unpacks a zlib stream of at most limit bytes that ends with data.
func inflate(data []byte, limit int) ([]byte, error) {
	in := bytes.NewReader(data)
	zr, err := zlib.NewReader(in)
	if err != nil {
		return nil, badImage("a compressed block: %v", err)
	}
	out, err := io.ReadAll(io.LimitReader(zr, int64(limit)+1))
	switch {
	case err != nil:
		return nil, badImage("a compressed block: %v", err)
	case len(out) > limit:
		return nil, badImage("a block of more than %d bytes", limit)
	case in.Len() != 0:
		return nil, badImage("%d bytes after a compressed block", in.Len())
	}
	return out, nil
}

// meta reads n bytes at offset off of the metadata block at the absolute
// position pos, and on into the blocks after it.
func (r *squashReader) meta(pos uint64, off, n int) ([]byte, error) {
	var out []byte
	for {
		b, ok := r.blocks[pos]
		if !ok {
			if !within(pos, 2, len(r.img)) {
				return nil, badImage("a table outside the image")
			}
			h := binary.LittleEndian.Uint16(r.img[pos:])
			size := uint64(h &^ squashMetaRaw)
			if size == 0 || size > squashMetaSize || !within(pos+2, size, len(r.img)) {
				return nil, badImage("a table block of %d bytes", size)
			}
			b = metaBlock{data: r.img[pos+2 : pos+2+size], next: pos + 2 + size}
			if h&squashMetaRaw == 0 {
				var err error
				if b.data, err = inflate(b.data, squashMetaSize); err != nil {
					return nil, err
				}
			}
			r.blocks[pos] = b
		}
		if off >= len(b.data) {
			return nil, badImage("an offset outside its table block")
		}
		part := b.data[off:min(len(b.data), off+n-len(out))]
		if out = append(out, part...); len(out) == n {
			return out, nil
		}
		// Only a full block continues in the next one.
		if len(b.data) != squashMetaSize {
			return nil, badImage("a table ends early")
		}
		pos, off = b.next, 0
	}
}

// readIDs reads the table of owner ids.
func (r *squashReader) readIDs(start uint64, n int) error {
	if !within(start, 8, len(r.img)) {
		return badImage("the owner table is outside the image")
	}
	b, err := r.meta(binary.LittleEndian.Uint64(r.img[start:]), 0, 4*n)
	if err != nil {
		return err
	}
	for ; len(b) > 0; b = b[4:] {
		r.ids = append(r.ids, binary.LittleEndian.Uint32(b))
	}
	return nil
}

// at is the position and offset a reference into the table at start means.
func at(start, ref uint64) (uint64, int, error) {
	pos := start + ref>>16
	if pos < start || ref&0xffff >= squashMetaSize {
		return 0, 0, badImage("a reference outside its table")
	}
	return pos, int(ref & 0xffff), nil // #nosec G115 -- below squashMetaSize
}

// inode reads the inode ref refers to, called name, and everything below it.
// dir says what the directory that lists it says it is.
func (r *squashReader) inode(name string, ref uint64, dir bool) error {
	if r.seen[ref] {
		return fmt.Errorf("%w: %s is a hard link", ErrEntry, name)
	}
	if len(r.seen) == squashMaxInodes {
		return badImage("more than %d inodes", squashMaxInodes)
	}
	r.seen[ref] = true
	pos, off, err := at(r.inodes, ref)
	if err != nil {
		return err
	}
	// Both kinds have 32 bytes before a file's block sizes.
	b, err := r.meta(pos, off, 32)
	if err != nil {
		return err
	}
	le := binary.LittleEndian
	typ, mode := le.Uint16(b), le.Uint16(b[2:])
	if typ != squashDirInode && typ != squashFileInode {
		if what := squashTypes[typ]; what != "" {
			return fmt.Errorf("%w: %s is %s", ErrEntry, name, what)
		}
		return fmt.Errorf("%w: %s has inode type %d (extended attributes, links or holes)", ErrEntry, name, typ)
	}
	if dir != (typ == squashDirInode) {
		return badImage("%s has two types", name)
	}
	uid, gid := int(le.Uint16(b[4:])), int(le.Uint16(b[6:]))
	if uid >= len(r.ids) || gid >= len(r.ids) {
		return badImage("%s has an unknown owner", name)
	}
	switch {
	case mode&0o6000 != 0:
		return fmt.Errorf("%w: %s is setuid or setgid (mode %04o)", ErrEntry, name, mode)
	case r.ids[uid] != 0 || r.ids[gid] != 0:
		return fmt.Errorf("%w: %s is owned by %d:%d, not 0:0", ErrEntry, name, r.ids[uid], r.ids[gid])
	case le.Uint32(b[8:]) != r.mtime:
		return fmt.Errorf("%w: %s has another modification time than the image", ErrEntry, name)
	case name == "" && mode != uint16(modeDir):
		return fmt.Errorf("%w: the root directory has mode %04o", ErrEntry, mode)
	}
	it := item{path: name, dir: dir, mode: int64(mode), mtime: time.Unix(int64(r.mtime), 0)}
	if !dir {
		if it.data, err = r.file(name, pos, off, b); err != nil {
			return err
		}
	}
	if name != "" {
		r.items = append(r.items, it)
	}
	if dir {
		return r.dir(name, uint64(le.Uint32(b[16:]))<<16|uint64(le.Uint16(b[26:])), int(le.Uint16(b[24:])))
	}
	return nil
}

// file reads the content of the file whose inode b is at pos and off.
func (r *squashReader) file(name string, pos uint64, off int, b []byte) ([]byte, error) {
	le := binary.LittleEndian
	start, size := uint64(le.Uint32(b[16:])), int(le.Uint32(b[28:]))
	if le.Uint32(b[20:]) != squashNoFragment {
		return nil, badImage("%s has a fragment", name)
	}
	if size > maxProgramBytes || size > maxUnpackedBytes-r.unpacked {
		return nil, fmt.Errorf("%w: %s has %d bytes, more than %d (%d in all)", ErrEntry, name, size, maxProgramBytes, maxUnpackedBytes)
	}
	r.unpacked += size
	blocks := (size + squashBlockSize - 1) / squashBlockSize
	list, err := r.meta(pos, off, 32+4*blocks)
	if err != nil {
		return nil, err
	}
	data := make([]byte, 0, min(size, len(r.img)))
	for list = list[32:]; len(list) > 0; list = list[4:] {
		word := le.Uint32(list)
		n, want := uint64(word&^squashDataRaw), min(size-len(data), squashBlockSize)
		if n == 0 || n > squashBlockSize || !within(start, n, len(r.img)) {
			return nil, badImage("%s has a block of %d bytes at %d", name, n, start)
		}
		block := r.img[start : start+n]
		if word&squashDataRaw == 0 {
			if block, err = inflate(block, want); err != nil {
				return nil, fmt.Errorf("%s: %w", name, err)
			}
		}
		if len(block) != want {
			return nil, badImage("%s has a block of %d bytes, not %d", name, len(block), want)
		}
		data, start = append(data, block...), start+n
	}
	return data, nil
}

// dir reads the listing of the directory name and every entry in it.
func (r *squashReader) dir(name string, ref uint64, size int) error {
	if size == squashDirBase {
		return nil
	}
	if size < squashDirBase || size > squashMaxListing {
		return badImage("the directory %q has a listing of %d bytes", name, size)
	}
	pos, off, err := at(r.dirs, ref)
	if err != nil {
		return err
	}
	b, err := r.meta(pos, off, size-squashDirBase)
	if err != nil {
		return err
	}
	le := binary.LittleEndian
	last := ""
	for len(b) > 0 {
		if len(b) < 12 {
			return badImage("the directory %q has a short header", name)
		}
		count, block := le.Uint32(b), uint64(le.Uint32(b[4:]))
		b = b[12:]
		for i := uint32(0); i <= count; i++ {
			if len(b) < 8 || len(b) < 9+int(le.Uint16(b[6:])) {
				return badImage("the directory %q has a short entry", name)
			}
			inode, typ, n := block<<16|uint64(le.Uint16(b)), le.Uint16(b[4:]), 9+int(le.Uint16(b[6:]))
			base := string(b[8:n])
			b = b[n:]
			child := path.Join(name, base)
			if bytes.ContainsRune([]byte(base), '/') || base == "." || base == ".." {
				return fmt.Errorf("%w: an entry %q in the directory %q", ErrName, base, name)
			}
			if err := checkName(child); err != nil {
				return err
			}
			if base == last {
				return fmt.Errorf("%w: %s", ErrDuplicate, child)
			}
			if base < last {
				return badImage("the directory %q is not sorted", name)
			}
			last = base
			if err := r.inode(child, inode, typ == squashDirInode); err != nil {
				return err
			}
		}
	}
	return nil
}
