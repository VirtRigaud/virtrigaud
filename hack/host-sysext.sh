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

# host-sysext.sh: make the system extension image of the host bundle from its
# staged tree (development builds only; hack/build-host-bundle.sh and
# hack/verify-host-bundle.sh run it).
#
#   hack/host-sysext.sh --check
#   hack/host-sysext.sh TREE EPOCH IMAGE
#
# TREE is what hostbundletool verify -stage wrote, EPOCH the commit's time and
# IMAGE the file to write, which must not exist. The image is a plain squashfs
# file system, without a partition table, a signature or verity data. The same
# tree and time give the same bytes: everything is owned by root, has that one
# time and no extended attribute, and is compressed with gzip in one block
# size; fragments, duplicate and sparse file detection and the export table are
# off, so the image has no part internal/agent/hostbundle does not read.
#
# mksquashfs must be one of the versions below, which gave the same bytes for
# the same tree in our tests; others may not. Its bytes also depend on zlib:
# a mksquashfs built with zlib-ng may write others.
#
# With --check, only check that such a mksquashfs is there. Nothing is mounted
# and no root is needed.
#
# Exit status: 0 on success, 1 on a refusal or a failure, 2 on a usage error.
set -euo pipefail

VERSIONS="4.5 4.5.1 4.6.1"

die() {
	echo "host-sysext: $*" >&2
	exit 1
}

if [[ "${1:-}" != --check || $# -ne 1 ]] && [[ $# -ne 3 || "${1:-}" == -* || ! "${2:-}" =~ ^[1-9][0-9]*$ || -z "${3:-}" ]]; then
	echo "usage: $0 --check | TREE EPOCH IMAGE" >&2
	exit 2
fi

command -v mksquashfs >/dev/null || die "mksquashfs is required (Debian and Ubuntu: the squashfs-tools package)"
# Some versions exit 1 after printing it.
have="$(mksquashfs -version 2>&1 || true)"
have="$(sed -n '1s/^mksquashfs version \([0-9.]*\)[ -].*/\1/p' <<<"${have}")"
[[ -n "${have}" && " ${VERSIONS} " == *" ${have} "* ]] ||
	die "mksquashfs has version '${have:-unknown}', want one of: ${VERSIONS} (another may write other bytes)"
[[ "$1" != --check ]] || exit 0

[[ -d "$1" ]] || die "$1 is not a directory"
[[ ! -e "$3" ]] || die "$3 exists"
# mksquashfs refuses the time options beside this variable.
env -u SOURCE_DATE_EPOCH LC_ALL=C mksquashfs "$1" "$3" \
	-comp gzip -b 131072 -no-fragments -no-duplicates -no-sparse -no-exports -no-hardlinks -no-xattrs \
	-all-root -root-mode 755 -mkfs-time "$2" -all-time "$2" \
	-noappend -no-recovery -exit-on-error -quiet -no-progress >&2 || die "mksquashfs failed"
