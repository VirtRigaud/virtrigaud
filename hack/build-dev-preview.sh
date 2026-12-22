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
#   hack/build-dev-preview.sh [--release-mode] VERSION OUTDIR
#       Build the programs below for linux/amd64 into OUTDIR (which must not
#       exist, or be empty), named <program>-dev-linux-amd64, with
#       checksums-dev.txt and BUILD-INFO-dev.txt. VERSION must be a
#       prerelease tag (vX.Y.Z-beta.N, vX.Y.Z-rcN); the programs report
#       VERSION+dev. With --release-mode a working tree with uncommitted or
#       untracked files is refused; without it the tree is only reported.
#   hack/build-dev-preview.sh --compare DIR_A DIR_B
#       Compare the checksums-dev.txt of two output directories (two builds of
#       the same commit, on different paths) and print the first program whose
#       digest differs. Exit 0 only when every digest is identical.
#   hack/build-dev-preview.sh --check-dir DIR
#       Check that DIR holds none of the programs the preview never ships.
#   hack/build-dev-preview.sh --list
#       Print the programs it builds and exit.
#
# The build is meant to be reproducible: the Go toolchain is pinned to the
# `go` line of go.mod (GOTOOLCHAIN=local, a different version is refused),
# GOFLAGS and the other environment that changes the output are cleared, and
# the programs are built with -trimpath -buildvcs=true, so the same commit
# gives the same bytes in any directory.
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
# Exit status: 0 on success, 1 on a refusal, a failed build or a difference,
# 2 on a usage error.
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
SUMS=checksums-dev.txt
INFO=BUILD-INFO-dev.txt

die() {
    echo "build-dev-preview: $*" >&2
    exit 1
}

usage() {
    sed -n '/^# Usage:/,/^# The build is meant/p' "$0" | sed '$d' | sed 's/^# \{0,1\}//' >&2
    exit 2
}

# check_never DIR: refuse a DIR that holds a program the preview never ships.
check_never() {
    local f name
    shopt -s nullglob
    for f in "$1"/*; do
        name="${f##*/}"
        [[ ! "${name}" =~ ${NEVER_RE} ]] || die "${name} must not be in the preview set"
    done
    shopt -u nullglob
}

# digest_of SUMFILE NAME: the SHA-256 recorded for NAME, empty when absent.
digest_of() {
    awk -v n="$2" '{ f = $2; sub(/^\*/, "", f); if (f == n) { print $1; exit } }' "$1"
}

# compare A B: identical digests in the checksums-dev.txt of both directories,
# programs first (in build order), then every other file.
compare() {
    local a="$1" b="$2" d name da db checked=0
    local names=() others=()
    for d in "${a}" "${b}"; do
        [[ -d "${d}" ]] || die "${d} is not a directory"
        [[ -f "${d}/${SUMS}" ]] || die "${d} has no ${SUMS}"
        check_never "${d}"
    done
    for name in "${PROGRAMS[@]}"; do
        names+=("${name}-dev-${GOOS_TARGET}-${GOARCH_TARGET}")
    done
    while IFS= read -r name; do
        [[ -n "${name}" ]] || continue
        # shellcheck disable=SC2076
        [[ " ${names[*]} " =~ " ${name} " ]] || others+=("${name}")
    done < <(cat "${a}/${SUMS}" "${b}/${SUMS}" | awk '{ f = $2; sub(/^\*/, "", f); print f }' | sort -u)
    names+=("${others[@]}")
    for name in "${names[@]}"; do
        da="$(digest_of "${a}/${SUMS}" "${name}")"
        db="$(digest_of "${b}/${SUMS}" "${name}")"
        [[ -n "${da}" || -n "${db}" ]] || continue
        if [[ "${da}" != "${db}" ]]; then
            {
                echo "build-dev-preview: first difference: ${name}"
                echo "  ${a}: ${da:-absent}"
                echo "  ${b}: ${db:-absent}"
            } >&2
            exit 1
        fi
        checked=$((checked + 1))
    done
    [[ "${checked}" -gt 0 ]] || die "no digest to compare"
    echo "build-dev-preview: ${checked} files, every digest identical"
}

RELEASE_MODE=false
case "${1:-}" in
--list)
    [[ $# -eq 1 ]] || usage
    for p in "${PROGRAMS[@]}"; do
        echo "${p}-dev-${GOOS_TARGET}-${GOARCH_TARGET}"
    done
    exit 0
    ;;
--compare)
    [[ $# -eq 3 ]] || usage
    compare "$2" "$3"
    exit 0
    ;;
--check-dir)
    [[ $# -eq 2 ]] || usage
    [[ -d "$2" ]] || die "$2 is not a directory"
    check_never "$2"
    exit 0
    ;;
--release-mode)
    RELEASE_MODE=true
    shift
    ;;
esac
[[ $# -eq 2 ]] || usage
VERSION="$1"
OUT="$2"

bash hack/release-tag.sh require-prerelease "${VERSION}" ||
    die "a preview is built for a prerelease version only"
if [[ -e "${OUT}" ]]; then
    [[ -d "${OUT}" ]] || die "${OUT} exists and is not a directory"
    [[ -z "$(ls -A "${OUT}")" ]] || die "${OUT} is not empty"
fi

# Pin the toolchain and clear everything in the environment that changes the
# output (flags, experiments, workspace, microarchitecture level), so two
# builds of one commit agree. -p below only sets the parallelism of the build
# and does not change a byte of the output.
export GOTOOLCHAIN=local GOFLAGS= GOWORK=off GOAMD64=v1 CGO_ENABLED=0
unset GOEXPERIMENT GOFIPS140 GODEBUG GOROOT
REQUIRED_GO="$(awk '$1 == "go" { print $2; exit }' go.mod)"
[[ -n "${REQUIRED_GO}" ]] || die "no go line in go.mod"
HAVE_GO="$(go env GOVERSION)" || die "cannot run go"
if [[ "${HAVE_GO}" != "go${REQUIRED_GO}" && "${HAVE_GO}" != "go${REQUIRED_GO}."* ]]; then
    die "the installed Go is ${HAVE_GO} but go.mod requires go${REQUIRED_GO}; install that toolchain (a different one changes the bytes)"
fi

COMMIT="$(git rev-parse HEAD)"
DIRTY=false
if [[ -n "$(git status --porcelain)" ]]; then
    DIRTY=true
    if [[ "${RELEASE_MODE}" == true ]]; then
        die "the working tree has uncommitted or untracked files; --release-mode needs a clean checkout"
    fi
    echo "build-dev-preview: warning: the working tree has uncommitted or untracked files; ${INFO} records it" >&2
fi
AT_TAG=false
if TAG_COMMIT="$(git rev-parse -q --verify "refs/tags/${VERSION}^{commit}" 2>/dev/null)" && [[ "${TAG_COMMIT}" == "${COMMIT}" ]]; then
    AT_TAG=true
else
    echo "build-dev-preview: warning: HEAD is not the commit of the tag ${VERSION}; ${INFO} records it" >&2
fi

mkdir -p "${OUT}"
OUT="$(cd "${OUT}" && pwd)"

LDFLAGS="-s -w -X 'github.com/projectbeskar/virtrigaud/internal/version.Version=${VERSION}+dev' -X 'github.com/projectbeskar/virtrigaud/internal/version.GitSHA=${COMMIT}' -X 'main.version=${VERSION}+dev'"

for p in "${PROGRAMS[@]}"; do
    bin="${OUT}/${p}-dev-${GOOS_TARGET}-${GOARCH_TARGET}"
    echo "build-dev-preview: ${p} -> ${bin##*/}"
    GOOS="${GOOS_TARGET}" GOARCH="${GOARCH_TARGET}" \
        go build -p "${BUILD_DEV_PARALLEL:-3}" -trimpath -buildvcs=true -tags "${TAG}" -ldflags "${LDFLAGS}" -o "${bin}" "./cmd/${p}"
    # Each program must be a development build, or it would refuse the
    # preview's features at start.
    go version -m "${bin}" | grep -q -E "^[[:space:]]+build[[:space:]]+-tags=(.*,)?${TAG}(,.*)?$" ||
        die "${bin##*/} is not a ${TAG} build"
    # -buildvcs=true must have stamped this commit. The Go toolchain stamps
    # nothing, without an error, in a linked git worktree; the binary would
    # then differ from one built in a clone.
    go version -m "${bin}" | grep -q -E "^[[:space:]]+build[[:space:]]+vcs.revision=${COMMIT}$" ||
        die "${bin##*/} carries no stamp of commit ${COMMIT}; build in a clone (git clone), not a linked git worktree"
done

check_never "${OUT}"

{
    echo "VirtRigaud ${VERSION} technology preview: development builds (${TAG} build tag)."
    echo "NOT FOR PRODUCTION USE. These are not release artefacts and are not published."
    echo "version: ${VERSION}+dev"
    echo "commit: ${COMMIT}"
    echo "at-tag: ${AT_TAG}"
    echo "dirty: ${DIRTY}"
    echo "release-mode: ${RELEASE_MODE}"
    echo "go: ${HAVE_GO} (go.mod: go ${REQUIRED_GO}; GOTOOLCHAIN=local)"
    echo "platform: ${GOOS_TARGET}/${GOARCH_TARGET} (GOAMD64=v1, CGO_ENABLED=0)"
    echo "build flags: -trimpath -buildvcs=true -tags ${TAG}; GOFLAGS, GOEXPERIMENT and GOWORK cleared"
    echo "not included: vrtg-helper, vrtg-launcher, cloud-hypervisor, firmware, qemu-img"
} > "${OUT}/${INFO}"

(
    cd "${OUT}"
    : > "${SUMS}"
    for f in *; do
        [[ "${f}" == "${SUMS}" ]] && continue
        sha256sum "${f}" >> "${SUMS}"
    done
    sha256sum --check --strict --quiet "${SUMS}"
)
echo "build-dev-preview: ${#PROGRAMS[@]} programs in ${OUT} (see ${INFO})"
