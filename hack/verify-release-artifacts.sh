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

# verify-release-artifacts.sh [--dev] DIR
#
# Checks a directory of release files before (or after) publication:
#
#   - only regular files, no subdirectories or hidden files;
#   - the attribution files THIRD_PARTY_NOTICES, third-party-components.json
#     and LICENSE are present;
#   - every Helm chart archive (*.tgz) holds <chart>/Chart.yaml and a
#     non-empty <chart>/LICENSE;
#   - checksums.txt is well formed: "<sha256>  <file name>" lines, names
#     without paths, no duplicates, no entry for checksums.txt itself or its
#     bundle;
#   - checksums.txt lists every file and nothing else, and every checksum
#     matches (sha256sum --check --strict, nothing ignored);
#   - no development-only artefact is present: the static qemu-img and
#     Cloud Hypervisor builds, the per-host agent and its helpers (see
#     internal/devgate/launcher_release_test.go for the build-side guard);
#   - with CHECK_BINARIES=1 (the default when the go command is available),
#     every Go binary is covered by third-party-components.json
#     (hack/third-party-notices check-binary).
#
# With --dev, DIR holds the development-preview files of a prerelease instead
# (the files of .github/workflows/release-dev.yml). They are checked against
# checksums-dev.txt as above, and:
#   - the files are exactly the development set: the five programs, the host
#     bundle as a tarball and as a system extension image, one SBOM for each of
#     those, the attribution files, BUILD-INFO-dev.txt and checksums-dev.txt;
#     only the signature bundle and the provenance may be missing (they are
#     made later). Every name says "dev", so none can be a release file's;
#   - the host bundle is the form without the upstream Cloud Hypervisor files:
#     whether the project redistributes those is not decided;
#   - every SBOM is an SPDX document that names its file's SHA-256;
#   - BUILD-INFO-dev.txt says the files are not for production use, and records
#     the version in the host bundle's name and a tree without changes;
#   - no qemu-img, by file name or by its version banner, is in any file or
#     inside the host bundle. unsquashfs is required to look inside the image;
#   - no file, here or inside the host bundle, has a usual name or place of the
#     upstream Cloud Hypervisor binary or firmware, or the pinned SHA-256 of
#     either (hack/third-party-notices/host-components.json). A changed copy
#     under another name is not found here;
#   - the Go binaries are checked against third-party-components-dev.json.
# hack/verify-host-bundle.sh checks the content of the host bundle in full.
#
# Exit status: 0 when every check passes, 1 otherwise, 2 on a usage error.

set -euo pipefail

dev=false
if [[ "${1:-}" == --dev ]]; then
    dev=true
    shift
fi
if [[ $# -ne 1 || ! -d "$1" ]]; then
    echo "usage: $0 [--dev] DIR" >&2
    exit 2
fi
dir="$(cd "$1" && pwd)"
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
export LC_ALL=C

sums=checksums.txt
inventory=third-party-components.json
# Files that no checksum line covers: the list itself and what signs it.
unlisted=(checksums.txt checksums.txt.bundle)
if [[ "${dev}" == true ]]; then
    sums=checksums-dev.txt
    inventory=third-party-components-dev.json
    unlisted=(checksums-dev.txt checksums-dev.txt.bundle provenance-dev.sigstore.json)
fi
is_unlisted() { [[ " ${unlisted[*]} " == *" $1 "* ]]; }

errors=0
fail() {
    echo "FAIL $*" >&2
    errors=$((errors + 1))
}

shopt -s nullglob dotglob
names=()
for path in "${dir}"/*; do
    name="${path##*/}"
    if [[ "${name}" == .* ]]; then
        fail "hidden file ${name}"
    elif [[ -L "${path}" || ! -f "${path}" ]]; then
        fail "${name} is not a regular file"
    else
        names+=("${name}")
    fi
done
shopt -u dotglob

# check_release: the file names of a release.
check_release() {
    # Development-only programs; release builds never produce them.
    dev_only_re='^(qemu-img|cloud-hypervisor|vrtg-agent|vrtg-helper|vrtg-launcher|vrtg-authority-signer)([.-]|$)'
    for name in "${names[@]}"; do
        if [[ "${name}" =~ ${dev_only_re} ]]; then
            fail "${name} is a development-only artefact and must not be released"
        fi
    done

    for required in THIRD_PARTY_NOTICES third-party-components.json LICENSE checksums.txt; do
        [[ -f "${dir}/${required}" ]] || fail "missing ${required}"
    done
}

# check_dev: the files of a development preview.
DEV_PROGRAMS=(manager provider-cloudhypervisor vrtg vrtg-agent vrtg-authority-signer)
# What qemu-img prints with --version; internal/agent/hostbundle looks for the
# same texts.
QEMU_BANNER=(-e 'qemu-img version ' -e 'Fabrice Bellard and the QEMU Project developers')

check_dev() {
    local name p version='' required=() optional=("${unlisted[@]:1}") artefacts=()
    local bundle_re='^virtrigaud-host-dev-(v[0-9]+\.[0-9]+\.[0-9]+-[0-9A-Za-z.]+)-linux-amd64-without-upstream\.tar\.gz$'
    for name in "${names[@]}"; do
        [[ "${name}" =~ ${bundle_re} ]] || continue
        [[ -z "${version}" ]] || fail "more than one host bundle"
        version="${BASH_REMATCH[1]}"
    done
    [[ -n "${version}" ]] ||
        fail "no host bundle virtrigaud-host-dev-<version>-linux-amd64-without-upstream.tar.gz"
    for p in "${DEV_PROGRAMS[@]}"; do
        artefacts+=("${p}-dev-linux-amd64")
    done
    artefacts+=("virtrigaud-host-dev-${version}-linux-amd64-without-upstream.tar.gz"
        "virtrigaud-host-dev-${version}-x86-64-without-upstream.raw")
    required=("${artefacts[@]}" THIRD_PARTY_NOTICES-dev third-party-components-dev.json LICENSE-dev
        BUILD-INFO-dev.txt checksums-dev.txt)
    for p in "${artefacts[@]}"; do
        required+=("sbom-dev-${p}.spdx.json")
    done
    for name in "${required[@]}"; do
        if [[ ! -f "${dir}/${name}" ]]; then
            fail "missing ${name}"
        elif [[ ! -s "${dir}/${name}" ]]; then
            fail "${name} is empty"
        fi
    done
    for name in "${names[@]}"; do
        [[ " ${required[*]} ${optional[*]} " == *" ${name} "* ]] ||
            fail "${name} is not a file of the development preview"
    done

    for p in "${artefacts[@]}"; do
        [[ -f "${dir}/${p}" && -f "${dir}/sbom-dev-${p}.spdx.json" ]] || continue
        jq -e --arg sha "$(sha256sum "${dir}/${p}" | cut -d' ' -f1)" '
            (.spdxVersion | startswith("SPDX-")) and
            any(.packages[].checksums[]?; .algorithm == "SHA256" and .checksumValue == $sha)
        ' "${dir}/sbom-dev-${p}.spdx.json" >/dev/null 2>&1 ||
            fail "sbom-dev-${p}.spdx.json is not an SPDX document that names the SHA-256 of ${p}"
    done

    if [[ -f "${dir}/BUILD-INFO-dev.txt" ]]; then
        for p in 'NOT FOR PRODUCTION USE\..*' "version: ${version//./\\.}\\+dev" 'dirty: false'; do
            grep -q -x -E -- "${p}" "${dir}/BUILD-INFO-dev.txt" ||
                fail "BUILD-INFO-dev.txt has no line \"${p}\""
        done
    fi
    unpack_bundles "${version}"
    check_no_qemu_img
    check_no_upstream
}

# unpack_bundles VERSION: unpack both forms of the host bundle below
# ${tmp}/bundle.
unpack_bundles() {
    local tree="${tmp}/bundle"
    local tarball="${dir}/virtrigaud-host-dev-$1-linux-amd64-without-upstream.tar.gz"
    local image="${dir}/virtrigaud-host-dev-$1-x86-64-without-upstream.raw"
    mkdir -p "${tree}/tarball"
    if [[ -f "${tarball}" ]]; then
        tar -xzf "${tarball}" --no-same-owner --no-same-permissions -C "${tree}/tarball" 2>/dev/null ||
            fail "${tarball##*/} cannot be read"
    fi
    if [[ -f "${image}" ]]; then
        if ! command -v unsquashfs >/dev/null; then
            fail "unsquashfs is required to look inside ${image##*/} (Debian and Ubuntu: the squashfs-tools package)"
        else
            unsquashfs -quiet -no-progress -no-xattrs -dest "${tree}/image" "${image}" >/dev/null 2>&1 ||
                fail "${image##*/} cannot be read"
        fi
    fi
}

# check_no_qemu_img: no file, and nothing inside the host bundle, is a
# qemu-img, by name or by content.
check_no_qemu_img() {
    local tree="${tmp}/bundle" hits
    # The program may be mode 0711, which its owner can still read.
    hits="$(find "${dir}" "${tree}" -iname '*qemu-img*' -printf '%P\n')" || fail "cannot list the files"
    [[ -z "${hits}" ]] || fail "qemu-img is in the development preview: ${hits//$'\n'/ }"
    local rc=0
    hits="$(grep -r -l -a -F "${QEMU_BANNER[@]}" -- "${dir}" "${tree}")" || rc=$?
    case "${rc}" in
    0) fail "qemu-img's version banner is in: ${hits//$'\n'/ }" ;;
    1) ;;
    *) fail "cannot search every file for qemu-img" ;;
    esac
}

# check_no_upstream: no file, here or inside the host bundle, has a usual name
# or place, or the pinned digest, of an upstream file. UPSTREAM_PINS names another
# record of the pins, for the tests.
check_no_upstream() {
    local record="${UPSTREAM_PINS:-${root}/hack/third-party-notices/host-components.json}" pins hits
    pins="$(jq -er '[.components[] | select(.name | IN("cloud-hypervisor", "cloud-hypervisor-firmware")) | .sha256]
        | if length == 2 and all(.[]; test("^[0-9a-f]{64}$")) then .[] else empty end' "${record}")" || {
        fail "cannot read the pins of the upstream Cloud Hypervisor files"
        return
    }
    hits="$(find "${dir}" "${tmp}/bundle" \( -path '*/usr/lib/virtrigaud/runtimes' -o -iname cloud-hypervisor \
        -o -iname 'cloud-hypervisor-static*' -o -iname '*.fd' \) -printf '%P\n')" || fail "cannot list the files"
    hits+="$(find "${dir}" "${tmp}/bundle" -type f -exec sha256sum -- {} + | grep -F -- "${pins}" || true)"
    [[ -z "${hits}" ]] || fail "an upstream Cloud Hypervisor file is in the development preview: ${hits//$'\n'/ }"
}

if [[ "${dev}" == true ]]; then
    tmp="$(mktemp -d)"
    trap 'chmod -R u+rwX "${tmp}" 2>/dev/null; rm -rf "${tmp}"' EXIT
    check_dev
else
    check_release
fi

# Helm chart archives (helm package output, <chart>-<version>.tgz) must carry
# the chart's LICENSE next to its Chart.yaml (hack/verify-chart-licenses.sh
# keeps the chart sources in line).
for name in "${names[@]}"; do
    [[ "${name}" == *.tgz ]] || continue
    if ! entries="$(tar -tzf "${dir}/${name}" 2>/dev/null)"; then
        fail "${name} is not a gzip-compressed tar archive"
        continue
    fi
    chart_yaml="$(grep -E '^[^/]+/Chart\.yaml$' <<<"${entries}" | head -n 1 || true)"
    if [[ -z "${chart_yaml}" ]]; then
        fail "${name} has no <chart>/Chart.yaml"
        continue
    fi
    chart_dir="${chart_yaml%/Chart.yaml}"
    if ! grep -qxF "${chart_dir}/LICENSE" <<<"${entries}" ||
        [[ -z "$(tar -xzOf "${dir}/${name}" "${chart_dir}/LICENSE" 2>/dev/null)" ]]; then
        fail "${name} has no licence text (${chart_dir}/LICENSE missing or empty)"
    fi
done

manifest="${dir}/${sums}"
if [[ -f "${manifest}" ]]; then
    declare -A listed=()
    line_no=0
    while IFS= read -r line || [[ -n "${line}" ]]; do
        line_no=$((line_no + 1))
        if [[ ! "${line}" =~ ^[0-9a-f]{64}\ \ ([^/[:space:]\\]+)$ ]]; then
            fail "${sums} line ${line_no} is malformed: ${line}"
            continue
        fi
        name="${BASH_REMATCH[1]}"
        ! is_unlisted "${name}" || fail "${sums} lists ${name}"
        if [[ -n "${listed[${name}]:-}" ]]; then
            fail "${sums} lists ${name} twice"
        fi
        listed[${name}]=1
        [[ -f "${dir}/${name}" ]] || fail "${sums} lists ${name}, which is not in the release"
    done < "${manifest}"
    [[ ${line_no} -gt 0 ]] || fail "${sums} is empty"
    for name in "${names[@]}"; do
        ! is_unlisted "${name}" || continue
        [[ -n "${listed[${name}]:-}" ]] || fail "${name} has no entry in ${sums}"
    done
    if ! (cd "${dir}" && sha256sum --check --strict --quiet "${sums}"); then
        fail "a checksum does not match"
    fi
fi

check_binaries="${CHECK_BINARIES:-}"
if [[ -z "${check_binaries}" ]]; then
    if command -v go >/dev/null; then check_binaries=1; else check_binaries=0; fi
fi
if [[ "${check_binaries}" == 1 && -f "${dir}/${inventory}" ]]; then
    bins=()
    for name in "${names[@]}"; do
        # go version prints "<file>: go1.x" for a Go binary; it also exits 0
        # for other files, so the output is what counts.
        if go version "${dir}/${name}" 2>/dev/null | grep -q ': go[0-9]'; then
            bins+=("${dir}/${name}")
        fi
    done
    if [[ ${#bins[@]} -gt 0 ]]; then
        if ! (cd "${root}" && go run ./hack/third-party-notices check-binary \
                -inventory "${dir}/${inventory}" "${bins[@]}" >/dev/null); then
            fail "a Go binary contains a module that is not attributed"
        else
            echo "ok   ${#bins[@]} Go binaries are covered by ${inventory}"
        fi
    fi
fi

if [[ ${errors} -gt 0 ]]; then
    echo "${errors} problem(s) in ${dir}" >&2
    exit 1
fi
kind="Release"
[[ "${dev}" == false ]] || kind="Development-preview"
echo "${kind} files in ${dir} verified (${#names[@]} files)."
