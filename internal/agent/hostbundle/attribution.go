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
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/projectbeskar/virtrigaud/internal/agent/launcher/profile"
)

// hostRecord is the reviewed record of the bundle's non-Go components.
const hostRecord = "hack/third-party-notices/host-components.json"

// Upstream is one pinned upstream file.
type Upstream struct {
	// Version is the upstream version.
	Version string
	// URL is where it is downloaded from.
	URL string
	// SHA256 is its digest in hex.
	SHA256 string
}

// Pins are the upstream files the bundle contains or is built from.
type Pins struct {
	// Hypervisor is the static Cloud Hypervisor release binary.
	Hypervisor Upstream
	// Firmware is the Cloud Hypervisor firmware.
	Firmware Upstream
	// Musl is the C library the launcher is linked with.
	Musl Upstream
}

// byPath are the pins of the upstream files a bundle can hold.
func (p Pins) byPath() map[string]Upstream {
	return map[string]Upstream{hypervisorPath: p.Hypervisor, firmwarePath: p.Firmware}
}

// attributed is one non-Go component of an attribution inventory.
type attributed struct {
	Name      string   `json:"name"`
	Version   string   `json:"version"`
	Artefacts []string `json:"artefacts"`
	Licenses  []string `json:"licenses"`
	Upstream  string   `json:"upstream"`
	SHA256    string   `json:"sha256"`
}

// attribution is the part of third-party-components.json (and of the record
// it is generated from) read here.
type attribution struct {
	Artefacts  []string     `json:"artefacts"`
	Components []attributed `json:"components"`
	Excluded   []struct {
		Name string `json:"name"`
	} `json:"excluded"`
}

// ErrAttribution means a file the attribution does not cover.
var ErrAttribution = errors.New("not covered by the third-party attribution")

// LoadPins reads the pins from the reviewed component record under repo and
// requires the Cloud Hypervisor and firmware ones to be those the launcher's
// profile compiles in.
func LoadPins(repo string) (Pins, error) {
	b, err := os.ReadFile(filepath.Join(repo, hostRecord)) // #nosec G304 -- a file of the source tree this build tool runs in
	if err != nil {
		return Pins{}, fmt.Errorf("read the component record: %w", err)
	}
	var rec attribution
	if err := json.Unmarshal(b, &rec); err != nil {
		return Pins{}, fmt.Errorf("parse %s: %w", hostRecord, err)
	}
	// get returns a component of the record; version and sha, when not
	// empty, are the ones it must have.
	get := func(name, version, sha string) (Upstream, error) {
		i := slices.IndexFunc(rec.Components, func(c attributed) bool { return c.Name == name })
		if i < 0 {
			return Upstream{}, fmt.Errorf("%s has no %s", hostRecord, name)
		}
		c := rec.Components[i]
		if (version != "" && c.Version != version) || (sha != "" && c.SHA256 != sha) {
			return Upstream{}, fmt.Errorf("%s: %s %s (sha256 %s) is not the pinned %s (%s)", hostRecord, name, c.Version, c.SHA256, version, sha)
		}
		if !sha256RE.MatchString(c.SHA256) || !strings.HasPrefix(c.Upstream, "https://") {
			return Upstream{}, fmt.Errorf("%s: %s has no digest or download URL", hostRecord, name)
		}
		return Upstream{Version: c.Version, URL: c.Upstream, SHA256: c.SHA256}, nil
	}
	var p Pins
	if p.Hypervisor, err = get("cloud-hypervisor", profile.CloudHypervisorVersion, profile.CloudHypervisorReleaseSHA256); err != nil {
		return Pins{}, err
	}
	if p.Firmware, err = get("cloud-hypervisor-firmware", profile.CloudHypervisorFirmwareVersion, profile.CloudHypervisorFirmwareSHA256); err != nil {
		return Pins{}, err
	}
	if p.Musl, err = get("musl", "", ""); err != nil {
		return Pins{}, err
	}
	return p, nil
}

// LoadGoVersion reads the Go version that go.mod under repo requires, without
// "go".
func LoadGoVersion(repo string) (string, error) {
	b, err := os.ReadFile(filepath.Join(repo, "go.mod")) // #nosec G304 -- a file of the source tree this build tool runs in
	if err != nil {
		return "", fmt.Errorf("read the Go version: %w", err)
	}
	for _, l := range strings.Split(string(b), "\n") {
		if f := strings.Fields(l); len(f) == 2 && f[0] == "go" && goRE.MatchString("go"+f[1]) {
			return f[1], nil
		}
	}
	return "", errors.New("go.mod has no go line")
}

// checkCoverage requires the attribution to name every file of the bundle
// that is not the project's own text: each Go program as an artefact (its
// modules are checked against the same inventory by third-party-notices
// check-binary), the launcher and each upstream file by a component that
// names their path and, for an upstream file, has its digest. qemu-img must
// be listed as excluded.
func checkCoverage(form Form, files contents) error {
	var inv attribution
	if err := json.Unmarshal(files[inventoryPath], &inv); err != nil {
		return fmt.Errorf("parse %s: %w", inventoryPath, err)
	}
	covers := func(p, sha string) bool {
		return slices.ContainsFunc(inv.Components, func(c attributed) bool {
			return len(c.Licenses) > 0 && (sha == "" || c.SHA256 == sha) && slices.ContainsFunc(c.Artefacts, func(a string) bool {
				rest, ok := strings.CutPrefix(a, "host bundle /"+p)
				return ok && (rest == "" || rest[0] == ' ')
			})
		})
	}
	for _, e := range layout(form) {
		ok := false
		switch e.kind {
		case kindDir, kindManifest, kindRepo, kindNotices, kindBuildInfo, kindSums:
			ok = true // the project's own text, or generated from it
		case kindGo:
			ok = slices.Contains(inv.Artefacts, "host bundle "+path.Base(e.path))
		case kindLauncher:
			ok = covers(e.path, "")
		case kindUpstreamELF, kindUpstreamData:
			ok = covers(e.path, hexSum(files[e.path]))
		}
		if !ok {
			return fmt.Errorf("%w: %s", ErrAttribution, e.path)
		}
	}
	for _, x := range inv.Excluded {
		if x.Name == "qemu-img" {
			return nil
		}
	}
	return fmt.Errorf("%w: the inventory does not list qemu-img as excluded", ErrAttribution)
}
