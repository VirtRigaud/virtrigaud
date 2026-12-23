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

# tree-changes.sh: list how the working tree of this repository differs from
# HEAD, as `git status --porcelain` lines (nothing when it does not).
#
#   hack/tree-changes.sh                       changed and untracked files
#   hack/tree-changes.sh --ignored PATHSPEC... ignored files that match, and are
#                                              not in HEAD, one per line
#
# The builds that must come from a clean checkout use it
# (hack/build-dev-preview.sh, hack/build-host-bundle.sh and
# hack/verify-host-bundle.sh).
#
# A plain `git status` can be told to look away. This one cannot be by:
#   - status.showUntrackedFiles, status.relativePaths, submodule.<name>.ignore:
#     untracked files and submodule changes are always listed;
#   - assume-unchanged and skip-worktree flags, the cached file times and
#     core.checkStat: a fresh index read from HEAD holds neither flags nor
#     times, so every file's content is compared;
#   - core.fsmonitor and core.untrackedCache;
#   - an ignore rule (.gitignore, .git/info/exclude, core.excludesFile), when
#     the caller also asks for the ignored sources: they are compared with
#     HEAD, so adding one to the index does not hide it;
#   - GIT_DIR and the like in the environment.
# A clean filter set up in .git can still hide an edit. That changes no build:
# the builds take a clean tree's files from the commit (hack/commit-checkout.sh).
#
# Exit status: 0 when the comparison was made, whatever it found; another when
# git failed (an unreadable index included), so a caller must check the status
# and never take empty output alone for a clean tree.
set -euo pipefail

unset GIT_DIR GIT_WORK_TREE GIT_COMMON_DIR GIT_INDEX_FILE GIT_OBJECT_DIRECTORY
cd "$(dirname "${BASH_SOURCE[0]}")/.."
# The repository's own index is not used below, but the Go toolchain reads it.
git ls-files >/dev/null
tmp="$(mktemp -d)"
trap 'rm -rf "${tmp}"' EXIT
export GIT_INDEX_FILE="${tmp}/index"
git read-tree HEAD
if [[ "${1:-}" == --ignored ]]; then
	shift
	[[ $# -gt 0 ]]
	git ls-files --others --ignored --exclude-standard -- "$@"
	exit
fi
git -c core.fsmonitor=false -c core.untrackedCache=false status --porcelain --untracked-files=all --ignore-submodules=none
