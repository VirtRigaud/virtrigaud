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
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The fixtures are synthetic modules written to a temporary directory: an
// Apache-2.0 module with a NOTICE file (using the project's own licence
// text), MIT modules with identical and with distinct copyright lines, a
// module replaced by another directory, a test-only dependency and a
// module without any licence file.

const mitTemplate = `MIT License

Copyright (c) 2026 %s

Permission is hereby granted, free of charge, to any person obtaining a copy
of this software and associated documentation files (the "Software"), to deal
in the Software without restriction, including without limitation the rights
to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
copies of the Software, and to permit persons to whom the Software is
furnished to do so, subject to the following conditions:

The above copyright notice and this permission notice shall be included in all
copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
SOFTWARE.
`

const apacheNotice = "Example Apache Fixture\nCopyright 2026 The Example Fixture Authors\n"

type fixture struct {
	root string // contains main/ and mods/
	main string
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func mit(holder string) string { return strings.Replace(mitTemplate, "%s", holder, 1) }

// newFixture writes the fixture modules. withUnlicensed adds an import of
// a module that has no licence file.
func newFixture(t *testing.T, withUnlicensed bool) fixture {
	t.Helper()
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go command not available")
	}
	apache, err := os.ReadFile(filepath.Join("..", "..", "LICENSE"))
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	mods := filepath.Join(root, "mods")
	pkg := func(name, mod string) {
		writeFile(t, filepath.Join(mods, name, "go.mod"), "module "+mod+"\n\ngo 1.22\n")
		writeFile(t, filepath.Join(mods, name, "lib.go"), "package "+filepath.Base(mod)+"\n\n// Value is used by the fixture.\nconst Value = 1\n")
	}
	pkg("apache", "example.com/apache")
	writeFile(t, filepath.Join(mods, "apache", "LICENSE"), string(apache))
	writeFile(t, filepath.Join(mods, "apache", "NOTICE"), apacheNotice)
	// Two modules with byte-identical licence texts.
	pkg("mita", "example.com/mita")
	writeFile(t, filepath.Join(mods, "mita", "LICENSE"), mit("Shared Fixture Authors"))
	pkg("mitb", "example.com/mitb")
	writeFile(t, filepath.Join(mods, "mitb", "LICENSE"), mit("Shared Fixture Authors"))
	// The same licence with a different copyright holder.
	pkg("mitc", "example.com/mitc")
	writeFile(t, filepath.Join(mods, "mitc", "LICENSE.md"), mit("Other Fixture Authors"))
	// example.com/orig is replaced by the directory "replacement".
	pkg("replacement", "example.com/orig")
	writeFile(t, filepath.Join(mods, "replacement", "COPYING"), mit("Replacement Fixture Authors"))
	// Used only by a test file of the main module.
	pkg("testonly", "example.com/testonly")
	writeFile(t, filepath.Join(mods, "testonly", "LICENSE"), mit("Test Fixture Authors"))
	pkg("unlicensed", "example.com/unlicensed")

	main := filepath.Join(root, "main")
	requires := []string{"apache", "mita", "mitb", "mitc", "orig", "testonly", "unlicensed"}
	var gomod strings.Builder
	gomod.WriteString("module example.com/fixture\n\ngo 1.22\n\nrequire (\n")
	for _, r := range requires {
		gomod.WriteString("\texample.com/" + r + " v1.0.0\n")
	}
	gomod.WriteString(")\n\nreplace (\n")
	for _, r := range requires {
		dir := r
		if r == "orig" {
			dir = "replacement"
		}
		gomod.WriteString("\texample.com/" + r + " => ../mods/" + dir + "\n")
	}
	gomod.WriteString(")\n")
	writeFile(t, filepath.Join(main, "go.mod"), gomod.String())
	writeFile(t, filepath.Join(main, "LICENSE"), string(apache))
	imports := []string{"apache", "mita", "mitb", "mitc", "orig"}
	if withUnlicensed {
		imports = append(imports, "unlicensed")
	}
	var src strings.Builder
	src.WriteString("package main\n\nimport (\n\t\"fmt\"\n\n")
	for _, i := range imports {
		src.WriteString("\t\"example.com/" + i + "\"\n")
	}
	src.WriteString(")\n\nfunc main() {\n\tfmt.Println(")
	for n, i := range imports {
		if n > 0 {
			src.WriteString(", ")
		}
		src.WriteString(filepath.Base(i) + ".Value")
	}
	src.WriteString(")\n}\n")
	writeFile(t, filepath.Join(main, "cmd", "app", "main.go"), src.String())
	writeFile(t, filepath.Join(main, "cmd", "app", "main_test.go"),
		"package main\n\nimport (\n\t\"testing\"\n\n\t\"example.com/testonly\"\n)\n\nfunc TestValue(t *testing.T) { _ = testonly.Value }\n")
	return fixture{root: root, main: main}
}

func (f fixture) runner() Runner {
	return Runner{Dir: f.main, Env: []string{"GOWORK=off", "GOPROXY=off", "GOTOOLCHAIN=local", "GOFLAGS=-mod=mod"}}
}

func fixtureComponent() Component {
	return Component{
		Name:      "app",
		Artefacts: []string{"fixture binary"},
		Packages:  []string{"./cmd/app"},
		Platforms: []Platform{{GOOS: "linux", GOARCH: "amd64", CGO: "0"}, {GOOS: "darwin", GOARCH: "arm64", CGO: "0"}},
	}
}

func fixtureReview() *Review {
	return &Review{
		Accepted: []string{"Apache-2.0", "MIT"},
		Modules: map[string][]string{
			"example.com/apache": {"Apache-2.0"},
			"example.com/mita":   {"MIT"},
			"example.com/mitb":   {"MIT"},
			"example.com/mitc":   {"MIT"},
			"example.com/orig":   {"MIT"},
		},
	}
}

func collectFixture(t *testing.T, f fixture) []*Module {
	t.Helper()
	mods, err := f.runner().collect(context.Background(), fixtureComponent())
	if err != nil {
		t.Fatal(err)
	}
	return mods
}

func render(t *testing.T, f fixture) (*Inventory, []byte) {
	t.Helper()
	mods := collectFixture(t, f)
	if p := fixtureReview().apply(mods); len(p) != 0 {
		t.Fatalf("unexpected problems: %v", p)
	}
	std, err := f.runner().stdlib(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	inv := newInventory(fixtureComponent(), std, mods)
	return inv, inv.noticesBytes()
}

func moduleByPath(mods []*Module, path string) *Module {
	for _, m := range mods {
		if m.Path == path {
			return m
		}
	}
	return nil
}

func TestCollect_ApacheModuleKeepsNotice(t *testing.T) {
	f := newFixture(t, false)
	inv, text := render(t, f)
	m := moduleByPath(inv.Modules, "example.com/apache")
	if m == nil || !m.hasKind(KindNotice) || !m.hasKind(KindLicense) {
		t.Fatalf("apache module: want licence and NOTICE, got %+v", m)
	}
	if !bytes.Contains(text, []byte(apacheNotice)) {
		t.Error("THIRD_PARTY_NOTICES does not reproduce the NOTICE file")
	}
	if !bytes.Contains(text, []byte("example.com/apache@v1.0.0: NOTICE")) {
		t.Error("NOTICE is not attributed to its module")
	}
}

func TestCollect_LicenceWithoutNotice(t *testing.T) {
	f := newFixture(t, false)
	mods := collectFixture(t, f)
	m := moduleByPath(mods, "example.com/mitc")
	if m == nil || len(m.Files) != 1 || m.Files[0].Path != "LICENSE.md" || m.Files[0].Kind != KindLicense {
		t.Fatalf("mitc: want only LICENSE.md, got %+v", m)
	}
}

func TestRender_DuplicateTextsSharedButAttributed(t *testing.T) {
	f := newFixture(t, false)
	_, text := render(t, f)
	shared := mit("Shared Fixture Authors")
	if n := bytes.Count(text, []byte(shared)); n != 1 {
		t.Errorf("identical licence text: want it once, got %d copies", n)
	}
	for _, owner := range []string{"example.com/mita@v1.0.0: LICENSE", "example.com/mitb@v1.0.0: LICENSE"} {
		if !bytes.Contains(text, []byte(owner)) {
			t.Errorf("shared text does not name %s", owner)
		}
	}
	if !bytes.Contains(text, []byte(mit("Other Fixture Authors"))) {
		t.Error("a licence with a distinct copyright holder must keep its own text")
	}
}

func TestApply_MissingLicenceIsReported(t *testing.T) {
	f := newFixture(t, true)
	mods := collectFixture(t, f)
	rev := fixtureReview()
	rev.Modules["example.com/unlicensed"] = []string{"MIT"}
	problems := strings.Join(rev.apply(mods), "\n")
	if !strings.Contains(problems, "example.com/unlicensed@v1.0.0: no licence file found") {
		t.Errorf("want a missing-licence problem, got %q", problems)
	}
}

func TestApply_UnreviewedAndUnknownLicences(t *testing.T) {
	f := newFixture(t, false)
	mods := collectFixture(t, f)
	rev := fixtureReview()
	delete(rev.Modules, "example.com/mita")
	rev.Modules["example.com/mitc"] = []string{"Unknown"}
	problems := strings.Join(rev.apply(mods), "\n")
	for _, want := range []string{
		"example.com/mita@v1.0.0: not in the licence review record",
		`example.com/mitc@v1.0.0: licence "Unknown" is not accepted`,
	} {
		if !strings.Contains(problems, want) {
			t.Errorf("want problem %q, got %q", want, problems)
		}
	}
}

func TestCollect_TestOnlyDependencyExcluded(t *testing.T) {
	f := newFixture(t, false)
	if m := moduleByPath(collectFixture(t, f), "example.com/testonly"); m != nil {
		t.Errorf("test-only dependency must not be attributed as distributed: %+v", m)
	}
}

func TestCollect_ReplacedModule(t *testing.T) {
	f := newFixture(t, false)
	m := moduleByPath(collectFixture(t, f), "example.com/orig")
	if m == nil || m.Replace == nil || m.Replace.Path != "../mods/replacement" {
		t.Fatalf("orig: want replacement recorded, got %+v", m)
	}
	if len(m.Files) != 1 || m.Files[0].Path != "COPYING" {
		t.Errorf("orig: licence must come from the replacement, got %+v", m.Files)
	}
}

func TestGenerate_StableOutput(t *testing.T) {
	f := newFixture(t, false)
	inv1, text1 := render(t, f)
	inv2, text2 := render(t, f)
	j1, _ := inv1.jsonBytes()
	j2, _ := inv2.jsonBytes()
	if !bytes.Equal(text1, text2) || !bytes.Equal(j1, j2) {
		t.Fatal("two runs over the same input differ")
	}
	for i := 1; i < len(inv1.Modules); i++ {
		if inv1.Modules[i-1].key() >= inv1.Modules[i].key() {
			t.Errorf("modules not sorted: %s before %s", inv1.Modules[i-1].key(), inv1.Modules[i].key())
		}
	}
	if bytes.Contains(j1, []byte(f.root)) || bytes.Contains(text1, []byte(f.root)) {
		t.Error("output contains an absolute workstation path")
	}
}

func TestCheckBinary_PublishedBinaryIsCovered(t *testing.T) {
	f := newFixture(t, false)
	inv, _ := render(t, f)
	bin := filepath.Join(t.TempDir(), "app")
	cmd := exec.Command("go", "build", "-o", bin, "./cmd/app")
	cmd.Dir = f.main
	cmd.Env = append(os.Environ(), f.runner().Env...)
	cmd.Env = append(cmd.Env, "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build fixture: %v\n%s", err, out)
	}
	problems, err := checkBinary(bin, inv, "example.com/fixture")
	if err != nil || len(problems) != 0 {
		t.Fatalf("covered binary: err %v, problems %v", err, problems)
	}
	if p, err := platformOf(bin); err != nil || p.CGO != "0" || p.GOOS == "" || p.GOARCH == "" {
		t.Errorf("platform of the fixture binary: %+v, %v", p, err)
	}
	if _, err := checkBinary(filepath.Join(f.main, "go.mod"), inv, "example.com/fixture"); err == nil {
		t.Error("a file that is not a Go binary must be an error")
	}
	// Drop one module from the inventory: the binary is no longer covered.
	var kept []*Module
	for _, m := range inv.Modules {
		if m.Path != "example.com/mitc" {
			kept = append(kept, m)
		}
	}
	inv.Modules = kept
	problems, err = checkBinary(bin, inv, "example.com/fixture")
	if err != nil || len(problems) != 1 || !strings.Contains(problems[0], "example.com/mitc") {
		t.Fatalf("uncovered binary: err %v, problems %v", err, problems)
	}
}

func TestInventory_WriteIncludesProjectLicence(t *testing.T) {
	f := newFixture(t, false)
	inv, _ := render(t, f)
	dir := t.TempDir()
	if err := inv.write(dir, []byte("project licence\n")); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{NoticesFile, InventoryFile, ProjectFile} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	back, err := readInventory(filepath.Join(dir, InventoryFile))
	if err != nil || len(back.Modules) != len(inv.Modules) {
		t.Fatalf("round trip: %v", err)
	}
}

func TestClassifierReport_ComparedWithReview(t *testing.T) {
	mods := []*Module{{Path: "example.com/a"}, {Path: "example.com/a/v2"}, {Path: "example.com/b"}}
	csv := strings.Join([]string{
		"example.com/a,https://example.com/a/LICENSE,MIT",
		"example.com/a/v2/sub,https://example.com/a/v2/LICENSE,Apache-2.0",
		"example.com/b/x,https://example.com/b/LICENSE,Unknown",
		"example.com/unused,https://example.com/unused/LICENSE,MIT",
	}, "\n")
	got, err := classifierReport(strings.NewReader(csv), mods)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(got["example.com/a/v2"], ",") != "Apache-2.0" || strings.Join(got["example.com/a"], ",") != "MIT" {
		t.Errorf("nested module mapping: %v", got)
	}
	rev := &Review{Accepted: []string{"MIT", "Apache-2.0"}, Modules: map[string][]string{
		"example.com/a": {"MIT"}, "example.com/a/v2": {"Apache-2.0"}, "example.com/b": {"MIT"},
	}}
	problems := rev.compare(got, mods)
	if len(problems) != 1 || !strings.Contains(problems[0], "example.com/b: classifier reports Unknown") {
		t.Errorf("want one mismatch for example.com/b, got %v", problems)
	}
	if _, err := classifierReport(strings.NewReader("not,csv"), mods); err == nil {
		t.Error("malformed classifier output must be an error")
	}
}

func TestMergeInventories_UnionKeepsComponentPlatforms(t *testing.T) {
	a := &Inventory{Component: "a", Platforms: []string{"linux/amd64"}, Modules: []*Module{{Path: "m", Version: "v1", Platforms: []string{"linux/amd64"}}}}
	b := &Inventory{Component: "b", Platforms: []string{"darwin/arm64"}, Modules: []*Module{{Path: "m", Version: "v1", Platforms: []string{"darwin/arm64"}}, {Path: "n", Version: "v2", Platforms: []string{"darwin/arm64"}}}}
	u := mergeInventories("all", []*Inventory{b, a})
	if len(u.Modules) != 2 || strings.Join(u.Modules[0].Platforms, ",") != "a:linux/amd64,b:darwin/arm64" {
		t.Fatalf("union: %+v", u.Modules[0])
	}
}

func TestParsePlatform(t *testing.T) {
	p, err := ParsePlatform("linux/amd64+cgo")
	if err != nil || p.CGO != "1" || p.String() != "linux/amd64+cgo" {
		t.Errorf("got %+v, %v", p, err)
	}
	if _, err := ParsePlatform("linux"); err == nil {
		t.Error("want an error for a platform without an architecture")
	}
}

func TestSelectComponents(t *testing.T) {
	got, err := selectComponents(allComponents(), releaseComponents(), []string{"manager"}, []string{"linux/arm64"})
	if err != nil || len(got) != 1 || len(got[0].Platforms) != 1 || got[0].Platforms[0].GOARCH != "arm64" {
		t.Fatalf("got %+v, %v", got, err)
	}
	if _, err := selectComponents(allComponents(), releaseComponents(), []string{"nope"}, nil); err == nil {
		t.Error("want an error for an unknown component")
	}
}

// TestReleaseComponentsMatchWorkflow keeps releaseComponents in step with
// the release workflow and the image Dockerfiles: the CLI tools it builds,
// the images whose contents it verifies, and the component each Dockerfile
// generates attribution for.
func TestReleaseComponentsMatchWorkflow(t *testing.T) {
	wf, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "release.yml"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(wf)
	comps := map[string]Component{}
	for _, c := range releaseComponents() {
		comps[c.Name] = c
	}
	var cli []string
	for _, p := range comps["cli"].Packages {
		cli = append(cli, strings.TrimPrefix(p, "./cmd/"))
	}
	if want := "for tool in " + strings.Join(cli, " ") + "; do"; !strings.Contains(text, want) {
		t.Errorf("release.yml does not build the CLI tools %v (want %q)", cli, want)
	}
	var images []string
	for _, c := range releaseComponents() {
		if c.Name != "cli" {
			images = append(images, c.Name)
		}
	}
	if want := "component: [manager, provider-libvirt, provider-vsphere, provider-proxmox]"; !strings.Contains(text, want) {
		t.Errorf("release.yml verify-images matrix changed; want %q", want)
	}
	dockerfiles := map[string]string{
		"manager":          filepath.Join("..", "..", "build", "Dockerfile.manager"),
		"provider-libvirt": filepath.Join("..", "..", "cmd", "provider-libvirt", "Dockerfile"),
		"provider-proxmox": filepath.Join("..", "..", "cmd", "provider-proxmox", "Dockerfile"),
		"provider-vsphere": filepath.Join("..", "..", "cmd", "provider-vsphere", "Dockerfile"),
	}
	for _, name := range images {
		df, ok := dockerfiles[name]
		if !ok {
			t.Errorf("no Dockerfile known for image component %s", name)
			continue
		}
		b, err := os.ReadFile(df)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(b), "-component "+name+" -binary ") ||
			!strings.Contains(string(b), "/out/licenses/"+name+"/ /usr/share/licenses/virtrigaud/") {
			t.Errorf("%s does not generate and copy the attribution of %s", df, name)
		}
	}
}
