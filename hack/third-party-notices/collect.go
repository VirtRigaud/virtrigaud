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
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// File kinds recorded for a module.
const (
	KindLicense = "license"
	KindNotice  = "notice"
	KindPatents = "patents"
)

// legalFileRE matches the file names that carry licence, notice or patent
// text, case-insensitively: LICENSE, LICENCE, COPYING, COPYRIGHT, UNLICENSE,
// NOTICE and PATENTS, optionally followed by an extension or a suffix such as
// LICENSE-APACHE or LICENSE.md.
var legalFileRE = regexp.MustCompile(`(?i)^(licen[cs]e|copying|copyright|unlicense|notice|patents)([._-].*)?$`)

// Replacement is the module that a go.mod replace directive substitutes.
type Replacement struct {
	// Path is the replacement module path, or a directory for a local
	// replacement.
	Path string `json:"path"`
	// Version is the replacement version; empty for a local directory.
	Version string `json:"version,omitempty"`
}

// LegalFile is a licence, notice or patent file of a module.
type LegalFile struct {
	// Path is relative to the module root, with forward slashes.
	Path string `json:"path"`
	// Kind is KindLicense, KindNotice or KindPatents.
	Kind string `json:"kind"`
	// SHA256 is the hex digest of the file content.
	SHA256 string `json:"sha256"`
	// URL is where a non-Go component's file was taken from; empty for a
	// Go module, whose files come from the module cache.
	URL string `json:"url,omitempty"`

	content []byte
}

// Module is a third-party module compiled into a component.
type Module struct {
	// Path is the module path as required by go.mod.
	Path string `json:"path"`
	// Version is the required version.
	Version string `json:"version"`
	// Replace is set when a replace directive substitutes the module.
	Replace *Replacement `json:"replace,omitempty"`
	// Licenses are the reviewed SPDX identifiers (see licenses.json).
	Licenses []string `json:"licenses"`
	// Files are the licence, notice and patent files found from each used
	// package directory up to the module root.
	Files []LegalFile `json:"files"`
	// Platforms lists the build configurations that compile the module in.
	Platforms []string `json:"platforms"`

	dir     string
	pkgDirs map[string]bool
}

// key identifies a module version.
func (m *Module) key() string { return m.Path + "@" + m.Version }

// goListPackage is the subset of `go list -json` output used here.
type goListPackage struct {
	ImportPath string
	Dir        string
	Standard   bool
	Module     *goListModule
}

type goListModule struct {
	Path    string
	Version string
	Main    bool
	Dir     string
	Replace *goListModule
}

// Runner runs the go command. Tests replace it to control the environment.
type Runner struct {
	// Dir is the main module directory.
	Dir string
	// Env is added to the inherited environment of every go command.
	Env []string
}

func (r Runner) run(ctx context.Context, env []string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "go", args...)
	cmd.Dir = r.Dir
	cmd.Env = append(append(append([]string{}, os.Environ()...), r.Env...), env...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

// mainModulePath returns the path of the main module.
func (r Runner) mainModulePath(ctx context.Context) (string, error) {
	out, err := r.run(ctx, nil, "list", "-m", "-f", "{{.Path}}")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// StdLib describes the Go standard library and runtime compiled into every
// Go binary.
type StdLib struct {
	// GoVersion is the toolchain version, for example "go1.26.12".
	GoVersion string `json:"goVersion"`
	// Licenses is the SPDX identifier of the Go licence.
	Licenses []string `json:"licenses"`
	// Files are LICENSE and PATENTS from GOROOT.
	Files []LegalFile `json:"files"`
}

// stdlib reads the licence and patent grant of the toolchain in use.
func (r Runner) stdlib(ctx context.Context) (StdLib, error) {
	out, err := r.run(ctx, nil, "env", "GOROOT", "GOVERSION")
	if err != nil {
		return StdLib{}, err
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) != 2 {
		return StdLib{}, fmt.Errorf("go env GOROOT GOVERSION: unexpected output %q", out)
	}
	goroot, version := strings.TrimSpace(lines[0]), strings.TrimSpace(lines[1])
	s := StdLib{GoVersion: version, Licenses: []string{"BSD-3-Clause"}}
	for _, name := range []string{"LICENSE", "PATENTS"} {
		f, err := readLegalFile(goroot, name)
		if err != nil {
			return StdLib{}, fmt.Errorf("Go standard library: %w", err)
		}
		s.Files = append(s.Files, f)
	}
	return s, nil
}

// collect lists the third-party modules that the component's packages
// compile in for each of its platforms. Test-only dependencies are not
// listed because `go list -deps` without -test excludes them. Modules of
// the main module's own path tree (the root module and its sdk and proto
// submodules) are skipped.
func (r Runner) collect(ctx context.Context, c Component) ([]*Module, error) {
	self, err := r.mainModulePath(ctx)
	if err != nil {
		return nil, err
	}
	mods := map[string]*Module{}
	for _, p := range c.Platforms {
		env := []string{"GOOS=" + p.GOOS, "GOARCH=" + p.GOARCH, "CGO_ENABLED=" + p.CGO, "GOFLAGS=-mod=readonly"}
		args := []string{"list", "-deps", "-json=ImportPath,Dir,Standard,Module"}
		if len(c.Tags) > 0 {
			args = append(args, "-tags", strings.Join(c.Tags, ","))
		}
		args = append(args, c.Packages...)
		out, err := r.run(ctx, env, args...)
		if err != nil {
			return nil, fmt.Errorf("component %s, platform %s: %w", c.Name, p, err)
		}
		dec := json.NewDecoder(bytes.NewReader(out))
		for {
			var pkg goListPackage
			if err := dec.Decode(&pkg); errors.Is(err, io.EOF) {
				break
			} else if err != nil {
				return nil, fmt.Errorf("component %s: decode go list output: %w", c.Name, err)
			}
			if pkg.Standard || pkg.Module == nil {
				continue
			}
			gm := pkg.Module
			if gm.Main || gm.Path == self || strings.HasPrefix(gm.Path, self+"/") {
				continue
			}
			m := mods[gm.Path+"@"+gm.Version]
			if m == nil {
				m = &Module{Path: gm.Path, Version: gm.Version, dir: gm.Dir, pkgDirs: map[string]bool{}}
				if gm.Replace != nil {
					m.Replace = &Replacement{Path: gm.Replace.Path, Version: gm.Replace.Version}
					m.dir = gm.Replace.Dir
				}
				mods[m.key()] = m
			}
			if m.dir == "" {
				return nil, fmt.Errorf("module %s: not in the module cache; run go mod download", m.key())
			}
			m.pkgDirs[pkg.Dir] = true
			if !contains(m.Platforms, p.String()) {
				m.Platforms = append(m.Platforms, p.String())
			}
		}
	}
	list := make([]*Module, 0, len(mods))
	for _, m := range mods {
		if err := m.findLegalFiles(); err != nil {
			return nil, err
		}
		sort.Strings(m.Platforms)
		list = append(list, m)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].key() < list[j].key() })
	return list, nil
}

// findLegalFiles records every licence, notice and patent file in the
// directories from each used package up to the module root. Files from
// directories the build does not use are not recorded.
func (m *Module) findLegalFiles() error {
	root, err := filepath.Abs(m.dir)
	if err != nil {
		return err
	}
	seenDir := map[string]bool{}
	found := map[string]LegalFile{}
	for pkgDir := range m.pkgDirs {
		dir, err := filepath.Abs(pkgDir)
		if err != nil {
			return err
		}
		for {
			rel, err := filepath.Rel(root, dir)
			if err != nil || strings.HasPrefix(rel, "..") {
				return fmt.Errorf("module %s: package directory %s is outside the module", m.key(), pkgDir)
			}
			if !seenDir[dir] {
				seenDir[dir] = true
				entries, err := os.ReadDir(dir)
				if err != nil {
					return fmt.Errorf("module %s: %w", m.key(), err)
				}
				for _, e := range entries {
					if !e.Type().IsRegular() || !legalFileRE.MatchString(e.Name()) {
						continue
					}
					f, err := readLegalFile(root, filepath.ToSlash(filepath.Join(rel, e.Name())))
					if err != nil {
						return fmt.Errorf("module %s: %w", m.key(), err)
					}
					found[f.Path] = f
				}
			}
			if dir == root {
				break
			}
			dir = filepath.Dir(dir)
		}
	}
	m.Files = m.Files[:0]
	for _, f := range found {
		m.Files = append(m.Files, f)
	}
	sort.Slice(m.Files, func(i, j int) bool { return m.Files[i].Path < m.Files[j].Path })
	return nil
}

// hasKind reports whether the module has a file of the kind.
func (m *Module) hasKind(kind string) bool {
	for _, f := range m.Files {
		if f.Kind == kind {
			return true
		}
	}
	return false
}

// readLegalFile reads rel (slash-separated, relative to root) and classifies
// it by name.
func readLegalFile(root, rel string) (LegalFile, error) {
	b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel))) // #nosec G304 G703 -- a licence file under a module directory from go list, or a download directory named on the command line of this build tool
	if err != nil {
		return LegalFile{}, err
	}
	rel = strings.TrimPrefix(filepath.ToSlash(filepath.Clean(rel)), "./")
	sum := sha256.Sum256(b)
	return LegalFile{Path: rel, Kind: kindOf(filepath.Base(rel)), SHA256: hex.EncodeToString(sum[:]), content: b}, nil
}

func kindOf(name string) string {
	u := strings.ToUpper(name)
	switch {
	case strings.HasPrefix(u, "NOTICE"):
		return KindNotice
	case strings.HasPrefix(u, "PATENTS"):
		return KindPatents
	default:
		return KindLicense
	}
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}
