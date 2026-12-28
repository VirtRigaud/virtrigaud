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
#   hack/build-dev-preview.sh [--require-clean] VERSION OUTDIR
#       Build the programs below for linux/amd64 into OUTDIR (which must not
#       exist, or be empty), named <program>-dev-linux-amd64, with
#       checksums-dev.txt and BUILD-INFO-dev.txt. VERSION must be a
#       prerelease tag (vX.Y.Z-beta.N, vX.Y.Z-rcN); the programs report
#       VERSION+dev. With --require-clean a working tree with uncommitted or
#       untracked files, or with gitignored Go sources, is refused; without it
#       the tree is only reported. (The name is about the tree only: this
#       script is not a release build.)
#   hack/build-dev-preview.sh --compare DIR_A DIR_B
#       Compare two output directories (two builds of the same commit, on
#       different paths). Each must be flat, hold only regular files that
#       match its checksums-dev.txt, which must list exactly those files and
#       every program; the two must be different directories. Prints the
#       first program whose digest differs. Exit 0 only when every digest is
#       identical.
#   hack/build-dev-preview.sh --check-build VERSION COMMIT DIR
#       Check that DIR is a complete, unchanged output directory (as --compare
#       does) that records VERSION, COMMIT and a tree without changes.
#   hack/build-dev-preview.sh --check-dir DIR
#       Check that DIR holds none of the programs the preview never ships and
#       no subdirectory.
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
# them, this script publishes nothing, and the release images and binaries of
# the same version stay release builds that refuse every development-only
# feature. Only the development-artefact workflow
# (.github/workflows/release-dev.yml) may publish them, for a listed
# prerelease (hack/release-dev-artefacts.txt).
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

# check_never DIR: refuse a DIR that holds a program the preview never ships
# or a subdirectory (an output directory is flat, so nothing hides in one).
check_never() {
    local f name
    shopt -s nullglob dotglob
    for f in "$1"/*; do
        name="${f##*/}"
        [[ ! -d "${f}" || -L "${f}" ]] || die "${name} is a subdirectory of ${1}; an output directory is flat"
        [[ ! "${name}" =~ ${NEVER_RE} ]] || die "${name} must not be in the preview set"
    done
    shopt -u nullglob dotglob
}

# verify_dir DIR: DIR is a flat directory of regular files whose
# checksums-dev.txt is valid, lists exactly the files present (all but itself)
# and lists every program.
verify_dir() {
    local d="$1" f name listed present
    [[ -d "${d}" ]] || die "${d} is not a directory"
    [[ -f "${d}/${SUMS}" ]] || die "${d} has no ${SUMS}"
    check_never "${d}"
    shopt -s nullglob dotglob
    for f in "${d}"/*; do
        [[ ! -L "${f}" && -f "${f}" ]] || die "${f##*/} in ${d} is not a regular file"
    done
    shopt -u nullglob dotglob
    (cd "${d}" && sha256sum --check --strict --quiet "${SUMS}" >/dev/null 2>&1) ||
        die "${d}: the files do not match ${SUMS} (or it is malformed)"
    listed="$(awk '{ f = $2; sub(/^\*/, "", f); print f }' "${d}/${SUMS}" | sort)"
    present="$(cd "${d}" && ls -A | grep -v -x -F "${SUMS}" | sort || true)"
    [[ "${listed}" == "${present}" ]] ||
        die "${d}: the files present are not exactly the files ${SUMS} lists"
    for name in "${PROGRAMS[@]}"; do
        grep -q -x -F -- "${name}-dev-${GOOS_TARGET}-${GOARCH_TARGET}" <<<"${listed}" ||
            die "${d}: ${name}-dev-${GOOS_TARGET}-${GOARCH_TARGET} is missing"
    done
}

# digest_of SUMFILE NAME: the SHA-256 recorded for NAME, empty when absent.
digest_of() {
    awk -v n="$2" '{ f = $2; sub(/^\*/, "", f); if (f == n) { print $1; exit } }' "$1"
}

# compare A B: both directories are valid (verify_dir), distinct, and list the
# same digests, programs first (in build order), then every other file.
compare() {
    local a="$1" b="$2" d name da db checked=0
    local names=() others=()
    for d in "${a}" "${b}"; do
        verify_dir "${d}"
    done
    [[ "$(cd "${a}" && pwd -P)" != "$(cd "${b}" && pwd -P)" ]] ||
        die "${a} and ${b} are the same directory; compare two independent builds"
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

REQUIRE_CLEAN=false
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
--check-build)
    [[ $# -eq 4 ]] || usage
    verify_dir "$4"
    for want in "version=$2+dev" "commit=$3" "dirty=false"; do
        got="$(sed -n "s/^${want%%=*}: //p" "$4/${INFO}")"
        [[ "${got}" == "${want#*=}" ]] || die "$4: ${INFO} records ${want%%=*} '${got}', want '${want#*=}'"
    done
    exit 0
    ;;
--check-dir)
    [[ $# -eq 2 ]] || usage
    [[ -d "$2" ]] || die "$2 is not a directory"
    check_never "$2"
    exit 0
    ;;
--require-clean)
    REQUIRE_CLEAN=true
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
# GOENV=off ignores the file `go env -w` writes, which would otherwise
# supply the values cleared here.
export GOENV=off GOTOOLCHAIN=local GOFLAGS= GOWORK=off GOAMD64=v1 CGO_ENABLED=0
unset GOEXPERIMENT GOFIPS140 GODEBUG GOROOT
for v in GOFLAGS GOEXPERIMENT GOFIPS140; do
    val="$(go env "${v}")"
    [[ -z "${val}" || "${val}" == off ]] || die "go env ${v} is ${val} (${v} changes the output)"
done
REQUIRED_GO="$(awk '$1 == "go" { print $2; exit }' go.mod)"
[[ -n "${REQUIRED_GO}" ]] || die "no go line in go.mod"
HAVE_GO="$(go env GOVERSION)" || die "cannot run go"
if [[ "${HAVE_GO}" != "go${REQUIRED_GO}" && "${HAVE_GO}" != "go${REQUIRED_GO}."* ]]; then
    die "the installed Go is ${HAVE_GO} but go.mod requires go${REQUIRED_GO}; install that toolchain (a different one changes the bytes)"
fi

# git must read this repository, whatever the environment says.
unset GIT_DIR GIT_WORK_TREE GIT_COMMON_DIR GIT_INDEX_FILE GIT_OBJECT_DIRECTORY
COMMIT="$(git rev-parse HEAD)"
DIRTY=false
CHANGES="$(bash hack/tree-changes.sh)" || die "cannot compare the working tree with its commit"
if [[ -n "${CHANGES}" ]]; then
    DIRTY=true
    if [[ "${REQUIRE_CLEAN}" == true ]]; then
        die "the working tree has uncommitted or untracked files; --require-clean needs a clean checkout"
    fi
    echo "build-dev-preview: warning: the working tree has uncommitted or untracked files; ${INFO} records it" >&2
fi
if [[ "${REQUIRE_CLEAN}" == true ]]; then
    # Ignored sources are compiled but are in no commit.
    ignored="$(bash hack/tree-changes.sh --ignored 'cmd/*.go' 'internal/*.go' 'api/*.go' 'sdk/*.go' 'proto/*.go')" ||
        die "cannot list the ignored files"
    [[ -z "${ignored}" ]] || die "gitignored Go source files would be compiled (e.g. ${ignored%%$'\n'*}); --require-clean needs none"
fi
AT_TAG=false
if TAG_COMMIT="$(git rev-parse -q --verify "refs/tags/${VERSION}^{commit}" 2>/dev/null)" && [[ "${TAG_COMMIT}" == "${COMMIT}" ]]; then
    AT_TAG=true
else
    echo "build-dev-preview: warning: HEAD is not the commit of the tag ${VERSION}; ${INFO} records it" >&2
fi

mkdir -p "${OUT}"
OUT="$(cd "${OUT}" && pwd)"

# Unless the tree is dirty, the programs are built from a checkout of the
# commit in a new repository (hack/commit-checkout.sh), so nothing the checks
# above cannot see is compiled in, and the tags of this repository do not
# change the stamped module version.
if [[ "${DIRTY}" == false ]]; then
    checkout="$(mktemp -d)"
    trap 'rm -rf "${checkout}"' EXIT
    # shellcheck source=hack/commit-checkout.sh
    source hack/commit-checkout.sh
    checkout_commit "${REPO_ROOT}" "${COMMIT}" "${checkout}/src" || die "cannot check out ${COMMIT}"
    cd "${checkout}/src"
else
    # Go stamps "modified" from git status: make it see what tree-changes.sh
    # saw. A fresh index has no assume-unchanged or skip-worktree flag, and
    # these settings win over those of the user, the system and the repository.
    index="$(mktemp -d)"
    trap 'rm -rf "${index}"' EXIT
    export GIT_INDEX_FILE="${index}/index" GIT_CONFIG_COUNT=2 \
        GIT_CONFIG_KEY_0=status.showUntrackedFiles GIT_CONFIG_VALUE_0=all \
        GIT_CONFIG_KEY_1=core.fsmonitor GIT_CONFIG_VALUE_1=false
    git read-tree HEAD || die "cannot read the files of ${COMMIT}"
fi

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
    # nothing, without an error, in a linked git worktree, where only a dirty
    # tree is built in place.
    go version -m "${bin}" | grep -q -E "^[[:space:]]+build[[:space:]]+vcs.revision=${COMMIT}$" ||
        die "${bin##*/} carries no stamp of commit ${COMMIT}; build a tree with changes in a clone (git clone), not in a linked git worktree"
    go version -m "${bin}" | grep -q -E "^[[:space:]]+build[[:space:]]+vcs.modified=${DIRTY}$" ||
        die "${bin##*/} is not stamped vcs.modified=${DIRTY}, as the tree is"
done

check_never "${OUT}"

{
    echo "VirtRigaud ${VERSION} technology preview: development builds (${TAG} build tag)."
    echo "NOT FOR PRODUCTION USE. These are not release artefacts."
    echo "version: ${VERSION}+dev"
    echo "commit: ${COMMIT}"
    echo "at-tag: ${AT_TAG}"
    echo "dirty: ${DIRTY}"
    echo "require-clean: ${REQUIRE_CLEAN}"
    echo "go: ${HAVE_GO} (go.mod: go ${REQUIRED_GO}; GOTOOLCHAIN=local)"
    echo "platform: ${GOOS_TARGET}/${GOARCH_TARGET} (GOAMD64=v1, CGO_ENABLED=0)"
    echo "build flags: -trimpath -buildvcs=true -tags ${TAG}; GOENV=off, GOFLAGS, GOEXPERIMENT and GOWORK cleared"
    echo "not among these programs: vrtg-helper, vrtg-launcher, cloud-hypervisor, firmware, qemu-img"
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
