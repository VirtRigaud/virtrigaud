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
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Cargo package sources recorded in a Cargo.lock.
const (
	// cratesIOSource is the source of a package from crates.io.
	cratesIOSource = "registry+https://github.com/rust-lang/crates.io-index"
	// gitSourcePrefix starts the source of a package taken from a git
	// repository at a commit.
	gitSourcePrefix = "git+"
	// crateDownload is the crates.io download URL of a package, by name and
	// version; Cargo.lock pins the SHA-256 of the file.
	crateDownload = "https://static.crates.io/crates/%s/%s-%s.crate"
	// crateListVer is the format version of a crate list.
	crateListVer = 1
	// maxLegalFile bounds a licence file read from a crate archive.
	maxLegalFile = 1 << 20
	// maxLegalFiles bounds the files read from one crate archive.
	maxLegalFiles = 64
)

// CargoPackage is one [[package]] entry of a Cargo.lock.
type CargoPackage struct {
	// Name is the package name.
	Name string
	// Version is the package version.
	Version string
	// Source is empty for a member of the locked workspace.
	Source string
	// Checksum is the SHA-256 of the crates.io archive; empty otherwise.
	Checksum string
}

// key identifies a package version.
func (p CargoPackage) key() string { return p.Name + "@" + p.Version }

// archiveName is the file name of the package's crates.io archive.
func (p CargoPackage) archiveName() string { return p.Name + "-" + p.Version + ".crate" }

var (
	lockKeyRE  = regexp.MustCompile(`^([a-z]+) = (".*")$`)
	sha256Hex  = regexp.MustCompile(`^[0-9a-f]{64}$`)
	crateNamRE = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	versionRE  = regexp.MustCompile(`^[0-9A-Za-z.+-]+$`)
	// authorsRE matches an AUTHORS file, which some packages use for their
	// copyright and licence statement.
	authorsRE = regexp.MustCompile(`(?i)^authors([._-].*)?$`)
)

// parseCargoLock reads the packages of a Cargo.lock (format version 3 or
// 4). Only the name, version, source and checksum of each package are
// read; dependency lists are skipped. The packages are returned sorted by
// name and version.
func parseCargoLock(r io.Reader) ([]CargoPackage, error) {
	var out []CargoPackage
	var cur *CargoPackage
	inArray := false
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	line := 0
	flush := func() error {
		if cur == nil {
			return nil
		}
		if !crateNamRE.MatchString(cur.Name) || !versionRE.MatchString(cur.Version) {
			return fmt.Errorf("Cargo.lock: package %q version %q is not a valid name and version", cur.Name, cur.Version)
		}
		if cur.Source == cratesIOSource && !sha256Hex.MatchString(cur.Checksum) {
			return fmt.Errorf("Cargo.lock: crates.io package %s has no SHA-256 checksum", cur.key())
		}
		out = append(out, *cur)
		cur = nil
		return nil
	}
	for sc.Scan() {
		line++
		l := strings.TrimSpace(sc.Text())
		switch {
		case inArray:
			if l == "]" {
				inArray = false
			}
			continue
		case l == "" || strings.HasPrefix(l, "#"):
			continue
		case l == "[[package]]":
			if err := flush(); err != nil {
				return nil, err
			}
			cur = &CargoPackage{}
			continue
		case strings.HasPrefix(l, "["):
			// [metadata] (format 1) or any other table ends the package.
			if err := flush(); err != nil {
				return nil, err
			}
			continue
		case strings.HasSuffix(l, "= ["):
			inArray = true
			continue
		}
		m := lockKeyRE.FindStringSubmatch(l)
		if m == nil {
			if cur == nil && strings.HasPrefix(l, "version = ") {
				continue
			}
			if cur != nil && strings.HasSuffix(l, "]") && strings.Contains(l, "= [") {
				continue // a one-line array
			}
			return nil, fmt.Errorf("Cargo.lock line %d: unexpected %q", line, l)
		}
		if cur == nil {
			continue
		}
		v, err := strconv.Unquote(m[2])
		if err != nil {
			return nil, fmt.Errorf("Cargo.lock line %d: %w", line, err)
		}
		switch m[1] {
		case "name":
			cur.Name = v
		case "version":
			cur.Version = v
		case "source":
			cur.Source = v
		case "checksum":
			cur.Checksum = v
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if inArray {
		return nil, errors.New("Cargo.lock: unterminated array")
	}
	if err := flush(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, errors.New("Cargo.lock: no packages")
	}
	sort.Slice(out, func(i, j int) bool { return out[i].key() < out[j].key() })
	return out, nil
}

// CrateList is the attribution of the Rust packages of a Cargo.lock, as
// written by `third-party-notices crates` (for example
// cloud-hypervisor-crates.json).
type CrateList struct {
	// Schema is the format version of this file.
	Schema int `json:"schema"`
	// Lock names the Cargo.lock the list was generated from.
	Lock LockRef `json:"lock"`
	// Workspace are the members of the locked workspace: the upstream
	// project's own packages, under the project's licence.
	Workspace []string `json:"workspace"`
	// Crates are the third-party packages, sorted by name and version.
	Crates []*Crate `json:"crates"`
}

// LockRef identifies a Cargo.lock by where it was taken from and its digest.
type LockRef struct {
	// URL is where the Cargo.lock was downloaded from.
	URL string `json:"url"`
	// SHA256 is the hex digest of the Cargo.lock.
	SHA256 string `json:"sha256"`
}

// Crate is one third-party Rust package of a Cargo.lock.
type Crate struct {
	// Name is the package name.
	Name string `json:"name"`
	// Version is the package version.
	Version string `json:"version"`
	// Source is the Cargo.lock source: crates.io or a git commit.
	Source string `json:"source"`
	// Checksum is the SHA-256 of the crates.io archive, from Cargo.lock.
	Checksum string `json:"checksum,omitempty"`
	// License is the licence expression the package declares in its
	// Cargo.toml.
	License string `json:"license"`
	// Files are the licence and notice files of the package, whose texts
	// are stored by digest in the texts directory.
	Files []LegalFile `json:"files"`
	// Repository is set when the published package ships no licence file:
	// the files under repository/ were taken from the package's upstream
	// repository at this URL (a directory at a commit).
	Repository string `json:"repository,omitempty"`
}

// key identifies a crate version.
func (c *Crate) key() string { return c.Name + "@" + c.Version }

// crateFromArchive reads the declared licence and the licence and notice
// files of a .crate archive (a gzip-compressed tar of NAME-VERSION/...).
// Legal files are those at the package root whose name matches
// legalFileRE, files directly under a LICENSES/ directory at the root, and
// the file the manifest names as license-file.
func crateFromArchive(archive []byte, p CargoPackage) (*Crate, error) {
	prefix := p.Name + "-" + p.Version + "/"
	manifests, err := tarFiles(archive, prefix, func(rel string) bool { return rel == "Cargo.toml" })
	if err != nil {
		return nil, fmt.Errorf("%s: %w", p.archiveName(), err)
	}
	manifest, ok := manifests["Cargo.toml"]
	if !ok {
		return nil, fmt.Errorf("%s: no Cargo.toml", p.archiveName())
	}
	lic, licFile := manifestLicense(manifest)
	if licFile != "" {
		licFile = path.Clean(licFile)
	}
	files, err := tarFiles(archive, prefix, func(rel string) bool { return isCrateLegalPath(rel) || rel == licFile })
	if err != nil {
		return nil, fmt.Errorf("%s: %w", p.archiveName(), err)
	}
	c := &Crate{Name: p.Name, Version: p.Version, Source: p.Source, Checksum: p.Checksum, License: lic, Files: []LegalFile{}}
	for rel, b := range files {
		sum := sha256.Sum256(b)
		c.Files = append(c.Files, LegalFile{Path: rel, Kind: crateKind(path.Base(rel)), SHA256: hex.EncodeToString(sum[:]), content: b})
	}
	sort.Slice(c.Files, func(i, j int) bool { return c.Files[i].Path < c.Files[j].Path })
	return c, nil
}

// tarFiles returns the regular files under prefix of a gzip-compressed tar
// archive that want selects, by path relative to prefix.
func tarFiles(archive []byte, prefix string, want func(rel string) bool) (map[string][]byte, error) {
	zr, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		return nil, err
	}
	defer func() { _ = zr.Close() }()
	tr := tar.NewReader(zr)
	out := map[string][]byte{}
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		if h.Typeflag != tar.TypeReg {
			continue
		}
		rel, ok := strings.CutPrefix(path.Clean(h.Name), prefix)
		if !ok || rel == "" || strings.HasPrefix(rel, "../") || !want(rel) {
			continue
		}
		if h.Size > maxLegalFile {
			return nil, fmt.Errorf("%s is larger than %d bytes", rel, maxLegalFile)
		}
		b, err := io.ReadAll(io.LimitReader(tr, maxLegalFile))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", rel, err)
		}
		out[rel] = b
		if len(out) > maxLegalFiles {
			return nil, fmt.Errorf("more than %d legal files", maxLegalFiles)
		}
	}
}

// crateKind classifies a crate's legal file by name. AUTHORS and
// COPYRIGHT files are notices: they name copyright holders or state the
// licence, but are not a licence text.
func crateKind(name string) string {
	u := strings.ToUpper(name)
	if strings.HasPrefix(u, "AUTHORS") || strings.HasPrefix(u, "COPYRIGHT") {
		return KindNotice
	}
	return kindOf(name)
}

// isCrateLegalPath reports whether rel (relative to the package root) is a
// licence or notice file the attribution copies.
func isCrateLegalPath(rel string) bool {
	dir, base := path.Split(rel)
	switch dir {
	case "":
		return legalFileRE.MatchString(base) || authorsRE.MatchString(base)
	case "LICENSES/", "licenses/":
		return true
	}
	return false
}

// manifestLicense returns the license and license-file values of the
// [package] table of a Cargo.toml as crates.io normalises it.
func manifestLicense(b []byte) (license, licenseFile string) {
	inPackage := false
	for _, l := range strings.Split(string(b), "\n") {
		l = strings.TrimSpace(l)
		if strings.HasPrefix(l, "[") {
			inPackage = l == "[package]"
			continue
		}
		if !inPackage {
			continue
		}
		k, v, ok := strings.Cut(l, "=")
		if !ok {
			continue
		}
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if s, err := tomlString(v); err == nil {
			switch k {
			case "license":
				license = s
			case "license-file":
				licenseFile = s
			}
		}
	}
	return license, licenseFile
}

// tomlString decodes a TOML basic ("...") or literal ('...') string.
func tomlString(v string) (string, error) {
	switch {
	case len(v) >= 2 && v[0] == '"' && v[len(v)-1] == '"':
		return strconv.Unquote(v)
	case len(v) >= 2 && v[0] == '\'' && v[len(v)-1] == '\'':
		return v[1 : len(v)-1], nil
	}
	return "", fmt.Errorf("not a TOML string: %s", v)
}

// buildCrateList attributes every package of a Cargo.lock. Registry
// archives are read from crateDir/NAME-VERSION.crate and must match the
// Cargo.lock checksum. A git package's files are read from
// crateDir/NAME-VERSION/ (its Cargo.toml and licence files, downloaded at
// the locked commit). Workspace members are listed by name only.
func buildCrateList(pkgs []CargoPackage, crateDir string, lock LockRef) (*CrateList, error) {
	list := &CrateList{Schema: crateListVer, Lock: lock}
	for _, p := range pkgs {
		switch {
		case p.Source == "":
			list.Workspace = append(list.Workspace, p.Name)
		case p.Source == cratesIOSource:
			c, err := readCrateArchive(filepath.Join(crateDir, p.archiveName()), p)
			if err != nil {
				return nil, err
			}
			if err := c.addRepositoryFiles(filepath.Join(crateDir, p.Name+"-"+p.Version+repositorySuffix)); err != nil {
				return nil, err
			}
			list.Crates = append(list.Crates, c)
		case strings.HasPrefix(p.Source, gitSourcePrefix):
			c, err := readGitPackage(filepath.Join(crateDir, p.Name+"-"+p.Version), p)
			if err != nil {
				return nil, err
			}
			list.Crates = append(list.Crates, c)
		default:
			return nil, fmt.Errorf("package %s: unsupported source %q", p.key(), p.Source)
		}
	}
	sort.Strings(list.Workspace)
	return list, nil
}

// repositorySuffix names the directory of the licence files taken from a
// package's upstream repository (NAME-VERSION.repository/), with the
// repository URL in its sourceFile.
const (
	repositorySuffix = ".repository"
	sourceFile       = "SOURCE"
)

// addRepositoryFiles adds the licence files of dir, when it exists, under
// repository/. It refuses them for a package that ships its own.
func (c *Crate) addRepositoryFiles(dir string) error {
	src, err := os.ReadFile(filepath.Join(dir, sourceFile)) // #nosec G304 G703 -- the download directory named on the command line of this build tool
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if len(c.Files) != 0 {
		return fmt.Errorf("package %s ships licence files; remove its repository files", c.key())
	}
	c.Repository = strings.TrimSpace(string(src))
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if !e.Type().IsRegular() || !legalFileRE.MatchString(e.Name()) {
			continue
		}
		f, err := readLegalFile(dir, e.Name())
		if err != nil {
			return fmt.Errorf("package %s: %w", c.key(), err)
		}
		f.Path = "repository/" + f.Path
		f.Kind = crateKind(e.Name())
		c.Files = append(c.Files, f)
	}
	if len(c.Files) == 0 {
		return fmt.Errorf("package %s: %s has no licence file", c.key(), dir)
	}
	sort.Slice(c.Files, func(i, j int) bool { return c.Files[i].Path < c.Files[j].Path })
	return nil
}

// readCrateArchive checks a downloaded .crate against its Cargo.lock
// checksum and reads it.
func readCrateArchive(file string, p CargoPackage) (*Crate, error) {
	b, err := os.ReadFile(file) // #nosec G304 G703 -- a crate archive in the download directory named on the command line of this build tool
	if err != nil {
		return nil, fmt.Errorf("package %s: %w", p.key(), err)
	}
	sum := sha256.Sum256(b)
	if got := hex.EncodeToString(sum[:]); got != p.Checksum {
		return nil, fmt.Errorf("package %s: %s has SHA-256 %s, Cargo.lock pins %s", p.key(), file, got, p.Checksum)
	}
	return crateFromArchive(b, p)
}

// readGitPackage reads the Cargo.toml and licence files of a git package
// from a directory.
func readGitPackage(dir string, p CargoPackage) (*Crate, error) {
	manifest, err := os.ReadFile(filepath.Join(dir, "Cargo.toml")) // #nosec G304 G703 -- the download directory named on the command line of this build tool
	if err != nil {
		return nil, fmt.Errorf("package %s (git): %w", p.key(), err)
	}
	lic, _ := manifestLicense(manifest)
	c := &Crate{Name: p.Name, Version: p.Version, Source: p.Source, License: lic, Files: []LegalFile{}}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if !e.Type().IsRegular() || !legalFileRE.MatchString(e.Name()) {
			continue
		}
		f, err := readLegalFile(dir, e.Name())
		if err != nil {
			return nil, fmt.Errorf("package %s (git): %w", p.key(), err)
		}
		f.Kind = crateKind(e.Name())
		c.Files = append(c.Files, f)
	}
	sort.Slice(c.Files, func(i, j int) bool { return c.Files[i].Path < c.Files[j].Path })
	return c, nil
}

// writeCrateList writes the list as JSON and every licence text, by
// digest, to textsDir.
func writeCrateList(list *CrateList, out, textsDir string) error {
	if err := os.MkdirAll(textsDir, 0o755); err != nil { // #nosec G301 G703 -- committed, public licence texts in the repository, at the path named on the command line
		return err
	}
	for _, c := range list.Crates {
		for _, f := range c.Files {
			if err := writeText(textsDir, f); err != nil {
				return err
			}
		}
	}
	b, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(out, append(b, '\n'), 0o644) // #nosec G306 G703 -- a committed, public data file at a path the maintainer names
}

// writeText stores a legal file's content as textsDir/<sha256>.
func writeText(textsDir string, f LegalFile) error {
	p := filepath.Join(textsDir, f.SHA256)
	if b, err := os.ReadFile(p); err == nil { // #nosec G304 G703 -- a content-addressed text in the texts directory named on the command line
		if bytes.Equal(b, f.content) {
			return nil
		}
		return fmt.Errorf("%s exists with other content", p)
	}
	return os.WriteFile(p, f.content, 0o644) // #nosec G306 G703 -- committed, public licence texts, in the texts directory named on the command line
}

// crateFetchList prints, per crates.io package, the download URL, the
// pinned SHA-256 and the archive name (for hack/fetch-pinned.sh), and per
// git package its source.
func crateFetchList(pkgs []CargoPackage, w io.Writer) error {
	for _, p := range pkgs {
		switch {
		case p.Source == cratesIOSource:
			if _, err := fmt.Fprintf(w, "crate %s %s %s\n", fmt.Sprintf(crateDownload, p.Name, p.Name, p.Version), p.Checksum, p.archiveName()); err != nil {
				return err
			}
		case strings.HasPrefix(p.Source, gitSourcePrefix):
			if _, err := fmt.Fprintf(w, "git %s %s %s\n", p.Name, p.Version, p.Source); err != nil {
				return err
			}
		}
	}
	return nil
}
