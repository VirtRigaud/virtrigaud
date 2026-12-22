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

package main

import (
	"fmt"
	"sort"
	"strings"
)

// Platform is one build configuration of a component: target OS and
// architecture and whether cgo is enabled, as the release builds it.
type Platform struct {
	// GOOS is the target operating system.
	GOOS string `json:"goos"`
	// GOARCH is the target architecture.
	GOARCH string `json:"goarch"`
	// CGO is "1" when the release build has cgo enabled, otherwise "0".
	CGO string `json:"cgo"`
}

// String returns the platform as "os/arch", with "+cgo" when cgo is enabled.
func (p Platform) String() string {
	s := p.GOOS + "/" + p.GOARCH
	if p.CGO == "1" {
		s += "+cgo"
	}
	return s
}

// ParsePlatform parses "os/arch" or "os/arch+cgo".
func ParsePlatform(s string) (Platform, error) {
	cgo := "0"
	if strings.HasSuffix(s, "+cgo") {
		cgo = "1"
		s = strings.TrimSuffix(s, "+cgo")
	}
	osName, arch, ok := strings.Cut(s, "/")
	if !ok || osName == "" || arch == "" {
		return Platform{}, fmt.Errorf("platform %q: want os/arch or os/arch+cgo", s)
	}
	return Platform{GOOS: osName, GOARCH: arch, CGO: cgo}, nil
}

// Component is a distributed artefact, or a group of standalone binaries
// published together, whose Go dependencies are attributed together.
type Component struct {
	// Name identifies the component, for example "manager" or "cli".
	Name string
	// Artefacts names what users receive: images or release files.
	Artefacts []string
	// Packages are the main packages compiled into the component.
	Packages []string
	// Platforms are the release build configurations.
	Platforms []Platform
	// Tags are the build tags the component is built with; empty for a
	// release component.
	Tags []string
}

var (
	imagePlatforms = []Platform{
		{GOOS: "linux", GOARCH: "amd64", CGO: "0"},
		{GOOS: "linux", GOARCH: "arm64", CGO: "0"},
	}
	// The release builds the CLI tools on an amd64 Linux runner without
	// setting CGO_ENABLED, so the native linux/amd64 build has cgo enabled
	// and the cross builds do not.
	cliPlatforms = []Platform{
		{GOOS: "linux", GOARCH: "amd64", CGO: "1"},
		{GOOS: "linux", GOARCH: "arm64", CGO: "0"},
		{GOOS: "darwin", GOARCH: "amd64", CGO: "0"},
		{GOOS: "darwin", GOARCH: "arm64", CGO: "0"},
		{GOOS: "windows", GOARCH: "amd64", CGO: "0"},
	}
)

// releaseComponents mirrors .github/workflows/release.yml: the four images
// built from this repository and the standalone CLI binaries. The kubectl
// image only repackages an upstream binary and is not listed.
func releaseComponents() []Component {
	return []Component{
		{
			Name:      "manager",
			Artefacts: []string{"image manager"},
			Packages:  []string{"./cmd/manager"},
			Platforms: imagePlatforms,
		},
		{
			Name:      "provider-libvirt",
			Artefacts: []string{"image provider-libvirt"},
			Packages:  []string{"./cmd/provider-libvirt"},
			Platforms: imagePlatforms,
		},
		{
			Name:      "provider-proxmox",
			Artefacts: []string{"image provider-proxmox"},
			Packages:  []string{"./cmd/provider-proxmox"},
			Platforms: imagePlatforms,
		},
		{
			Name:      "provider-vsphere",
			Artefacts: []string{"image provider-vsphere"},
			Packages:  []string{"./cmd/provider-vsphere"},
			Platforms: imagePlatforms,
		},
		{
			Name: "cli",
			Artefacts: []string{
				"release binaries vrtg-*", "release binaries vcts-*",
				"release binaries virtrigaud-loadgen-*", "release binaries vrtg-provider-*",
			},
			Packages:  []string{"./cmd/vrtg", "./cmd/vcts", "./cmd/virtrigaud-loadgen", "./cmd/vrtg-provider"},
			Platforms: cliPlatforms,
		},
	}
}

// devBuildTag is the build tag of the development builds
// (internal/devgate.BuildTag). Only the development components name it: no
// release component is built with it.
const devBuildTag = "virtrigaud_dev"

// Aggregate names that select a component set when no component is named.
const (
	// AggregateRelease is the union of the release components.
	AggregateRelease = "release"
	// AggregateDev is the union of the development components, with the
	// non-Go components of the host bundle.
	AggregateDev = "dev"
)

// devPlatforms are the build configurations of the development builds:
// hack/build-dev-preview.sh and hack/helper-nocgo.sh build linux/amd64
// only, without cgo.
var devPlatforms = []Platform{{GOOS: "linux", GOARCH: "amd64", CGO: "0"}}

// devComponents mirrors hack/build-dev-preview.sh (the programs it builds,
// each published as <program>-dev-linux-amd64 and, for the manager and the
// Cloud Hypervisor provider, as a development image) and the host bundle
// (the per-host agent and its privileged helper). They are development
// builds: never release artefacts.
func devComponents() []Component {
	tags := []string{devBuildTag}
	return []Component{
		{
			Name:      "manager-dev",
			Artefacts: []string{"dev file manager-dev-linux-amd64", "dev image virtrigaud-dev/manager"},
			Packages:  []string{"./cmd/manager"},
			Platforms: devPlatforms,
			Tags:      tags,
		},
		{
			Name:      "provider-cloudhypervisor-dev",
			Artefacts: []string{"dev file provider-cloudhypervisor-dev-linux-amd64", "dev image virtrigaud-dev/provider-cloudhypervisor"},
			Packages:  []string{"./cmd/provider-cloudhypervisor"},
			Platforms: devPlatforms,
			Tags:      tags,
		},
		{
			Name:      "cli-dev",
			Artefacts: []string{"dev file vrtg-dev-linux-amd64"},
			Packages:  []string{"./cmd/vrtg"},
			Platforms: devPlatforms,
			Tags:      tags,
		},
		{
			Name:      "authority-signer-dev",
			Artefacts: []string{"dev file vrtg-authority-signer-dev-linux-amd64"},
			Packages:  []string{"./cmd/vrtg-authority-signer"},
			Platforms: devPlatforms,
			Tags:      tags,
		},
		{
			Name:      "agent-dev",
			Artefacts: []string{"dev file vrtg-agent-dev-linux-amd64", "host bundle vrtg-agent", "host bundle vrtg-helper"},
			Packages:  []string{"./cmd/vrtg-agent", "./cmd/vrtg-helper"},
			Platforms: devPlatforms,
			Tags:      tags,
		},
	}
}

// allComponents returns the release and the development components.
func allComponents() []Component {
	return append(releaseComponents(), devComponents()...)
}

// defaultComponents returns the components an aggregate covers when no
// component is named: the development components for AggregateDev, the
// release components otherwise.
func defaultComponents(aggregate string) []Component {
	if aggregate == AggregateDev {
		return devComponents()
	}
	return releaseComponents()
}

// selectComponents returns the named components of all, in the given
// order, or defaults when names is empty. A platform list, when given,
// replaces the platforms of every selected component.
func selectComponents(all, defaults []Component, names, platforms []string) ([]Component, error) {
	var plats []Platform
	for _, s := range platforms {
		p, err := ParsePlatform(s)
		if err != nil {
			return nil, err
		}
		plats = append(plats, p)
	}
	byName := map[string]Component{}
	for _, c := range all {
		byName[c.Name] = c
	}
	var out []Component
	if len(names) == 0 {
		out = append(out, defaults...)
	}
	for _, n := range names {
		c, ok := byName[n]
		if !ok {
			known := make([]string, 0, len(byName))
			for k := range byName {
				known = append(known, k)
			}
			sort.Strings(known)
			return nil, fmt.Errorf("unknown component %q (known: %s)", n, strings.Join(known, ", "))
		}
		out = append(out, c)
	}
	if plats != nil {
		for i := range out {
			out[i].Platforms = plats
		}
	}
	return out, nil
}
