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

# Regression tests for hack/verify-chart-licenses.sh: synthetic repositories,
# then the real one. When helm is installed, the real charts are also
# packaged and each archive must contain <chart>/LICENSE.

set -euo pipefail

here="$(cd "$(dirname "$0")" && pwd)"
script="${here}/verify-chart-licenses.sh"
work="$(mktemp -d)"
trap 'rm -rf "${work}"' EXIT

pass=0
fail=0
check() {
    local want="$1" desc="$2"
    shift 2
    local got=0
    "$@" >"${work}/out" 2>&1 || got=$?
    if [[ "${got}" == "${want}" ]]; then
        pass=$((pass + 1))
        echo "ok   ${desc}"
    else
        fail=$((fail + 1))
        echo "FAIL ${desc}: exit ${got}, want ${want}"
        sed 's/^/     /' "${work}/out"
    fi
}

# repo DIR: a repository with a LICENSE and two charts that carry it.
repo() {
    rm -rf "$1"
    mkdir -p "$1/charts/a" "$1/charts/b"
    printf 'licence text\n' > "$1/LICENSE"
    for c in a b; do
        printf 'apiVersion: v2\nname: %s\nversion: 0.0.0\n' "${c}" > "$1/charts/${c}/Chart.yaml"
        cp "$1/LICENSE" "$1/charts/${c}/LICENSE"
    done
}

r="${work}/r"
v() { bash "${script}" "${r}"; }

repo "${r}"
check 0 "charts carry the repository LICENSE" v

repo "${r}"
rm "${r}/charts/b/LICENSE"
check 1 "a chart without LICENSE" v

repo "${r}"
printf 'changed\n' >> "${r}/charts/a/LICENSE"
check 1 "a chart LICENSE that differs" v

repo "${r}"
: > "${r}/charts/a/LICENSE"
check 1 "an empty chart LICENSE" v

repo "${r}"
printf '.git/\nLICENSE\n' > "${r}/charts/a/.helmignore"
check 1 "a .helmignore that drops LICENSE" v

repo "${r}"
printf '.git/\n*.tmp\n' > "${r}/charts/a/.helmignore"
check 0 "an unrelated .helmignore" v

repo "${r}"
mkdir -p "${r}/charts/notachart"
check 0 "a directory without Chart.yaml is not a chart" v

repo "${r}"
rm -r "${r}/charts/a" "${r}/charts/b"
check 1 "no chart at all" v

repo "${r}"
rm "${r}/LICENSE"
check 2 "no repository LICENSE" v

# The real repository.
root="$(cd "${here}/.." && pwd)"
check 0 "repository charts carry the repository LICENSE" bash "${script}" "${root}"

if command -v helm >/dev/null 2>&1; then
    for chart_yaml in "${root}"/charts/*/Chart.yaml; do
        chart="$(dirname "${chart_yaml}")"
        name="${chart##*/}"
        out="${work}/pkg-${name}"
        mkdir -p "${out}"
        check 0 "helm package ${name} succeeds" helm package "${chart}" --destination "${out}"
        check 0 "helm package ${name} contains LICENSE" bash -c \
            "tar -tzf \"\$(ls '${out}'/*.tgz)\" | grep -qx '${name}/LICENSE'"
    done
else
    echo "skip helm package checks: helm is not installed"
fi

echo "${pass} passed, ${fail} failed"
[[ "${fail}" -eq 0 ]]
