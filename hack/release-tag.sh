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

# release-tag.sh — classify a release tag and check that a prerelease cannot
# take a stable alias. The release workflow (.github/workflows/release.yml)
# calls it; hack/release-tag_test.sh tests it.
#
# Usage:
#   release-tag.sh classify TAG
#       Check that TAG is a release version (hack/module-versions.sh
#       validate: vX.Y.Z, or vX.Y.Z-(alpha|beta|rc)[.]N) and print, one per
#       line in GitHub output form: tag=, version= (TAG without the v),
#       prerelease=true|false, channel=stable|prerelease and
#       source_only=true|false. A tag with a "-" suffix is a prerelease
#       (semver), and only such a tag is. A tag listed in
#       hack/release-source-only.txt is source-only: the release workflow
#       publishes its GitHub pre-release and its Go module tags and nothing
#       else (no image, chart or binary). Only a prerelease can be listed.
#   release-tag.sh check-image-tags TAG REF...
#       Check the image references (or bare tags) the release is about to
#       push. For a prerelease, every tag must be the full version or TAG
#       itself: no "latest", no X.Y and no X alias. A stable release is not
#       restricted here.
#   release-tag.sh check-chart TAG CHART_YAML
#       Check that CHART_YAML has version VERSION and appVersion "TAG", and
#       that a prerelease's chart version carries its prerelease suffix (so
#       Helm leaves it out unless asked with --devel or an explicit
#       --version).
#   release-tag.sh require-prerelease TAG
#       Exit 0 only when TAG is a valid prerelease tag.
#   release-tag.sh classify-dev TAG
#       Decide whether TAG gets development-preview artefacts (for the
#       development-artefact workflow; the release workflow never calls it):
#       print dev_artefacts=true when TAG is a prerelease listed in
#       hack/release-dev-artefacts.txt and not in
#       hack/release-source-only.txt. Otherwise print dev_artefacts=false
#       and exit 1: a stable tag, an unlisted tag, a source-only tag, an
#       invalid tag, and a list with a malformed or non-prerelease line are
#       all refused.
#
# Exit status: 0 on success, 1 on a refused tag or check, 2 on a usage error.
set -euo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# The source-only list. RELEASE_SOURCE_ONLY_LIST overrides it for the tests
# (hack/release-tag_test.sh); the release workflow never sets it.
source_only_list="${RELEASE_SOURCE_ONLY_LIST:-${here}/release-source-only.txt}"
# The development-artefact list. RELEASE_DEV_ARTEFACTS_LIST overrides it for
# the tests; no workflow sets it.
dev_artefacts_list="${RELEASE_DEV_ARTEFACTS_LIST:-${here}/release-dev-artefacts.txt}"

die() {
    echo "release-tag: $*" >&2
    exit 1
}

usage() {
    sed -n '/^# Usage:/,/^# Exit status/p' "$0" | sed 's/^# \{0,1\}//' >&2
    exit 2
}

# validate TAG: a release version, as the module tags require.
validate() {
    local tag="$1"
    bash "${here}/module-versions.sh" validate "${tag}" >/dev/null ||
        die "\"${tag}\" is not a release tag"
}

# is_prerelease TAG: a semver prerelease (a "-" suffix after X.Y.Z).
is_prerelease() {
    [[ "$1" == *-* ]]
}

# is_source_only TAG: TAG is a whole line of the source-only list (blank
# lines and lines starting with # are ignored). A missing list lists nothing.
# One process, so a pipe cannot end the match early. A listed line with
# surrounding whitespace or a carriage return is refused, not ignored: a
# mistyped entry must not turn a source-only release into a full one.
is_source_only() {
    local rc=0
    source_only_status "$1" || rc=$?
    [[ ${rc} -ne 2 ]] || die "${source_only_list##*/}: a listed line has whitespace or a carriage return"
    return "${rc}"
}

# source_only_status TAG: as is_source_only, but return 2 for a malformed
# list instead of refusing, so that classify-dev can refuse it its own way.
source_only_status() {
    [[ -f "${source_only_list}" ]] || return 1
    local rc=0
    awk -v t="$1" '
        /^[[:space:]]*(#|$)/ { next }
        /[[:space:]\r]/ { bad = 1; next }
        $0 == t { found = 1 }
        END { if (bad) exit 2; exit !found }
    ' "${source_only_list}" || rc=$?
    return "${rc}"
}

# dev_list_entries: print the tags listed in the development-artefact list
# (blank lines and lines starting with # are ignored; a missing list lists
# nothing). Exit 2 when a listed line has whitespace or a carriage return
# (as is_source_only refuses it), 3 when a listed line is not a release tag,
# 4 when a listed tag is stable: a mistyped list refuses every tag.
dev_list_entries() {
    [[ -f "${dev_artefacts_list}" ]] || return 0
    local entries rc=0 entry
    entries="$(awk '
        /^[[:space:]]*(#|$)/ { next }
        /[[:space:]\r]/ { bad = 1; next }
        { print }
        END { if (bad) exit 2 }
    ' "${dev_artefacts_list}")" || rc=$?
    [[ ${rc} -eq 0 ]] || return 2
    while IFS= read -r entry; do
        [[ -n "${entry}" ]] || continue
        bash "${here}/module-versions.sh" validate "${entry}" >/dev/null 2>&1 || return 3
        is_prerelease "${entry}" || return 4
        printf '%s\n' "${entry}"
    done <<<"${entries}"
}

# refuse_dev MESSAGE: print dev_artefacts=false, so a caller that reads only
# the output still gets "no", then refuse.
refuse_dev() {
    echo "dev_artefacts=false"
    die "$*"
}

classify_dev() {
    local tag="$1" name="${dev_artefacts_list##*/}" entries rc=0
    bash "${here}/module-versions.sh" validate "${tag}" >/dev/null 2>&1 ||
        refuse_dev "\"${tag}\" is not a release tag"
    is_prerelease "${tag}" ||
        refuse_dev "\"${tag}\" is a stable release tag; development artefacts are for prerelease tags only"
    entries="$(dev_list_entries)" || rc=$?
    case "${rc}" in
    0) ;;
    2) refuse_dev "${name}: a listed line has whitespace or a carriage return" ;;
    3) refuse_dev "${name}: a listed line is not a release tag" ;;
    4) refuse_dev "${name}: a stable release tag is listed; only a prerelease can be" ;;
    *) refuse_dev "${name}: cannot be read" ;;
    esac
    grep -q -x -F -- "${tag}" <<<"${entries}" ||
        refuse_dev "\"${tag}\" is not listed in ${name}; it gets no development artefacts"
    rc=0
    source_only_status "${tag}" || rc=$?
    case "${rc}" in
    1) ;;
    0) refuse_dev "\"${tag}\" is source-only (${source_only_list##*/}); a source-only release gets no development artefacts" ;;
    2) refuse_dev "${source_only_list##*/}: a listed line has whitespace or a carriage return" ;;
    *) refuse_dev "${source_only_list##*/}: cannot be read" ;;
    esac
    echo "dev_artefacts=true"
}

classify() {
    local tag="$1"
    validate "${tag}"
    local version="${tag#v}" source_only=false
    if is_source_only "${tag}"; then
        is_prerelease "${tag}" ||
            die "\"${tag}\" is a stable release tag; only a prerelease can be source-only (${source_only_list##*/})"
        source_only=true
    fi
    echo "tag=${tag}"
    echo "version=${version}"
    if is_prerelease "${tag}"; then
        echo "prerelease=true"
        echo "channel=prerelease"
    else
        echo "prerelease=false"
        echo "channel=stable"
    fi
    echo "source_only=${source_only}"
}

check_image_tags() {
    local tag="$1"
    shift
    validate "${tag}"
    [[ $# -gt 0 ]] || die "no image tags to check"
    is_prerelease "${tag}" || return 0
    local version="${tag#v}" ref t bad=0
    for ref in "$@"; do
        t="${ref##*:}"
        # A reference without a tag (or a digest reference) is not something
        # the release pushes by tag; refuse it rather than guess.
        if [[ "${ref}" == *@* || -z "${t}" || "${t}" == "${ref}" && "${ref}" == */* ]]; then
            echo "release-tag: ${ref}: not a tagged image reference" >&2
            bad=1
            continue
        fi
        case "${t}" in
        "${version}" | "${tag}") ;;
        *)
            echo "release-tag: ${ref}: the prerelease ${tag} must not push the tag \"${t}\" (only ${version} and ${tag})" >&2
            bad=1
            ;;
        esac
    done
    [[ ${bad} -eq 0 ]] || exit 1
}

check_chart() {
    local tag="$1" chart="$2"
    validate "${tag}"
    [[ -f "${chart}" ]] || die "${chart}: no such file"
    local version="${tag#v}" got_version got_app
    got_version="$(sed -n 's/^version:[[:space:]]*//p' "${chart}" | head -1 | tr -d '"'"'")"
    got_app="$(sed -n 's/^appVersion:[[:space:]]*//p' "${chart}" | head -1 | tr -d '"'"'")"
    [[ "${got_version}" == "${version}" ]] ||
        die "${chart}: version is \"${got_version}\", want \"${version}\""
    [[ "${got_app}" == "${tag}" ]] ||
        die "${chart}: appVersion is \"${got_app}\", want \"${tag}\""
    if is_prerelease "${tag}" && [[ "${got_version}" != *-* ]]; then
        die "${chart}: the prerelease chart version \"${got_version}\" has no prerelease suffix"
    fi
}

case "${1:-}" in
classify)
    [[ $# -eq 2 ]] || usage
    classify "$2"
    ;;
check-image-tags)
    [[ $# -ge 2 ]] || usage
    shift
    check_image_tags "$@"
    ;;
check-chart)
    [[ $# -eq 3 ]] || usage
    check_chart "$2" "$3"
    ;;
classify-dev)
    [[ $# -eq 2 ]] || usage
    classify_dev "$2"
    ;;
require-prerelease)
    [[ $# -eq 2 ]] || usage
    validate "$2"
    is_prerelease "$2" || die "\"$2\" is a stable release tag; this needs a prerelease tag (vX.Y.Z-beta.N, vX.Y.Z-rcN)"
    ;;
*)
    usage
    ;;
esac
