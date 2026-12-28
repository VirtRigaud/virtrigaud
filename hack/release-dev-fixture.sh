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

# release-dev-fixture.sh DIR VERSION: write a small, fake development-preview
# file set into the new or empty directory DIR, for the tests and the
# rehearsal of the scripts that check one (hack/verify-release-artifacts.sh
# --dev, hack/release-dev-assets.sh). The programs are text; nothing in it can
# run. Needs jq and mksquashfs.
#
# FIXTURE_EXTRA=PATH=CONTENT adds a file to the host bundle, and
# FIXTURE_EXTRA_IN says to which form of it: tarball, image or both (default).
set -euo pipefail

if [[ $# -ne 2 || -z "$1" || -z "$2" ]]; then
    echo "usage: $0 DIR VERSION" >&2
    exit 2
fi
here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
dir="$1" version="$2"
mkdir -p "${dir}"
if [[ -n "$(ls -A "${dir}")" ]]; then
    echo "$0: ${dir} is not empty" >&2
    exit 1
fi
bundle="virtrigaud-host-dev-${version}"
work="$(mktemp -d)"
trap 'rm -rf "${work:?}"' EXIT

for form in tarball image; do
    mkdir -p "${work}/${form}/usr/lib/virtrigaud"
    printf 'fake launcher\n' >"${work}/${form}/usr/lib/virtrigaud/vrtg-launcher"
    if [[ -n "${FIXTURE_EXTRA:-}" && "${FIXTURE_EXTRA_IN:-both}" =~ ^(both|${form})$ ]]; then
        mkdir -p "$(dirname "${work}/${form}/${FIXTURE_EXTRA%%=*}")"
        printf '%s\n' "${FIXTURE_EXTRA#*=}" >"${work}/${form}/${FIXTURE_EXTRA%%=*}"
    fi
done
tar -czf "${dir}/${bundle}-linux-amd64-without-upstream.tar.gz" -C "${work}/tarball" usr
mksquashfs "${work}/image" "${dir}/${bundle}-x86-64-without-upstream.raw" \
    -quiet -no-progress -no-xattrs >/dev/null

for p in manager provider-cloudhypervisor vrtg vrtg-agent vrtg-authority-signer; do
    printf 'fake %s\n' "${p}" >"${dir}/${p}-dev-linux-amd64"
done
for f in "${dir}"/*; do
    jq -n --arg n "${f##*/}" --arg s "$(sha256sum "${f}" | cut -d' ' -f1)" \
        '{spdxVersion: "SPDX-2.3", packages: [{name: $n, checksums: [{algorithm: "SHA256", checksumValue: $s}]}]}' \
        >"${dir}/sbom-dev-${f##*/}.spdx.json"
done
printf 'notices\n' >"${dir}/THIRD_PARTY_NOTICES-dev"
printf '{"schema":1}\n' >"${dir}/third-party-components-dev.json"
printf 'licence\n' >"${dir}/LICENSE-dev"
{
    echo "NOT FOR PRODUCTION USE. Fake files."
    echo "version: ${version}+dev"
    echo "dirty: false"
} >"${dir}/BUILD-INFO-dev.txt"
bash "${here}/release-checksums.sh" --dev "${dir}" >/dev/null
