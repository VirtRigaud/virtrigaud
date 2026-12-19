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

# Regression tests for hack/fetch-pinned.sh against a local HTTP server on
# 127.0.0.1 (no external network).

set -euo pipefail

script="$(cd "$(dirname "$0")" && pwd)/fetch-pinned.sh"
work="$(mktemp -d)"
server_pid=""
cleanup() {
    [[ -n "${server_pid}" ]] && kill "${server_pid}" 2>/dev/null || true
    rm -rf "${work}"
}
trap cleanup EXIT

pass=0
fail=0
export FETCH_BACKOFF=0 FETCH_CONNECT_TIMEOUT=5

# The server serves /good (the pinned content), /bad (other content), and
# /flaky (other content on the first request, the pinned content after).
mkdir -p "${work}/srv"
printf 'pinned content\n' > "${work}/good"
want="$(sha256sum "${work}/good" | cut -d' ' -f1)"
cat > "${work}/server.py" <<'PY'
import http.server, sys
good = open(sys.argv[2], 'rb').read()
count = {'flaky': 0}
class H(http.server.BaseHTTPRequestHandler):
    def log_message(self, *a): pass
    def do_GET(self):
        if self.path == '/good':
            body = good
        elif self.path == '/bad':
            body = b'substituted content\n'
        elif self.path == '/flaky':
            count['flaky'] += 1
            body = b'truncated' if count['flaky'] == 1 else good
        else:
            self.send_response(404); self.end_headers(); return
        self.send_response(200)
        self.send_header('Content-Length', str(len(body)))
        self.end_headers()
        self.wfile.write(body)
s = http.server.HTTPServer(('127.0.0.1', 0), H)
open(sys.argv[1], 'w').write(str(s.server_address[1]))
s.serve_forever()
PY
python3 -I "${work}/server.py" "${work}/port" "${work}/good" &
server_pid=$!
for _ in $(seq 50); do [[ -s "${work}/port" ]] && break; sleep 0.1; done
base="http://127.0.0.1:$(cat "${work}/port")"

# check WANT NAME [ENV=...] -- ARGS: run the script and compare its exit status.
check() {
    local want_rc="$1" name="$2" got=0
    shift 2
    env "$@" >"${work}/out" 2>&1 || got=$?
    if [[ "${got}" -eq "${want_rc}" ]]; then
        echo "ok   ${name}"
        pass=$((pass + 1))
    else
        echo "FAIL ${name}: exit ${got}, want ${want_rc}"
        sed 's/^/     /' "${work}/out"
        fail=$((fail + 1))
    fi
}
# expect NAME CONDITION...: record a condition on the files.
expect() {
    local name="$1"
    shift
    if "$@"; then
        echo "ok   ${name}"
        pass=$((pass + 1))
    else
        echo "FAIL ${name}"
        fail=$((fail + 1))
    fi
}

d="${work}/dl"
check 0 "verified download" bash "${script}" "${base}/good" "${want}" "${d}/a"
expect "verified file in place" cmp -s "${d}/a" "${work}/good"
expect "no partial file left" test ! -e "${d}/a.part"

check 1 "substituted content is refused" FETCH_ATTEMPTS=2 bash "${script}" "${base}/bad" "${want}" "${d}/b"
expect "nothing kept after a mismatch" test ! -e "${d}/b"
expect "no partial file after a mismatch" test ! -e "${d}/b.part"

check 0 "a later attempt that matches is accepted" FETCH_ATTEMPTS=2 bash "${script}" "${base}/flaky" "${want}" "${d}/c"
expect "the accepted file is the pinned content" cmp -s "${d}/c" "${work}/good"

check 1 "one attempt only: a bad first response fails" FETCH_ATTEMPTS=1 bash "${script}" "${base}/bad" "${want}" "${d}/c1"

check 1 "HTTP error fails" FETCH_ATTEMPTS=1 bash "${script}" "${base}/missing" "${want}" "${d}/e"
expect "nothing kept after an HTTP error" test ! -e "${d}/e"

check 1 "unreachable host fails" FETCH_ATTEMPTS=1 bash "${script}" "http://127.0.0.1:1/x" "${want}" "${d}/f"

check 0 "a mirror is used when the first host is unreachable" FETCH_ATTEMPTS=1 bash "${script}" "http://127.0.0.1:1/x" "${want}" "${d}/m1" "${base}/good"
expect "the mirror's file is the pinned content" cmp -s "${d}/m1" "${work}/good"
check 0 "a mirror is used when the first host serves other content" FETCH_ATTEMPTS=1 bash "${script}" "${base}/bad" "${want}" "${d}/m2" "${base}/missing" "${base}/good"
expect "the accepted mirror file is the pinned content" cmp -s "${d}/m2" "${work}/good"
check 1 "a mirror serving other content is refused" FETCH_ATTEMPTS=1 bash "${script}" "http://127.0.0.1:1/x" "${want}" "${d}/m3" "${base}/bad"
expect "nothing kept after a mirror mismatch" test ! -e "${d}/m3"
expect "no partial file after a mirror mismatch" test ! -e "${d}/m3.part"

# An existing file is reused only if it matches; the server is not needed.
cp "${work}/good" "${d}/g"
check 0 "existing verified file is reused" bash "${script}" "http://127.0.0.1:1/x" "${want}" "${d}/g"
printf 'corrupted\n' > "${d}/h"
check 0 "existing corrupted file is replaced" bash "${script}" "${base}/good" "${want}" "${d}/h"
expect "the replacement is the pinned content" cmp -s "${d}/h" "${work}/good"
printf 'corrupted\n' > "${d}/i"
check 1 "existing corrupted file with no good source fails" FETCH_ATTEMPTS=1 bash "${script}" "${base}/bad" "${want}" "${d}/i"
expect "the corrupted file is removed" test ! -e "${d}/i"

check 2 "missing arguments" bash "${script}" "${base}/good"
check 2 "malformed pin" bash "${script}" "${base}/good" "abc" "${d}/j"
check 2 "malformed attempts" FETCH_ATTEMPTS=0 bash "${script}" "${base}/good" "${want}" "${d}/k"

echo "${pass} passed, ${fail} failed"
[[ "${fail}" -eq 0 ]]
