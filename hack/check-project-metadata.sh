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

# check-project-metadata.sh
#
# Consistency checks of the project's governance metadata:
#   - the community and policy files exist;
#   - MAINTAINERS.md lists at least one maintainer;
#   - nobody is listed both in MAINTAINERS.md and in EMERITUS.md;
#   - every owner in .github/CODEOWNERS is listed in MAINTAINERS.md, as a
#     maintainer or a reviewer (no emeritus maintainers, no teams, no
#     unknown users).
# GitHub handles are read from the "GitHub" column links
# (https://github.com/<handle>) of the tables in the two files.

set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "${root}"
status=0

fail() {
    echo "error: $*" >&2
    status=1
}

for f in LICENSE README.md CONTRIBUTING.md CODE_OF_CONDUCT.md GOVERNANCE.md \
         MAINTAINERS.md EMERITUS.md SECURITY.md SUPPORT.md RELEASING.md \
         .github/CODEOWNERS; do
    [[ -f "${f}" ]] || fail "${f} is missing"
done

# Handles linked from table rows of a Markdown file, lower-cased.
handles() {
    grep -E '^\|' "$1" | grep -oE 'https://github\.com/[A-Za-z0-9-]+' \
        | sed 's#https://github.com/##' | tr '[:upper:]' '[:lower:]' | sort -u
}

maintainers="$(handles MAINTAINERS.md)"
emeritus="$(handles EMERITUS.md)"

if [[ -z "${maintainers}" ]]; then
    fail "MAINTAINERS.md lists no maintainer"
fi

both="$(comm -12 <(echo "${maintainers}") <(echo "${emeritus}"))"
if [[ -n "${both}" ]]; then
    fail "listed both as active and as emeritus maintainer: ${both//$'\n'/, }"
fi

# Owners named in CODEOWNERS rules (comments removed).
owners="$(sed 's/#.*//' .github/CODEOWNERS | grep -oE '@[A-Za-z0-9/_-]+' \
    | tr '[:upper:]' '[:lower:]' | sort -u)"
if [[ -z "${owners}" ]]; then
    fail ".github/CODEOWNERS names no owner"
fi
while read -r owner; do
    [[ -z "${owner}" ]] && continue
    handle="${owner#@}"
    if [[ "${handle}" == */* ]]; then
        fail "CODEOWNERS names a team (${owner}); teams cannot be checked here, list people from MAINTAINERS.md"
    elif ! grep -qxF "${handle}" <<<"${maintainers}"; then
        fail "CODEOWNERS names ${owner}, who is not listed in MAINTAINERS.md"
    fi
done <<<"${owners}"

if [[ ${status} -eq 0 ]]; then
    echo "Project metadata OK ($(wc -l <<<"${maintainers}") active maintainer(s), $(wc -l <<<"${owners}") code owner(s))"
fi
exit ${status}
