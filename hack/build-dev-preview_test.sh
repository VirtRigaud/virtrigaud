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
cp "${here}/build-dev-preview.sh" "${here}/tree-changes.sh" "${here}/commit-checkout.sh" "${here}/release-tag.sh" "${here}/module-versions.sh" "${repo}/hack/"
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
check 1 "--require-clean does not make a stable version acceptable" bdp --require-clean v0.4.3 "${work}/o2b"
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

# --require-clean refuses a dirty tree (before any build); an untracked file
# is dirty because the Go toolchain stamps it as modified too.
touch "${repo}/untracked"
check 1 "--require-clean refuses an untracked file" bdp --require-clean v0.5.0-beta.1 "${work}/o6"
says "clean checkout" "the refusal says what is needed"
rm "${repo}/untracked"
echo changed >>"${repo}/go.mod"
check 1 "--require-clean refuses a modified file" bdp --require-clean v0.5.0-beta.1 "${work}/o7"
(cd "${repo}" && git checkout -q -- go.mod)
# git settings and index flags that hide a change from a plain git status.
git -C "${repo}" config status.showUntrackedFiles no
touch "${repo}/planted.go"
check 1 "--require-clean refuses an untracked file hidden by status.showUntrackedFiles=no" bdp --require-clean v0.5.0-beta.1 "${work}/o6a"
says "clean checkout" "the refusal is the tree's"
rm "${repo}/planted.go"
git -C "${repo}" config --unset status.showUntrackedFiles
for flag in assume-unchanged skip-worktree; do
    git -C "${repo}" update-index "--${flag}" go.mod
    echo >>"${repo}/go.mod"
    check 1 "--require-clean refuses a modified file hidden by --${flag}" bdp --require-clean v0.5.0-beta.1 "${work}/o6b"
    says "clean checkout" "the refusal is the tree's (--${flag})"
    git -C "${repo}" update-index "--no-${flag}" go.mod
    git -C "${repo}" checkout -q -- go.mod
done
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


mk "${work}/f" "${base[@]}" extra=x
check 1 "--compare: a file only one side has fails" bdp --compare "${work}/a" "${work}/f"
says "first difference: extra" "--compare: names the file only one side has"
says "absent" "--compare: says which side lacks it"

mk "${work}/g" "${base[@]}" qemu-img=q
mk "${work}/h" "${base[@]}" qemu-img=q
check 1 "--compare: refuses directories holding qemu-img, even identical ones" bdp --compare "${work}/g" "${work}/h"

# A listed digest that does not match the file (a swapped binary) fails.
mk "${work}/t1" "${base[@]}"
printf 'swapped\n' >"${work}/t1/manager-dev-linux-amd64"
check 1 "--compare: a binary that does not match its checksum fails" bdp --compare "${work}/a" "${work}/t1"
says "do not match" "--compare: says the files do not match the checksums"

# An unlisted extra file fails, whichever side holds it.
mk "${work}/t2" "${base[@]}"
printf 'x\n' >"${work}/t2/unlisted"
check 1 "--compare: an unlisted extra file fails" bdp --compare "${work}/a" "${work}/t2"
says "exactly the files" "--compare: says the file set differs from the list"
check 1 "--compare: an unlisted extra file fails on the first side too" bdp --compare "${work}/t2" "${work}/a"

# A listed file that is absent fails.
mk "${work}/t3" "${base[@]}"
rm "${work}/t3/BUILD-INFO-dev.txt"
check 1 "--compare: a listed file that is absent fails" bdp --compare "${work}/a" "${work}/t3"

# Directories without the programs fail even when identical.
mk "${work}/t4" BUILD-INFO-dev.txt=info
mk "${work}/t5" BUILD-INFO-dev.txt=info
check 1 "--compare: two directories without the programs fail" bdp --compare "${work}/t4" "${work}/t5"
says "is missing" "--compare: names the missing program"
mk "${work}/t6" manager-dev-linux-amd64=m
mk "${work}/t7" manager-dev-linux-amd64=m
check 1 "--compare: a partial program set fails" bdp --compare "${work}/t6" "${work}/t7"

# A directory is not compared with itself, nor with a link to itself.
check 1 "--compare: a directory with itself fails" bdp --compare "${work}/a" "${work}/a"
says "same directory" "--compare: says the directories are the same"
ln -s "${work}/a" "${work}/a-link"
check 1 "--compare: a directory with a symlink to it fails" bdp --compare "${work}/a" "${work}/a-link"
check 1 "--compare: a symlink to a directory with the directory fails" bdp --compare "${work}/a-link" "${work}/a"

# Subdirectories and symlinked files fail.
mk "${work}/t8" "${base[@]}"
mkdir "${work}/t8/sub"
check 1 "--compare: a subdirectory fails" bdp --compare "${work}/a" "${work}/t8"
mk "${work}/t9" "${base[@]}"
rm "${work}/t9/BUILD-INFO-dev.txt"
ln -s ../a/BUILD-INFO-dev.txt "${work}/t9/BUILD-INFO-dev.txt"
check 1 "--compare: a symlinked file fails" bdp --compare "${work}/a" "${work}/t9"
mk "${work}/t10" "${base[@]}"
printf 'bad line\n' >>"${work}/t10/checksums-dev.txt"
check 1 "--compare: a malformed checksums-dev.txt fails" bdp --compare "${work}/a" "${work}/t10"

rm -f "${work}/b/checksums-dev.txt"
check 1 "--compare: a directory without checksums-dev.txt fails" bdp --compare "${work}/a" "${work}/b"
check 1 "--compare: a missing directory fails" bdp --compare "${work}/a" "${work}/missing"
mkdir "${work}/empty"
: >"${work}/empty/checksums-dev.txt"
check 1 "--compare: nothing to compare fails" bdp --compare "${work}/empty" "${work}/empty"

# --- --check-dir: no subdirectory -------------------------------------------
rm -rf "${work}/bad"
mkdir -p "${work}/bad/sub"
touch "${work}/bad/sub/qemu-img"
check 1 "--check-dir refuses a subdirectory holding qemu-img" bdp --check-dir "${work}/bad"
rm -rf "${work}/bad"
mkdir -p "${work}/bad/.hidden"
check 1 "--check-dir refuses a hidden subdirectory" bdp --check-dir "${work}/bad"

# --- the environment is pinned, including what `go env -w` would set -------
# A stub go reports the pinned version and a non-empty GOFLAGS, as a
# GOENV file would supply; the script must set GOENV=off and refuse.
mkdir "${work}/stubbin"
cat >"${work}/stubbin/go" <<STUB
#!/usr/bin/env bash
echo "\${GOENV:-unset}" >"${work}/stub-goenv"
if [[ "\$1 \$2" == "env GOVERSION" ]]; then echo "go${want_go}"; exit 0; fi
if [[ "\$1" == env ]]; then var="STUB_\$2"; echo "\${!var:-}"; exit 0; fi
exit 1
STUB
chmod +x "${work}/stubbin/go"
PATH="${work}/stubbin:${PATH}" STUB_GOFLAGS=-mod=mod check 1 "a non-empty go env GOFLAGS is refused" bdp v0.5.0-beta.1 "${work}/o8"
says "GOFLAGS" "the refusal names GOFLAGS"
check 0 "the script runs go with GOENV=off" test "$(cat "${work}/stub-goenv")" = off
PATH="${work}/stubbin:${PATH}" STUB_GOEXPERIMENT=boringcrypto check 1 "a non-empty go env GOEXPERIMENT is refused" bdp v0.5.0-beta.1 "${work}/o9"
PATH="${work}/stubbin:${PATH}" STUB_GOFIPS140=v1.0.0 check 1 "a non-empty go env GOFIPS140 is refused" bdp v0.5.0-beta.1 "${work}/o10"

# --- --require-clean refuses gitignored Go sources ---------------------------
printf 'ignored_gen.go\n' >"${repo}/.gitignore"
(cd "${repo}" && git add .gitignore && git commit -q -m ignore)
mkdir -p "${repo}/cmd/x"
echo 'package main' >"${repo}/cmd/x/ignored_gen.go"
check 1 "--require-clean refuses a gitignored Go source under cmd" bdp --require-clean v0.5.0-beta.1 "${work}/o11"
says "gitignored" "the refusal names the gitignored source"
rm "${repo}/cmd/x/ignored_gen.go"
printf '*.go\n' >"${repo}/.git/info/exclude"
echo 'package main' >"${repo}/cmd/x/planted.go"
check 1 "--require-clean refuses a Go source hidden by .git/info/exclude" bdp --require-clean v0.5.0-beta.1 "${work}/o12"
says "cmd/x/planted.go" "the refusal names the hidden source"
git -C "${repo}" add -f cmd/x/planted.go
check 1 "--require-clean refuses it when it is added to the index" bdp --require-clean v0.5.0-beta.1 "${work}/o13"
says "cmd/x/planted.go" "the refusal names the added source"
git -C "${repo}" rm -q --cached cmd/x/planted.go
rm "${repo}/cmd/x/planted.go"
: >"${repo}/.git/info/exclude"

# --- git failing is not a clean tree -----------------------------------------
cp "${repo}/.git/index" "${work}/index"
echo garbage >"${repo}/.git/index"
echo >>"${repo}/go.mod"
check 1 "a tree whose index git cannot read is refused" bdp --require-clean v0.5.0-beta.1 "${work}/o14"
says "cannot compare the working tree" "the refusal says git failed"
check 1 "... also without --require-clean" bdp v0.5.0-beta.1 "${work}/o15"
says "cannot compare the working tree" "the refusal says git failed (without --require-clean)"
cp "${work}/index" "${repo}/.git/index"
git -C "${repo}" checkout -q -- go.mod

# --- a tree without changes is built from the commit alone -------------------
# A stub go "builds" by recording the files, the line endings and the tags of
# the directory it runs in.
cat >"${work}/stubbin/go" <<STUB
#!/usr/bin/env bash
case "\$1 \$2" in
"env GOVERSION") echo "go${want_go}" ;;
env*) ;;
build*)
    { ls -A | grep -v -x .git; cat data.txt; echo "tags: \$(git tag | wc -l)"; } >"${work}/built"
    # As the Go toolchain does.
    if [[ -n "\$(git status --porcelain)" ]]; then echo true; else echo false; fi >"${work}/modified"
    while [[ "\$1" != -o ]]; do shift; done
    echo program >"\$2"
    ;;
"version -m") printf '\\tbuild\\t-tags=virtrigaud_dev\\n\\tbuild\\tvcs.revision=%s\\n\\tbuild\\tvcs.modified=%s\\n' "\$(git -C "${repo}" rev-parse HEAD)" "\$(cat "${work}/modified")" ;;
*) exit 1 ;;
esac
STUB
printf 'line\n' >"${repo}/data.txt"
git -C "${repo}" add data.txt
git -C "${repo}" commit -q -m data
git -C "${repo}" tag v0.5.0-beta.1
printf '%s\n' .gitignore data.txt go.mod hack line "tags: 0" >"${work}/want"
stubbed() { PATH="${work}/stubbin:${PATH}" bdp "$@"; }
same() { diff "${work}/want" "${work}/built"; }
check 0 "a clean tree is built" stubbed v0.5.0-beta.1 "${work}/p1"
check 0 "it is built from the commit's files, without the repository's tags" same
says_info() { grep -q -x "$1" "$2/BUILD-INFO-dev.txt"; }
check 0 "it is recorded as clean" says_info "dirty: false" "${work}/p1"
# An edit that a clean filter in .git hides from every comparison.
printf 'data.txt filter=hide\n' >"${repo}/.git/info/attributes"
git -C "${repo}" config filter.hide.clean "cat >/dev/null; echo line"
printf 'edited\n' >"${repo}/data.txt"
check 0 "a tree whose edit a filter hides is built" stubbed --require-clean v0.5.0-beta.1 "${work}/p2"
check 0 "it is built from the commit's files" same
rm "${repo}/.git/info/attributes"
git -C "${repo}" config --unset filter.hide.clean
git -C "${repo}" checkout -q -- data.txt
# Attributes of the user, which are not configuration.
mkdir -p "${work}/xdg/git"
printf '*.txt text eol=crlf\n' >"${work}/xdg/git/attributes"
XDG_CONFIG_HOME="${work}/xdg" check 0 "a clean tree is built with user attributes" stubbed --require-clean v0.5.0-beta.1 "${work}/p3"
check 0 "the user's attributes do not change its files" same
git -C "${repo}" worktree add -q "${work}/linked"
check 0 "a clean linked worktree is built" env PATH="${work}/stubbin:${PATH}" bash "${work}/linked/hack/build-dev-preview.sh" --require-clean v0.5.0-beta.1 "${work}/p4"
check 0 "it is built from the commit's files too" same
# A tree with changes is built as it is, and recorded so.
touch "${repo}/planted.go"
check 0 "a dirty tree is built without --require-clean" stubbed v0.5.0-beta.1 "${work}/p5"
check 0 "it is recorded as dirty" says_info "dirty: true" "${work}/p5"
check 0 "it is built in place" grep -q -x planted.go "${work}/built"
# The program must say modified too, whatever hides the change from git.
is_modified() { [[ "$(cat "${work}/modified")" == true ]]; }
check 0 "its programs are stamped modified" is_modified
git -C "${repo}" config status.showUntrackedFiles no
check 0 "a dirty tree is built with status.showUntrackedFiles=no" stubbed v0.5.0-beta.1 "${work}/p6"
check 0 "its programs are stamped modified all the same" is_modified
check 0 "and it is recorded as dirty" says_info "dirty: true" "${work}/p6"
git -C "${repo}" config --unset status.showUntrackedFiles
rm "${repo}/planted.go"
for flag in assume-unchanged skip-worktree; do
    git -C "${repo}" update-index "--${flag}" data.txt
    echo edited >"${repo}/data.txt"
    check 0 "a tree with an edit hidden by --${flag} is built" stubbed v0.5.0-beta.1 "${work}/p-${flag}"
    check 0 "its programs are stamped modified (--${flag})" is_modified
    check 0 "and it is recorded as dirty (--${flag})" says_info "dirty: true" "${work}/p-${flag}"
    git -C "${repo}" update-index "--no-${flag}" data.txt
    git -C "${repo}" checkout -q -- data.txt
done
# An ignored file is not reported as a change: the build must not contain it.
echo planted.go >"${repo}/.git/info/exclude"
touch "${repo}/planted.go"
check 0 "a tree with a file hidden by .git/info/exclude is built" stubbed v0.5.0-beta.1 "${work}/p7"
check 0 "it is built from the commit, without that file" same
rm "${repo}/planted.go"
: >"${repo}/.git/info/exclude"

# --- --check-build -----------------------------------------------------------
head="$(git -C "${repo}" rev-parse HEAD)"
check 2 "usage: --check-build needs a version, a commit and a directory" bdp --check-build v0.5.0-beta.1 "${head}"
check 0 "--check-build accepts a clean build" bdp --check-build v0.5.0-beta.1 "${head}" "${work}/p1"
check 1 "--check-build refuses a dirty build" bdp --check-build v0.5.0-beta.1 "${head}" "${work}/p5"
says "records dirty 'true'" "the refusal says it is dirty"
check 1 "--check-build refuses another version" bdp --check-build v0.5.0-beta.2 "${head}" "${work}/p1"
says "records version" "the refusal names the version"
check 1 "--check-build refuses another commit" bdp --check-build v0.5.0-beta.1 "$(git -C "${repo}" rev-parse HEAD~1)" "${work}/p1"
says "records commit" "the refusal names the commit"
cp -r "${work}/p5" "${work}/p8"
sed -i 's/^dirty: true/dirty: false/' "${work}/p8/BUILD-INFO-dev.txt"
check 1 "--check-build refuses an edited record" bdp --check-build v0.5.0-beta.1 "${head}" "${work}/p8"
says "do not match" "the refusal names the checksums"

echo "${pass} passed, ${fail} failed"
[[ "${fail}" -eq 0 ]]
