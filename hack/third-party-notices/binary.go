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
	"debug/buildinfo"
	"encoding/json"
	"fmt"
	"os"
	"strings"
)

// develVersion is the version build information gives a module built from
// a local directory.
const develVersion = "(devel)"

// readInventory loads a third-party-components.json file.
func readInventory(path string) (*Inventory, error) {
	b, err := os.ReadFile(path) // #nosec G304 G703 -- reads the inventory file named on the command line of this build tool
	if err != nil {
		return nil, err
	}
	var inv Inventory
	if err := json.Unmarshal(b, &inv); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if inv.Schema != inventoryVer {
		return nil, fmt.Errorf("%s: schema %d, want %d", path, inv.Schema, inventoryVer)
	}
	return &inv, nil
}

// platformOf returns the build configuration recorded in a Go binary.
func platformOf(path string) (Platform, error) {
	bi, err := buildinfo.ReadFile(path)
	if err != nil {
		return Platform{}, fmt.Errorf("read build information of %s: %w", path, err)
	}
	p := Platform{CGO: "0"}
	for _, s := range bi.Settings {
		switch s.Key {
		case "GOOS":
			p.GOOS = s.Value
		case "GOARCH":
			p.GOARCH = s.Value
		case "CGO_ENABLED":
			p.CGO = s.Value
		}
	}
	if p.GOOS == "" || p.GOARCH == "" {
		return Platform{}, fmt.Errorf("%s: build information has no GOOS/GOARCH", path)
	}
	return p, nil
}

// checkBinary compares the modules recorded in a Go binary's build
// information with an inventory. Every third-party module the binary
// contains must be attributed in the inventory at the same version (and the
// same replacement). Modules under self (the project's own module tree)
// are skipped. It returns one problem per unattributed module.
func checkBinary(path string, inv *Inventory, self string) ([]string, error) {
	bi, err := buildinfo.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read build information of %s: %w", path, err)
	}
	if bi.Main.Path != "" && bi.Main.Path != self && !strings.HasPrefix(bi.Main.Path, self+"/") {
		return nil, fmt.Errorf("%s: main module %s is not %s", path, bi.Main.Path, self)
	}
	have := map[string]*Module{}
	for _, m := range inv.Modules {
		have[m.key()] = m
	}
	var problems []string
	for _, d := range bi.Deps {
		if d.Path == self || strings.HasPrefix(d.Path, self+"/") {
			continue
		}
		m := have[d.Path+"@"+d.Version]
		var replVersion string
		if d.Replace != nil {
			replVersion = d.Replace.Version
			if replVersion == develVersion {
				// Build information records a local directory replacement
				// with the version "(devel)"; go list reports none.
				replVersion = ""
			}
		}
		switch {
		case m == nil:
			problems = append(problems, fmt.Sprintf("%s: module %s %s is compiled in but not attributed in %s", path, d.Path, d.Version, inv.Component))
		case (d.Replace == nil) != (m.Replace == nil):
			problems = append(problems, fmt.Sprintf("%s: module %s %s replacement differs from the inventory", path, d.Path, d.Version))
		case d.Replace != nil && (d.Replace.Path != m.Replace.Path || replVersion != m.Replace.Version):
			problems = append(problems, fmt.Sprintf("%s: module %s %s is replaced by %s %s, the inventory says %s %s",
				path, d.Path, d.Version, d.Replace.Path, replVersion, m.Replace.Path, m.Replace.Version))
		}
	}
	return problems, nil
}
