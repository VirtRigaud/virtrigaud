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

# release-dev-assets.sh: check the GitHub release a development preview is
# attached to, before and after its files are uploaded
# (.github/workflows/release-dev.yml). It reads files only: the workflow
# fetches them from the GitHub API, and this script needs no token.
#
#   hack/release-dev-assets.sh release TAG RELEASE_JSON LATEST_JSON ASSETS_JSON
#       RELEASE_JSON is the release of TAG, LATEST_JSON the repository's latest
#       release and ASSETS_JSON the asset list of TAG's release, as
#       `gh api --paginate --slurp` writes it. TAG's release must be published, a
#       prerelease, not immutable, and not the latest one; it must have a
#       checksums.txt and no development file.
#   hack/release-dev-assets.sh before TAG SNAPSHOT FILES
#       SNAPSHOT is a directory with release.json, latest.json, assets.json (as
#       above) and the release's checksums.txt; FILES holds the files to upload. As release,
#       and: FILES is exactly what checksums-dev.txt lists and matches it, with
#       the signature bundle and the provenance; no name of FILES is an asset
#       already or is listed in checksums.txt; checksums.txt is the release's asset.
#   hack/release-dev-assets.sh after TAG BEFORE AFTER FILES
#       BEFORE and AFTER are two such snapshots. The release and the latest
#       release did not change, and neither did any earlier asset (same id,
#       size, digest and time); the new assets are exactly FILES, with their
#       SHA-256; no asset is in both checksums lists, and every new one is
#       covered by checksums-dev.txt or signs it.
#
# Exit status: 0 when every check passes, 1 otherwise, 2 on a usage error.
set -euo pipefail
export LC_ALL=C

# What signs checksums-dev.txt, and itself: no checksum line covers them.
SIGNING=(checksums-dev.txt checksums-dev.txt.bundle provenance-dev.sigstore.json)

die() {
    echo "release-dev-assets: $*" >&2
    exit 1
}

usage() {
    sed -n '/^#   hack\/release-dev-assets.sh release/,/^# Exit status/p' "$0" | sed 's/^# \{0,1\}//' >&2
    exit 2
}

# names LIST: the file names a checksum list names; it must be well formed.
names() {
    if grep -q -v -E '^[0-9a-f]{64}  [^/[:space:]\\]+$' "$1"; then
        die "${1##*/} has a malformed line"
    fi
    cut -c67- "$1" | sort
}

# check_release TAG RELEASE LATEST
check_release() {
    jq -e --arg tag "$1" '.tag_name == $tag and .draft == false and (.published_at != null)' "$2" >/dev/null ||
        die "$1 has no published GitHub release"
    jq -e '.prerelease == true' "$2" >/dev/null || die "the GitHub release of $1 is not a prerelease"
    jq -e '.immutable != true' "$2" >/dev/null || die "the GitHub release of $1 is immutable; it takes no more files"
    jq -e '(.id | type) == "number" and (.tag_name | type) == "string"' "$3" >/dev/null ||
        die "the latest GitHub release cannot be read"
    jq -e --slurpfile rel "$2" --arg tag "$1" '.id != $rel[0].id and .tag_name != $tag' "$3" >/dev/null ||
        die "the GitHub release of $1 is the latest one"
}

# assets ASSETS_JSON: the asset list, flattened from its pages, by name.
assets() {
    jq -e -S 'if type == "array" and all(.[]; type == "array") then add // [] else error("not pages") end
        | sort_by(.name) | map({id, name, size, digest, state, label: .label, content_type, created_at, updated_at})' \
        "$1" || die "$1 is not a list of asset pages"
}

# check_assets TAG: the assets in ${tmp}/assets have a checksums.txt, so the
# release is complete, and no development file.
check_assets() {
    local there
    jq -e 'map(select(.name == "checksums.txt")) | length == 1' "${tmp}/assets" >/dev/null ||
        die "the release of $1 has no checksums.txt; is it complete?"
    there="$(jq -r '.[].name | select(test("-dev([.-]|$)"))' "${tmp}/assets")"
    [[ -z "${there}" ]] || die "$1 already has development files: ${there//$'\n'/ }"
}

# check_files FILES: a flat directory with exactly the files checksums-dev.txt
# lists, matching it, and SIGNING.
check_files() {
    local f
    [[ -d "$1" ]] || die "$1 is not a directory"
    for f in "${SIGNING[@]}"; do
        [[ -s "$1/${f}" ]] || die "$1 has no ${f}"
    done
    [[ -z "$(find "$1" -mindepth 1 ! -type f)" ]] || die "$1 holds something other than files"
    (cd "$1" && sha256sum --check --strict --quiet checksums-dev.txt) || die "$1 does not match its checksums-dev.txt"
    names "$1/checksums-dev.txt" >"${tmp}/dev-listed"
    { cat "${tmp}/dev-listed" && printf '%s\n' "${SIGNING[@]}"; } | sort >"${tmp}/want"
    ls -A "$1" | sort >"${tmp}/have"
    diff "${tmp}/want" "${tmp}/have" >&2 || die "$1 is not exactly what checksums-dev.txt lists and what signs it"
}

# check_disjoint SNAPSHOT: no name of the files to upload is in the release's
# checksums.txt.
check_disjoint() {
    local both
    names "$1/checksums.txt" >"${tmp}/release-listed"
    both="$(comm -12 "${tmp}/release-listed" "${tmp}/want")"
    [[ -z "${both}" ]] || die "in both checksums.txt and the development files: ${both//$'\n'/ }"
}

before() {
    local tag="$1" snap="$2" files="$3" there
    check_release "${tag}" "${snap}/release.json" "${snap}/latest.json"
    check_files "${files}"
    [[ -s "${snap}/checksums.txt" ]] || die "the release of ${tag} has no checksums.txt"
    check_disjoint "${snap}"
    assets "${snap}/assets.json" >"${tmp}/assets"
    jq -r '.[].name' "${tmp}/assets" | sort >"${tmp}/names"
    there="$(comm -12 "${tmp}/names" "${tmp}/want")"
    [[ -z "${there}" ]] || die "already an asset of ${tag}: ${there//$'\n'/ }; no asset is ever replaced"
    check_assets "${tag}"
    jq -e --arg d "sha256:$(sha256sum "${snap}/checksums.txt" | cut -d' ' -f1)" \
        'any(.[]; .name == "checksums.txt" and .digest == $d)' "${tmp}/assets" >/dev/null ||
        die "the checksums.txt read is not the asset of ${tag}"
}

after() {
    local tag="$1" old="$2" new="$3" files="$4" keep f
    before "${tag}" "${old}" "${files}"
    check_release "${tag}" "${new}/release.json" "${new}/latest.json"
    # Everything a release edit could change; an upload changes the asset list
    # (checked below) and may change updated_at.
    keep='del(.assets, .updated_at, .reactions, .mentions_count) | del(.author)'
    diff <(jq -S "${keep}" "${old}/release.json") <(jq -S "${keep}" "${new}/release.json") >&2 ||
        die "the GitHub release of ${tag} changed"
    [[ "$(jq .id "${old}/latest.json")" == "$(jq .id "${new}/latest.json")" ]] ||
        die "the latest GitHub release changed"
    cmp -s "${old}/checksums.txt" "${new}/checksums.txt" || die "checksums.txt changed"
    assets "${new}/assets.json" >"${tmp}/assets-new"
    jq --slurpfile old "${tmp}/assets" '($old[0] | map(.name)) as $n | map(select(.name | IN($n[])))' \
        "${tmp}/assets-new" >"${tmp}/kept"
    diff "${tmp}/assets" <(jq -S . "${tmp}/kept") >&2 || die "an earlier asset of ${tag} was changed or removed"
    jq -r --slurpfile old "${tmp}/assets" '($old[0] | map(.name)) as $n | .[] | select(.name | IN($n[]) | not) | .name' \
        "${tmp}/assets-new" | sort >"${tmp}/added"
    diff "${tmp}/want" "${tmp}/added" >&2 || die "the files added to ${tag} are not exactly the development files"
    while IFS= read -r f; do
        jq -e --arg n "${f}" --arg d "sha256:$(sha256sum "${files}/${f}" | cut -d' ' -f1)" \
            'any(.[]; .name == $n and .digest == $d and .state == "uploaded")' "${tmp}/assets-new" >/dev/null ||
            die "${f} was not uploaded with its content"
    done <"${tmp}/want"
}

tmp="$(mktemp -d)"
trap 'rm -rf "${tmp}"' EXIT
case "${1:-}" in
release)
    [[ $# -eq 5 ]] || usage
    check_release "$2" "$3" "$4"
    assets "$5" >"${tmp}/assets"
    check_assets "$2"
    echo "release-dev-assets: the release of $2 is a complete, published prerelease, not the latest release, and has no development file"
    ;;
before)
    [[ $# -eq 4 ]] || usage
    before "$2" "$3" "$4"
    echo "release-dev-assets: $(wc -l <"${tmp}/want") files to add to $2; none is there yet"
    ;;
after)
    [[ $# -eq 5 ]] || usage
    after "$2" "$3" "$4" "$5"
    echo "release-dev-assets: $(wc -l <"${tmp}/want") files added to $2; nothing else changed"
    ;;
*) usage ;;
esac
