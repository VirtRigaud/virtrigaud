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

# verify-release-artifacts.sh DIR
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
# Exit status: 0 when every check passes, 1 otherwise, 2 on a usage error.

set -euo pipefail

if [[ $# -ne 1 || ! -d "$1" ]]; then
    echo "usage: $0 DIR" >&2
    exit 2
fi
dir="$(cd "$1" && pwd)"
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
export LC_ALL=C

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

manifest="${dir}/checksums.txt"
if [[ -f "${manifest}" ]]; then
    declare -A listed=()
    line_no=0
    while IFS= read -r line || [[ -n "${line}" ]]; do
        line_no=$((line_no + 1))
        if [[ ! "${line}" =~ ^[0-9a-f]{64}\ \ ([^/[:space:]\\]+)$ ]]; then
            fail "checksums.txt line ${line_no} is malformed: ${line}"
            continue
        fi
        name="${BASH_REMATCH[1]}"
        case "${name}" in
            checksums.txt | checksums.txt.bundle) fail "checksums.txt lists ${name}" ;;
        esac
        if [[ -n "${listed[${name}]:-}" ]]; then
            fail "checksums.txt lists ${name} twice"
        fi
        listed[${name}]=1
        [[ -f "${dir}/${name}" ]] || fail "checksums.txt lists ${name}, which is not in the release"
    done < "${manifest}"
    [[ ${line_no} -gt 0 ]] || fail "checksums.txt is empty"
    for name in "${names[@]}"; do
        case "${name}" in
            checksums.txt | checksums.txt.bundle) continue ;;
        esac
        [[ -n "${listed[${name}]:-}" ]] || fail "${name} has no entry in checksums.txt"
    done
    if ! (cd "${dir}" && sha256sum --check --strict --quiet checksums.txt); then
        fail "a checksum does not match"
    fi
fi

check_binaries="${CHECK_BINARIES:-}"
if [[ -z "${check_binaries}" ]]; then
    if command -v go >/dev/null; then check_binaries=1; else check_binaries=0; fi
fi
if [[ "${check_binaries}" == 1 && -f "${dir}/third-party-components.json" ]]; then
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
                -inventory "${dir}/third-party-components.json" "${bins[@]}" >/dev/null); then
            fail "a Go binary contains a module that is not attributed"
        else
            echo "ok   ${#bins[@]} Go binaries are covered by third-party-components.json"
        fi
    fi
fi

if [[ ${errors} -gt 0 ]]; then
    echo "${errors} problem(s) in ${dir}" >&2
    exit 1
fi
echo "Release files in ${dir} verified (${#names[@]} files)."
