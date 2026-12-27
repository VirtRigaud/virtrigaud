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
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
)

// launcherNames are the names that mark a build of the per-host agent's
// launcher, of the helper that pins it, or of the static artefacts its
// profiles run (the qemu-img built here, the pinned Cloud Hypervisor release
// and firmware; development builds only): their programs, scripts and make
// targets.
var launcherNames = []string{"vrtg-launcher", "hack/launcher", "launcher-toolchain", "build-launcher",
	"verify-launcher", "test-launcher", "launcher-mutation", "generate-launcher-profiles", "launcher/codegen",
	"qemu-img-static", "build-qemu-img", "verify-qemu-img", "launcher/artefact", "bin/qemu-img",
	"cloud-hypervisor-static", "bin/cloud-hypervisor", "vrtg-helper", "helper-nocgo", "build-helper"}

// devTestJob is the one CI job allowed to build and test the launcher; it
// ships nothing.
const devTestJob = "test-dev"

// releaseRootTargets are the Makefile targets release builds use, besides
// those the release workflows call by name.
var releaseRootTargets = []string{"build", "build-installer", "docker-build", "docker-build-multiplatform",
	"docker-push", "docker-buildx", "docker-buildx-providers", "gen-helm-crds", "manifests", "generate"}

// withoutJob returns a workflow without the job named job (the lines from
// "  <job>:" to the next job or top-level key).
func withoutJob(workflow, job string) (string, bool) {
	lines := strings.Split(workflow, "\n")
	var out []string
	in, found := false, false
	jobKey := regexp.MustCompile(`^  [A-Za-z0-9_-]+:\s*$`)
	for _, l := range lines {
		switch {
		case l == "  "+job+":":
			in, found = true, true
			continue
		case in && (jobKey.MatchString(l) || (l != "" && !strings.HasPrefix(l, " ") && !strings.HasPrefix(l, "#"))):
			in = false
		}
		if !in {
			out = append(out, l)
		}
	}
	return strings.Join(out, "\n"), found
}

// makeRule is one Makefile rule.
type makeRule struct {
	prereqs []string
	recipe  []string
}

var (
	ruleRE    = regexp.MustCompile(`^([A-Za-z0-9_./%-]+(?:\s+[A-Za-z0-9_./%-]+)*)\s*:([^=].*)?$`)
	subMakeRE = regexp.MustCompile(`(?:\$\(MAKE\)|\bmake)\s+((?:-[A-Za-z]\S*\s+)*)([A-Za-z0-9_ .-]+)`)
)

// parseMakefile returns the rules of a Makefile by target (a target with
// several rule lines gets their union).
func parseMakefile(text string) map[string]*makeRule {
	rules := map[string]*makeRule{}
	var cur []*makeRule
	for _, l := range strings.Split(text, "\n") {
		if strings.HasPrefix(l, "\t") {
			for _, r := range cur {
				r.recipe = append(r.recipe, l)
			}
			continue
		}
		m := ruleRE.FindStringSubmatch(l)
		if m == nil || strings.HasPrefix(l, ".PHONY") {
			if strings.TrimSpace(l) != "" && !strings.HasPrefix(l, "#") {
				cur = nil
			}
			continue
		}
		pre := m[2]
		if i := strings.Index(pre, "##"); i >= 0 {
			pre = pre[:i]
		}
		pre = strings.ReplaceAll(pre, "|", " ")
		cur = nil
		for _, t := range strings.Fields(m[1]) {
			r := rules[t]
			if r == nil {
				r = &makeRule{}
				rules[t] = r
			}
			r.prereqs = append(r.prereqs, strings.Fields(pre)...)
			cur = append(cur, r)
		}
	}
	return rules
}

// closure returns every target reachable from roots through prerequisites
// and recursive make calls in recipes, with the recipe lines of each.
func closure(rules map[string]*makeRule, roots []string) map[string][]string {
	out := map[string][]string{}
	queue := append([]string{}, roots...)
	for len(queue) > 0 {
		t := queue[0]
		queue = queue[1:]
		if _, seen := out[t]; seen {
			continue
		}
		r := rules[t]
		if r == nil {
			out[t] = nil
			continue
		}
		out[t] = r.recipe
		queue = append(queue, r.prereqs...)
		for _, l := range r.recipe {
			for _, m := range subMakeRE.FindAllStringSubmatch(l, -1) {
				queue = append(queue, strings.Fields(m[2])...)
			}
		}
	}
	return out
}

// launcherHits names every launcher name in text.
func launcherHits(text string) []string {
	var hits []string
	for _, n := range launcherNames {
		if strings.Contains(text, n) {
			hits = append(hits, n)
		}
	}
	return hits
}

// releaseClosureHits returns the launcher targets and recipe lines in the
// prerequisite closure of the release targets.
func releaseClosureHits(makefile string, roots []string) []string {
	var hits []string
	for t, recipe := range closure(parseMakefile(makefile), roots) {
		for _, h := range launcherHits(t) {
			hits = append(hits, "target "+t+" ("+h+")")
		}
		for _, l := range recipe {
			for _, h := range launcherHits(l) {
				hits = append(hits, "recipe of "+t+" ("+h+")")
			}
		}
	}
	sort.Strings(hits)
	return hits
}

// devReleaseWorkflow is the development-artefact workflow: the one workflow
// besides the CI development test job that may name the launcher, helper and
// Cloud Hypervisor scripts, because it ships only "-dev" artefacts under its
// own signing identity. It may still not name the build tag (the scripts it
// runs do; TestNoReleaseBuildUsesTheDevTag checks it like every workflow).
const devReleaseWorkflow = ".github/workflows/release-dev.yml"

// launcherExemptWorkflows are the workflows exempt from the launcher check.
// It must stay exactly devReleaseWorkflow (checkLauncherExemptions).
var launcherExemptWorkflows = []string{devReleaseWorkflow}

// checkLauncherExemptions refuses any exemption set other than exactly the
// development-artefact workflow: a second exempt workflow, or another one in
// its place, would let a release path build the launcher unchecked.
func checkLauncherExemptions(exempt []string) error {
	if len(exempt) != 1 || exempt[0] != devReleaseWorkflow {
		return fmt.Errorf("the launcher check exempts %v; it may exempt exactly %s", exempt, devReleaseWorkflow)
	}
	return nil
}

// buildFilePatterns are the globs, relative to the repository root, of the
// files release builds use besides the Makefile: Dockerfiles, goreleaser
// configs, workflows, composite actions and build/ files.
//
// The checks over these files read their text (and follow make calls into
// the Makefile closure); they do not follow a script a file runs into that
// script. A reference hidden behind such an indirection is caught only if
// the script name itself is one of the names checked.
var buildFilePatterns = []string{"Dockerfile*", ".goreleaser*", filepath.Join(".github", "workflows", "*"),
	filepath.Join(".github", "actions", "*", "action.y*ml"),
	filepath.Join("cmd", "*", "Dockerfile*"), filepath.Join("build", "*")}

// buildFiles returns the regular files under root that match
// buildFilePatterns, as slash-separated paths relative to root.
func buildFiles(root string) ([]string, error) {
	var out []string
	for _, pattern := range buildFilePatterns {
		matches, err := filepath.Glob(filepath.Join(root, pattern))
		if err != nil {
			return nil, fmt.Errorf("glob %s: %w", pattern, err)
		}
		for _, m := range matches {
			if info, err := os.Stat(m); err != nil || info.IsDir() {
				continue
			}
			rel, err := filepath.Rel(root, m)
			if err != nil {
				return nil, fmt.Errorf("relative path of %s: %w", m, err)
			}
			out = append(out, filepath.ToSlash(rel))
		}
	}
	return out, nil
}

// readRel reads the file at the slash-separated path rel under root.
func readRel(root, rel string) (string, error) {
	data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel))) // #nosec G304 -- a repository (or test copy) file
	if err != nil {
		return "", fmt.Errorf("read %s: %w", rel, err)
	}
	return string(data), nil
}

// isWorkflow reports whether rel is a GitHub workflow file.
func isWorkflow(rel string) bool {
	return strings.HasPrefix(rel, ".github/workflows/")
}

// isAction reports whether rel is a composite action of the repository.
func isAction(rel string) bool {
	return strings.HasPrefix(rel, ".github/actions/")
}

// makeCalls returns the make targets that text runs by name.
func makeCalls(text string) []string {
	var out []string
	for _, m := range subMakeRE.FindAllStringSubmatch(text, -1) {
		out = append(out, strings.Fields(m[2])...)
	}
	return out
}

// launcherReleaseHits returns every place under root where a release build
// path names the launcher: a build file (other than the exempt workflows, and
// the CI workflow's development test job), or a target or recipe line in the
// Makefile closure of the release targets and the targets the non-exempt
// workflows call. It returns the number of files checked too.
func launcherReleaseHits(root string, exempt []string) ([]string, int, error) {
	files, err := buildFiles(root)
	if err != nil {
		return nil, 0, err
	}
	roots := append([]string{}, releaseRootTargets...)
	var hits []string
	checked := 0
	for _, rel := range files {
		if slices.Contains(exempt, rel) {
			continue
		}
		text, err := readRel(root, rel)
		if err != nil {
			return nil, 0, err
		}
		if path.Base(rel) == "ci.yml" {
			var found bool
			if text, found = withoutJob(text, devTestJob); !found {
				return nil, 0, fmt.Errorf("%s has no %s job", rel, devTestJob)
			}
		} else if isWorkflow(rel) || isAction(rel) {
			roots = append(roots, makeCalls(text)...)
		}
		checked++
		for _, h := range launcherHits(text) {
			hits = append(hits, rel+" names "+h)
		}
	}
	makefile, err := readRel(root, "Makefile")
	if err != nil {
		return nil, 0, err
	}
	for _, h := range releaseClosureHits(makefile, roots) {
		hits = append(hits, "Makefile: "+h)
	}
	return hits, checked, nil
}

// No release build path builds or ships the per-host agent's launcher, its
// helper or its selftest program (development builds only): no Dockerfile,
// goreleaser config or workflow names them, except the CI workflow's
// development-build test job (which ships nothing) and the
// development-artefact workflow (which ships only "-dev" artefacts); and
// the prerequisite closure of the Makefile targets release builds use holds
// no launcher target or recipe.
func TestNoReleaseBuildShipsTheLauncher(t *testing.T) {
	root := filepath.Join("..", "..")
	if err := checkLauncherExemptions(launcherExemptWorkflows); err != nil {
		t.Fatal(err)
	}
	hits, checked, err := launcherReleaseHits(root, launcherExemptWorkflows)
	if err != nil {
		t.Fatal(err)
	}
	if checked == 0 {
		t.Fatal("found no build files to check")
	}
	for _, h := range hits {
		t.Errorf("%s: release builds must never build or ship the launcher", h)
	}
	makefile, err := os.ReadFile(filepath.Join(root, "Makefile"))
	if err != nil {
		t.Fatal(err)
	}
	rules := parseMakefile(string(makefile))
	for _, r := range []string{"build", "build-installer", "docker-build", "build-launcher", "test-launcher", "build-qemu-img",
		"verify-qemu-img", "build-helper"} {
		if rules[r] == nil {
			t.Fatalf("Makefile target %s not parsed", r)
		}
	}
}

// The exemption is exactly the development-artefact workflow: a second
// exempt workflow, another workflow in its place, or none is refused.
func TestLauncherExemptionIsOnlyTheDevWorkflow(t *testing.T) {
	if err := checkLauncherExemptions([]string{devReleaseWorkflow}); err != nil {
		t.Fatalf("the development-artefact workflow alone is refused: %v", err)
	}
	for name, exempt := range map[string][]string{
		"a second workflow": {devReleaseWorkflow, ".github/workflows/release.yml"},
		"another workflow":  {".github/workflows/release.yml"},
		"a near miss":       {".github/workflows/release-dev.yaml"},
		"none":              nil,
	} {
		if err := checkLauncherExemptions(exempt); err == nil {
			t.Errorf("%s: the exemption %v is accepted", name, exempt)
		}
	}
}

// copyBuildTree copies the Makefile and every build file of the repository
// into a temporary directory, so a test can mutate a copy and run a check on
// it; it returns that directory.
func copyBuildTree(t *testing.T) string {
	t.Helper()
	src := filepath.Join("..", "..")
	dst := t.TempDir()
	files, err := buildFiles(src)
	if err != nil {
		t.Fatal(err)
	}
	for _, rel := range append(files, "Makefile") {
		text, err := readRel(src, rel)
		if err != nil {
			t.Fatal(err)
		}
		writeRel(t, dst, rel, text)
	}
	return dst
}

// writeRel writes text to the slash-separated path rel under root.
func writeRel(t *testing.T, root, rel, text string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// appendRel appends text to the file at rel under root.
func appendRel(t *testing.T, root, rel, text string) {
	t.Helper()
	old, err := readRel(root, rel)
	if err != nil {
		t.Fatal(err)
	}
	writeRel(t, root, rel, old+text)
}

// The launcher check on a copy of the repository: the exempt workflow may
// name the launcher, the helper and Cloud Hypervisor scripts; the same step
// in the release workflow, or in a workflow that only looks like the exempt
// one, is caught.
func TestLauncherReleaseCheckOnRepositoryCopy(t *testing.T) {
	step := "\n  extra:\n    runs-on: ubuntu-24.04\n    steps:\n      - run: ./hack/launcher.sh check && ./hack/helper-nocgo.sh build && ./hack/cloud-hypervisor-static.sh install dl\n"
	exemptOnly := copyBuildTree(t)
	writeRel(t, exemptOnly, devReleaseWorkflow, "on:\n  workflow_dispatch:\njobs:"+step)
	if hits, _, err := launcherReleaseHits(exemptOnly, launcherExemptWorkflows); err != nil || len(hits) != 0 {
		t.Fatalf("the development-artefact workflow naming the launcher is reported: %v, %v", hits, err)
	}
	for name, rel := range map[string]string{
		"release.yml":        ".github/workflows/release.yml",
		"a near miss":        ".github/workflows/release-dev.yaml",
		"a new release":      ".github/workflows/release-2.yml",
		"a composite action": ".github/actions/build/action.yml",
	} {
		root := copyBuildTree(t)
		if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(rel))); err == nil {
			appendRel(t, root, rel, step)
		} else {
			writeRel(t, root, rel, "on:\n  push:\njobs:"+step)
		}
		if hits, _, err := launcherReleaseHits(root, launcherExemptWorkflows); err != nil || len(hits) == 0 {
			t.Errorf("%s: a launcher step is not seen (%v)", name, err)
		}
	}
	// Exempting a second workflow would hide the step: the exemption check
	// is what refuses it.
	root := copyBuildTree(t)
	appendRel(t, root, ".github/workflows/release.yml", step)
	widened := []string{devReleaseWorkflow, ".github/workflows/release.yml"}
	if hits, _, _ := launcherReleaseHits(root, widened); len(hits) != 0 {
		t.Fatalf("a widened exemption still reports: %v", hits)
	}
	if err := checkLauncherExemptions(widened); err == nil {
		t.Fatal("a widened exemption is accepted")
	}
}

// devChannelNames mark the development-artefact channel: its workflow, the
// scripts that build its artefacts, its tag list, its classifier, its image
// namespace and its image Dockerfiles. No release path may name any of them.
var devChannelNames = []string{"release-dev.yml", "release-dev-artefacts", "classify-dev", "build-dev-preview",
	"build-dev-images", "build-host-bundle", "host-sysext", "virtrigaud-dev", "packaging/dev-images"}

// ciDevTestJobs are the CI jobs that build and test development builds and
// ship nothing: the only part of ci.yml that may name the development-
// artefact channel.
var ciDevTestJobs = []string{devTestJob, "test-dev-controller"}

// withoutCIDevTestJobs returns ci.yml without its development test jobs, or
// an error when one of them is missing (a renamed job must not silently
// widen what is cut out).
func withoutCIDevTestJobs(text string) (string, error) {
	for _, job := range ciDevTestJobs {
		var found bool
		if text, found = withoutJob(text, job); !found {
			return "", fmt.Errorf("ci.yml has no %s job", job)
		}
	}
	return text, nil
}

// devChannelHitsIn names every development-channel name in text.
func devChannelHitsIn(text string) []string {
	var hits []string
	for _, n := range devChannelNames {
		if strings.Contains(text, n) {
			hits = append(hits, n)
		}
	}
	return hits
}

// devChannelReleaseHits returns every place under root where a release path
// names the development-artefact channel: a workflow or composite action
// other than the development-artefact workflow itself (of the CI workflow,
// everything but its development test jobs), a Dockerfile, a goreleaser
// config, a build/ file, or a target or recipe line in the Makefile closure
// of the release targets and the targets those files call.
//
// The check reads the text of those files and the Makefile closure only: a
// release file that runs a script which itself names the channel is not
// followed into that script. The scripts the release workflow runs are
// reviewed with it; this check catches a direct reference.
func devChannelReleaseHits(root string) ([]string, error) {
	files, err := buildFiles(root)
	if err != nil {
		return nil, err
	}
	roots := append([]string{}, releaseRootTargets...)
	var hits []string
	for _, rel := range files {
		if rel == devReleaseWorkflow {
			continue
		}
		text, err := readRel(root, rel)
		if err != nil {
			return nil, err
		}
		if path.Base(rel) == "ci.yml" {
			if text, err = withoutCIDevTestJobs(text); err != nil {
				return nil, err
			}
		}
		if isWorkflow(rel) || isAction(rel) {
			roots = append(roots, makeCalls(text)...)
		}
		for _, h := range devChannelHitsIn(text) {
			hits = append(hits, rel+" names "+h)
		}
	}
	makefile, err := readRel(root, "Makefile")
	if err != nil {
		return nil, err
	}
	for t, recipe := range closure(parseMakefile(makefile), roots) {
		for _, h := range devChannelHitsIn(t) {
			hits = append(hits, "Makefile target "+t+" names "+h)
		}
		for _, l := range recipe {
			for _, h := range devChannelHitsIn(l) {
				hits = append(hits, "Makefile recipe of "+t+" names "+h)
			}
		}
	}
	sort.Strings(hits)
	return hits, nil
}

// No release path references the development-artefact channel: the release
// workflow, every CI job but the development test jobs, every composite
// action, every Dockerfile and the Makefile release closure never name its
// workflow, its build scripts, its tag list or classifier, its image
// namespace or its image Dockerfiles.
func TestReleasePathsNeverReferenceTheDevChannel(t *testing.T) {
	hits, err := devChannelReleaseHits(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range hits {
		t.Errorf("%s: the release path must never reference the development-artefact channel", h)
	}
}

// insertAfterJobKey inserts line right after the key line of job in the
// workflow rel under root.
func insertAfterJobKey(t *testing.T, root, rel, job, line string) {
	t.Helper()
	text, err := readRel(root, rel)
	if err != nil {
		t.Fatal(err)
	}
	key := "\n  " + job + ":\n"
	if !strings.Contains(text, key) {
		t.Fatalf("%s has no %s job", rel, job)
	}
	writeRel(t, root, rel, strings.Replace(text, key, key+line, 1))
}

// The development-channel check on a copy of the repository catches every
// kind of reference, and leaves the development test jobs alone.
func TestDevChannelCheckCatchesRegressions(t *testing.T) {
	mutations := map[string]func(t *testing.T, root string){
		"the dev namespace in release.yml": func(t *testing.T, root string) {
			appendRel(t, root, ".github/workflows/release.yml", "# ghcr.io/owner/virtrigaud-dev/manager\n")
		},
		"the dev workflow in release.yml": func(t *testing.T, root string) {
			appendRel(t, root, ".github/workflows/release.yml", "# see release-dev.yml\n")
		},
		"the dev tag list in release.yml": func(t *testing.T, root string) {
			appendRel(t, root, ".github/workflows/release.yml", "# hack/release-dev-artefacts.txt\n")
		},
		"classify-dev in release.yml": func(t *testing.T, root string) {
			appendRel(t, root, ".github/workflows/release.yml", "# bash hack/release-tag.sh classify-dev \"$TAG\"\n")
		},
		"the host bundle in a ci.yml publishing job": func(t *testing.T, root string) {
			insertAfterJobKey(t, root, ".github/workflows/ci.yml", "build-images", "    # hack/build-host-bundle.sh\n")
		},
		"the host image in release.yml": func(t *testing.T, root string) {
			appendRel(t, root, ".github/workflows/release.yml", "# hack/host-sysext.sh\n")
		},
		"the dev images in a ci.yml publishing job": func(t *testing.T, root string) {
			insertAfterJobKey(t, root, ".github/workflows/ci.yml", "build-images", "    # hack/build-dev-images.sh\n")
		},
		"the dev build in a ci.yml job without a write scope": func(t *testing.T, root string) {
			insertAfterJobKey(t, root, ".github/workflows/ci.yml", "lint", "    # hack/build-dev-preview.sh\n")
		},
		"the dev namespace at the top of ci.yml": func(t *testing.T, root string) {
			text, err := readRel(root, ".github/workflows/ci.yml")
			if err != nil {
				t.Fatal(err)
			}
			writeRel(t, root, ".github/workflows/ci.yml", strings.Replace(text, "\nenv:\n", "\nenv:\n  DEV: virtrigaud-dev\n", 1))
		},
		"a composite action": func(t *testing.T, root string) {
			writeRel(t, root, ".github/actions/build/action.yml", "runs:\n  using: composite\n  steps:\n    - run: ./hack/build-host-bundle.sh\n      shell: bash\n")
		},
		"a dev image Dockerfile in a Dockerfile": func(t *testing.T, root string) {
			appendRel(t, root, "build/Dockerfile.manager", "# COPY packaging/dev-images/manager.Dockerfile /x\n")
		},
		"the dev namespace in a provider Dockerfile": func(t *testing.T, root string) {
			appendRel(t, root, "cmd/provider-libvirt/Dockerfile", "# FROM ghcr.io/owner/virtrigaud-dev/base\n")
		},
		"the dev build in the Makefile release closure": func(t *testing.T, root string) {
			text, err := readRel(root, "Makefile")
			if err != nil {
				t.Fatal(err)
			}
			writeRel(t, root, "Makefile", strings.Replace(text, "\nbuild:", "\nbuild: dev-sneak\ndev-sneak:\n\t./hack/build-dev-preview.sh v0.6.0-rc1 out\n\nbuild:", 1))
		},
		"the dev build in a target a composite action calls": func(t *testing.T, root string) {
			writeRel(t, root, ".github/actions/build/action.yaml", "runs:\n  using: composite\n  steps:\n    - run: make dev-sneak\n      shell: bash\n")
			appendRel(t, root, "Makefile", "\ndev-sneak:\n\t./hack/build-host-bundle.sh v0.6.0-rc1 out\n")
		},
	}
	for name, mutate := range mutations {
		t.Run(name, func(t *testing.T) {
			root := copyBuildTree(t)
			mutate(t, root)
			hits, err := devChannelReleaseHits(root)
			if err != nil {
				t.Fatal(err)
			}
			if len(hits) == 0 {
				t.Fatal("the reference is not seen")
			}
		})
	}
	// The development-artefact workflow itself, and the CI development test
	// jobs, may name the channel.
	root := copyBuildTree(t)
	writeRel(t, root, devReleaseWorkflow, "on:\n  workflow_dispatch:\njobs:\n  a:\n    steps:\n      - run: bash hack/release-tag.sh classify-dev \"$TAG\"\n")
	for _, job := range ciDevTestJobs {
		insertAfterJobKey(t, root, ".github/workflows/ci.yml", job, "    # hack/build-dev-preview.sh\n")
	}
	if hits, err := devChannelReleaseHits(root); err != nil || len(hits) != 0 {
		t.Fatalf("an allowed reference is reported: %v, %v", hits, err)
	}
	// A renamed development test job is an error, not a wider cut.
	root = copyBuildTree(t)
	text, err := readRel(root, ".github/workflows/ci.yml")
	if err != nil {
		t.Fatal(err)
	}
	writeRel(t, root, ".github/workflows/ci.yml", strings.Replace(text, "\n  test-dev-controller:\n", "\n  test-dev-renamed:\n", 1))
	if _, err := devChannelReleaseHits(root); err == nil {
		t.Fatal("a missing development test job is not an error")
	}
}

// The checks above catch a regression: a launcher step outside the
// development test job, and a release target that reaches a launcher target
// directly, through a chain, or by a recursive make call.
func TestLauncherReleaseChecksCatchRegressions(t *testing.T) {
	ci := "on: push\njobs:\n  test-dev:\n    steps:\n      - run: make test-launcher\n  build:\n    steps:\n      - run: make build\n"
	rest, found := withoutJob(ci, devTestJob)
	if !found || len(launcherHits(rest)) != 0 || !strings.Contains(rest, "make build") {
		t.Fatalf("the development job is not cut out exactly: %q", rest)
	}
	leak := ci + "  release:\n    steps:\n      - run: make build-launcher\n"
	if rest, _ := withoutJob(leak, devTestJob); len(launcherHits(rest)) == 0 {
		t.Fatal("a launcher step in another job is not seen")
	}
	afterDev := "jobs:\n  test-dev:\n    steps:\n      - run: make test-launcher\npermissions:\n  launcher-mutation: x\n"
	if rest, _ := withoutJob(afterDev, devTestJob); len(launcherHits(rest)) == 0 {
		t.Fatal("a top-level key after the development job is cut out with it")
	}
	for name, mk := range map[string]string{
		"direct":           "build: gen fmt build-launcher ## x\n\tgo build\n",
		"chain":            "build: a\na: b\nb: launcher-toolchain\n",
		"recursive":        "build: a\na:\n\t$(MAKE) test-launcher\n",
		"script":           "build: a\na:\n\t./hack/launcher.sh build\n",
		"union":            "build: a\nbuild: verify-launcher\na:\n",
		"qemu-img":         "build: a\na: build-qemu-img\n",
		"qemu-img script":  "build: a\na:\n\t./hack/qemu-img-static.sh build\n",
		"cloud-hypervisor": "build: a\na:\n\t./hack/cloud-hypervisor-static.sh install dl\n",
		"helper":           "build: a\na:\n\t./hack/helper-nocgo.sh build\n",
		"helper target":    "build: a\na: build-helper\n",
	} {
		if hits := releaseClosureHits(mk, []string{"build"}); len(hits) == 0 {
			t.Errorf("%s: a release target reaching the launcher is not seen", name)
		}
	}
	clean := "build: a ## Build.\na:\n\tgo build\nbuild-launcher: launcher-toolchain\n\t./hack/launcher.sh build\n"
	if hits := releaseClosureHits(clean, []string{"build"}); len(hits) != 0 {
		t.Errorf("an unreachable launcher target is reported: %v", hits)
	}
}
