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

# release-rehearsal.sh [OUTDIR]
#
# Assembles the standalone release files locally the way the release
# workflow does, and checks them. Nothing is published, pushed or tagged,
# and no release credential is used.
#
#   1. builds vrtg, vcts, virtrigaud-loadgen and vrtg-provider for every
#      release platform with the release flags (version "rehearsal");
#   2. checks each binary against its third-party attribution;
#   3. packages the Helm chart (when helm is installed);
#   4. generates THIRD_PARTY_NOTICES, third-party-components.json and LICENSE;
#   5. writes checksums.txt and runs verify-release-artifacts.sh;
#   6. signs checksums.txt with a throwaway cosign key, without the
#      transparency log, and verifies the bundle (when cosign is installed);
#   7. checks that tampering is detected: a modified binary fails the
#      release check, a modified checksums.txt fails signature verification.
#
# Container images are not built: image contents are checked in the release
# workflow (verify-images job). Keyless signing with the release workflow's
# identity can only be exercised by an authorised release run.

set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
out="${1:-$(mktemp -d)}"
mkdir -p "${out}"
out="$(cd "${out}" && pwd)"
files="${out}/release-files"
rm -rf "${files}" "${out}/build" "${out}/third-party" "${out}/third-party-cli" "${out}/cosign"
mkdir -p "${files}" "${out}/build"
cd "${root}"

step() { echo; echo "==> $*"; }

host="$(go env GOOS)/$(go env GOARCH)"
if [[ "${host}" != linux/amd64 ]]; then
    echo "note: the release builds on linux/amd64; on ${host} the cgo setting of the native build differs" >&2
fi

step "Building CLI tools (release flags)"
for platform in linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64; do
    os="${platform%/*}"
    arch="${platform#*/}"
    ext=""
    [[ "${os}" == windows ]] && ext=".exe"
    for tool in vrtg vcts virtrigaud-loadgen vrtg-provider; do
        GOOS="${os}" GOARCH="${arch}" go build \
            -ldflags="-s -w -X 'main.version=rehearsal'" \
            -o "${out}/build/${tool}-${os}-${arch}${ext}" "./cmd/${tool}"
    done
    echo "built ${platform}"
done

step "Checking each binary against its attribution"
for bin in "${out}"/build/*; do
    go run ./hack/third-party-notices generate -component cli -binary "${bin}" -o "${out}/third-party-cli" >/dev/null
done
echo "ok   $(ls "${out}/build" | wc -l) binaries"
cp "${out}"/build/* "${files}/"

if command -v helm >/dev/null; then
    step "Packaging the Helm chart"
    helm package charts/virtrigaud --destination "${files}" >/dev/null
    ls "${files}"/*.tgz
else
    echo "helm not installed: chart not packaged"
fi

step "Generating third-party attribution"
go run ./hack/third-party-notices generate -o "${out}/third-party" -aggregate release
cp "${out}/third-party/release/THIRD_PARTY_NOTICES" \
    "${out}/third-party/release/third-party-components.json" \
    "${out}/third-party/release/LICENSE" "${files}/"

step "Writing and verifying checksums"
bash hack/release-checksums.sh "${files}"
bash hack/verify-release-artifacts.sh "${files}"

if command -v cosign >/dev/null; then
    step "Signing checksums.txt with a throwaway key (no transparency log)"
    mkdir -p "${out}/cosign"
    (cd "${out}/cosign" && COSIGN_PASSWORD="" cosign generate-key-pair >/dev/null 2>&1)
    COSIGN_PASSWORD="" cosign sign-blob --yes --key "${out}/cosign/cosign.key" --tlog-upload=false \
        --bundle "${files}/checksums.txt.bundle" "${files}/checksums.txt" >/dev/null 2>&1
    cosign verify-blob --key "${out}/cosign/cosign.pub" --insecure-ignore-tlog=true \
        --bundle "${files}/checksums.txt.bundle" "${files}/checksums.txt"
    bash hack/verify-release-artifacts.sh "${files}" >/dev/null
    echo "ok   bundle verifies and the release check accepts it"

    step "Tampered checksums.txt must fail signature verification"
    cp "${files}/checksums.txt" "${out}/checksums.orig"
    printf '%064d  extra\n' 0 >> "${files}/checksums.txt"
    if cosign verify-blob --key "${out}/cosign/cosign.pub" --insecure-ignore-tlog=true \
            --bundle "${files}/checksums.txt.bundle" "${files}/checksums.txt" >/dev/null 2>&1; then
        echo "FAIL a modified checksums.txt verified" >&2
        exit 1
    fi
    mv "${out}/checksums.orig" "${files}/checksums.txt"
    echo "ok   rejected"
else
    echo "cosign not installed: signing not rehearsed"
fi

step "Tampered binary must fail the release check"
victim="${files}/vrtg-linux-amd64"
cp "${victim}" "${out}/victim.orig"
printf 'x' >> "${victim}"
if bash hack/verify-release-artifacts.sh "${files}" >/dev/null 2>&1; then
    echo "FAIL a modified binary passed the release check" >&2
    exit 1
fi
mv "${out}/victim.orig" "${victim}"
echo "ok   rejected"

step "Rehearsal complete"
echo "Release files: ${files}"
echo "Not exercised here: image builds and their contents, keyless signing with the"
echo "release workflow identity, the transparency log, and publication."
