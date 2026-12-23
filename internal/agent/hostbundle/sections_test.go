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
	"debug/elf"
	"encoding/binary"
	"runtime"
	"strings"
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/agent/launcher/artefact"
)

// sectionELF is an ELF64 executable of two sections: the null one and the
// table of section names, which holds names, starts at the end and has flags.
func sectionELF(names []byte, flags elf.SectionFlag) []byte {
	le := binary.LittleEndian
	b := make([]byte, elfHeaderSize+2*elfSectionSize, elfHeaderSize+2*elfSectionSize+len(names))
	copy(b, elf.ELFMAG)
	b[elf.EI_CLASS], b[elf.EI_DATA], b[elf.EI_VERSION] = byte(elf.ELFCLASS64), byte(elf.ELFDATA2LSB), byte(elf.EV_CURRENT)
	le.PutUint16(b[16:], uint16(elf.ET_EXEC))
	le.PutUint16(b[18:], uint16(elf.EM_X86_64))
	le.PutUint32(b[20:], uint32(elf.EV_CURRENT))
	le.PutUint64(b[40:], elfHeaderSize)
	le.PutUint16(b[52:], elfHeaderSize)
	le.PutUint16(b[54:], elfProgSize)
	le.PutUint16(b[58:], elfSectionSize)
	le.PutUint16(b[60:], 2)
	le.PutUint16(b[62:], 1)
	s := b[elfHeaderSize+elfSectionSize:]
	le.PutUint32(s[4:], uint32(elf.SHT_STRTAB))
	le.PutUint64(s[8:], uint64(flags))
	le.PutUint64(s[24:], uint64(len(b)))
	le.PutUint64(s[32:], uint64(len(names)))
	return append(b, names...)
}

// bombELF is a small ELF file whose compressed table of section names
// inflates to n zero bytes.
func bombELF(n int) []byte {
	var z bytes.Buffer
	hdr := make([]byte, 24)
	binary.LittleEndian.PutUint32(hdr, uint32(elf.COMPRESS_ZLIB))
	binary.LittleEndian.PutUint64(hdr[8:], uint64(n))
	binary.LittleEndian.PutUint64(hdr[16:], 1)
	z.Write(hdr)
	zw := zlib.NewWriter(&z)
	_, _ = zw.Write(make([]byte, n))
	_ = zw.Close()
	return sectionELF(z.Bytes(), elf.SHF_COMPRESSED)
}

// readSections refuses every table that package debug/elf would inflate, copy
// many times over, or read outside the file.
func TestReadSections(t *testing.T) {
	le := binary.LittleEndian
	good := func() []byte { return sectionELF([]byte("\x00.shstrtab\x00"), 0) }
	if secs, err := readSections(good()); err != nil || len(secs) != 2 {
		t.Fatalf("readSections = %v, %v", secs, err)
	}
	edit := func(fn func([]byte)) []byte {
		b := good()
		fn(b)
		return b
	}
	const strtab = elfHeaderSize + elfSectionSize
	// table is good with n well-formed headers of one kind, in a table that lies
	// in the file: only their number can be refused. num and off are where the
	// ELF header holds that number and the table's offset.
	table := func(num, off, n int) []byte {
		b := good()
		size, old := elfProgSize, []byte(nil)
		if num == 60 {
			size, old = elfSectionSize, b[elfHeaderSize:strtab+elfSectionSize]
		}
		headers := make([]byte, n*size)
		copy(headers, old)
		le.PutUint16(b[num:], uint16(n))
		le.PutUint64(b[off:], uint64(len(b)))
		return append(b, headers...)
	}
	for _, b := range [][]byte{table(60, 40, maxSections), table(56, 32, maxProgs)} {
		if _, err := readSections(b); err != nil {
			t.Errorf("the largest accepted table: %v", err)
		}
	}
	for name, tc := range map[string]struct {
		data []byte
		want error
		text string
	}{
		"a compressed table of names":   {bombELF(1 << 20), ErrSections, "is compressed"},
		"a compressed section":          {edit(func(b []byte) { le.PutUint64(b[elfHeaderSize+8:], uint64(elf.SHF_COMPRESSED)) }), ErrSections, "section 0 is compressed"},
		"a .zdebug section":             {sectionELF([]byte(".zdebug_info\x00"), 0), ErrSections, "is compressed"},
		"extended section numbering":    {edit(func(b []byte) { le.PutUint16(b[60:], 0) }), ErrSections, "without a number"},
		"too many sections":             {table(60, 40, maxSections+1), ErrSections, "129 section headers"},
		"a section table off the end":   {edit(func(b []byte) { le.PutUint64(b[40:], uint64(len(b)-elfSectionSize)) }), ErrSections, "section headers at"},
		"a section table at the top":    {edit(func(b []byte) { le.PutUint64(b[40:], ^uint64(0)-8) }), ErrSections, "section headers at"},
		"another section header size":   {edit(func(b []byte) { le.PutUint16(b[58:], 40) }), ErrSections, "section headers"},
		"a name table index too high":   {edit(func(b []byte) { le.PutUint16(b[62:], 2) }), ErrSections, "section headers"},
		"a name table of another type":  {edit(func(b []byte) { le.PutUint32(b[strtab+4:], uint32(elf.SHT_PROGBITS)) }), ErrSections, "has type"},
		"a section off the end":         {edit(func(b []byte) { le.PutUint64(b[strtab+32:], 1<<40) }), ErrSections, "outside the file"},
		"a section whose end overflows": {edit(func(b []byte) { le.PutUint64(b[strtab+24:], ^uint64(0)) }), ErrSections, "outside the file"},
		"a name off the end":            {edit(func(b []byte) { le.PutUint32(b[strtab:], 100) }), ErrSections, "has no name"},
		"a long name":                   {sectionELF(append(bytes.Repeat([]byte("A"), maxSectionNameLen), 0), 0), ErrSections, "long name"},
		"a name without an end":         {sectionELF([]byte("abc"), 0), ErrSections, "long name"},
		"too many program headers":      {table(56, 32, maxProgs+1), ErrSections, "65 program headers"},
		"program headers off the end":   {edit(func(b []byte) { le.PutUint16(b[56:], 1); le.PutUint64(b[32:], uint64(len(b))) }), ErrSections, "program headers"},
		"a 32-bit file":                 {edit(func(b []byte) { b[elf.EI_CLASS] = byte(elf.ELFCLASS32) }), artefact.ErrNotELF, ""},
		"a big-endian file":             {edit(func(b []byte) { b[elf.EI_DATA] = byte(elf.ELFDATA2MSB) }), artefact.ErrNotELF, ""},
		"a short file":                  {[]byte(elf.ELFMAG), artefact.ErrNotELF, ""},
	} {
		_, err := readSections(tc.data)
		wantError(t, name, err, tc.want, tc.text)
	}
	// Every program passes readSections before debug/elf opens it.
	if _, err := goString(bombELF(1<<20), helperPinSymbol); err == nil || !strings.Contains(err.Error(), "is compressed") {
		t.Errorf("goString of a bomb: %v", err)
	}
}

// Checking a bundle whose program inflates to 128 MiB takes memory for the
// bundle, not for what the program claims.
func TestVerifyMemoryIsBounded(t *testing.T) {
	f := newFixture(t, FormWithoutUpstream)
	bomb := bombELF(128 << 20)
	for _, p := range []string{agentPath, helperPath, launcherPath} {
		files := contents{}
		for k, v := range f.files {
			files[k] = v
		}
		files[p] = bomb
		f.reseal(t, files)
		tgz := tarball(t, f.entries(files))
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		_, err := Verify(tgz, f.src)
		runtime.ReadMemStats(&after)
		wantError(t, p, err, ErrSections, p)
		if used := after.TotalAlloc - before.TotalAlloc; used > 64<<20 {
			t.Errorf("%s: checking a bundle of %d bytes allocated %d bytes", p, len(tgz), used)
		}
	}
}

// symbolValue agrees with package debug/elf on a Go program.
func TestSymbolValue(t *testing.T) {
	data := newFixture(t, FormWithoutUpstream).files[helperPath]
	secs, err := readSections(data)
	if err != nil {
		t.Fatal(err)
	}
	ef, err := elf.NewFile(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	syms, err := ef.Symbols()
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, s := range syms {
		if s.Name == helperPinSymbol {
			found = true
			if got, err := symbolValue(data, secs, helperPinSymbol); err != nil || got != s.Value {
				t.Fatalf("symbolValue = %#x, %v, want %#x", got, err, s.Value)
			}
		}
	}
	if !found {
		t.Fatalf("debug/elf finds no %s", helperPinSymbol)
	}
	if _, err := symbolValue(data, secs, helperPinSymbol+"x"); err == nil {
		t.Fatal("a symbol that does not exist is found")
	}
}
