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
//     only the scopes it needs;
//   - its prepare job first refuses a run whose ref is not the tag, then
//     runs release-tag.sh classify and classify-dev with nothing that can
//     swallow their failure, and exports classify-dev's dev_artefacts as a
//     job output; every other job is gated on that output being 'true',
//     in its own condition or through a job it needs; the image-push and
//     asset-upload jobs are gated on the publish input too; a condition is
//     a conjunction only (no ||, no negation, no status function) and no
//     step or job continues on error;
//   - the asset-upload job runs only gh release upload (never --clobber)
//     and read-only checks, and uses no action but checkout;
//   - every action is pinned by commit SHA, except the SLSA generator's
//     reusable workflows, which must be referenced by their release tag;
//   - no value in it replaces an asset, creates, edits or deletes a GitHub
//     release, marks one latest, writes through the GitHub API, writes to
//     gh-pages or a Helm repository, pushes a latest, semver or alias image
//     tag, names the build tag, overrides the tag lists release-tag.sh
//     reads, reads a repository variable or a secret other than
//     GITHUB_TOKEN, or names an image outside
//     ghcr.io/${{ github.repository_owner }}/virtrigaud-dev/.
//
// The text checks run on the parsed YAML scalars (keys and values), so a
// comment is never read as code and no comment heuristic can hide code.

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

// devUploadJob is the job that uploads release assets; it runs an allowlist
// of commands only (devUploadCommandAllowed).
const devUploadJob = "upload-assets"

// devPushJob is the job that pushes images.
const devPushJob = "push-images"

// devGate is the conjunct that gates a job on classify-dev's answer.
const devGate = "needs.prepare.outputs.dev_artefacts == 'true'"

// devImagePrefix is the only image prefix the workflow may name.
const devImagePrefix = "ghcr.io/${{ github.repository_owner }}/virtrigaud-dev/"

// slsaGeneratorRE matches the SLSA generator reusable workflows at the
// release tag release.yml documents; the generator must be referenced by tag.
var slsaGeneratorRE = regexp.MustCompile(
	`^slsa-framework/slsa-github-generator/\.github/workflows/generator_(generic|container)_slsa3\.yml@v2\.1\.0$`)

// shaPinnedRE matches an action or reusable workflow pinned by commit SHA.
var shaPinnedRE = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_./-]+@[0-9a-f]{40}$`)

// checkoutRE matches the checkout action pinned by commit SHA.
var checkoutRE = regexp.MustCompile(`^actions/checkout@[0-9a-f]{40}$`)

// devBannedRE are the texts no scalar of the development-artefact workflow
// may hold, with the reason.
var devBannedRE = []struct {
	re     *regexp.Regexp
	reason string
}{
	{regexp.MustCompile(`--clobber\b`), "replaces a release asset (--clobber)"},
	{regexp.MustCompile(`\bgh\s+release\s+(create|edit|delete|delete-asset)\b`), "creates, edits or deletes a GitHub release"},
	{regexp.MustCompile(`\bmake_latest\b|--latest\b`), "marks a GitHub release latest"},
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
	{regexp.MustCompile(`\b(docker\.io|quay\.io|gcr\.io|registry-1\.docker\.io)\b`), "names a registry other than ghcr.io"},
	{regexp.MustCompile(regexp.QuoteMeta(BuildTag)), "names the build tag (the build scripts name it)"},
}

// devAllowedSecrets are the secrets the workflow may read.
var devAllowedSecrets = []string{"GITHUB_TOKEN"}

// devWorkflow is the part of a workflow the structural checks read.
type devWorkflow struct {
	On          yaml.Node         `yaml:"on"`
	Permissions yaml.Node         `yaml:"permissions"`
	Jobs        map[string]devJob `yaml:"jobs"`
}

// devJob is one job of a workflow.
type devJob struct {
	If          string            `yaml:"if"`
	Needs       yaml.Node         `yaml:"needs"`
	Permissions yaml.Node         `yaml:"permissions"`
	Outputs     map[string]string `yaml:"outputs"`
	Uses        string            `yaml:"uses"`
	Steps       []devStep         `yaml:"steps"`
}

// devStep is one step of a job.
type devStep struct {
	ID   string            `yaml:"id"`
	If   string            `yaml:"if"`
	Uses string            `yaml:"uses"`
	Run  string            `yaml:"run"`
	With map[string]string `yaml:"with"`
	Env  map[string]string `yaml:"env"`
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

// checkPrepare checks the prepare job: the ref check first, both
// classifiers with nothing that swallows their failure, no GITHUB_ENV
// write, and dev_artefacts exported from the classify-dev step.
func checkPrepare(prepare devJob, bad func(string, ...any)) {
	if len(prepare.Steps) == 0 {
		bad("the prepare job has no steps")
		return
	}
	first := prepare.Steps[0]
	firstText := first.Run + "\n" + strings.Join(mapValues(first.Env), "\n")
	namesRef := strings.Contains(firstText, "github.ref") || strings.Contains(firstText, "GITHUB_REF")
	if !namesRef || !strings.Contains(firstText, "refs/tags/") || !strings.Contains(firstText, "inputs.tag") {
		bad("the first step of prepare must refuse a run whose ref is not refs/tags/<inputs.tag>")
	}
	var classify, classifyDev bool
	devStepIDs := map[string]bool{}
	for _, s := range prepare.Steps {
		if strings.Contains(s.Run, "GITHUB_ENV") {
			bad("prepare must not write GITHUB_ENV (it could change what the classifiers read)")
		}
		if strings.Contains(s.Run, "set +e") || strings.Contains(s.Run, "set +o errexit") {
			bad("prepare must not turn off errexit")
		}
		for _, l := range strings.Split(s.Run, "\n") {
			m := classifyLineRE.FindStringSubmatch(l + " ")
			if m == nil {
				continue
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
	m := stepOutputRE.FindStringSubmatch(strings.TrimSpace(prepare.Outputs["dev_artefacts"]))
	if m == nil || !devStepIDs[m[1]] {
		bad("prepare must export dev_artefacts from the step that runs classify-dev into $GITHUB_OUTPUT")
	}
}

// mapValues returns the values of m.
func mapValues(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for _, v := range m {
		out = append(out, v)
	}
	sort.Strings(out)
	return out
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
	"sort", "diff", "cmp", "comm", "wc", "set", "cd", "exit", "basename", "mapfile", "read", "local"}

// devUploadScripts are the read-only repository checks the asset-upload job
// may run.
var devUploadScripts = []string{"bash hack/verify-release-artifacts.sh", "bash hack/release-tag.sh"}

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
	for _, s := range devUploadScripts {
		if cmd == s || strings.HasPrefix(cmd, s+" ") {
			return true
		}
	}
	return slices.Contains(devUploadReadOnly, f[0])
}

// imageCommandRE matches a command that pushes or tags an image, and its
// arguments.
var imageCommandRE = regexp.MustCompile(`\b(docker\s+push|docker\s+tag|docker\s+buildx\s+imagetools\s+create|crane\s+(push|copy|cp|tag)|oras\s+push|skopeo\s+copy)\s+(.*)$`)

// checkPushImages checks that every image the push job pushes or tags is
// named literally under devImagePrefix.
func checkPushImages(job devJob, bad func(string, ...any)) {
	for _, s := range job.Steps {
		for _, l := range strings.Split(s.Run, "\n") {
			m := imageCommandRE.FindStringSubmatch(l)
			if m == nil {
				continue
			}
			// The owner expression holds spaces; keep it one word.
			const owner = "${{ github.repository_owner }}"
			args := strings.ReplaceAll(m[3], owner, "\x00")
			prefix := strings.ReplaceAll(devImagePrefix, owner, "\x00")
			for _, arg := range strings.Fields(args) {
				arg = strings.Trim(arg, `"'`)
				if strings.HasPrefix(arg, "-") || strings.HasPrefix(arg, "oci-archive:") || strings.HasPrefix(arg, "oci:") ||
					strings.HasSuffix(arg, ".tar") {
					continue
				}
				if !strings.HasPrefix(arg, prefix) {
					arg = strings.ReplaceAll(arg, "\x00", owner)
					bad("%s pushes or tags %q, which does not start with %s", devPushJob, arg, devImagePrefix)
				}
			}
		}
		for _, t := range strings.FieldsFunc(s.With["tags"], func(r rune) bool { return r == '\n' || r == ',' }) {
			if t = strings.TrimSpace(t); t != "" && !strings.HasPrefix(t, devImagePrefix) {
				bad("%s tags %q, which does not start with %s", devPushJob, t, devImagePrefix)
			}
		}
	}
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
		for scope, level := range scopes {
			if level == "write" && !slices.Contains(devWriteScopes[name], scope) {
				bad("job %s holds %s: write, which it may not", name, scope)
			}
		}
	}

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
	} else {
		bad("there is no prepare job")
	}
	for _, name := range devPublishJobs {
		if _, ok := wf.Jobs[name]; !ok {
			bad("there is no %s job", name)
		}
	}

	// Pinned actions; the upload job uses checkout only and runs an
	// allowlist of commands.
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
			if name == devUploadJob && u != "" && !checkoutRE.MatchString(u) {
				bad("job %s uses %s: it may use no action but checkout", name, u)
			}
		}
	}
	if up, ok := wf.Jobs[devUploadJob]; ok {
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
		}
	}
	if push, ok := wf.Jobs[devPushJob]; ok {
		checkPushImages(push, bad)
	}

	// Banned texts and the image namespace, on every parsed scalar.
	sawDev := false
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
		if strings.Contains(s.value, "virtrigaud-dev") {
			sawDev = true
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
	if !sawDev {
		bad("names no virtrigaud-dev image namespace")
	}
	return problems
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

# Read-only by default; never --clobber, never latest, never gh release edit.
permissions:
  contents: read

jobs:
  prepare:
    runs-on: ubuntu-24.04
    outputs:
      dev_artefacts: ${{ steps.classify.outputs.dev_artefacts }}
    steps:
      - env:
          TAG: ${{ inputs.tag }}
        run: |
          [[ "$GITHUB_REF" == "refs/tags/$TAG" ]] || exit 1
      - uses: actions/checkout@de0fac2e4500dabe0009e67214ff5f5447ce83dd  # v6.0.2
      - id: classify
        env:
          TAG: ${{ inputs.tag }}
        run: |
          bash hack/release-tag.sh classify "$TAG"
          bash hack/release-tag.sh classify-dev "$TAG" >> "$GITHUB_OUTPUT"
  build-a:
    needs: prepare
    if: ${{ needs.prepare.outputs.dev_artefacts == 'true' }}
    runs-on: ubuntu-24.04
    steps:
      - run: bash hack/build-dev-preview.sh "$TAG" out
  sign-checksums:
    needs: [prepare, build-a]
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
    needs: [prepare, sign-checksums]
    if: ${{ needs.prepare.outputs.dev_artefacts == 'true' && inputs.publish }}
    permissions:
      packages: write
      id-token: write
    runs-on: ubuntu-24.04
    steps:
      - uses: docker/login-action@8aa5831fb8d48d8f76594c7ddde61ae58019f550  # v4.8.0
        with:
          registry: ghcr.io
          username: ${{ github.actor }}
          password: ${{ secrets.GITHUB_TOKEN }}
      - run: docker push "ghcr.io/${{ github.repository_owner }}/virtrigaud-dev/manager:${TAG}-dev"
  upload-assets:
    needs: [prepare, push-images]
    if: ${{ needs.prepare.outputs.dev_artefacts == 'true' && inputs.publish }}
    permissions:
      contents: write
    runs-on: ubuntu-24.04
    steps:
      - env:
          GH_TOKEN: ${{ github.token }}
        run: |
          set -euo pipefail
          for f in out/*; do test -s "$f"; done
          gh release view "$TAG" --json isPrerelease --jq .isPrerelease | grep -qx true
          gh release upload "$TAG" out/*
          gh api "repos/${GITHUB_REPOSITORY}/releases/tags/$TAG" --jq '.assets[].name'
`

// The checks accept the fixture and catch each way of breaking it.
func TestDevWorkflowChecksCatchRegressions(t *testing.T) {
	if problems := checkDevWorkflow(devWorkflowFixture); len(problems) != 0 {
		t.Fatalf("the fixture is refused: %v", problems)
	}
	const (
		upload = `          gh release upload "$TAG" out/*`
		push   = `      - run: docker push "ghcr.io/${{ github.repository_owner }}/virtrigaud-dev/manager:${TAG}-dev"`
		cdev   = `          bash hack/release-tag.sh classify-dev "$TAG" >> "$GITHUB_OUTPUT"`
		cls    = `          bash hack/release-tag.sh classify "$TAG"`
		pubIf  = "    needs: [prepare, sign-checksums]\n    if: ${{ needs.prepare.outputs.dev_artefacts == 'true' && inputs.publish }}\n"
		buildA = "  build-a:\n    needs: prepare\n    if: ${{ needs.prepare.outputs.dev_artefacts == 'true' }}\n"
		topEnv = "permissions:\n  contents: read\n\njobs:"
	)
	mutations := map[string][2]string{
		// Trigger and inputs.
		"a push trigger":           {"  workflow_dispatch:\n", "  push:\n    tags: ['v*']\n  workflow_dispatch:\n"},
		"publish defaults to true": {"        default: false\n", "        default: true\n"},
		"no tag input":             {"      tag:\n        type: string\n", "      ref:\n        type: string\n"},
		// Permissions.
		"a write scope at the top":     {topEnv, "permissions:\n  contents: write\n\njobs:"},
		"write-all at the top":         {topEnv, "permissions: write-all\n\njobs:"},
		"a write scope in a build job": {buildA, buildA + "    permissions:\n      contents: write\n"},
		"another scope for signing":    {"      id-token: write\n    runs-on", "      id-token: write\n      contents: write\n    runs-on"},
		// The ref check and the classifiers.
		"the ref check dropped":          {`          [[ "$GITHUB_REF" == "refs/tags/$TAG" ]] || exit 1`, "          true"},
		"no classify-dev":                {cdev + "\n", ""},
		"no classify":                    {cls + "\n", ""},
		"classify-dev || true":           {cdev, cdev + " || true"},
		"classify-dev || :":              {cdev, cdev + " || :"},
		"classify || true":               {cls, cls + " || true"},
		"classify; true":                 {cls, cls + "; true"},
		"classify-dev without an output": {cdev, `          bash hack/release-tag.sh classify-dev "$TAG"`},
		"set +e before classify":         {cls, "          set +e\n" + cls},
		"continue-on-error on classify":  {"      - id: classify\n", "      - id: classify\n        continue-on-error: true\n"},
		"continue-on-error on a job":     {buildA, buildA + "    continue-on-error: true\n"},
		"no dev_artefacts output":        {"    outputs:\n      dev_artefacts: ${{ steps.classify.outputs.dev_artefacts }}\n", ""},
		"the output from another step":   {"steps.classify.outputs.dev_artefacts", "steps.other.outputs.dev_artefacts"},
		"a list override at the top":     {topEnv, "env:\n  RELEASE_DEV_ARTEFACTS_LIST: /tmp/x\n" + topEnv},
		"a list override via GITHUB_ENV": {cls, `          echo "RELEASE_SOURCE_ONLY_LIST=/dev/null" >> "$GITHUB_ENV"` + "\n" + cls},
		"a GITHUB_ENV write in prepare":  {cls, `          echo "X=1" >> "$GITHUB_ENV"` + "\n" + cls},
		// Gates.
		"a job not gated on dev_artefacts": {buildA, "  build-a:\n    needs: prepare\n"},
		"a gate that does not need prepare": {buildA,
			"  build-a:\n    if: ${{ needs.prepare.outputs.dev_artefacts == 'true' }}\n"},
		"a gate in a disjunction": {buildA,
			"  build-a:\n    needs: prepare\n    if: ${{ needs.prepare.outputs.dev_artefacts == 'true' || true }}\n"},
		"push-images without publish":   {pubIf, "    needs: [prepare, sign-checksums]\n    if: ${{ needs.prepare.outputs.dev_artefacts == 'true' }}\n"},
		"push-images with always()":     {pubIf, "    needs: [prepare, sign-checksums]\n    if: ${{ always() && needs.prepare.outputs.dev_artefacts == 'true' && inputs.publish }}\n"},
		"push-images with !publish":     {pubIf, "    needs: [prepare, sign-checksums]\n    if: ${{ needs.prepare.outputs.dev_artefacts == 'true' && !inputs.publish }}\n"},
		"push-images with publish || x": {pubIf, "    needs: [prepare, sign-checksums]\n    if: ${{ needs.prepare.outputs.dev_artefacts == 'true' && (inputs.publish || true) }}\n"},
		"a step with failure()":         {"      - run: bash hack/build-dev-preview.sh", "      - if: failure()\n        run: bash hack/build-dev-preview.sh"},
		// Actions.
		"an action pinned by tag":   {"actions/checkout@de0fac2e4500dabe0009e67214ff5f5447ce83dd", "actions/checkout@v6"},
		"the generator by a branch": {"generator_generic_slsa3.yml@v2.1.0", "generator_generic_slsa3.yml@main"},
		"a release action in upload-assets": {"      - env:\n          GH_TOKEN: ${{ github.token }}\n",
			"      - uses: softprops/action-gh-release@c062e08bd532815e2082a85e87e3ef29c3e6d191\n      - env:\n          GH_TOKEN: ${{ github.token }}\n"},
		// The upload job's commands, and release writes anywhere.
		"--clobber":                    {upload, `          gh release upload --clobber "$TAG" out/*`},
		"gh release edit":              {upload, `          gh release edit "$TAG" --prerelease=false`},
		"gh release create":            {upload, `          gh release create "$TAG"`},
		"gh release edit after \" #\"": {upload, `          echo " #"; gh release edit "$TAG" --draft`},
		"gh api -f":                    {upload, `          gh api "repos/o/r/releases/1" -f prerelease=false`},
		"gh api --method=PATCH":        {upload, `          gh api --method=PATCH "repos/o/r/releases/1"`},
		"gh api -X PATCH":              {upload, `          gh api -X PATCH repos/o/r/releases/1`},
		"gh api --input":               {upload, `          gh api repos/o/r/releases/1 --input body.json`},
		"curl to the API":              {upload, `          curl -s https://api.github.com/repos/o/r/releases`},
		"another command in upload":    {upload, upload + "\n          git push origin HEAD:refs/heads/x"},
		"a substituted command":        {upload, `          echo "$(rm -rf out)"`},
		"a here-document":              {upload, "          cat <<EOF\n          x\n          EOF"},
		"a PAT secret":                 {"${{ github.token }}", "${{ secrets.RELEASE_PAT }}"},
		"a repository variable":        {`virtrigaud-dev/manager:${TAG}-dev"`, `virtrigaud-dev/manager:${TAG}-dev" "${{ vars.EXTRA }}"`},
		// Images.
		"a latest image tag":    {"virtrigaud-dev/manager:${TAG}-dev", "virtrigaud-dev/manager:latest"},
		"an X.Y alias":          {push, push + " type=semver,pattern={{major}}.{{minor}}"},
		"the release namespace": {push, `      - run: docker push "ghcr.io/${{ github.repository_owner }}/virtrigaud/manager:${TAG}"`},
		"a literal owner":       {push, `      - run: docker push "ghcr.io/someone/virtrigaud-dev/manager:${TAG}-dev"`},
		"a bare ghcr.io in env": {topEnv, "env:\n  REGISTRY: ghcr.io\n" + topEnv},
		"a bare ghcr.io in run": {push, "      - run: R=ghcr.io && echo $R"},
		"a push by variable": {push,
			"      - env:\n          REF: ghcr.io/${{ github.repository_owner }}/virtrigaud-dev/manager:x-dev\n        run: docker push \"$REF\""},
		"the release prefix":      {push, `      - run: echo "${IMAGE_NAME_PREFIX}"`},
		"another registry":        {push, `      - run: docker push "docker.io/x/y:z"`},
		"gh-pages":                {upload, `          git push origin gh-pages`},
		"helm push":               {upload, `          helm push chart.tgz oci://x`},
		"the build tag":           {`bash hack/build-dev-preview.sh "$TAG" out`, `go build -tags ` + BuildTag + ` ./cmd/manager`},
		"no dev namespace at all": {push, `      - run: echo pushed`},
		"no upload-assets job":    {"  upload-assets:\n", "  upload-other:\n"},
	}
	for name, m := range mutations {
		t.Run(name, func(t *testing.T) {
			if !strings.Contains(devWorkflowFixture, m[0]) {
				t.Fatalf("the fixture has no %q to mutate", m[0])
			}
			mutated := strings.Replace(devWorkflowFixture, m[0], m[1], 1)
			problems := checkDevWorkflow(mutated)
			if len(problems) == 0 {
				t.Fatal("the mutation is not caught")
			}
			t.Logf("caught: %v", problems)
		})
	}
	// A comment that names what the workflow never does is not a violation.
	if problems := checkDevWorkflow(devWorkflowFixture + "# never gh release edit, never :latest, never always()\n"); len(problems) != 0 {
		t.Fatalf("a comment is read as code: %v", problems)
	}
}
