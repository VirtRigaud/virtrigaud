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

# fetch-pinned.sh: download a file and accept it only if its SHA-256 is the
# pinned one (development builds only: the launcher toolchain and the static
# qemu-img sources).
#
#   hack/fetch-pinned.sh URL SHA256 DEST [MIRROR_URL...]
#
# Each attempt tries URL and then the mirrors in order. The pin is the same for
# all of them, so a mirror can only supply the identical file.
#
# DEST is written only with verified content: each download goes to
# DEST.part, checks the SHA-256 and moves it into place only on a match. A
# mismatch is never accepted: the file is deleted and the next source or
# attempt is tried (a truncated or substituted response from the server).
# When DEST already exists and matches, nothing is downloaded; when it exists
# and does not match, it is deleted and downloaded again.
#
# FETCH_ATTEMPTS (default 3) bounds the attempts; FETCH_CONNECT_TIMEOUT
# (default 30 s) bounds each connection, so an unreachable host fails in
# minutes rather than stalling the job; FETCH_BACKOFF (default 15 s) is the
# wait before the second attempt, doubled before the third, and so on.
#
# Exit codes: 0 verified file at DEST, 1 no verified file after all attempts,
# 2 usage error.
set -euo pipefail

if [[ $# -lt 3 ]]; then
    sed -n '16,38p' "$0" >&2
    exit 2
fi
url="$1"
want="$2"
dest="$3"
sources=("${url}" "${@:4}")
if [[ ! "${want}" =~ ^[0-9a-f]{64}$ ]]; then
    echo "fetch-pinned: ${want} is not a SHA-256" >&2
    exit 2
fi
attempts="${FETCH_ATTEMPTS:-3}"
connect_timeout="${FETCH_CONNECT_TIMEOUT:-30}"
backoff="${FETCH_BACKOFF:-15}"
if [[ ! "${attempts}" =~ ^[1-9][0-9]*$ ]] || [[ ! "${connect_timeout}" =~ ^[1-9][0-9]*$ ]] ||
    [[ ! "${backoff}" =~ ^[0-9]+$ ]]; then
    echo "fetch-pinned: FETCH_ATTEMPTS and FETCH_CONNECT_TIMEOUT must be positive integers, FETCH_BACKOFF a whole number" >&2
    exit 2
fi

sha() { sha256sum "$1" | cut -d' ' -f1; }

if [[ -f "${dest}" ]]; then
    if [[ "$(sha "${dest}")" == "${want}" ]]; then
        echo "fetch-pinned: $(basename "${dest}") verified (already present)"
        exit 0
    fi
    echo "fetch-pinned: $(basename "${dest}") does not match its pin; downloading again" >&2
    rm -f "${dest}"
fi

mkdir -p "$(dirname "${dest}")"
part="${dest}.part"
for ((i = 1; i <= attempts; i++)); do
    for source in "${sources[@]}"; do
        rm -f "${part}"
        echo "fetch-pinned: downloading ${source} (attempt ${i} of ${attempts})"
        if ! curl -fsSL --connect-timeout "${connect_timeout}" \
            --max-time 1800 -o "${part}" "${source}"; then
            echo "fetch-pinned: download failed: ${source}" >&2
            continue
        fi
        got="$(sha "${part}")"
        if [[ "${got}" == "${want}" ]]; then
            mv "${part}" "${dest}"
            echo "fetch-pinned: $(basename "${dest}") verified"
            exit 0
        fi
        echo "fetch-pinned: SHA-256 mismatch for ${source}: got ${got}, want ${want}; discarded" >&2
    done
    rm -f "${part}"
    if ((i < attempts)); then
        sleep $((backoff * i))
    fi
done
echo "fetch-pinned: no verified copy of ${url} from ${#sources[@]} source(s) after ${attempts} attempt(s)" >&2
exit 1
