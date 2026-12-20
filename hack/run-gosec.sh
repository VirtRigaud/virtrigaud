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

# run-gosec.sh
#
# Scan the repository with gosec and fail on any finding. The report is
# written to gosec.sarif (SARIF) for the upload to code scanning.
#
# The check also fails when gosec itself failed: when it timed out, when it
# exited with an error the report does not explain (gosec leaves a package it
# could not load out of the report), and when the report is missing or cannot
# be read. A scan that did not finish is not a clean scan.
#
# To accept a finding, put `// #nosec Gxxx -- reason` on its line. Dismissing
# the alert on GitHub does not remove it from the report.
#
# gosec names every file of a package by its absolute path, and its package
# loader splits a list longer than 16383 bytes. A package whose list is split
# is loaded in parts and looks broken. The scan therefore runs through a
# symbolic link with a short path, wherever the checkout is.
#
# Environment overrides:
#   GOSEC          gosec binary to run; installed at GOSEC_VERSION when unset
#   GOSEC_REPORT   report file                      (default: gosec.sarif)
#   GOSEC_TIMEOUT  time limit, as timeout(1) takes  (default: 600s)
#   GOSEC_LIST_LIMIT  the loader's limit in bytes   (default: 16383)
#
# Exit status: 0 when the scan is clean, 1 otherwise.

set -euo pipefail

# A fixed version, so that a new gosec release cannot change the result of an
# unrelated pull request. Raise it in a change of its own.
GOSEC_VERSION="v2.30.0"

cd "$(dirname "${BASH_SOURCE[0]}")/.."
root="$(pwd -P)"
report="${GOSEC_REPORT:-gosec.sarif}"
limit="${GOSEC_TIMEOUT:-600s}"

work="$(mktemp -d)"
trap 'rm -rf "${work}"' EXIT
short="${work}/r"

fail() {
    echo "run-gosec: $*" >&2
    exit 1
}

command -v jq >/dev/null || fail "jq is required to read the report"

gosec="${GOSEC:-}"
if [[ -z "${gosec}" ]]; then
    GOBIN="${work}" ./hack/retry.sh go install "github.com/securego/gosec/v2/cmd/gosec@${GOSEC_VERSION}"
    gosec="${work}/gosec"
fi

# A report of an earlier run must not be taken for this one's.
rm -f "${report}"

# cd through the link sets PWD to the short path, which gosec and go use.
ln -s "${root}" "${short}"
cd "${short}"

status=0
timeout "${limit}" "${gosec}" \
    -fmt sarif \
    -out "${report}" \
    -exclude-dir=internal/providers/libvirt \
    -exclude-dir=test/integration \
    -exclude-dir=vendor \
    -exclude-dir="$(go env GOPATH)/pkg/mod" \
    -exclude=G104,G204,G304 \
    ./... >"${work}/log" 2>&1 || status=$?

# log_tail: what gosec said, without its line for every package and file.
log_tail() {
    grep -vE 'Checking (package|file): |Import directory: ' "${work}/log" | tail -n 40 >&2 || true
}

# long_packages: each package whose list of files, as gosec names them, is over
# the limit of the package loader.
long_packages() {
    local limit_bytes="${GOSEC_LIST_LIMIT:-16383}"
    go list -f '{{$d := .Dir}}{{range .GoFiles}}{{$.ImportPath}} {{$d}}/{{.}}{{"\n"}}{{end}}' ./... 2>/dev/null |
        awk -v max="${limit_bytes}" 'NF { size[$1] += length($2) + 1 }
            END { for (p in size) if (size[p] > max) printf "%s: %d bytes, the limit is %d\n", p, size[p], max }' || true
}

if [[ "${status}" -eq 124 ]]; then
    log_tail
    fail "gosec did not finish within ${limit}"
fi
if [[ ! -s "${report}" ]]; then
    log_tail
    fail "gosec wrote no report (exit status ${status})"
fi
if ! jq -e '(.runs | type == "array" and length > 0) and all(.runs[]; .results | type == "array")' \
    "${report}" >/dev/null 2>&1; then
    log_tail
    fail "${report} is not a SARIF report with results (gosec exit status ${status})"
fi

findings="$(jq '[.runs[].results[]] | length' "${report}")"
if [[ "${findings}" -gt 0 ]]; then
    jq -r '.runs[].results[]
        | (.locations[0].physicalLocation // {}) as $l
        | "\($l.artifactLocation.uri // "?"):\($l.region.startLine // "?"): \(.ruleId) (\(.level // "warning")): \(.message.text)"' \
        "${report}" >&2
    fail "${findings} finding(s). Fix each one, or accept it with '// #nosec Gxxx -- reason' on its line"
fi
if [[ "${status}" -ne 0 ]]; then
    log_tail
    too_long="$(long_packages)"
    if [[ -n "${too_long}" ]]; then
        echo "${too_long}" >&2
        fail "the scan is incomplete: the list of files of the package(s) above is too long for gosec's package loader. Split the package; the type errors gosec reports are not in the code"
    fi
    fail "gosec failed with exit status ${status} and reported no finding, so the scan is incomplete"
fi

echo "run-gosec: no findings"
