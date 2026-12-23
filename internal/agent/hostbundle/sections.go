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
	"debug/elf"
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/projectbeskar/virtrigaud/internal/agent/launcher/artefact"
)

// ErrSections means an ELF file whose tables could make a parser use memory or
// time out of proportion to its size.
var ErrSections = errors.New("an ELF file with unexpected program or section headers")

// Sizes of the ELF64 structures, and bounds on the tables. The programs of a
// bundle have far fewer headers and far shorter section names.
const (
	elfHeaderSize     = 64
	elfProgSize       = 56
	elfSectionSize    = 64
	elfSymbolSize     = 24
	maxProgs          = 64
	maxSections       = 128
	maxSectionNameLen = 128
)

// section is one raw section header.
type section struct {
	name        string
	typ         elf.SectionType
	flags       elf.SectionFlag
	offset, len uint64
	link        uint32
}

// within reports whether n bytes at off lie in a file of size bytes.
func within(off, n uint64, size int) bool {
	return off <= uint64(size) && n <= uint64(size)-off // #nosec G115 -- the length of a slice
}

// readSections reads the section headers of an ELF64 little-endian file
// without package debug/elf, which inflates compressed sections (the table of
// section names already when it opens a file) and copies every name. It
// refuses a compressed section, an extended numbering, a table outside the
// file and more or longer entries than a program of a bundle has. Every
// program passes it before debug/elf reads it, so that parsing stays within
// a small multiple of the file's size.
func readSections(data []byte) ([]section, error) {
	if len(data) < elfHeaderSize || !bytes.HasPrefix(data, []byte(elf.ELFMAG)) ||
		data[elf.EI_CLASS] != byte(elf.ELFCLASS64) || data[elf.EI_DATA] != byte(elf.ELFDATA2LSB) {
		return nil, artefact.ErrNotELF
	}
	le := binary.LittleEndian
	phoff, shoff := le.Uint64(data[32:]), le.Uint64(data[40:])
	phentsize, phnum := le.Uint16(data[54:]), le.Uint16(data[56:])
	shentsize, shnum, shstrndx := le.Uint16(data[58:]), le.Uint16(data[60:]), le.Uint16(data[62:])
	if phentsize != elfProgSize || phnum > maxProgs || !within(phoff, uint64(phnum)*elfProgSize, len(data)) {
		return nil, fmt.Errorf("%w: %d program headers at %d", ErrSections, phnum, phoff)
	}
	if shnum == 0 {
		// With an offset, the number is in section 0 (extended numbering).
		if shoff != 0 {
			return nil, fmt.Errorf("%w: a section table without a number of sections", ErrSections)
		}
		return nil, nil
	}
	if shentsize != elfSectionSize || shnum > maxSections || shstrndx >= shnum || !within(shoff, uint64(shnum)*elfSectionSize, len(data)) {
		return nil, fmt.Errorf("%w: %d section headers at %d", ErrSections, shnum, shoff)
	}
	secs := make([]section, shnum)
	names := make([]uint32, shnum)
	for i := range secs {
		h := data[shoff+uint64(i)*elfSectionSize:] // #nosec G115 -- i is below maxSections
		names[i] = le.Uint32(h)
		secs[i] = section{typ: elf.SectionType(le.Uint32(h[4:])), flags: elf.SectionFlag(le.Uint64(h[8:])), // #nosec G115 -- flag bits
			offset: le.Uint64(h[24:]), len: le.Uint64(h[32:]), link: le.Uint32(h[40:])}
		if secs[i].flags&elf.SHF_COMPRESSED != 0 {
			return nil, fmt.Errorf("%w: section %d is compressed", ErrSections, i)
		}
		if secs[i].typ != elf.SHT_NOBITS && !within(secs[i].offset, secs[i].len, len(data)) {
			return nil, fmt.Errorf("%w: section %d lies outside the file", ErrSections, i)
		}
	}
	strs := secs[shstrndx]
	if strs.typ != elf.SHT_STRTAB {
		return nil, fmt.Errorf("%w: the table of section names has type %v", ErrSections, strs.typ)
	}
	table := data[strs.offset : strs.offset+strs.len]
	for i, off := range names {
		if !within(uint64(off), 1, len(table)) {
			return nil, fmt.Errorf("%w: section %d has no name", ErrSections, i)
		}
		end := bytes.IndexByte(table[off:min(uint64(off)+maxSectionNameLen, strs.len)], 0)
		if end < 0 {
			return nil, fmt.Errorf("%w: section %d has a long name", ErrSections, i)
		}
		secs[i].name = string(table[off : int(off)+end])
		if bytes.HasPrefix(table[off:], []byte(".zdebug")) {
			return nil, fmt.Errorf("%w: section %d (%s) is compressed", ErrSections, i, secs[i].name)
		}
	}
	return secs, nil
}

// symbolValue returns the value of the named symbol. It compares names in
// place: package debug/elf copies the name of every symbol, and names may
// overlap.
func symbolValue(data []byte, secs []section, name string) (uint64, error) {
	le := binary.LittleEndian
	want := append([]byte(name), 0)
	for _, s := range secs {
		if s.typ != elf.SHT_SYMTAB || int(s.link) >= len(secs) || secs[s.link].typ != elf.SHT_STRTAB {
			continue
		}
		str := secs[s.link]
		table := data[str.offset : str.offset+str.len]
		for syms := data[s.offset : s.offset+s.len]; len(syms) >= elfSymbolSize; syms = syms[elfSymbolSize:] {
			if off := le.Uint32(syms); within(uint64(off), uint64(len(want)), len(table)) && bytes.HasPrefix(table[off:], want) {
				return le.Uint64(syms[8:]), nil
			}
		}
	}
	return 0, fmt.Errorf("no symbol %s", name)
}
