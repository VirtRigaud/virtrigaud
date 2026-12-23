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
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

var updateGolden = flag.Bool("update", false, "rewrite testdata/dev-aggregate.golden")

// repoFile reads a file relative to the repository root.
func repoFile(t *testing.T, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", filepath.FromSlash(rel)))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func shellVar(t *testing.T, text, name string) string {
	t.Helper()
	m := regexp.MustCompile(`(?m)^` + name + `="?([^"\n]*)"?$`).FindStringSubmatch(text)
	if m == nil {
		t.Fatalf("no %s= line", name)
	}
	return m[1]
}

func goConst(t *testing.T, text, name string) string {
	t.Helper()
	m := regexp.MustCompile(`(?m)^\s*` + name + `\s*=\s*"([^"]*)"`).FindStringSubmatch(text)
	if m == nil {
		t.Fatalf("no constant %s", name)
	}
	return m[1]
}

// TestDevComponentsMatchBuildScripts keeps devComponents in step with the
// programs hack/build-dev-preview.sh builds, the helper build and the
// development build tag.
func TestDevComponentsMatchBuildScripts(t *testing.T) {
	if got := goConst(t, repoFile(t, "internal/devgate/devgate.go"), "const BuildTag"); got != devBuildTag {
		t.Fatalf("devBuildTag %q, internal/devgate.BuildTag %q", devBuildTag, got)
	}
	preview := repoFile(t, "hack/build-dev-preview.sh")
	if tag := shellVar(t, preview, "TAG"); tag != devBuildTag {
		t.Errorf("build-dev-preview.sh builds with %q, the components with %q", tag, devBuildTag)
	}
	if tag := shellVar(t, repoFile(t, "hack/helper-nocgo.sh"), "TAG"); tag != devBuildTag {
		t.Errorf("helper-nocgo.sh builds with %q, the components with %q", tag, devBuildTag)
	}
	m := regexp.MustCompile(`(?m)^PROGRAMS=\(([^)]*)\)$`).FindStringSubmatch(preview)
	if m == nil {
		t.Fatal("build-dev-preview.sh has no PROGRAMS=(...) line")
	}
	pkgs := map[string]string{}
	for _, c := range devComponents() {
		if len(c.Tags) != 1 || c.Tags[0] != devBuildTag {
			t.Errorf("%s: tags %v, want [%s]", c.Name, c.Tags, devBuildTag)
		}
		if !strings.HasSuffix(c.Name, "-dev") {
			t.Errorf("%s: a development component's name ends in -dev", c.Name)
		}
		if len(c.Platforms) != 1 || c.Platforms[0] != (Platform{GOOS: "linux", GOARCH: "amd64", CGO: "0"}) {
			t.Errorf("%s: platforms %v, want linux/amd64 without cgo", c.Name, c.Platforms)
		}
		for _, p := range c.Packages {
			pkgs[p] = c.Name
		}
	}
	want := append(strings.Fields(m[1]), "vrtg-helper")
	for _, p := range want {
		if _, ok := pkgs["./cmd/"+p]; !ok {
			t.Errorf("program %s is built for the preview but attributed by no development component", p)
		}
		delete(pkgs, "./cmd/"+p)
	}
	for p, c := range pkgs {
		t.Errorf("%s attributes %s, which no development build script builds", c, p)
	}
	for _, c := range releaseComponents() {
		if len(c.Tags) != 0 {
			t.Errorf("release component %s has build tags %v", c.Name, c.Tags)
		}
	}
}

func TestDefaultComponents(t *testing.T) {
	if got := defaultComponents(AggregateDev); len(got) != len(devComponents()) || got[0].Name != "manager-dev" {
		t.Errorf("dev aggregate: %+v", got)
	}
	for _, agg := range []string{"", AggregateRelease, "other"} {
		if got := defaultComponents(agg); len(got) != len(releaseComponents()) || got[0].Name != "manager" {
			t.Errorf("aggregate %q: %+v", agg, got)
		}
	}
	got, err := selectComponents(allComponents(), releaseComponents(), []string{"agent-dev"}, nil)
	if err != nil || len(got) != 1 || got[0].Name != "agent-dev" {
		t.Fatalf("select agent-dev: %+v, %v", got, err)
	}
}

func TestGenerate_DevAggregateRefusesReleaseComponents(t *testing.T) {
	err := generate(context.Background(), Runner{Dir: filepath.Join("..", "..")}, filepath.Join("..", "..", defaultReview),
		filepath.Join("..", "..", defaultHostRecord), t.TempDir(), []string{"manager"}, nil, AggregateDev, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "release component") {
		t.Fatalf("want a refusal, got %v", err)
	}
}

// taggedFixture adds a module that only a file behind the build tag
// imports.
func taggedFixture(t *testing.T) (fixture, Component) {
	t.Helper()
	f := newFixture(t, false)
	mods := filepath.Join(f.root, "mods")
	writeFile(t, filepath.Join(mods, "tagged", "go.mod"), "module example.com/tagged\n\ngo 1.22\n")
	writeFile(t, filepath.Join(mods, "tagged", "lib.go"), "package tagged\n\n// Value is used by the fixture.\nconst Value = 2\n")
	writeFile(t, filepath.Join(mods, "tagged", "LICENSE"), mit("Tagged Fixture Authors"))
	gomod := repoFixtureFile(t, filepath.Join(f.main, "go.mod"))
	gomod = strings.Replace(gomod, "require (\n", "require (\n\texample.com/tagged v1.0.0\n", 1)
	gomod = strings.Replace(gomod, "replace (\n", "replace (\n\texample.com/tagged => ../mods/tagged\n", 1)
	writeFile(t, filepath.Join(f.main, "go.mod"), gomod)
	writeFile(t, filepath.Join(f.main, "cmd", "app", "dev.go"),
		"//go:build "+devBuildTag+"\n\npackage main\n\nimport \"example.com/tagged\"\n\nvar _ = tagged.Value\n")
	c := fixtureComponent()
	c.Name = "app-dev"
	c.Platforms = devPlatforms
	c.Tags = []string{devBuildTag}
	return f, c
}

func repoFixtureFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestCheckBinary_DevBuildIsCoveredOnlyWithItsTags(t *testing.T) {
	f, dev := taggedFixture(t)
	rev := fixtureReview()
	rev.Modules["example.com/tagged"] = []string{"MIT"}
	collectInv := func(c Component) *Inventory {
		mods, err := f.runner().collect(context.Background(), c)
		if err != nil {
			t.Fatal(err)
		}
		if p := rev.apply(mods); len(p) != 0 {
			t.Fatalf("problems: %v", p)
		}
		return newInventory(c, StdLib{}, mods)
	}
	inv := collectInv(dev)
	if moduleByPath(inv.Modules, "example.com/tagged") == nil {
		t.Fatal("the tagged module must be attributed for the development component")
	}
	if strings.Join(inv.Tags, ",") != devBuildTag {
		t.Errorf("inventory tags %v", inv.Tags)
	}
	bin := filepath.Join(t.TempDir(), "app-dev")
	cmd := exec.Command("go", "build", "-tags", devBuildTag, "-o", bin, "./cmd/app")
	cmd.Dir = f.main
	cmd.Env = append(append(os.Environ(), f.runner().Env...), "CGO_ENABLED=0", "GOOS=linux", "GOARCH=amd64")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	problems, err := checkBinary(bin, inv, "example.com/fixture")
	if err != nil || len(problems) != 0 {
		t.Fatalf("development binary: err %v, problems %v", err, problems)
	}
	// The same component without its tag does not see the module: its
	// inventory does not cover the development binary.
	untagged := dev
	untagged.Tags = nil
	problems, err = checkBinary(bin, collectInv(untagged), "example.com/fixture")
	if err != nil || len(problems) != 1 || !strings.Contains(problems[0], "example.com/tagged") {
		t.Fatalf("untagged inventory: err %v, problems %v", err, problems)
	}
}

// writeHostFixture writes a host record with one component and a crate
// list into dir, with the texts stored by digest.
func writeHostFixture(t *testing.T, dir string) string {
	t.Helper()
	text := func(sub, content string) string {
		sum := sha256.Sum256([]byte(content))
		h := hex.EncodeToString(sum[:])
		writeFile(t, filepath.Join(dir, sub, h), content)
		return h
	}
	compLic := text(hostTextsDir, mit("Component Fixture Authors"))
	crateLic := text("texts/fixture-crates", mit("Crate Fixture Authors"))
	crateNotice := text("texts/fixture-crates", "Crate Fixture\nCopyright 2026 The Crate Fixture Authors\n")
	cl := CrateList{
		Schema:    crateListVer,
		Lock:      LockRef{URL: "https://example.com/Cargo.lock", SHA256: strings.Repeat("ab", 32)},
		Workspace: []string{"fixture-vmm"},
		Crates: []*Crate{{
			Name: "fixture-crate", Version: "1.0.0", Source: cratesIOSource, Checksum: strings.Repeat("cd", 32),
			License: "MIT OR Apache-2.0",
			Files:   []LegalFile{{Path: "LICENSE-MIT", Kind: KindLicense, SHA256: crateLic}, {Path: "NOTICE", Kind: KindNotice, SHA256: crateNotice}},
		}, {
			Name: "fixture-mpl", Version: "0.1.0", Source: cratesIOSource, Checksum: strings.Repeat("ef", 32),
			License: "MPL-2.0", Repository: "https://example.com/repo/",
			Files: []LegalFile{{Path: "repository/LICENSE", Kind: KindLicense, SHA256: crateLic}},
		}},
	}
	b, err := json.MarshalIndent(cl, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, "fixture-crates.json"), string(b))
	rec := HostRecord{
		Schema:     hostRecordVer,
		Accepted:   []string{"Apache-2.0", "MIT", "MPL-2.0"},
		Conditions: map[string]string{"MPL-2.0": "fixture condition", "GPL-2.0-only": "unused condition"},
		Components: []*HostComponent{{
			Name: "fixture-vmm", Version: "1.0", Artefacts: []string{"host bundle fixture-vmm"},
			Licenses: []string{"MIT"}, Upstream: "https://example.com/fixture-vmm", SHA256: strings.Repeat("01", 32),
			SourceCode: "https://example.com/src", Note: "A fixture.",
			Files:      []LegalFile{{Path: "LICENSE", Kind: KindLicense, SHA256: compLic, URL: "https://example.com/LICENSE"}},
			CratesFile: "fixture-crates.json",
		}},
		Excluded: []Exclusion{{Name: "qemu-img", Reason: "not distributed."}},
	}
	b, err = json.MarshalIndent(rec, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "host-components.json")
	writeFile(t, path, string(b))
	return path
}

// TestDevAggregate_Golden renders the dev aggregate of the tagged fixture
// with a synthetic host record and compares it with the golden file. The
// standard library is fixed so that the output does not depend on the
// toolchain. Run with -update to rewrite the golden file.
func TestDevAggregate_Golden(t *testing.T) {
	f, dev := taggedFixture(t)
	rev := fixtureReview()
	rev.Modules["example.com/tagged"] = []string{"MIT"}
	mods, err := f.runner().collect(context.Background(), dev)
	if err != nil {
		t.Fatal(err)
	}
	if p := rev.apply(mods); len(p) != 0 {
		t.Fatalf("problems: %v", p)
	}
	std := StdLib{GoVersion: "go1.0", Licenses: []string{"BSD-3-Clause"},
		Files: []LegalFile{{Path: "LICENSE", Kind: KindLicense, SHA256: "00", content: []byte("Go licence fixture\n")}}}
	host, err := loadHostRecord(writeHostFixture(t, t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	render := func() ([]byte, []byte) {
		agg := mergeInventories(AggregateDev, []*Inventory{newInventory(dev, std, mods)})
		host.attach(agg)
		j, err := agg.jsonBytes()
		if err != nil {
			t.Fatal(err)
		}
		return agg.noticesBytes(), j
	}
	text, j := render()
	text2, j2 := render()
	if !bytes.Equal(text, text2) || !bytes.Equal(j, j2) {
		t.Fatal("two renderings of the same input differ")
	}
	golden := filepath.Join("testdata", "dev-aggregate.golden")
	if *updateGolden {
		writeFile(t, golden, string(text))
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(text, want) {
		t.Errorf("dev aggregate differs from %s (go test -run TestDevAggregate_Golden -update):\n%s", golden, text)
	}
	var back Inventory
	if err := json.Unmarshal(j, &back); err != nil {
		t.Fatal(err)
	}
	if len(back.Components) != 1 || back.Components[0].Crates == nil || len(back.Components[0].Crates.Crates) != 2 ||
		back.Conditions["MPL-2.0"] != "fixture condition" || back.Conditions["GPL-2.0-only"] != "" || len(back.Excluded) != 1 {
		t.Errorf("inventory JSON: %s", j)
	}
	if bytes.Contains(j, []byte(f.root)) || bytes.Contains(text, []byte(f.root)) {
		t.Error("output contains an absolute workstation path")
	}
}

func TestLoadHostRecord_Refusals(t *testing.T) {
	edit := func(name string, change func(dir string, rec map[string]any), want string) {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := writeHostFixture(t, dir)
			var rec map[string]any
			if err := json.Unmarshal([]byte(repoFixtureFile(t, path)), &rec); err != nil {
				t.Fatal(err)
			}
			change(dir, rec)
			b, _ := json.Marshal(rec)
			writeFile(t, path, string(b))
			_, err := loadHostRecord(path)
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("want an error containing %q, got %v", want, err)
			}
		})
	}
	first := func(v any) map[string]any {
		list, ok := v.([]any)
		if !ok || len(list) == 0 {
			t.Fatalf("not a non-empty list: %v", v)
		}
		m, ok := list[0].(map[string]any)
		if !ok {
			t.Fatalf("not an object: %v", list[0])
		}
		return m
	}
	comp := func(rec map[string]any) map[string]any { return first(rec["components"]) }
	edit("changed text", func(dir string, rec map[string]any) {
		sum, ok := first(comp(rec)["files"])["sha256"].(string)
		if !ok {
			t.Fatal("no sha256")
		}
		writeFile(t, filepath.Join(dir, hostTextsDir, sum), "tampered\n")
	}, "has SHA-256")
	edit("licence not accepted", func(_ string, rec map[string]any) {
		comp(rec)["licenses"] = []any{"GPL-2.0-only"}
	}, `licence "GPL-2.0-only" is not accepted`)
	edit("no licence file", func(_ string, rec map[string]any) {
		comp(rec)["files"] = []any{}
	}, "no licence file")
	edit("crate licence not accepted", func(_ string, rec map[string]any) {
		rec["accepted"] = []any{"Apache-2.0", "MIT"}
	}, `crate fixture-mpl@0.1.0: licence "MPL-2.0" is not accepted`)
	edit("excluded component shipped", func(_ string, rec map[string]any) {
		comp(rec)["name"] = "qemu-img"
	}, "also listed as excluded")
	edit("generated crates in the record", func(_ string, rec map[string]any) {
		comp(rec)["crates"] = map[string]any{"schema": 1}
	}, "crates is generated")
	edit("unknown field", func(_ string, rec map[string]any) {
		rec["extra"] = true
	}, "unknown field")
	edit("stale licence statement", func(_ string, rec map[string]any) {
		rec["licenseStatements"] = map[string]any{"gone@1.0.0": "reason"}
	}, "licenseStatements: gone@1.0.0 is in no crate list")
}

// TestCheckCrates covers the crate checks that need the file contents:
// notices do not count as a licence file, and every AND operand needs a
// text.
func TestCheckCrates(t *testing.T) {
	apache := LegalFile{Path: "LICENSE-APACHE", Kind: KindLicense, content: []byte("Apache License\n Version 2.0, January 2004\n")}
	mitText := LegalFile{Path: "LICENSE-MIT", Kind: KindLicense, content: []byte(mit("Crate Authors"))}
	isc := LegalFile{Path: "LICENSE-ISC", Kind: KindLicense, content: []byte("Permission to use, copy, modify, and/or distribute this software\n")}
	authors := LegalFile{Path: "AUTHORS", Kind: crateKind("AUTHORS"), content: []byte("MIT, see below\n")}
	copyright := LegalFile{Path: "COPYRIGHT", Kind: crateKind("COPYRIGHT"), content: []byte("Licensed under MIT\n")}
	if authors.Kind != KindNotice || copyright.Kind != KindNotice || crateKind("LICENSE") != KindLicense {
		t.Fatalf("AUTHORS and COPYRIGHT must be notices: %s %s", authors.Kind, copyright.Kind)
	}
	rec := &HostRecord{Accepted: []string{"Apache-2.0", "ISC", "MIT", "Unicode-3.0"},
		LicenseStatements: map[string]string{"statement@1.0.0": "reason", "shipped@1.0.0": "reason"}}
	crate := func(name, lic string, files ...LegalFile) *Crate {
		return &Crate{Name: name, Version: "1.0.0", License: lic, Files: files}
	}
	cl := &CrateList{Crates: []*Crate{
		crate("ok-or", "MIT OR Apache-2.0", mitText),
		crate("ok-and", "Apache-2.0 AND ISC", apache, isc),
		crate("ok-and-or", "(MIT OR Apache-2.0) AND ISC", apache, isc),
		crate("and-missing", "Apache-2.0 AND ISC", apache),
		crate("and-no-marker", "MIT AND Unicode-3.0", mitText),
		crate("notices-only", "MIT", authors, copyright),
		crate("statement", "MIT", authors),
		crate("shipped", "MIT", mitText, authors),
	}}
	used := map[string]bool{}
	got := strings.Join(rec.checkCrates(cl, used), "\n")
	for _, want := range []string{
		`crate and-missing@1.0.0: licence "Apache-2.0 AND ISC" needs a text for each AND operand; none of its licence files is a ISC text`,
		`crate and-no-marker@1.0.0: licence "MIT AND Unicode-3.0" needs a text for each AND operand; none of its licence files is a Unicode-3.0 text`,
		"crate notices-only@1.0.0: no licence file",
		"crate shipped@1.0.0 ships a licence file; remove it from licenseStatements",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("want problem %q in:\n%s", want, got)
		}
	}
	for _, clean := range []string{"ok-or@", "ok-and@", "ok-and-or@", "statement@"} {
		if strings.Contains(got, "crate "+clean) {
			t.Errorf("%s must pass: %s", clean, got)
		}
	}
	if !used["statement@1.0.0"] || !used["shipped@1.0.0"] {
		t.Errorf("used statements: %v", used)
	}
	if ok, err := textMatches("Apache-2.0 WITH LLVM-exception", apache.content); !ok || err != nil {
		t.Errorf("a WITH identifier matches its licence's text: %v %v", ok, err)
	}
	if _, err := textMatches("0BSD", apache.content); err == nil {
		t.Error("an identifier without markers must be an error")
	}
}

func TestLicenseSatisfied(t *testing.T) {
	accepted := []string{"MIT", "Apache-2.0", "Apache-2.0 WITH LLVM-exception", "Unicode-3.0"}
	for _, tc := range []struct {
		expr string
		ok   bool
		err  bool
	}{
		{"MIT", true, false},
		{"MIT OR Apache-2.0", true, false},
		{"MIT/Apache-2.0", true, false},
		{"GPL-2.0-only OR MIT", true, false},
		{"GPL-2.0-only", false, false},
		{"MIT AND GPL-2.0-only", false, false},
		{"(MIT OR Apache-2.0) AND Unicode-3.0", true, false},
		{"(MIT OR Apache-2.0) AND Zlib", false, false},
		{"Apache-2.0 WITH LLVM-exception OR GPL-2.0-only", true, false},
		{"GPL-2.0-only WITH Classpath-exception-2.0", false, false},
		{"", false, true},
		{"MIT OR", false, true},
		{"(MIT", false, true},
		{"MIT Apache-2.0", false, true},
		{"MIT WITH", false, true},
	} {
		ok, err := licenseSatisfied(tc.expr, accepted)
		if ok != tc.ok || (err != nil) != tc.err {
			t.Errorf("%q: got %v, %v; want %v, error %v", tc.expr, ok, err, tc.ok, tc.err)
		}
	}
	if got := strings.Join(licenseOperands("(MIT OR Apache-2.0 WITH LLVM-exception) AND Unicode-3.0"), "|"); got != "MIT|Apache-2.0 WITH LLVM-exception|Unicode-3.0" {
		t.Errorf("operands: %s", got)
	}
}

const lockFixture = `# This file is automatically @generated by Cargo.
version = 4

[[package]]
name = "demo"
version = "1.2.3"
source = "registry+https://github.com/rust-lang/crates.io-index"
checksum = "%s"
dependencies = [
 "member",
]

[[package]]
name = "member"
version = "0.1.0"
dependencies = ["demo"]

[[package]]
name = "from_git"
version = "0.1.0"
source = "git+https://example.com/from_git?branch=main#0123456789abcdef0123456789abcdef01234567"
`

// crateArchive builds a .crate archive with the given files under
// name-version/.
func crateArchive(t *testing.T, prefix string, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	for name, content := range files {
		if err := tw.WriteHeader(&tar.Header{Name: prefix + name, Mode: 0o644, Size: int64(len(content)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestCrates_FromLockAndArchives(t *testing.T) {
	archive := crateArchive(t, "demo-1.2.3/", map[string]string{
		"Cargo.toml":          "[package]\nname = \"demo\"\nversion = \"1.2.3\"\nlicense = \"MIT OR Apache-2.0\"\nlicense-file = \"docs/COPYING-demo\"\n\n[dependencies]\nlicense = \"not this one\"\n",
		"LICENSE-MIT":         mit("Demo Authors"),
		"NOTICE":              "Demo notice\n",
		"AUTHORS":             "Demo Authors\n",
		"LICENSES/Apache.txt": "apache text\n",
		"docs/COPYING-demo":   "demo licence file\n",
		"src/LICENSE":         "not a root licence file\n",
		"src/lib.rs":          "// code\n",
	})
	sum := sha256.Sum256(archive)
	checksum := hex.EncodeToString(sum[:])
	pkgs, err := parseCargoLock(strings.NewReader(strings.Replace(lockFixture, "%s", checksum, 1)))
	if err != nil {
		t.Fatal(err)
	}
	if len(pkgs) != 3 || pkgs[0].Name != "demo" || pkgs[0].Checksum != checksum || pkgs[2].Source != "" {
		t.Fatalf("packages: %+v", pkgs)
	}
	var list bytes.Buffer
	if err := crateFetchList(pkgs, &list); err != nil {
		t.Fatal(err)
	}
	if want := "crate https://static.crates.io/crates/demo/demo-1.2.3.crate " + checksum + " demo-1.2.3.crate\n"; !strings.HasPrefix(list.String(), want) {
		t.Errorf("fetch list: %q", list.String())
	}
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "demo-1.2.3.crate"), string(archive))
	writeFile(t, filepath.Join(dir, "from_git-0.1.0", "Cargo.toml"), "[package]\nname = \"from_git\"\nlicense = 'Apache-2.0'\n")
	writeFile(t, filepath.Join(dir, "from_git-0.1.0", "LICENSE"), "git licence\n")
	cl, err := buildCrateList(pkgs, dir, LockRef{URL: "https://example.com/Cargo.lock", SHA256: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(cl.Workspace, ",") != "member" || len(cl.Crates) != 2 {
		t.Fatalf("crate list: %+v", cl)
	}
	demo := cl.Crates[0]
	var paths []string
	for _, f := range demo.Files {
		paths = append(paths, f.Path+"="+f.Kind)
	}
	if demo.License != "MIT OR Apache-2.0" || strings.Join(paths, " ") != "AUTHORS=notice LICENSE-MIT=license LICENSES/Apache.txt=license NOTICE=notice docs/COPYING-demo=license" {
		t.Errorf("demo: licence %q, files %v", demo.License, paths)
	}
	if git := cl.Crates[1]; git.License != "Apache-2.0" || len(git.Files) != 1 || git.Checksum != "" {
		t.Errorf("git package: %+v", git)
	}
	texts := filepath.Join(dir, "texts")
	out := filepath.Join(dir, "list.json")
	if err := writeCrateList(cl, out, texts); err != nil {
		t.Fatal(err)
	}
	back, err := loadCrateList(out)
	if err == nil {
		t.Fatalf("the texts of list.json live in texts/list/, not %s: %+v", texts, back)
	}
	if err := os.Rename(texts, filepath.Join(dir, "texts-list")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "texts"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(dir, "texts-list"), filepath.Join(dir, "texts", "list")); err != nil {
		t.Fatal(err)
	}
	if back, err = loadCrateList(out); err != nil || len(back.Crates) != 2 || string(back.Crates[0].Files[3].content) != "Demo notice\n" {
		t.Fatalf("round trip: %v", err)
	}

	// A substituted archive is refused.
	writeFile(t, filepath.Join(dir, "demo-1.2.3.crate"), string(crateArchive(t, "demo-1.2.3/", map[string]string{"Cargo.toml": "[package]\n"})))
	if _, err := buildCrateList(pkgs, dir, LockRef{}); err == nil || !strings.Contains(err.Error(), "Cargo.lock pins") {
		t.Errorf("want a checksum refusal, got %v", err)
	}
}

func TestCrates_RepositoryFiles(t *testing.T) {
	archive := crateArchive(t, "bare-0.1.0/", map[string]string{"Cargo.toml": "[package]\nlicense = \"MIT\"\n"})
	sum := sha256.Sum256(archive)
	p := CargoPackage{Name: "bare", Version: "0.1.0", Source: cratesIOSource, Checksum: hex.EncodeToString(sum[:])}
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "bare-0.1.0.crate"), string(archive))
	cl, err := buildCrateList([]CargoPackage{p}, dir, LockRef{})
	if err != nil || len(cl.Crates[0].Files) != 0 || cl.Crates[0].Files == nil {
		t.Fatalf("a crate without licence files is listed with none: %+v, %v", cl, err)
	}
	writeFile(t, filepath.Join(dir, "bare-0.1.0.repository", "SOURCE"), "https://example.com/bare/abc/\n")
	writeFile(t, filepath.Join(dir, "bare-0.1.0.repository", "LICENSE"), mit("Bare Authors"))
	cl, err = buildCrateList([]CargoPackage{p}, dir, LockRef{})
	if err != nil {
		t.Fatal(err)
	}
	if c := cl.Crates[0]; c.Repository != "https://example.com/bare/abc/" || len(c.Files) != 1 || c.Files[0].Path != "repository/LICENSE" {
		t.Errorf("repository files: %+v", c)
	}
}

func TestParseCargoLock_Refusals(t *testing.T) {
	for name, lock := range map[string]string{
		"empty":              "version = 4\n",
		"no checksum":        "[[package]]\nname = \"a\"\nversion = \"1.0.0\"\nsource = \"registry+https://github.com/rust-lang/crates.io-index\"\n",
		"bad name":           "[[package]]\nname = \"a/../b\"\nversion = \"1.0.0\"\n",
		"unterminated array": "[[package]]\nname = \"a\"\nversion = \"1.0.0\"\nlicense = [\n",
		"garbage":            "[[package]]\nname: a\n",
	} {
		if _, err := parseCargoLock(strings.NewReader(lock)); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

// TestHostRecord_RepositoryData checks the committed record against the
// pins it describes and the texts directory against the record.
func TestHostRecord_RepositoryData(t *testing.T) {
	rec, err := loadHostRecord(defaultHostRecord[len("hack/third-party-notices/"):])
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]*HostComponent{}
	for _, c := range rec.Components {
		byName[c.Name] = c
		for _, s := range append(append([]string{c.Name, c.Upstream}, c.Artefacts...), c.Licenses...) {
			if strings.Contains(strings.ToLower(s), "qemu") {
				t.Errorf("component %s names qemu: %q", c.Name, s)
			}
		}
	}
	excluded := map[string]bool{}
	for _, e := range rec.Excluded {
		excluded[e.Name] = true
	}
	if !excluded["qemu-img"] {
		t.Error("qemu-img must be recorded as excluded")
	}

	profile := repoFile(t, "internal/agent/launcher/profile/cloudhypervisor.go")
	static := repoFile(t, "hack/cloud-hypervisor-static.sh")
	ch, fw := byName["cloud-hypervisor"], byName["cloud-hypervisor-firmware"]
	if ch == nil || fw == nil {
		t.Fatal("cloud-hypervisor and cloud-hypervisor-firmware must be recorded")
	}
	if v := goConst(t, profile, "const CloudHypervisorVersion"); ch.Version != v || shellVar(t, static, "CH_VERSION") != v {
		t.Errorf("cloud-hypervisor version %s, profile %s", ch.Version, v)
	}
	if s := goConst(t, profile, "CloudHypervisorReleaseSHA256"); ch.SHA256 != s {
		t.Errorf("cloud-hypervisor sha256 %s, profile pin %s", ch.SHA256, s)
	}
	if !strings.Contains(ch.Upstream, "/v"+ch.Version+"/") {
		t.Errorf("cloud-hypervisor upstream %s is not the v%s release", ch.Upstream, ch.Version)
	}
	if v := goConst(t, profile, "const CloudHypervisorFirmwareVersion"); fw.Version != v || shellVar(t, static, "FIRMWARE_TAG") != v {
		t.Errorf("firmware version %s, profile %s", fw.Version, v)
	}
	if s := goConst(t, profile, "CloudHypervisorFirmwareSHA256"); fw.SHA256 != s {
		t.Errorf("firmware sha256 %s, profile pin %s", fw.SHA256, s)
	}
	toolchain := repoFile(t, "hack/launcher-toolchain.sh")
	if m := byName["musl"]; m == nil || m.Version != shellVar(t, toolchain, "MUSL_VERSION") || m.SHA256 != shellVar(t, toolchain, "MUSL_SHA256") {
		t.Errorf("musl record %+v differs from hack/launcher-toolchain.sh", m)
	}

	// The crate list comes from the Cargo.lock the update script pins, of
	// the release the profile runs.
	update := repoFile(t, "hack/third-party-notices/update-cloud-hypervisor-crates.sh")
	if ch.Crates == nil {
		t.Fatal("cloud-hypervisor has no crate list")
	}
	if shellVar(t, update, "CH_VERSION") != ch.Version || ch.Crates.Lock.SHA256 != shellVar(t, update, "CH_LOCK_SHA256") ||
		!strings.Contains(ch.Crates.Lock.URL, "/"+shellVar(t, update, "CH_COMMIT")+"/Cargo.lock") ||
		!strings.Contains(ch.SourceCode, shellVar(t, update, "CH_COMMIT")) {
		t.Errorf("crate list lock %+v differs from the update script's pins", ch.Crates.Lock)
	}
	if len(ch.Crates.Crates) < 100 || !contains(ch.Crates.Workspace, "cloud-hypervisor") {
		t.Errorf("crate list looks incomplete: %d crates, workspace %v", len(ch.Crates.Crates), ch.Crates.Workspace)
	}
	// The Rust runtime the binary links: the toolchain of the upstream
	// release build, with the standard library's own lockfile.
	std := byName["rust-std"]
	if std == nil || std.Crates == nil || byName["rust-musl"] == nil || byName["llvm-libunwind"] == nil {
		t.Fatal("rust-std (with its crate list), rust-musl and llvm-libunwind must be recorded")
	}
	rustCommit := shellVar(t, update, "RUST_COMMIT")
	if std.Version != shellVar(t, update, "RUST_VERSION") || std.Crates.Lock.SHA256 != shellVar(t, update, "RUST_LOCK_SHA256") ||
		!strings.Contains(std.Crates.Lock.URL, "/"+rustCommit+"/library/Cargo.lock") || !strings.Contains(std.SourceCode, rustCommit) ||
		!strings.Contains(byName["llvm-libunwind"].Version, std.Version) {
		t.Errorf("rust-std %s, lock %+v differ from the update script's pins", std.Version, std.Crates.Lock)
	}
	if !contains(std.Crates.Workspace, "std") || !contains(std.Crates.Workspace, "compiler_builtins") {
		t.Errorf("rust-std workspace %v", std.Crates.Workspace)
	}

	// Every stored text is referenced: no stale texts after an update.
	refs := map[string]bool{}
	for _, c := range rec.Components {
		for _, f := range c.Files {
			refs[filepath.Join(hostTextsDir, f.SHA256)] = true
		}
		if c.Crates == nil {
			continue
		}
		sub := filepath.Join("texts", strings.TrimSuffix(c.CratesFile, ".json"))
		for _, cr := range c.Crates.Crates {
			for _, f := range cr.Files {
				refs[filepath.Join(sub, f.SHA256)] = true
			}
		}
	}
	err = filepath.WalkDir("texts", func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || d.Name() == ".gitattributes" {
			return err
		}
		if !refs[path] {
			t.Errorf("%s is referenced by no component or crate; remove it", path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
