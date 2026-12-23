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
	"crypto/sha256"
	"debug/buildinfo"
	"debug/elf"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/projectbeskar/virtrigaud/internal/agent/launcher/artefact"
)

// The build a bundle's Go programs come from.
const (
	modulePath = "github.com/projectbeskar/virtrigaud"
	devTag     = "virtrigaud_dev"
	// helperPinSymbol is the helper's embedded launcher digest
	// (cmd/vrtg-helper, set by hack/helper-nocgo.sh).
	helperPinSymbol = "main.launcherSHA256"
)

// Refusals of a program.
var (
	// ErrProgram: a program is not the development build it must be.
	ErrProgram = errors.New("not the expected build")
	// ErrLauncherPin: the helper pins another launcher.
	ErrLauncherPin = errors.New("the helper's embedded launcher digest is not the bundled launcher's")
	// ErrQemuImg: a file contains qemu-img.
	ErrQemuImg = errors.New("a file holds qemu-img")
)

// qemuMarkers are strings of qemu-img's version banner, which no file of a
// bundle holds.
var qemuMarkers = [][]byte{[]byte("qemu-img version "), []byte("Fabrice Bellard and the QEMU Project developers")}

// launcherMarkers are in a launcher test or mutation build only
// (cmd/vrtg-launcher; hack/launcher.sh check looks for the same ones).
var launcherMarkers = [][]byte{[]byte("VRTG-LAUNCHER-UNPRIVILEGED-TEST-BUILD"), []byte("VRTG-LAUNCHER-MUTATION")}

// checkNoQemuImg refuses a file with the content of qemu-img, whatever its
// name.
func checkNoQemuImg(name string, data []byte) error {
	for _, m := range qemuMarkers {
		if bytes.Contains(data, m) {
			return fmt.Errorf("%w: %s contains %q", ErrQemuImg, name, m)
		}
	}
	return nil
}

// checkGo requires data to be a static program built from pkg of this module
// at the bundle's commit, unmodified, without cgo, with the development tag
// and the recorded toolchain, that carries the bundle's version.
func checkGo(name string, data []byte, pkg string, info Info) error {
	r := bytes.NewReader(data)
	if err := artefact.CheckStaticELF(r); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	bi, err := buildinfo.Read(r)
	if err != nil {
		return fmt.Errorf("%w: %s: %w", ErrProgram, name, err)
	}
	if want := modulePath + "/" + pkg; bi.Path != want {
		return fmt.Errorf("%w: %s is built from %s, want %s", ErrProgram, name, bi.Path, want)
	}
	if bi.GoVersion != info.GoVersion {
		return fmt.Errorf("%w: %s is built with %s, BUILD-INFO.txt says %s", ErrProgram, name, bi.GoVersion, info.GoVersion)
	}
	got := map[string]string{}
	for _, s := range bi.Settings {
		got[s.Key] = s.Value
	}
	for _, w := range [][2]string{{"-tags", devTag}, {"-trimpath", "true"}, {"CGO_ENABLED", "0"}, {"GOOS", "linux"},
		{"GOARCH", "amd64"}, {"GOAMD64", "v1"}, {"vcs.revision", info.Commit}, {"vcs.modified", "false"}} {
		if got[w[0]] != w[1] {
			return fmt.Errorf("%w: %s has build setting %s=%q, want %q", ErrProgram, name, w[0], got[w[0]], w[1])
		}
	}
	if !bytes.Contains(data, []byte(info.Version+devSuffix)) {
		return fmt.Errorf("%w: %s does not carry the version %s%s", ErrProgram, name, info.Version, devSuffix)
	}
	return nil
}

// checkLauncher requires a static PIE that is the shipped build and carries
// the pinned Cloud Hypervisor and firmware digests.
func checkLauncher(data []byte, pins Pins) error {
	if err := artefact.CheckStaticPIE(bytes.NewReader(data)); err != nil {
		return fmt.Errorf("%s: %w", launcherPath, err)
	}
	for _, m := range launcherMarkers {
		if bytes.Contains(data, m) {
			return fmt.Errorf("%w: %s is a test or mutation build (%s)", ErrProgram, launcherPath, m)
		}
	}
	for _, sha := range []string{pins.Hypervisor.SHA256, pins.Firmware.SHA256} {
		sum, err := hex.DecodeString(sha)
		if err != nil || len(sum) != sha256.Size {
			return fmt.Errorf("%w: the pin %q is not a SHA-256", ErrProgram, sha)
		}
		if !bytes.Contains(data, sum) {
			return fmt.Errorf("%w: %s does not carry the pinned upstream digest %s", ErrProgram, launcherPath, sha)
		}
	}
	return nil
}

// checkHelperPin requires the digest embedded in the helper to be the
// launcher's.
func checkHelperPin(helper, launcher []byte) error {
	pin, err := goString(helper, helperPinSymbol)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrLauncherPin, err)
	}
	if want := hexSum(launcher); pin != want {
		return fmt.Errorf("%w: it is %q, the launcher is %s", ErrLauncherPin, pin, want)
	}
	return nil
}

// maxGoString bounds a string read from a program.
const maxGoString = 256

// goString reads the initial value of a string variable of a statically
// linked Go program that is not position-independent, through its symbol
// table.
func goString(data []byte, symbol string) (string, error) {
	f, err := elf.NewFile(bytes.NewReader(data))
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	if f.Type != elf.ET_EXEC {
		return "", fmt.Errorf("the program has ELF type %v, want %v", f.Type, elf.ET_EXEC)
	}
	syms, err := f.Symbols()
	if err != nil {
		return "", fmt.Errorf("read the symbol table: %w", err)
	}
	for _, s := range syms {
		if s.Name != symbol {
			continue
		}
		head, err := readAddr(f, s.Value, 16)
		if err != nil {
			return "", fmt.Errorf("read %s: %w", symbol, err)
		}
		n := f.ByteOrder.Uint64(head[8:])
		if n > maxGoString {
			return "", fmt.Errorf("%s has %d bytes", symbol, n)
		}
		v, err := readAddr(f, f.ByteOrder.Uint64(head), n)
		return string(v), err
	}
	return "", fmt.Errorf("no symbol %s", symbol)
}

// readAddr reads n bytes at a virtual address from the program's file image.
func readAddr(f *elf.File, addr, n uint64) ([]byte, error) {
	if n == 0 {
		return nil, nil
	}
	for _, p := range f.Progs {
		if p.Type != elf.PT_LOAD || addr < p.Vaddr || addr-p.Vaddr > p.Filesz || p.Filesz-(addr-p.Vaddr) < n {
			continue
		}
		b := make([]byte, n)
		if _, err := p.ReadAt(b, int64(addr-p.Vaddr)); err != nil { // #nosec G115 -- within the segment's file size
			return nil, err
		}
		return b, nil
	}
	return nil, fmt.Errorf("address %#x is in no file-backed segment", addr)
}
