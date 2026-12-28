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

# build-host-bundle.sh: build the host bundle, the tarball of the per-host
# agent's host components, and optionally the same files as a system extension
# image (development builds only).
#
#   hack/build-host-bundle.sh --upstream include|omit [--sysext] [--preview DIR] VERSION OUTDIR
#
# Writes OUTDIR/virtrigaud-host-dev-VERSION-linux-amd64.tar.gz, or
# ...-linux-amd64-without-upstream.tar.gz with --upstream omit, once it has
# passed hack/verify-host-bundle.sh. VERSION is a prerelease tag; OUTDIR must
# not exist or be empty.
#
#   --upstream include  the bundle holds the upstream Cloud Hypervisor binary
#                       and firmware, unmodified
#   --upstream omit     it does not; its BUILD-INFO.txt names both files with
#                       their URLs and SHA-256s for the operator to fetch
#
#   There is no default: whether the project redistributes the two files is
#   not decided.
#
#   --sysext            also write the system extension image,
#                       virtrigaud-host-dev-VERSION-x86-64.raw or
#                       ...-x86-64-without-upstream.raw, from the tree of the
#                       tarball (hack/host-sysext.sh, which needs mksquashfs of
#                       a version it knows). It must be installed under the name
#                       virtrigaud-host-dev.raw. It is not signed, and has no
#                       verity data.
#
#   --preview DIR       take the agent from DIR, the output of
#                       hack/build-dev-preview.sh for the same commit and
#                       VERSION, instead of building it again. Refused unless
#                       its files match its checksums and it records that
#                       commit, that version and a tree without changes.
#
# The bundle holds the agent (hack/build-dev-preview.sh), the launcher
# (hack/launcher.sh check, with the Cloud Hypervisor and firmware digests
# compiled in), the helper (hack/helper-nocgo.sh build, with that launcher's
# digest compiled in), the units, the attribution and the documentation; the
# exact list is in internal/agent/hostbundle. The same commit gives the same
# bytes in any directory, with the same Go toolchain, gcc and binutils (go.mod
# pins the first; the bundle's BUILD-INFO.txt records gcc's version).
#
# The build runs in a new checkout of the commit, in a temporary directory.
#
# Refused: a working tree that is not clean, a Go other than go.mod's, and a
# tree with a qemu-img under bin/. No qemu-img is ever bundled, and the launcher must
# not carry a digest of one, so the bundle supports raw images only.
#
# The Cloud Hypervisor binary and firmware are downloaded in both forms (the
# launcher build takes their digests from the files) into
# PINNED_SOURCES_DIR, or bin/host-bundle-downloads, and accepted only with
# their pinned SHA-256. Nothing is published, and nothing is written outside
# bin/host-bundle-downloads, PINNED_SOURCES_DIR, OUTDIR and a temporary directory
# (and Go's own caches). No make target, Dockerfile or release workflow runs
# this script.
#
# Exit status: 0 on success, 1 on a refusal or a failed build, 2 on a usage
# error.
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
TOOL=./internal/agent/hostbundle/hostbundletool

die() {
	echo "build-host-bundle: $*" >&2
	exit 1
}

usage() {
	echo "usage: $0 --upstream include|omit [--sysext] [--preview DIR] VERSION OUTDIR" >&2
	exit 2
}

UPSTREAM=""
PREVIEW=""
SYSEXT=""
while [[ $# -gt 0 ]]; do
	case "$1" in
	--upstream)
		[[ $# -ge 2 ]] || usage
		UPSTREAM="$2"
		shift 2
		;;
	--sysext)
		SYSEXT=yes
		shift
		;;
	--preview)
		[[ $# -ge 2 && -n "$2" ]] || usage
		PREVIEW="$2"
		shift 2
		;;
	-*) usage ;;
	*) break ;;
	esac
done
[[ $# -eq 2 && -n "$2" ]] || usage
VERSION="$1"
OUT="$2"
NAME="virtrigaud-host-dev-${VERSION}-linux-amd64"
IMAGE="virtrigaud-host-dev-${VERSION}-x86-64"
case "${UPSTREAM}" in
include) FORM=with-upstream ;;
omit)
	FORM=without-upstream
	NAME="${NAME}-without-upstream"
	IMAGE="${IMAGE}-without-upstream"
	;;
*) usage ;;
esac

# Relative arguments are relative to the caller's directory.
if [[ -n "${PREVIEW}" ]]; then
	[[ -d "${PREVIEW}" ]] || die "${PREVIEW} is not a directory"
	PREVIEW="$(cd "${PREVIEW}" && pwd)"
fi
if [[ -e "${OUT}" ]]; then
	[[ -d "${OUT}" ]] || die "${OUT} exists and is not a directory"
	[[ -z "$(ls -A "${OUT}")" ]] || die "${OUT} is not empty"
fi
[[ "${OUT}" == /* ]] || OUT="${PWD}/${OUT}"
cd "${REPO_ROOT}"
# git must read this repository, whatever the environment says.
unset GIT_DIR GIT_WORK_TREE GIT_COMMON_DIR GIT_INDEX_FILE GIT_OBJECT_DIRECTORY

bash hack/release-tag.sh require-prerelease "${VERSION}" ||
	die "a host bundle is built for a prerelease version only"

[[ -z "${SYSEXT}" ]] || bash hack/host-sysext.sh --check || die "--sysext needs a known mksquashfs"

# A clean checkout, with no source file that is in no commit, and no qemu-img.
changes="$(bash hack/tree-changes.sh)" || die "cannot compare the working tree with its commit"
[[ -z "${changes}" ]] ||
	die "the working tree has uncommitted or untracked files; a host bundle is built from a clean checkout"
ignored="$(bash hack/tree-changes.sh --ignored '*.go' '*.[csSh]' ':!bin/')" || die "cannot list the ignored files"
[[ -z "${ignored}" ]] ||
	die "a gitignored source file (${ignored%%$'\n'*}) is in no commit; remove it"
qemu="$(compgen -G 'bin/qemu-img*' || true)"
[[ -z "${qemu}" ]] ||
	die "${qemu%%$'\n'*} is present; remove it or build in a fresh clone (a host bundle never holds or pins qemu-img)"
COMMIT="$(git rev-parse --verify HEAD)"
[[ -z "${PREVIEW}" ]] || bash hack/build-dev-preview.sh --check-build "${VERSION}" "${COMMIT}" "${PREVIEW}" ||
	die "${PREVIEW} is not a preview of this version and commit built from a tree without changes"
# Only a warning, and not in BUILD-INFO.txt: tags can differ between two clones
# of one commit, whose bundles must not.
[[ "$(git rev-parse -q --verify "refs/tags/${VERSION}^{commit}" || true)" == "${COMMIT}" ]] ||
	echo "build-host-bundle: warning: HEAD is not the commit of the tag ${VERSION}" >&2

# The environment that changes the output is pinned as in
# hack/build-dev-preview.sh.
export GOENV=off GOTOOLCHAIN=local GOFLAGS= GOWORK=off GOOS=linux GOARCH=amd64 GOAMD64=v1 CGO_ENABLED=0 LC_ALL=C
unset GOEXPERIMENT GOFIPS140 GODEBUG GOROOT
REQUIRED_GO="$(awk '$1 == "go" { print $2; exit }' go.mod)"
HAVE_GO="$(go env GOVERSION)" || die "cannot run go"
if [[ "${HAVE_GO}" != "go${REQUIRED_GO}" && "${HAVE_GO}" != "go${REQUIRED_GO}."* ]]; then
	die "the installed Go is ${HAVE_GO} but go.mod requires go${REQUIRED_GO}; install that toolchain (a different one changes the bytes)"
fi
GCC="$(gcc --version)" || die "gcc is required"
GCC="${GCC%%$'\n'*}"

tmp="$(mktemp -d)"
trap 'rm -rf "${tmp}"' EXIT
downloads="${PINNED_SOURCES_DIR:-${REPO_ROOT}/bin/host-bundle-downloads}"
[[ "${downloads}" == /* ]] || downloads="${REPO_ROOT}/${downloads}"

# Everything below runs in a checkout of the commit in a new repository
# (hack/commit-checkout.sh): what the checks above cannot see is not compiled
# in, the tags of this repository do not change the stamped module version, and
# no toolchain or program left under bin/ is reused.
# shellcheck source=hack/commit-checkout.sh
source hack/commit-checkout.sh
checkout_commit "${REPO_ROOT}" "${COMMIT}" "${tmp}/src" || die "cannot check out ${COMMIT}"
cd "${tmp}/src"
EPOCH="$(git log -1 --format=%ct)"
# Before anything is downloaded or built: pack accepts only a known form.
go run "${TOOL}" gcc -gcc "${GCC}" || die "the version line of gcc has an unknown form (gccRE in internal/agent/hostbundle)"

# The upstream files: downloaded against the pins that the launcher's profile
# and the component record share, then installed under bin/ for the launcher.
go run "${TOOL}" pins >"${tmp}/pins"
fetched=0
while read -r name sha url; do
	case "${name}" in
	cloud-hypervisor) file=cloud-hypervisor-static ;;
	firmware) file=CLOUDHV.fd ;;
	*) die "unknown upstream file ${name}" ;;
	esac
	hack/fetch-pinned.sh "${url}" "${sha}" "${downloads}/${file}"
	fetched=$((fetched + 1))
done <"${tmp}/pins"
[[ "${fetched}" -eq 2 ]] || die "expected two upstream pins, got ${fetched}"
hack/cloud-hypervisor-static.sh install "${downloads}"

hack/launcher-toolchain.sh
hack/launcher.sh check

# The helper keeps its symbol table (no -s): the verifier reads the embedded
# launcher digest through it.
VERSION_PKG=github.com/projectbeskar/virtrigaud/internal/version
VRTG_LAUNCHER=bin/vrtg-launcher \
	LDFLAGS="-w -X ${VERSION_PKG}.Version=${VERSION}+dev -X ${VERSION_PKG}.GitSHA=${COMMIT}" \
	hack/helper-nocgo.sh build

if [[ -z "${PREVIEW}" ]]; then
	PREVIEW="${tmp}/preview"
	hack/build-dev-preview.sh --require-clean "${VERSION}" "${PREVIEW}"
fi

go run ./hack/third-party-notices generate -o "${tmp}/notices" -aggregate dev

upstream=()
if [[ "${FORM}" == with-upstream ]]; then
	upstream=(-hypervisor "$(hack/cloud-hypervisor-static.sh path)"
		-firmware "$(hack/cloud-hypervisor-static.sh firmware-path)")
fi
go run "${TOOL}" pack -form "${FORM}" -version "${VERSION}" -commit "${COMMIT}" -epoch "${EPOCH}" \
	-go "${HAVE_GO}" -gcc "${GCC}" -notices "${tmp}/notices/dev" \
	-agent "${PREVIEW}/vrtg-agent-dev-linux-amd64" -helper bin/vrtg-helper -launcher bin/vrtg-launcher \
	"${upstream[@]}" -o "${tmp}/${NAME}.tar.gz"

# The launcher build above found no qemu-img, and the finished file passes the
# check an operator runs.
! compgen -G 'bin/qemu-img*' || die "the build made a qemu-img"
hack/verify-host-bundle.sh "${tmp}/${NAME}.tar.gz"
files=("${NAME}.tar.gz")

if [[ -n "${SYSEXT}" ]]; then
	go run "${TOOL}" verify -commit "${COMMIT}" -epoch "${EPOCH}" -notices "${tmp}/notices/dev" \
		-stage "${tmp}/tree" "${tmp}/${NAME}.tar.gz"
	hack/host-sysext.sh "${tmp}/tree" "${EPOCH}" "${tmp}/${IMAGE}.raw"
	# Which makes the image again from its own files and compares.
	hack/verify-host-bundle.sh "${tmp}/${IMAGE}.raw"
	files+=("${IMAGE}.raw")
fi

mkdir -p "${OUT}"
for f in "${files[@]}"; do
	mv "${tmp}/${f}" "${OUT}/"
	echo "build-host-bundle: wrote ${f} (${FORM}; development build, not for production use)"
done
(cd "${OUT}" && sha256sum "${files[@]}")
