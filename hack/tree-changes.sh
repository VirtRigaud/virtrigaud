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
# HEAD, as `git status --porcelain` lines (nothing when it does not). The
# builds that must come from a clean checkout use it
# (hack/build-dev-preview.sh, hack/build-host-bundle.sh and
# hack/verify-host-bundle.sh).
#
# A plain `git status` can be told to look away. This one cannot be by:
#   - status.showUntrackedFiles, status.relativePaths, submodule.<name>.ignore:
#     untracked files and submodule changes are always listed;
#   - assume-unchanged and skip-worktree flags, the cached file times and
#     core.checkStat: a fresh index read from HEAD holds neither flags nor
#     times, so every file's content is compared;
#   - core.fsmonitor and core.untrackedCache.
# Not covered: a clean filter set up in .git (.git/info/attributes with a
# filter in the git configuration) that hides an edit, and files that are
# ignored (the builds check ignored sources themselves).
#
# Exit status: 0 when the comparison was made, whatever it found.
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/.."
tmp="$(mktemp -d)"
trap 'rm -rf "${tmp}"' EXIT
export GIT_INDEX_FILE="${tmp}/index"
git read-tree HEAD
git -c core.fsmonitor=false -c core.untrackedCache=false status --porcelain --untracked-files=all --ignore-submodules=none
