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
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
)

// Bounds on an untrusted tarball.
const (
	// MaxTarballBytes bounds the compressed tarball.
	MaxTarballBytes  = 128 << 20
	maxUnpackedBytes = 256 << 20
	// maxProgramBytes, maxTextBytes and maxListBytes bound one program or
	// firmware, one other file, and BUILD-INFO.txt and SHA256SUMS.
	maxProgramBytes = 64 << 20
	maxTextBytes    = 8 << 20
	maxListBytes    = 64 << 10
)

// maxBytes is the size an entry may have.
func (e entry) maxBytes() int {
	switch e.kind {
	case kindGo, kindLauncher, kindUpstreamELF, kindUpstreamData:
		return maxProgramBytes
	case kindBuildInfo, kindSums:
		return maxListBytes
	}
	return maxTextBytes
}

// Refusals of a tarball.
var (
	// ErrTarball: not one bounded gzip stream of a plain ustar archive.
	ErrTarball = errors.New("a malformed host bundle tarball")
	// ErrEntry: an entry's type, mode, owner or time is not the layout's.
	ErrEntry = errors.New("an entry that is not the bundle's")
	// ErrExtra: a path the layout does not have.
	ErrExtra = errors.New("a path outside the allowlist")
	// ErrDuplicate: a path that occurs twice.
	ErrDuplicate = errors.New("a duplicate entry")
	// ErrMissing: a path of the layout the tarball lacks.
	ErrMissing = errors.New("a path of the bundle is missing")
)

// contents are a bundle's files by path.
type contents map[string][]byte

// writeTar writes the layout's entries, in its order, as a ustar archive
// owned by 0:0 (no names) with one modification time.
func writeTar(form Form, files contents, epoch int64) ([]byte, error) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range layout(form) {
		h := &tar.Header{Format: tar.FormatUSTAR, Typeflag: tar.TypeReg, Name: e.path, Mode: int64(e.mode), ModTime: time.Unix(epoch, 0)}
		var data []byte
		if e.kind == kindDir {
			h.Typeflag, h.Name = tar.TypeDir, e.path+"/"
		} else {
			var ok bool
			if data, ok = files[e.path]; !ok {
				return nil, fmt.Errorf("%w: %s", ErrMissing, e.path)
			}
			h.Size = int64(len(data))
		}
		if err := tw.WriteHeader(h); err != nil {
			return nil, fmt.Errorf("write %s: %w", e.path, err)
		}
		if _, err := tw.Write(data); err != nil {
			return nil, fmt.Errorf("write %s: %w", e.path, err)
		}
	}
	if err := tw.Close(); err != nil {
		return nil, fmt.Errorf("write the archive: %w", err)
	}
	return buf.Bytes(), nil
}

// compress returns data as one gzip member without a name or time.
func compress(data []byte) ([]byte, error) {
	var buf bytes.Buffer
	zw, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	if err != nil {
		return nil, err
	}
	if _, err := zw.Write(data); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// decompress returns the content of one bounded gzip member that carries no
// name, comment, extra field or time, with nothing after it.
func decompress(tgz []byte) ([]byte, error) { return decompressUpTo(tgz, maxUnpackedBytes) }

// decompressUpTo is decompress with the bound limit.
func decompressUpTo(tgz []byte, limit int64) ([]byte, error) {
	r := bytes.NewReader(tgz)
	zr, err := gzip.NewReader(r)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrTarball, err)
	}
	zr.Multistream(false)
	if zr.Name != "" || zr.Comment != "" || len(zr.Extra) != 0 || !zr.ModTime.IsZero() {
		return nil, fmt.Errorf("%w: the gzip header carries a name, comment, extra field or time", ErrTarball)
	}
	raw, err := io.ReadAll(io.LimitReader(zr, limit+1))
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrTarball, err)
	}
	if int64(len(raw)) > limit {
		return nil, fmt.Errorf("%w: more than %d bytes unpacked", ErrTarball, limit)
	}
	if r.Len() != 0 {
		return nil, fmt.Errorf("%w: %d bytes after the gzip stream", ErrTarball, r.Len())
	}
	return raw, nil
}

// item is one entry read from an untrusted archive or image.
type item struct {
	path  string
	dir   bool
	mode  int64
	mtime time.Time
	data  []byte
}

// readTar reads the archive and refuses, by its header alone, any entry that
// is not a plain file or directory with a safe name owned by root, and any
// name that occurs twice.
func readTar(raw []byte) ([]item, error) {
	tr := tar.NewReader(bytes.NewReader(raw))
	seen := map[string]bool{}
	var items []item
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return items, nil
		}
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrTarball, err)
		}
		name := h.Name
		if h.Typeflag == tar.TypeDir {
			name = strings.TrimSuffix(name, "/")
		}
		if err := checkName(name); err != nil {
			return nil, err
		}
		if seen[name] {
			return nil, fmt.Errorf("%w: %s", ErrDuplicate, name)
		}
		seen[name] = true
		if err := checkHeader(h, name); err != nil {
			return nil, err
		}
		// The whole archive is in memory already, so a size it does not hold
		// is a read error here, not an allocation.
		data, err := io.ReadAll(tr)
		if err != nil {
			return nil, fmt.Errorf("%w: %s: %w", ErrTarball, name, err)
		}
		items = append(items, item{path: name, dir: h.Typeflag == tar.TypeDir, mode: h.Mode, mtime: h.ModTime, data: data})
	}
}

// checkHeader refuses what no entry of any bundle may be.
func checkHeader(h *tar.Header, name string) error {
	switch h.Typeflag {
	case tar.TypeReg, tar.TypeDir:
	case tar.TypeSymlink, tar.TypeLink:
		return fmt.Errorf("%w: %s is a symbolic or hard link", ErrEntry, name)
	default:
		return fmt.Errorf("%w: %s has type %q", ErrEntry, name, h.Typeflag)
	}
	switch {
	case h.Mode&0o6000 != 0:
		return fmt.Errorf("%w: %s is setuid or setgid (mode %04o)", ErrEntry, name, h.Mode)
	case h.Uid != 0 || h.Gid != 0 || h.Uname != "" || h.Gname != "":
		return fmt.Errorf("%w: %s is owned by %d:%d (%q:%q), not 0:0", ErrEntry, name, h.Uid, h.Gid, h.Uname, h.Gname)
	case h.Linkname != "" || len(h.PAXRecords) != 0:
		return fmt.Errorf("%w: %s has a link name or extended attributes", ErrEntry, name)
	}
	return nil
}

// checkListing requires the items to be exactly the entries es of a bundle of
// form: every path, with its type and mode, and one time stamp. It returns the
// files by path.
func checkListing(items []item, es []entry, form Form) (contents, error) {
	want := map[string]entry{}
	for _, e := range es {
		want[e.path] = e
	}
	files := contents{}
	for _, it := range items {
		e, ok := want[it.path]
		if !ok {
			return nil, fmt.Errorf("%w: %s (%s bundle)", ErrExtra, it.path, form)
		}
		delete(want, it.path)
		if it.dir != (e.kind == kindDir) {
			return nil, fmt.Errorf("%w: %s has the wrong type", ErrEntry, it.path)
		}
		if it.mode != int64(e.mode) {
			return nil, fmt.Errorf("%w: %s has mode %04o, want %04o", ErrEntry, it.path, it.mode, uint32(e.mode))
		}
		if len(it.data) > e.maxBytes() {
			return nil, fmt.Errorf("%w: %s has %d bytes, more than %d", ErrEntry, it.path, len(it.data), e.maxBytes())
		}
		if !it.mtime.Equal(items[0].mtime) {
			return nil, fmt.Errorf("%w: %s has another modification time than %s", ErrEntry, it.path, items[0].path)
		}
		if e.kind != kindDir {
			files[it.path] = it.data
		}
	}
	for _, e := range es {
		if _, missing := want[e.path]; missing {
			return nil, fmt.Errorf("%w: %s (%s bundle)", ErrMissing, e.path, form)
		}
	}
	return files, nil
}
