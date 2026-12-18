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

# Regression tests for hack/release-checksums.sh, hack/verify-release-
# artifacts.sh and the checksum verification commands documented for users
# in RELEASING.md. Fixtures are small synthetic files; Go binaries are not
# involved (CHECK_BINARIES=0).

set -euo pipefail

here="$(cd "$(dirname "$0")" && pwd)"
work="$(mktemp -d)"
trap 'rm -rf "${work}"' EXIT
export CHECK_BINARIES=0 LC_ALL=C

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

# release DIR: a release directory with the attribution files, two
# binaries for different platforms, a chart and checksums.txt.
release() {
    rm -rf "$1"
    mkdir -p "$1"
    printf 'notices\n' > "$1/THIRD_PARTY_NOTICES"
    printf '{"schema":1}\n' > "$1/third-party-components.json"
    printf 'licence\n' > "$1/LICENSE"
    printf 'linux binary\n' > "$1/vrtg-linux-amd64"
    printf 'windows binary\n' > "$1/vrtg-windows-amd64.exe"
    chart "$1/virtrigaud-0.0.0.tgz"
    bash "${here}/release-checksums.sh" "$1" >/dev/null
}

# chart TGZ [no-licence|empty-licence|no-chart-yaml]: a helm package style
# archive of chart "virtrigaud", with a LICENSE unless told otherwise.
chart() {
    local src="${work}/chart-src"
    rm -rf "${src}"
    mkdir -p "${src}/virtrigaud"
    [[ "${2:-}" == no-chart-yaml ]] || printf 'apiVersion: v2\nname: virtrigaud\nversion: 0.0.0\n' > "${src}/virtrigaud/Chart.yaml"
    case "${2:-}" in
        no-licence) ;;
        empty-licence) : > "${src}/virtrigaud/LICENSE" ;;
        *) printf 'licence\n' > "${src}/virtrigaud/LICENSE" ;;
    esac
    printf 'x: 1\n' > "${src}/virtrigaud/values.yaml"
    tar -czf "$1" -C "${src}" virtrigaud
}

verify() { bash "${here}/verify-release-artifacts.sh" "$1"; }

r="${work}/r"

release "${r}"
check 0 "complete release verifies" verify "${r}"
check 0 "checksums.txt is not listed in itself" bash -c "! grep -q 'checksums.txt' '${r}/checksums.txt'"
check 0 "entries are file names in byte order" bash -c "cut -c67- '${r}/checksums.txt' | sort -c && ! grep -q / '${r}/checksums.txt'"

release "${r}"
printf 'bundle\n' > "${r}/checksums.txt.bundle"
check 0 "the signature bundle is allowed and not listed" verify "${r}"

release "${r}"
printf 'tampered\n' >> "${r}/vrtg-linux-amd64"
check 1 "modified file" verify "${r}"

release "${r}"
printf 'late\n' > "${r}/stray.tmp"
check 1 "file without a checksum entry" verify "${r}"

release "${r}"
rm "${r}/virtrigaud-0.0.0.tgz"
check 1 "listed file missing from the release" verify "${r}"

release "${r}"
printf 'not a checksum line\n' >> "${r}/checksums.txt"
check 1 "malformed manifest line" verify "${r}"

release "${r}"
sed -i 's#  vrtg-linux-amd64$#  ./build/vrtg-linux-amd64#' "${r}/checksums.txt"
check 1 "build path instead of a file name" verify "${r}"

release "${r}"
dup="$(grep ' LICENSE$' "${r}/checksums.txt")"
printf '%s\n' "${dup}" >> "${r}/checksums.txt"
check 1 "duplicate entry" verify "${r}"

release "${r}"
printf '%064d  checksums.txt\n' 0 >> "${r}/checksums.txt"
check 1 "self-referential entry" verify "${r}"

release "${r}"
rm "${r}/THIRD_PARTY_NOTICES"
bash "${here}/release-checksums.sh" "${r}" >/dev/null
check 1 "missing attribution file" verify "${r}"

for dev in qemu-img vrtg-agent-linux-amd64 cloud-hypervisor; do
    release "${r}"
    printf 'dev\n' > "${r}/${dev}"
    bash "${here}/release-checksums.sh" "${r}" >/dev/null
    check 1 "development-only artefact ${dev}" verify "${r}"
done

for variant in no-licence empty-licence no-chart-yaml; do
    release "${r}"
    chart "${r}/virtrigaud-0.0.0.tgz" "${variant}"
    bash "${here}/release-checksums.sh" "${r}" >/dev/null
    check 1 "chart archive: ${variant}" verify "${r}"
done

release "${r}"
printf 'not an archive\n' > "${r}/virtrigaud-0.0.0.tgz"
bash "${here}/release-checksums.sh" "${r}" >/dev/null
check 1 "chart archive that is not a tar.gz" verify "${r}"

release "${r}"
mkdir "${r}/nested"
check 1 "subdirectory in the release" verify "${r}"
check 1 "release-checksums.sh refuses a subdirectory" bash "${here}/release-checksums.sh" "${r}"

mkdir -p "${work}/empty"
check 1 "release-checksums.sh refuses an empty directory" bash "${here}/release-checksums.sh" "${work}/empty"

if command -v go >/dev/null; then
    release "${r}"
    check 0 "non-binary files are not checked as Go binaries" env CHECK_BINARIES=1 bash "${here}/verify-release-artifacts.sh" "${r}"
fi

# The user-side commands documented in RELEASING.md.
release "${r}"
d="${work}/download"
rm -rf "${d}" && mkdir -p "${d}"
cp "${r}/checksums.txt" "${r}/vrtg-linux-amd64" "${d}/"
check 0 "user: downloaded file verifies with --ignore-missing" \
    bash -c "cd '${d}' && sha256sum --check --ignore-missing --strict checksums.txt"
check 0 "user: single file verifies against its own entry" \
    bash -c "cd '${d}' && grep '  vrtg-linux-amd64\$' checksums.txt | sha256sum --check --strict"
printf 'tampered\n' >> "${d}/vrtg-linux-amd64"
check 1 "user: modified download fails" \
    bash -c "cd '${d}' && sha256sum --check --ignore-missing --strict checksums.txt"
rm -f "${d}/vrtg-linux-amd64"
printf 'other\n' > "${d}/unlisted-tool"
check 1 "user: no relevant file verified fails" \
    bash -c "cd '${d}' && sha256sum --check --ignore-missing --strict checksums.txt"
check 1 "user: a file without an entry fails the single-file check" \
    bash -c "cd '${d}' && grep '  unlisted-tool\$' checksums.txt | sha256sum --check --strict"
printf 'garbage\n' > "${d}/checksums.txt"
check 1 "user: malformed manifest fails" \
    bash -c "cd '${d}' && sha256sum --check --ignore-missing --strict checksums.txt"

echo "${pass} passed, ${fail} failed"
[[ "${fail}" -eq 0 ]]
