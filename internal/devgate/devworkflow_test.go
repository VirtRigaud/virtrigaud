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
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The development-artefact workflow (devReleaseWorkflow) is checked twice.
//
// TestDevWorkflowIsTheExpectedOne compares the whole parsed workflow with
// devWorkflowExpected, a copy without comments: any change of a trigger, a
// permission, a condition, an output, an action or its inputs, or of a single
// character of a shell line fails until the expected file is changed too, so
// it is seen in review twice. That is the only check of what the steps do: it
// says that the workflow is the reviewed one, not that the reviewed one is
// right.
//
// checkDevRules states rules that hold for any version of the workflow, so that
// changing both files together still fails when it would
//
//   - start the workflow by anything but workflow_dispatch, or publish by
//     default;
//   - drop or change the check that the run was started from the tag, or the
//     step that runs classify and classify-dev, or run another job without
//     classify-dev's answer, or a publishing job without the publish input;
//   - give a write scope to another job than devWriteScopes;
//   - change, add, remove or reorder a step of a job that signs, pushes or
//     uploads: they are exactly devWriterSteps (the commit an action is pinned
//     to excepted), and the generator for the images gets exactly its inputs;
//   - use an expression that is not on devExpressionRE's list, or put the token
//     anywhere but in devTokenKeys;
//   - use a runner not in devRunners, an action not in devActions or not pinned
//     by commit SHA (the SLSA generator excepted, which its README wants by
//     release tag), or fetch an artefact of another run or replace one;
//   - set another shell, or an environment for the workflow or a job;
//   - put an expression in a shell line, condition a step, continue on error or
//     hide a failure inside an echo.
//
// The remaining rules look for texts in the steps of the read-only jobs too
// (devBannedRE, runsCode beside a token, checkImages). They only help a
// reviewer: a command that is spelled another way passes them. What those jobs
// do rests on the comparison, on the review of both files, and on their token,
// which can only read.

// devWorkflowExpected is the expected workflow.
const devWorkflowExpected = "testdata/release-dev-workflow.yml"

// updateDevWorkflow rewrites devWorkflowExpected from the workflow.
var updateDevWorkflow = flag.Bool("update-dev-workflow", false, "rewrite "+devWorkflowExpected+" from the workflow")

const (
	devPushJob            = "push-images"
	devImageProvenanceJob = "provenance-images"
	devUploadJob          = "upload-assets"
)

// devWriteScopes are the jobs that may hold a write scope or an OIDC token,
// and which.
var devWriteScopes = map[string][]string{
	"sign-checksums":      {"id-token"},
	"provenance":          {"id-token"},
	devPushJob:            {"id-token", "packages"},
	devImageProvenanceJob: {"id-token", "packages"},
	devUploadJob:          {"contents"},
}

// devPublishJobs write outside the run; they need the publish input.
var devPublishJobs = []string{devPushJob, devImageProvenanceJob, devUploadJob}

// devGate is the conjunct that gates a job on classify-dev's answer.
const devGate = "needs.prepare.outputs.dev_artefacts == 'true'"

// devTagInput is the tag as an environment value.
const devTagInput = "${{ inputs.tag }}"

// devRefCheck is the whole first step of prepare.
const devRefCheck = `if [[ "${GITHUB_REF}" != "refs/tags/${TAG}" ]]; then
  echo "::error::run this workflow from the tag it is for (--ref)"
  exit 1
fi
`

// devClassify is the whole step that decides whether the tag may have
// development artefacts.
const devClassify = `bash hack/release-tag.sh classify "${TAG}"
bash hack/release-tag.sh classify-dev "${TAG}" >> "${GITHUB_OUTPUT}"
`

// devOwner is the whole step that lowercases the owner: GHCR names are
// lowercase and the owner's login may not be.
const devOwner = `echo "owner=${GITHUB_REPOSITORY_OWNER,,}" >> "${GITHUB_OUTPUT}"
`

// devImagePrefix is the only image prefix the workflow may name, and
// devImagePrefixEnv the variable that carries it into a shell line.
const (
	devImagePrefix    = "ghcr.io/${{ needs.prepare.outputs.owner }}/virtrigaud-dev/"
	devImagePrefixEnv = "DEV_IMAGE_PREFIX"
)

// slsaGeneratorRE matches the SLSA generator's reusable workflow for images at
// the release tag release.yml documents; it must be referenced by tag.
var slsaGeneratorRE = regexp.MustCompile(
	`^slsa-framework/slsa-github-generator/\.github/workflows/generator_container_slsa3\.yml@v2\.1\.0$`)

// shaPinnedRE matches an action pinned by commit SHA.
var shaPinnedRE = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_./-]+@[0-9a-f]{40}$`)

// devBannedRE are the texts no scalar of the development-artefact workflow
// may hold, with the reason.
var devBannedRE = []struct {
	re     *regexp.Regexp
	reason string
}{
	{regexp.MustCompile(`--clobber\b`), "replaces a release asset (--clobber)"},
	{regexp.MustCompile(`\bgh\s+release\s+(create|edit|delete|delete-asset)\b`), "creates, edits or deletes a GitHub release"},
	{regexp.MustCompile(`\bmake_latest\b|--latest\b`), "marks a GitHub release latest"},
	{regexp.MustCompile(`\bgit[ \t]+(\S+[ \t]+)*(push|tag|commit|update-ref)\b`), "writes with git"},
	{regexp.MustCompile(`\bgh-pages\b`), "writes to gh-pages"},
	{regexp.MustCompile(`\bhelm\s+(push|repo\s+index)\b|chart-releaser`), "publishes a Helm chart"},
	{regexp.MustCompile(`(?i):latest\b|\blatest=|type=semver|\{\{\s*(major|minor)`), "pushes a latest, semver or alias image tag"},
	{regexp.MustCompile(`\bgh\s+api\b.*(\s-[fFX]|\s--(field|raw-field|input|method)\b)`), "writes through the GitHub API"},
	{regexp.MustCompile(`api\.github\.com|uploads\.github\.com`), "calls the GitHub API directly"},
	{regexp.MustCompile(`IMAGE_NAME_PREFIX`), "uses the release image namespace variable"},
	{regexp.MustCompile(`\bvars\.`), "reads a repository variable"},
	{regexp.MustCompile(`\bsecrets\.([A-Za-z0-9_]+)`), "reads a secret"},
	{regexp.MustCompile(`RELEASE_DEV_ARTEFACTS_LIST|RELEASE_SOURCE_ONLY_LIST|UPSTREAM_PINS`), "overrides a list the checks read"},
	{regexp.MustCompile(`\b(always|failure|cancelled)\s*\(`), "uses a status function that runs a job or step after a failure"},
	{regexp.MustCompile(`\b(docker|podman|buildah|crane|oras|regctl)\s+(push|tag|copy|cp|manifest|login)\b`), "handles images with another program than skopeo"},
	{regexp.MustCompile(`^continue-on-error$`), "continues on error"},
	{regexp.MustCompile(`GITHUB_ENV|GITHUB_PATH|BASH_ENV|LD_PRELOAD`), "changes the environment of later steps or of the shell"},
	{regexp.MustCompile(`--upstream[= ]+include`), "puts the upstream files in the host bundle (whether the project redistributes them is not decided)"},
	{regexp.MustCompile(`(?i)buildkit|docker\s+(buildx|build|run|pull)|setup-buildx`), "uses a builder of its own (hack/build-dev-images.sh pins one by digest)"},
	{regexp.MustCompile(`\b(docker\.io|quay\.io|gcr\.io|registry-1\.docker\.io)\b`), "names a registry other than ghcr.io"},
	{regexp.MustCompile(regexp.QuoteMeta(BuildTag)), "names the build tag (the build scripts name it)"},
}

// devAllowedSecrets are the secrets the workflow may read.
var devAllowedSecrets = []string{"GITHUB_TOKEN"}

// devWorkflow is the part of a workflow the rules read.
type devWorkflow struct {
	On          yaml.Node         `yaml:"on"`
	Permissions yaml.Node         `yaml:"permissions"`
	Env         yaml.Node         `yaml:"env"`
	Defaults    yaml.Node         `yaml:"defaults"`
	Jobs        map[string]devJob `yaml:"jobs"`
}

// devJob is one job of a workflow.
type devJob struct {
	If          string            `yaml:"if"`
	Needs       yaml.Node         `yaml:"needs"`
	Permissions yaml.Node         `yaml:"permissions"`
	Outputs     map[string]string `yaml:"outputs"`
	Env         map[string]string `yaml:"env"`
	Container   yaml.Node         `yaml:"container"`
	Services    yaml.Node         `yaml:"services"`
	Uses        string            `yaml:"uses"`
	With        map[string]string `yaml:"with"`
	Secrets     yaml.Node         `yaml:"secrets"`
	RunsOn      yaml.Node         `yaml:"runs-on"`
	Defaults    yaml.Node         `yaml:"defaults"`
	Steps       []devStep         `yaml:"steps"`
}

// devStep is one step of a job.
type devStep struct {
	Name             string            `yaml:"name"`
	ID               string            `yaml:"id"`
	If               string            `yaml:"if"`
	Uses             string            `yaml:"uses"`
	Run              string            `yaml:"run"`
	Shell            string            `yaml:"shell"`
	WorkingDirectory string            `yaml:"working-directory"`
	With             map[string]string `yaml:"with"`
	Env              map[string]string `yaml:"env"`
}

// devDispatch is the workflow_dispatch trigger.
type devDispatch struct {
	Inputs map[string]struct {
		Type    string `yaml:"type"`
		Default string `yaml:"default"`
	} `yaml:"inputs"`
}

// parseWorkflow decodes the one YAML document in text into out. A second
// document or a repeated key is an error.
func parseWorkflow(text string, out any) error {
	dec := yaml.NewDecoder(strings.NewReader(text))
	if err := dec.Decode(out); err != nil {
		return fmt.Errorf("not a workflow: %w", err)
	}
	var more yaml.Node
	if err := dec.Decode(&more); !errors.Is(err, io.EOF) {
		return errors.New("not a workflow: more than one document")
	}
	return nil
}

// workflowDiff lists every place where two parsed workflows differ.
func workflowDiff(at string, want, got any) []string {
	switch w := want.(type) {
	case map[string]any:
		g, ok := got.(map[string]any)
		if !ok {
			break
		}
		keys := maps.Clone(w)
		maps.Copy(keys, g)
		var out []string
		for _, k := range slices.Sorted(maps.Keys(keys)) {
			wv, inWant := w[k]
			gv, inGot := g[k]
			switch {
			case !inWant:
				out = append(out, fmt.Sprintf("%s.%s is new: %v", at, k, gv))
			case !inGot:
				out = append(out, fmt.Sprintf("%s.%s is gone", at, k))
			default:
				out = append(out, workflowDiff(at+"."+k, wv, gv)...)
			}
		}
		return out
	case []any:
		g, ok := got.([]any)
		if !ok || len(g) != len(w) {
			break
		}
		var out []string
		for i := range w {
			out = append(out, workflowDiff(fmt.Sprintf("%s[%d]", at, i), w[i], g[i])...)
		}
		return out
	}
	if reflect.DeepEqual(want, got) {
		return nil
	}
	return []string{fmt.Sprintf("%s: got %#v, want %#v", at, got, want)}
}

// compareWorkflows lists where text differs from the expected workflow.
func compareWorkflows(expected, text string) []string {
	var want, got map[string]any
	if err := parseWorkflow(expected, &want); err != nil {
		return []string{"expected: " + err.Error()}
	}
	if err := parseWorkflow(text, &got); err != nil {
		return []string{err.Error()}
	}
	return workflowDiff("workflow", want, got)
}

// devScalar is one scalar of the parsed workflow: a mapping key (isKey), or
// a value with the key it is the value of.
type devScalar struct {
	key   string
	value string
	isKey bool
}

// devScalars returns every scalar of the YAML tree under n.
func devScalars(n *yaml.Node) []devScalar {
	var out []devScalar
	var walk func(n *yaml.Node, key string)
	walk = func(n *yaml.Node, key string) {
		switch n.Kind {
		case yaml.DocumentNode, yaml.SequenceNode:
			for _, c := range n.Content {
				walk(c, key)
			}
		case yaml.MappingNode:
			for i := 0; i+1 < len(n.Content); i += 2 {
				k := n.Content[i]
				out = append(out, devScalar{value: k.Value, isKey: true})
				walk(n.Content[i+1], k.Value)
			}
		case yaml.ScalarNode:
			out = append(out, devScalar{key: key, value: n.Value})
		case yaml.AliasNode:
			if n.Alias != nil {
				walk(n.Alias, key)
			}
		}
	}
	walk(n, "")
	return out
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

// conjuncts splits a condition into its && conjuncts, or returns an error
// when it is not a plain conjunction: it holds ||, or a negation other than
// != and the fork check.
func conjuncts(cond string) ([]string, error) {
	c := strings.TrimSpace(cond)
	if strings.HasPrefix(c, "${{") && strings.HasSuffix(c, "}}") {
		c = strings.TrimSpace(c[3 : len(c)-2])
	}
	if c == "" {
		return nil, nil
	}
	if strings.Contains(c, "||") {
		return nil, fmt.Errorf("the condition %q holds ||", cond)
	}
	probe := strings.ReplaceAll(strings.ReplaceAll(c, "!=", ""), "!github.event.repository.fork", "")
	if strings.Contains(probe, "!") {
		return nil, fmt.Errorf("the condition %q holds a negation", cond)
	}
	var out []string
	for _, p := range strings.Split(c, "&&") {
		p = strings.TrimSpace(p)
		for strings.HasPrefix(p, "(") && strings.HasSuffix(p, ")") {
			p = strings.TrimSpace(p[1 : len(p)-1])
		}
		out = append(out, p)
	}
	return out, nil
}

// devGated reports whether job is gated on classify-dev's answer: its own
// condition has the gate and it needs prepare, or a job it needs is gated
// (a job whose needs are skipped is skipped, since no status function is
// allowed).
func devGated(jobs map[string]devJob, job string, seen map[string]bool) bool {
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
	if cs, err := conjuncts(j.If); err == nil && slices.Contains(cs, devGate) && slices.Contains(needs, "prepare") {
		return true
	}
	for _, n := range needs {
		if n != "prepare" && devGated(jobs, n, seen) {
			return true
		}
	}
	return false
}

// devRunners are the runner images the jobs may use.
var devRunners = []string{"ubuntu-22.04", "ubuntu-24.04"}

// devActions are the actions the steps may use.
var devActions = []string{"actions/checkout", "actions/setup-go", "actions/upload-artifact", "actions/download-artifact",
	"anchore/sbom-action/download-syft", "docker/login-action", "sigstore/cosign-installer"}

// expressionRE matches an expression; devExpressionRE the ones the workflow may
// use. Conditions are held to conjuncts and devGate besides.
var (
	expressionRE    = regexp.MustCompile(`(?s)\$\{\{(.*?)\}\}`)
	devExpressionRE = regexp.MustCompile(`^(inputs\.(tag|publish)|runner\.temp|matrix\.component|github\.(token|actor|repository)|secrets\.GITHUB_TOKEN|` +
		`(needs|steps)\.[a-z-]+\.outputs\.[a-z_]+|fromJSON\(needs\.compare\.outputs\.images\)\[matrix\.component\]|` +
		`needs\.prepare\.outputs\.dev_artefacts == 'true'( && inputs\.publish)?)$`)
)

// devTokenKeys are the only keys whose value may be the token.
var devTokenKeys = []string{"GH_TOKEN", "password", "registry-password"}

// checkExpressions checks every expression of the workflow.
func checkExpressions(scalars []devScalar, bad func(string, ...any)) {
	for _, s := range scalars {
		all := expressionRE.FindAllStringSubmatch(s.value, -1)
		if strings.Count(s.value, "${{") != len(all) || s.key == "if" && len(all) != 1 {
			bad("%q is not a plain expression", s.value)
		}
		for _, m := range all {
			e := strings.TrimSpace(m[1])
			if !devExpressionRE.MatchString(e) {
				bad("the expression %q is not one the workflow may use", e)
			}
			if (e == "github.token" || e == "secrets.GITHUB_TOKEN") && !slices.Contains(devTokenKeys, s.key) {
				bad("%s holds the token", s.key)
			}
		}
	}
}

// checkWriter checks that a job that signs, pushes or uploads has exactly the
// steps of devWriterSteps.
func checkWriter(name string, job devJob, want []devStep, bad func(string, ...any)) {
	for i := 0; i < max(len(want), len(job.Steps)); i++ {
		if i >= len(want) {
			bad("job %s has a step more: %q", name, job.Steps[i].Name)
			continue
		}
		if i >= len(job.Steps) {
			bad("job %s has no step %q", name, want[i].Name)
			continue
		}
		got := job.Steps[i]
		got.Uses, _, _ = strings.Cut(got.Uses, "@")
		if !reflect.DeepEqual(got, want[i]) {
			bad("job %s: step %d (%q) is not exactly the one of devWriterSteps (%q)", name, i+1, got.Name, want[i].Name)
		}
	}
}

// devGeneratorInputs are the inputs of the generator for the images.
var devGeneratorInputs = map[string]string{
	"image":             devImagePrefix + "${{ matrix.component }}",
	"digest":            "${{ fromJSON(needs.compare.outputs.images)[matrix.component] }}",
	"registry-username": "${{ github.actor }}",
}

// checkGenerator checks the job that calls the generator.
func checkGenerator(job devJob, bad func(string, ...any)) {
	secrets := map[string]string{}
	if err := job.Secrets.Decode(&secrets); err != nil || !maps.Equal(secrets, map[string]string{"registry-password": "${{ secrets.GITHUB_TOKEN }}"}) || !maps.Equal(job.With, devGeneratorInputs) || len(job.Steps) != 0 {
		bad("job %s gives the generator other inputs or secrets than devGeneratorInputs and the registry password", devImageProvenanceJob)
	}
}

// repoCodeRE matches a shell line that runs, or fetches, code: the
// repository's, an interpreter, or a download.
var repoCodeRE = regexp.MustCompile(`\bhack/|\bgo\s+(run|build|test|install|generate)\b|\b(make|git|curl|wget|bash|sh|python3?|perl|ruby|node|source|eval|exec|chmod|xargs|env|command|sudo)\s`)

// programRE matches a command that is a path or a variable: a file of the run.
// "\(" is jq's interpolation, not a command.
var programRE = regexp.MustCompile(`(?m)(?:^|[;&|{]|(?:^|[^\\])\(|\b(?:do|then|else|if|elif|while|until)\s|!)\s*(?:\w+=\S*\s+)*["']?(?:\$\{?\w+|[\w.~-]*/)`)

// runsCode returns the part of a script that runs something other than an
// installed command, or "".
func runsCode(script string) string {
	script = strings.ReplaceAll(script, "\\\n", " ")
	return strings.TrimSpace(repoCodeRE.FindString(script) + programRE.FindString(script))
}

// maskedRE matches a command substitution in an echo: the shell ignores its
// failure, and the step would go on with an empty value.
var maskedRE = regexp.MustCompile(`\becho\s[^\n]*\$\(`)

// commandRE matches a use of cosign or skopeo, and its subcommand.
var commandRE = regexp.MustCompile(`\b(cosign|skopeo)\s+(\S+)[^\n]*`)

// The only commands that write an image or what is attached to it.
const (
	devSkopeoCopy = `skopeo copy --preserve-digests "oci-archive:a/images/${c}-dev-image.oci.tar" ` +
		`"docker://${` + devImagePrefixEnv + `}${c}:${TAG}-dev"`
	devCosignTarget = `"${` + devImagePrefixEnv + `}${c}@${want}"`
)

// checkImages checks every use of an image in a job: the prefix variable, the
// one push, and what cosign signs.
func checkImages(name string, job devJob, bad func(string, ...any)) {
	for _, s := range job.Steps {
		if v, ok := s.Env[devImagePrefixEnv]; ok && v != devImagePrefix {
			bad("job %s sets %s to %q, want %s", name, devImagePrefixEnv, v, devImagePrefix)
		}
		run := strings.ReplaceAll(s.Run, "\\\n", " ")
		if strings.Count(run, devImagePrefixEnv) != strings.Count(run, "${"+devImagePrefixEnv+"}${c}") {
			bad("job %s uses %s in another way than ${%s}${c}", name, devImagePrefixEnv, devImagePrefixEnv)
		}
		if strings.Count(run, "docker://") != strings.Count(run, `"docker://${`+devImagePrefixEnv+`}${c}:${TAG}-dev"`) {
			bad("job %s names an image other than the component's <tag>-dev", name)
		}
		for _, m := range commandRE.FindAllStringSubmatch(run, -1) {
			line := strings.TrimSpace(m[0])
			switch m[1] + " " + m[2] {
			case "skopeo inspect", "cosign sign-blob", "cosign attest-blob", "cosign verify-blob", "cosign verify-blob-attestation":
			case "skopeo copy":
				if line != devSkopeoCopy {
					bad("job %s pushes with %q, want %q", name, line, devSkopeoCopy)
				}
			case "cosign sign", "cosign attest":
				if !strings.HasSuffix(line, " "+devCosignTarget) {
					bad("job %s signs with %q, want the digest %s", name, line, devCosignTarget)
				}
			default:
				bad("job %s runs %q", name, line)
			}
		}
	}
}

// checkPrepare checks the job every other one is gated on: its first step
// refuses another ref, and the outputs come from the steps that are exactly
// devClassify and devOwner.
func checkPrepare(prepare devJob, bad func(string, ...any)) {
	tagEnv := map[string]string{"TAG": devTagInput}
	is := func(s devStep, run string, env map[string]string) bool {
		return s.Run == run && s.If == "" && s.Shell == "" && s.WorkingDirectory == "" && maps.Equal(s.Env, env)
	}
	if len(prepare.Steps) == 0 || !is(prepare.Steps[0], devRefCheck, tagEnv) {
		bad("the first step of prepare must be exactly the check that the ref is the tag")
	}
	if len(prepare.Env) != 0 {
		bad("prepare sets an environment for its steps")
	}
	for out, want := range map[string]struct {
		run string
		env map[string]string
	}{"dev_artefacts": {devClassify, tagEnv}, "owner": {devOwner, nil}} {
		i := slices.IndexFunc(prepare.Steps, func(s devStep) bool { return s.ID != "" && is(s, want.run, want.env) })
		if i < 0 {
			bad("prepare has no step that is exactly %q", want.run)
		} else if prepare.Outputs[out] != "${{ steps."+prepare.Steps[i].ID+".outputs."+out+" }}" {
			bad("prepare must take its output %s from the step that is exactly %q", out, want.run)
		}
	}
}

// devArtifactInputs are the inputs an artefact action may be given: none
// reads another run or repository, and none replaces an artefact.
var devArtifactInputs = map[string][]string{
	"actions/download-artifact": {"name", "path"},
	"actions/upload-artifact":   {"name", "path", "if-no-files-found", "retention-days"},
}

// checkDevJob checks one job's scopes, actions and steps.
func checkDevJob(name string, job devJob, bad func(string, ...any)) {
	scopes, err := permissionScopes(&job.Permissions)
	if err != nil {
		bad("job %s: %v", name, err)
	}
	if len(scopes) == 0 {
		bad("job %s states no permissions", name)
	}
	writes := false
	for scope, level := range scopes {
		if level == "write" {
			writes = true
			if !slices.Contains(devWriteScopes[name], scope) {
				bad("job %s holds %s: write, which it may not", name, scope)
			}
		}
	}
	if job.Defaults.Kind != 0 {
		bad("job %s sets defaults for its steps", name)
	}
	if job.Container.Kind != 0 || job.Services.Kind != 0 {
		bad("job %s runs in or beside a container", name)
	}
	if job.Uses != "" && (name != devImageProvenanceJob || !slsaGeneratorRE.MatchString(job.Uses)) {
		bad("job %s calls the workflow %s", name, job.Uses)
	}
	if job.Uses == "" && !slices.Contains(devRunners, job.RunsOn.Value) {
		bad("job %s runs on %q, want one of %v", name, job.RunsOn.Value, devRunners)
	}
	if name == devImageProvenanceJob {
		checkGenerator(job, bad)
	} else if job.Secrets.Kind != 0 {
		bad("job %s passes secrets on", name)
	}
	if want, ok := devWriterSteps[name]; ok {
		checkWriter(name, job, want, bad)
	}
	for _, s := range job.Steps {
		if s.If != "" {
			bad("job %s: the step %q has a condition", name, s.Name)
		}
		if s.Shell != "" {
			bad("job %s: the step %q sets a shell", name, s.Name)
		}
		if strings.Contains(s.Run, "${{") {
			bad("job %s puts an expression in a shell line; pass it through env", name)
		}
		if maskedRE.MatchString(s.Run) {
			bad("job %s: the step %q hides a failure inside echo; assign the value first", name, s.Name)
		}
		action, _, _ := strings.Cut(s.Uses, "@")
		if s.Uses != "" && !shaPinnedRE.MatchString(s.Uses) {
			bad("job %s uses %s: actions must be pinned by commit SHA", name, s.Uses)
		}
		if s.Uses != "" && !slices.Contains(devActions, action) {
			bad("job %s uses %s, which is not one of %v", name, action, devActions)
		}
		if allowed, ok := devArtifactInputs[action]; ok {
			for in := range s.With {
				if !slices.Contains(allowed, in) {
					bad("job %s gives %s the input %s", name, action, in)
				}
			}
		}
		if action == "actions/checkout" && (s.With["persist-credentials"] != "false" || s.With["ref"] != "" || s.With["repository"] != "") {
			bad("job %s must check out the run's own commit with persist-credentials: false", name)
		}
		if writes && action == "actions/checkout" {
			bad("job %s can write and checks the repository out", name)
		}
		if code := runsCode(s.Run); code != "" {
			if writes {
				bad("job %s can write and runs code (%q)", name, code)
			}
			for k, v := range s.Env {
				if strings.Contains(v, "github.token") || strings.Contains(v, "secrets.") {
					bad("job %s: the step %q has the token (%s) and runs code (%q)", name, s.Name, k, code)
				}
			}
		}
	}
	for k, v := range job.Env {
		bad("job %s sets %s=%q for all its steps", name, k, v)
	}
	checkImages(name, job, bad)
}

// checkDevRules returns every rule of the comment at the top that text breaks.
func checkDevRules(text string) []string {
	var problems []string
	bad := func(format string, a ...any) { problems = append(problems, fmt.Sprintf(format, a...)) }
	var root yaml.Node
	if err := parseWorkflow(text, &root); err != nil {
		return []string{err.Error()}
	}
	var wf devWorkflow
	if err := root.Decode(&wf); err != nil {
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
	if top, err := permissionScopes(&wf.Permissions); err != nil || len(top) != 1 || top["contents"] != "read" {
		bad("the top-level permissions must be exactly contents: read (got %v)", top)
	}

	if wf.Env.Kind != 0 {
		bad("the workflow sets an environment for every job")
	}
	var defaults map[string]map[string]string
	if err := wf.Defaults.Decode(&defaults); err != nil || !reflect.DeepEqual(defaults, map[string]map[string]string{"run": {"shell": "bash"}}) {
		bad("the default shell must be bash, and nothing else a default")
	}
	checkExpressions(devScalars(&root), bad)
	for name := range devWriteScopes {
		if _, ok := wf.Jobs[name]; !ok {
			bad("there is no job %s", name)
		}
	}
	names := slices.Sorted(maps.Keys(wf.Jobs))
	for _, name := range names {
		job := wf.Jobs[name]
		checkDevJob(name, job, bad)
		cs, err := conjuncts(job.If)
		if err != nil {
			bad("job %s: %v", name, err)
		}
		if name == "prepare" {
			continue
		}
		if !devGated(wf.Jobs, name, map[string]bool{}) {
			bad("job %s is not gated on %s (in its condition, or through a job it needs)", name, devGate)
		}
		if slices.Contains(devPublishJobs, name) && !slices.Contains(cs, "inputs.publish") {
			bad("job %s must run only when inputs.publish is set (a conjunct of its own condition)", name)
		}
	}
	checkPrepare(wf.Jobs["prepare"], bad)

	// Banned texts and the image namespace, on every parsed scalar.
	for _, s := range devScalars(&root) {
		for _, b := range devBannedRE {
			m := b.re.FindStringSubmatch(s.value)
			if m == nil || strings.HasPrefix(m[0], "secrets.") && slices.Contains(devAllowedSecrets, m[1]) {
				continue
			}
			bad("%s (%q)", b.reason, m[0])
		}
		if s.isKey || s.key == "registry" && s.value == "ghcr.io" {
			continue
		}
		v := s.value
		for i := strings.Index(v, "ghcr.io"); i >= 0; i = strings.Index(v, "ghcr.io") {
			if !strings.HasPrefix(v[i:], devImagePrefix) {
				bad("names %q: every ghcr.io reference must start with %s (a bare ghcr.io only as a login registry)", s.value, devImagePrefix)
				break
			}
			v = v[i+len("ghcr.io"):]
		}
	}
	return problems
}

// readDevWorkflow returns the development-artefact workflow.
func readDevWorkflow(t *testing.T) string {
	t.Helper()
	text, err := readRel(filepath.Join("..", ".."), devReleaseWorkflow)
	if err != nil {
		t.Fatalf("the development-artefact workflow is required: %v", err)
	}
	return text
}

// readExpectedWorkflow returns the expected workflow.
func readExpectedWorkflow(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(devWorkflowExpected)
	if err != nil {
		t.Fatalf("the expected workflow is required: %v", err)
	}
	return string(data)
}

// checkUpdateAllowed refuses to rewrite the expected workflow in CI, where the
// comparison would then compare the workflow with itself.
func checkUpdateAllowed(update bool, ci string) error {
	if update && ci != "" {
		return errors.New("-update-dev-workflow is set in CI: the comparison would check nothing")
	}
	return nil
}

func TestDevWorkflowIsNotUpdatedInCI(t *testing.T) {
	for _, c := range []struct {
		update  bool
		ci      string
		refused bool
	}{{false, "", false}, {false, "true", false}, {true, "", false}, {true, "true", true}, {true, "false", true}} {
		if err := checkUpdateAllowed(c.update, c.ci); (err != nil) != c.refused {
			t.Errorf("update %v with CI=%q: refused %v, want %v", c.update, c.ci, err != nil, c.refused)
		}
	}
}

// The workflow is the expected one, in every value.
func TestDevWorkflowIsTheExpectedOne(t *testing.T) {
	if err := checkUpdateAllowed(*updateDevWorkflow, os.Getenv("CI")); err != nil {
		t.Fatal(err)
	}
	text := readDevWorkflow(t)
	if *updateDevWorkflow {
		var parsed map[string]any
		if err := parseWorkflow(text, &parsed); err != nil {
			t.Fatal(err)
		}
		var b strings.Builder
		b.WriteString("# The expected value of " + devReleaseWorkflow + ", without its comments\n" +
			"# (internal/devgate/devworkflow_test.go). Review a change of it as a change of the\n" +
			"# workflow. Rewritten by: go test ./internal/devgate -run IsTheExpectedOne -update-dev-workflow\n")
		enc := yaml.NewEncoder(&b)
		enc.SetIndent(2)
		if err := enc.Encode(parsed); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(devWorkflowExpected, []byte(b.String()), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, d := range compareWorkflows(readExpectedWorkflow(t), text) {
		t.Errorf("%s is not %s: %s", devReleaseWorkflow, devWorkflowExpected, d)
	}
}

// The rules hold for the workflow and for the expected value.
func TestDevWorkflowRules(t *testing.T) {
	for name, text := range map[string]string{devReleaseWorkflow: readDevWorkflow(t), devWorkflowExpected: readExpectedWorkflow(t)} {
		for _, p := range checkDevRules(text) {
			t.Errorf("%s: %s", name, p)
		}
	}
}
