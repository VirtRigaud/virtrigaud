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
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"

	"github.com/projectbeskar/virtrigaud/internal/agent/launcher/artefact"
)

// Refusals of a bundle's content.
var (
	// ErrDigest: a file does not have the digest recorded for it.
	ErrDigest = errors.New("a digest mismatch")
	// ErrContent: a file is not what the source tree says it must be.
	ErrContent = errors.New("a file that differs from the source tree's")
	// ErrCommit: the bundle is of another commit than the source tree.
	ErrCommit = errors.New("the bundle is of another commit than this source tree")
)

// digestPrefix starts a digest in a manifest and in the allow-list.
const digestPrefix = "sha256:"

var sha256RE = regexp.MustCompile(`^[0-9a-f]{64}$`)

// hexSum is the SHA-256 of data in hex.
func hexSum(data []byte) string {
	s := sha256.Sum256(data)
	return hex.EncodeToString(s[:])
}

// Source is the trusted side: what a bundle is packed from or checked
// against.
type Source struct {
	// Repo is the root of the source tree.
	Repo string
	// Commit is the source tree's commit.
	Commit string
	// Notices is the directory of the development attribution generated from
	// the tree (the dev/ output of hack/third-party-notices).
	Notices string
	// Epoch is the commit's time, in seconds since the epoch.
	Epoch int64
	// GoVersion is the Go version go.mod requires, without "go" (LoadGoVersion).
	GoVersion string
	// Pins are the upstream pins (LoadPins).
	Pins Pins
}

// checkInfo requires the fields of BUILD-INFO.txt that the source tree
// determines to be the source tree's. Only the C compiler is the builder's
// word alone.
func (s Source) checkInfo(i Info) error {
	switch {
	case i.Commit != s.Commit:
		return fmt.Errorf("%w: %s, not %s", ErrCommit, i.Commit, s.Commit)
	case i.Epoch != s.Epoch:
		return fmt.Errorf("%w: source-date-epoch %d is not the commit's time %d", ErrBuildInfo, i.Epoch, s.Epoch)
	case i.GoVersion != "go"+s.GoVersion && !strings.HasPrefix(i.GoVersion, "go"+s.GoVersion+"."):
		return fmt.Errorf("%w: it is built with %s, go.mod requires go%s", ErrBuildInfo, i.GoVersion, s.GoVersion)
	}
	return nil
}

// Programs are the built and downloaded files a bundle is packed from.
type Programs struct {
	// Agent, Helper and Launcher are built from the source tree.
	Agent, Helper, Launcher string
	// Hypervisor and Firmware are the upstream files; empty for a bundle
	// without them.
	Hypervisor, Firmware string
}

// text returns the content of every entry the source tree determines alone:
// the repository's files and the attribution.
func (s Source) text(form Form) (contents, error) {
	files := contents{}
	for _, e := range layout(form) {
		var p string
		switch e.kind {
		case kindRepo:
			p = filepath.Join(s.Repo, filepath.FromSlash(e.source))
		case kindNotices:
			p = filepath.Join(s.Notices, e.source)
		default:
			continue
		}
		b, err := os.ReadFile(p) // #nosec G304 -- a file of the source tree or the attribution this build tool is given
		if err != nil {
			return nil, fmt.Errorf("read the source of %s: %w", e.path, err)
		}
		if len(b) == 0 {
			return nil, fmt.Errorf("the source of %s (%s) is empty", e.path, p)
		}
		files[e.path] = b
	}
	return files, nil
}

// noArtifact is the artifact of a component a tarball installs: none. The
// agent takes the name for a system extension that must be on the host.
const noArtifact = ""

// The manifest source of a component: how it reached the host.
const (
	sourcePackage = "package"
	sourceImage   = "sysext"
)

// addManifests renders every component's manifest into out: the digests are
// those of the programs in files and, for the upstream files, which a bundle
// may not hold, the pins. artifact is the name of the system extension image
// that delivers the components, or noArtifact.
func addManifests(out, files contents, pins Pins, info Info, artifact string) error {
	upstream := pins.byPath()
	for _, c := range components {
		m := artefact.Manifest{
			SchemaVersion: artefact.ManifestSchemaVersion, Component: c.name, Version: c.version, Source: sourcePackage,
			Files: map[string]string{},
		}
		if m.Version == "" {
			m.Version = info.Version + devSuffix
		}
		if artifact != noArtifact {
			m.Source, m.Artifact = sourceImage, &artefact.ManifestArtifact{Name: artifact}
		}
		for _, p := range c.paths {
			sum := hexSum(files[p])
			if u, ok := upstream[p]; ok {
				sum = u.SHA256
			}
			m.Files[path.Base(p)] = digestPrefix + sum
		}
		b, err := m.Marshal()
		if err != nil {
			return fmt.Errorf("render the manifest of %s: %w", c.name, err)
		}
		out[c.manifestPath()] = b
	}
	return nil
}

// renderSums writes SHA256SUMS: every file of es but itself, in that order, as
// sha256sum prints it, relative to the bundle's root.
func renderSums(es []entry, files contents) []byte {
	var b bytes.Buffer
	for _, e := range es {
		if e.kind != kindDir && e.kind != kindSums {
			_, _ = fmt.Fprintf(&b, "%s  %s\n", hexSum(files[e.path]), e.path)
		}
	}
	return b.Bytes()
}

// Pack builds the bundle info describes and returns the tarball, which has
// passed every check of Verify.
func Pack(src Source, progs Programs, info Info) ([]byte, error) {
	if err := info.check(); err != nil {
		return nil, err
	}
	files, err := src.text(info.Form)
	if err != nil {
		return nil, err
	}
	from := map[string]string{agentPath: progs.Agent, helperPath: progs.Helper, launcherPath: progs.Launcher}
	if info.Form == FormWithUpstream {
		from[hypervisorPath], from[firmwarePath] = progs.Hypervisor, progs.Firmware
	} else if progs.Hypervisor != "" || progs.Firmware != "" {
		return nil, fmt.Errorf("a %s bundle takes no upstream file", info.Form)
	}
	for p, name := range from {
		if files[p], err = os.ReadFile(name); err != nil { // #nosec G304 -- a program the build names
			return nil, fmt.Errorf("read %s: %w", p, err)
		}
	}
	if err := addManifests(files, files, src.Pins, info, noArtifact); err != nil {
		return nil, err
	}
	files[buildInfoPath] = info.render(src.Pins)
	files[sumsPath] = renderSums(layout(info.Form), files)
	raw, err := writeTar(info.Form, files, info.Epoch)
	if err != nil {
		return nil, err
	}
	tgz, err := compress(raw)
	if err != nil {
		return nil, fmt.Errorf("compress: %w", err)
	}
	if _, err := Verify(tgz, src); err != nil {
		return nil, fmt.Errorf("the packed bundle fails its own check: %w", err)
	}
	return tgz, nil
}

// Bundle is a verified bundle.
type Bundle struct {
	// Info is the bundle's BUILD-INFO.txt.
	Info Info
	// Image is the SHA-256 of the system extension image, in hex; empty for a
	// tarball.
	Image string
	files contents
}

// CheckListing checks the framing of a tarball or system extension image and
// every entry's header against the exact entries of the form its
// BUILD-INFO.txt names, and nothing else of the files' content. It returns the
// form, and whether the file is an image.
func CheckListing(data []byte) (form Form, image bool, err error) {
	_, _, form, err = listing(data)
	return form, isImage(data), err
}

// listing returns the unpacked archive (nil for an image), its files and its
// form.
func listing(data []byte) ([]byte, contents, Form, error) {
	image := isImage(data)
	if len(data) > MaxTarballBytes {
		return nil, nil, "", fmt.Errorf("%w: more than %d bytes", ErrTarball, MaxTarballBytes)
	}
	var raw []byte
	var items []item
	var err error
	if image {
		items, err = readImage(data)
	} else if raw, err = decompress(data); err == nil {
		items, err = readTar(raw)
	}
	if err != nil {
		return nil, nil, "", err
	}
	var form Form
	for _, it := range items {
		if it.path == buildInfoPath {
			if len(it.data) > maxListBytes {
				return nil, nil, "", fmt.Errorf("%w: %s has %d bytes, more than %d", ErrEntry, it.path, len(it.data), maxListBytes)
			}
			i, err := infoFields(it.data)
			if err != nil {
				return nil, nil, "", err
			}
			form = i.Form
		}
	}
	if form == "" {
		return nil, nil, "", fmt.Errorf("%w: %s", ErrMissing, buildInfoPath)
	}
	files, err := checkListing(items, entries(form, image), form)
	return raw, files, form, err
}

// Verify checks an untrusted tarball or system extension image: first every
// header against the exact entries, then every file against the source tree,
// which must be at the bundle's commit. It returns the bundle only when
// everything passed.
//
// A tarball is also compared, byte for byte, with the one the packer writes for
// its files. For an image that takes mksquashfs, so hack/verify-host-bundle.sh
// does it, on the tree Stage writes.
func Verify(tgz []byte, src Source) (*Bundle, error) {
	raw, files, form, err := listing(tgz)
	if err != nil {
		return nil, err
	}
	image, artifact := isImage(tgz), noArtifact
	if image {
		artifact = ImageName
	}
	es := entries(form, image)
	for _, e := range es {
		if err := checkNoQemuImg(e.path, files[e.path]); err != nil {
			return nil, err
		}
	}
	if err := checkSums(es, files); err != nil {
		return nil, err
	}
	info, err := parseInfo(files[buildInfoPath], src.Pins)
	if err != nil {
		return nil, err
	}
	if err := src.checkInfo(info); err != nil {
		return nil, err
	}
	if err := checkPrograms(form, files, src.Pins, info); err != nil {
		return nil, err
	}
	want, err := src.text(form)
	if err != nil {
		return nil, err
	}
	if err := addManifests(want, files, src.Pins, info, artifact); err != nil {
		return nil, err
	}
	if image {
		want[extensionReleasePath] = extensionRelease(info)
	}
	for _, e := range es {
		w, ok := want[e.path]
		switch {
		case !ok || bytes.Equal(w, files[e.path]):
		case e.kind == kindManifest:
			return nil, fmt.Errorf("%w: %s does not describe the %s of this bundle", ErrDigest, e.path, e.source)
		default:
			return nil, fmt.Errorf("%w: %s", ErrContent, e.path)
		}
	}
	if err := checkCoverage(form, files); err != nil {
		return nil, err
	}
	if image {
		if got := imageTime(tgz); got != info.Epoch {
			return nil, fmt.Errorf("%w: its time %d is not the commit's time %d", ErrImage, got, info.Epoch)
		}
		return &Bundle{Info: info, Image: hexSum(tgz), files: files}, nil
	}
	// Last: the archive is byte for byte what the packer writes for these
	// files, so no header field and no padding carries anything else.
	canonical, err := writeTar(form, files, info.Epoch)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(canonical, raw) {
		return nil, fmt.Errorf("%w: the archive differs from the one the packer writes for the same files", ErrTarball)
	}
	// The same for the gzip stream. Its bytes may change between versions of
	// Go, so this needs the version that packed the bundle; checkInfo requires
	// go.mod's, and the attribution compared above names it too.
	packed, err := compress(canonical)
	if err != nil {
		return nil, fmt.Errorf("compress: %w", err)
	}
	if !bytes.Equal(packed, tgz) {
		return nil, fmt.Errorf("%w: the gzip stream differs from the one the packer writes (this check runs with %s, the bundle was packed with %s)",
			ErrTarball, runtime.Version(), info.GoVersion)
	}
	return &Bundle{Info: info, files: files}, nil
}

// checkSums requires SHA256SUMS to list exactly the files of es with their
// digests, in order.
func checkSums(es []entry, files contents) error {
	got := strings.Split(string(files[sumsPath]), "\n")
	want := strings.Split(string(renderSums(es, files)), "\n")
	for i, w := range want {
		if i >= len(got) || got[i] != w {
			_, name, _ := strings.Cut(w, "  ")
			return fmt.Errorf("%w: SHA256SUMS does not have the digest of %q", ErrDigest, name)
		}
	}
	if len(got) != len(want) {
		return fmt.Errorf("%w: SHA256SUMS lists more than the bundle's files", ErrDigest)
	}
	return nil
}

// checkPrograms checks the bundle's programs and firmware, and that no other
// file is a program.
func checkPrograms(form Form, files contents, pins Pins, info Info) error {
	upstream := pins.byPath()
	for _, e := range layout(form) {
		data := files[e.path]
		var err error
		switch e.kind {
		case kindGo, kindLauncher, kindUpstreamELF:
			// Before anything below parses the program.
			if _, err := readSections(data); err != nil {
				return fmt.Errorf("%s: %w", e.path, err)
			}
		}
		switch e.kind {
		case kindGo:
			err = checkGo(e.path, data, e.source, info)
		case kindLauncher:
			err = checkLauncher(data, pins)
		case kindUpstreamELF:
			if err = artefact.CheckStaticPIE(bytes.NewReader(data)); err == nil {
				err = checkPin(data, upstream[e.path])
			}
		case kindUpstreamData:
			err = checkPin(data, upstream[e.path])
		default:
			if bytes.HasPrefix(data, []byte("\x7fELF")) {
				err = fmt.Errorf("%w: it is a program", ErrContent)
			}
		}
		if err != nil {
			return fmt.Errorf("%s: %w", e.path, err)
		}
	}
	return checkHelperPin(files[helperPath], files[launcherPath])
}

// checkPin requires data to be the pinned upstream file.
func checkPin(data []byte, u Upstream) error {
	if got := hexSum(data); got != u.SHA256 {
		return fmt.Errorf("%w: it is %s, the pin is %s", ErrDigest, got, u.SHA256)
	}
	return nil
}

// Extract writes the bundle's Go programs into dir, which must exist, for a
// check that needs files. They are not executable, and an existing file is
// never replaced.
func (b *Bundle) Extract(dir string) error {
	for _, p := range []string{agentPath, helperPath} {
		name := filepath.Join(dir, path.Base(p))
		f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) // #nosec G304 -- a fixed name in the directory the caller made
		if err != nil {
			return err
		}
		_, werr := f.Write(b.files[p])
		if err := errors.Join(werr, f.Close()); err != nil {
			return fmt.Errorf("write %s: %w", name, err)
		}
	}
	return nil
}
