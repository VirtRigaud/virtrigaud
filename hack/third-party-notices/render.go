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
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Output file names, the same in images and release assets.
const (
	NoticesFile   = "THIRD_PARTY_NOTICES"
	InventoryFile = "third-party-components.json"
	ProjectFile   = "LICENSE"
	inventoryVer  = 1
	ruleHeavy     = "================================================================================"
	ruleLight     = "--------------------------------------------------------------------------------"
)

// Inventory is the machine-readable attribution of one component
// (third-party-components.json).
type Inventory struct {
	// Schema is the format version of this file.
	Schema int `json:"schema"`
	// Component is the attributed component.
	Component string `json:"component"`
	// Artefacts are the published artefacts the component covers.
	Artefacts []string `json:"artefacts"`
	// Platforms are the build configurations covered.
	Platforms []string `json:"platforms"`
	// StandardLibrary is the Go standard library and runtime.
	StandardLibrary StdLib `json:"standardLibrary"`
	// Modules are the third-party Go modules, sorted by path and version.
	Modules []*Module `json:"modules"`
}

// newInventory builds the inventory of a component.
func newInventory(c Component, std StdLib, mods []*Module) *Inventory {
	plats := make([]string, 0, len(c.Platforms))
	for _, p := range c.Platforms {
		plats = append(plats, p.String())
	}
	sort.Strings(plats)
	return &Inventory{Schema: inventoryVer, Component: c.Name, Artefacts: c.Artefacts, Platforms: plats, StandardLibrary: std, Modules: mods}
}

// mergeInventories combines components into one inventory named name. A
// module's platforms are prefixed with the component that compiles it in.
func mergeInventories(name string, invs []*Inventory) *Inventory {
	out := &Inventory{Schema: inventoryVer, Component: name}
	byKey := map[string]*Module{}
	for _, inv := range invs {
		out.Artefacts = append(out.Artefacts, inv.Artefacts...)
		for _, p := range inv.Platforms {
			out.Platforms = append(out.Platforms, inv.Component+":"+p)
		}
		out.StandardLibrary = inv.StandardLibrary
		for _, m := range inv.Modules {
			cp := byKey[m.key()]
			if cp == nil {
				dup := *m
				dup.Platforms = nil
				cp = &dup
				byKey[m.key()] = cp
				out.Modules = append(out.Modules, cp)
			}
			for _, p := range m.Platforms {
				cp.Platforms = append(cp.Platforms, inv.Component+":"+p)
			}
		}
	}
	sort.Strings(out.Artefacts)
	sort.Strings(out.Platforms)
	for _, m := range out.Modules {
		sort.Strings(m.Platforms)
	}
	sort.Slice(out.Modules, func(i, j int) bool { return out.Modules[i].key() < out.Modules[j].key() })
	return out
}

// jsonBytes returns the inventory as indented JSON with a final newline.
func (inv *Inventory) jsonBytes() ([]byte, error) {
	b, err := json.MarshalIndent(inv, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

// noticesBytes renders THIRD_PARTY_NOTICES: an index of the modules, every
// distinct licence and patent text with the modules it belongs to, and
// every NOTICE file verbatim, per module. Licence texts are shared only
// when they are byte-identical; NOTICE files are never merged.
func (inv *Inventory) noticesBytes() []byte {
	var b bytes.Buffer
	w := func(format string, a ...any) { fmt.Fprintf(&b, format, a...) }

	w("Third-party software notices: VirtRigaud %s\n\n", inv.Component)
	w("This file covers: %s.\n", strings.Join(inv.Artefacts, ", "))
	w("Build configurations: %s.\n\n", strings.Join(inv.Platforms, ", "))
	w("VirtRigaud is licensed under the Apache License, Version 2.0. The\n")
	w("artefacts above also contain the third-party Go modules listed below, each\n")
	w("under its own licence. This file reproduces the licence, notice and patent\n")
	w("files those modules ship, as found in the module sources used for the\n")
	w("build. Licence identifiers are the project's review of those files; the\n")
	w("reproduced texts are authoritative.\n\n")

	w("%s\nModules\n%s\n\n", ruleHeavy, ruleHeavy)
	w("Go standard library and runtime %s (%s)\n", inv.StandardLibrary.GoVersion, strings.Join(inv.StandardLibrary.Licenses, ", "))
	for _, m := range inv.Modules {
		w("%s %s (%s)\n", m.Path, m.Version, strings.Join(m.Licenses, ", "))
		if m.Replace != nil {
			w("    replaced by %s %s\n", m.Replace.Path, m.Replace.Version)
		}
		if len(m.Platforms) != len(inv.Platforms) {
			w("    only in: %s\n", strings.Join(m.Platforms, ", "))
		}
	}
	w("\n")

	type text struct {
		content []byte
		owners  []string
	}
	var texts []*text
	byHash := map[string]*text{}
	add := func(owner string, f LegalFile) {
		t := byHash[f.SHA256]
		if t == nil {
			t = &text{content: f.content}
			byHash[f.SHA256] = t
			texts = append(texts, t)
		}
		t.owners = append(t.owners, owner+": "+f.Path)
	}
	for _, f := range inv.StandardLibrary.Files {
		add("Go standard library "+inv.StandardLibrary.GoVersion, f)
	}
	for _, m := range inv.Modules {
		for _, f := range m.Files {
			if f.Kind != KindNotice {
				add(m.key(), f)
			}
		}
	}

	w("%s\nLicence and patent texts\n%s\n", ruleHeavy, ruleHeavy)
	for _, t := range texts {
		w("\n%s\n", ruleLight)
		for _, o := range t.owners {
			w("%s\n", o)
		}
		w("%s\n\n", ruleLight)
		b.Write(t.content)
		if len(t.content) > 0 && t.content[len(t.content)-1] != '\n' {
			b.WriteByte('\n')
		}
	}

	w("\n%s\nNOTICE files\n%s\n", ruleHeavy, ruleHeavy)
	notices := 0
	for _, m := range inv.Modules {
		for _, f := range m.Files {
			if f.Kind != KindNotice {
				continue
			}
			notices++
			w("\n%s\n%s: %s\n%s\n\n", ruleLight, m.key(), f.Path, ruleLight)
			b.Write(f.content)
			if len(f.content) > 0 && f.content[len(f.content)-1] != '\n' {
				b.WriteByte('\n')
			}
		}
	}
	if notices == 0 {
		w("\nNone of the modules above ships a NOTICE file.\n")
	}
	return b.Bytes()
}

// write stores the notices, the inventory and the project licence in dir.
func (inv *Inventory) write(dir string, projectLicense []byte) error {
	if err := os.MkdirAll(dir, 0o755); err != nil { // #nosec G301 G703 -- public licence notices shipped in images that run as a non-root user, so they must stay readable; dir is the output directory named on the command line
		return err
	}
	j, err := inv.jsonBytes()
	if err != nil {
		return err
	}
	files := map[string][]byte{NoticesFile: inv.noticesBytes(), InventoryFile: j, ProjectFile: projectLicense}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), content, 0o644); err != nil { // #nosec G306 G703 -- public licence notices, readable by the images' non-root user; fixed file names under the output directory named on the command line
			return err
		}
	}
	return nil
}
