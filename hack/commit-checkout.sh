# shellcheck shell=bash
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

# commit-checkout.sh: a function for the scripts that build from exactly one
# commit (hack/build-dev-images.sh, hack/build-dev-preview.sh,
# hack/build-host-bundle.sh). Source it; it does nothing by itself.
#
#   checkout_commit REPO COMMIT DEST
#       Check out COMMIT, which must be HEAD of REPO, in the new repository
#       DEST. Prints an error and returns 1 when it cannot.
#   git_environment
#       Keep the user's and the system's git settings out of the git commands
#       of the calling script, and those the Go toolchain runs for it.
#
# No check of the working tree can show that a build uses only the commit: git
# status leaves out what the configuration, an exclude file or an index flag
# hides. So the commit is fetched into a new repository, which has its own
# configuration, attributes and index, and no replacement objects, hooks or
# tags of the first one. A fetch, unlike a local clone, also computes every
# object's name again, so a missing or damaged object is an error.
#
# Without the tags, the Go toolchain stamps the same module version for the
# commit whatever tags the user's repository has; with them it does not, and
# the programs of one commit differ between two repositories.
checkout_commit() {
    local repo="$1" commit="$2" dest="$3" status
    git_environment
    if ! { git init --quiet --template= -- "${dest}" &&
        git -C "${dest}" config core.attributesFile /dev/null &&
        git -C "${dest}" fetch --quiet --no-tags --depth 1 -- "${repo}" HEAD; }; then
        echo "cannot read commit ${commit} here" >&2
        return 1
    fi
    if ! git -C "${dest}" checkout --quiet --detach FETCH_HEAD; then
        echo "cannot check out ${commit}" >&2
        return 1
    fi
    if [[ "$(git -C "${dest}" rev-parse --verify HEAD)" != "${commit}" ]]; then
        echo "the fetched commit is not ${commit}" >&2
        return 1
    fi
    if ! status="$(git -C "${dest}" status --porcelain --ignored)"; then
        echo "cannot check the files of ${commit}" >&2
        return 1
    fi
    if [[ -n "${status}" ]]; then
        echo "the files checked out are not those of ${commit}: ${status}" >&2
        return 1
    fi
}

# The attributes files of the user and the system are not configuration: they
# apply although the configuration files are off. checkout_commit turns the
# user's off in the new repository.
git_environment() {
    unset "${!GIT_@}"
    export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1 GIT_ATTR_NOSYSTEM=1 GIT_NO_REPLACE_OBJECTS=1
}
