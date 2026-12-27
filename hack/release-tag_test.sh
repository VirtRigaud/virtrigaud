#!/usr/bin/env bash
# Copyright 2026.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# Regression tests for hack/release-tag.sh, hack/check-helm-index.py and
# the refusals of hack/build-dev-preview.sh (nothing is built), and checks
# that the release workflow uses them: a prerelease tag cannot move a stable
# image alias, replace or rewrite a published chart, or publish a stable
# GitHub release. With helm on PATH it also merges a real chart into an
# index and checks that Helm still picks the stable version.

set -euo pipefail

here="$(cd "$(dirname "$0")" && pwd)"
root="$(cd "${here}/.." && pwd)"
work="$(mktemp -d)"
trap 'rm -rf "${work}"' EXIT
export LC_ALL=C

pass=0
fail=0
check() {
    local want="$1" desc="$2"
    shift 2
    local got=0
    "$@" >"${work}/out" 2>&1 || got=$?
    if [[ "${got}" == "${want}" ]]; then
        pass=$((pass + 1))
        echo "ok   ${desc}"
    else
        fail=$((fail + 1))
        echo "FAIL ${desc}: exit ${got}, want ${want}"
        sed 's/^/     /' "${work}/out"
    fi
}
# check_out WANT_TEXT DESC CMD...: the command succeeds and prints WANT_TEXT.
check_out() {
    local want="$1" desc="$2"
    shift 2
    local got=0
    "$@" >"${work}/out" 2>&1 || got=$?
    if [[ "${got}" == 0 ]] && grep -q -x -F -- "${want}" "${work}/out"; then
        pass=$((pass + 1))
        echo "ok   ${desc}"
    else
        fail=$((fail + 1))
        echo "FAIL ${desc}: exit ${got}, want output line '${want}'"
        sed 's/^/     /' "${work}/out"
    fi
}
# has FILE PATTERN DESC: FILE has a line matching the extended regex.
has() {
    if grep -q -E -- "$2" "$1"; then
        pass=$((pass + 1))
        echo "ok   $3"
    else
        fail=$((fail + 1))
        echo "FAIL $3: no line matching '$2' in ${1#"${root}/"}"
    fi
}
# lacks FILE PATTERN DESC: FILE has no line matching the extended regex.
lacks() {
    if grep -n -E -- "$2" "$1" >"${work}/out"; then
        fail=$((fail + 1))
        echo "FAIL $3:"
        sed 's/^/     /' "${work}/out"
    else
        pass=$((pass + 1))
        echo "ok   $3"
    fi
}

rt() { bash "${here}/release-tag.sh" "$@"; }

# --- classify -------------------------------------------------------------
check_out "prerelease=true" "v0.5.0-beta.1 is a prerelease" rt classify v0.5.0-beta.1
check_out "channel=prerelease" "v0.5.0-beta.1 is on the prerelease channel" rt classify v0.5.0-beta.1
check_out "version=0.5.0-beta.1" "v0.5.0-beta.1 has version 0.5.0-beta.1" rt classify v0.5.0-beta.1
check_out "prerelease=true" "v0.4.3-rc3 is a prerelease" rt classify v0.4.3-rc3
check_out "prerelease=true" "v0.5.0-alpha.2 is a prerelease" rt classify v0.5.0-alpha.2
check_out "prerelease=false" "v0.4.3 is stable" rt classify v0.4.3
check_out "channel=stable" "v0.4.3 is on the stable channel" rt classify v0.4.3
check 1 "a tag without v is refused" rt classify 0.5.0-beta.1
check 1 "an unknown prerelease label is refused" rt classify v0.5.0-preview.1

# --- source-only releases (hack/release-source-only.txt) -----------------------
check_out "source_only=true" "v0.5.0-beta.1 is source-only (the repository list)" rt classify v0.5.0-beta.1
check_out "source_only=false" "v0.4.3 is not source-only" rt classify v0.4.3
check_out "source_only=false" "v0.5.0-beta.10 is not source-only (whole-line match)" rt classify v0.5.0-beta.10
check_out "source_only=false" "v0.5.0-beta.2 is not source-only" rt classify v0.5.0-beta.2
printf '# a comment\n\n  # v0.6.0-rc1\nv0.6.0-rc2\n' >"${work}/so-pre"
check_out "source_only=true" "a listed prerelease is source-only" env RELEASE_SOURCE_ONLY_LIST="${work}/so-pre" bash "${here}/release-tag.sh" classify v0.6.0-rc2
check_out "source_only=false" "a commented-out tag is not source-only" env RELEASE_SOURCE_ONLY_LIST="${work}/so-pre" bash "${here}/release-tag.sh" classify v0.6.0-rc1
check_out "source_only=false" "a missing list lists nothing" env RELEASE_SOURCE_ONLY_LIST="${work}/nonexistent" bash "${here}/release-tag.sh" classify v0.6.0-rc2
printf 'v0.4.3\n' >"${work}/so-stable"
check 1 "a stable tag cannot be source-only" env RELEASE_SOURCE_ONLY_LIST="${work}/so-stable" bash "${here}/release-tag.sh" classify v0.4.3
printf 'v0.6.0-rc2 \n' >"${work}/so-space"
check 1 "a listed line with trailing whitespace is refused" env RELEASE_SOURCE_ONLY_LIST="${work}/so-space" bash "${here}/release-tag.sh" classify v0.6.0-rc2
printf 'v0.6.0-rc2\r\n' >"${work}/so-crlf"
check 1 "a listed line with a carriage return is refused" env RELEASE_SOURCE_ONLY_LIST="${work}/so-crlf" bash "${here}/release-tag.sh" classify v0.6.0-rc2
{ for n in $(seq 1 3000); do echo "v0.9.${n}-rc1"; done; } >"${work}/so-long"
check_out "source_only=true" "an early match in a long list is found" env RELEASE_SOURCE_ONLY_LIST="${work}/so-long" bash "${here}/release-tag.sh" classify v0.9.1-rc1
check 0 "the repository list has no stable tag" bash -c '! grep -v -E "^[[:space:]]*(#|\$)" "$1" | grep -v -e -' _ "${here}/release-source-only.txt"
check 1 "a build-metadata tag is refused" rt classify v0.5.0+dev
check 1 "major 2 is refused" rt classify v2.0.0
check 1 "a branch name is refused" rt classify main
check 2 "classify needs a tag" rt classify

# --- classify-dev (hack/release-dev-artefacts.txt) ---------------------------
# check_dev WANT_EXIT WANT_LINE DESC LIST TAG: classify-dev against LIST exits
# WANT_EXIT and prints the line WANT_LINE (a refusal still prints "false").
check_dev() {
    local want="$1" line="$2" desc="$3" list="$4" tag="$5" got=0
    env RELEASE_DEV_ARTEFACTS_LIST="${list}" RELEASE_SOURCE_ONLY_LIST="${work}/so-dev" \
        bash "${here}/release-tag.sh" classify-dev "${tag}" >"${work}/out" 2>"${work}/err" || got=$?
    if [[ "${got}" == "${want}" ]] && grep -q -x -F -- "${line}" "${work}/out"; then
        pass=$((pass + 1))
        echo "ok   ${desc}"
    else
        fail=$((fail + 1))
        echo "FAIL ${desc}: exit ${got} (want ${want}), want output line '${line}'"
        sed 's/^/     /' "${work}/out" "${work}/err"
    fi
}
printf 'v0.6.0-rc3\n' >"${work}/so-dev"
printf '# a comment\n\n  # v0.6.0-rc1\nv0.6.0-rc2\nv0.6.0-beta.1\nv0.6.0-rc3\n' >"${work}/dev-ok"
check_dev 0 "dev_artefacts=true" "classify-dev: a listed prerelease gets dev artefacts" "${work}/dev-ok" v0.6.0-rc2
check_dev 0 "dev_artefacts=true" "classify-dev: a second listed prerelease gets dev artefacts" "${work}/dev-ok" v0.6.0-beta.1
check_dev 1 "dev_artefacts=false" "classify-dev: an unlisted prerelease is refused" "${work}/dev-ok" v0.6.0-rc4
check_dev 1 "dev_artefacts=false" "classify-dev: a commented-out tag is refused" "${work}/dev-ok" v0.6.0-rc1
check_dev 1 "dev_artefacts=false" "classify-dev: a whole-line match only (v0.6.0-beta.10)" "${work}/dev-ok" v0.6.0-beta.10
check_dev 1 "dev_artefacts=false" "classify-dev: a listed tag that is also source-only is refused" "${work}/dev-ok" v0.6.0-rc3
check_dev 1 "dev_artefacts=false" "classify-dev: a stable tag is refused" "${work}/dev-ok" v0.4.3
printf 'v0.4.3\n' >"${work}/dev-stable"
check_dev 1 "dev_artefacts=false" "classify-dev: a listed stable tag is refused" "${work}/dev-stable" v0.4.3
printf 'v0.6.0-rc2\nv0.4.3\n' >"${work}/dev-stable2"
check_dev 1 "dev_artefacts=false" "classify-dev: a list with a stable line refuses every tag" "${work}/dev-stable2" v0.6.0-rc2
printf 'v0.6.0-rc2\nmain\n' >"${work}/dev-bad"
check_dev 1 "dev_artefacts=false" "classify-dev: a list with a malformed line refuses every tag" "${work}/dev-bad" v0.6.0-rc2
printf 'v0.6.0-rc2 \n' >"${work}/dev-space"
check_dev 1 "dev_artefacts=false" "classify-dev: a listed line with trailing whitespace is refused" "${work}/dev-space" v0.6.0-rc2
printf 'v0.6.0-rc2\r\n' >"${work}/dev-crlf"
check_dev 1 "dev_artefacts=false" "classify-dev: a listed line with a carriage return is refused" "${work}/dev-crlf" v0.6.0-rc2
check_dev 1 "dev_artefacts=false" "classify-dev: a missing list lists nothing" "${work}/nonexistent" v0.6.0-rc2
check_dev 1 "dev_artefacts=false" "classify-dev: a malformed tag is refused" "${work}/dev-ok" main
check_dev 1 "dev_artefacts=false" "classify-dev: a tag without v is refused" "${work}/dev-ok" 0.6.0-rc2
check_dev 1 "dev_artefacts=false" "classify-dev: a build-metadata tag is refused" "${work}/dev-ok" v0.6.0-rc2+dev
printf 'v0.6.0-rc9 \n' >"${work}/so-dev-bad"
cp "${work}/so-dev" "${work}/so-dev.keep"
cp "${work}/so-dev-bad" "${work}/so-dev"
check_dev 1 "dev_artefacts=false" "classify-dev: a malformed source-only list is refused with dev_artefacts=false" "${work}/dev-ok" v0.6.0-rc2
cp "${work}/so-dev.keep" "${work}/so-dev"
check 2 "classify-dev needs a tag" rt classify-dev
check_out "dev_artefacts=false" "classify-dev: the source-only v0.5.0-beta.1 gets no dev artefacts" bash -c 'bash "$1" classify-dev v0.5.0-beta.1 || true' _ "${here}/release-tag.sh"
check 0 "the repository dev-artefact list has no stable tag" bash -c '! grep -v -E "^[[:space:]]*(#|\$)" "$1" | grep -v -e -' _ "${here}/release-dev-artefacts.txt"
grep -v -E '^[[:space:]]*(#|$)' "${here}/release-dev-artefacts.txt" >"${work}/dev-listed" || true
grep -v -E '^[[:space:]]*(#|$)' "${here}/release-source-only.txt" >"${work}/so-listed" || true
check 1 "no tag is in both the source-only and the dev-artefact list" \
    grep -q -x -F -f "${work}/so-listed" "${work}/dev-listed"
while IFS= read -r t; do
    check_out "dev_artefacts=true" "classify-dev: the listed ${t} passes" rt classify-dev "${t}"
done <"${work}/dev-listed"
# classify-dev leaves classify untouched: the output of classify does not
# depend on the dev-artefact list.
rt classify v0.6.0-rc2 >"${work}/c-plain"
env RELEASE_DEV_ARTEFACTS_LIST="${work}/dev-ok" bash "${here}/release-tag.sh" classify v0.6.0-rc2 >"${work}/c-dev"
check 0 "classify: the dev-artefact list does not change its output" cmp -s "${work}/c-plain" "${work}/c-dev"

# --- require-prerelease -----------------------------------------------------
check 0 "require-prerelease accepts v0.5.0-beta.1" rt require-prerelease v0.5.0-beta.1
check 1 "require-prerelease refuses v0.4.3" rt require-prerelease v0.4.3
check 1 "require-prerelease refuses an invalid tag" rt require-prerelease v0.5

# --- check-image-tags -------------------------------------------------------
img=ghcr.io/virtrigaud/virtrigaud/manager
check 0 "prerelease: its own two tags pass" \
    rt check-image-tags v0.5.0-beta.1 "${img}:0.5.0-beta.1" "${img}:v0.5.0-beta.1"
check 1 "prerelease: latest is refused" \
    rt check-image-tags v0.5.0-beta.1 "${img}:0.5.0-beta.1" "${img}:latest"
check 1 "prerelease: the X.Y alias is refused" \
    rt check-image-tags v0.5.0-beta.1 "${img}:0.5.0-beta.1" "${img}:0.5"
check 1 "prerelease: the X alias is refused" \
    rt check-image-tags v0.5.0-beta.1 "${img}:0"
check 1 "prerelease: a stable version tag is refused" \
    rt check-image-tags v0.5.0-beta.1 "${img}:0.5.0"
check 1 "prerelease: another prerelease's tag is refused" \
    rt check-image-tags v0.5.0-beta.1 "${img}:0.5.0-beta.2"
check 1 "prerelease: a reference without a tag is refused" \
    rt check-image-tags v0.5.0-beta.1 "${img}"
check 1 "prerelease: a digest reference is refused" \
    rt check-image-tags v0.5.0-beta.1 "${img}@sha256:0000"
check 0 "prerelease: bare tags pass" rt check-image-tags v0.5.0-beta.1 0.5.0-beta.1 v0.5.0-beta.1
check 0 "stable: the aliases are allowed" \
    rt check-image-tags v0.4.3 "${img}:0.4.3" "${img}:0.4" "${img}:0" "${img}:v0.4.3" "${img}:latest"
check 1 "no tags is an error" rt check-image-tags v0.5.0-beta.1
check 1 "an invalid release tag is refused" rt check-image-tags v0.5 "${img}:0.5"

# --- check-chart ------------------------------------------------------------
chartfile() {
    printf 'apiVersion: v2\nname: virtrigaud\nversion: %s\nappVersion: "%s"\n' "$2" "$3" > "$1"
}
chartfile "${work}/c1.yaml" 0.5.0-beta.1 v0.5.0-beta.1
check 0 "chart: prerelease version and appVersion pass" rt check-chart v0.5.0-beta.1 "${work}/c1.yaml"
chartfile "${work}/c2.yaml" 0.5.0 v0.5.0-beta.1
check 1 "chart: a prerelease chart without its suffix is refused" rt check-chart v0.5.0-beta.1 "${work}/c2.yaml"
chartfile "${work}/c3.yaml" 0.5.0-beta.1 v0.5.0
check 1 "chart: a wrong appVersion is refused" rt check-chart v0.5.0-beta.1 "${work}/c3.yaml"
chartfile "${work}/c4.yaml" 0.4.3 v0.4.3
check 0 "chart: a stable chart passes" rt check-chart v0.4.3 "${work}/c4.yaml"
check 1 "chart: a missing file is refused" rt check-chart v0.4.3 "${work}/missing.yaml"

# --- check-helm-index.py ----------------------------------------------------
ci() { python3 -I "${here}/check-helm-index.py" "$@"; }
entry() { # NAME VERSION CREATED
    printf '  - name: %s\n    version: %s\n    created: "%s"\n    digest: d-%s\n    urls:\n    - https://example.invalid/%s-%s.tgz\n' \
        "$1" "$2" "$3" "$2" "$1" "$2"
}
{ echo "apiVersion: v1"; echo "entries:"; echo "  virtrigaud:"
  entry virtrigaud 0.4.3 2026-12-12T11:36:06Z | sed 's/^/  /'
  entry virtrigaud 0.4.3-rc3 2026-12-12T10:53:00Z | sed 's/^/  /'
  echo 'generated: "2026-12-12T11:36:05Z"'; } > "${work}/old.yaml"
{ echo "apiVersion: v1"; echo "entries:"; echo "  virtrigaud:"
  entry virtrigaud 0.5.0-beta.1 2027-01-01T00:00:00Z | sed 's/^/  /'
  entry virtrigaud 0.4.3 2026-12-12T11:36:06Z | sed 's/^/  /'
  entry virtrigaud 0.4.3-rc3 2026-12-12T10:53:00Z | sed 's/^/  /'
  echo 'generated: "2027-01-01T00:00:01Z"'; } > "${work}/new.yaml"
check 0 "index: one added version, the rest unchanged, passes" \
    ci "${work}/old.yaml" "${work}/new.yaml" virtrigaud 0.5.0-beta.1
sed 's/2026-12-12T11:36:06Z/2027-01-01T00:00:02Z/' "${work}/new.yaml" > "${work}/new-created.yaml"
check 1 "index: a rewritten created time of a stable entry is refused" \
    ci "${work}/old.yaml" "${work}/new-created.yaml" virtrigaud 0.5.0-beta.1
sed 's/d-0.4.3$/d-other/' "${work}/new.yaml" > "${work}/new-digest.yaml"
check 1 "index: a replaced stable chart (digest) is refused" \
    ci "${work}/old.yaml" "${work}/new-digest.yaml" virtrigaud 0.5.0-beta.1
grep -v -e 'rc3' "${work}/new.yaml" > "${work}/new-dropped.yaml"
check 1 "index: a dropped entry is refused" \
    ci "${work}/old.yaml" "${work}/new-dropped.yaml" virtrigaud 0.5.0-beta.1
check 1 "index: republishing a published version is refused" \
    ci "${work}/old.yaml" "${work}/old.yaml" virtrigaud 0.4.3
check 1 "index: an entry other than the published one is refused" \
    ci "${work}/old.yaml" "${work}/new.yaml" virtrigaud 0.5.0-beta.2
: > "${work}/empty.yaml"
{ echo "apiVersion: v1"; echo "entries:"; echo "  virtrigaud:"
  entry virtrigaud 0.5.0-beta.1 2027-01-01T00:00:00Z | sed 's/^/  /'; } > "${work}/first.yaml"
check 0 "index: the first chart of a new repository passes" \
    ci "${work}/empty.yaml" "${work}/first.yaml" virtrigaud 0.5.0-beta.1
check 2 "index: usage error" ci "${work}/old.yaml"

# --- with helm: a real merge, and Helm's choice of version -------------------
if command -v helm >/dev/null 2>&1; then
    export HELM_CACHE_HOME="${work}/helm/cache" HELM_CONFIG_HOME="${work}/helm/config" HELM_DATA_HOME="${work}/helm/data"
    mkdir -p "${work}/src/virtrigaud" "${work}/served" "${work}/new-chart"
    mkchart() { # VERSION DEST
        printf 'apiVersion: v2\nname: virtrigaud\nversion: %s\nappVersion: "v%s"\n' "$1" "$1" > "${work}/src/virtrigaud/Chart.yaml"
        helm package "${work}/src/virtrigaud" --destination "$2" >/dev/null
    }
    mkchart 0.4.3 "${work}/served"
    mkchart 0.4.3-rc3 "${work}/served"
    helm repo index "${work}/served" --url https://example.invalid >/dev/null
    cp "${work}/served/index.yaml" "${work}/before.yaml"
    mkchart 0.5.0-beta.1 "${work}/new-chart"
    # The same commands as the release workflow's Update Helm Repository step.
    (cd "${work}/served" && helm repo index ../new-chart --url https://example.invalid --merge index.yaml)
    check 0 "helm: a merged index keeps every served entry unchanged" \
        ci "${work}/before.yaml" "${work}/new-chart/index.yaml" virtrigaud 0.5.0-beta.1
    # Re-indexing the whole served directory (what the workflow did before)
    # rewrites the created time of every entry: the check must catch it.
    mkdir -p "${work}/full"
    cp "${work}/served/"*.tgz "${work}/new-chart/"*.tgz "${work}/full/"
    helm repo index "${work}/full" --url https://example.invalid >/dev/null
    check 1 "helm: a full re-index is caught by the check" \
        ci "${work}/before.yaml" "${work}/full/index.yaml" virtrigaud 0.5.0-beta.1
    # Helm's default (no --version, no --devel) is the newest stable chart;
    # the prerelease is offered only with --devel.
    mkdir -p "${HELM_CONFIG_HOME}" "${HELM_CACHE_HOME}/repository"
    cp "${work}/new-chart/index.yaml" "${HELM_CACHE_HOME}/repository/vt-index.yaml"
    printf 'apiVersion: ""\ngenerated: "0001-01-01T00:00:00Z"\nrepositories:\n- name: vt\n  url: https://example.invalid\n' > "${HELM_CONFIG_HOME}/repositories.yaml"
    search() { helm search repo vt/virtrigaud "$@" --repository-config "${HELM_CONFIG_HOME}/repositories.yaml" -o json | python3 -I -c 'import json,sys; print(json.load(sys.stdin)[0]["version"])'; }
    check_out "0.4.3" "helm search: the default version is still 0.4.3" search
    check_out "0.5.0-beta.1" "helm search --devel: the prerelease only when asked" search --devel
else
    echo "skip helm checks (helm is not installed)"
fi

# --- build-dev-preview.sh refusals (nothing is built) -----------------------
bdp() { bash "${here}/build-dev-preview.sh" "$@"; }
check 1 "dev preview: a stable version is refused" bdp v0.4.3 "${work}/dp1"
check 1 "dev preview: an invalid version is refused" bdp main "${work}/dp2"
mkdir -p "${work}/dp3" && touch "${work}/dp3/x"
check 1 "dev preview: a non-empty output directory is refused" bdp v0.5.0-beta.1 "${work}/dp3"
check 2 "dev preview: usage error" bdp v0.5.0-beta.1
check_out "provider-cloudhypervisor-dev-linux-amd64" "dev preview: the set is named -dev" bdp --list
bdp --list > "${work}/list"
lacks "${work}/list" '^(qemu-img|cloud-hypervisor|vrtg-launcher|vrtg-helper)' "dev preview: no qemu-img, Cloud Hypervisor, launcher or helper in the set"
grep -v -E -- '-dev-linux-amd64$' "${work}/list" > "${work}/undevnamed" || true
lacks "${work}/undevnamed" '.' "dev preview: every program name carries -dev"

# --- the release workflow uses the checks ------------------------------------
wf="${root}/.github/workflows/release.yml"
has "${wf}" 'bash hack/release-tag.sh classify "\$TAG"' "release.yml: prepare classifies the tag"
has "${wf}" "prerelease: \\$\\{\\{ steps.classify.outputs.prerelease \\}\\}" "release.yml: prepare exports prerelease"
has "${wf}" "latest=\\$\\{\\{ needs.prepare.outputs.prerelease == 'true' && 'false' \\|\\| 'auto' \\}\\}" "release.yml: no latest image tag for a prerelease"
has "${wf}" 'bash hack/release-tag.sh check-image-tags "\$TAG"' "release.yml: image tags are checked before the push"
has "${wf}" 'bash hack/release-tag.sh check-chart "\$TAG"' "release.yml: the chart version is checked"
has "${wf}" "prerelease: \\$\\{\\{ needs.prepare.outputs.prerelease == 'true' \\}\\}" "release.yml: a prerelease is a GitHub pre-release"
has "${wf}" 'helm repo index \.\./new-chart .*--merge index.yaml' "release.yml: the chart index is merged, not rebuilt"
has "${wf}" 'check-helm-index.py \.\./index.before.yaml \.\./new-chart/index.yaml virtrigaud "\$VERSION"' "release.yml: the merged index is checked"
has "${wf}" 'is already published on gh-pages' "release.yml: a published chart archive is never replaced"
lacks "${wf}" 'helm repo index \. ' "release.yml: the served directory is never re-indexed whole"
lacks "${wf}" 'build-dev-preview|provider-cloudhypervisor|vrtg-agent' "release.yml: builds no development-preview program"
has "${wf}" "source_only: \\$\\{\\{ steps.classify.outputs.source_only \\}\\}" "release.yml: prepare exports source_only"
# Every job that needs only prepare, other than the source-only release, is
# skipped for a source-only tag; everything else needs one of them (or the
# GitHub release) and is skipped with it. The jobs that publish are gated too.
awk -v gate="needs.prepare.outputs.source_only != 'true'" '
    /^jobs:/ { injobs = 1; next }
    injobs && /^  [a-z0-9-]+:$/ { flush(); job = $1; sub(":", "", job); needs = ""; cond = ""; next }
    injobs && /^    needs:/ { needs = $0 }
    injobs && /^    if:/ { cond = $0; getline nxt; if (nxt ~ /^      /) cond = cond nxt }
    function flush() {
        if (job == "") return
        if (job == "prepare" || job == "create-source-release" || job == "tag-go-modules") return
        if ((needs ~ /needs: prepare$/ || job ~ /^(merge-and-sign|create-release|update-helm-repo)$/) && index(cond, gate) == 0)
            print job
    }
    END { flush() }
' "${wf}" >"${work}/ungated"
if [[ -s "${work}/ungated" ]]; then
    fail=$((fail + 1))
    echo "FAIL release.yml: jobs not skipped for a source-only tag: $(tr '\n' ' ' <"${work}/ungated")"
else
    pass=$((pass + 1))
    echo "ok   release.yml: every build and publish job is skipped for a source-only tag"
fi
has "${wf}" "if: \\$\\{\\{ needs.prepare.outputs.source_only == 'true' && !github.event.repository.fork \\}\\}" "release.yml: the source-only release runs only for a source-only tag"
has "${wf}" 'gh release create "\$TAG" --repo "\$REPO" --verify-tag --prerelease --latest=false' "release.yml: the source-only release is a pre-release, never latest, of an existing tag"
lacks "${wf}" 'classify-dev|release-dev|virtrigaud-dev|build-dev-images|build-host-bundle|host-sysext|packaging/dev-images' "release.yml: never reads the dev-artefact list or names the dev channel"
# Only the CI workflow's development-build test job (which ships nothing) runs
# the preview build, to check that it is reproducible, and so may the
# development-artefact workflow (it ships only -dev artefacts).
for f in "${root}"/.github/workflows/*.yml "${root}/Makefile"; do
    [[ "${f}" == "${root}/.github/workflows/release-dev.yml" ]] && continue
    if [[ "${f##*/}" == ci.yml ]]; then
        awk '/^  test-dev:$/ { skip = 1; next } skip && /^  [a-z0-9-]+:$/ { skip = 0 } !skip' "${f}" > "${work}/ci-without-test-dev"
        lacks "${work}/ci-without-test-dev" 'build-dev-preview|build-dev-images' "ci.yml: only the development test job builds the development preview and its images"
        has "${f}" 'build-dev-preview.sh --compare' "ci.yml: the development test job compares two preview builds"
        # The job that runs it publishes nothing: no artefact upload, no
        # release command, and no permission but reading the contents.
        awk '/^  test-dev:$/ { inblock = 1; print; next } inblock && /^  [a-z0-9-]+:$/ { inblock = 0 } inblock' "${f}" > "${work}/ci-test-dev"
        has "${work}/ci-test-dev" 'build-dev-preview.sh' "ci.yml: the extracted development test job is the one that builds the preview"
        lacks "${work}/ci-test-dev" 'upload-artifact|gh release|gh api|docker (push|login)|cosign|packages:|id-token:|contents: write' "ci.yml: the development test job uploads and publishes nothing"
        grep -E '^ +[a-z-]+: (read|write|none)$' "${work}/ci-test-dev" | sort -u > "${work}/ci-test-dev-perms"
        check_perms() { [[ "$(cat "${work}/ci-test-dev-perms")" == "      contents: read" ]]; }
        check 0 "ci.yml: the development test job has no permission but contents: read" check_perms
        continue
    fi
    lacks "${f}" 'build-dev-preview' "${f#"${root}/"}: does not run the development preview build"
done

# The preview build's own regression tests (nothing is built there either).
# They run from here because the Makefile, which runs this file, may not name
# that script.
check 0 "hack/build-dev-preview_test.sh passes" bash "${here}/build-dev-preview_test.sh"

echo "${pass} passed, ${fail} failed"
[[ "${fail}" -eq 0 ]]
