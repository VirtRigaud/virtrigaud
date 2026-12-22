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
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The structure the development-artefact workflow (devReleaseWorkflow) must
// keep, so that it can never publish a release artefact, move a stable
// alias or edit the GitHub release:
//
//   - it runs only by workflow_dispatch, with a tag input and a publish
//     input that defaults to false (rehearsal);
//   - its top-level permissions are contents: read, and only the signing,
//     provenance, image-push and asset-upload jobs hold a write scope, each
//     only the scopes it needs; the jobs that push or upload run only when
//     publish is set;
//   - its prepare job first refuses a run whose ref is not the tag, then
//     classifies the tag (release-tag.sh classify and classify-dev); every
//     other job depends on it;
//   - every action is pinned by commit SHA, except the SLSA generator's
//     reusable workflows, which must be referenced by their release tag;
//   - it never replaces an asset (--clobber), creates, edits or deletes a
//     GitHub release, marks one latest, writes to gh-pages or a Helm
//     repository, pushes a latest, semver or alias image tag, or names the
//     build tag; every image it names is under the virtrigaud-dev namespace.

// devWriteScopes are the jobs of the development-artefact workflow that may
// hold a write scope, and the scopes each may hold.
var devWriteScopes = map[string][]string{
	"sign-checksums": {"id-token"},
	"provenance":     {"id-token"},
	"push-images":    {"id-token", "packages"},
	"upload-assets":  {"contents"},
}

// devPublishJobs are the jobs that write outside the workflow run (images,
// release assets); they must run only when the publish input is set.
var devPublishJobs = []string{"push-images", "upload-assets"}

// slsaGeneratorRE matches the SLSA generator reusable workflows at the
// release tag release.yml documents; the generator must be referenced by tag.
var slsaGeneratorRE = regexp.MustCompile(
	`^slsa-framework/slsa-github-generator/\.github/workflows/generator_(generic|container)_slsa3\.yml@v2\.1\.0$`)

// shaPinnedRE matches an action or reusable workflow pinned by commit SHA.
var shaPinnedRE = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_./-]+@[0-9a-f]{40}$`)

// devBannedRE are the texts the development-artefact workflow must never
// hold (outside comments), with the reason.
var devBannedRE = []struct {
	re     *regexp.Regexp
	reason string
}{
	{regexp.MustCompile(`--clobber\b`), "replaces a release asset (--clobber)"},
	{regexp.MustCompile(`\bgh\s+release\s+(create|edit|delete)\b`), "creates, edits or deletes a GitHub release"},
	{regexp.MustCompile(`\bmake_latest\b|--latest\b`), "marks a GitHub release latest"},
	{regexp.MustCompile(`\bgh-pages\b`), "writes to gh-pages"},
	{regexp.MustCompile(`\bhelm\s+(push|repo\s+index)\b|chart-releaser`), "publishes a Helm chart"},
	{regexp.MustCompile(`(?i):latest\b|\blatest=|type=semver|\{\{\s*(major|minor)`), "pushes a latest, semver or alias image tag"},
	{regexp.MustCompile(`\bgh\s+api\b.*(-X|--method)\s*(POST|PATCH|PUT|DELETE)\b`), "writes through the GitHub API"},
	{regexp.MustCompile(`IMAGE_NAME_PREFIX`), "uses the release image namespace variable"},
	{regexp.MustCompile(`\b(docker\.io|quay\.io|gcr\.io|registry-1\.docker\.io)\b`), "names a registry other than ghcr.io"},
	{regexp.MustCompile(regexp.QuoteMeta(BuildTag)), "names the build tag (the build scripts name it)"},
}

// ghcrRE matches a ghcr.io reference and what follows it.
var ghcrRE = regexp.MustCompile(`ghcr\.io(/\S*)?`)

// devImagePathRE matches an image path under the virtrigaud-dev namespace.
var devImagePathRE = regexp.MustCompile(`^/[^/\s]+/virtrigaud-dev(/|$)`)

// devWorkflow is the part of a workflow the structural checks read.
type devWorkflow struct {
	On          yaml.Node         `yaml:"on"`
	Permissions yaml.Node         `yaml:"permissions"`
	Jobs        map[string]devJob `yaml:"jobs"`
}

// devJob is one job of a workflow.
type devJob struct {
	If          string    `yaml:"if"`
	Needs       yaml.Node `yaml:"needs"`
	Permissions yaml.Node `yaml:"permissions"`
	Uses        string    `yaml:"uses"`
	Steps       []devStep `yaml:"steps"`
}

// devStep is one step of a job.
type devStep struct {
	Uses string `yaml:"uses"`
	Run  string `yaml:"run"`
}

// devDispatch is the workflow_dispatch trigger.
type devDispatch struct {
	Inputs map[string]struct {
		Type    string `yaml:"type"`
		Default string `yaml:"default"`
	} `yaml:"inputs"`
}

// mappingKeys returns the keys of a mapping node, or an error for another
// kind of node.
func mappingKeys(n *yaml.Node) ([]string, error) {
	if n.Kind != yaml.MappingNode {
		return nil, errors.New("not a mapping")
	}
	var keys []string
	for i := 0; i+1 < len(n.Content); i += 2 {
		keys = append(keys, n.Content[i].Value)
	}
	return keys, nil
}

// permissionScopes returns the scopes of a permissions node, by scope. An
// absent node is an empty set; read-all and write-all are returned as the
// pseudo-scope "*".
func permissionScopes(n *yaml.Node) (map[string]string, error) {
	switch n.Kind {
	case 0:
		return map[string]string{}, nil
	case yaml.ScalarNode:
		switch n.Value {
		case "read-all":
			return map[string]string{"*": "read"}, nil
		case "write-all":
			return map[string]string{"*": "write"}, nil
		case "{}", "":
			return map[string]string{}, nil
		}
		return nil, fmt.Errorf("unknown permissions %q", n.Value)
	case yaml.MappingNode:
		out := map[string]string{}
		if err := n.Decode(&out); err != nil {
			return nil, fmt.Errorf("decode permissions: %w", err)
		}
		return out, nil
	}
	return nil, errors.New("permissions is neither a scalar nor a mapping")
}

// needsOf returns the jobs a job needs.
func needsOf(n *yaml.Node) ([]string, error) {
	switch n.Kind {
	case 0:
		return nil, nil
	case yaml.ScalarNode:
		return []string{n.Value}, nil
	case yaml.SequenceNode:
		var out []string
		if err := n.Decode(&out); err != nil {
			return nil, fmt.Errorf("decode needs: %w", err)
		}
		return out, nil
	}
	return nil, errors.New("needs is neither a job name nor a list")
}

// withoutComments drops comment lines and trailing " #" comments, so that a
// comment explaining what the workflow never does is not read as doing it.
func withoutComments(text string) string {
	var out []string
	for _, l := range strings.Split(text, "\n") {
		if strings.HasPrefix(strings.TrimSpace(l), "#") {
			continue
		}
		if i := strings.Index(l, " #"); i >= 0 {
			l = l[:i]
		}
		out = append(out, l)
	}
	return strings.Join(out, "\n")
}

// checkDevWorkflow returns every way text breaks the structure the
// development-artefact workflow must keep (see the comment at the top).
func checkDevWorkflow(text string) []string {
	var problems []string
	bad := func(format string, a ...any) { problems = append(problems, fmt.Sprintf(format, a...)) }
	var wf devWorkflow
	if err := yaml.Unmarshal([]byte(text), &wf); err != nil {
		return []string{fmt.Sprintf("not a workflow: %v", err)}
	}

	// Trigger: workflow_dispatch only, tag and publish inputs.
	if keys, err := mappingKeys(&wf.On); err != nil || !slices.Equal(keys, []string{"workflow_dispatch"}) {
		bad("the trigger must be workflow_dispatch only (got %v)", keys)
	} else {
		var d devDispatch
		if err := wf.On.Content[1].Decode(&d); err != nil {
			bad("workflow_dispatch: %v", err)
		}
		if in, ok := d.Inputs["tag"]; !ok || in.Type != "string" {
			bad("workflow_dispatch needs a string input tag")
		}
		if in, ok := d.Inputs["publish"]; !ok || in.Type != "boolean" || in.Default != "false" {
			bad("workflow_dispatch needs a boolean input publish that defaults to false")
		}
	}

	// Permissions: read-only at the top, write scopes only where allowed.
	if top, err := permissionScopes(&wf.Permissions); err != nil || len(top) != 1 || top["contents"] != "read" {
		bad("the top-level permissions must be exactly contents: read (got %v)", top)
	}
	if len(wf.Jobs) == 0 {
		bad("the workflow has no jobs")
	}
	names := make([]string, 0, len(wf.Jobs))
	for name := range wf.Jobs {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		job := wf.Jobs[name]
		scopes, err := permissionScopes(&job.Permissions)
		if err != nil {
			bad("job %s: %v", name, err)
			continue
		}
		writes := false
		for scope, level := range scopes {
			if level != "write" {
				continue
			}
			writes = true
			if !slices.Contains(devWriteScopes[name], scope) {
				bad("job %s holds %s: write, which it may not", name, scope)
			}
		}
		if slices.Contains(devPublishJobs, name) || (writes && !slices.Equal(devWriteScopes[name], []string{"id-token"})) {
			if !strings.Contains(job.If, "inputs.publish") {
				bad("job %s must run only when inputs.publish is set", name)
			}
		}
	}

	// prepare: the ref check first, then both classifiers; every job
	// depends on prepare.
	prepare, ok := wf.Jobs["prepare"]
	switch {
	case !ok:
		bad("there is no prepare job")
	case len(prepare.Steps) == 0:
		bad("the prepare job has no steps")
	default:
		first := prepare.Steps[0].Run
		namesRef := strings.Contains(first, "github.ref") || strings.Contains(first, "GITHUB_REF")
		if !namesRef || !strings.Contains(first, "refs/tags/") || !strings.Contains(first, "inputs.tag") {
			bad("the first step of prepare must refuse a run whose ref is not refs/tags/<inputs.tag>")
		}
		var runs []string
		for _, s := range prepare.Steps {
			runs = append(runs, s.Run)
		}
		all := strings.Join(runs, "\n")
		if !regexp.MustCompile(`hack/release-tag\.sh classify\s`).MatchString(all) {
			bad("prepare must run hack/release-tag.sh classify")
		}
		if !strings.Contains(all, "hack/release-tag.sh classify-dev ") {
			bad("prepare must run hack/release-tag.sh classify-dev")
		}
	}
	for _, name := range names {
		if name != "prepare" && !reachesPrepare(wf.Jobs, name, map[string]bool{}) {
			bad("job %s does not depend on prepare", name)
		}
	}

	// Pinned actions.
	for _, name := range names {
		job := wf.Jobs[name]
		uses := []string{job.Uses}
		for _, s := range job.Steps {
			uses = append(uses, s.Uses)
		}
		for _, u := range uses {
			if u != "" && !shaPinnedRE.MatchString(u) && !slsaGeneratorRE.MatchString(u) {
				bad("job %s uses %s: actions must be pinned by commit SHA (the SLSA generator by v2.1.0)", name, u)
			}
		}
	}

	// Banned texts and the image namespace.
	code := withoutComments(text)
	for _, b := range devBannedRE {
		if loc := b.re.FindString(code); loc != "" {
			bad("%s (%q)", b.reason, loc)
		}
	}
	for _, m := range ghcrRE.FindAllStringSubmatch(code, -1) {
		if m[1] != "" && !devImagePathRE.MatchString(m[1]) {
			bad("names the image %q outside the virtrigaud-dev namespace", m[0])
		}
	}
	if !strings.Contains(code, "virtrigaud-dev") {
		bad("names no virtrigaud-dev image namespace")
	}
	return problems
}

// reachesPrepare reports whether job depends on prepare, directly or
// through other jobs.
func reachesPrepare(jobs map[string]devJob, job string, seen map[string]bool) bool {
	if seen[job] {
		return false
	}
	seen[job] = true
	j, ok := jobs[job]
	if !ok {
		return false
	}
	needs, err := needsOf(&j.Needs)
	if err != nil {
		return false
	}
	for _, n := range needs {
		if n == "prepare" || reachesPrepare(jobs, n, seen) {
			return true
		}
	}
	return false
}

// The development-artefact workflow keeps its structure. The workflow is
// not in the repository yet; until it is, this test skips and the checks
// are proven on the fixture below.
func TestDevWorkflowStructure(t *testing.T) {
	p := filepath.Join("..", "..", filepath.FromSlash(devReleaseWorkflow))
	data, err := os.ReadFile(p) // #nosec G304 -- a fixed repository path
	if errors.Is(err, os.ErrNotExist) {
		t.Skipf("%s does not exist yet: nothing to check (the checks are proven by TestDevWorkflowChecksCatchRegressions)", devReleaseWorkflow)
	}
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range checkDevWorkflow(string(data)) {
		t.Errorf("%s: %s", devReleaseWorkflow, p)
	}
}

// devWorkflowFixture is a minimal workflow with the required structure.
const devWorkflowFixture = `name: Development artefacts

"on":
  workflow_dispatch:
    inputs:
      tag:
        type: string
        required: true
      publish:
        type: boolean
        default: false

# Read-only by default; never --clobber, never latest.
permissions:
  contents: read

jobs:
  prepare:
    runs-on: ubuntu-24.04
    steps:
      - run: |
          [[ "${{ github.ref }}" == "refs/tags/${{ inputs.tag }}" ]] || exit 1
      - uses: actions/checkout@de0fac2e4500dabe0009e67214ff5f5447ce83dd  # v6.0.2
      - run: |
          bash hack/release-tag.sh classify "$TAG"
          bash hack/release-tag.sh classify-dev "$TAG"
  build-a:
    needs: prepare
    runs-on: ubuntu-24.04
    steps:
      - run: bash hack/build-dev-preview.sh "$TAG" out
  sign-checksums:
    needs: [build-a]
    permissions:
      id-token: write
    runs-on: ubuntu-24.04
    steps:
      - run: cosign sign-blob --bundle checksums-dev.txt.bundle checksums-dev.txt
  provenance:
    needs: [prepare, build-a]
    permissions:
      id-token: write
      actions: read
      contents: read
    uses: slsa-framework/slsa-github-generator/.github/workflows/generator_generic_slsa3.yml@v2.1.0
  push-images:
    needs: sign-checksums
    if: ${{ inputs.publish }}
    permissions:
      packages: write
      id-token: write
    runs-on: ubuntu-24.04
    steps:
      - uses: docker/login-action@8aa5831fb8d48d8f76594c7ddde61ae58019f550  # v4.8.0
        with:
          registry: ghcr.io
      - run: docker push "ghcr.io/${OWNER}/virtrigaud-dev/manager:${TAG}-dev"
  upload-assets:
    needs: [push-images]
    if: ${{ inputs.publish }}
    permissions:
      contents: write
    runs-on: ubuntu-24.04
    steps:
      - run: gh release upload "$TAG" out/*
`

// The checks accept the fixture and catch each way of breaking it.
func TestDevWorkflowChecksCatchRegressions(t *testing.T) {
	if problems := checkDevWorkflow(devWorkflowFixture); len(problems) != 0 {
		t.Fatalf("the fixture is refused: %v", problems)
	}
	mutations := map[string][2]string{
		"a push trigger":           {"  workflow_dispatch:\n", "  push:\n    tags: ['v*']\n  workflow_dispatch:\n"},
		"publish defaults to true": {"        default: false\n", "        default: true\n"},
		"no tag input":             {"      tag:\n        type: string\n", "      ref:\n        type: string\n"},
		"a write scope at the top": {"permissions:\n  contents: read\n\njobs:", "permissions:\n  contents: write\n\njobs:"},
		"write-all at the top":     {"permissions:\n  contents: read\n\njobs:", "permissions: write-all\n\njobs:"},
		"a write scope in a build job": {"  build-a:\n    needs: prepare\n",
			"  build-a:\n    needs: prepare\n    permissions:\n      contents: write\n"},
		"another scope for signing":   {"      id-token: write\n    runs-on", "      id-token: write\n      contents: write\n    runs-on"},
		"push-images without publish": {"    needs: sign-checksums\n    if: ${{ inputs.publish }}\n", "    needs: sign-checksums\n"},
		"the ref check dropped":       {`          [[ "${{ github.ref }}" == "refs/tags/${{ inputs.tag }}" ]] || exit 1` + "\n", "          true\n"},
		"no classify-dev":             {"          bash hack/release-tag.sh classify-dev \"$TAG\"\n", ""},
		"no classify":                 {"          bash hack/release-tag.sh classify \"$TAG\"\n", ""},
		"a job not after prepare":     {"  build-a:\n    needs: prepare\n", "  build-a:\n"},
		"an action pinned by tag":     {"actions/checkout@de0fac2e4500dabe0009e67214ff5f5447ce83dd", "actions/checkout@v6"},
		"the generator by a branch": {"generator_generic_slsa3.yml@v2.1.0",
			"generator_generic_slsa3.yml@main"},
		"--clobber":               {`gh release upload "$TAG" out/*`, `gh release upload --clobber "$TAG" out/*`},
		"gh release edit":         {`gh release upload "$TAG" out/*`, `gh release edit "$TAG" --prerelease=false`},
		"gh release create":       {`gh release upload "$TAG" out/*`, `gh release create "$TAG"`},
		"a latest image tag":      {"virtrigaud-dev/manager:${TAG}-dev", "virtrigaud-dev/manager:latest"},
		"an X.Y alias":            {`docker push "ghcr.io`, `echo type=semver,pattern={{major}}.{{minor}}; docker push "ghcr.io`},
		"the release namespace":   {"virtrigaud-dev/manager:${TAG}-dev\"", "virtrigaud-dev/manager:${TAG}-dev\" \"ghcr.io/${OWNER}/virtrigaud/manager:${TAG}\""},
		"the release prefix":      {`docker push "ghcr.io`, `echo "${IMAGE_NAME_PREFIX}"; docker push "ghcr.io`},
		"another registry":        {`docker push "ghcr.io`, `docker push "docker.io/x/y:z"; docker push "ghcr.io`},
		"gh-pages":                {`gh release upload "$TAG" out/*`, `git push origin gh-pages`},
		"helm push":               {`gh release upload "$TAG" out/*`, `helm push chart.tgz oci://x`},
		"a GitHub API write":      {`gh release upload "$TAG" out/*`, `gh api -X PATCH repos/o/r/releases/1`},
		"the build tag":           {`bash hack/build-dev-preview.sh "$TAG" out`, `go build -tags ` + BuildTag + ` ./cmd/manager`},
		"no dev namespace at all": {"virtrigaud-dev/manager", "elsewhere/manager"},
	}
	for name, m := range mutations {
		t.Run(name, func(t *testing.T) {
			if !strings.Contains(devWorkflowFixture, m[0]) {
				t.Fatalf("the fixture has no %q to mutate", m[0])
			}
			mutated := strings.Replace(devWorkflowFixture, m[0], m[1], 1)
			if problems := checkDevWorkflow(mutated); len(problems) == 0 {
				t.Fatal("the mutation is not caught")
			}
		})
	}
	// A comment that names what the workflow never does is not a violation.
	if problems := checkDevWorkflow(devWorkflowFixture + "# never gh release edit, never :latest\n"); len(problems) != 0 {
		t.Fatalf("a comment is read as code: %v", problems)
	}
}
