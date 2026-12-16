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

// selectComponents returns the named components, in the given order, or all
// of them when names is empty. A platform list, when given, replaces the
// release platforms of every selected component.
func selectComponents(all []Component, names, platforms []string) ([]Component, error) {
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
		out = append(out, all...)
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
