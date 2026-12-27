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

package hostbundletest

import (
	"bytes"
	"encoding/binary"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"testing"
)

// The types of a SquashEntry.
const (
	SquashDir     = 1
	SquashFile    = 2
	SquashSymlink = 3
)

// SquashEntry is one path of a test image. Unlike mksquashfs, SquashFS writes
// whatever an entry says.
type SquashEntry struct {
	// Path is the entry's path without a leading slash; "" is the root
	// directory.
	Path string
	// Name, when set, is the name the directory lists instead of the last
	// element of Path.
	Name string
	// Type is the inode type, and Listed, when set, another type for the
	// directory that lists it.
	Type, Listed uint16
	// Mode holds the permission, setuid, setgid and sticky bits.
	Mode uint16
	// UID, GID and MTime are those of the inode.
	UID, GID, MTime uint32
	// Data is a file's content, and Link another path whose inode the entry
	// names instead of one of its own.
	Data []byte
	Link string
}

// SquashFS writes the entries as a squashfs 4.0 image with the options of
// hack/host-sysext.sh, except that nothing is compressed. A directory lists
// its entries by name, equal names in the order given. edit, if not nil,
// changes the finished image.
func SquashFS(entries []SquashEntry, mtime uint32, edit func(img []byte)) []byte {
	const (
		block = 128 << 10
		meta  = 8 << 10
	)
	le := binary.LittleEndian
	img := make([]byte, 96)
	var inodes, dirs []byte
	ids := []uint32{0}
	id := func(v uint32) uint16 {
		for i, have := range ids {
			if have == v {
				return uint16(i) // #nosec G115 -- a few ids
			}
		}
		ids = append(ids, v)
		return uint16(len(ids) - 1) // #nosec G115 -- a few ids
	}
	// ref is the block and offset of a position in a table of stored blocks.
	ref := func(pos int) (uint32, uint16) {
		return uint32(pos / meta * (meta + 2)), uint16(pos % meta) // #nosec G115 -- small test tables
	}
	u32 := func(v ...uint32) (b []byte) {
		for _, x := range v {
			b = le.AppendUint32(b, x)
		}
		return b
	}
	children := map[string][]SquashEntry{}
	for _, e := range entries {
		if e.Path != "" {
			parent := path.Dir(e.Path)
			if parent == "." {
				parent = ""
			}
			children[parent] = append(children[parent], e)
		}
	}
	listed := func(e SquashEntry) string {
		if e.Name != "" {
			return e.Name
		}
		return path.Base(e.Path)
	}
	at := map[string]int{}
	var write func(e SquashEntry)
	write = func(e SquashEntry) {
		start := uint32(len(img)) // #nosec G115 -- a small test image
		var body []byte
		switch e.Type {
		case SquashDir:
			list := children[e.Path]
			sort.SliceStable(list, func(i, j int) bool { return listed(list[i]) < listed(list[j]) })
			var listing []byte
			for _, c := range list {
				if c.Link == "" {
					write(c)
				} else {
					at[c.Path] = at[c.Link]
				}
				b, off := ref(at[c.Path])
				name := listed(c)
				typ := c.Type
				if c.Listed != 0 {
					typ = c.Listed
				}
				listing = append(listing, u32(0, b, 1)...)
				for _, v := range []uint16{off, 0, typ, uint16(len(name) - 1)} { // #nosec G115 -- a short name
					listing = le.AppendUint16(listing, v)
				}
				listing = append(listing, name...)
			}
			b, off := ref(len(dirs))
			dirs = append(dirs, listing...)
			body = u32(b, 2)
			body = le.AppendUint16(body, uint16(len(listing)+3)) // #nosec G115 -- a small test directory
			body = append(le.AppendUint16(body, off), u32(1)...)
		case SquashSymlink:
			body = append(u32(1, uint32(len(e.Data))), e.Data...) // #nosec G115 -- a short target
		default:
			img = append(img, e.Data...)
			body = u32(start, 1<<32-1, 0, uint32(len(e.Data))) // #nosec G115 -- a small test file
			for n := len(e.Data); n > 0; n -= block {
				body = append(body, u32(uint32(min(n, block))|1<<24)...) // #nosec G115 -- at most a block
			}
		}
		at[e.Path] = len(inodes)
		for _, v := range []uint16{e.Type, e.Mode, id(e.UID), id(e.GID)} {
			inodes = le.AppendUint16(inodes, v)
		}
		inodes = append(append(inodes, u32(e.MTime, 1)...), body...)
	}
	root := SquashEntry{Type: SquashDir, Mode: 0o755, MTime: mtime}
	count := uint32(1)
	for _, e := range entries {
		if e.Path == "" {
			root = e
		} else if e.Link == "" {
			count++
		}
	}
	write(root)
	table := func(data []byte) uint64 {
		start := uint64(len(img))
		for len(data) > 0 {
			n := min(len(data), meta)
			img = le.AppendUint16(img, uint16(n|1<<15)) // #nosec G115 -- at most 8 KiB
			img, data = append(img, data[:n]...), data[n:]
		}
		return start
	}
	inodeTable, dirTable := table(inodes), table(dirs)
	idBlock := table(u32(ids...))
	idTable := uint64(len(img))
	img = le.AppendUint64(img, idBlock)
	b, off := ref(at[""])
	s := append([]byte("hsqs"), u32(count, mtime, block, 0)...)
	for _, v := range []uint16{1, 17, 0x0210, uint16(len(ids)), 4, 0} { // #nosec G115 -- a few ids
		s = le.AppendUint16(s, v)
	}
	const none = 1<<64 - 1
	for _, v := range []uint64{uint64(b)<<16 | uint64(off), uint64(len(img)), idTable, none, inodeTable, dirTable, idBlock, none} {
		s = le.AppendUint64(s, v)
	}
	copy(img, s)
	img = append(img, bytes.Repeat([]byte{0}, (4096-len(img)%4096)%4096)...)
	if edit != nil {
		edit(img)
	}
	return img
}

// SquashTree is the image of the files and directories below dir, owned by
// root and with one time, as hack/host-sysext.sh makes it.
func SquashTree(t testing.TB, dir string, mtime uint32) []byte {
	t.Helper()
	var es []SquashEntry
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || p == dir {
			return err
		}
		st, err := d.Info()
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		e := SquashEntry{Path: filepath.ToSlash(rel), Type: SquashDir, Mode: uint16(st.Mode().Perm()), MTime: mtime} // #nosec G115 -- permission bits
		if !d.IsDir() {
			e.Type = SquashFile
			if e.Data, err = os.ReadFile(p); err != nil { // #nosec G304 G122 -- a test's own tree
				return err
			}
		}
		es = append(es, e)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return SquashFS(es, mtime, nil)
}
