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
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync/atomic"
	"syscall"

	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
)

// FailingDisk is the operating system's file system on a disk that fails to
// read a page of the store file, and, when asked, other files.
type FailingDisk struct {
	journal.OSFS
	// Page is the page of the store file that cannot be read.
	Page int64
	// Fails is how many reads of it still fail; negative: every one.
	Fails atomic.Int64
	// File, when set, is a file of the state directory that cannot be read.
	File atomic.Pointer[string]
}

// StoreFileReader implements journal.StoreFileReader.
func (d *FailingDisk) StoreFileReader(r io.ReaderAt) io.ReaderAt { return failingPage{d, r} }

type failingPage struct {
	d *FailingDisk
	r io.ReaderAt
}

func eio(name string) error { return &fs.PathError{Op: "read", Path: name, Err: syscall.EIO} }

// ReadAt implements io.ReaderAt.
func (f failingPage) ReadAt(p []byte, off int64) (int, error) {
	size := int64(os.Getpagesize())
	if at := f.d.Page * size; off < at+size && off+int64(len(p)) > at {
		if n := f.d.Fails.Load(); n < 0 || n > 0 && f.d.Fails.CompareAndSwap(n, n-1) {
			return 0, eio(journal.StoreFile)
		}
	}
	return f.r.ReadAt(p, off)
}

// OpenFile implements journal.FS.
func (d *FailingDisk) OpenFile(name string, flag int, perm fs.FileMode) (journal.File, error) {
	f, err := d.OSFS.OpenFile(name, flag, perm)
	if n := d.File.Load(); err == nil && n != nil && filepath.Base(name) == *n {
		return failingFile{f}, nil
	}
	return f, err
}

// ReadFile implements journal.FS.
func (d *FailingDisk) ReadFile(name string) ([]byte, error) {
	if n := d.File.Load(); n != nil && filepath.Base(name) == *n {
		return nil, eio(name)
	}
	return d.OSFS.ReadFile(name)
}

type failingFile struct{ journal.File }

func (failingFile) Read([]byte) (int, error) { return 0, eio("file") }
