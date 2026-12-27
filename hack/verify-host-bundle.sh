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

# verify-host-bundle.sh: check a host bundle (hack/build-host-bundle.sh),
# tarball or system extension image, against this source tree. Development
# builds only.
#
#   hack/verify-host-bundle.sh [--allow-list] FILE
#
# With --allow-list, the manager's component allow-list for the bundle goes to
# standard output, only after every check passed, and everything else goes to
# standard error. It requires the agent, the helper, the launcher and Cloud
# Hypervisor (with its firmware), in either form of the bundle; it fails when
# the bundle does not declare all four. That of an image also has, for each
# component, a second alternative with the image's digest beside the tarball's.
#
# Run it in a clean checkout of the commit the bundle was built from, with
# the Go version of go.mod. The file is treated as untrusted: a private
# copy of it is checked, nothing in it is executed, and nothing is written
# from it before every check of its entries and content has passed. An image is
# read by the checking tool itself: it is not mounted, and no root is needed.
#
#   1. The entries: exactly the bundle's list of paths, types and modes, owned
#      by 0:0, each once; in an image, all of them in /usr. A link, a setuid or setgid file, an absolute or ".."
#      name, qemu-img, a key, trust configuration, /etc content, an enablement
#      link or any other extra path is refused.
#   2. The content: every digest equals SHA256SUMS and the component
#      manifests; the programs are static, and the Go ones are development
#      builds stamped with this commit; the launcher is the one the helper
#      pins and carries the Cloud Hypervisor and firmware pins; those two
#      files, when bundled, are the pinned ones; no file holds qemu-img's
#      version banner; every other file is byte for byte what this source tree
#      gives.
#   3. An image: its manifests name virtrigaud-host-dev.raw, the name it must be
#      installed under; its extension-release file is this source tree's; and
#      mksquashfs (of a version hack/host-sysext.sh knows) makes the same image,
#      byte for byte, of the files checked.
#   4. The attribution: it is byte for byte what this source tree generates,
#      and covers every program, Go module and upstream file in the bundle.
#
# This does not prove who built the bundle, nor that its programs were built
# from this source (a stamp and a pin can be forged together): rebuild the
# bundle and compare the two files for that.
#
# Exit status: 0 when every check passed, 1 on a refusal, 2 on a usage error.
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
TOOL=./internal/agent/hostbundle/hostbundletool

die() {
	echo "verify-host-bundle: $*" >&2
	exit 1
}

ALLOW_LIST=
if [[ "${1:-}" == --allow-list ]]; then
	ALLOW_LIST=yes
	shift
fi
if [[ $# -ne 1 || "$1" == -* ]]; then
	echo "usage: $0 [--allow-list] FILE" >&2
	exit 2
fi
# Standard output is kept for the allow-list.
exec 3>&1
[[ -z "${ALLOW_LIST}" ]] || exec >&2
[[ -f "$1" ]] || die "$1 is not a file"

tmp="$(mktemp -d)"
trap 'rm -rf "${tmp}"' EXIT
bundle="${tmp}/bundle"
# A private copy, so that the bytes checked are the bytes the digest below is
# of.
cp -- "$1" "${bundle}"
cd "${REPO_ROOT}"
unset GIT_DIR GIT_WORK_TREE GIT_COMMON_DIR GIT_INDEX_FILE GIT_OBJECT_DIRECTORY

go run "${TOOL}" list "${bundle}" || die "$1: refused by its entries"

COMMIT="$(git rev-parse --verify HEAD)" || die "this is not a git checkout"
# Untracked files are left alone: the bundle itself may be one.
changes="$(bash hack/tree-changes.sh)" || die "cannot compare this checkout with its commit"
[[ -z "$(grep -v '^??' <<<"${changes}" || true)" ]] ||
	die "this checkout has modified files; a bundle is checked against a clean one"

go run ./hack/third-party-notices generate -o "${tmp}/notices" -aggregate dev
mkdir "${tmp}/programs"
EPOCH="$(git log -1 --format=%ct "${COMMIT}")"
stage=()
if [[ "$(head -c 4 "${bundle}" | tr -d '\0')" == hsqs ]]; then
	hack/host-sysext.sh --check || die "an image is checked by making it again, which needs a known mksquashfs"
	stage=(-stage "${tmp}/tree")
fi
go run "${TOOL}" verify -commit "${COMMIT}" -epoch "${EPOCH}" -notices "${tmp}/notices/dev" \
	"${stage[@]}" -extract "${tmp}/programs" -allow-list "${tmp}/allow-list.json" "${bundle}" || die "$1: refused by its content"
if [[ -d "${tmp}/tree" ]]; then
	hack/host-sysext.sh "${tmp}/tree" "${EPOCH}" "${tmp}/again.raw"
	cmp -- "${tmp}/again.raw" "${bundle}" ||
		die "$1: the image differs from the one mksquashfs makes of its files"
fi
go run ./hack/third-party-notices check-binary \
	-inventory "${tmp}/notices/dev/third-party-components.json" \
	"${tmp}/programs/vrtg-agent" "${tmp}/programs/vrtg-helper" ||
	die "$1: a module of its programs is not attributed"

echo "verify-host-bundle: every check passed (development build, not for production use)"
echo "$(sha256sum "${bundle}" | cut -d' ' -f1)  $1"
[[ -z "${ALLOW_LIST}" ]] || cat "${tmp}/allow-list.json" >&3
