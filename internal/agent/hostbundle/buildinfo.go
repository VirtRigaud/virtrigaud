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
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/kernelrel"
	"github.com/projectbeskar/virtrigaud/internal/agent/launcher/profile"
)

// devSuffix marks the version a development build reports.
const devSuffix = "+dev"

// gccField names the one field the verifier cannot check.
const gccField = "gcc (recorded by the builder, not verified)"

// Info is what BUILD-INFO.txt records beyond the constants of the source.
type Info struct {
	// Version is the prerelease the bundle is built for (v1.2.3-beta.4); the
	// programs report it with "+dev".
	Version string
	// Commit is the source commit, 40 hex digits.
	Commit string
	// Epoch is the commit's time, the time stamp of every entry.
	Epoch int64
	// Form is the bundle's form.
	Form Form
	// GoVersion is the Go toolchain (go1.2.3).
	GoVersion string
	// GCC is the build host's C compiler, the first line of gcc --version. No
	// check can confirm it: it is what the builder says.
	GCC string
}

// ErrBuildInfo means BUILD-INFO.txt is not what the builder writes.
var ErrBuildInfo = errors.New("a malformed BUILD-INFO.txt")

var (
	versionRE = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+-[0-9A-Za-z.]+$`)
	commitRE  = regexp.MustCompile(`^[0-9a-f]{40}$`)
	goRE      = regexp.MustCompile(`^go[0-9]+\.[0-9]+(\.[0-9]+)?$`)
	// gccRE is the first line of gcc --version in the forms distributions
	// print: "gcc (<vendor> [<package version>]) <version>", then optionally a
	// date, a revision and Red Hat's package version. It admits no free text.
	gccRE = regexp.MustCompile(`^gcc \((GCC|SUSE Linux|[A-Za-z]{1,16}( Hardened)? [0-9][0-9A-Za-z.+~_-]{0,40}( p[0-9]{1,3})?)\)` +
		` [0-9]{1,3}(\.[0-9]{1,3}){1,2}( [0-9]{8})?( \[revision [0-9a-f]{40}\])?( \(Red Hat [0-9][0-9.-]{0,16}\))?$`)
)

// CheckGCC refuses a version line of gcc that BUILD-INFO.txt could not record.
func CheckGCC(line string) error {
	if !gccRE.MatchString(line) {
		return fmt.Errorf("%w: gcc %q", ErrBuildInfo, line)
	}
	return nil
}

// check refuses values that cannot be rendered and read back.
func (i Info) check() error {
	if _, err := ParseForm(string(i.Form)); err != nil {
		return fmt.Errorf("%w: %w", ErrBuildInfo, err)
	}
	for _, f := range []struct {
		name, value string
		re          *regexp.Regexp
	}{{"version", i.Version, versionRE}, {"commit", i.Commit, commitRE}, {"go", i.GoVersion, goRE}, {"gcc", i.GCC, gccRE}} {
		if !f.re.MatchString(f.value) {
			return fmt.Errorf("%w: %s %q", ErrBuildInfo, f.name, f.value)
		}
	}
	if i.Epoch <= 0 {
		return fmt.Errorf("%w: source-date-epoch %d", ErrBuildInfo, i.Epoch)
	}
	return nil
}

// render writes BUILD-INFO.txt. Everything the fields do not say comes from
// the source tree, so the verifier renders it again and compares.
func (i Info) render(pins Pins) []byte {
	var b strings.Builder
	line := func(format string, args ...any) { _, _ = fmt.Fprintf(&b, format+"\n", args...) }
	line("VirtRigaud %s host bundle: development build of the per-host agent's host components.", i.Version)
	line("NOT FOR PRODUCTION USE. This is not a release artefact.")
	line("")
	line("version: %s%s", i.Version, devSuffix)
	line("commit: %s", i.Commit)
	line("source-date-epoch: %d", i.Epoch)
	line("platform: linux/amd64")
	line("kernel: Linux %s or newer (the agent refuses to start on an older one)", kernelrel.AgentFloor)
	line("go: %s", i.GoVersion)
	line("%s: %s", gccField, i.GCC)
	line("musl: %s sha256 %s", pins.Musl.Version, pins.Musl.SHA256)
	line("upstream-form: %s", i.Form)
	upstream := func(name, version, path string, mode uint32, pin Upstream) {
		if i.Form == FormWithUpstream {
			line("%s: %s, included unmodified; source %s", name, version, pin.URL)
		} else {
			line("%s: %s, NOT included; fetch %s and install it as README says", name, version, pin.URL)
		}
		line("  path /%s mode %04o owner root:root", path, mode)
		line("  sha256 %s", pin.SHA256)
	}
	upstream("cloud-hypervisor", profile.CloudHypervisorVersion, hypervisorPath, uint32(modeWorkload), pins.Hypervisor)
	upstream("cloud-hypervisor-firmware", profile.CloudHypervisorFirmwareVersion, firmwarePath, uint32(modeData), pins.Firmware)
	line("qemu-img: NOT included; the launcher carries no qemu-img digest and refuses every qemu-img, so this bundle supports raw images only")
	line("not included: trust configuration, keys, host configuration, unit enablement links")
	return []byte(b.String())
}

// parseInfo reads the fields of BUILD-INFO.txt and requires the file to be
// exactly what render writes for them.
func parseInfo(data []byte, pins Pins) (Info, error) {
	i, err := infoFields(data)
	if err != nil {
		return Info{}, err
	}
	if string(i.render(pins)) != string(data) {
		return Info{}, fmt.Errorf("%w: it differs from what this source tree writes for its fields", ErrBuildInfo)
	}
	return i, nil
}

// infoFields reads the fields alone.
func infoFields(data []byte) (Info, error) {
	fields := map[string]string{}
	for _, l := range strings.Split(string(data), "\n") {
		k, v, ok := strings.Cut(l, ": ")
		if !ok {
			continue
		}
		if _, dup := fields[k]; dup {
			return Info{}, fmt.Errorf("%w: %q twice", ErrBuildInfo, k)
		}
		fields[k] = v
	}
	version, dev := strings.CutSuffix(fields["version"], devSuffix)
	if !dev {
		return Info{}, fmt.Errorf("%w: version %q is not a development version", ErrBuildInfo, fields["version"])
	}
	epoch, err := strconv.ParseInt(fields["source-date-epoch"], 10, 64)
	if err != nil {
		return Info{}, fmt.Errorf("%w: source-date-epoch: %w", ErrBuildInfo, err)
	}
	i := Info{Version: version, Commit: fields["commit"], Epoch: epoch, Form: Form(fields["upstream-form"]),
		GoVersion: fields["go"], GCC: fields[gccField]}
	return i, i.check()
}
