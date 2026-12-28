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
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostbundle/hostbundletest"
	"github.com/projectbeskar/virtrigaud/internal/agent/launcher/artefact"
)

// envSquashRequired makes a missing mksquashfs a failure (CI sets it).
const envSquashRequired = "VRTG_MKSQUASHFS_REQUIRED"

// resealImage renders the manifests, BUILD-INFO.txt, the extension-release
// file and SHA256SUMS of an image for files.
func (f *fixture) resealImage(t *testing.T, files contents) {
	t.Helper()
	if err := addManifests(files, files, f.src.Pins, f.info, ImageName); err != nil {
		t.Fatal(err)
	}
	files[buildInfoPath] = f.info.render(f.src.Pins)
	files[extensionReleasePath] = extensionRelease(f.info)
	files[sumsPath] = renderSums(entries(f.info.Form, true), files)
}

// imageFixture is a fixture whose files are those of an image.
func imageFixture(t *testing.T, form Form) *fixture {
	t.Helper()
	f := newFixture(t, form)
	f.resealImage(t, f.files)
	return f
}

// squash are the image's entries for files.
func (f *fixture) squash(files contents) []hostbundletest.SquashEntry {
	var out []hostbundletest.SquashEntry
	for _, e := range entries(f.info.Form, true) {
		s := hostbundletest.SquashEntry{Path: e.path, Type: hostbundletest.SquashFile, Mode: uint16(e.mode), MTime: uint32(f.info.Epoch), Data: files[e.path]} // #nosec G115 -- fixed test values
		if e.kind == kindDir {
			s.Type = hostbundletest.SquashDir
		}
		out = append(out, s)
	}
	return out
}

func (f *fixture) image(es []hostbundletest.SquashEntry) []byte {
	return hostbundletest.SquashFS(es, uint32(f.info.Epoch), nil) // #nosec G115 -- a fixed test value
}

// The image of either form holds the tarball's files, its own manifests and
// digest list, and the extension-release file; staging a verified tarball or
// a verified image gives the same tree.
func TestStageAndVerifyImage(t *testing.T) {
	for _, form := range []Form{FormWithUpstream, FormWithoutUpstream} {
		t.Run(string(form), func(t *testing.T) {
			f := newFixture(t, form)
			tarFiles := maps.Clone(f.files)
			tree := filepath.Join(t.TempDir(), "tree")
			if err := (&Bundle{Info: f.info, files: f.files}).Stage(tree, f.src.Pins); err != nil {
				t.Fatal(err)
			}
			if !maps.EqualFunc(f.files, tarFiles, bytes.Equal) {
				t.Error("Stage changes the bundle")
			}
			for _, e := range entries(form, true) {
				if st, err := os.Lstat(filepath.Join(tree, e.path)); err != nil || st.Mode().Perm() != e.mode || st.IsDir() != (e.kind == kindDir) {
					t.Errorf("%s: %v, %v", e.path, st, err)
				}
			}
			img := hostbundletest.SquashTree(t, tree, uint32(f.info.Epoch)) // #nosec G115 -- a fixed test value
			if got, image, err := CheckListing(img); err != nil || got != form || !image {
				t.Fatalf("CheckListing = %q, %v, %v", got, image, err)
			}
			b, err := Verify(img, f.src)
			if err != nil {
				t.Fatal(err)
			}
			if b.Info != f.info || b.Image != hexSum(img) {
				t.Errorf("bundle %+v, %s", b.Info, b.Image)
			}
			f.resealImage(t, f.files)
			if !maps.EqualFunc(b.files, f.files, bytes.Equal) || !bytes.Equal(img, f.image(f.squash(f.files))) {
				t.Error("the test image is not the staged one: the mutations below would not start from a valid image")
			}
			again := filepath.Join(t.TempDir(), "tree")
			if err := b.Stage(again, f.src.Pins); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(img, hostbundletest.SquashTree(t, again, uint32(f.info.Epoch))) { // #nosec G115 -- a fixed test value
				t.Error("the tree of the verified image is another one")
			}
			if err := b.Stage(again, f.src.Pins); err == nil {
				t.Error("Stage writes into an existing directory")
			}
			for p, data := range tarFiles {
				own := p == sumsPath || strings.HasPrefix(p, manifestDir+"/")
				if bytes.Equal(data, b.files[p]) == own {
					t.Errorf("%s: the same as in the tarball: %v", p, !own)
				}
			}
			for _, c := range components {
				m, err := artefact.ParseManifest(b.files[c.manifestPath()])
				if err != nil || m.Artifact == nil || *m.Artifact != (artefact.ManifestArtifact{Name: "virtrigaud-host-dev.raw"}) || m.Source != "sysext" {
					t.Errorf("%s: %+v, %v", c.name, m, err)
				}
			}
			if got := string(b.files[extensionReleasePath]); got != "ID=_any\nARCHITECTURE=x86-64\nEXTENSION_RELOAD_MANAGER=1\nSYSEXT_VERSION_ID=v0.9.0-beta.1\n" {
				t.Errorf("extension-release: %q", got)
			}
		})
	}
}

// The image's entries are the tarball's, the extension-release file systemd
// looks for under the image's name, and the directories above them, all in
// /usr.
func TestImageLayout(t *testing.T) {
	for _, form := range []Form{FormWithUpstream, FormWithoutUpstream} {
		inTarball := map[string]bool{}
		for _, l := range strings.Split(List(form, false), "\n") {
			inTarball[l] = true
		}
		var extra []string
		for _, l := range strings.Split(strings.TrimSuffix(List(form, true), "\n"), "\n") {
			if !strings.HasSuffix(l, " usr") && !strings.Contains(l, " usr/") {
				t.Errorf("%s: %s is outside /usr", form, l)
			}
			if !inTarball[l] {
				extra = append(extra, l)
			}
			delete(inTarball, l)
		}
		delete(inTarball, "")
		want := []string{"d 0755 usr", "d 0755 usr/lib", "d 0755 usr/lib/extension-release.d",
			"f 0644 usr/lib/extension-release.d/extension-release.virtrigaud-host-dev",
			"d 0755 usr/lib/systemd", "d 0755 usr/lib/systemd/system", "d 0755 usr/lib/sysusers.d", "d 0755 usr/lib/tmpfiles.d",
			"d 0755 usr/share", "d 0755 usr/share/doc"}
		if len(inTarball) != 0 || !slices.Equal(extra, want) {
			t.Errorf("%s: missing %v, more than the tarball %q", form, inTarball, extra)
		}
	}
	if ImageName != strings.TrimPrefix(filepath.Base(extensionReleasePath), "extension-release.")+".raw" {
		t.Errorf("the image %s does not match %s", ImageName, extensionReleasePath)
	}
}

// Every change to an inode or a directory is refused by the listing check
// alone, before any content is looked at.
func TestImageListingRefusals(t *testing.T) {
	type entryT = hostbundletest.SquashEntry
	f := imageFixture(t, FormWithUpstream)
	mtime := uint32(f.info.Epoch) // #nosec G115 -- a fixed test value
	plain := func(p string, data string) entryT {
		return entryT{Path: p, Type: hostbundletest.SquashFile, Mode: 0o644, MTime: mtime, Data: []byte(data)}
	}
	dir := func(p string) entryT {
		return entryT{Path: p, Type: hostbundletest.SquashDir, Mode: 0o755, MTime: mtime}
	}
	add := func(more ...entryT) func(*testing.T, []entryT) []entryT {
		return func(_ *testing.T, es []entryT) []entryT { return append(es, more...) }
	}
	edit := func(p string, fn func(*entryT)) func(*testing.T, []entryT) []entryT {
		return func(t *testing.T, es []entryT) []entryT {
			i := slices.IndexFunc(es, func(e entryT) bool { return e.Path == p })
			if i < 0 {
				t.Fatalf("no entry %s", p)
			}
			fn(&es[i])
			return es
		}
	}
	unit := unitDir + "/vrtg-agent.service"
	named := func(name string) entryT { e := plain(libDir+"/x", "x"); e.Name = name; return e }
	for name, tc := range map[string]struct {
		mutate func(*testing.T, []entryT) []entryT
		want   error
		text   string
	}{
		"an extra file":       {add(plain(libDir+"/extra", "x")), ErrExtra, "extra"},
		"an extra directory":  {add(dir(libDir + "/x")), ErrExtra, libDir + "/x"},
		"a file outside /usr": {add(dir("opt"), plain("opt/x", "x")), ErrExtra, "opt"},
		"content under /etc":  {add(dir("etc"), plain("etc/x", "x")), ErrForbidden, "/etc"},
		"a planted qemu-img":  {add(plain(libDir+"/qemu-img", "x")), ErrForbidden, "qemu"},
		"a missing file": {func(_ *testing.T, es []entryT) []entryT {
			return slices.DeleteFunc(es, func(e entryT) bool { return e.Path == unit })
		}, ErrMissing, unit},
		"no extension-release": {func(_ *testing.T, es []entryT) []entryT {
			return slices.DeleteFunc(es, func(e entryT) bool { return e.Path == extensionReleasePath })
		}, ErrMissing, extensionReleasePath},
		"another extension's release": {add(plain("usr/lib/extension-release.d/extension-release.other", "ID=_any\n")), ErrExtra, "extension-release.other"},
		"a listed file as a symlink":  {edit(unit, func(e *entryT) { e.Type, e.Data = hostbundletest.SquashSymlink, []byte("/etc/passwd") }), ErrEntry, "is a symbolic link"},
		"a symlink listed as a file": {edit(unit, func(e *entryT) {
			e.Type, e.Listed, e.Data = hostbundletest.SquashSymlink, hostbundletest.SquashFile, []byte("/x")
		}), ErrEntry, "is a symbolic link"},
		"an extra symlink":              {add(entryT{Path: libDir + "/current", Type: hostbundletest.SquashSymlink, Mode: 0o777, MTime: mtime, Data: []byte("vrtg-agent")}), ErrEntry, "is a symbolic link"},
		"a block device":                {edit(unit, func(e *entryT) { e.Type = squashBlockDevice }), ErrEntry, "is a block device"},
		"a character device":            {edit(unit, func(e *entryT) { e.Type = squashCharDevice }), ErrEntry, "is a character device"},
		"a FIFO":                        {edit(unit, func(e *entryT) { e.Type = squashFIFO }), ErrEntry, "is a FIFO"},
		"a socket":                      {edit(unit, func(e *entryT) { e.Type = squashSocket }), ErrEntry, "is a socket"},
		"an extended file inode":        {edit(unit, func(e *entryT) { e.Type = 9 }), ErrEntry, "inode type 9"},
		"an extended directory inode":   {edit(libDir, func(e *entryT) { e.Type, e.Listed = 8, hostbundletest.SquashDir }), ErrEntry, "inode type 8"},
		"a file listed as a directory":  {edit(unit, func(e *entryT) { e.Listed = hostbundletest.SquashDir }), ErrImage, "two types"},
		"a directory as a file":         {edit(shareDir+"/examples", func(e *entryT) { e.Type = hostbundletest.SquashFile }), ErrImage, "in a directory"},
		"a hard link":                   {edit(unit, func(e *entryT) { e.Link = unitDir + "/vrtg-agent-signer.service" }), ErrEntry, "is a hard link"},
		"a directory loop":              {add(entryT{Path: "usr/share/x", Type: hostbundletest.SquashDir, Link: libDir}), ErrEntry, "is a hard link"},
		"setuid":                        {edit(helperPath, func(e *entryT) { e.Mode |= 0o4000 }), ErrEntry, "is setuid or setgid"},
		"setgid":                        {edit(libDir, func(e *entryT) { e.Mode |= 0o2000 }), ErrEntry, "is setuid or setgid"},
		"sticky":                        {edit(libDir, func(e *entryT) { e.Mode |= 0o1000 }), ErrEntry, "has mode 1755"},
		"a readable hypervisor":         {edit(hypervisorPath, func(e *entryT) { e.Mode = 0o755 }), ErrEntry, "has mode 0755, want 0711"},
		"a closed /usr":                 {edit("usr", func(e *entryT) { e.Mode = 0o700 }), ErrEntry, "usr has mode 0700, want 0755"},
		"another owner":                 {edit(agentPath, func(e *entryT) { e.UID = 1000 }), ErrEntry, "is owned by 1000:0"},
		"another group":                 {edit(agentPath, func(e *entryT) { e.GID = 1000 }), ErrEntry, "is owned by 0:1000"},
		"another time":                  {edit(agentPath, func(e *entryT) { e.MTime = 1 }), ErrEntry, "modification time"},
		"another root owner":            {add(entryT{Type: hostbundletest.SquashDir, Mode: 0o755, UID: 1, MTime: mtime}), ErrEntry, "is owned by 1:0"},
		"another root mode":             {add(entryT{Type: hostbundletest.SquashDir, Mode: 0o777, MTime: mtime}), ErrEntry, "the root directory has mode 0777"},
		"a duplicate name":              {add(entryT{Path: agentPath, Type: hostbundletest.SquashFile, Mode: 0o755, MTime: mtime, Data: []byte("x")}), ErrDuplicate, agentPath},
		"a \"..\" name":                 {add(named("..")), ErrName, `".."`},
		"a \".\" name":                  {add(named(".")), ErrName, `"."`},
		"a name with a slash":           {add(named("x/../../../../etc/shadow")), ErrName, "an entry"},
		"a name that skips a directory": {add(named("runtimes/x")), ErrName, "an entry"},
		"a newline in a name":           {add(named("x\ny")), ErrName, "character"},
	} {
		t.Run(name, func(t *testing.T) {
			img := f.image(tc.mutate(t, f.squash(f.files)))
			// No case relies on the superblock to say that there are
			// extended attributes: an inode alone must be refused.
			if got := binary.LittleEndian.Uint64(img[56:]); got != squashNone {
				t.Fatalf("the superblock points to extended attributes at %d", got)
			}
			_, _, err := CheckListing(img)
			wantError(t, "CheckListing", err, tc.want, tc.text)
			_, err = Verify(img, f.src)
			wantError(t, "Verify", err, tc.want, tc.text)
		})
	}
	// An image that is a tarball's tree is not one, and the reverse.
	noRelease := slices.DeleteFunc(f.squash(f.files), func(e entryT) bool { return strings.HasPrefix(e.Path, "usr/lib/extension-release.d") })
	_, _, err := CheckListing(f.image(noRelease))
	wantError(t, "the tarball's files in an image", err, ErrMissing, "extension-release.d")
	es := append(f.entries(f.files), file(extensionReleasePath, 0o644, "x"))
	_, _, err = CheckListing(tarball(t, es))
	wantError(t, "the extension-release file in a tarball", err, ErrExtra, extensionReleasePath)
	files := maps.Clone(f.files)
	files[launcherPath] = make([]byte, maxProgramBytes+1)
	_, _, err = CheckListing(f.image(f.squash(files)))
	wantError(t, "a file over its bound", err, ErrEntry, "more than")
}

// The content of an image is checked as a tarball's is; these are the parts
// that differ.
func TestImageContentRefusals(t *testing.T) {
	f := imageFixture(t, FormWithUpstream)
	sums := func(c contents) { c[sumsPath] = renderSums(entries(FormWithUpstream, true), c) }
	helperManifest := manifestDir + "/virtrigaud-helper.json"
	manifests := func(artifact string) func(*testing.T, contents) {
		return func(t *testing.T, c contents) {
			if err := addManifests(c, c, f.src.Pins, f.info, artifact); err != nil {
				t.Fatal(err)
			}
			sums(c)
		}
	}
	for name, tc := range map[string]struct {
		mutate func(*testing.T, contents)
		want   error
		text   string
	}{
		"a changed program": {func(_ *testing.T, c contents) { c[agentPath] = append(bytes.Clone(c[agentPath]), 'x') }, ErrDigest, agentPath},
		"a changed unit": {func(_ *testing.T, c contents) {
			c[unitDir+"/vrtg.slice"] = []byte("x\n")
			sums(c)
		}, ErrContent, "vrtg.slice"},
		"the tarball's manifests":   {manifests(noArtifact), ErrDigest, ".json"},
		"manifests of another name": {manifests("virtrigaud-host-dev-v0.9.0-beta.1.raw"), ErrDigest, ".json"},
		"one manifest without the name": {func(t *testing.T, c contents) {
			old := maps.Clone(c)
			manifests(noArtifact)(t, c)
			for p := range old {
				if p != helperManifest {
					c[p] = old[p]
				}
			}
			sums(c)
		}, ErrDigest, helperManifest},
		"a manifest that declares a digest of the image": {func(_ *testing.T, c contents) {
			c[helperManifest] = bytes.Replace(c[helperManifest], []byte(`"name": "`+ImageName+`"`), []byte(`"name": "`+ImageName+`", "sha256": "sha256:`+hexSum(nil)+`"`), 1)
			sums(c)
		}, ErrDigest, helperManifest},
		"another architecture": {func(_ *testing.T, c contents) {
			c[extensionReleasePath] = bytes.Replace(c[extensionReleasePath], []byte("x86-64"), []byte("arm64"), 1)
			sums(c)
		}, ErrContent, extensionReleasePath},
		"no reload of the manager after the merge": {func(_ *testing.T, c contents) {
			c[extensionReleasePath] = bytes.Replace(c[extensionReleasePath], []byte("EXTENSION_RELOAD_MANAGER=1\n"), nil, 1)
			sums(c)
		}, ErrContent, extensionReleasePath},
		"qemu-img in the extension-release file": {func(_ *testing.T, c contents) { c[extensionReleasePath] = []byte("qemu-img version 1\n") }, ErrQemuImg, extensionReleasePath},
		"an extension-release file SHA256SUMS lacks": {func(_ *testing.T, c contents) {
			c[sumsPath] = renderSums(layout(FormWithUpstream), c)
		}, ErrDigest, extensionReleasePath},
	} {
		t.Run(name, func(t *testing.T) {
			files := maps.Clone(f.files)
			tc.mutate(t, files)
			_, err := Verify(f.image(f.squash(files)), f.src)
			wantError(t, name, err, tc.want, tc.text)
		})
	}
	t.Run("another time than the commit's", func(t *testing.T) {
		es := f.squash(f.files)
		for i := range es {
			es[i].MTime++
		}
		_, err := Verify(hostbundletest.SquashFS(es, es[0].MTime, nil), f.src)
		wantError(t, "another time", err, ErrImage, "is not the commit's time")
	})
}

// The framing of an untrusted image.
func TestImageFraming(t *testing.T) {
	f := imageFixture(t, FormWithoutUpstream)
	good := f.image(f.squash(f.files))
	le := binary.LittleEndian
	u16 := func(off int, v uint16) func([]byte) []byte {
		return func(b []byte) []byte { le.PutUint16(b[off:], v); return b }
	}
	u32 := func(off int, v uint32) func([]byte) []byte {
		return func(b []byte) []byte { le.PutUint32(b[off:], v); return b }
	}
	u64 := func(off int, v uint64) func([]byte) []byte {
		return func(b []byte) []byte { le.PutUint64(b[off:], v); return b }
	}
	inodes, dirs := int(le.Uint64(good[64:])), int(le.Uint64(good[72:]))           // #nosec G115 -- a small test image
	root := inodes + 2 + int(le.Uint32(good[32:])>>16) + int(le.Uint16(good[32:])) // #nosec G115 -- a small test image
	for name, tc := range map[string]struct {
		change func([]byte) []byte
		text   string
	}{
		"only a magic":             {func(b []byte) []byte { return b[:4] }, "no squashfs superblock"},
		"another version":          {u16(28, 3), "format version 3.0"},
		"another compression":      {u16(20, 6), "compression 6"},
		"another block size":       {u32(12, 4096), "block size 4096"},
		"a wrong block logarithm":  {u16(22, 12), "block size"},
		"extended attributes":      {u64(56, 96), "extended attributes"},
		"fragments":                {u32(16, 1), "options"},
		"another flag":             {u16(24, 0), "options"},
		"an export table":          {u64(88, 96), "options"},
		"no owner":                 {u16(26, 0), "0 owner ids"},
		"many owners":              {u16(26, 1000), "1000 owner ids"},
		"a truncated image":        {func(b []byte) []byte { return b[:len(b)-4096] }, "truncated"},
		"trailing data":            {func(b []byte) []byte { return append(b, make([]byte, 4096)...) }, "trailing data"},
		"data in the padding":      {func(b []byte) []byte { b[len(b)-1] = 1; return b }, "trailing data"},
		"a small used size":        {u64(40, 10), "trailing data"},
		"an owner table outside":   {u64(48, 1<<40), "owner table"},
		"an inode table outside":   {u64(64, 1<<40), "outside the image"},
		"an overflowing table":     {u64(64, 1<<64-2), "outside"},
		"a directory table inside": {u64(72, 0), "table block"},
		"a root reference outside": {u64(32, 0xffff), "outside its table"},
		"more inodes than listed":  {u32(4, 400), "400 inodes"},
		"an unknown owner":         {u16(root+4, 9), "unknown owner"},
		"a short directory":        {u16(root+24, 2), "a listing of 2 bytes"},
		"a cut listing":            {u16(root+24, 5), "a short header"},
		"a cut entry":              {u16(root+24, 3+12+4), "a short entry"},
		"a listing of many":        {u32(dirs+2, 1<<31), "a short entry"},
	} {
		img := tc.change(bytes.Clone(good))
		if bytes.Equal(img, good) {
			t.Fatalf("%s: the change does nothing", name)
		}
		_, _, err := CheckListing(img)
		wantError(t, name, err, ErrImage, tc.text)
	}
	_, _, err := CheckListing(append([]byte(squashMagic), make([]byte, MaxTarballBytes)...))
	wantError(t, "over the maximum", err, ErrTarball, "more than")
	// The entries are checked in the order of a sorted directory.
	es := []hostbundletest.SquashEntry{{Path: "b", Type: 2, Mode: 0o644}, {Path: "c", Type: 2, Mode: 0o644}}
	img := hostbundletest.SquashFS(es, 0, func(b []byte) {
		i := int(le.Uint64(b[72:])) + 2 // #nosec G115 -- a small test image
		b[i+bytes.IndexByte(b[i:], 'c')] = 'a'
	})
	_, err = readImage(img)
	wantError(t, "an unsorted directory", err, ErrImage, "is not sorted")
	es = nil
	for i := range squashMaxInodes {
		es = append(es, hostbundletest.SquashEntry{Path: "f" + strconv.Itoa(i), Type: 2, Mode: 0o644})
	}
	_, err = readImage(hostbundletest.SquashFS(es, 0, nil))
	wantError(t, "many inodes", err, ErrImage, "more than 512 inodes")
}

// readTestFile reads a file of size from the block words and data given.
func readTestFile(t *testing.T, size uint32, fragment uint32, words []uint32, data []byte) ([]byte, error) {
	t.Helper()
	le := binary.LittleEndian
	inode := le.AppendUint16(nil, squashFileInode)
	inode = append(inode, make([]byte, 14)...)
	for _, v := range append([]uint32{0, fragment, 0, size}, words...) {
		inode = le.AppendUint32(inode, v)
	}
	img := append(bytes.Clone(data), 0, 0)
	le.PutUint16(img[len(data):], uint16(len(inode))|squashMetaRaw) // #nosec G115 -- a short inode
	img = append(img, inode...)
	r := &squashReader{img: img, blocks: map[uint64]metaBlock{}}
	return r.file("f", uint64(len(data)), 0, inode[:32])
}

// Every block of a file has exactly its share of the file, however it is
// stored, and unpacking stops at the bound.
func TestImageBlocks(t *testing.T) {
	deflate := func(data []byte) []byte {
		var b bytes.Buffer
		zw := zlib.NewWriter(&b)
		if _, err := zw.Write(data); err != nil {
			t.Fatal(err)
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		return b.Bytes()
	}
	n := func(b []byte) uint32 { return uint32(len(b)) } // #nosec G115 -- short test data
	content := append(bytes.Repeat([]byte("ab"), squashBlockSize/2), "the end"...)
	first, last := deflate(content[:squashBlockSize]), []byte("the end")
	got, err := readTestFile(t, n(content), squashNoFragment, []uint32{n(first), n(last) | squashDataRaw}, append(bytes.Clone(first), last...))
	if err != nil || !bytes.Equal(got, content) {
		t.Fatalf("a compressed and a stored block: %d bytes, %v", len(got), err)
	}
	bomb := deflate(make([]byte, 16<<20))
	for name, tc := range map[string]struct {
		size, fragment uint32
		words          []uint32
		data           []byte
		want           error
		text           string
	}{
		"a hole":                {squashBlockSize, squashNoFragment, []uint32{0}, nil, ErrImage, "a block of 0 bytes"},
		"a block outside":       {7, squashNoFragment, []uint32{7000 | squashDataRaw}, last, ErrImage, "a block of 7000 bytes"},
		"an oversized block":    {7, squashNoFragment, []uint32{squashBlockSize + 1}, make([]byte, squashBlockSize+1), ErrImage, "a block of 131073 bytes"},
		"a short block":         {8, squashNoFragment, []uint32{7 | squashDataRaw}, last, ErrImage, "a block of 7 bytes, not 8"},
		"a long block":          {6, squashNoFragment, []uint32{7 | squashDataRaw}, last, ErrImage, "a block of 7 bytes, not 6"},
		"a bomb":                {7, squashNoFragment, []uint32{n(bomb)}, bomb, ErrImage, "a block of more than 7 bytes"},
		"not compressed":        {7, squashNoFragment, []uint32{7}, last, ErrImage, "a compressed block"},
		"a cut stream":          {squashBlockSize, squashNoFragment, []uint32{n(first) - 5}, first, ErrImage, "a compressed block"},
		"data after the stream": {squashBlockSize, squashNoFragment, []uint32{n(first) + 1}, append(bytes.Clone(first), 0), ErrImage, "1 bytes after"},
		"a fragment":            {7, 0, nil, last, ErrImage, "has a fragment"},
		"over the bound":        {maxProgramBytes + 1, squashNoFragment, nil, nil, ErrEntry, "more than"},
	} {
		_, err := readTestFile(t, tc.size, tc.fragment, tc.words, tc.data)
		wantError(t, name, err, tc.want, tc.text)
	}
	r := &squashReader{img: make([]byte, 64), unpacked: maxUnpackedBytes - 6}
	inode := make([]byte, 32)
	binary.LittleEndian.PutUint32(inode[20:], squashNoFragment)
	binary.LittleEndian.PutUint32(inode[28:], 7)
	_, err = r.file("f", 0, 0, inode)
	wantError(t, "over the bound of all files", err, ErrEntry, "in all")
}

// A table is read within the image, through full blocks only, and a reference
// into it does not wrap around.
func TestImageTables(t *testing.T) {
	le := binary.LittleEndian
	block := func(n int, size uint16) []byte {
		return append(le.AppendUint16(nil, size|squashMetaRaw), make([]byte, n)...)
	}
	for name, tc := range map[string]struct {
		img  []byte
		text string
	}{
		"a block that ends outside the image": {block(4, 5), "a table block of 5 bytes"},
		"a short block that goes on":          {append(block(4, 4), block(100, 100)...), "a table ends early"},
	} {
		r := &squashReader{img: tc.img, blocks: map[uint64]metaBlock{}}
		_, err := r.meta(0, 0, 8)
		wantError(t, name, err, ErrImage, tc.text)
	}
	r := &squashReader{img: append(block(squashMetaSize, squashMetaSize), block(4, 4)...), blocks: map[uint64]metaBlock{}}
	if b, err := r.meta(0, squashMetaSize-4, 8); err != nil || len(b) != 8 {
		t.Errorf("a full block that goes on: %d bytes, %v", len(b), err)
	}
	_, _, err := at(1<<64-1, 1<<16)
	wantError(t, "a reference that wraps around", err, ErrImage, "a reference outside its table")
}

// The allow-list of an image has the tarball's alternative of every component
// and the same files with the image's digest.
func TestImageAllowList(t *testing.T) {
	f := newFixture(t, FormWithUpstream)
	tarList, err := (&Bundle{Info: f.info, files: f.files}).AllowList()
	if err != nil {
		t.Fatal(err)
	}
	f.resealImage(t, f.files)
	img := f.image(f.squash(f.files))
	b, err := Verify(img, f.src)
	if err != nil {
		t.Fatal(err)
	}
	got, err := b.AllowList()
	if err != nil {
		t.Fatal(err)
	}
	var fromTar, fromImage allowList
	if err := errors.Join(json.Unmarshal(tarList, &fromTar), json.Unmarshal(got, &fromImage)); err != nil {
		t.Fatal(err)
	}
	for i := range fromTar.Components {
		c := &fromTar.Components[i]
		alt := c.Alternatives[0]
		alt.ArtifactDigest = "sha256:" + hexSum(img)
		c.Alternatives = append(c.Alternatives, alt)
	}
	if want, have := fmt.Sprintf("%+v", fromTar), fmt.Sprintf("%+v", fromImage); want != have {
		t.Errorf("the image's allow-list\n%s\nwant\n%s", have, want)
	}
}

// The image mksquashfs makes of the staged tree passes, and is the same twice.
func TestRealImage(t *testing.T) {
	script, err := filepath.Abs(filepath.Join(repoRoot, "hack", "host-sysext.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(script, "--check").CombinedOutput(); err != nil { // #nosec G204 -- this repository's script
		if os.Getenv(envSquashRequired) != "" {
			t.Fatalf("%s is set: %s", envSquashRequired, out)
		}
		t.Skipf("%s", out)
	}
	f := newFixture(t, FormWithUpstream)
	dir := t.TempDir()
	tree := filepath.Join(dir, "tree")
	if err := (&Bundle{Info: f.info, files: f.files}).Stage(tree, f.src.Pins); err != nil {
		t.Fatal(err)
	}
	var images [][]byte
	for _, name := range []string{"a.raw", "b.raw"} {
		name = filepath.Join(dir, name)
		if out, err := exec.Command(script, tree, strconv.FormatInt(f.info.Epoch, 10), name).CombinedOutput(); err != nil { // #nosec G204 -- this repository's script
			t.Fatalf("%v: %s", err, out)
		}
		img, err := os.ReadFile(name) // #nosec G304 -- the image made above
		if err != nil {
			t.Fatal(err)
		}
		images = append(images, img)
	}
	if !bytes.Equal(images[0], images[1]) {
		t.Error("two images of one tree differ")
	}
	b, err := Verify(images[0], f.src)
	if err != nil {
		t.Fatal(err)
	}
	f.resealImage(t, f.files)
	if !maps.EqualFunc(b.files, f.files, bytes.Equal) {
		t.Error("the image has other files")
	}
}
