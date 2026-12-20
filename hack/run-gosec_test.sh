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

# Regression tests for hack/run-gosec.sh. Each case replaces gosec with a stub
# that writes a given report and exits with a given status.

set -euo pipefail

script="$(cd "$(dirname "$0")" && pwd)/run-gosec.sh"
work="$(mktemp -d)"
tmp="$(dirname "${work}")"
trap 'rm -rf "${work}"' EXIT

pass=0
fail=0

cat >"${work}/gosec" <<'STUB'
#!/usr/bin/env bash
while [[ $# -gt 0 ]]; do
    if [[ "$1" == "-out" ]]; then out="$2"; fi
    shift
done
echo "stub gosec log line"
if [[ -n "${STUB_PWD_FILE:-}" ]]; then pwd >"${STUB_PWD_FILE}"; fi
sleep "${STUB_SLEEP:-0}"
if [[ -n "${STUB_REPORT+x}" ]]; then printf '%s' "${STUB_REPORT}" >"${out}"; fi
exit "${STUB_STATUS:-0}"
STUB
chmod +x "${work}/gosec"

# expect WANT TEXT DESCRIPTION [ENV=VALUE...]: run the check with the stub; it
# must exit with WANT and print TEXT.
expect() {
    local want="$1" text="$2" desc="$3" got=0 out
    shift 3
    out="$(env GOSEC="${work}/gosec" GOSEC_REPORT="${work}/r.sarif" "$@" "${script}" 2>&1)" || got=$?
    if [[ "${got}" -eq "${want}" && "${out}" == *"${text}"* ]]; then
        pass=$((pass + 1))
        echo "ok   ${desc}"
    else
        fail=$((fail + 1))
        echo "FAIL ${desc}: exit ${got}, want ${want} and \"${text}\"; output:" >&2
        echo "${out}" >&2
    fi
}

clean='{"runs":[{"results":[]}]}'
result() { # LEVEL_JSON: a report with one finding
    echo "{\"runs\":[{\"results\":[{\"ruleId\":\"G402\",$1\"message\":{\"text\":\"bad TLS\"},\"locations\":[{\"physicalLocation\":{\"artifactLocation\":{\"uri\":\"a/b.go\"},\"region\":{\"startLine\":7}}}]}]}]}"
}

expect 0 "no findings" "a clean report passes" STUB_REPORT="${clean}"
# gosec writes a space after the colon; a search for "level":"error" missed it.
expect 1 "a/b.go:7: G402 (error): bad TLS" "a finding fails, as gosec formats it" \
    STUB_STATUS=1 STUB_REPORT="$(result '"level": "error",')"
expect 1 "a/b.go:7: G402 (error): bad TLS" "a finding fails in compact JSON" \
    STUB_STATUS=1 STUB_REPORT="$(result '"level":"error",')"
expect 1 "1 finding(s)" "a warning fails" STUB_STATUS=1 STUB_REPORT="$(result '"level": "warning",')"
expect 1 "1 finding(s)" "a finding fails even when gosec exits 0" STUB_REPORT="$(result '"level": "error",')"
expect 1 "the scan is incomplete" "a failed scan with an empty report fails" STUB_STATUS=1 STUB_REPORT="${clean}"
expect 1 "wrote no report" "an empty report file fails" STUB_REPORT=""
expect 1 "is not a SARIF report" "a truncated report fails" STUB_STATUS=1 STUB_REPORT='{"runs":[{"resu'
expect 1 "is not a SARIF report" "a report without runs fails" STUB_REPORT='{"runs":[]}'
expect 1 "is not a SARIF report" "a report without results fails" STUB_REPORT='{"runs":[{}]}'
expect 1 "did not finish within" "a timeout fails" GOSEC_TIMEOUT=0.2s STUB_SLEEP=5 STUB_REPORT="${clean}"
expect 1 "too long for gosec's package loader" "a failure from a file list over the limit names the cause" \
    GOSEC_LIST_LIMIT=1000 STUB_STATUS=1 STUB_REPORT="${clean}"
expect 0 "no findings" "a clean scan is not affected by the limit" GOSEC_LIST_LIMIT=1000 STUB_REPORT="${clean}"
expect 0 "no findings" "the scan runs from a short path" STUB_PWD_FILE="${work}/pwd" STUB_REPORT="${clean}"
if [[ "$(cat "${work}/pwd")" != */r || "$(wc -c <"${work}/pwd")" -gt $((${#tmp} + 24)) ]]; then
    fail=$((fail + 1))
    echo "FAIL the scan ran from $(cat "${work}/pwd")" >&2
fi
printf '%s' "${clean}" >"${work}/r.sarif"
expect 1 "wrote no report" "the report of an earlier run is not used" STUB_STATUS=0

echo "run-gosec tests: ${pass} passed, ${fail} failed"
[[ "${fail}" -eq 0 ]]
