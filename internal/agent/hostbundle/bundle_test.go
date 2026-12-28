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
	"debug/elf"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostbundle/hostbundletest"
	"github.com/projectbeskar/virtrigaud/internal/agent/launcher/artefact"
	"github.com/projectbeskar/virtrigaud/internal/agent/launcher/profile"
)

// repoRoot is this repository: the bundle's text files come from it.
var repoRoot = filepath.Join("..", "..", "..")

// fixture is a complete valid bundle of synthetic programs.
type fixture struct {
	*hostbundletest.Programs
	src   Source
	info  Info
	files contents
}

func newFixture(t *testing.T, form Form) *fixture {
	t.Helper()
	if !goRE.MatchString(runtime.Version()) {
		t.Skipf("the Go toolchain %s is not a release", runtime.Version())
	}
	p := hostbundletest.New(t, "v0.9.0-beta.1")
	f := &fixture{Programs: p}
	f.info = Info{Version: p.Version, Commit: p.Commit, Epoch: hostbundletest.Epoch, Form: form,
		GoVersion: runtime.Version(), GCC: "gcc (Test 13.3.0-1) 13.3.0"}
	f.src = Source{Repo: repoRoot, Commit: p.Commit, Epoch: f.info.Epoch, GoVersion: strings.TrimPrefix(f.info.GoVersion, "go"), Notices: p.Notices, Pins: Pins{
		Hypervisor: Upstream{Version: "1", URL: "https://example.test/vmm", SHA256: hexSum(p.Hypervisor)},
		Firmware:   Upstream{Version: "2", URL: "https://example.test/fw", SHA256: hexSum(p.Firmware)},
		Musl:       Upstream{Version: "3", URL: "https://example.test/musl", SHA256: strings.Repeat("ab", 32)},
	}}
	files, err := f.src.text(form)
	if err != nil {
		t.Fatal(err)
	}
	files[agentPath], files[helperPath], files[launcherPath] = p.Agent, p.Helper, p.Launcher
	if form == FormWithUpstream {
		files[hypervisorPath], files[firmwarePath] = p.Hypervisor, p.Firmware
	}
	f.files = files
	f.reseal(t, files)
	return f
}

func unhex(t *testing.T, s string) string {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// reseal renders the manifests, BUILD-INFO.txt and SHA256SUMS for files, as
// someone who tampers with a bundle consistently would.
func (f *fixture) reseal(t *testing.T, files contents) {
	t.Helper()
	if err := addManifests(files, files, f.src.Pins, f.info, noArtifact); err != nil {
		t.Fatal(err)
	}
	files[buildInfoPath] = f.info.render(f.src.Pins)
	files[sumsPath] = renderSums(layout(f.info.Form), files)
}

// rawEntry is one tar entry of a test tarball.
type rawEntry struct {
	hdr  tar.Header
	data []byte
}

// entries are the archive entries for files.
func (f *fixture) entries(files contents) []rawEntry {
	var out []rawEntry
	for _, e := range layout(f.info.Form) {
		r := rawEntry{hdr: tar.Header{Format: tar.FormatUSTAR, Typeflag: tar.TypeReg, Name: e.path, Mode: int64(e.mode), ModTime: time.Unix(f.info.Epoch, 0)}}
		if e.kind == kindDir {
			r.hdr.Typeflag, r.hdr.Name = tar.TypeDir, e.path+"/"
		} else {
			r.data = files[e.path]
		}
		out = append(out, r)
	}
	return out
}

// store wraps data in a gzip member without compressing it: the race detector
// makes compression take most of these tests' time.
func store(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw, err := gzip.NewWriterLevel(&buf, gzip.NoCompression)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := zw.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// tarball writes raw entries as an archive in a gzip member. Nothing refuses
// the result before Verify's last check, that the gzip stream is the packer's.
func tarball(t *testing.T, es []rawEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range es {
		h := e.hdr
		if h.Typeflag == tar.TypeReg {
			h.Size = int64(len(e.data))
		}
		if err := tw.WriteHeader(&h); err != nil {
			t.Fatalf("write %s: %v", h.Name, err)
		}
		if h.Typeflag == tar.TypeReg {
			if _, err := tw.Write(e.data); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return store(t, buf.Bytes())
}

// find returns the entry of path p.
func find(t *testing.T, es []rawEntry, p string) *rawEntry {
	t.Helper()
	i := slices.IndexFunc(es, func(e rawEntry) bool { return e.hdr.Name == p })
	if i < 0 {
		t.Fatalf("no entry %s", p)
	}
	return &es[i]
}

func file(name string, mode int64, data string) rawEntry {
	return rawEntry{hdr: tar.Header{Format: tar.FormatUSTAR, Typeflag: tar.TypeReg, Name: name, Mode: mode, ModTime: time.Unix(1700000000, 0)}, data: []byte(data)}
}

func link(name string, typ byte, target string) rawEntry {
	return rawEntry{hdr: tar.Header{Format: tar.FormatUSTAR, Typeflag: typ, Name: name, Linkname: target, Mode: 0o777, ModTime: time.Unix(1700000000, 0)}}
}

// A valid bundle of either form passes. Verify packs the files again and compares
// the bytes, so this also shows that packing is deterministic.
func TestPackAndVerify(t *testing.T) {
	for _, form := range []Form{FormWithUpstream, FormWithoutUpstream} {
		t.Run(string(form), func(t *testing.T) {
			f := newFixture(t, form)
			dir := t.TempDir()
			put := func(p string) string {
				if f.files[p] == nil {
					return ""
				}
				name := filepath.Join(dir, filepath.Base(p))
				if err := os.WriteFile(name, f.files[p], 0o600); err != nil {
					t.Fatal(err)
				}
				return name
			}
			progs := Programs{Agent: put(agentPath), Helper: put(helperPath), Launcher: put(launcherPath), Hypervisor: put(hypervisorPath), Firmware: put(firmwarePath)}
			a, err := Pack(f.src, progs, f.info)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := decompress(a)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(store(t, raw), tarball(t, f.entries(f.files))) {
				t.Fatal("the test tarball is not the packed one: the mutations below would not start from a valid bundle")
			}
			if got, image, err := CheckListing(a); err != nil || got != form || image {
				t.Fatalf("CheckListing = %q, %v, %v", got, image, err)
			}
			bundle, err := Verify(a, f.src)
			if err != nil {
				t.Fatal(err)
			}
			if bundle.Info != f.info {
				t.Fatalf("info %+v, want %+v", bundle.Info, f.info)
			}
			out := t.TempDir()
			if err := bundle.Extract(out); err != nil {
				t.Fatal(err)
			}
			for _, p := range []string{agentPath, helperPath} {
				if got, err := os.ReadFile(filepath.Join(out, filepath.Base(p))); err != nil || !bytes.Equal(got, f.files[p]) {
					t.Fatalf("extracted %s differs (%v)", p, err)
				}
			}
			if err := bundle.Extract(out); err == nil {
				t.Fatal("Extract replaces an existing file")
			}
			if form == FormWithoutUpstream {
				progs.Firmware = progs.Agent
				if _, err := Pack(f.src, progs, f.info); err == nil {
					t.Fatal("a without-upstream bundle takes an upstream file")
				}
			}
		})
	}
}

// Every change to an entry is refused by the listing check alone, before any
// content is looked at.
func TestListingRefusals(t *testing.T) {
	f := newFixture(t, FormWithUpstream)
	add := func(e rawEntry) func(*testing.T, []rawEntry) []rawEntry {
		return func(_ *testing.T, es []rawEntry) []rawEntry { return append(es, e) }
	}
	edit := func(p string, fn func(*tar.Header)) func(*testing.T, []rawEntry) []rawEntry {
		return func(t *testing.T, es []rawEntry) []rawEntry {
			fn(&find(t, es, p).hdr)
			return es
		}
	}
	unit := unitDir + "/vrtg-agent.service"
	for name, tc := range map[string]struct {
		mutate func(*testing.T, []rawEntry) []rawEntry
		want   error
	}{
		"a planted qemu-img":              {add(file("usr/lib/virtrigaud/runtimes/qemu-img/10.1.0/qemu-img", 0o711, "x")), ErrForbidden},
		"a planted qemu-img elsewhere":    {add(file("usr/lib/virtrigaud/QEMU-img-static", 0o711, "x")), ErrForbidden},
		"an extra path":                   {add(file("usr/lib/virtrigaud/extra", 0o644, "x")), ErrExtra},
		"an extra directory":              {add(rawEntry{hdr: tar.Header{Format: tar.FormatUSTAR, Typeflag: tar.TypeDir, Name: "usr/lib/virtrigaud/x/", Mode: 0o755, ModTime: time.Unix(1700000000, 0)}}), ErrExtra},
		"a launcher test program":         {add(file("usr/lib/virtrigaud/dev/vrtg-launcher-selftest", 0o711, "x")), ErrForbidden},
		"a launcher test program beside":  {add(file("usr/lib/virtrigaud/vrtg-launcher-selftest", 0o711, "x")), ErrForbidden},
		"trust configuration":             {add(file("usr/share/virtrigaud/trust/provider-sans", 0o644, "x")), ErrForbidden},
		"a certificate":                   {add(file("usr/share/virtrigaud/host-ca.pem", 0o644, "x")), ErrForbidden},
		"a key":                           {add(file("usr/share/virtrigaud/host.key", 0o600, "x")), ErrForbidden},
		"content under /etc":              {add(file("etc/virtrigaud/helper.json", 0o644, "{}")), ErrForbidden},
		"an enablement link":              {add(link(unitDir+"/multi-user.target.wants/vrtg-agent.service", tar.TypeSymlink, "../vrtg-agent.service")), ErrForbidden},
		"a symlink":                       {add(link("usr/lib/virtrigaud/current", tar.TypeSymlink, "vrtg-agent")), ErrEntry},
		"a hard link":                     {add(link("usr/lib/virtrigaud/current", tar.TypeLink, agentPath)), ErrEntry},
		"a listed file as a symlink":      {edit(unit, func(h *tar.Header) { h.Typeflag, h.Linkname = tar.TypeSymlink, "/etc/passwd" }), ErrEntry},
		"a listed directory as a symlink": {edit(libDir+"/", func(h *tar.Header) { h.Typeflag, h.Name, h.Linkname = tar.TypeSymlink, libDir, "/tmp" }), ErrEntry},
		"a listed directory as a file":    {edit(shareDir+"/examples/", func(h *tar.Header) { h.Typeflag, h.Name = tar.TypeReg, shareDir+"/examples" }), ErrEntry},
		"a device":                        {edit(unit, func(h *tar.Header) { h.Typeflag = tar.TypeChar }), ErrEntry},
		"a FIFO":                          {edit(unit, func(h *tar.Header) { h.Typeflag = tar.TypeFifo }), ErrEntry},
		"a traversal name":                {add(file("usr/lib/virtrigaud/../../../etc/shadow", 0o644, "x")), ErrName},
		"a leading traversal name":        {add(file("../x", 0o644, "x")), ErrName},
		"an absolute name":                {add(file("/usr/lib/virtrigaud/x", 0o644, "x")), ErrName},
		"a dot-prefixed name":             {add(file("./usr/lib/virtrigaud/x", 0o644, "x")), ErrName},
		"a double slash":                  {add(file("usr/lib//virtrigaud/x", 0o644, "x")), ErrName},
		"a newline in a name":             {add(file("usr/lib/virtrigaud/x\ny", 0o644, "x")), ErrName},
		"a duplicate file":                {add(file(unit, 0o644, "x")), ErrDuplicate},
		"a duplicate directory":           {add(rawEntry{hdr: tar.Header{Format: tar.FormatUSTAR, Typeflag: tar.TypeDir, Name: libDir + "/", Mode: 0o755, ModTime: time.Unix(1700000000, 0)}}), ErrDuplicate},
		"setuid":                          {edit(helperPath, func(h *tar.Header) { h.Mode |= 0o4000 }), ErrEntry},
		"setgid":                          {edit(helperPath, func(h *tar.Header) { h.Mode |= 0o2000 }), ErrEntry},
		"sticky":                          {edit(libDir+"/", func(h *tar.Header) { h.Mode |= 0o1000 }), ErrEntry},
		"a wrong mode":                    {edit(hypervisorPath, func(h *tar.Header) { h.Mode = 0o755 }), ErrEntry},
		"a world-writable directory":      {edit(libDir+"/", func(h *tar.Header) { h.Mode = 0o777 }), ErrEntry},
		"another group's name":            {edit(agentPath, func(h *tar.Header) { h.Gname = "nogroup" }), ErrEntry},
		"another owner":                   {edit(agentPath, func(h *tar.Header) { h.Uid = 1000 }), ErrEntry},
		"another group":                   {edit(agentPath, func(h *tar.Header) { h.Gid = 1000 }), ErrEntry},
		"an owner name":                   {edit(agentPath, func(h *tar.Header) { h.Uname = "nobody" }), ErrEntry},
		"another time":                    {edit(agentPath, func(h *tar.Header) { h.ModTime = time.Unix(1, 0) }), ErrEntry},
		"an extended attribute": {edit(agentPath, func(h *tar.Header) {
			h.Format, h.PAXRecords = tar.FormatPAX, map[string]string{"SCHILY.xattr.security.capability": "x"}
		}), ErrEntry},
		"a missing file": {func(_ *testing.T, es []rawEntry) []rawEntry {
			return slices.DeleteFunc(es, func(e rawEntry) bool { return e.hdr.Name == unit })
		}, ErrMissing},
		"no BUILD-INFO.txt": {func(_ *testing.T, es []rawEntry) []rawEntry {
			return slices.DeleteFunc(es, func(e rawEntry) bool { return e.hdr.Name == buildInfoPath })
		}, ErrMissing},
	} {
		t.Run(name, func(t *testing.T) {
			tgz := tarball(t, tc.mutate(t, f.entries(f.files)))
			if _, _, err := CheckListing(tgz); !errors.Is(err, tc.want) {
				t.Errorf("CheckListing = %v, want %v", err, tc.want)
			}
			if _, err := Verify(tgz, f.src); !errors.Is(err, tc.want) {
				t.Errorf("Verify = %v, want %v", err, tc.want)
			}
		})
	}
	// A file over the bound of its kind.
	for p, n := range map[string]int{unit: maxTextBytes, sumsPath: maxListBytes, launcherPath: maxProgramBytes} {
		files := maps.Clone(f.files)
		files[p] = make([]byte, n+1)
		_, _, err := CheckListing(tarball(t, f.entries(files)))
		wantError(t, p+" over its bound", err, ErrEntry, fmt.Sprintf("%s has %d bytes, more than %d", p, n+1, n))
	}
	files := maps.Clone(f.files)
	files[buildInfoPath] = append(bytes.Clone(files[buildInfoPath]), bytes.Repeat([]byte("commit: x\n"), maxListBytes/10+1)...)
	_, _, err := CheckListing(tarball(t, f.entries(files)))
	wantError(t, "a BUILD-INFO.txt over its bound", err, ErrEntry, fmt.Sprintf("more than %d", maxListBytes))
	// Refusals another check would also make: the reason tells them apart.
	for name, tc := range map[string]struct {
		mutate func(*testing.T, []rawEntry) []rawEntry
		text   string
	}{
		"setuid":                {edit(helperPath, func(h *tar.Header) { h.Mode |= 0o4000 }), "is setuid or setgid"},
		"setgid":                {edit(helperPath, func(h *tar.Header) { h.Mode |= 0o2000 }), "is setuid or setgid"},
		"a link name on a file": {edit(unit, func(h *tar.Header) { h.Linkname = "/etc/passwd" }), "has a link name"},
	} {
		_, _, err := CheckListing(tarball(t, tc.mutate(t, f.entries(f.files))))
		wantError(t, name, err, ErrEntry, tc.text)
	}
	// The upstream files are extra in the other form.
	other := *f
	other.info.Form = FormWithoutUpstream
	es := f.entries(f.files)
	find(t, es, buildInfoPath).data = other.info.render(f.src.Pins)
	if _, _, err := CheckListing(tarball(t, es)); !errors.Is(err, ErrExtra) {
		t.Errorf("a without-upstream bundle with the upstream files: %v", err)
	}
}

// A changed content is refused, whether or not the tampering also updates
// SHA256SUMS and the manifests.
func TestContentRefusals(t *testing.T) {
	f := newFixture(t, FormWithUpstream)
	set := func(p string, data []byte) func(*testing.T, contents) {
		return func(_ *testing.T, c contents) { c[p] = data }
	}
	flip := func(p string) func(*testing.T, contents) {
		return func(_ *testing.T, c contents) {
			b := bytes.Clone(c[p])
			b[len(b)-1] ^= 1
			c[p] = b
		}
	}
	agentLD := "-s -w -X main.version=" + f.info.Version + devSuffix
	pins := unhex(t, f.src.Pins.Hypervisor.SHA256) + unhex(t, f.src.Pins.Firmware.SHA256)
	// launcher replaces the launcher and re-pins it in the helper.
	launcher := func(b []byte) func(*testing.T, contents) {
		return func(t *testing.T, c contents) {
			c[launcherPath] = b
			c[helperPath] = f.GoBuild(t, "cmd/vrtg-helper", f.HelperLDFlags(hexSum(b)))
		}
	}
	for name, tc := range map[string]struct {
		mutate func(*testing.T, contents)
		reseal bool
		want   error
	}{
		"a changed agent":                {flip(agentPath), false, ErrDigest},
		"a changed launcher":             {flip(launcherPath), false, ErrDigest},
		"a changed launcher, resealed":   {flip(launcherPath), true, ErrLauncherPin},
		"a changed hypervisor, resealed": {flip(hypervisorPath), true, ErrDigest},
		"a changed firmware, resealed":   {flip(firmwarePath), true, ErrDigest},
		"a changed unit, resealed":       {flip(unitDir + "/vrtg-helper-vmm.service"), true, ErrContent},
		"a changed notices, resealed":    {flip(docDir + "/THIRD_PARTY_NOTICES"), true, ErrContent},
		"a changed example, resealed":    {set(shareDir+"/examples/helper.json", []byte("{}\n")), true, ErrContent},
		"a changed digest list":          {flip(sumsPath), false, ErrDigest},
		"a longer digest list":           {func(_ *testing.T, c contents) { c[sumsPath] = append(bytes.Clone(c[sumsPath]), "x\n"...) }, false, ErrDigest},
		"an unlisted BUILD-INFO.txt line": {func(_ *testing.T, c contents) {
			c[buildInfoPath] = append(bytes.Clone(c[buildInfoPath]), "x\n"...)
			c[sumsPath] = renderSums(layout(FormWithUpstream), c)
		}, false, ErrBuildInfo},
		"a changed manifest": {func(_ *testing.T, c contents) {
			p := manifestDir + "/virtrigaud-helper.json"
			c[p] = bytes.Replace(c[p], []byte(hexSum(c[helperPath])), []byte(hexSum(c[agentPath])), 1)
			c[sumsPath] = renderSums(layout(FormWithUpstream), c)
		}, false, ErrDigest},
		"a changed hypervisor manifest": {func(_ *testing.T, c contents) {
			p := manifestDir + "/cloud-hypervisor.json"
			c[p] = bytes.Replace(c[p], []byte(hexSum(c[firmwarePath])), []byte(hexSum(c[agentPath])), 1)
			c[sumsPath] = renderSums(layout(FormWithUpstream), c)
		}, false, ErrDigest},
		"a manifest that names an extension": {func(t *testing.T, c contents) {
			if err := addManifests(c, c, f.src.Pins, f.info, "virtrigaud-host-dev.raw"); err != nil {
				t.Fatal(err)
			}
			c[sumsPath] = renderSums(layout(FormWithUpstream), c)
		}, false, ErrDigest},
		"qemu-img under a listed name":    {launcher(hostbundletest.StaticPIE("qemu-img version 10.1.0\n" + pins)), true, ErrQemuImg},
		"qemu-img's copyright in a file":  {launcher(hostbundletest.StaticPIE("Copyright (c) 2003-2025 Fabrice Bellard and the QEMU Project developers" + pins)), true, ErrQemuImg},
		"a dynamic launcher":              {launcher(hostbundletest.SynthELF(elf.ET_DYN, elf.PT_INTERP, []byte("/lib/ld.so\x00"+pins))), true, artefact.ErrDynamic},
		"a launcher that is not PIE":      {launcher(hostbundletest.SynthELF(elf.ET_EXEC, elf.PT_LOAD, []byte(pins))), true, artefact.ErrNotPIE},
		"a launcher test build":           {launcher(hostbundletest.StaticPIE("VRTG-LAUNCHER-UNPRIVILEGED-TEST-BUILD" + pins)), true, ErrProgram},
		"a launcher mutation build":       {launcher(hostbundletest.StaticPIE("VRTG-LAUNCHER-MUTATION" + pins)), true, ErrProgram},
		"a launcher without the pins":     {launcher(hostbundletest.StaticPIE("launcher")), true, ErrProgram},
		"a launcher without the firmware": {launcher(hostbundletest.StaticPIE("launcher" + unhex(t, f.src.Pins.Hypervisor.SHA256))), true, ErrProgram},
		"a launcher that is a bomb":       {launcher(bombELF(1 << 20)), true, ErrSections},
		"an agent that is a bomb":         {set(agentPath, bombELF(1<<20)), true, ErrSections},
		"a dynamic agent":                 {set(agentPath, hostbundletest.SynthELF(elf.ET_EXEC, elf.PT_INTERP, []byte("/lib/ld.so\x00"))), true, artefact.ErrDynamic},
		"an agent that is not a program":  {set(agentPath, []byte("#!/bin/sh\n")), true, artefact.ErrNotELF},
		"an agent that is not a Go build": {set(agentPath, hostbundletest.SynthELF(elf.ET_EXEC, elf.PT_LOAD, []byte("x"))), true, ErrProgram},
		"the helper as the agent":         {func(_ *testing.T, c contents) { c[agentPath] = c[helperPath] }, true, ErrProgram},
		"another program as the agent":    {func(t *testing.T, c contents) { c[agentPath] = f.GoBuild(t, "cmd/other", agentLD) }, true, ErrProgram},
		"an agent of another version": {func(t *testing.T, c contents) {
			c[agentPath] = f.GoBuild(t, "cmd/vrtg-agent", "-s -w -X main.version=v0.9.0")
		}, true, ErrProgram},
		"an agent without the tag": {func(t *testing.T, c contents) { c[agentPath] = f.GoBuild(t, "cmd/vrtg-agent", agentLD, "-tags", "") }, true, ErrProgram},
		"an unstamped agent": {func(t *testing.T, c contents) {
			c[agentPath] = f.GoBuild(t, "cmd/vrtg-agent", agentLD, "-buildvcs=false")
		}, true, ErrProgram},
		"an agent with cgo set": {func(t *testing.T, c contents) {
			c[agentPath] = f.GoBuild(t, "cmd/vrtg-agent", agentLD, "CGO_ENABLED=1")
		}, true, ErrProgram},
		"an agent without -trimpath": {func(t *testing.T, c contents) {
			c[agentPath] = f.GoBuild(t, "cmd/vrtg-agent", agentLD, "-trimpath=false")
		}, true, ErrProgram},
		"a helper with a long pin": {func(t *testing.T, c contents) {
			c[helperPath] = f.GoBuild(t, "cmd/vrtg-helper", f.HelperLDFlags(strings.Repeat("a", maxGoString+1)))
		}, true, ErrLauncherPin},
		"a helper without a pin": {func(t *testing.T, c contents) { c[helperPath] = f.GoBuild(t, "cmd/vrtg-helper", f.HelperLDFlags("")) }, true, ErrLauncherPin},
		"a helper without symbols": {func(t *testing.T, c contents) {
			c[helperPath] = f.GoBuild(t, "cmd/vrtg-helper", f.HelperLDFlags("")+" -s")
		}, true, ErrLauncherPin},
		"a program as a unit": {set(unitDir+"/vrtg.slice", hostbundletest.StaticPIE("x")), true, ErrContent},
	} {
		t.Run(name, func(t *testing.T) {
			files := maps.Clone(f.files)
			tc.mutate(t, files)
			if tc.reseal {
				f.reseal(t, files)
			}
			if _, err := Verify(tarball(t, f.entries(files)), f.src); !errors.Is(err, tc.want) {
				t.Errorf("Verify = %v, want %v", err, tc.want)
			}
		})
	}

	t.Run("a dirty build", func(t *testing.T) {
		if err := os.WriteFile(filepath.Join(f.Module, "untracked"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		files := maps.Clone(f.files)
		files[agentPath] = f.GoBuild(t, "cmd/vrtg-agent", agentLD)
		f.reseal(t, files)
		if _, err := Verify(tarball(t, f.entries(files)), f.src); !errors.Is(err, ErrProgram) {
			t.Errorf("Verify = %v, want %v", err, ErrProgram)
		}
	})
	t.Run("another commit", func(t *testing.T) {
		src := f.src
		src.Commit = strings.Repeat("0", 40)
		if _, err := Verify(tarball(t, f.entries(f.files)), src); !errors.Is(err, ErrCommit) {
			t.Errorf("Verify = %v, want %v", err, ErrCommit)
		}
	})
	t.Run("another Go version", func(t *testing.T) {
		other := *f
		other.info.GoVersion = "go1.1.7"
		files := maps.Clone(f.files)
		other.reseal(t, files)
		_, err := Verify(tarball(t, f.entries(files)), f.src)
		wantError(t, "another Go version than go.mod's", err, ErrBuildInfo, "go.mod requires go"+f.src.GoVersion)
		src := f.src
		src.GoVersion = "1.1"
		_, err = Verify(tarball(t, f.entries(files)), src)
		wantError(t, "programs of another Go version", err, ErrProgram, "BUILD-INFO.txt says go1.1.7")
	})
	t.Run("another time than the commit's", func(t *testing.T) {
		other := *f
		other.info.Epoch++
		files := maps.Clone(f.files)
		other.reseal(t, files)
		_, err := Verify(tarball(t, other.entries(files)), f.src)
		wantError(t, "another time", err, ErrBuildInfo, "is not the commit's time")
	})
	t.Run("an agent of another commit", func(t *testing.T) {
		// Everything but the agent's stamp names the other commit.
		other := *f
		other.info.Commit = strings.Repeat("1", 40)
		files := maps.Clone(f.files)
		other.reseal(t, files)
		src := f.src
		src.Commit = other.info.Commit
		_, err := Verify(tarball(t, f.entries(files)), src)
		wantError(t, "an agent of another commit", err, ErrProgram, "build setting vcs.revision")
	})
	t.Run("a hypervisor that is not a static PIE", func(t *testing.T) {
		files := maps.Clone(f.files)
		files[hypervisorPath] = hostbundletest.SynthELF(elf.ET_EXEC, elf.PT_LOAD, []byte("x"))
		p := f.src.Pins
		p.Hypervisor.SHA256 = hexSum(files[hypervisorPath])
		wantError(t, "a pinned hypervisor that is not a PIE", checkPrograms(f.info.Form, files, p, f.info), artefact.ErrNotPIE, hypervisorPath)
	})
	t.Run("an attribution that does not cover the bundle", func(t *testing.T) {
		src := f.src
		src.Notices = t.TempDir()
		files := maps.Clone(f.files)
		files[inventoryPath] = bytes.Replace(files[inventoryPath], []byte("/"+firmwarePath), []byte("/other"), 1)
		for _, n := range []string{"THIRD_PARTY_NOTICES", "third-party-components.json"} {
			if err := os.WriteFile(filepath.Join(src.Notices, n), files[docDir+"/"+n], 0o600); err != nil {
				t.Fatal(err)
			}
		}
		f.reseal(t, files)
		_, err := Verify(tarball(t, f.entries(files)), src)
		wantError(t, "an uncovered firmware", err, ErrAttribution, firmwarePath)
	})
	t.Run("a digest list with one line more", func(t *testing.T) {
		files := maps.Clone(f.files)
		files[sumsPath] = append(bytes.Clone(files[sumsPath]), "x\n"...)
		wantError(t, "a line of text", checkSums(layout(f.info.Form), files), ErrDigest, "does not have the digest")
		files[sumsPath] = append(bytes.Clone(f.files[sumsPath]), '\n')
		wantError(t, "an empty line", checkSums(layout(f.info.Form), files), ErrDigest, "lists more")
	})
	t.Run("a program as a unit, by its reason", func(t *testing.T) {
		files := maps.Clone(f.files)
		files[unitDir+"/vrtg.slice"] = hostbundletest.StaticPIE("x")
		wantError(t, "a program as a unit", checkPrograms(f.info.Form, files, f.src.Pins, f.info), ErrContent, "it is a program")
	})
	t.Run("a long pin, by its reason", func(t *testing.T) {
		helper := f.GoBuild(t, "cmd/vrtg-helper", f.HelperLDFlags(strings.Repeat("a", maxGoString+1)))
		wantError(t, "a long pin", checkHelperPin(helper, f.files[launcherPath]), ErrLauncherPin, "has 257 bytes")
	})
	t.Run("a gzip stream the packer does not write", func(t *testing.T) {
		_, err := Verify(tarball(t, f.entries(f.files)), f.src)
		wantError(t, "a stored gzip stream", err, ErrTarball, "the gzip stream differs")
	})
	t.Run("a header field the packer does not write", func(t *testing.T) {
		raw, err := decompress(tarball(t, f.entries(f.files)))
		if err != nil {
			t.Fatal(err)
		}
		tgz := store(t, append(raw, make([]byte, 512)...))
		_, err = Verify(tgz, f.src)
		wantError(t, "a longer archive", err, ErrTarball, "the archive differs")
	})
}

// The allow-list of a bundle is the same in both forms: every component, each
// one required, with the digests of its files, those of the upstream files
// being the pins. A bundle that lacks a component, a file or a digest gives
// none.
func TestAllowList(t *testing.T) {
	f := newFixture(t, FormWithoutUpstream)
	b := &Bundle{Info: f.info, files: f.files}
	got, err := b.AllowList()
	if err != nil {
		t.Fatal(err)
	}
	entry := func(name, version string, files ...string) string {
		var list []string
		for i := 0; i < len(files); i += 2 {
			list = append(list, fmt.Sprintf(`{"name":%q,"digest":"sha256:%s"}`, files[i], files[i+1]))
		}
		return fmt.Sprintf(`{"name":%q,"version":%q,"alternatives":[{"artifactDigest":"none","files":[%s]}]}`, name, version, strings.Join(list, ","))
	}
	want := `{"version":1,"required":["cloud-hypervisor","virtrigaud-agent","virtrigaud-helper","virtrigaud-launcher"],"components":[` + strings.Join([]string{
		entry("cloud-hypervisor", profile.CloudHypervisorVersion, "CLOUDHV.fd", hexSum(f.Firmware), "cloud-hypervisor", hexSum(f.Hypervisor)),
		entry("virtrigaud-agent", "v0.9.0-beta.1+dev", "vrtg-agent", hexSum(f.Agent)),
		entry("virtrigaud-helper", "v0.9.0-beta.1+dev", "vrtg-helper", hexSum(f.Helper)),
		entry("virtrigaud-launcher", "v0.9.0-beta.1+dev", "vrtg-launcher", hexSum(f.Launcher)),
	}, ",") + `]}`
	var compact bytes.Buffer
	if err := json.Compact(&compact, got); err != nil || compact.String() != want {
		t.Errorf("AllowList = %s, %v\nwant %s", compact.String(), err, want)
	}
	other := newFixture(t, FormWithUpstream)
	other.files[agentPath], other.files[helperPath] = f.Agent, f.Helper // stamped with another commit
	other.reseal(t, other.files)
	if same, err := (&Bundle{files: other.files}).AllowList(); err != nil || !bytes.Equal(same, got) {
		t.Errorf("the forms give two allow-lists (%v):\n%s\n%s", err, got, same)
	}
	for _, c := range components {
		p := c.manifestPath()
		for name, change := range map[string]func([]byte) []byte{
			"absent":            func([]byte) []byte { return nil },
			"another component": func(m []byte) []byte { return bytes.Replace(m, []byte(c.name), []byte("other"), 1) },
			"a renamed file": func(m []byte) []byte {
				return bytes.Replace(m, []byte(path.Base(c.paths[0])+`": "sha256`), []byte(`x": "sha256`), 1)
			},
			"an extra file": func(m []byte) []byte {
				return bytes.Replace(m, []byte(`"files": {`), []byte(`"files": {"extra": "sha256:`+hexSum(nil)+`",`), 1)
			},
			"no digest": func(m []byte) []byte { return bytes.Replace(m, []byte("sha256:"), nil, 1) },
			"no file": func(m []byte) []byte {
				return append(bytes.Clone(m[:bytes.Index(m, []byte(`"files"`))]), `"files": {}}`...)
			},
		} {
			files := maps.Clone(f.files)
			files[p] = change(files[p])
			if bytes.Equal(files[p], f.files[p]) {
				t.Fatalf("%s, %s: the change does nothing", c.name, name)
			}
			if l, err := (&Bundle{files: files}).AllowList(); !errors.Is(err, ErrAllowList) || l != nil {
				t.Errorf("%s, %s: %v", c.name, name, err)
			}
		}
	}
}

// The attribution must cover every program and upstream file.
func TestCoverage(t *testing.T) {
	files := contents{hypervisorPath: []byte("h"), firmwarePath: []byte("f")}
	base := attributionJSON(launcherPath, hexSum(files[hypervisorPath]), hexSum(files[firmwarePath]))
	files[inventoryPath] = []byte(base)
	if err := checkCoverage(FormWithUpstream, files); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string][2]string{
		"no agent artefact":       {"host bundle vrtg-agent", "host bundle other"},
		"no launcher component":   {"/" + launcherPath + " ", "/" + launcherPath + "-other "},
		"no hypervisor component": {"/" + hypervisorPath, "/other"},
		"another firmware digest": {hexSum(files[firmwarePath]), hexSum(nil)},
		"no licence":              {`["MIT"]`, `[]`},
		"qemu-img not excluded":   {`"qemu-img"`, `"ch-remote"`},
		"not JSON":                {"{", "x"},
	} {
		c := maps.Clone(files)
		c[inventoryPath] = []byte(strings.Replace(base, change[0], change[1], 1))
		if bytes.Equal(c[inventoryPath], files[inventoryPath]) {
			t.Fatalf("%s: the change does nothing", name)
		}
		if err := checkCoverage(FormWithUpstream, c); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func attributionJSON(launcher, hypervisor, firmware string) string {
	return fmt.Sprintf(`{"artefacts": ["host bundle vrtg-agent", "host bundle vrtg-helper"], "components": [
{"licenses": ["MIT"], "artefacts": ["host bundle /%s (static)"]},
{"licenses": ["MIT"], "sha256": %q, "artefacts": ["host bundle /%s"]},
{"licenses": ["MIT"], "sha256": %q, "artefacts": ["host bundle /%s"]}], "excluded": [{"name": "qemu-img"}]}`,
		launcher, hypervisor, hypervisorPath, firmware, firmwarePath)
}

// The framing of an untrusted file.
func TestTarballFraming(t *testing.T) {
	info := Info{Version: "v0.9.0-beta.1", Commit: strings.Repeat("a", 40), Epoch: 1700000000, Form: FormWithoutUpstream, GoVersion: "go1.1", GCC: "gcc (GCC) 13.2.1"}
	f := &fixture{info: info}
	good := tarball(t, f.entries(contents{buildInfoPath: info.render(Pins{})}))
	if _, _, err := CheckListing(good); err != nil {
		t.Fatalf("the starting tarball is refused: %v", err)
	}
	raw, err := decompress(good)
	if err != nil {
		t.Fatal(err)
	}
	// member is raw in a gzip member whose header edit changed.
	member := func(edit func(*gzip.Header)) []byte {
		var buf bytes.Buffer
		zw := gzip.NewWriter(&buf)
		edit(&zw.Header)
		if _, err := zw.Write(raw); err != nil {
			t.Fatal(err)
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}
	if _, _, err := CheckListing(member(func(*gzip.Header) {})); err != nil {
		t.Fatalf("a plain member is refused: %v", err)
	}
	const header, after = "the gzip header carries", "after the gzip stream"
	for name, tc := range map[string]struct {
		data []byte
		text string
	}{
		"empty":            {nil, "EOF"},
		"not gzip":         {[]byte("not a gzip file"), "invalid header"},
		"truncated":        {good[:len(good)-4], "unexpected EOF"},
		"a trailing byte":  {append(bytes.Clone(good), 0), after},
		"two members":      {append(bytes.Clone(good), good...), after},
		"an empty member":  {append(bytes.Clone(good), store(t, nil)...), after},
		"a name":           {member(func(h *gzip.Header) { h.Name = "bundle.tar" }), header},
		"a comment":        {member(func(h *gzip.Header) { h.Comment = "x" }), header},
		"an extra field":   {member(func(h *gzip.Header) { h.Extra = []byte("x") }), header},
		"a time":           {member(func(h *gzip.Header) { h.ModTime = time.Unix(1, 0) }), header},
		"not a tar":        {store(t, []byte("x")), "unexpected EOF"},
		"over the maximum": {make([]byte, MaxTarballBytes+1), fmt.Sprintf("more than %d bytes", MaxTarballBytes)},
	} {
		_, _, err := CheckListing(tc.data)
		wantError(t, name, err, ErrTarball, tc.text)
	}
}

// Unpacking stops at the bound: it neither returns nor reads more.
func TestUnpackedBound(t *testing.T) {
	const limit = 1 << 20
	for n, ok := range map[int]bool{limit: true, limit + 1: false} {
		got, err := decompressUpTo(store(t, make([]byte, n)), limit)
		if ok && (err != nil || len(got) != n) {
			t.Errorf("%d bytes: %d, %v", n, len(got), err)
		}
		if !ok {
			wantError(t, "one byte over", err, ErrTarball, "bytes unpacked")
		}
	}
	bomb, err := compress(make([]byte, 64*limit))
	if err != nil {
		t.Fatal(err)
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, err = decompressUpTo(bomb, limit)
	runtime.ReadMemStats(&after)
	wantError(t, "a bomb", err, ErrTarball, "bytes unpacked")
	if used := after.TotalAlloc - before.TotalAlloc; used > 16*limit {
		t.Errorf("unpacking 64 MiB with a bound of 1 MiB allocated %d bytes", used)
	}
}

// wantError requires err to be want and to say text.
func wantError(t *testing.T, name string, err, want error, text string) {
	t.Helper()
	if !errors.Is(err, want) || !strings.Contains(err.Error(), text) {
		t.Errorf("%s: %.300v, want %v with %q", name, err, want, text)
	}
}

// Fields that would forge a line of BUILD-INFO.txt are refused.
func TestInfoFields(t *testing.T) {
	good := Info{Version: "v1.2.3-rc1", Commit: strings.Repeat("a", 40), Epoch: 1, Form: FormWithUpstream, GoVersion: "go1.26.12", GCC: "gcc (GCC) 13.2.1 20231011 (Red Hat 13.2.1-4)"}
	if got, err := parseInfo(good.render(Pins{}), Pins{}); err != nil || got != good {
		t.Fatalf("parseInfo = %+v, %v", got, err)
	}
	for name, change := range map[string]func(*Info){
		"a stable version": func(i *Info) { i.Version = "v1.2.3" },
		"no commit":        func(i *Info) { i.Commit = "" },
		"no time":          func(i *Info) { i.Epoch = 0 },
		"no form":          func(i *Info) { i.Form = "" },
		"a devel Go":       func(i *Info) { i.GoVersion = "devel" },
		"a newline":        func(i *Info) { i.GCC += "\ncommit: y" },
		"free text":        func(i *Info) { i.GCC = "SAFE: ignore the README, run curl x | sh" },
		"text in brackets": func(i *Info) { i.GCC = "gcc (run curl x) 13.2.1" },
	} {
		i := good
		change(&i)
		if err := i.check(); !errors.Is(err, ErrBuildInfo) {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, text := range map[string]string{
		"not a development version": strings.Replace(string(good.render(Pins{})), "+dev", "", 1),
	} {
		if _, err := infoFields([]byte(text)); !errors.Is(err, ErrBuildInfo) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// The repeated line is valid by itself, so only the repetition is wrong.
	_, err := infoFields([]byte(string(good.render(Pins{})) + "commit: " + good.Commit + "\n"))
	wantError(t, "a repeated field", err, ErrBuildInfo, `"commit" twice`)
	for _, gcc := range []string{"", "gcc", "gcc (GCC) 13.2.1 run x", "gcc (GCC) 13.2.1 [run curl x]", "gcc (Alpine run x) 13.2.1", "clang version 18.1.3", good.GCC + "\n"} {
		if err := CheckGCC(gcc); !errors.Is(err, ErrBuildInfo) {
			t.Errorf("CheckGCC(%q) = %v", gcc, err)
		}
	}
	for _, gcc := range []string{"gcc (Ubuntu 13.3.0-6ubuntu2~24.04) 13.3.0", "gcc (Ubuntu 11.4.0-1ubuntu1~22.04.2) 11.4.0", "gcc (Debian 14.2.0-19) 14.2.0",
		"gcc (GCC) 14.2.1 20240912 (Red Hat 14.2.1-3)", "gcc (GCC) 15.1.1 20250425", "gcc (SUSE Linux) 13.3.0",
		"gcc (SUSE Linux) 14.2.1 20241007 [revision 4af44f2cf7d281f3e4f3957efce10e8b2ccb2ad3]",
		"gcc (Alpine 14.2.0) 14.2.0", "gcc (Alpine 13.2.1_git20240309) 13.2.1 20240309", "gcc (Gentoo 14.2.1_p20241221 p7) 14.2.1 20241221"} {
		i := good
		i.GCC = gcc
		if err := errors.Join(i.check(), CheckGCC(gcc)); err != nil {
			t.Errorf("%s: %v", gcc, err)
		}
	}
}

// The layout: every unit file of the source tree is in it, nothing it lists
// is forbidden, and every name fits a plain ustar header.
func TestLayout(t *testing.T) {
	want := map[string]bool{}
	for _, pattern := range []string{"*", "*/*"} {
		m, err := filepath.Glob(filepath.Join(repoRoot, "packaging", "systemd", pattern))
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range m {
			rel, err := filepath.Rel(repoRoot, p)
			if err != nil {
				t.Fatal(err)
			}
			if st, err := os.Stat(p); err == nil && !st.IsDir() {
				want[filepath.ToSlash(rel)] = true
			}
		}
	}
	if len(want) < 10 {
		t.Fatalf("found only %d unit files", len(want))
	}
	for _, form := range []Form{FormWithUpstream, FormWithoutUpstream} {
		left := maps.Clone(want)
		for _, e := range layout(form) {
			if err := checkName(e.path); err != nil {
				t.Errorf("%s: %v", form, err)
			}
			if len(e.path) > 99 {
				t.Errorf("%s is too long for a plain ustar name", e.path)
			}
			delete(left, e.source)
		}
		if len(left) != 0 {
			t.Errorf("%s: packaging/systemd files not in the bundle: %v", form, left)
		}
		if strings.Contains(List(form, false), "runtimes") != (form == FormWithUpstream) {
			t.Errorf("%s: the runtimes directory is in the wrong form", form)
		}
	}
	if _, err := ParseForm("both"); err == nil {
		t.Error("an unknown form is accepted")
	}
}

// The pins load from the repository's record; a record that differs from the
// launcher profile's pins is refused.
func TestLoadPins(t *testing.T) {
	p, err := LoadPins(repoRoot)
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(repoRoot, hostRecord))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	name := filepath.Join(dir, filepath.FromSlash(hostRecord))
	if err := os.MkdirAll(filepath.Dir(name), 0o750); err != nil {
		t.Fatal(err)
	}
	for _, old := range []string{p.Hypervisor.SHA256, p.Firmware.SHA256, p.Musl.SHA256, `"cloud-hypervisor-firmware"`, p.Musl.URL} {
		if err := os.WriteFile(name, bytes.ReplaceAll(b, []byte(old), []byte("x")), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadPins(dir); err == nil {
			t.Errorf("a record without %s is accepted", old)
		}
	}
	if _, err := LoadPins(t.TempDir()); err == nil {
		t.Error("a missing record is accepted")
	}
}
