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

# Regression tests for hack/ci-summary.sh.

set -euo pipefail

script="$(cd "$(dirname "$0")" && pwd)/ci-summary.sh"
work="$(mktemp -d)"
trap 'rm -rf "${work}"' EXIT

pass=0
fail=0

# check WANT NAME NEEDS [MAY_SKIP]: run the summary and compare its exit status.
check() {
    local want="$1" name="$2" needs="$3" may_skip="${4:-}" got=0
    NEEDS="${needs}" MAY_SKIP="${may_skip}" bash "${script}" >"${work}/out" 2>&1 || got=$?
    if [[ "${got}" -eq "${want}" ]]; then
        echo "ok   ${name}"
        pass=$((pass + 1))
    else
        echo "FAIL ${name}: exit ${got}, want ${want}"
        sed 's/^/     /' "${work}/out"
        fail=$((fail + 1))
    fi
}

# needs RESULT...: a needs context with jobs a, b, c... and the given results.
needs() {
    local json="{" sep="" i=0 r
    for r in "$@"; do
        json+="${sep}\"job$((i += 1))\":{\"result\":\"${r}\",\"outputs\":{}}"
        sep=","
    done
    echo "${json}}"
}

check 0 "all succeeded" "$(needs success success)"
check 1 "one failed" "$(needs success failure)"
check 1 "one cancelled" "$(needs success cancelled)"
check 1 "skipped without permission" "$(needs success skipped)"
check 0 "skipped with permission" "$(needs success skipped)" "job2"
check 1 "permission for another job only" "$(needs success skipped)" "job1"
check 1 "permission does not cover a failure" "$(needs success failure)" "job2"
check 1 "permission does not cover a cancellation" "$(needs success cancelled)" "job2"
check 1 "permission is by whole name" "$(needs success skipped)" "job"
check 1 "empty needs" "{}"
check 1 "no needs at all" ""
check 1 "not JSON" "not json"
check 1 "unknown result" "$(needs success neutral)"

# check-needs against a small workflow.
cat >"${work}/wf.yml" <<'YAML'
name: t
jobs:
  a:
    runs-on: x
  b:
    needs: [a]
    runs-on: x
  publish:
    runs-on: x
  summary:
    needs: [a, b]
    if: always()
    runs-on: x
YAML
check_needs() {
    local want="$1" name="$2" got=0
    shift 2
    bash "${script}" check-needs "$@" >"${work}/out" 2>&1 || got=$?
    if [[ "${got}" -eq "${want}" ]]; then
        echo "ok   ${name}"
        pass=$((pass + 1))
    else
        echo "FAIL ${name}: exit ${got}, want ${want}"
        sed 's/^/     /' "${work}/out"
        fail=$((fail + 1))
    fi
}
check_needs 0 "check-needs: excluded job may be missing" "${work}/wf.yml" summary publish
check_needs 1 "check-needs: missing job is reported" "${work}/wf.yml" summary
check_needs 1 "check-needs: summary without needs" "${work}/wf.yml" a
check_needs 2 "check-needs: missing workflow" "${work}/none.yml" summary

# The real workflow: CI Summary needs every CI job except the image publishing
# jobs, which run only on pushes to main.
here="$(cd "$(dirname "$0")/.." && pwd)"
check_needs 0 "ci.yml: CI Summary needs every gating job" "${here}/.github/workflows/ci.yml" ci build-images merge-images

echo "${pass} passed, ${fail} failed"
[[ "${fail}" -eq 0 ]]
