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
# commit author's email, compared case-insensitively. Any one of several
# Signed-off-by trailers may match. Only the trailer block at the end of the
# commit message counts. Commits reachable from BASE are never checked, so
# history before a pull request does not matter.
#
# Merge commits are skipped: they carry no authored change of their own in a
# pull request, and the commits they bring in are checked individually.
#
# Commits are exempt only when their author is listed, name and email exactly,
# in DCO_EXEMPT_AUTHORS (newline-separated "Name <email>" entries; empty by
# default). A bot-like author name on its own exempts nothing. The DCO
# workflow sets the variable only for pull requests opened by Dependabot,
# whose sign-off names a different address from its author address.
#
# Both revisions must be present in the local repository; in CI, check out
# with full history (actions/checkout fetch-depth: 0).
#
# Exit status: 0 when every checked commit is signed off, 1 when at least one
# is not, 2 on a usage error or a missing revision.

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

# Exact "name <email>" identities that are exempt, lower-cased.
exempt="$(tr '[:upper:]' '[:lower:]' <<<"${DCO_EXEMPT_AUTHORS:-}")"

failed=()
checked=0
seen=0
while read -r sha; do
    [[ -z "${sha}" ]] && continue
    seen=$((seen + 1))
    author_name="$(git log -1 --format='%an' "${sha}")"
    author_email="$(git log -1 --format='%ae' "${sha}")"
    identity="$(tr '[:upper:]' '[:lower:]' <<<"${author_name} <${author_email}>")"
    if [[ -n "${exempt}" ]] && grep -qxF -- "${identity}" <<<"${exempt}"; then
        echo "skip ${sha:0:12} (exempt author: ${author_name})"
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
        echo "     author: ${author_name} <${author_email}>"
        failed+=("${sha}")
    fi
done < <(git rev-list --no-merges --reverse "${base}..${head}")

# The process substitution above hides a failure of git rev-list; count the
# range again so that a failure cannot pass as "no commits".
expected="$(git rev-list --no-merges --count "${base}..${head}")" || {
    echo "check-dco: cannot list ${base}..${head}" >&2
    exit 2
}
if [[ "${seen}" -ne "${expected}" ]]; then
    echo "check-dco: read ${seen} commit(s), expected ${expected}" >&2
    exit 2
fi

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
