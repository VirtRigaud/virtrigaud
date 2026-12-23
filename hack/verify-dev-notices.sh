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

# verify-dev-notices.sh: check the third-party attribution of the
# development builds (docs/licensing.md, "Development builds").
#
#   hack/verify-dev-notices.sh [BINARY...]
#
# Generates the dev aggregate twice and requires identical output, builds
# the development programs with hack/build-dev-preview.sh into a temporary
# directory, and checks every one of them, and every BINARY given (for
# example bin/vrtg-helper from make build-helper), against the aggregate's
# third-party-components.json: a Go module compiled into a development
# binary but not attributed fails the check. Nothing is published and
# nothing outside the temporary directory is written.
#
# PREVIEW_DIR, when set, names the output directory of an earlier
# build-dev-preview.sh run to check instead of building again (the build
# must run in a clone: the Go toolchain stamps no commit in a linked
# worktree, and build-dev-preview.sh refuses such a binary).
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "${REPO_ROOT}"

# Any prerelease version: build-dev-preview.sh builds only prerelease
# versions and records whether HEAD is at the tag.
PREVIEW_VERSION="${PREVIEW_VERSION:-v0.0.0-beta.0}"

for b in "$@"; do
	[[ -f "${b}" ]] || {
		echo "verify-dev-notices: ${b} does not exist" >&2
		exit 2
	}
done

tmp="$(mktemp -d)"
trap 'rm -rf "${tmp}"' EXIT

go run ./hack/third-party-notices generate -o "${tmp}/a" -aggregate dev
go run ./hack/third-party-notices generate -o "${tmp}/b" -aggregate dev
diff -r "${tmp}/a" "${tmp}/b"
echo "verify-dev-notices: dev attribution generated twice with identical output"

preview="${PREVIEW_DIR:-}"
if [[ -z "${preview}" ]]; then
	preview="${tmp}/preview"
	hack/build-dev-preview.sh "${PREVIEW_VERSION}" "${preview}"
fi
bins=()
while read -r name; do
	[[ -f "${preview}/${name}" ]] || {
		echo "verify-dev-notices: ${preview} has no ${name}" >&2
		exit 1
	}
	bins+=("${preview}/${name}")
done < <(hack/build-dev-preview.sh --list)
go run ./hack/third-party-notices check-binary -inventory "${tmp}/a/dev/third-party-components.json" "${bins[@]}" "$@"
