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

# Regression tests for hack/check-dco.sh. Each case builds a throwaway
# repository with synthetic identities and checks the exit status.

set -euo pipefail

script="$(cd "$(dirname "$0")" && pwd)/check-dco.sh"
work="$(mktemp -d)"
trap 'rm -rf "${work}"' EXIT

pass=0
fail=0

# new_repo: an empty repository with one base commit; prints nothing.
new_repo() {
    rm -rf "${work}/r"
    git init -q -b main "${work}/r"
    git -C "${work}/r" -c user.name=Base -c user.email=base@example.org \
        commit -q --allow-empty -m "base" -m "Signed-off-by: Base <base@example.org>"
    git -C "${work}/r" tag base
}

# commit NAME EMAIL MESSAGE...: an empty commit by NAME <EMAIL> whose message
# is built from the remaining arguments (one paragraph each).
commit() {
    local name="$1" email="$2"
    shift 2
    local args=()
    for p in "$@"; do args+=(-m "$p"); done
    git -C "${work}/r" -c user.name="${name}" -c user.email="${email}" \
        commit -q --allow-empty "${args[@]}"
}

# expect WANT DESCRIPTION [ENV=VALUE...]: run the check on base..HEAD.
expect() {
    local want="$1" desc="$2"
    shift 2
    local got=0
    (cd "${work}/r" && env "$@" bash "${script}" base HEAD >"${work}/out" 2>&1) || got=$?
    if [[ "${got}" == "${want}" ]]; then
        pass=$((pass + 1))
        echo "ok   ${desc}"
    else
        fail=$((fail + 1))
        echo "FAIL ${desc}: exit ${got}, want ${want}"
        sed 's/^/     /' "${work}/out"
    fi
}

new_repo
commit Ann ann@example.org "change" "Signed-off-by: Ann <ann@example.org>"
expect 0 "matching sign-off"

new_repo
commit Ann ann@example.org "change"
expect 1 "missing sign-off"

new_repo
commit Ann Ann@Example.org "change" "Signed-off-by: Ann <ann@example.ORG>"
expect 0 "email compared case-insensitively"

new_repo
commit Ann ann@example.org "change" "Signed-off-by: Ann <ann@other.example>"
expect 1 "sign-off with another address"

new_repo
commit Ann ann@example.org "change" "Signed-off-by: Bob <bob@example.org>
Signed-off-by: Ann <ann@example.org>"
expect 0 "one of several trailers matches"

new_repo
commit Ann ann@example.org "change" "Signed-off-by: Ann <ann@example.org> was discussed" "Reviewed-by: Bob <bob@example.org>"
expect 1 "sign-off text outside the final trailer block does not count"

new_repo
commit Ann ann@example.org "change" "Signed-off-by: Ann <ann@example.org.evil>"
expect 1 "address must match exactly, not as a prefix"

new_repo
commit "helper[bot]" ann@example.org "change"
expect 1 "bot-like author name is not exempt"

new_repo
commit "dependabot[bot]" "49699333+dependabot[bot]@users.noreply.github.com" "bump" \
    "Signed-off-by: dependabot[bot] <support@github.com>"
expect 1 "Dependabot without the exemption"
expect 0 "Dependabot with its exact identity exempt" \
    "DCO_EXEMPT_AUTHORS=dependabot[bot] <49699333+dependabot[bot]@users.noreply.github.com>"

new_repo
commit "dependabot[bot]" "someone@example.org" "bump"
expect 1 "exemption needs the exact email too" \
    "DCO_EXEMPT_AUTHORS=dependabot[bot] <49699333+dependabot[bot]@users.noreply.github.com>"

new_repo
git -C "${work}/r" checkout -q -b topic
commit Ann ann@example.org "topic" "Signed-off-by: Ann <ann@example.org>"
git -C "${work}/r" checkout -q main
commit Bob bob@example.org "main side" "Signed-off-by: Bob <bob@example.org>"
git -C "${work}/r" -c user.name=Ann -c user.email=ann@example.org merge -q --no-ff --no-edit topic
expect 0 "merge commit without sign-off is skipped"

new_repo
git -C "${work}/r" checkout -q -b topic
commit Ann ann@example.org "unsigned on a merged branch"
git -C "${work}/r" checkout -q main
git -C "${work}/r" -c user.name=Ann -c user.email=ann@example.org merge -q --no-ff --no-edit topic
expect 1 "commits brought in by a merge are still checked"

new_repo
commit Ann ann@example.org "first" "Signed-off-by: Ann <ann@example.org>"
git -C "${work}/r" tag -f base >/dev/null
commit Ann ann@example.org "second" "Signed-off-by: Ann <ann@example.org>"
expect 0 "history before the base is not checked"

new_repo
(cd "${work}/r" && bash "${script}" base 0000000000000000000000000000000000000000 >/dev/null 2>&1) && got=0 || got=$?
if [[ "${got}" == 2 ]]; then pass=$((pass + 1)); echo "ok   missing revision is a usage error"; else fail=$((fail + 1)); echo "FAIL missing revision: exit ${got}, want 2"; fi

echo "${pass} passed, ${fail} failed"
[[ "${fail}" -eq 0 ]]
