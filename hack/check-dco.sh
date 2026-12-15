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

# check-dco.sh BASE HEAD
#
# Checks that every commit in BASE..HEAD carries a Developer Certificate of
# Origin sign-off ("Signed-off-by: Name <email>") whose email matches the
# commit author's email. Merge commits and commits authored by GitHub bots
# (author name ending in "[bot]") are skipped. Commits reachable from BASE
# are never checked, so history before a pull request does not matter.
#
# Both revisions must be present in the local repository; in CI, check out
# with full history (actions/checkout fetch-depth: 0).

set -euo pipefail

if [[ $# -ne 2 ]]; then
    echo "usage: $0 BASE HEAD" >&2
    exit 2
fi
base="$1"
head="$2"

for rev in "${base}" "${head}"; do
    if ! git rev-parse --verify --quiet "${rev}^{commit}" >/dev/null; then
        echo "error: revision '${rev}' is not in this repository." >&2
        echo "Fetch it first, or check out with full history (fetch-depth: 0)." >&2
        exit 2
    fi
done

# Shown in the fix-up instructions; CI passes the base branch name here.
hint="${DCO_BASE_HINT:-${base}}"

failed=()
checked=0
while read -r sha; do
    [[ -z "${sha}" ]] && continue
    author_name="$(git log -1 --format='%an' "${sha}")"
    author_email="$(git log -1 --format='%ae' "${sha}")"
    if [[ "${author_name}" == *"[bot]" ]]; then
        echo "skip ${sha:0:12} (bot: ${author_name})"
        continue
    fi
    checked=$((checked + 1))
    # Sign-off trailers of this commit, lower-cased for the email comparison.
    signoffs="$(git log -1 --format='%(trailers:key=Signed-off-by,valueonly)' "${sha}" | tr '[:upper:]' '[:lower:]')"
    want="<$(tr '[:upper:]' '[:lower:]' <<<"${author_email}")>"
    if grep -qF -- "${want}" <<<"${signoffs}"; then
        echo "ok   ${sha:0:12} $(git log -1 --format='%s' "${sha}")"
    else
        echo "FAIL ${sha:0:12} $(git log -1 --format='%s' "${sha}")"
        failed+=("${sha}")
    fi
done < <(git rev-list --no-merges --reverse "${base}..${head}")

if [[ ${#failed[@]} -gt 0 ]]; then
    cat >&2 <<MSG

${#failed[@]} of ${checked} commit(s) have no Signed-off-by line that matches
the commit author's email address.

Each commit must be signed off by its author to certify the Developer
Certificate of Origin (https://developercertificate.org/). To sign off your
own commits:

    git commit --amend --signoff --no-edit      # the last commit only
    git rebase --signoff ${hint}                # every commit of the branch
    git push --force-with-lease

If the sign-off is present but the check still fails, the email in the
Signed-off-by line differs from the commit author's email: set user.email to
the address you sign off with and amend the commits.

See CONTRIBUTING.md, "Developer Certificate of Origin".
MSG
    exit 1
fi

echo "All ${checked} commit(s) are signed off."
