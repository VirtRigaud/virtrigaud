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

# release-checksums.sh DIR
#
# Writes DIR/checksums.txt: the SHA-256 of every file in DIR, by file name,
# in byte order of the names, so that users can run
# `sha256sum --check --ignore-missing checksums.txt` in a directory of
# downloaded release files. DIR must hold the release files exactly as they
# are published: regular files only, no subdirectories, no hidden files.
# checksums.txt and its signature bundle are never listed.

set -euo pipefail

if [[ $# -ne 1 || ! -d "$1" ]]; then
    echo "usage: $0 DIR" >&2
    exit 2
fi
cd "$1"

export LC_ALL=C
files=()
for f in * .*; do
    case "${f}" in
        . | .. | '*' | '.*') continue ;;
        checksums.txt | checksums.txt.bundle) continue ;;
    esac
    if [[ "${f}" == .* ]]; then
        echo "error: hidden file '${f}' in the release directory" >&2
        exit 1
    fi
    if [[ -L "${f}" || ! -f "${f}" ]]; then
        echo "error: '${f}' is not a regular file; release files are published flat" >&2
        exit 1
    fi
    files+=("${f}")
done

if [[ ${#files[@]} -eq 0 ]]; then
    echo "error: no release files in $1" >&2
    exit 1
fi

sha256sum -- "${files[@]}" > checksums.txt
echo "checksums.txt lists ${#files[@]} files"
