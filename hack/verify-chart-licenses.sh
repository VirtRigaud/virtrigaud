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

# verify-chart-licenses.sh [ROOT]
#
# Every Helm chart under ROOT/charts (a directory with a Chart.yaml) must
# carry a LICENSE file identical to ROOT/LICENSE, so that `helm package`
# puts the licence text into the chart archive, and the chart's .helmignore
# (if any) must not name LICENSE. ROOT defaults to the repository root.
#
# Exit status: 0 when every chart passes, 1 otherwise, 2 on a usage error.

set -euo pipefail

if [[ $# -gt 1 ]]; then
    echo "usage: $0 [ROOT]" >&2
    exit 2
fi
root="${1:-$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)}"
if [[ ! -f "${root}/LICENSE" ]]; then
    echo "verify-chart-licenses: ${root}/LICENSE: no such file" >&2
    exit 2
fi

errors=0
charts=0
shopt -s nullglob
for chart_yaml in "${root}"/charts/*/Chart.yaml; do
    chart="$(dirname "${chart_yaml}")"
    name="charts/${chart##*/}"
    charts=$((charts + 1))
    if [[ ! -f "${chart}/LICENSE" ]]; then
        echo "FAIL ${name}: no LICENSE (copy the repository LICENSE into the chart)" >&2
        errors=$((errors + 1))
        continue
    fi
    if ! cmp -s "${root}/LICENSE" "${chart}/LICENSE"; then
        echo "FAIL ${name}/LICENSE differs from the repository LICENSE" >&2
        errors=$((errors + 1))
        continue
    fi
    if [[ -f "${chart}/.helmignore" ]] &&
        grep -Eq '^[[:space:]]*/?(LICEN[SC]E\*?|\*)[[:space:]]*$' "${chart}/.helmignore"; then
        echo "FAIL ${name}/.helmignore excludes LICENSE from the chart package" >&2
        errors=$((errors + 1))
        continue
    fi
    echo "ok   ${name}/LICENSE"
done

if [[ "${charts}" -eq 0 ]]; then
    echo "verify-chart-licenses: no chart under ${root}/charts" >&2
    exit 1
fi
[[ "${errors}" -eq 0 ]]
