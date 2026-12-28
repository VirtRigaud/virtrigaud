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

package devgate

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// These tests run shell steps of the development-artefact workflow itself, on
// small made-up files, to show that its checks refuse what they should. Nothing
// is fetched, signed or published, and `gh` is a stand-in.

// workflowRun runs steps of the workflow in one directory, as one job would.
type workflowRun struct {
	t   *testing.T
	dir string
	// values are what the expressions in a step's env stand for.
	values map[string]string
	// env is the runner's environment.
	env []string
}

// step runs the named step of job in dir (relative to r.dir) and returns its
// outputs, what it said and whether it succeeded.
func (r workflowRun) step(job, name, dir string) (map[string]string, string, bool) {
	r.t.Helper()
	var wf devWorkflow
	if err := parseWorkflow(readDevWorkflow(r.t), &wf); err != nil {
		r.t.Fatal(err)
	}
	i := slices.IndexFunc(wf.Jobs[job].Steps, func(s devStep) bool { return s.Name == name })
	if i < 0 {
		r.t.Fatalf("job %s has no step %q", job, name)
	}
	s := wf.Jobs[job].Steps[i]
	output := filepath.Join(r.t.TempDir(), "output")
	env := append(slices.Clone(os.Environ()), "GITHUB_OUTPUT="+output, "RUNNER_TEMP="+r.dir)
	env = append(env, r.env...)
	for k, v := range s.Env {
		for expr, value := range r.values {
			v = strings.ReplaceAll(v, "${{ "+expr+" }}", value)
		}
		if strings.Contains(v, "${{") {
			r.t.Fatalf("job %s step %q: %s=%s has no value here", job, name, k, v)
		}
		env = append(env, k+"="+v)
	}
	cmd := exec.Command("bash", "--noprofile", "--norc", "-eo", "pipefail", "-c", s.Run) // #nosec G204 -- a step of the workflow under test
	cmd.Dir, cmd.Env = filepath.Join(r.dir, dir, s.WorkingDirectory), env
	said, err := cmd.CombinedOutput()
	data, readErr := os.ReadFile(output) // #nosec G304 -- a file of this test
	if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
		r.t.Fatal(readErr)
	}
	return parseOutputs(r.t, string(data)), string(said), err == nil
}

// parseOutputs reads a GITHUB_OUTPUT file as the runner does.
func parseOutputs(t *testing.T, text string) map[string]string {
	t.Helper()
	out := map[string]string{}
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	for i := 0; i < len(lines); i++ {
		if key, end, ok := strings.Cut(lines[i], "<<"); ok {
			n := slices.Index(lines[i+1:], end)
			if n < 0 {
				t.Fatalf("the output %s has no end", key)
			}
			out[key] = strings.Join(lines[i+1:i+1+n], "\n")
			i += n + 1
		} else if key, value, ok := strings.Cut(lines[i], "="); ok {
			out[key] = value
		} else if lines[i] != "" {
			t.Fatalf("not an output: %q", lines[i])
		}
	}
	return out
}

// put writes a file below dir, and its directories.
func put(t *testing.T, dir, name, content string) {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func sumOf(content string) string {
	s := sha256.Sum256([]byte(content))
	return hex.EncodeToString(s[:])
}

// repoRoot is the repository's absolute path.
func repoRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	return root
}

// needTools skips a test on a machine without tools; in CI they are required.
func needTools(t *testing.T, tools ...string) {
	t.Helper()
	for _, tool := range tools {
		if _, err := exec.LookPath(tool); err != nil {
			if os.Getenv("CI") != "" {
				t.Fatalf("%s is required", tool)
			}
			t.Skipf("%s is not installed", tool)
		}
	}
}

// The first step of the workflow refuses a run that was started from
// anything but the tag.
func TestDevWorkflowRefusesAnotherRef(t *testing.T) {
	const tag = "v0.6.0-beta.1"
	for ref, want := range map[string]bool{
		"refs/tags/" + tag:         true,
		"refs/heads/main":          false,
		"refs/heads/" + tag:        false,
		"refs/tags/v0.6.0-beta.10": false,
		"refs/tags/v0.6.0":         false,
		tag:                        false,
		"":                         false,
	} {
		r := workflowRun{t: t, dir: t.TempDir(), values: map[string]string{"inputs.tag": tag}, env: []string{"GITHUB_REF=" + ref}}
		if _, _, ok := r.step("prepare", "Refuse a run that was not started from the tag", ""); ok != want {
			t.Errorf("a run from %q: accepted %v, want %v", ref, ok, want)
		}
	}
}

// Every tag that hack/release-dev-artefacts.txt does not list is refused, so
// neither a rehearsal nor publish=true gets past prepare: the step that
// classifies the tag fails and never says dev_artefacts=true, and every other
// job is gated on that (checkDevRules). A tag listed later is left out.
func TestDevWorkflowRefusesEveryUnlistedTag(t *testing.T) {
	list, err := readRel(filepath.Join("..", ".."), "hack/release-dev-artefacts.txt")
	if err != nil {
		t.Fatal(err)
	}
	listed := map[string]bool{}
	for _, l := range strings.Split(list, "\n") {
		if l = strings.TrimSpace(l); l != "" && !strings.HasPrefix(l, "#") {
			listed[l] = true
		}
	}
	tags := []string{"v0.4.3", "v0.5.0", "v0.5.0-beta.1", "v0.5.0-beta.2", "v0.5.0-beta.3", "v0.5.0-rc1", "v0.6.0-beta.1",
		"v1.0.0-alpha.1", "latest", "main", "", "v0.5", "v0.5.0-dev", "#", "# No tag is listed yet.", "v0.5.0-beta.2 ", "--help"}
	// Every release tag this clone has (a shallow one may have none).
	if out, err := exec.Command("git", "tag", "--list", "v*").Output(); err == nil {
		tags = append(tags, strings.Fields(string(out))...)
	}
	for _, tag := range tags {
		if listed[tag] {
			continue
		}
		r := workflowRun{t: t, dir: repoRoot(t), values: map[string]string{"inputs.tag": tag}}
		out, _, ok := r.step("prepare", "Check that the tag may have development artefacts", "")
		if ok || out["dev_artefacts"] == "true" {
			t.Errorf("the tag %q is not listed but was accepted (%q)", tag, out)
		}
	}
}

// The owner in the image names is lowercase whatever the login is.
func TestDevWorkflowLowercasesTheOwner(t *testing.T) {
	r := workflowRun{t: t, dir: t.TempDir(), env: []string{"GITHUB_REPOSITORY_OWNER=VirtRigaud"}}
	if out, _, ok := r.step("prepare", "Lowercase the owner (GHCR names are lowercase)", ""); !ok || out["owner"] != "virtrigaud" {
		t.Fatalf("got %q (%v)", out, ok)
	}
}

// buildFixture writes a build as the build jobs keep it, below dir/a.
func buildFixture(t *testing.T, dir string) {
	t.Helper()
	for _, name := range []string{"preview/manager-dev-linux-amd64", "preview/vrtg-dev-linux-amd64", "preview/BUILD-INFO-dev.txt",
		"preview/checksums-dev.txt", "bundle/virtrigaud-host-dev.raw", "bundle/virtrigaud-host-dev.tar.gz",
		"images/manager-dev-image.oci.tar", "images/provider-cloudhypervisor-dev-image.oci.tar"} {
		put(t, filepath.Join(dir, "a"), name, "content of "+name+"\n")
	}
}

// The jobs that use the build refuse one that is not what compare recorded.
func TestDevWorkflowRefusesAnotherBuild(t *testing.T) {
	compared := t.TempDir()
	buildFixture(t, compared)
	recorded, said, ok := workflowRun{t: t, dir: compared}.step("compare", "Record the digests of the files", "")
	if !ok || strings.Count(recorded["files"], "\n") != 4 || strings.Count(recorded["archives"], "\n") != 1 {
		t.Fatalf("compare recorded %q: %s", recorded, said)
	}
	values := map[string]string{"needs.compare.outputs.files": recorded["files"], "needs.compare.outputs.archives": recorded["archives"]}
	changes := map[string]struct {
		change func(t *testing.T, dir string)
		ok     bool
	}{
		"nothing":           {func(*testing.T, string) {}, true},
		"a changed program": {func(t *testing.T, d string) { put(t, d, "a/preview/vrtg-dev-linux-amd64", "x") }, false},
		"another program":   {func(t *testing.T, d string) { put(t, d, "a/preview/extra-dev-linux-amd64", "x") }, false},
		"a changed record":  {func(t *testing.T, d string) { put(t, d, "a/preview/BUILD-INFO-dev.txt", "x") }, false},
		"a changed bundle":  {func(t *testing.T, d string) { put(t, d, "a/bundle/virtrigaud-host-dev.raw", "x") }, false},
		"another bundle":    {func(t *testing.T, d string) { put(t, d, "a/bundle/other", "x") }, false},
		"a changed image":   {func(t *testing.T, d string) { put(t, d, "a/images/manager-dev-image.oci.tar", "x") }, false},
		"another image":     {func(t *testing.T, d string) { put(t, d, "a/images/other", "x") }, false},
		"a missing image": {func(t *testing.T, d string) {
			if err := os.Remove(filepath.Join(d, "a/images/manager-dev-image.oci.tar")); err != nil {
				t.Fatal(err)
			}
		}, false},
	}
	for name, c := range changes {
		for _, job := range []string{"attribute-and-sbom", "assemble"} {
			dir := t.TempDir()
			buildFixture(t, dir)
			c.change(t, dir)
			if _, said, ok := (workflowRun{t: t, dir: dir, values: values}).step(job, "Check that this is the build that was compared", ""); ok != c.ok {
				t.Errorf("%s: %s: accepted %v, want %v: %s", job, name, ok, c.ok, said)
			}
		}
	}
	// Nothing recorded accepts nothing.
	empty := map[string]string{"needs.compare.outputs.files": "", "needs.compare.outputs.archives": ""}
	if _, _, ok := (workflowRun{t: t, dir: compared, values: empty}).step("assemble", "Check that this is the build that was compared", ""); ok {
		t.Error("a build was accepted although nothing was recorded")
	}
}

// signedFixture writes a file set and its checksums below dir/dev-files, and
// returns what the job outputs say of it.
func signedFixture(t *testing.T, dir string, files map[string]string) map[string]string {
	t.Helper()
	var sums, build, attribution, sboms []string
	for _, name := range slices.Sorted(maps.Keys(files)) {
		put(t, filepath.Join(dir, "dev-files"), name, files[name])
		line := sumOf(files[name]) + "  " + name
		sums = append(sums, line)
		switch {
		case strings.HasPrefix(name, "sbom-"):
			sboms = append(sboms, line)
		case strings.HasSuffix(name, "-dev"):
			attribution = append(attribution, line)
		default:
			build = append(build, line)
		}
	}
	list := strings.Join(sums, "\n") + "\n"
	put(t, filepath.Join(dir, "dev-files"), "checksums-dev.txt", list)
	return map[string]string{
		"needs.assemble.outputs.checksums":             sumOf(list),
		"needs.compare.outputs.files":                  strings.Join(build, "\n"),
		"needs.attribute-and-sbom.outputs.attribution": strings.Join(attribution, "\n"),
		"needs.attribute-and-sbom.outputs.sboms":       strings.Join(sboms, "\n"),
	}
}

// devFixtureFiles are made-up files to sign.
var devFixtureFiles = map[string]string{"manager-dev-linux-amd64": "manager\n", "vrtg-dev-linux-amd64": "vrtg\n",
	"BUILD-INFO-dev.txt": "info\n", "LICENSE-dev": "licence\n", "sbom-dev-vrtg.spdx.json": "{}\n"}

// The jobs that sign, and the one that checks the release, accept exactly the
// files the comparison and the attribution recorded, and nothing else, even
// with a checksums-dev.txt that matches it.
func TestDevWorkflowSignsOnlyWhatWasCompared(t *testing.T) {
	changed := maps.Clone(devFixtureFiles)
	changed["vrtg-dev-linux-amd64"] = "another vrtg\n"
	more := maps.Clone(devFixtureFiles)
	more["extra-dev-linux-amd64"] = "extra\n"
	fewer := maps.Clone(devFixtureFiles)
	delete(fewer, "LICENSE-dev")
	for _, job := range []string{"sign-checksums", "provenance", "check-release"} {
		check := func(name string, want bool, values map[string]string, dir string) {
			t.Helper()
			if _, said, ok := (workflowRun{t: t, dir: dir, values: values}).step(job, "Check the files", ""); ok != want {
				t.Errorf("%s: %s: accepted %v, want %v: %s", job, name, ok, want, said)
			}
		}
		dir := t.TempDir()
		good := signedFixture(t, dir, devFixtureFiles)
		check("the files", true, good, dir)
		for name, files := range map[string]map[string]string{"a changed program": changed, "a file more": more, "a file fewer": fewer} {
			dir := t.TempDir()
			other := signedFixture(t, dir, files)
			check(name+", with its own checksums", false, good, dir)
			// Even when assemble vouches for them, the other jobs do not.
			values := maps.Clone(good)
			values["needs.assemble.outputs.checksums"] = other["needs.assemble.outputs.checksums"]
			check(name+", accepted by assemble", false, values, dir)
		}
		put(t, filepath.Join(dir, "dev-files"), "stray", "x")
		check("a file that is not listed", false, good, dir)
		dir = t.TempDir()
		signedFixture(t, dir, devFixtureFiles)
		put(t, filepath.Join(dir, "dev-files"), "vrtg-dev-linux-amd64", "x")
		check("a changed file with the old checksums", false, good, dir)
		for out := range good {
			dir := t.TempDir()
			values := maps.Clone(signedFixture(t, dir, devFixtureFiles))
			values[out] = ""
			check("no "+out, false, values, dir)
		}
	}
}

// The provenance statement has exactly the fields of its build type.
func TestDevWorkflowProvenanceStatement(t *testing.T) {
	needTools(t, "jq")
	dir := t.TempDir()
	signedFixture(t, dir, devFixtureFiles)
	const tag = "v0.6.0-beta.1"
	commit := strings.Repeat("ab", 20)
	r := workflowRun{t: t, dir: dir,
		values: map[string]string{"github.repository": "VirtRigaud/virtrigaud", "inputs.tag": tag, "inputs.publish": "false"},
		env: []string{"GITHUB_SERVER_URL=https://github.com", "GITHUB_REPOSITORY=VirtRigaud/virtrigaud", "GITHUB_REF=refs/tags/" + tag,
			"GITHUB_SHA=" + commit, "GITHUB_EVENT_NAME=workflow_dispatch", "GITHUB_ACTOR_ID=11", "GITHUB_REPOSITORY_ID=22",
			"GITHUB_REPOSITORY_OWNER_ID=33", "GITHUB_RUN_ID=44", "GITHUB_RUN_ATTEMPT=2"}}
	if _, said, ok := r.step("provenance", "Write the statement", ""); !ok {
		t.Fatal(said)
	}
	data, err := os.ReadFile(filepath.Join(dir, "statement.json")) // #nosec G304 -- a file of this test
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	type m = map[string]any
	var subjects []any
	list, err := os.ReadFile(filepath.Join(dir, "dev-files", "checksums-dev.txt")) // #nosec G304 -- a file of this test
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range slices.Sorted(maps.Keys(devFixtureFiles)) {
		subjects = append(subjects, m{"name": name, "digest": m{"sha256": sumOf(devFixtureFiles[name])}})
	}
	subjects = append(subjects, m{"name": "checksums-dev.txt", "digest": m{"sha256": sumOf(string(list))}})
	const repo = "https://github.com/VirtRigaud/virtrigaud"
	want := m{
		"_type":         "https://in-toto.io/Statement/v1",
		"subject":       subjects,
		"predicateType": "https://slsa.dev/provenance/v1",
		"predicate": m{
			"buildDefinition": m{
				"buildType": "https://slsa-framework.github.io/github-actions-buildtypes/workflow/v1",
				"externalParameters": m{
					"inputs":   m{"tag": tag, "publish": "false"},
					"workflow": m{"ref": "refs/tags/" + tag, "repository": repo, "path": devReleaseWorkflow},
				},
				"internalParameters": m{"github": m{"actor_id": "11", "event_name": "workflow_dispatch",
					"repository_id": "22", "repository_owner_id": "33"}},
				"resolvedDependencies": []any{m{"uri": "git+" + repo + "@refs/tags/" + tag, "digest": m{"gitCommit": commit}}},
			},
			"runDetails": m{
				"builder":  m{"id": repo + "/" + devReleaseWorkflow + "@refs/tags/" + tag},
				"metadata": m{"invocationId": repo + "/actions/runs/44/attempts/2"},
			},
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("the statement is\n%s\nit differs in %q", data, workflowDiff("statement", want, got))
	}
}

// The upload job uploads only the files and only to the release that were
// checked.
func TestDevWorkflowUploadsOnlyToTheCheckedRelease(t *testing.T) {
	needTools(t, "jq")
	const release = `{"id":7,"tag_name":"v0.6.0-beta.1","name":"n","body":"b","draft":false,"prerelease":true,"updated_at":"1",` +
		`"assets":[{"id":2,"name":"b","size":1,"digest":"sha256:b","state":"uploaded","updated_at":"1","download_count":3},` +
		`{"id":1,"name":"a","size":1,"digest":"sha256:a","state":"uploaded","updated_at":"1","download_count":0}]}`
	files := maps.Clone(devFixtureFiles)
	files["checksums-dev.txt.bundle"], files["provenance-dev.sigstore.json"] = "bundle\n", "provenance\n"
	setup := func(t *testing.T) workflowRun {
		dir := t.TempDir()
		values := signedFixture(t, dir, devFixtureFiles)
		put(t, dir, "dev-files/checksums-dev.txt.bundle", files["checksums-dev.txt.bundle"])
		put(t, dir, "dev-files/provenance-dev.sigstore.json", files["provenance-dev.sigstore.json"])
		put(t, dir, "before/release.json", release)
		put(t, dir, "before/latest.json", `{"id":3,"tag_name":"v0.4.3"}`)
		values["github.token"], values["inputs.tag"] = "none", "v0.6.0-beta.1"
		values["needs.sign-checksums.outputs.bundle"] = sumOf(files["checksums-dev.txt.bundle"])
		values["needs.provenance.outputs.provenance"] = sumOf(files["provenance-dev.sigstore.json"])
		// A stand-in for gh: it answers from files and records an upload.
		put(t, dir, "bin/gh", `#!/bin/bash
case "$1 $2" in
"api repos/o/r/releases/latest") jq -r .id "${RUNNER_TEMP}/now/latest.json" ;;
"api repos/o/r/releases/7") cat "${RUNNER_TEMP}/now/release.json" ;;
"release upload") echo "$*" >"${RUNNER_TEMP}/uploaded" ;;
*) echo "unexpected: gh $*" >&2; exit 1 ;;
esac
`)
		if err := os.Chmod(filepath.Join(dir, "bin/gh"), 0o700); err != nil { // #nosec G302 -- a program of this test
			t.Fatal(err)
		}
		put(t, dir, "now/release.json", release)
		put(t, dir, "now/latest.json", `{"id":3}`)
		r := workflowRun{t: t, dir: dir, values: values, env: []string{"GITHUB_REPOSITORY=o/r",
			"PATH=" + filepath.Join(dir, "bin") + string(os.PathListSeparator) + os.Getenv("PATH")}}
		for _, step := range []string{"Record the files to upload", "Record its state"} {
			out, said, ok := r.step("check-release", step, "")
			if !ok {
				t.Fatal(said)
			}
			for k, v := range out {
				values["needs.check-release.outputs."+k] = v
			}
		}
		return r
	}
	for name, c := range map[string]struct {
		file, old, new string
		step           string
		ok             bool
	}{
		"nothing changed":        {step: "Upload to the release that was checked", ok: true},
		"a download":             {"now/release.json", `"download_count":3`, `"download_count":4`, "Upload to the release that was checked", true},
		"new notes":              {"now/release.json", `"body":"b"`, `"body":"x"`, "Upload to the release that was checked", false},
		"no prerelease any more": {"now/release.json", `"prerelease":true`, `"prerelease":false`, "Upload to the release that was checked", false},
		"a replaced asset":       {"now/release.json", `"digest":"sha256:a"`, `"digest":"sha256:c"`, "Upload to the release that was checked", false},
		"a new asset":            {"now/release.json", `"assets":[`, `"assets":[{"id":9,"name":"vrtg-dev-linux-amd64"},`, "Upload to the release that was checked", false},
		"another latest release": {"now/latest.json", "3", "7", "Upload to the release that was checked", false},
		"an unreadable release":  {"now/release.json", "{", "", "Upload to the release that was checked", false},
		"the files":              {step: "Check the files", ok: true},
		"a changed file":         {"dev-files/vrtg-dev-linux-amd64", "vrtg", "x", "Check the files", false},
		"a changed signature":    {"dev-files/checksums-dev.txt.bundle", "bundle", "x", "Check the files", false},
		"a changed provenance":   {"dev-files/provenance-dev.sigstore.json", "provenance", "x", "Check the files", false},
		"changed checksums":      {"dev-files/checksums-dev.txt", "  vrtg", "  other", "Check the files", false},
	} {
		t.Run(name, func(t *testing.T) {
			r := setup(t)
			if c.file != "" {
				p := filepath.Join(r.dir, c.file)
				data, err := os.ReadFile(p) // #nosec G304 -- a file of this test
				if err != nil || !strings.Contains(string(data), c.old) {
					t.Fatalf("%s: nothing to change (%v)", c.file, err)
				}
				put(t, r.dir, c.file, strings.Replace(string(data), c.old, c.new, 1))
			}
			_, said, ok := r.step(devUploadJob, c.step, "")
			if ok != c.ok {
				t.Errorf("accepted %v, want %v: %s", ok, c.ok, said)
			}
			uploaded, err := os.ReadFile(filepath.Join(r.dir, "uploaded"))
			if c.step == "Check the files" {
				return
			}
			if (err == nil) != c.ok {
				t.Fatalf("uploaded %q, want an upload: %v", uploaded, c.ok)
			}
			if err == nil {
				for name := range files {
					if !strings.Contains(string(uploaded), "dev-files/"+name) {
						t.Errorf("%s was not uploaded: %s", name, uploaded)
					}
				}
			}
		})
	}
	// A snapshot that cannot be read records nothing.
	for _, f := range []string{"before/release.json", "before/latest.json"} {
		r := setup(t)
		put(t, r.dir, f, "not JSON")
		if out, _, ok := r.step("check-release", "Record its state", ""); ok {
			t.Errorf("an unreadable %s was recorded: %q", f, out)
		}
	}
	// verify-upload refuses another file set or another "before".
	r := setup(t)
	const step = "Check that these are the files and the release that were checked"
	if _, said, ok := r.step("verify-upload", step, ""); !ok {
		t.Fatal(said)
	}
	for _, f := range []string{"before/release.json", "dev-files/LICENSE-dev"} {
		r := setup(t)
		put(t, r.dir, f, "x")
		if _, _, ok := r.step("verify-upload", step, ""); ok {
			t.Errorf("verify-upload accepts a changed %s", f)
		}
	}
}

// The push job refuses a tag with other content, accepts the same image
// again, and takes only the registry's two answers for "missing" as missing.
func TestDevWorkflowNeverMovesAnImageTag(t *testing.T) {
	needTools(t, "jq")
	const step = "Check that no tag exists with other content"
	for name, c := range map[string]struct {
		there, says string
		ok          bool
	}{
		"no such tag":        {"", `level=fatal msg="Error parsing image name: reading manifest v0-dev in ghcr.io/o/p: manifest unknown"`, true},
		"no such repository": {"", `level=fatal msg="Error parsing image name: reading manifest v0-dev in ghcr.io/o/p: name unknown: repository name not known to registry"`, true},
		"the same image":     {"image", "", true},
		"another image":      {"other", "", false},
		"denied":             {"", `level=fatal msg="Error parsing image name: denied: denied"`, false},
		"a server error":     {"", `level=fatal msg="Error parsing image name: received unexpected HTTP status: 500 Internal Server Error"`, false},
		"host not found":     {"", `level=fatal msg="dial tcp: lookup ghcr.io: no such host, not found"`, false},
		"only quoted":        {"", `level=fatal msg="proxy: manifest unknown to me"`, false},
		"no message":         {"", "", false},
	} {
		dir := t.TempDir()
		put(t, dir, "bin/skopeo", fmt.Sprintf(`#!/bin/bash
case "$3" in
oci-archive:*) printf image ;;
*) [[ -n %q ]] || { echo '%s' >&2; exit 1; }; printf %%s %q ;;
esac
`, c.there, c.says, c.there))
		if err := os.Chmod(filepath.Join(dir, "bin/skopeo"), 0o700); err != nil { // #nosec G302 -- a program of this test
			t.Fatal(err)
		}
		images := fmt.Sprintf(`{"manager":"sha256:%[1]s","provider-cloudhypervisor":"sha256:%[1]s"}`, sumOf("image"))
		r := workflowRun{t: t, dir: dir, env: []string{"PATH=" + filepath.Join(dir, "bin") + string(os.PathListSeparator) + os.Getenv("PATH")},
			values: map[string]string{"needs.prepare.outputs.owner": "o", "inputs.tag": "v0", "needs.compare.outputs.images": images}}
		if _, said, ok := r.step(devPushJob, step, ""); ok != c.ok {
			t.Errorf("%s: accepted %v, want %v: %s", name, ok, c.ok, said)
		}
	}
}
