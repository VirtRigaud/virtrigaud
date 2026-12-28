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
	"maps"
	"os"
	"os/exec"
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
// alias or tag, replace an asset or edit the GitHub release:
//
//   - it runs only by workflow_dispatch, with a tag input and a publish
//     input that defaults to false (rehearsal);
//   - it has exactly the jobs of devJobScopes, each stating exactly those
//     permissions;
//   - its prepare job first refuses a run whose ref is not the tag, then
//     runs release-tag.sh classify and classify-dev with nothing that can
//     swallow their failure, and exports classify-dev's dev_artefacts and the
//     lowercased owner as job outputs; every other job is gated on
//     dev_artefacts being 'true', in its own condition or through a job it
//     needs; the publishing jobs are gated on the publish input too; a
//     condition is a conjunction only (no ||, no negation, no status function)
//     and no step or job continues on error;
//   - both builds run on the same runner image, leave the upstream files out of
//     the host bundle and are compared; everything later needs the comparison;
//   - no ${{ }} is in a shell line, every shell is bash, and nothing writes
//     GITHUB_ENV or GITHUB_PATH;
//   - a job with an OIDC token runs no repository code;
//   - the asset-upload job runs only gh release upload (never --clobber) and
//     read-only checks, with release-dev-assets.sh before and after it;
//   - every action is one of devActions, pinned by commit SHA, except the SLSA
//     generator's reusable workflow for images, which must be referenced by its
//     release tag (its README, "Referencing the SLSA generator"). The
//     generator's workflow for files is refused: it must be called with
//     contents: write even when it uploads nothing;
//   - the image-push job copies only to devImagePrefix, with the tag <tag>-dev,
//     after it checked that the tag is not there with other content;
//   - no value in it replaces an asset, creates, edits or deletes a GitHub
//     release, marks one latest, writes through the GitHub API, pushes with
//     git, writes to gh-pages or a Helm repository, pushes a latest, semver or
//     alias image tag, names the build tag, overrides the tag lists
//     release-tag.sh reads, reads a repository variable or a secret other than
//     GITHUB_TOKEN, or names an image outside devImagePrefix.
//
// The text checks run on the parsed YAML scalars (keys and values), so a
// comment is never read as code and no comment heuristic can hide code.

// devJobScopes are the jobs of the development-artefact workflow and exactly
// the permissions each states.
var devJobScopes = map[string]map[string]string{
	"prepare":            {"contents": "read"},
	"build-a":            {"contents": "read"},
	"build-b":            {"contents": "read"},
	"compare":            {"contents": "read"},
	"attribute-and-sbom": {"contents": "read"},
	"assemble":           {"contents": "read"},
	"sign-checksums":     {"id-token": "write"},
	"provenance":         {"id-token": "write"},
	devPushJob:           {"id-token": "write", "packages": "write"},
	// The scopes the generator's own jobs ask for.
	devImageProvenanceJob: {"id-token": "write", "packages": "write", "actions": "read"},
	devUploadJob:          {"contents": "write"},
}

// devPublishJobs are the jobs that write outside the workflow run (images,
// release assets); they must run only when the publish input is set.
var devPublishJobs = []string{devPushJob, devImageProvenanceJob, devUploadJob}

// devJobNeeds are the jobs a job must wait for, directly or through others:
// nothing is used before the two builds were compared, nothing is published
// before the files are signed and attested, and the assets come last.
var devJobNeeds = map[string][]string{
	"compare":             {"build-a", "build-b"},
	"attribute-and-sbom":  {"compare"},
	"assemble":            {"compare", "attribute-and-sbom"},
	"sign-checksums":      {"compare", "assemble"},
	"provenance":          {"compare", "assemble"},
	devPushJob:            {"compare", "assemble", "sign-checksums", "provenance"},
	devImageProvenanceJob: {devPushJob},
	devUploadJob:          {"compare", "sign-checksums", "provenance", devPushJob, devImageProvenanceJob},
}

// devUploadJob is the job that uploads release assets; it runs an allowlist
// of commands only (devUploadCommandAllowed).
const devUploadJob = "upload-assets"

// devPushJob is the job that pushes images.
const devPushJob = "push-images"

// devImageProvenanceJob is the job that calls the SLSA generator for them.
const devImageProvenanceJob = "provenance-images"

// devGate is the conjunct that gates a job on classify-dev's answer.
const devGate = "needs.prepare.outputs.dev_artefacts == 'true'"

// devImagePrefix is the only image prefix the workflow may name. GHCR names
// are lowercase and the owner's login may not be, so the owner is the output
// of prepare, which must be devOwnerCommand's (checkPrepare).
const devImagePrefix = "ghcr.io/${{ needs.prepare.outputs.owner }}/virtrigaud-dev/"

// devOwnerCommand is the whole step that lowercases the owner.
const devOwnerCommand = `echo "owner=${GITHUB_REPOSITORY_OWNER,,}" >> "${GITHUB_OUTPUT}"`

// devImagePrefixEnv is the variable that carries devImagePrefix into a shell
// line, which may hold no ${{ }}.
const devImagePrefixEnv = "DEV_IMAGE_PREFIX"

// devRefCheck is the whole first step of prepare.
const devRefCheck = `if [[ "${GITHUB_REF}" != "refs/tags/${TAG}" ]]; then
  echo "::error::run this workflow from the tag it is for (--ref)"
  exit 1
fi`

// devTagInput is the tag as an environment value.
const devTagInput = "${{ inputs.tag }}"

// devActions are the actions the workflow may use. None of them publishes
// anything outside the run but the registry login's use by the push job, and
// none restores a cache.
var devActions = []string{"actions/checkout", "actions/setup-go", "actions/upload-artifact", "actions/download-artifact",
	"anchore/sbom-action/download-syft", "docker/login-action", "sigstore/cosign-installer"}

// slsaGeneratorRE matches the SLSA generator's reusable workflow for images at
// the release tag release.yml documents; it must be referenced by tag.
var slsaGeneratorRE = regexp.MustCompile(
	`^slsa-framework/slsa-github-generator/\.github/workflows/generator_container_slsa3\.yml@v2\.1\.0$`)

// shaPinnedRE matches an action or reusable workflow pinned by commit SHA.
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
	{regexp.MustCompile(`RELEASE_DEV_ARTEFACTS_LIST|RELEASE_SOURCE_ONLY_LIST`), "overrides a tag list release-tag.sh reads"},
	{regexp.MustCompile(`\b(always|failure|cancelled)\s*\(`), "uses a status function that runs a job or step after a failure"},
	{regexp.MustCompile(`^continue-on-error$`), "continues on error"},
	{regexp.MustCompile(`GITHUB_ENV|GITHUB_PATH|BASH_ENV|LD_PRELOAD`), "changes the environment of later steps or of the shell"},
	{regexp.MustCompile(`--upstream[= ]+include`), "puts the upstream files in the host bundle (whether the project redistributes them is not decided)"},
	{regexp.MustCompile(`(?i)buildkit|docker\s+(buildx|build|run|pull)|setup-buildx`), "uses a builder of its own (hack/build-dev-images.sh pins one by digest)"},
	{regexp.MustCompile(`\b(docker\.io|quay\.io|gcr\.io|registry-1\.docker\.io)\b`), "names a registry other than ghcr.io"},
	{regexp.MustCompile(regexp.QuoteMeta(BuildTag)), "names the build tag (the build scripts name it)"},
}

// devAllowedSecrets are the secrets the workflow may read.
var devAllowedSecrets = []string{"GITHUB_TOKEN"}

// devWorkflow is the part of a workflow the structural checks read.
type devWorkflow struct {
	On          yaml.Node         `yaml:"on"`
	Permissions yaml.Node         `yaml:"permissions"`
	Env         map[string]string `yaml:"env"`
	Defaults    devDefaults       `yaml:"defaults"`
	Jobs        map[string]devJob `yaml:"jobs"`
}

// devDefaults are the default run settings of a workflow or job.
type devDefaults struct {
	Run struct {
		Shell string `yaml:"shell"`
	} `yaml:"run"`
}

// devJob is one job of a workflow.
type devJob struct {
	If          string            `yaml:"if"`
	Needs       yaml.Node         `yaml:"needs"`
	Permissions yaml.Node         `yaml:"permissions"`
	Outputs     map[string]string `yaml:"outputs"`
	RunsOn      yaml.Node         `yaml:"runs-on"`
	Container   yaml.Node         `yaml:"container"`
	Services    yaml.Node         `yaml:"services"`
	Env         map[string]string `yaml:"env"`
	Defaults    devDefaults       `yaml:"defaults"`
	Uses        string            `yaml:"uses"`
	With        map[string]string `yaml:"with"`
	Steps       []devStep         `yaml:"steps"`
}

// devStep is one step of a job.
type devStep struct {
	ID    string            `yaml:"id"`
	If    string            `yaml:"if"`
	Uses  string            `yaml:"uses"`
	Run   string            `yaml:"run"`
	Shell string            `yaml:"shell"`
	With  map[string]string `yaml:"with"`
	Env   map[string]string `yaml:"env"`
}

// devDispatch is the workflow_dispatch trigger.
type devDispatch struct {
	Inputs map[string]struct {
		Type    string `yaml:"type"`
		Default string `yaml:"default"`
	} `yaml:"inputs"`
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

// classifyLineRE matches a line that runs one of the tag classifiers.
var classifyLineRE = regexp.MustCompile(`hack/release-tag\.sh\s+classify(-dev)?\s`)

// stepOutputRE matches a job output taken from a step output.
var stepOutputRE = regexp.MustCompile(`^\$\{\{\s*steps\.([A-Za-z0-9_-]+)\.outputs\.dev_artefacts\s*\}\}$`)

// ownerOutputRE matches the job output of the lowercased owner.
var ownerOutputRE = regexp.MustCompile(`^\$\{\{\s*steps\.([A-Za-z0-9_-]+)\.outputs\.owner\s*\}\}$`)

// checkPrepare checks the prepare job: the ref check first, both
// classifiers with nothing that swallows their failure, dev_artefacts
// exported from the classify-dev step, and the owner lowercased.
func checkPrepare(prepare devJob, bad func(string, ...any)) {
	if len(prepare.Steps) == 0 {
		bad("the prepare job has no steps")
		return
	}
	first := prepare.Steps[0]
	if strings.TrimSpace(first.Run) != devRefCheck || first.If != "" || len(first.Env) != 1 || first.Env["TAG"] != devTagInput {
		bad("the first step of prepare must refuse a run whose ref is not refs/tags/<inputs.tag> (exactly devRefCheck, with TAG from the input)")
	}
	ownerSteps := map[string]bool{}
	var classify, classifyDev bool
	devStepIDs := map[string]bool{}
	for _, s := range prepare.Steps {
		if s.ID != "" && strings.TrimSpace(s.Run) == devOwnerCommand && len(s.Env) == 0 {
			ownerSteps[s.ID] = true
		}
		if strings.Contains(s.Run, "set +e") || strings.Contains(s.Run, "set +o errexit") {
			bad("prepare must not turn off errexit")
		}
		for _, l := range strings.Split(s.Run, "\n") {
			m := classifyLineRE.FindStringSubmatch(l + " ")
			if m == nil {
				continue
			}
			if s.If != "" || s.Env["TAG"] != devTagInput || !strings.Contains(l, `"${TAG}"`) {
				bad("the classify line %q must always run, for the tag input", strings.TrimSpace(l))
			}
			if strings.Contains(l, "||") || strings.Contains(l, ";") || strings.Contains(l, "&") && !strings.Contains(l, "&&") {
				bad("the classify line %q can swallow a refusal", strings.TrimSpace(l))
			}
			if m[1] == "" {
				classify = true
				continue
			}
			classifyDev = true
			if !strings.Contains(l, "GITHUB_OUTPUT") {
				bad("classify-dev must write dev_artefacts to $GITHUB_OUTPUT (%q)", strings.TrimSpace(l))
			} else if s.ID != "" {
				devStepIDs[s.ID] = true
			}
		}
	}
	if !classify {
		bad("prepare must run hack/release-tag.sh classify")
	}
	if !classifyDev {
		bad("prepare must run hack/release-tag.sh classify-dev")
	}
	o := ownerOutputRE.FindStringSubmatch(strings.TrimSpace(prepare.Outputs["owner"]))
	if o == nil || !ownerSteps[o[1]] {
		bad("prepare must export owner from a step that is exactly %s", devOwnerCommand)
	}
	m := stepOutputRE.FindStringSubmatch(strings.TrimSpace(prepare.Outputs["dev_artefacts"]))
	if m == nil || !devStepIDs[m[1]] {
		bad("prepare must export dev_artefacts from the step that runs classify-dev into $GITHUB_OUTPUT")
	}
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

// shellSegmentRE splits a shell line into its simple commands.
var shellSegmentRE = regexp.MustCompile(`&&|\|\||;|\|`)

// substRE matches an innermost command substitution.
var substRE = regexp.MustCompile(`\$\(([^()]*)\)`)

// assignRE matches a leading variable assignment.
var assignRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=("[^"]*"|'[^']*'|\S*)\s*`)

// shellCommands returns the simple commands of a script (command
// substitutions included), each trimmed and without leading assignments,
// negation or control keywords. It refuses what it cannot read: backticks,
// here-documents and eval.
func shellCommands(script string) ([]string, error) {
	if strings.Contains(script, "`") || strings.Contains(script, "<<") || regexp.MustCompile(`\beval\b`).MatchString(script) {
		return nil, errors.New("uses backticks, a here-document or eval")
	}
	script = strings.ReplaceAll(script, "\\\n", " ")
	var cmds []string
	for {
		m := substRE.FindStringSubmatchIndex(script)
		if m == nil {
			break
		}
		cmds = append(cmds, script[m[2]:m[3]])
		script = script[:m[0]] + "SUBST" + script[m[1]:]
	}
	if strings.Contains(script, "$(") {
		return nil, errors.New("has a nested command substitution it cannot read")
	}
	var out []string
	for _, line := range append(strings.Split(script, "\n"), cmds...) {
		for _, seg := range shellSegmentRE.Split(line, -1) {
			seg = strings.TrimSpace(seg)
			for {
				before := seg
				seg = strings.TrimSpace(strings.TrimPrefix(seg, "!"))
				for _, kw := range []string{"if ", "then ", "else ", "elif ", "do ", "while ", "until "} {
					seg = strings.TrimSpace(strings.TrimPrefix(seg, kw))
				}
				seg = strings.TrimSpace(assignRE.ReplaceAllString(seg, ""))
				if seg == before {
					break
				}
			}
			switch {
			case seg == "", strings.HasPrefix(seg, "#"), strings.HasPrefix(seg, "for "),
				slices.Contains([]string{"fi", "done", "then", "else", "do", "{", "}"}, seg):
				continue
			}
			out = append(out, seg)
		}
	}
	return out, nil
}

// devUploadReadOnly are the first words of the read-only commands the
// asset-upload job may run besides gh.
var devUploadReadOnly = []string{"echo", "printf", "test", "[", "[[", "]]", "sha256sum", "jq", "grep", "ls", "cat",
	"sort", "diff", "cmp", "comm", "wc", "set", "cd", "exit", "basename", "mapfile", "read", "local", "mkdir"}

// devAssetsScript is the repository check of the release the asset-upload job
// runs; it reads files only.
const devAssetsScript = "bash src/hack/release-dev-assets.sh "

// devUploadCommandAllowed reports whether the asset-upload job may run cmd:
// gh release upload (without --clobber), a read-only gh release view or gh
// api call, a read-only shell command, or a repository check.
func devUploadCommandAllowed(cmd string) bool {
	f := strings.Fields(cmd)
	if len(f) == 0 {
		return true
	}
	if f[0] == "gh" {
		switch {
		case len(f) >= 3 && f[1] == "release" && f[2] == "upload":
			return !strings.Contains(cmd, "--clobber")
		case len(f) >= 3 && f[1] == "release" && (f[2] == "view" || f[2] == "list"):
			return true
		case len(f) >= 2 && f[1] == "api":
			return !regexp.MustCompile(`\s-[fFX]|\s--(field|raw-field|input|method)\b`).MatchString(" " + cmd)
		}
		return false
	}
	return strings.HasPrefix(cmd, devAssetsScript) || slices.Contains(devUploadReadOnly, f[0])
}

// imageCommandRE matches a command that can push, tag or delete an image.
var imageCommandRE = regexp.MustCompile(`\b(docker\s|podman|buildah|crane|oras|regctl|skopeo\s+(copy|sync|delete))`)

// devSkopeoCopy is the one command that pushes: to the tag <tag>-dev of a
// component under devImagePrefix, keeping the digest.
const devSkopeoCopy = `skopeo copy --preserve-digests "oci-archive:a/images/${c}-dev-image.oci.tar" ` +
	`"docker://${` + devImagePrefixEnv + `}${c}:${TAG}-dev"`

// devTagInspect reads that tag; the push job must do so in a step before.
const devTagInspect = `if skopeo inspect --raw "docker://${` + devImagePrefixEnv + `}${c}:${TAG}-dev" > there`

// checkPushImages checks that the push job's only image command is
// devSkopeoCopy, after a step that looks whether the tag exists, and that
// cosign names images by digest under devImagePrefix.
func checkPushImages(job devJob, bad func(string, ...any)) {
	inspected, copies := false, 0
	for _, s := range job.Steps {
		run := strings.ReplaceAll(s.Run, "\\\n", " ")
		for _, l := range strings.Split(run, "\n") {
			l = strings.TrimSpace(l)
			if imageCommandRE.MatchString(l) {
				if l != devSkopeoCopy {
					bad("%s runs %q; the only command that may write an image is %s", devPushJob, l, devSkopeoCopy)
					continue
				}
				copies++
				if !inspected {
					bad("%s pushes before a step that refuses a tag with other content", devPushJob)
				}
				if s.Env["TAG"] != devTagInput || s.Env[devImagePrefixEnv] != devImagePrefix {
					bad("the push step must take TAG from the input and %s from the constant prefix", devImagePrefixEnv)
				}
			}
			if strings.HasPrefix(l, "cosign ") && !strings.HasSuffix(l, `"${`+devImagePrefixEnv+`}${c}@${want}"`) {
				bad("%s runs %q; cosign must name the image by digest under %s", devPushJob, l, devImagePrefix)
			}
		}
		if strings.Contains(run, devTagInspect) && strings.Contains(run, "never replaced") && strings.Contains(run, "exit 1") {
			inspected = true
		}
	}
	if copies != 1 {
		bad("%s must push with exactly one %s", devPushJob, devSkopeoCopy)
	}
}

// devNeeds reports whether job waits for other, directly or through others.
func devNeeds(jobs map[string]devJob, job, other string, seen map[string]bool) bool {
	if seen[job] {
		return false
	}
	seen[job] = true
	j := jobs[job]
	needs, err := needsOf(&j.Needs)
	if err != nil {
		return false
	}
	return slices.ContainsFunc(needs, func(n string) bool { return n == other || devNeeds(jobs, n, other, seen) })
}

// runText returns every shell line of a job, continuation lines joined.
func runText(job devJob) string {
	var out []string
	for _, s := range job.Steps {
		out = append(out, strings.ReplaceAll(s.Run, "\\\n", " "))
	}
	return strings.Join(out, "\n")
}

// repoCodeRE matches a shell line that runs code of the repository, or gets it.
var repoCodeRE = regexp.MustCompile(`\bhack/|\bgo\s+(run|build|test|install|generate)\b|\bmake\b|\bgit\s|\bcurl\b|\bwget\b|\bgh\b`)

// devRunners are the runner images the workflow may use.
var devRunners = []string{"ubuntu-22.04", "ubuntu-24.04"}

// checkDevSteps checks what holds for the steps of every job: the runner, the
// shell, what a shell line may hold, the checkout and the caches; and, for a
// job with an OIDC token, that it runs no repository code.
func checkDevSteps(name string, job devJob, bad func(string, ...any)) {
	if job.Uses == "" && !slices.Contains(devRunners, job.RunsOn.Value) {
		bad("job %s runs on %q, want one of %v", name, job.RunsOn.Value, devRunners)
	}
	if job.Container.Kind != 0 || job.Services.Kind != 0 {
		bad("job %s runs in or beside a container", name)
	}
	if sh := job.Defaults.Run.Shell; sh != "" && sh != "bash" {
		bad("job %s uses the shell %q", name, sh)
	}
	_, signs := devJobScopes[name]["id-token"]
	for _, s := range job.Steps {
		if s.Shell != "" && s.Shell != "bash" {
			bad("job %s uses the shell %q", name, s.Shell)
		}
		if strings.Contains(s.Run, "${{") {
			bad("job %s puts an expression in a shell line; pass it through env", name)
		}
		if strings.HasPrefix(s.Uses, "actions/checkout@") {
			if signs {
				bad("job %s has an OIDC token and checks out the repository", name)
			}
			if s.With["persist-credentials"] != "false" || s.With["ref"] != "" || s.With["repository"] != "" {
				bad("job %s must check out the run's own commit with persist-credentials: false", name)
			}
		}
		if signs && repoCodeRE.MatchString(s.Run) {
			bad("job %s has an OIDC token and runs repository code (%q)", name, repoCodeRE.FindString(s.Run))
		}
		if strings.HasPrefix(s.Uses, "actions/setup-go@") && s.With["cache"] != "false" {
			bad("job %s restores a build cache (setup-go needs cache: false)", name)
		}
	}
}

// devBuildCommands are the lines both build jobs must run.
var devBuildCommands = []string{
	`bash hack/build-dev-preview.sh --require-clean "${TAG}" "${out}/preview"`,
	`grep -q -x 'at-tag: true' "${out}/preview/BUILD-INFO-dev.txt"`,
	`bash hack/build-host-bundle.sh --upstream omit --sysext --preview "${out}/preview" "${TAG}" "${out}/bundle"`,
	`bash hack/build-dev-images.sh "${out}/preview" "${out}/images"`,
}

// devCompareCommands are the lines the compare job must run.
var devCompareCommands = []string{
	`bash hack/build-dev-preview.sh --compare "${a}/preview" "${b}/preview"`,
	`diff -r "${a}/bundle" "${b}/bundle"`,
	`bash hack/build-dev-images.sh --compare "${a}/images" "${b}/images"`,
}

// needLines reports every line of want that job does not run as a whole line.
func needLines(name string, job devJob, want []string, bad func(string, ...any)) {
	var lines []string
	for _, l := range strings.Split(runText(job), "\n") {
		lines = append(lines, strings.TrimSpace(l))
	}
	for _, w := range want {
		if !slices.Contains(lines, w) {
			bad("job %s must run %q", name, w)
		}
	}
}

// checkBuilds checks what prepare asks of the release, the two builds, their comparison and the check of the
// assembled files.
func checkBuilds(jobs map[string]devJob, bad func(string, ...any)) {
	a, b := jobs["build-a"], jobs["build-b"]
	if a.RunsOn.Value != b.RunsOn.Value {
		bad("the two builds run on different images (%s, %s)", a.RunsOn.Value, b.RunsOn.Value)
	}
	needLines("prepare", jobs["prepare"], []string{
		`bash hack/release-dev-assets.sh release "${TAG}" "${RUNNER_TEMP}/release.json" "${RUNNER_TEMP}/latest.json"`,
		`[[ "$(git rev-parse "refs/tags/${TAG}^{commit}")" == "${GITHUB_SHA}" ]]`,
	}, bad)
	needLines("build-a", a, devBuildCommands, bad)
	needLines("build-b", b, devBuildCommands, bad)
	needLines("compare", jobs["compare"], devCompareCommands, bad)
	needLines("attribute-and-sbom", jobs["attribute-and-sbom"], []string{
		`bash hack/verify-host-bundle.sh "${f}"`,
		`PREVIEW_DIR="${RUNNER_TEMP}/a/preview" bash hack/verify-dev-notices.sh`,
	}, bad)
	needLines("assemble", jobs["assemble"], []string{
		`CHECK_BINARIES=1 bash hack/verify-release-artifacts.sh --dev "${files}"`}, bad)
}

// checkUpload checks the asset-upload job: an allowlist of commands, and the
// checks of the release in the steps right before and after the one upload.
func checkUpload(up devJob, bad func(string, ...any)) {
	const (
		before = devAssetsScript + `before "${TAG}" before dev-files`
		upload = `gh release upload "${TAG}" dev-files/* --repo "${GITHUB_REPOSITORY}"`
		after  = devAssetsScript + `after "${TAG}" before after dev-files`
	)
	var order []string
	for _, s := range up.Steps {
		cmds, err := shellCommands(s.Run)
		if err != nil {
			bad("job %s: a step %v", devUploadJob, err)
			continue
		}
		for _, c := range cmds {
			if !devUploadCommandAllowed(c) {
				bad("job %s runs %q: it may run only gh release upload and read-only checks", devUploadJob, c)
			}
		}
		if t := strings.TrimSpace(s.Run); t == before || t == after || strings.Contains(t, "gh release upload") {
			if s.If != "" || s.Env["TAG"] != devTagInput {
				bad("job %s: the step %q must always run, for the tag input", devUploadJob, t)
			}
			order = append(order, t)
		}
	}
	if !slices.Equal(order, []string{before, upload, after}) {
		bad("job %s must run, each as a step of its own and in this order, %q (got %q)", devUploadJob,
			[]string{before, upload, after}, order)
	}
}

// allEnv returns every value each environment variable of a job is set to.
func allEnv(job devJob) map[string][]string {
	out := map[string][]string{}
	for k, v := range job.Env {
		out[k] = append(out[k], v)
	}
	for _, s := range job.Steps {
		for k, v := range s.Env {
			out[k] = append(out[k], v)
		}
	}
	return out
}

// checkDevWorkflow returns every way text breaks the structure the
// development-artefact workflow must keep (see the comment at the top).
func checkDevWorkflow(text string) []string {
	var problems []string
	bad := func(format string, a ...any) { problems = append(problems, fmt.Sprintf(format, a...)) }
	var root yaml.Node
	if err := yaml.Unmarshal([]byte(text), &root); err != nil {
		return []string{fmt.Sprintf("not a workflow: %v", err)}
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

	// Permissions: read-only at the top, write scopes only where allowed.
	if top, err := permissionScopes(&wf.Permissions); err != nil || len(top) != 1 || top["contents"] != "read" {
		bad("the top-level permissions must be exactly contents: read (got %v)", top)
	}
	if wf.Defaults.Run.Shell != "bash" || len(wf.Env) != 0 {
		bad("the default shell must be bash (it stops at a failing pipe), and the workflow has no top-level env")
	}
	names := make([]string, 0, len(wf.Jobs))
	for name := range wf.Jobs {
		names = append(names, name)
	}
	sort.Strings(names)
	for name := range devJobScopes {
		if _, ok := wf.Jobs[name]; !ok {
			bad("there is no %s job", name)
		}
	}
	for _, name := range names {
		job := wf.Jobs[name]
		want, ok := devJobScopes[name]
		if !ok {
			bad("job %s is not one of the workflow's jobs", name)
		}
		scopes, err := permissionScopes(&job.Permissions)
		if err != nil {
			bad("job %s: %v", name, err)
			continue
		}
		if !maps.Equal(scopes, want) {
			bad("job %s states the permissions %v, want exactly %v", name, scopes, want)
		}
		for _, n := range devJobNeeds[name] {
			if !devNeeds(wf.Jobs, name, n, map[string]bool{}) {
				bad("job %s does not wait for %s", name, n)
			}
		}
		checkDevSteps(name, job, bad)
		for k, v := range allEnv(job) {
			if k == devImagePrefixEnv && !slices.Equal(v, slices.Repeat([]string{devImagePrefix}, len(v))) {
				bad("job %s sets %s to %q, want %s", name, devImagePrefixEnv, v, devImagePrefix)
			}
		}
	}
	checkBuilds(wf.Jobs, bad)

	// Conditions: plain conjunctions; every job but prepare gated on
	// classify-dev; the publishing jobs on the publish input too.
	for _, name := range names {
		job := wf.Jobs[name]
		cs, err := conjuncts(job.If)
		if err != nil {
			bad("job %s: %v", name, err)
		}
		for _, s := range job.Steps {
			if _, err := conjuncts(s.If); err != nil {
				bad("job %s step: %v", name, err)
			}
		}
		if name == "prepare" {
			continue
		}
		if !devGated(wf.Jobs, name, map[string]bool{}) {
			bad("job %s is not gated on %s (in its condition, or through a job it needs)", name, devGate)
		}
		if slices.Contains(devPublishJobs, name) && !slices.Contains(cs, "inputs.publish") &&
			!slices.Contains(cs, "inputs.publish == true") {
			bad("job %s must run only when inputs.publish is set (a conjunct of its own condition)", name)
		}
	}
	if prepare, ok := wf.Jobs["prepare"]; ok {
		checkPrepare(prepare, bad)
	}

	// Pinned actions of the allowlist; the generator only for the images.
	for _, name := range names {
		job := wf.Jobs[name]
		uses := []string{job.Uses}
		for _, s := range job.Steps {
			uses = append(uses, s.Uses)
		}
		for _, u := range uses {
			action, _, _ := strings.Cut(u, "@")
			switch {
			case u == "", name == devImageProvenanceJob && u == job.Uses && slsaGeneratorRE.MatchString(u):
			case !shaPinnedRE.MatchString(u):
				bad("job %s uses %s: actions must be pinned by commit SHA (the SLSA generator for images by v2.1.0)", name, u)
			case !slices.Contains(devActions, action):
				bad("job %s uses %s, which is not one of %v", name, u, devActions)
			case action == "docker/login-action" && name != devPushJob:
				bad("job %s logs in to a registry", name)
			}
		}
	}
	if g := wf.Jobs[devImageProvenanceJob]; g.With["image"] != devImagePrefix+"${{ matrix.component }}" ||
		g.With["digest"] != "${{ fromJSON(needs.compare.outputs.images)[matrix.component] }}" {
		bad("job %s must attest the compared digests under %s", devImageProvenanceJob, devImagePrefix)
	}
	if up, ok := wf.Jobs[devUploadJob]; ok {
		checkUpload(up, bad)
	}
	if push, ok := wf.Jobs[devPushJob]; ok {
		checkPushImages(push, bad)
	}

	// Banned texts and the image namespace, on every parsed scalar.
	for _, s := range devScalars(&root) {
		for _, b := range devBannedRE {
			m := b.re.FindStringSubmatch(s.value)
			if m == nil {
				continue
			}
			if strings.HasPrefix(m[0], "secrets.") && slices.Contains(devAllowedSecrets, m[1]) {
				continue
			}
			bad("%s (%q)", b.reason, m[0])
		}
		if s.isKey {
			continue
		}
		if s.key == "registry" && s.value == "ghcr.io" {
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

// The development-artefact workflow is there and keeps its structure.
func TestDevWorkflowStructure(t *testing.T) {
	for _, p := range checkDevWorkflow(readDevWorkflow(t)) {
		t.Errorf("%s: %s", devReleaseWorkflow, p)
	}
}

// devMutation is one change of the workflow that the checks must refuse: old
// is replaced by new, once, in the text of job (the whole file when empty).
// want is part of the message that must be among the problems.
type devMutation struct {
	job, old, new, want string
}

// apply returns text with the mutation, or an error when it changes nothing.
func (m devMutation) apply(text string) (string, error) {
	start, end := 0, len(text)
	if m.job != "" {
		start = strings.Index(text, "\n  "+m.job+":\n")
		if start < 0 {
			return "", fmt.Errorf("no job %s", m.job)
		}
		start++
		if next := regexp.MustCompile(`\n  [a-z][a-z-]*:\n`).FindStringIndex(text[start:]); next != nil {
			end = start + next[0] + 1
		}
	}
	body := text[start:end]
	if !strings.Contains(body, m.old) || m.old == m.new {
		return "", fmt.Errorf("nothing to change: %q is not in %q", m.old, m.job)
	}
	return text[:start] + strings.Replace(body, m.old, m.new, 1) + text[end:], nil
}

// devMutations break every rule of the workflow's structure, on the
// workflow itself.
func devMutations() map[string]devMutation {
	const (
		gate     = "    if: ${{ needs.prepare.outputs.dev_artefacts == 'true' }}\n"
		pubGate  = "    if: ${{ needs.prepare.outputs.dev_artefacts == 'true' && inputs.publish }}\n"
		cls      = "          bash hack/release-tag.sh classify \"${TAG}\"\n"
		cdev     = "          bash hack/release-tag.sh classify-dev \"${TAG}\" >> \"${GITHUB_OUTPUT}\"\n"
		upload   = `          gh release upload "${TAG}" dev-files/* --repo "${GITHUB_REPOSITORY}"` + "\n"
		skopeo   = `            skopeo copy --preserve-digests "oci-archive:a/images/${c}-dev-image.oci.tar" "docker://${DEV_IMAGE_PREFIX}${c}:${TAG}-dev"` + "\n"
		prefix   = "          DEV_IMAGE_PREFIX: " + devImagePrefix + "\n"
		sign     = "          cosign sign-blob --yes"
		buildCmd = `          bash hack/build-dev-preview.sh --require-clean`
		readOnly = "    permissions:\n      contents: read\n"
		oidc     = "    permissions:\n      id-token: write\n"
		checkout = "      - name: Checkout\n        uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1\n        with:\n          persist-credentials: false\n"
	)
	// insert puts a line before old; after puts one after it.
	insert := func(job, old, line, want string) devMutation { return devMutation{job, old, line + "\n" + old, want} }
	return map[string]devMutation{
		// Trigger and inputs.
		"a push trigger":           {"", "  workflow_dispatch:\n", "  push:\n    tags: ['v*']\n  workflow_dispatch:\n", "workflow_dispatch only"},
		"a release trigger":        {"", "  workflow_dispatch:\n", "  release:\n  workflow_dispatch:\n", "workflow_dispatch only"},
		"publish defaults to true": {"", "        default: false\n", "        default: true\n", "publish that defaults to false"},
		"no tag input":             {"", "      tag:\n        description", "      ref:\n        description", "string input tag"},
		// Permissions: every job has exactly its own.
		"a write scope at the top":         {"", "permissions:\n  contents: read\n\ndefaults", "permissions:\n  contents: write\n\ndefaults", "top-level permissions"},
		"write-all at the top":             {"", "permissions:\n  contents: read\n\ndefaults", "permissions: write-all\n\ndefaults", "top-level permissions"},
		"contents: write in prepare":       {"prepare", readOnly, strings.Replace(readOnly, "read", "write", 1), "job prepare states"},
		"contents: write in a build job":   {"build-a", readOnly, strings.Replace(readOnly, "read", "write", 1), "job build-a states"},
		"id-token in a build job":          {"build-b", readOnly, readOnly + "      id-token: write\n", "job build-b states"},
		"packages in compare":              {"compare", readOnly, readOnly + "      packages: write\n", "job compare states"},
		"packages in assemble":             {"assemble", readOnly, readOnly + "      packages: write\n", "job assemble states"},
		"contents: write for the SBOMs":    {"attribute-and-sbom", readOnly, strings.Replace(readOnly, "read", "write", 1), "job attribute-and-sbom states"},
		"another scope for signing":        {"sign-checksums", oidc, oidc + "      contents: write\n", "job sign-checksums states"},
		"another scope for the provenance": {"provenance", oidc, oidc + "      contents: write\n", "job provenance states"},
		"contents for the push":            {devPushJob, oidc, oidc + "      contents: write\n", "job push-images states"},
		"contents for the generator":       {devImageProvenanceJob, oidc, oidc + "      contents: write\n", "job provenance-images states"},
		"packages for the upload":          {devUploadJob, "      contents: write\n", "      contents: write\n      packages: write\n", "job upload-assets states"},
		"a job without permissions":        {"compare", readOnly, "", "job compare states"},
		"another job":                      {"", "\n  build-b:\n", "\n  extra:\n    needs: [prepare, compare]\n    runs-on: ubuntu-22.04\n    steps: []\n\n  build-b:\n", "job extra is not one"},
		"no upload-assets job":             {"", "\n  upload-assets:\n", "\n  upload-other:\n", "there is no upload-assets job"},
		"no compare job":                   {"", "\n  compare:\n", "\n  other:\n", "there is no compare job"},
		// The ref check and the classifiers.
		"the ref check dropped":          {"prepare", "            exit 1\n", "            true\n", "first step of prepare"},
		"the ref check inverted":         {"prepare", `"${GITHUB_REF}" != `, `"${GITHUB_REF}" == `, "first step of prepare"},
		"the ref check of a branch":      {"prepare", `"refs/tags/${TAG}" ]]; then`, `"refs/heads/${TAG}" ]]; then`, "first step of prepare"},
		"the ref check of another value": {"prepare", "          TAG: ${{ inputs.tag }}\n", "          TAG: ${{ github.ref_name }}\n", "first step of prepare"},
		"the ref check not first":        {"prepare", "    steps:\n", "    steps:\n      - run: echo x\n", "first step of prepare"},
		"a conditional ref check":        {"prepare", "        env:\n", "        if: inputs.publish\n        env:\n", "first step of prepare"},
		"no classify-dev":                {"prepare", cdev, "", "must run hack/release-tag.sh classify-dev"},
		"no classify":                    {"prepare", cls, "", "must run hack/release-tag.sh classify"},
		"classify-dev || true":           {"prepare", cdev, strings.TrimSuffix(cdev, "\n") + " || true\n", "swallow a refusal"},
		"classify || true":               {"prepare", cls, strings.TrimSuffix(cls, "\n") + " || true\n", "swallow a refusal"},
		"classify; true":                 {"prepare", cls, strings.TrimSuffix(cls, "\n") + "; true\n", "swallow a refusal"},
		"classify-dev without an output": {"prepare", cdev, "          bash hack/release-tag.sh classify-dev \"${TAG}\"\n", "must write dev_artefacts to $GITHUB_OUTPUT"},
		"classify-dev of a fixed tag":    {"prepare", cdev, strings.Replace(cdev, "${TAG}", "v0.6.0-beta.1", 1), "for the tag input"},
		"classify-dev only to publish":   {"prepare", "        id: classify\n", "        id: classify\n        if: inputs.publish\n", "must always run"},
		"set +e before classify":         {"prepare", cls, "          set +e\n" + cls, "errexit"},
		"another shell for classify":     {"prepare", "        id: classify\n", "        id: classify\n        shell: sh\n", "the shell"},
		"continue-on-error on classify":  {"prepare", "        id: classify\n", "        id: classify\n        continue-on-error: true\n", "continues on error"},
		"continue-on-error on a job":     {"build-a", gate, gate + "    continue-on-error: true\n", "continues on error"},
		"no dev_artefacts output":        {"prepare", "      dev_artefacts: ${{ steps.classify.outputs.dev_artefacts }}\n", "", "export dev_artefacts"},
		"a fixed dev_artefacts output":   {"prepare", "${{ steps.classify.outputs.dev_artefacts }}", "'true'", "export dev_artefacts"},
		"the output of another step":     {"prepare", "steps.classify.outputs.dev_artefacts", "steps.owner.outputs.dev_artefacts", "export dev_artefacts"},
		"a list override at the top":     {"", "\ndefaults:", "\nenv:\n  RELEASE_DEV_ARTEFACTS_LIST: /tmp/x\n\ndefaults:", "overrides a tag list"},
		"a list override on classify":    {"prepare", "        id: classify\n        env:\n", "        id: classify\n        env:\n          RELEASE_SOURCE_ONLY_LIST: /dev/null\n", "overrides a tag list"},
		"a GITHUB_ENV write":             insert("prepare", cls, `          echo "X=1" >> "${GITHUB_ENV}"`, "environment of later steps"),
		"a GITHUB_PATH write":            insert("build-a", buildCmd, `          echo /x >> "${GITHUB_PATH}"`, "environment of later steps"),
		"BASH_ENV":                       {"build-a", "          TAG: ${{ inputs.tag }}\n", "          TAG: ${{ inputs.tag }}\n          BASH_ENV: x\n", "environment of later steps"},
		"a top-level environment":        {"", "\ndefaults:", "\nenv:\n  X: y\n\ndefaults:", "no top-level env"},
		"the tag's release not checked":  {"prepare", "bash hack/release-dev-assets.sh release ", "echo ", "prepare must run"},
		"the tag's commit not checked":   {"prepare", "^{commit}\")\" ==", "^{commit}\")\" !=", "prepare must run"},
		// The owner.
		"the owner not lowercased":      {"prepare", "${GITHUB_REPOSITORY_OWNER,,}", "${GITHUB_REPOSITORY_OWNER}", "export owner"},
		"the owner from the expression": {"prepare", "${{ steps.owner.outputs.owner }}", "${{ github.repository_owner }}", "export owner"},
		// Gates and order.
		"a job not gated on dev_artefacts":  {"build-a", gate, "", "job build-a is not gated"},
		"a gate that does not need prepare": {"build-a", "    needs: prepare\n", "", "job build-a is not gated"},
		"a gate in a disjunction":           {"build-a", "== 'true' }}", "== 'true' || true }}", "holds ||"},
		"push-images without publish":       {devPushJob, pubGate, gate, "only when inputs.publish is set"},
		"provenance-images without publish": {devImageProvenanceJob, pubGate, gate, "only when inputs.publish is set"},
		"upload-assets without publish":     {devUploadJob, pubGate, gate, "only when inputs.publish is set"},
		"upload-assets without a condition": {devUploadJob, pubGate, "", "only when inputs.publish is set"},
		"push-images with always()":         {devPushJob, "${{ needs", "${{ always() && needs", "status function"},
		"push-images with !publish":         {devPushJob, "&& inputs.publish", "&& !inputs.publish", "holds a negation"},
		"push-images with publish || x":     {devPushJob, "&& inputs.publish", "&& (inputs.publish || true)", "holds ||"},
		"a step with failure()":             {"build-a", "      - name: Build\n", "      - name: Build\n        if: failure()\n", "status function"},
		"attribution before the comparison": {"attribute-and-sbom", "[prepare, compare]", "[prepare, build-a]", "does not wait for compare"},
		"signing before the checks":         {"sign-checksums", "[prepare, assemble]", "[prepare, compare]", "does not wait for assemble"},
		"a push before the signature":       {devPushJob, "assemble, sign-checksums, provenance]", "assemble, provenance]", "does not wait for sign-checksums"},
		"an upload before the push":         {devUploadJob, "provenance, push-images, provenance-images]", "provenance]", "does not wait for push-images"},
		// The builds and their comparison.
		"builds on two images":           {"build-b", "runs-on: ubuntu-22.04", "runs-on: ubuntu-24.04", "different images"},
		"another runner":                 {"compare", "runs-on: ubuntu-22.04", "runs-on: self-hosted", "runs on"},
		"a container":                    {"build-a", "    runs-on:", "    container: alpine\n    runs-on:", "container"},
		"the upstream files bundled":     {"build-a", "--upstream omit", "--upstream include", "upstream files"},
		"a build of a dirty tree":        {"build-b", " --require-clean", "", "build-b must run"},
		"a build not at the tag":         {"build-a", "'at-tag: true'", "'at-tag: .*'", "build-a must run"},
		"the programs not compared":      {"compare", `"${b}/preview"`, `"${a}/preview"`, "compare must run"},
		"the bundles not compared":       {"compare", "          diff -r \"${a}/bundle\" \"${b}/bundle\"\n", "", "compare must run"},
		"the images' difference ignored": {"compare", `"${b}/images"`, `"${b}/images" || true`, "compare must run"},
		"the host bundle not verified":   {"attribute-and-sbom", "bash hack/verify-host-bundle.sh", "echo", "attribute-and-sbom must run"},
		"the attribution not verified":   {"attribute-and-sbom", "bash hack/verify-dev-notices.sh", "true", "attribute-and-sbom must run"},
		"the files not verified":         {"assemble", "CHECK_BINARIES=1 bash hack/verify-release-artifacts.sh --dev", "bash hack/verify-release-artifacts.sh", "assemble must run"},
		"a restored build cache":         {"build-a", "cache: false", "cache: true", "restores a build cache"},
		"a cache action":                 {"build-a", "actions/setup-go@d8cbb8045d7f43706b9177cceb36c1f91a6644d5", "actions/cache@55cc8345863c7cc4c66a329aec7e433d2d1c52a9", "is not one of"},
		"a builder of its own": {"build-a", "actions/setup-go@d8cbb8045d7f43706b9177cceb36c1f91a6644d5",
			"docker/setup-buildx-action@f87e5991a6d7451dcb8d9637bfbc97413f497069", "a builder of its own"},
		// Shell lines and the checkout.
		"an input in a shell line":   {"build-a", buildCmd + ` "${TAG}"`, buildCmd + ` "${{ inputs.tag }}"`, "an expression in a shell line"},
		"a context in a shell line":  {devPushJob, "          for c in", "          echo ${{ github.actor }}\n          for c in", "an expression in a shell line"},
		"another default shell":      {"", "    shell: bash\n", "    shell: sh\n", "default shell"},
		"another shell for a job":    {"build-a", "    steps:\n", "    defaults:\n      run:\n        shell: sh\n    steps:\n", "the shell"},
		"a step condition with ||":   {"build-a", "      - name: Build\n", "      - name: Build\n        if: true || false\n", "job build-a step"},
		"unknown permissions":        {"build-a", readOnly, "    permissions: everything\n", "unknown permissions"},
		"a Python step":              {"compare", "      - name: Record", "      - shell: python\n        run: print(1)\n      - name: Record", "the shell"},
		"credentials left behind":    {"build-a", "persist-credentials: false", "persist-credentials: true", "persist-credentials"},
		"a checkout of another ref":  {"build-a", "          persist-credentials: false\n", "          persist-credentials: false\n          ref: main\n", "the run's own commit"},
		"another repository's code":  {"build-b", "          persist-credentials: false\n", "          persist-credentials: false\n          repository: x/y\n", "the run's own commit"},
		"a checkout where it signs":  {"sign-checksums", "    steps:\n", "    steps:\n" + checkout, "has an OIDC token and checks out"},
		"a script where it signs":    insert("sign-checksums", sign, "          bash hack/release-tag.sh classify x", "runs repository code"),
		"a script in the provenance": insert("provenance", "          cosign attest-blob", "          go run ./hack/x", "runs repository code"),
		"a script where it pushes":   insert(devPushJob, skopeo, "            bash hack/x.sh", "runs repository code"),
		// Actions.
		"an action pinned by tag":        {"build-a", "actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1", "actions/checkout@v7", "pinned by commit SHA"},
		"the generator by a branch":      {devImageProvenanceJob, "slsa3.yml@v2.1.0", "slsa3.yml@main", "pinned by commit SHA"},
		"the generator for files":        {devImageProvenanceJob, "generator_container_slsa3", "generator_generic_slsa3", "pinned by commit SHA"},
		"the generator for another name": {devImageProvenanceJob, "virtrigaud-dev/${{ matrix", "virtrigaud/${{ matrix", "must attest"},
		"the generator for a tag":        {devImageProvenanceJob, "${{ fromJSON(needs.compare.outputs.images)[matrix.component] }}", "${{ inputs.tag }}", "must attest"},
		"a release action": {devUploadJob, "actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1",
			"softprops/action-gh-release@76df9a0d4636bcedaa4271df5a97749b18adabf5", "is not one of"},
		"a registry login elsewhere": {"build-a", "actions/setup-go@d8cbb8045d7f43706b9177cceb36c1f91a6644d5",
			"docker/login-action@8aa5831fb8d48d8f76594c7ddde61ae58019f550", "logs in to a registry"},
		// The upload job's commands, and release writes anywhere.
		"--clobber":                    {devUploadJob, upload, `          gh release upload --clobber "${TAG}" dev-files/*` + "\n", "replaces a release asset"},
		"gh release edit":              {devUploadJob, upload, upload + `          gh release edit "${TAG}" --prerelease=false` + "\n", "edits or deletes"},
		"gh release create":            insert("build-a", buildCmd, `          gh release create "${TAG}"`, "creates, edits"),
		"gh release delete-asset":      {devUploadJob, upload, `          gh release delete-asset "${TAG}" x` + "\n" + upload, "edits or deletes"},
		"gh release edit after \" #\"": insert(devUploadJob, upload, `          echo " #"; gh release edit "${TAG}" --draft`, "edits or deletes"),
		"--latest":                     insert(devUploadJob, upload, `          echo --latest`, "marks a GitHub release latest"),
		"gh api -f":                    insert(devUploadJob, upload, `          gh api "repos/o/r/releases/1" -f prerelease=false`, "through the GitHub API"),
		"gh api --method=PATCH":        insert(devUploadJob, upload, `          gh api --method=PATCH "repos/o/r/releases/1"`, "through the GitHub API"),
		"gh api -X PATCH":              insert(devUploadJob, upload, `          gh api -X PATCH repos/o/r/releases/1`, "through the GitHub API"),
		"gh api --input":               insert(devUploadJob, upload, `          gh api repos/o/r/releases/1 --input body.json`, "through the GitHub API"),
		"curl to the API":              insert(devUploadJob, upload, `          curl -s https://api.github.com/repos/o/r/releases`, "calls the GitHub API directly"),
		"git push":                     insert(devUploadJob, upload, `          git push origin HEAD:refs/heads/x`, "writes with git"),
		"git tag":                      insert("build-a", buildCmd, `          git -C . tag v1.0.0`, "writes with git"),
		"another command in upload":    insert(devUploadJob, upload, `          python3 x.py`, "only gh release upload and read-only checks"),
		"another script in upload":     insert(devUploadJob, upload, `          bash src/hack/other.sh`, "only gh release upload and read-only checks"),
		"a substituted command":        insert(devUploadJob, upload, `          echo "$(rm -r out)"`, "only gh release upload and read-only checks"),
		"a here-document":              insert(devUploadJob, upload, "          cat <<EOF\n          x\n          EOF", "here-document"),
		"no check before the upload":   {devUploadJob, `release-dev-assets.sh before "${TAG}" before dev-files`, `release-dev-assets.sh release-id before/release.json`, "in this order"},
		"no check after the upload":    {devUploadJob, `release-dev-assets.sh after "${TAG}" before after dev-files`, `release-dev-assets.sh before "${TAG}" before dev-files`, "in this order"},
		"an ignored check":             {devUploadJob, `before after dev-files`, `before after dev-files || true`, "in this order"},
		"an upload of other files":     {devUploadJob, "dev-files/* --repo", "* --repo", "in this order"},
		"a conditional check":          {devUploadJob, "      - name: Check that only the development files were added\n", "      - name: x\n        if: github.actor == 'x'\n", "must always run"},
		"a PAT secret":                 {devUploadJob, "${{ github.token }}", "${{ secrets.RELEASE_PAT }}", "reads a secret"},
		"a repository variable":        {devPushJob, "          IMAGES: ", "          X: ${{ vars.EXTRA }}\n          IMAGES: ", "reads a repository variable"},
		// Images.
		"a push of another tag": {devPushJob, "      - name: Push the images\n        env:\n" + prefix + "          IMAGES: ${{ needs.compare.outputs.images }}\n          TAG: ${{ inputs.tag }}\n",
			"      - name: Push the images\n        env:\n" + prefix + "          IMAGES: ${{ needs.compare.outputs.images }}\n          TAG: ${{ github.ref_name }}\n", "the push step must take TAG"},
		"no push":                  {devPushJob, skopeo, "            true\n", "with exactly one"},
		"a latest image tag":       {devPushJob, skopeo, strings.Replace(skopeo, "${TAG}-dev\"", "latest\"", 1), "pushes a latest"},
		"the release's image tag":  {devPushJob, skopeo, strings.Replace(skopeo, "${TAG}-dev\"", "${TAG}\"", 1), "the only command that may write an image"},
		"a second tag":             {devPushJob, skopeo, skopeo + strings.Replace(skopeo, "${TAG}-dev\"", "beta-dev\"", 1), "the only command that may write an image"},
		"an X.Y alias":             {devPushJob, prefix, prefix + "          T: type=semver,pattern={{major}}.{{minor}}\n", "alias image tag"},
		"digests not kept":         {devPushJob, " --preserve-digests", "", "the only command that may write an image"},
		"docker push":              insert(devPushJob, skopeo, `            docker push "${DEV_IMAGE_PREFIX}x"`, "the only command that may write an image"),
		"an image deleted":         insert(devPushJob, skopeo, `            skopeo delete "docker://${DEV_IMAGE_PREFIX}x:y"`, "the only command that may write an image"),
		"crane tag":                insert(devPushJob, skopeo, `            crane tag x y`, "the only command that may write an image"),
		"no look at the tag first": {devPushJob, `if skopeo inspect --raw "docker://`, `if false "docker://`, "before a step that refuses"},
		"a signature by tag":       {devPushJob, `cosign sign --yes --recursive "${DEV_IMAGE_PREFIX}${c}@${want}"`, `cosign sign --yes --recursive "${DEV_IMAGE_PREFIX}${c}:${TAG}-dev"`, "by digest"},
		"the release namespace":    {devPushJob, prefix, strings.Replace(prefix, "virtrigaud-dev", "virtrigaud", 1), "want ghcr.io/"},
		"the owner in capitals":    {devPushJob, prefix, strings.Replace(prefix, "needs.prepare.outputs.owner", "github.repository_owner", 1), "want ghcr.io/"},
		"a literal owner":          {devPushJob, prefix, "          DEV_IMAGE_PREFIX: ghcr.io/someone/virtrigaud-dev/\n", "want ghcr.io/"},
		"the prefix set in shell":  insert(devPushJob, skopeo, `            DEV_IMAGE_PREFIX=ghcr.io/x/virtrigaud/`, "every ghcr.io reference"),
		"a bare ghcr.io in env":    {"build-a", "          TAG: ${{ inputs.tag }}\n", "          TAG: ${{ inputs.tag }}\n          R: ghcr.io\n", "every ghcr.io reference"},
		"the release prefix":       insert(devPushJob, skopeo, `            echo "${IMAGE_NAME_PREFIX}"`, "release image namespace"),
		"another registry":         {devPushJob, "          registry: ghcr.io\n", "          registry: docker.io\n", "other than ghcr.io"},
		"gh-pages":                 insert(devUploadJob, upload, `          echo gh-pages`, "writes to gh-pages"),
		"helm push":                insert(devPushJob, skopeo, `            helm push chart.tgz oci://x`, "Helm chart"),
		"the build tag":            {"build-a", buildCmd, "          go build -tags " + BuildTag + " ./cmd/manager\n" + buildCmd, "names the build tag"},
	}
}

// The checks refuse every one of the mutations, for the reason expected.
func TestDevWorkflowChecksCatchRegressions(t *testing.T) {
	text := readDevWorkflow(t)
	mutations := devMutations()
	for name, m := range mutations {
		t.Run(name, func(t *testing.T) {
			mutated, err := m.apply(text)
			if err != nil {
				t.Fatal(err)
			}
			problems := checkDevWorkflow(mutated)
			if !slices.ContainsFunc(problems, func(p string) bool { return strings.Contains(p, m.want) }) {
				t.Fatalf("no problem says %q; got %q", m.want, problems)
			}
		})
	}
	// A comment that names what the workflow never does is not a violation.
	if problems := checkDevWorkflow(text + "# never gh release edit, never :latest, never always()\n"); len(problems) != 0 {
		t.Fatalf("a comment is read as code: %v", problems)
	}
}

// prepareStep returns the shell text of the step of prepare that holds want.
func prepareStep(t *testing.T, want string) string {
	t.Helper()
	var wf devWorkflow
	if err := yaml.Unmarshal([]byte(readDevWorkflow(t)), &wf); err != nil {
		t.Fatal(err)
	}
	for _, s := range wf.Jobs["prepare"].Steps {
		if strings.Contains(s.Run, want) {
			return s.Run
		}
	}
	t.Fatalf("no step of prepare holds %q", want)
	return ""
}

// runStep runs shell text as the workflow does, in the repository, and
// returns what it wrote to GITHUB_OUTPUT and whether it succeeded.
func runStep(t *testing.T, script string, env ...string) (string, bool) {
	t.Helper()
	output := filepath.Join(t.TempDir(), "output")
	cmd := exec.Command("bash", "--noprofile", "--norc", "-eo", "pipefail", "-c", script) // #nosec G204 -- a step of the workflow under test
	cmd.Dir = filepath.Join("..", "..")
	cmd.Env = append(os.Environ(), append(env, "GITHUB_OUTPUT="+output)...)
	said, err := cmd.CombinedOutput()
	t.Logf("%s", said)
	data, readErr := os.ReadFile(output) // #nosec G304 -- a file of this test
	if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
		t.Fatal(readErr)
	}
	return string(data), err == nil
}

// The first step of the workflow refuses a run that was started from
// anything but the tag.
func TestDevWorkflowRefusesAnotherRef(t *testing.T) {
	script := prepareStep(t, "GITHUB_REF")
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
		if _, ok := runStep(t, script, "TAG="+tag, "GITHUB_REF="+ref); ok != want {
			t.Errorf("a run from %q: accepted %v, want %v", ref, ok, want)
		}
	}
}

// Every tag that hack/release-dev-artefacts.txt does not list is refused, so
// neither a rehearsal nor publish=true gets past prepare: the step that
// classifies the tag fails and never says dev_artefacts=true, and every other
// job is gated on that (TestDevWorkflowStructure). The list holds no tag in
// this test's table; a tag listed there later is left out of it.
func TestDevWorkflowRefusesEveryUnlistedTag(t *testing.T) {
	script := prepareStep(t, "classify-dev")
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
		out, ok := runStep(t, script, "TAG="+tag)
		if ok || strings.Contains(out, "dev_artefacts=true") {
			t.Errorf("the tag %q is not listed but was accepted (%q)", tag, out)
		}
	}
}

// The owner in the image names is lowercase whatever the login is.
func TestDevWorkflowLowercasesTheOwner(t *testing.T) {
	out, ok := runStep(t, prepareStep(t, "GITHUB_REPOSITORY_OWNER"), "GITHUB_REPOSITORY_OWNER=VirtRigaud")
	if !ok || out != "owner=virtrigaud\n" {
		t.Fatalf("got %q (%v)", out, ok)
	}
}
