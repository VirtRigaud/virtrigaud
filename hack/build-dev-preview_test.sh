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

# Regression tests for hack/build-dev-preview.sh: usage, refusals, the set of
# programs it never ships and --compare. Nothing is built: the refusals under
# test all happen before the first `go build`, in a synthetic repository, and
# --compare runs on synthetic output directories.

set -euo pipefail

here="$(cd "$(dirname "$0")" && pwd)"
work="$(mktemp -d)"
trap 'rm -rf "${work}"' EXIT
export LC_ALL=C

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
# says TEXT DESC: the last command's output (${work}/out) contains TEXT.
says() {
    if grep -q -F -- "$1" "${work}/out"; then
        pass=$((pass + 1))
        echo "ok   $2"
    else
        fail=$((fail + 1))
        echo "FAIL $2: no '$1' in the output"
        sed 's/^/     /' "${work}/out"
    fi
}

# --- synthetic repository ----------------------------------------------------
# The script finds its repository from its own location, so the test copies it
# (with the scripts it calls) into a throwaway git repository.
repo="${work}/repo"
mkdir -p "${repo}/hack"
cp "${here}/build-dev-preview.sh" "${here}/release-tag.sh" "${here}/module-versions.sh" "${repo}/hack/"
[[ ! -f "${here}/release-source-only.txt" ]] || cp "${here}/release-source-only.txt" "${repo}/hack/"
want_go="$(GOTOOLCHAIN=local go env GOVERSION 2>/dev/null || true)"
want_go="${want_go#go}"
[[ -n "${want_go}" ]] || {
    echo "skip: go is not installed"
    exit 0
}
printf 'module example.test/x\n\ngo %s\n' "${want_go}" >"${repo}/go.mod"
(
    cd "${repo}"
    git init -q .
    git config user.email test@example.test
    git config user.name test
    git add -A
    git commit -q -m init
)
bdp() { bash "${repo}/hack/build-dev-preview.sh" "$@"; }

# --- usage, set, refusals ----------------------------------------------------
check 2 "usage: no arguments" bdp
check 2 "usage: a version without an output directory" bdp v0.5.0-beta.1
check 2 "usage: --compare needs two directories" bdp --compare "${work}"
check 2 "usage: --check-dir needs a directory" bdp --check-dir
check 2 "usage: --list takes no argument" bdp --list x
check 1 "a stable version is refused" bdp v0.4.3 "${work}/o1"
check 1 "an invalid version is refused" bdp main "${work}/o2"
check 1 "--release-mode does not make a stable version acceptable" bdp --release-mode v0.4.3 "${work}/o2b"
mkdir -p "${work}/o3" && touch "${work}/o3/x"
check 1 "a non-empty output directory is refused" bdp v0.5.0-beta.1 "${work}/o3"
touch "${work}/o4"
check 1 "an output path that is a file is refused" bdp v0.5.0-beta.1 "${work}/o4"

bdp --list >"${work}/list"
check 0 "--list names five programs" test "$(wc -l <"${work}/list")" -eq 5
if grep -v -E -- '-dev-linux-amd64$' "${work}/list" >"${work}/undev"; then
    fail=$((fail + 1))
    echo "FAIL every program name carries -dev-linux-amd64"
else
    pass=$((pass + 1))
    echo "ok   every program name carries -dev-linux-amd64"
fi
if grep -E '^(qemu-img|cloud-hypervisor|vrtg-launcher|vrtg-helper)' "${work}/list"; then
    fail=$((fail + 1))
    echo "FAIL the set holds no qemu-img, Cloud Hypervisor, launcher or helper"
else
    pass=$((pass + 1))
    echo "ok   the set holds no qemu-img, Cloud Hypervisor, launcher or helper"
fi

# A Go version that is not go.mod's is refused before any build.
printf 'module example.test/x\n\ngo 1.1.1\n' >"${repo}/go.mod"
check 1 "a Go other than go.mod's is refused" bdp v0.5.0-beta.1 "${work}/o5"
says "go1.1.1" "the refusal names the required version"
printf 'module example.test/x\n\ngo %s\n' "${want_go}" >"${repo}/go.mod"

# --release-mode refuses a dirty tree (before any build); an untracked file
# is dirty because the Go toolchain stamps it as modified too.
touch "${repo}/untracked"
check 1 "--release-mode refuses an untracked file" bdp --release-mode v0.5.0-beta.1 "${work}/o6"
says "clean checkout" "the refusal says what is needed"
rm "${repo}/untracked"
echo changed >>"${repo}/go.mod"
check 1 "--release-mode refuses a modified file" bdp --release-mode v0.5.0-beta.1 "${work}/o7"
(cd "${repo}" && git checkout -q -- go.mod)
[[ ! -e "${work}/o6" && ! -e "${work}/o7" ]] || {
    fail=$((fail + 1))
    echo "FAIL a refused build left no output directory"
}

# --- --check-dir -------------------------------------------------------------
mkdir "${work}/ok" "${work}/bad"
touch "${work}/ok/manager-dev-linux-amd64" "${work}/ok/vrtg-agent-dev-linux-amd64"
check 0 "--check-dir accepts the preview set" bdp --check-dir "${work}/ok"
for n in qemu-img qemu-img-static vrtg-launcher vrtg-launcher-selftest vrtg-helper cloud-hypervisor cloud-hypervisor.sha256; do
    rm -rf "${work}/bad"
    mkdir "${work}/bad"
    touch "${work}/bad/${n}"
    check 1 "--check-dir refuses ${n}" bdp --check-dir "${work}/bad"
done
check 1 "--check-dir refuses a missing directory" bdp --check-dir "${work}/missing"

# --- --compare ---------------------------------------------------------------
# mk DIR [name=content ...]: an output directory whose checksums-dev.txt
# lists the given files.
mk() {
    local d="$1"
    shift
    rm -rf "${d}"
    mkdir -p "${d}"
    local kv
    for kv in "$@"; do
        printf '%s\n' "${kv#*=}" >"${d}/${kv%%=*}"
    done
    (cd "${d}" && : >checksums-dev.txt && for f in *; do
        [[ "${f}" == checksums-dev.txt ]] || sha256sum "${f}" >>checksums-dev.txt
    done)
}
base=(manager-dev-linux-amd64=m provider-cloudhypervisor-dev-linux-amd64=p vrtg-dev-linux-amd64=v
    vrtg-agent-dev-linux-amd64=a vrtg-authority-signer-dev-linux-amd64=s BUILD-INFO-dev.txt=info)
mk "${work}/a" "${base[@]}"
mk "${work}/b" "${base[@]}"
check 0 "--compare: identical directories" bdp --compare "${work}/a" "${work}/b"
says "6 files, every digest identical" "--compare: reports the number of files"

mk "${work}/c" "${base[@]}" vrtg-agent-dev-linux-amd64=different
check 1 "--compare: a different program fails" bdp --compare "${work}/a" "${work}/c"
says "first difference: vrtg-agent-dev-linux-amd64" "--compare: names the differing program"

# The first difference is the first program in build order, whatever the
# order of the file.
mk "${work}/d" "${base[@]}" vrtg-agent-dev-linux-amd64=x1 manager-dev-linux-amd64=x2
check 1 "--compare: two differences fail" bdp --compare "${work}/a" "${work}/d"
says "first difference: manager-dev-linux-amd64" "--compare: reports the first program in build order"

mk "${work}/e" "${base[@]}" BUILD-INFO-dev.txt=other
check 1 "--compare: a differing non-program file fails" bdp --compare "${work}/a" "${work}/e"
says "first difference: BUILD-INFO-dev.txt" "--compare: names the differing file"

mk "${work}/f" manager-dev-linux-amd64=m
check 1 "--compare: a file only one side has fails" bdp --compare "${work}/a" "${work}/f"
says "absent" "--compare: says which side lacks it"

mk "${work}/g" "${base[@]}" qemu-img=q
mk "${work}/h" "${base[@]}" qemu-img=q
check 1 "--compare: refuses directories holding qemu-img, even identical ones" bdp --compare "${work}/g" "${work}/h"

rm -f "${work}/b/checksums-dev.txt"
check 1 "--compare: a directory without checksums-dev.txt fails" bdp --compare "${work}/a" "${work}/b"
check 1 "--compare: a missing directory fails" bdp --compare "${work}/a" "${work}/missing"
mkdir "${work}/empty"
: >"${work}/empty/checksums-dev.txt"
check 1 "--compare: nothing to compare fails" bdp --compare "${work}/empty" "${work}/empty"

echo "${pass} passed, ${fail} failed"
[[ "${fail}" -eq 0 ]]
