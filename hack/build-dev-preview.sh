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

# build-dev-preview.sh — build the development-build programs of a technology
# preview (the clustered Cloud Hypervisor Provider, the per-host agent and
# the development manager) from a prerelease's source, on your own machine.
#
# Usage:
#   hack/build-dev-preview.sh VERSION OUTDIR
#       Build the programs below for linux/amd64 into OUTDIR (which must not
#       exist, or be empty), named <program>-dev-linux-amd64, with
#       checksums-dev.txt and BUILD-INFO.txt. VERSION must be a prerelease
#       tag (vX.Y.Z-beta.N, vX.Y.Z-rcN); the programs report VERSION+dev.
#   hack/build-dev-preview.sh --list
#       Print the programs it builds and exit.
#
# These are development builds (the virtrigaud_dev build tag). They are not
# release artefacts: no release workflow, Dockerfile or make target builds
# them, nothing is published, and the release images and binaries of the same
# version stay release builds that refuse every development-only feature.
# The script names the build tag so that the Makefile and the workflows never
# do (internal/devgate.TestNoReleaseBuildUsesTheDevTag).
#
# Not built here: the per-host agent's privileged host helper
# (hack/helper-nocgo.sh build, which pins the digest of the launcher it is
# built with), the launcher (make build-launcher), the Cloud Hypervisor and
# firmware artefacts (hack/cloud-hypervisor-static.sh) and qemu-img. In
# particular no qemu-img is built or bundled: its redistribution needs a
# licence review first (docs/per-host-agent-development.md, "The static
# qemu-img and its profiles"). The script refuses to finish if OUTDIR holds
# any of those programs.
#
# Exit status: 0 on success, 1 on a refusal or a failed build, 2 on a usage
# error.
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "${REPO_ROOT}"

TAG=virtrigaud_dev
GOOS_TARGET=linux
GOARCH_TARGET=amd64
PROGRAMS=(manager provider-cloudhypervisor vrtg vrtg-agent vrtg-authority-signer)
# Programs that must never be in the preview set (hack/inspect-image.py
# DEV_ONLY_RE lists the same names for the release images).
NEVER_RE='^(qemu-img|cloud-hypervisor|vrtg-launcher|vrtg-helper)([.-]|$)'

die() {
    echo "build-dev-preview: $*" >&2
    exit 1
}

usage() {
    sed -n '/^# Usage:/,/^# These are/p' "$0" | sed '$d' | sed 's/^# \{0,1\}//' >&2
    exit 2
}

if [[ "${1:-}" == "--list" ]]; then
    [[ $# -eq 1 ]] || usage
    for p in "${PROGRAMS[@]}"; do
        echo "${p}-dev-${GOOS_TARGET}-${GOARCH_TARGET}"
    done
    exit 0
fi
[[ $# -eq 2 ]] || usage
VERSION="$1"
OUT="$2"

bash hack/release-tag.sh require-prerelease "${VERSION}" ||
    die "a preview is built for a prerelease version only"
if [[ -e "${OUT}" ]]; then
    [[ -d "${OUT}" ]] || die "${OUT} exists and is not a directory"
    [[ -z "$(ls -A "${OUT}")" ]] || die "${OUT} is not empty"
fi
mkdir -p "${OUT}"
OUT="$(cd "${OUT}" && pwd)"

COMMIT="$(git rev-parse HEAD)"
DIRTY=false
if [[ -n "$(git status --porcelain --untracked-files=no)" ]]; then
    DIRTY=true
    echo "build-dev-preview: warning: the working tree has uncommitted changes; BUILD-INFO.txt records it" >&2
fi
AT_TAG=false
if TAG_COMMIT="$(git rev-parse -q --verify "refs/tags/${VERSION}^{commit}" 2>/dev/null)" && [[ "${TAG_COMMIT}" == "${COMMIT}" ]]; then
    AT_TAG=true
else
    echo "build-dev-preview: warning: HEAD is not the commit of the tag ${VERSION}; BUILD-INFO.txt records it" >&2
fi

LDFLAGS="-s -w -X 'github.com/projectbeskar/virtrigaud/internal/version.Version=${VERSION}+dev' -X 'github.com/projectbeskar/virtrigaud/internal/version.GitSHA=${COMMIT}' -X 'main.version=${VERSION}+dev'"

for p in "${PROGRAMS[@]}"; do
    bin="${OUT}/${p}-dev-${GOOS_TARGET}-${GOARCH_TARGET}"
    echo "build-dev-preview: ${p} -> ${bin##*/}"
    CGO_ENABLED=0 GOOS="${GOOS_TARGET}" GOARCH="${GOARCH_TARGET}" \
        go build -trimpath -tags "${TAG}" -ldflags "${LDFLAGS}" -o "${bin}" "./cmd/${p}"
    # Each program must be a development build, or it would refuse the
    # preview's features at start.
    go version -m "${bin}" | grep -q -E "^[[:space:]]+build[[:space:]]+-tags=(.*,)?${TAG}(,.*)?$" ||
        die "${bin##*/} is not a ${TAG} build"
done

shopt -s nullglob
for f in "${OUT}"/*; do
    name="${f##*/}"
    [[ ! "${name}" =~ ${NEVER_RE} ]] || die "${name} must not be in the preview set"
done
shopt -u nullglob

{
    echo "VirtRigaud ${VERSION} technology preview: development builds (${TAG} build tag)."
    echo "NOT FOR PRODUCTION USE. These are not release artefacts and are not published."
    echo "version: ${VERSION}+dev"
    echo "commit: ${COMMIT}"
    echo "at-tag: ${AT_TAG}"
    echo "dirty: ${DIRTY}"
    echo "go: $(go env GOVERSION)"
    echo "platform: ${GOOS_TARGET}/${GOARCH_TARGET}"
    echo "not included: vrtg-helper, vrtg-launcher, cloud-hypervisor, firmware, qemu-img"
} > "${OUT}/BUILD-INFO.txt"

(
    cd "${OUT}"
    : > checksums-dev.txt
    for f in *; do
        [[ "${f}" == checksums-dev.txt ]] && continue
        sha256sum "${f}" >> checksums-dev.txt
    done
    sha256sum --check --strict --quiet checksums-dev.txt
)
echo "build-dev-preview: ${#PROGRAMS[@]} programs in ${OUT} (see BUILD-INFO.txt)"
