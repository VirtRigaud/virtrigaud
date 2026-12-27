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

// Package hostbundle writes and checks the host bundle: the per-host agent's
// host components as a tarball, or as a system extension image of the same
// files (development builds only; hack/build-host-bundle.sh and
// hack/verify-host-bundle.sh run it).
//
// The bundle's contents are an exact list (List): every path, its type and
// its mode, all owned by root. Pack writes exactly that list, in a fixed
// order and with one time stamp, so the same inputs give the same bytes.
// Verify treats either file as untrusted: it checks every header against the
// list before it looks at any content, then checks every file against what
// the source tree says it must be, and refuses anything else. It works in
// memory: at most 128 MiB of input, 256 MiB unpacked and 64 MiB per file,
// and a few copies of those. No parser it uses expands a file further
// (readSections refuses the ELF files that could make one).
package hostbundle

import (
	"errors"
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"sort"
	"strings"

	"github.com/projectbeskar/virtrigaud/internal/agent/launcher/profile"
)

// Form says whether a bundle carries the upstream Cloud Hypervisor binary and
// firmware.
type Form string

const (
	// FormWithUpstream: the bundle carries the upstream Cloud Hypervisor
	// release binary and firmware, unmodified.
	FormWithUpstream Form = "with-upstream"
	// FormWithoutUpstream: the bundle carries neither; BUILD-INFO.txt names
	// what the operator must fetch, with its SHA-256.
	FormWithoutUpstream Form = "without-upstream"
)

// ParseForm parses a form's name.
func ParseForm(s string) (Form, error) {
	switch f := Form(s); f {
	case FormWithUpstream, FormWithoutUpstream:
		return f, nil
	}
	return "", fmt.Errorf("form %q is not %s or %s", s, FormWithUpstream, FormWithoutUpstream)
}

// Paths in the bundle, relative to the host's root.
const (
	libDir      = "usr/lib/virtrigaud"
	shareDir    = "usr/share/virtrigaud"
	manifestDir = shareDir + "/host-components.d"
	docDir      = "usr/share/doc/virtrigaud-host-dev"
	unitDir     = "usr/lib/systemd/system"

	agentPath     = libDir + "/vrtg-agent"
	helperPath    = libDir + "/vrtg-helper"
	launcherPath  = libDir + "/vrtg-launcher"
	buildInfoPath = docDir + "/BUILD-INFO.txt"
	sumsPath      = docDir + "/SHA256SUMS"
	inventoryPath = docDir + "/third-party-components.json"
)

// The upstream files' paths are the ones the launcher's profile compiles in.
var (
	hypervisorPath = strings.TrimPrefix(profile.CloudHypervisorPath, "/")
	firmwarePath   = strings.TrimPrefix(profile.CloudHypervisorFirmwarePath, "/")
)

// kind says what an entry is, and so how its content is checked.
type kind int

const (
	kindDir kind = iota + 1
	// kindGo is a Go program built from this repository.
	kindGo
	// kindLauncher is the C launcher built from this repository.
	kindLauncher
	// kindUpstreamELF and kindUpstreamData are pinned upstream files.
	kindUpstreamELF
	kindUpstreamData
	// kindManifest is the host-components manifest of one component.
	kindManifest
	// kindRepo is a file of this repository, verbatim.
	kindRepo
	// kindNotices is a generated attribution file.
	kindNotices
	// kindBuildInfo and kindSums are BUILD-INFO.txt and SHA256SUMS.
	kindBuildInfo
	kindSums
	// kindExtension is the extension-release file, in an image only.
	kindExtension
)

// entry is one path of the bundle.
type entry struct {
	path string
	kind kind
	mode fs.FileMode
	// source is the package of a kindGo entry, the repository file of a
	// kindRepo entry, the generated file of a kindNotices entry, or the
	// component a kindManifest entry describes.
	source string
}

// component is a component the agent's inventory knows by name, with the
// complete set of its files. The base name of a file is its name in a
// manifest and in the inventory.
type component struct {
	name string
	// version is an upstream component's; empty for one built from this
	// repository, whose version is the bundle's.
	version string
	paths   []string
}

// manifestPath is where the component's manifest is.
func (c component) manifestPath() string { return manifestDir + "/" + c.name + ".json" }

// components are the components that get a manifest, in either form: exactly
// the ones the agent requires on a host (a test compares), sorted by name.
var components = []component{
	{"cloud-hypervisor", profile.CloudHypervisorVersion, []string{firmwarePath, hypervisorPath}},
	{"virtrigaud-agent", "", []string{agentPath}},
	{"virtrigaud-helper", "", []string{helperPath}},
	{"virtrigaud-launcher", "", []string{launcherPath}},
}

// units are the files of packaging/systemd installed as systemd units.
var units = []string{
	"vrtg-agent-answer-signer.service", "vrtg-agent-boot-start.service", "vrtg-agent-setup.service",
	"vrtg-agent-signer.service", "vrtg-agent.service",
	"vrtg-helper-fs.service", "vrtg-helper-fs.socket", "vrtg-helper-net.service", "vrtg-helper-net.socket",
	"vrtg-helper-scope.service", "vrtg-helper-scope.socket", "vrtg-helper-vmm.service", "vrtg-helper-vmm.socket",
	"vrtg-vm-shutdown.service", "vrtg.slice",
	"multi-user.target.d/virtrigaud-agent.conf",
}

// Modes. The agent hashes its own programs as its unprivileged user, so they
// are readable; the launcher requires a workload to be exactly 0711.
const (
	modeDir      fs.FileMode = 0o755
	modeProgram  fs.FileMode = 0o755
	modeWorkload fs.FileMode = 0o711
	modeData     fs.FileMode = 0o644
)

// layout returns every entry of a bundle, sorted by path. Directories that
// every host has (usr/lib, usr/lib/systemd/system and so on) are not entries,
// so extracting the bundle does not change them.
func layout(form Form) []entry {
	es := []entry{
		{agentPath, kindGo, modeProgram, "cmd/vrtg-agent"},
		{helperPath, kindGo, modeProgram, "cmd/vrtg-helper"},
		{launcherPath, kindLauncher, modeProgram, ""},
		{"usr/lib/sysusers.d/virtrigaud-agent.conf", kindRepo, modeData, "packaging/systemd/virtrigaud-agent.sysusers.conf"},
		{"usr/lib/tmpfiles.d/virtrigaud-agent.conf", kindRepo, modeData, "packaging/systemd/virtrigaud-agent.tmpfiles.conf"},
		{shareDir + "/examples/helper.json", kindRepo, modeData, "packaging/helper/helper.json"},
		{docDir + "/README", kindRepo, modeData, "packaging/host-bundle/README"},
		{docDir + "/LICENSE", kindRepo, modeData, "LICENSE"},
		{docDir + "/THIRD_PARTY_NOTICES", kindNotices, modeData, "THIRD_PARTY_NOTICES"},
		{inventoryPath, kindNotices, modeData, "third-party-components.json"},
		{buildInfoPath, kindBuildInfo, modeData, ""},
		{sumsPath, kindSums, modeData, ""},
	}
	for _, u := range units {
		es = append(es, entry{unitDir + "/" + u, kindRepo, modeData, "packaging/systemd/" + u})
	}
	for _, c := range components {
		es = append(es, entry{c.manifestPath(), kindManifest, modeData, c.name})
	}
	if form == FormWithUpstream {
		es = append(es, entry{hypervisorPath, kindUpstreamELF, modeWorkload, ""},
			entry{firmwarePath, kindUpstreamData, modeData, ""})
	}
	dirs := map[string]bool{}
	for _, e := range es {
		for d := path.Dir(e.path); ownDir(d); d = path.Dir(d) {
			dirs[d] = true
		}
	}
	for d := range dirs {
		es = append(es, entry{path: d, kind: kindDir, mode: modeDir})
	}
	sort.Slice(es, func(i, j int) bool { return es[i].path < es[j].path })
	return es
}

// ownDir reports whether the bundle carries an entry for directory d.
func ownDir(d string) bool {
	for _, own := range []string{libDir, shareDir, docDir, unitDir + "/multi-user.target.d"} {
		if d == own || strings.HasPrefix(d, own+"/") {
			return true
		}
	}
	return false
}

// List renders the entries of a form's tarball, or of its system extension
// image, one "<type> <mode> <path>" line each, with type d for a directory and
// f for a file.
func List(form Form, image bool) string {
	var b strings.Builder
	for _, e := range entries(form, image) {
		t := "f"
		if e.kind == kindDir {
			t = "d"
		}
		_, _ = fmt.Fprintf(&b, "%s %04o %s\n", t, uint32(e.mode), e.path)
	}
	return b.String()
}

// Refusals of a path name.
var (
	// ErrName: an absolute, traversing or otherwise unclean name.
	ErrName = errors.New("an unsafe path name")
	// ErrForbidden: something no host bundle may carry.
	ErrForbidden = errors.New("not allowed in a host bundle")
)

var nameRE = regexp.MustCompile(`^[A-Za-z0-9._/-]+$`)

// forbidden are refused by name before the allowlist is consulted, so that
// the reason is explicit; the allowlist holds none of them.
var forbidden = []struct {
	re  *regexp.Regexp
	why string
}{
	{regexp.MustCompile(`(?i)qemu`), "qemu-img (its redistribution has not been reviewed)"},
	{regexp.MustCompile(`^usr/lib/virtrigaud/dev(/|$)|(^|/)vrtg-launcher-`), "a launcher test program"},
	{regexp.MustCompile(`(^|/)etc(/|$)`), "host configuration under /etc"},
	{regexp.MustCompile(`(^|/)trust(/|$)`), "trust configuration"},
	{regexp.MustCompile(`(?i)(^|/)pki(/|$)|\.(pem|key|crt|cer|csr|p12|pfx)$`), "a key or certificate"},
	{regexp.MustCompile(`\.(wants|requires|upholds)(/|$)`), "a unit enablement link (enabling a unit is the operator's decision)"},
}

// checkName refuses a name that is not a clean relative path or that names
// something a bundle never carries.
func checkName(name string) error {
	switch {
	case name == "" || strings.HasPrefix(name, "/"):
		return fmt.Errorf("%w: %q is empty or absolute", ErrName, name)
	case !nameRE.MatchString(name):
		return fmt.Errorf("%w: %q has a character outside [A-Za-z0-9._/-]", ErrName, name)
	}
	for _, el := range strings.Split(name, "/") {
		if el == "" || el == "." || el == ".." {
			return fmt.Errorf("%w: %q has an empty, \".\" or \"..\" element", ErrName, name)
		}
	}
	for _, f := range forbidden {
		if f.re.MatchString(name) {
			return fmt.Errorf("%w: %s: %s", ErrForbidden, name, f.why)
		}
	}
	return nil
}
