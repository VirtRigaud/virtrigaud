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
	"regexp"
	"slices"
	"strings"
	"testing"
)

// devMutation is one change of the workflow: old is replaced by new, once, in
// the text of job (the whole file when empty). Every mutation must differ from
// the expected workflow. One with a want must also break a rule whose message
// holds want: the change stays refused when the expected file is changed with
// the workflow.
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

// before is a mutation that puts line before old.
func before(job, old, line, want string) devMutation {
	return devMutation{job, old, line + "\n" + old, want}
}

// after is a mutation that puts line after old.
func after(job, old, line, want string) devMutation {
	return devMutation{job, old, old + line + "\n", want}
}

const (
	mutGate     = "    if: ${{ needs.prepare.outputs.dev_artefacts == 'true' }}\n"
	mutPubGate  = "    if: ${{ needs.prepare.outputs.dev_artefacts == 'true' && inputs.publish }}\n"
	mutClassify = "          bash hack/release-tag.sh classify \"${TAG}\"\n"
	mutClassDev = "          bash hack/release-tag.sh classify-dev \"${TAG}\" >> \"${GITHUB_OUTPUT}\"\n"
	mutUpload   = `          gh release upload "${TAG}" dev-files/* --repo "${GITHUB_REPOSITORY}"` + "\n"
	mutCopy     = `            skopeo copy --preserve-digests "oci-archive:a/images/${c}-dev-image.oci.tar" "docker://${DEV_IMAGE_PREFIX}${c}:${TAG}-dev"` + "\n"
	mutPrefix   = "          DEV_IMAGE_PREFIX: " + devImagePrefix + "\n"
	mutSign     = "          cosign sign-blob --yes"
	mutBuild    = `          bash hack/build-dev-preview.sh --require-clean`
	mutCompare  = `          bash hack/build-dev-preview.sh --compare`
	mutRead     = "    permissions:\n      contents: read\n"
	mutOIDC     = "    permissions:\n      id-token: write\n"
	mutTag      = "          TAG: ${{ inputs.tag }}\n"
	mutCheckout = "      - uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1\n        with:\n          persist-credentials: false\n"
	mutCheckSHA = "actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1"
	mutGoSHA    = "actions/setup-go@d8cbb8045d7f43706b9177cceb36c1f91a6644d5"
	mutDownload = "actions/download-artifact@9000827ccba6bdab643e8b6fd33ac0654aef8333"
)

// ruleMutations each break a rule, whatever the expected file says.
var ruleMutations = map[string]devMutation{
	// Trigger and inputs.
	"a push trigger":           after("", "  workflow_dispatch:\n", "    x: y\n  push:\n    tags: ['v*']", "workflow_dispatch only"),
	"a release trigger":        {"", "  workflow_dispatch:\n", "  release:\n  workflow_dispatch:\n", "workflow_dispatch only"},
	"publish defaults to true": {"", "        default: false\n", "        default: true\n", "publish that defaults to false"},
	"no tag input":             {"", "      tag:\n        description", "      ref:\n        description", "string input tag"},
	"a second document":        {"", "\njobs:\n", "\n---\njobs:\n", "more than one document"},
	"a job twice":              {"", "\n  build-b:\n", "\n  build-a:\n    runs-on: x\n  build-b:\n", "already defined"},
	// Scopes.
	"a write scope at the top":         {"", "permissions:\n  contents: read\n\ndefaults", "permissions:\n  contents: write\n\ndefaults", "top-level permissions"},
	"write-all at the top":             {"", "permissions:\n  contents: read\n\ndefaults", "permissions: write-all\n\ndefaults", "top-level permissions"},
	"contents: write in prepare":       {"prepare", mutRead, "    permissions:\n      contents: write\n", "job prepare holds contents"},
	"contents: write in a build job":   {"build-a", mutRead, "    permissions:\n      contents: write\n", "job build-a holds contents"},
	"id-token in a build job":          after("build-b", mutRead, "      id-token: write", "job build-b holds id-token"),
	"packages in compare":              after("compare", mutRead, "      packages: write", "job compare holds packages"),
	"another scope for signing":        after("sign-checksums", mutOIDC, "      contents: write", "job sign-checksums holds contents"),
	"another scope for the provenance": after("provenance", mutOIDC, "      contents: write", "job provenance holds contents"),
	"contents for the push":            after(devPushJob, mutOIDC, "      contents: write", "job push-images holds contents"),
	"contents for the generator":       after(devImageProvenanceJob, mutOIDC, "      contents: write", "job provenance-images holds contents"),
	"packages for the upload":          after(devUploadJob, "      contents: write\n", "      packages: write", "job upload-assets holds packages"),
	"contents for the release check":   {"check-release", mutRead, "    permissions:\n      contents: write\n", "job check-release holds contents"},
	"contents for the upload check":    {"verify-upload", mutRead, "    permissions:\n      contents: write\n", "job verify-upload holds contents"},
	"write-all in a job":               {"assemble", mutRead, "    permissions: write-all\n", "job assemble holds *"},
	"unknown permissions":              {"assemble", mutRead, "    permissions: everything\n", "unknown permissions"},
	"a job without permissions":        {"assemble", mutRead, "", "job assemble states no permissions"},
	"a new job that writes":            {"", "\n  build-b:\n", "\n  extra:\n    needs: build-a\n    permissions:\n      contents: write\n    steps: []\n\n  build-b:\n", "job extra holds contents"},
	// The ref check and the classifiers.
	"the ref check dropped":          {"prepare", "            exit 1\n", "            true\n", "first step of prepare"},
	"the ref check inverted":         {"prepare", `"${GITHUB_REF}" != `, `"${GITHUB_REF}" == `, "first step of prepare"},
	"the ref check of a branch":      {"prepare", `"refs/tags/${TAG}" ]]; then`, `"refs/heads/${TAG}" ]]; then`, "first step of prepare"},
	"the ref check of another value": {"prepare", mutTag, "          TAG: ${{ github.ref_name }}\n", "first step of prepare"},
	"the ref check not first":        {"prepare", "    steps:\n", "    steps:\n      - run: echo x\n", "first step of prepare"},
	"a conditional ref check":        {"prepare", "        env:\n", "        if: inputs.publish\n        env:\n", "first step of prepare"},
	"an environment for prepare":     {"prepare", "    steps:\n", "    env:\n      A: b\n    steps:\n", "prepare sets an environment"},
	"no steps in prepare":            {"prepare", "    steps:\n", "    steps: []\n    x-steps:\n", "first step of prepare"},
	"no classify-dev":                {"prepare", mutClassDev, "", "prepare has no step that is exactly"},
	"no classify":                    {"prepare", mutClassify, "", "prepare has no step that is exactly"},
	"classify-dev || true":           {"prepare", mutClassDev, strings.TrimSuffix(mutClassDev, "\n") + " || true\n", "prepare has no step that is exactly"},
	"classify; true":                 {"prepare", mutClassify, strings.TrimSuffix(mutClassify, "\n") + "; true\n", "prepare has no step that is exactly"},
	"set +e before classify":         before("prepare", mutClassify, "          set +e", "prepare has no step that is exactly"),
	"exit 0 before classify":         before("prepare", mutClassify, "          exit 0", "prepare has no step that is exactly"),
	"classify-dev of a fixed tag":    {"prepare", mutClassDev, strings.Replace(mutClassDev, "${TAG}", "v0.6.0-beta.1", 1), "prepare has no step that is exactly"},
	"classify-dev in if false, then an echo": {"prepare", mutClassify + mutClassDev,
		"          if false; then\n  " + mutClassify + "  " + mutClassDev + "          fi\n          echo dev_artefacts=true >> \"${GITHUB_OUTPUT}\"\n", "prepare has no step that is exactly"},
	"an echo after classify-dev":     after("prepare", mutClassDev, `          echo "dev_artefacts=true" >> "${GITHUB_OUTPUT}"`, "prepare has no step that is exactly"),
	"another shell for classify":     after("prepare", "        id: classify\n", "        shell: sh", "prepare has no step that is exactly"),
	"another directory for classify": after("prepare", "        id: classify\n", "        working-directory: /tmp", "prepare has no step that is exactly"),
	"classify-dev only to publish":   after("prepare", "        id: classify\n", "        if: inputs.publish", "prepare has no step that is exactly"),
	"continue-on-error on classify":  after("prepare", "        id: classify\n", "        continue-on-error: true", "continues on error"),
	"continue-on-error on a job":     after("build-a", mutGate, "    continue-on-error: true", "continues on error"),
	"no dev_artefacts output":        {"prepare", "      dev_artefacts: ${{ steps.classify.outputs.dev_artefacts }}\n", "", "output dev_artefacts"},
	"a fixed dev_artefacts output":   {"prepare", "${{ steps.classify.outputs.dev_artefacts }}", "'true'", "output dev_artefacts"},
	"the output of another step":     {"prepare", "steps.classify.outputs.dev_artefacts", "steps.owner.outputs.dev_artefacts", "output dev_artefacts"},
	"a list override on classify":    after("prepare", "        id: classify\n        env:\n", "          RELEASE_SOURCE_ONLY_LIST: /dev/null", "overrides a list"),
	"a list override at the top":     {"", "\njobs:\n", "\nenv:\n  RELEASE_DEV_ARTEFACTS_LIST: x\n\njobs:\n", "overrides a list"},
	"other pins in assemble":         before("assemble", "          bash hack/release-checksums.sh", "          export UPSTREAM_PINS=x", "overrides a list"),
	"a GITHUB_ENV write":             before("compare", mutCompare, `          echo "X=1" >> "${GITHUB_ENV}"`, "environment of later steps"),
	"a GITHUB_PATH write":            before("build-a", mutBuild, `          echo /x >> "${GITHUB_PATH}"`, "environment of later steps"),
	"BASH_ENV":                       after("build-a", mutTag, "          BASH_ENV: x", "environment of later steps"),
	"the owner not lowercased":       {"prepare", "${GITHUB_REPOSITORY_OWNER,,}", "${GITHUB_REPOSITORY_OWNER}", "prepare has no step that is exactly"},
	"the owner from the expression":  {"prepare", "${{ steps.owner.outputs.owner }}", "${{ github.repository_owner }}", "output owner"},
	// Gates.
	"a job not gated on dev_artefacts":  {"build-a", mutGate, "", "job build-a is not gated"},
	"a gate that does not need prepare": {"build-a", "    needs: prepare\n", "", "job build-a is not gated"},
	"a gate in a disjunction":           {"build-a", "== 'true' }}", "== 'true' || true }}", "holds ||"},
	"push-images without publish":       {devPushJob, mutPubGate, mutGate, "only when inputs.publish is set"},
	"provenance-images without publish": {devImageProvenanceJob, mutPubGate, mutGate, "only when inputs.publish is set"},
	"upload-assets without publish":     {devUploadJob, mutPubGate, mutGate, "only when inputs.publish is set"},
	"push-images with always()":         {devPushJob, "${{ needs", "${{ always() && needs", "status function"},
	"push-images with !publish":         {devPushJob, "&& inputs.publish", "&& !inputs.publish", "holds a negation"},
	"a condition on a check":            after("assemble", "      - name: Assemble and verify\n", "        if: inputs.publish", "has a condition"),
	"a condition on the upload's check": after(devUploadJob, "      - name: Check the files\n", "        if: github.run_attempt == 1", "has a condition"),
	"a container":                       {"build-a", "    runs-on:", "    container: alpine\n    runs-on:", "container"},
	"an environment for a job":          {"build-a", "    steps:\n", "    env:\n      A: b\n    steps:\n", "for all its steps"},
	// Code beside a token or a write scope.
	"a checkout where it signs":        {"sign-checksums", "    steps:\n", "    steps:\n" + mutCheckout, "can write and checks the repository out"},
	"a checkout where it uploads":      {devUploadJob, "    steps:\n", "    steps:\n" + mutCheckout, "can write and checks the repository out"},
	"a script where it signs":          before("sign-checksums", mutSign, "          bash hack/release-tag.sh classify x", "job sign-checksums can write and runs code"),
	"go run in the provenance":         before("provenance", "          cosign attest-blob", "          go run ./hack/x", "job provenance can write and runs code"),
	"a script where it uploads":        before(devUploadJob, mutUpload, "          bash src/hack/release-dev-assets.sh release", "job upload-assets can write and runs code"),
	"a program where it signs":         before("sign-checksums", mutSign, "          ./dev-files/manager-dev-linux-amd64", "job sign-checksums can write and runs code"),
	"a program without ./":             before("provenance", "          cosign attest-blob", "          true && dev-files/vrtg-dev-linux-amd64 version", "job provenance can write and runs code"),
	"a program from a variable":        before("sign-checksums", mutSign, `          "${IDENTITY}" x`, "job sign-checksums can write and runs code"),
	"a program after an assignment":    before("sign-checksums", mutSign, `          X=1 dev-files/x`, "job sign-checksums can write and runs code"),
	"an interpreter where it pushes":   before(devPushJob, mutCopy, "            python3 a.py", "job push-images can write and runs code"),
	"a download where it pushes":       before(devPushJob, mutCopy, "            curl -o x https://example.com/x", "job push-images can write and runs code"),
	"the token for the release check":  after("check-release", "      - name: Check the files and the release\n        env:\n", "          GH_TOKEN: ${{ github.token }}", "has the token"),
	"the token for the upload's check": after("verify-upload", "      - name: Check that only the development files were added\n        env:\n", "          GH_TOKEN: ${{ github.token }}", "has the token"),
	"the token for prepare's check":    after("prepare", "      - name: Check that the release can take development files\n        env:\n", "          GH_TOKEN: ${{ secrets.GITHUB_TOKEN }}", "has the token"),
	// Shell lines, checkouts and artefacts.
	"an input in a shell line":      {"build-a", mutBuild + ` "${TAG}"`, mutBuild + ` "${{ inputs.tag }}"`, "an expression in a shell line"},
	"a failure hidden in an echo":   {"assemble", `echo "checksums=${sum}"`, `echo "checksums=$(cat x)"`, "hides a failure"},
	"a Python step":                 after("compare", "      - name: Record the images' digests\n", "        shell: python", "sets a shell"),
	"credentials left behind":       {"build-a", "persist-credentials: false", "persist-credentials: true", "persist-credentials"},
	"a checkout of another ref":     after("build-a", "          persist-credentials: false\n", "          ref: main", "the run's own commit"),
	"another repository's code":     after("build-b", "          persist-credentials: false\n", "          repository: x/y", "the run's own commit"),
	"an artefact of another run":    after("sign-checksums", "          name: dev-files\n", "          run-id: 1", "the input run-id"),
	"another repository's artefact": after("assemble", "          name: dev-build-a\n", "          repository: x/y", "the input repository"),
	"a token for an artefact":       after(devUploadJob, "          name: dev-files\n", "          github-token: ${{ github.token }}", "the input github-token"),
	"artefacts by pattern":          {"assemble", "          name: dev-build-a\n", "          pattern: dev-*\n", "the input pattern"},
	"an artefact replaced":          after("attribute-and-sbom", "          name: dev-attribution\n", "          overwrite: true", "the input overwrite"),
	// Actions.
	"an action pinned by tag":        {"build-a", mutCheckSHA, "actions/checkout@v7", "pinned by commit SHA"},
	"the generator by a branch":      {devImageProvenanceJob, "slsa3.yml@v2.1.0", "slsa3.yml@main", "calls the workflow"},
	"the generator for files":        {devImageProvenanceJob, "generator_container_slsa3", "generator_generic_slsa3", "calls the workflow"},
	"the generator for another name": {devImageProvenanceJob, "virtrigaud-dev/${{ matrix", "virtrigaud/${{ matrix", "other inputs or secrets"},
	"a workflow called elsewhere": {"", "\n  build-b:\n", "\n  extra:\n    needs: build-a\n    permissions:\n      contents: read\n    uses: x/y/.github/workflows/z.yml@3d3c42e5aac5ba805825da76410c181273ba90b1\n\n  build-b:\n",
		"job extra calls the workflow"},
	// Release writes.
	"--clobber":             {devUploadJob, mutUpload, `          gh release upload --clobber "${TAG}" dev-files/*` + "\n", "replaces a release asset"},
	"gh release edit":       after(devUploadJob, mutUpload, `          gh release edit "${TAG}" --prerelease=false`, "edits or deletes"),
	"gh release create":     before("build-a", mutBuild, `          gh release create "${TAG}"`, "creates, edits"),
	"gh release delete":     before(devUploadJob, mutUpload, `          gh release delete-asset "${TAG}" x`, "edits or deletes"),
	"--latest":              before(devUploadJob, mutUpload, `          echo --latest`, "marks a GitHub release latest"),
	"gh api -f":             before(devUploadJob, mutUpload, `          gh api "repos/o/r/releases/1" -f prerelease=false`, "through the GitHub API"),
	"gh api --method=PATCH": before(devUploadJob, mutUpload, `          gh api --method=PATCH "repos/o/r/releases/1"`, "through the GitHub API"),
	"a call of the API":     before("verify-upload", "          mkdir after", `          echo https://api.github.com/repos/o/r/releases`, "calls the GitHub API directly"),
	"git push":              before("build-a", mutBuild, `          git push origin HEAD:refs/heads/x`, "writes with git"),
	"git tag":               before("build-a", mutBuild, `          git -C . tag v1.0.0`, "writes with git"),
	"gh-pages":              before("build-a", mutBuild, `          echo gh-pages`, "writes to gh-pages"),
	"helm push":             before(devPushJob, mutCopy, `            helm push chart.tgz oci://x`, "Helm chart"),
	"a PAT secret":          {devUploadJob, "${{ github.token }}", "${{ secrets.RELEASE_PAT }}", "reads a secret"},
	"a repository variable": after(devPushJob, mutPrefix, "          X: ${{ vars.EXTRA }}", "reads a repository variable"),
	"the build tag":         before("build-a", mutBuild, "          go build -tags "+BuildTag+" ./cmd/manager", "names the build tag"),
	"the upstream files":    {"build-a", "--upstream omit", "--upstream include", "upstream files"},
	"a builder of its own":  {"build-a", mutGoSHA, "docker/setup-buildx-action@f87e5991a6d7451dcb8d9637bfbc97413f497069", "a builder of its own"},
	// Steps of the jobs that write, whatever words a command is made of.
	"gh -R release delete":            before(devUploadJob, mutUpload, `          gh -R "${GITHUB_REPOSITORY}" release delete "${TAG}" --yes`, "is not exactly the one of devWriterSteps"),
	"gh release edit on two lines":    before(devUploadJob, mutUpload, "          gh release \\\n            edit \"${TAG}\" --draft", "is not exactly the one of devWriterSteps"),
	"gh api with a quoted option":     before(devUploadJob, mutUpload, `          gh api "--method" DELETE "repos/${GITHUB_REPOSITORY}/releases/1"`, "is not exactly the one of devWriterSteps"),
	"an upload to another tag":        {devUploadJob, `gh release upload "${TAG}"`, `gh release upload v0.4.3`, "is not exactly the one of devWriterSteps"},
	"skopeo delete after an inspect":  before(devPushJob, mutCopy, `            skopeo inspect a; skopeo delete "docker://ghcr.io/x"`, "is not exactly the one of devWriterSteps"),
	"a gh command where it pushes":    before(devPushJob, mutCopy, `            gh -R o/r workflow run x`, "is not exactly the one of devWriterSteps"),
	"a command where it signs":        before("sign-checksums", mutSign, `          touch x`, "is not exactly the one of devWriterSteps"),
	"a command in the provenance":     before("provenance", "          cosign attest-blob", `          touch x`, "is not exactly the one of devWriterSteps"),
	"another file signed":             {"sign-checksums", "bundle checksums-dev.txt.bundle dev-files/checksums-dev.txt", "bundle checksums-dev.txt.bundle dev-files/LICENSE-dev", "is not exactly the one of devWriterSteps"},
	"a step more to upload":           before(devUploadJob, "      - name: Upload to the release that was checked", "      - name: More\n        run: touch x", "is not exactly the one of devWriterSteps"),
	"a step at the end of the push":   before("", "\n  provenance-images:", "\n      - name: More\n        run: touch x", "job push-images has a step more"),
	"a step at the end of signing":    before("", "\n  # The provenance of every file", "\n      - name: More\n        run: touch x", "job sign-checksums has a step more"),
	"a step fewer in the push":        {devPushJob, "      - name: Check that no tag exists with other content\n", "      - name: x\n", "is not exactly the one of devWriterSteps"},
	"another directory to check":      {"sign-checksums", "        working-directory: dev-files\n", "", "is not exactly the one of devWriterSteps"},
	"no check before signing":         {"sign-checksums", "          diff <(printf", "          echo <(printf", "is not exactly the one of devWriterSteps"},
	"another file set to upload":      {devUploadJob, "          name: dev-files\n", "          name: dev-build-a\n", "is not exactly the one of devWriterSteps"},
	"no push job":                     {"", "\n  push-images:\n", "\n  other:\n", "there is no job push-images"},
	"another tag to attest":           {devImageProvenanceJob, "${{ fromJSON(needs.compare.outputs.images)[matrix.component] }}", "${{ inputs.tag }}", "other inputs or secrets"},
	"an input more for the generator": {devImageProvenanceJob, "      registry-username:", "      compile-generator: true\n      registry-username:", "other inputs or secrets"},
	"every secret for the generator":  {devImageProvenanceJob, "    secrets:\n      registry-password: ${{ secrets.GITHUB_TOKEN }}", "    secrets: inherit", "other inputs or secrets"},
	"another digest to attest":        {devImageProvenanceJob, "needs.compare.outputs.images", "needs.assemble.outputs.images", "other inputs or secrets"},
	"another cosign":                  {"sign-checksums", "'v2.6.3'", "'v2.6.2'", "is not exactly the one of devWriterSteps"},
	"another runner":                  {"compare", "runs-on: ubuntu-22.04", "runs-on: self-hosted", "runs on"},
	"a changed release accepted":      {devUploadJob, "            exit 1\n", "            true\n", "is not exactly the one of devWriterSteps"},
	"any error counts as no tag":      {devPushJob, "': (manifest unknown|name unknown)(: |\"|$)'", "'.'", "is not exactly the one of devWriterSteps"},
	"an upload of other files":        {devUploadJob, "dev-files/* --repo", "* --repo", "is not exactly the one of devWriterSteps"},
	"the build type":                  {"provenance", "github-actions-buildtypes/workflow/v1", "other/v1", "is not exactly the one of devWriterSteps"},
	"no check before the provenance":  {"provenance", "          diff <(printf", "          echo <(printf", "is not exactly the one of devWriterSteps"},
	"another action":                  {"build-a", mutGoSHA, "x/setup-go@d8cbb8045d7f43706b9177cceb36c1f91a6644d5", "which is not one of"},
	"tags not looked at":              {devPushJob, "if skopeo inspect --raw", "if false skopeo inspect --raw", "is not exactly the one of devWriterSteps"},
	"another default shell":           {"", "    shell: bash\n", "    shell: sh\n", "the default shell"},
	"a top-level environment":         {"", "\njobs:\n", "\nenv:\n  A: b\n\njobs:\n", "for every job"},
	"a shell for a job":               {"sign-checksums", "    steps:\n", "    defaults:\n      run:\n        shell: bash -c x {0}\n    steps:\n", "sets defaults"},
	"the last step dropped": {"sign-checksums", `      - name: Keep the signature
        uses: actions/upload-artifact@cf430e030ddbb5b0abf93d22962f4752f3646cd9  # v7.0.2
        with:
          name: dev-checksums-bundle
          path: checksums-dev.txt.bundle
          if-no-files-found: error
          retention-days: 30
`, "", "job sign-checksums has no step"},
	"secrets passed on elsewhere": {"compare", "    steps:\n", "    secrets: inherit\n    steps:\n", "passes secrets on"},
	// Tokens, runners and actions anywhere.
	"the token by index":           after("compare", "      - name: Compare the programs, the host bundles and the images\n", "        env:\n          T: ${{ github['token'] }}", "is not one the workflow may use"),
	"the token in toJSON":          after("compare", "      - name: Compare the programs, the host bundles and the images\n", "        env:\n          T: ${{ toJSON(github) }}", "is not one the workflow may use"),
	"all secrets":                  after("compare", "      - name: Compare the programs, the host bundles and the images\n", "        env:\n          T: ${{ toJSON(secrets) }}", "is not one the workflow may use"),
	"another secret by index":      after("compare", "      - name: Compare the programs, the host bundles and the images\n", "        env:\n          T: ${{ secrets['PAT'] }}", "is not one the workflow may use"),
	"the token under another name": after("compare", "      - name: Compare the programs, the host bundles and the images\n", "        env:\n          T: ${{ github.token }}", "T holds the token"),
	"a condition without braces":   {"assemble", "    runs-on:", "    if: github.actor == 'x'\n    runs-on:", "is not a plain expression"},
	// Images.
	"a latest image tag":                   {devPushJob, mutCopy, strings.Replace(mutCopy, "${TAG}-dev\"", "latest\"", 1), "pushes a latest"},
	"the release's image tag":              {devPushJob, mutCopy, strings.Replace(mutCopy, "${TAG}-dev\"", "${TAG}\"", 1), "names an image other than"},
	"a second tag":                         {devPushJob, mutCopy, mutCopy + strings.Replace(mutCopy, "${TAG}-dev\"", "beta-dev\"", 1), "names an image other than"},
	"an X.Y alias":                         after(devPushJob, mutPrefix, "          T: type=semver,pattern={{major}}.{{minor}}", "alias image tag"),
	"digests not kept":                     {devPushJob, " --preserve-digests", "", "pushes with"},
	"docker push":                          before(devPushJob, mutCopy, `            docker push "${DEV_IMAGE_PREFIX}${c}"`, "another program than skopeo"),
	"an image deleted":                     before(devPushJob, mutCopy, `            skopeo delete "docker://${DEV_IMAGE_PREFIX}${c}:${TAG}-dev"`, `runs "skopeo delete`),
	"cosign copy to the release's package": before(devPushJob, mutCopy, `            X=1 cosign copy "${DEV_IMAGE_PREFIX}${c}@${want}" x`, `runs "cosign copy`),
	"the prefix cut":                       before(devPushJob, mutCopy, `            skopeo copy "docker://${DEV_IMAGE_PREFIX}${c}:${TAG}-dev" "docker://${DEV_IMAGE_PREFIX%-dev/}/${c}:${TAG}"`, "in another way than"),
	"a signature by tag": {devPushJob, `cosign sign --yes --recursive "${DEV_IMAGE_PREFIX}${c}@${want}"`,
		`cosign sign --yes --recursive "${DEV_IMAGE_PREFIX}${c}:${TAG}-dev"`, "want the digest"},
	"the release namespace":   {devPushJob, mutPrefix, strings.Replace(mutPrefix, "virtrigaud-dev", "virtrigaud", 1), "want ghcr.io/"},
	"the owner in capitals":   {devPushJob, mutPrefix, strings.Replace(mutPrefix, "needs.prepare.outputs.owner", "github.repository_owner", 1), "want ghcr.io/"},
	"the prefix set in shell": before(devPushJob, mutCopy, `            DEV_IMAGE_PREFIX=ghcr.io/x/virtrigaud/`, "every ghcr.io reference"),
	"the release prefix":      before(devPushJob, mutCopy, `            echo "${IMAGE_NAME_PREFIX}"`, "release image namespace"),
	"another registry":        {devPushJob, "          registry: ghcr.io\n", "          registry: docker.io\n", "other than ghcr.io"},
}

// valueMutations break no rule: only the comparison with the expected
// workflow refuses them.
var valueMutations = map[string]devMutation{
	"another concurrency group":    {"", "group: release-dev-${{ inputs.tag }}", "group: x", ""},
	"runs cancelled":               {"", "cancel-in-progress: false", "cancel-in-progress: true", ""},
	"another job":                  {"", "\n  build-b:\n", "\n  extra:\n    needs: build-a\n    permissions:\n      contents: read\n    runs-on: ubuntu-22.04\n    steps: []\n\n  build-b:\n", ""},
	"a changed action SHA":         {"build-a", mutGoSHA, "actions/setup-go@08cbb8045d7f43706b9177cceb36c1f91a6644d5", ""},
	"a restored build cache":       {"build-b", "cache: false", "cache: true", ""},
	"another syft":                 {"attribute-and-sbom", "v1.57.2", "v1.57.1", ""},
	"another scope that reads":     after("compare", mutRead, "      packages: read", ""),
	"another matrix":               {devImageProvenanceJob, "[manager, provider-cloudhypervisor]", "[manager]", ""},
	"a longer timeout":             {"build-a", "timeout-minutes: 45", "timeout-minutes: 90", ""},
	"attribution before compare":   {"attribute-and-sbom", "[prepare, compare]", "[prepare, build-a]", ""},
	"an upload before the push":    {"check-release", "provenance, push-images, provenance-images]", "provenance]", ""},
	"a build of a dirty tree":      {"build-b", " --require-clean", "", ""},
	"a build not at the tag":       {"build-a", "'at-tag: true'", "'at-tag: .*'", ""},
	"set +e before the comparison": before("compare", mutCompare, "          set +e", ""),
	"exit 0 before the comparison": before("compare", mutCompare, "          exit 0", ""),
	"a function named diff":        before("compare", mutCompare, "          diff() { :; }", ""),
	"the bundles not compared":     {"compare", "          diff -r \"${a}/bundle\" \"${b}/bundle\"\n", "", ""},
	"a difference ignored":         {"compare", `"${b}/images"` + "\n", `"${b}/images" || true` + "\n", ""},
	"dev-build-a downloaded twice": {"compare", "          name: dev-build-b\n", "          name: dev-build-a\n", ""},
	"dev-build-a downloaded again": before("assemble", "      - name: Assemble and verify\n",
		"      - uses: "+mutDownload+"\n        with:\n          name: dev-build-a\n          path: x", ""),
	"digests of the other build":       {"compare", `          cd "${RUNNER_TEMP}/a"`, `          cd "${RUNNER_TEMP}/b"`, ""},
	"a step output instead of compare": {"assemble", "${{ needs.compare.outputs.files }}", "${{ needs.attribute-and-sbom.outputs.files }}", ""},
	"the build not checked":            {"attribute-and-sbom", "          diff <(printf '%s\\n' \"${ARCHIVES}\"", "          true diff <(printf '%s\\n' \"${ARCHIVES}\"", ""},
	"the host bundle not verified":     {"assemble", "bash hack/verify-host-bundle.sh", "echo", ""},
	"the files not verified":           {"assemble", "CHECK_BINARIES=1 bash", "CHECK_BINARIES=0 bash", ""},
	"another identity":                 {"check-release", "release-dev.yml@refs/tags/", "release.yml@refs/tags/", ""},
	"no check before the upload":       {"check-release", "release-dev-assets.sh before", "release-dev-assets.sh release", ""},
	"no check after the upload":        {"verify-upload", "release-dev-assets.sh after", "release-dev-assets.sh before", ""},
	"an ignored check":                 {"verify-upload", "before after dev-files", "before after dev-files || true", ""},
}

// Every mutation differs from the expected workflow, and those of a rule
// break it by themselves.
func TestDevWorkflowChecksCatchRegressions(t *testing.T) {
	text, expected := readDevWorkflow(t), readExpectedWorkflow(t)
	all := map[string]devMutation{}
	for name, m := range ruleMutations {
		if m.want == "" {
			t.Errorf("%s: no rule is named", name)
		}
		all[name] = m
	}
	for name, m := range valueMutations {
		if _, twice := all[name]; twice {
			t.Errorf("%s: there twice", name)
		}
		all[name] = m
	}
	for name, m := range all {
		t.Run(name, func(t *testing.T) {
			mutated, err := m.apply(text)
			if err != nil {
				t.Fatal(err)
			}
			if len(compareWorkflows(expected, mutated)) == 0 {
				t.Error("the comparison with the expected workflow accepts it")
			}
			problems := checkDevRules(mutated)
			if m.want == "" && len(problems) != 0 {
				t.Errorf("it breaks a rule (move it to ruleMutations): %q", problems)
			}
			if m.want != "" && !slices.ContainsFunc(problems, func(p string) bool { return strings.Contains(p, m.want) }) {
				t.Errorf("no rule says %q; got %q", m.want, problems)
			}
		})
	}
	t.Logf("%d mutations: %d break a rule, %d only the comparison", len(all), len(ruleMutations), len(valueMutations))
	// A comment is not part of the workflow.
	commented := text + "# never gh release edit, never :latest, never always()\n"
	if problems := append(checkDevRules(commented), compareWorkflows(expected, commented)...); len(problems) != 0 {
		t.Fatalf("a comment is read as code: %v", problems)
	}
}
