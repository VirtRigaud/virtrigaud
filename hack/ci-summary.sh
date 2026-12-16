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

# ci-summary.sh: decide the result of the CI Summary job, the one stable
# check name that branch rules can require for the CI workflow.
#
#   NEEDS='<toJSON(needs)>' MAY_SKIP='job job' hack/ci-summary.sh
#   hack/ci-summary.sh check-needs WORKFLOW SUMMARY_JOB EXCLUDED...
#
# Without arguments: NEEDS is the JSON of the summary job's `needs` context.
# Every job must have succeeded. A job named in MAY_SKIP may also be skipped,
# because its own `if:` skips it on some events; any other skipped job, and
# any failed or cancelled job, fails the summary. An empty NEEDS fails too.
#
# check-needs: fails unless SUMMARY_JOB in WORKFLOW needs every other job of
# the workflow, except the EXCLUDED ones, so a new job cannot be left out of
# the summary by accident.
#
# Exit codes: 0 success, 1 a job did not pass (or a job is missing from
# needs), 2 usage error.
set -euo pipefail

usage() {
    sed -n '16,32p' "$0" >&2
    exit 2
}

# job_ids WORKFLOW: the ids of the jobs in WORKFLOW (two-space indented keys
# under the top-level "jobs:").
job_ids() {
    awk '/^jobs:/ { in_jobs = 1; next }
         in_jobs && /^[^ #]/ { in_jobs = 0 }
         in_jobs && /^  [A-Za-z0-9_-]+:[[:space:]]*$/ { sub(/^  /, ""); sub(/:.*/, ""); print }' "$1"
}

# needs_of WORKFLOW JOB: the job ids in JOB's one-line "needs: [...]".
needs_of() {
    awk -v job="  $2:" '$0 == job { in_job = 1; next }
         in_job && /^  [A-Za-z0-9_-]+:/ { exit }
         in_job && /^    needs:/ { sub(/^    needs:[[:space:]]*\[/, ""); sub(/\].*/, ""); gsub(/[[:space:],]+/, "\n"); print; exit }' "$1" |
        sed '/^$/d'
}

if [[ "${1:-}" == "check-needs" ]]; then
    [[ $# -ge 3 ]] || usage
    workflow="$2"
    summary="$3"
    shift 3
    [[ -f "${workflow}" ]] || { echo "ci-summary: ${workflow}: no such file" >&2; exit 2; }
    excluded=" ${summary} $* "
    needs=" $(needs_of "${workflow}" "${summary}" | tr '\n' ' ') "
    if [[ "${needs}" == "  " ]]; then
        echo "ci-summary: job ${summary} has no one-line needs list in ${workflow}" >&2
        exit 1
    fi
    missing=0
    while read -r job; do
        [[ "${excluded}" == *" ${job} "* ]] && continue
        if [[ "${needs}" != *" ${job} "* ]]; then
            echo "ci-summary: job ${job} is not in the needs of ${summary}" >&2
            missing=1
        fi
    done < <(job_ids "${workflow}")
    exit "${missing}"
fi

[[ $# -eq 0 ]] || usage
command -v jq >/dev/null || { echo "ci-summary: jq is required" >&2; exit 2; }

results="$(jq -r 'to_entries[] | "\(.key) \(.value.result)"' <<<"${NEEDS:-}" | LC_ALL=C sort)" || {
    echo "ci-summary: NEEDS is not the JSON of a needs context" >&2
    exit 1
}
if [[ -z "${results}" ]]; then
    echo "ci-summary: no job results" >&2
    exit 1
fi

may_skip=" ${MAY_SKIP:-} "
status=0
while read -r job result; do
    case "${result}" in
    success)
        echo "ok      ${job}"
        ;;
    skipped)
        if [[ "${may_skip}" == *" ${job} "* ]]; then
            echo "skipped ${job} (allowed)"
        else
            echo "FAILED  ${job}: skipped, and it may not be"
            status=1
        fi
        ;;
    *)
        echo "FAILED  ${job}: ${result}"
        status=1
        ;;
    esac
done <<<"${results}"

if [[ "${status}" -ne 0 ]]; then
    echo "CI failed"
else
    echo "CI passed"
fi
exit "${status}"
