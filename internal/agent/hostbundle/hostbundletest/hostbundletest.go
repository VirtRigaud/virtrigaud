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

// Package hostbundletest builds synthetic programs that a host bundle
// accepts, for tests. It does not import package hostbundle, whose own tests
// use it.
package hostbundletest

import (
	"crypto/sha256"
	"debug/elf"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/agent/launcher/profile"
)

// Epoch is the time of the synthetic commit, in seconds since the epoch.
const Epoch = 1700000000

// Programs are the synthetic programs of one bundle, and what a bundle's
// source must say of them.
type Programs struct {
	// Version is the bundle's version, and Commit the commit the Go programs
	// are stamped with.
	Version, Commit string
	// Agent and Helper are Go programs; the helper pins Launcher.
	Agent, Helper []byte
	// Launcher is a static PIE that carries the digests of Hypervisor and
	// Firmware.
	Launcher []byte
	// Hypervisor and Firmware stand for the upstream files.
	Hypervisor, Firmware []byte
	// Notices is a directory with an attribution that covers all of them.
	Notices string
	// Module is the directory of the module the Go programs are built from.
	Module string
}

// SynthELF is a minimal x86-64 ELF of type typ with one segment of type
// segType that holds payload.
func SynthELF(typ elf.Type, segType elf.ProgType, payload []byte) []byte {
	const ehsize, phentsize = 64, 56
	le := binary.LittleEndian
	b := make([]byte, ehsize+phentsize, ehsize+phentsize+len(payload))
	copy(b, "\x7fELF")
	b[4], b[5], b[6] = byte(elf.ELFCLASS64), byte(elf.ELFDATA2LSB), byte(elf.EV_CURRENT)
	le.PutUint16(b[16:], uint16(typ))
	le.PutUint16(b[18:], uint16(elf.EM_X86_64))
	le.PutUint32(b[20:], uint32(elf.EV_CURRENT))
	le.PutUint64(b[32:], ehsize)
	le.PutUint16(b[52:], ehsize)
	le.PutUint16(b[54:], phentsize)
	le.PutUint16(b[56:], 1)
	ph := b[ehsize:]
	le.PutUint32(ph[0:], uint32(segType)) // #nosec G115 -- an ELF constant or type, always small
	le.PutUint32(ph[4:], 4)
	for _, off := range []int{8, 16, 24} {
		le.PutUint64(ph[off:], ehsize+phentsize)
	}
	le.PutUint64(ph[32:], uint64(len(payload)))
	le.PutUint64(ph[40:], uint64(len(payload)))
	return append(b, payload...)
}

// StaticPIE is a static PIE with payload.
func StaticPIE(payload string) []byte { return SynthELF(elf.ET_DYN, elf.PT_LOAD, []byte(payload)) }

// New builds the programs of a bundle of version in a new module and commit.
func New(t testing.TB, version string) *Programs {
	t.Helper()
	p := &Programs{Version: version, Module: t.TempDir(), Notices: t.TempDir(),
		Hypervisor: StaticPIE("a hypervisor"), Firmware: []byte("a firmware")}
	for name, text := range map[string]string{
		"go.mod":                  "module github.com/projectbeskar/virtrigaud\n\ngo 1.21\n",
		"cmd/vrtg-agent/main.go":  "package main\n\nvar version string\n\nfunc main() { println(version) }\n",
		"cmd/vrtg-helper/main.go": "package main\n\nvar version, launcherSHA256 string\n\nfunc main() { println(version, launcherSHA256) }\n",
		"cmd/other/main.go":       "package main\n\nvar version string\n\nfunc main() { println(version) }\n",
	} {
		write(t, filepath.Join(p.Module, name), text)
	}
	p.git(t, "init", "-q")
	p.git(t, "add", ".")
	p.git(t, "commit", "-q", "-m", "init")
	p.Commit = p.git(t, "rev-parse", "HEAD")

	hypervisor, firmware := sha256.Sum256(p.Hypervisor), sha256.Sum256(p.Firmware)
	p.Launcher = StaticPIE("launcher " + string(hypervisor[:]) + string(firmware[:]) + " end")
	p.Agent = p.GoBuild(t, "cmd/vrtg-agent", "-s -w -X main.version="+version+"+dev")
	p.Helper = p.GoBuild(t, "cmd/vrtg-helper", p.HelperLDFlags(hexSum(p.Launcher)))
	write(t, filepath.Join(p.Notices, "THIRD_PARTY_NOTICES"), "notices\n")
	write(t, filepath.Join(p.Notices, "third-party-components.json"), fmt.Sprintf(`{"artefacts": ["host bundle vrtg-agent", "host bundle vrtg-helper"],
"components": [
 {"name": "musl", "licenses": ["MIT"], "artefacts": ["host bundle /usr/lib/virtrigaud/vrtg-launcher (statically linked)"]},
 {"name": "vmm", "licenses": ["MIT"], "sha256": %q, "artefacts": ["host bundle %s (unmodified)"]},
 {"name": "fw", "licenses": ["MIT"], "sha256": %q, "artefacts": ["host bundle %s"]}],
"excluded": [{"name": "qemu-img"}]}
`, hexSum(p.Hypervisor), profile.CloudHypervisorPath, hexSum(p.Firmware), profile.CloudHypervisorFirmwarePath))
	return p
}

// HelperLDFlags are the linker flags that make the helper pin launcher, a
// digest in hex.
func (p *Programs) HelperLDFlags(launcher string) string {
	return "-w -X main.launcherSHA256=" + launcher + " -X main.version=" + p.Version + "+dev"
}

// GoBuild builds pkg of the module as the bundle's build scripts do. An extra
// "CGO_ENABLED=..." changes the environment, any other is an argument.
func (p *Programs) GoBuild(t testing.TB, pkg, ldflags string, extra ...string) []byte {
	t.Helper()
	out := filepath.Join(t.TempDir(), "p")
	args := []string{"build", "-trimpath", "-buildvcs=true", "-tags", "virtrigaud_dev", "-ldflags", ldflags, "-o", out}
	env := append(os.Environ(), "GOOS=linux", "GOARCH=amd64", "GOAMD64=v1", "CGO_ENABLED=0", "GOWORK=off", "GOFLAGS=")
	for _, x := range extra {
		if strings.HasPrefix(x, "CGO_ENABLED=") {
			env = append(env, x)
		} else {
			args = append(args, x)
		}
	}
	cmd := exec.Command("go", append(args, "./"+pkg)...) // #nosec G204 -- a test's own arguments
	cmd.Dir, cmd.Env = p.Module, env
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build %s: %v\n%s", pkg, err, b)
	}
	b, err := os.ReadFile(out) // #nosec G304 -- the program built above
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func (p *Programs) git(t testing.TB, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=test", "-c", "user.email=test@example.test", "-c", "core.hooksPath=/dev/null"}, args...)...) // #nosec G204 -- a test's own arguments
	cmd.Dir = p.Module
	b, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, b)
	}
	return strings.TrimSpace(string(b))
}

func write(t testing.TB, name, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(name), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func hexSum(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}
