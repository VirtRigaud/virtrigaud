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

# release-checksums.sh [--dev] DIR
#
# Writes DIR/checksums.txt: the SHA-256 of every file in DIR, by file name,
# in byte order of the names, so that users can run
# `sha256sum --check --ignore-missing checksums.txt` in a directory of
# downloaded release files. DIR must hold the release files exactly as they
# are published: regular files only, no subdirectories, no hidden files.
# checksums.txt and its signature bundle are never listed.
#
# With --dev, DIR holds the development-preview files of a prerelease and the
# file written is DIR/checksums-dev.txt. It, its signature bundle and the
# provenance (provenance-dev.sigstore.json, which names every listed file)
# are never listed.

set -euo pipefail

sums=checksums.txt
unlisted=(checksums.txt checksums.txt.bundle)
if [[ "${1:-}" == --dev ]]; then
    sums=checksums-dev.txt
    unlisted=(checksums-dev.txt checksums-dev.txt.bundle provenance-dev.sigstore.json)
    shift
fi
if [[ $# -ne 1 || ! -d "$1" ]]; then
    echo "usage: $0 [--dev] DIR" >&2
    exit 2
fi
cd "$1"

export LC_ALL=C
files=()
for f in * .*; do
    case "${f}" in
        . | .. | '*' | '.*') continue ;;
    esac
    [[ " ${unlisted[*]} " != *" ${f} "* ]] || continue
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

sha256sum -- "${files[@]}" > "${sums}"
echo "${sums} lists ${#files[@]} files"
