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

# Regression tests for hack/build-host-bundle.sh and
# hack/verify-host-bundle.sh.
#
#   hack/build-host-bundle_test.sh
#       The builder's refusals, which all happen before anything is
#       downloaded or built, in a synthetic repository; and the verifier's
#       refusals by entry, on synthetic trees packed with GNU tar, and with
#       mksquashfs where hack/host-sysext.sh finds one it knows (CI requires
#       it with VRTG_MKSQUASHFS_REQUIRED=1). No program is built but the
#       checking tool, and nothing is mounted.
#   hack/build-host-bundle_test.sh --bundle FILE
#       Tamper with a real bundle, tarball or system extension image, which must pass the verifier in this
#       checkout first: every change must make it fail, for the right reason.
#       For a bundle with the upstream files, also run the agent's collector
#       and the manager's readiness check on its files, with the allow-list the
#       verifier prints (TestHostBundle_Real in internal/controller).
#
# The verifier's checks of the content are tested case by case in
# internal/agent/hostbundle.
set -euo pipefail

here="$(cd "$(dirname "$0")" && pwd)"
work="$(mktemp -d)"
trap 'chmod -R u+rwX "${work}"; rm -rf "${work}"' EXIT
export LC_ALL=C

pass=0
fail=0
ok() {
	pass=$((pass + 1))
	echo "ok   $1"
}
bad() {
	fail=$((fail + 1))
	echo "FAIL $1"
	sed 's/^/     /' "${work}/out"
}
# check WANT TEXT DESC CMD...: CMD exits WANT and says TEXT.
check() {
	local want="$1" text="$2" desc="$3" got=0
	shift 3
	"$@" >"${work}/out" 2>&1 || got=$?
	if [[ "${got}" == "${want}" ]] && grep -q -F -- "${text}" "${work}/out"; then
		ok "${desc}"
	else
		bad "${desc}: exit ${got} (want ${want}), or no '${text}' in the output"
	fi
}
finish() {
	echo "${pass} passed, ${fail} failed"
	[[ "${fail}" -eq 0 ]]
	exit
}

# pack DIR TARBALL [TAR_OPTION...]: the files of DIR as a host bundle is
# packed: sorted, owned by 0:0, one time, plain ustar, gzip without a name.
pack() {
	local dir="$1" out="$2"
	shift 2
	(cd "${dir}" && find . -mindepth 1 -printf '%P\n' | grep -v -x -F -f "${work}/shared" | sort) >"${work}/names"
	(cd "${dir}" && tar --create --format=ustar --no-recursion --owner=0 --group=0 --numeric-owner \
		--mtime=@1700000000 --files-from="${work}/names" "$@") | gzip -n >"${out}"
}
# The directories of a host that a bundle has no entry for.
cat >"${work}/shared" <<'EOF'
usr
usr/lib
usr/lib/systemd
usr/lib/systemd/system
usr/lib/sysusers.d
usr/lib/tmpfiles.d
usr/share
usr/share/doc
EOF

lib=usr/lib/virtrigaud
units=usr/lib/systemd/system
verify() { bash "${here}/verify-host-bundle.sh" "$@"; }

# tamper BASE: every change below to the tree BASE must be refused by its
# entries. The tree is copied for each one.
tamper() {
	local base="$1" t="${work}/t"
	# refused TEXT DESC [TAR_OPTION...]: the tree t is refused with TEXT.
	refused() {
		local text="$1" desc="$2"
		shift 2
		pack "${t}" "${work}/t.tar.gz" "$@"
		check 1 "${text}" "${desc}" verify "${work}/t.tar.gz"
		fresh
	}
	fresh() {
		chmod -R u+rwX "${t}" 2>/dev/null || true
		rm -rf "${t}"
		cp -a "${base}" "${t}"
	}
	fresh
	install -D -m 0711 /dev/null "${t}/${lib}/runtimes/qemu-img/10.1.0/qemu-img"
	refused "qemu-img" "a planted qemu-img is refused"
	chmod 0700 "${t}/${lib}/vrtg-helper"
	refused "vrtg-helper has mode 0700, want 0755" "a wrong mode is refused"
	touch "${t}/${lib}/extra"
	refused "outside the allowlist: ${lib}/extra" "an extra path is refused"
	chmod u+s "${t}/${lib}/vrtg-helper"
	refused "setuid or setgid" "a setuid program is refused"
	chmod g+s "${t}/${lib}/vrtg-helper"
	refused "setuid or setgid" "a setgid program is refused"
	ln -s vrtg-agent "${t}/${lib}/current"
	refused "symbolic or hard link" "an extra symlink is refused"
	ln -sf /etc/passwd "${t}/${units}/vrtg.slice"
	refused "symbolic or hard link" "a listed file replaced by a symlink is refused"
	ln -f "${t}/${units}/vrtg-agent.service" "${t}/${units}/vrtg.slice"
	refused "symbolic or hard link" "a hard link is refused"
	refused "unsafe path name" "a traversal name is refused" --transform "s,^${units}/vrtg.slice\$,../vrtg.slice,"
	refused "unsafe path name" "an absolute name is refused" --absolute-names --transform "s,^${units}/vrtg.slice\$,/etc/vrtg.slice,"
	refused "duplicate entry" "a duplicate entry is refused" --transform "s,^${units}/vrtg-agent.service\$,${units}/vrtg.slice,"
	refused "is owned by 1000:0" "another owner is refused" --owner=1000
	rm "${t}/${units}/vrtg.slice"
	refused "is missing: ${units}/vrtg.slice" "a missing file is refused"
	mkdir -p "${t}/${lib}/dev" && touch "${t}/${lib}/dev/vrtg-launcher-selftest"
	refused "launcher test program" "a launcher test program is refused"
	mkdir -p "${t}/usr/share/virtrigaud/trust" && touch "${t}/usr/share/virtrigaud/trust/host-ca.pem"
	refused "trust configuration" "trust configuration is refused"
	touch "${t}/usr/share/virtrigaud/host.key"
	refused "a key or certificate" "a key is refused"
	mkdir -p "${t}/etc/virtrigaud" && touch "${t}/etc/virtrigaud/helper.json"
	refused "configuration under /etc" "content under /etc is refused"
	mkdir "${t}/${units}/multi-user.target.wants" && ln -s ../vrtg-agent.service "${t}/${units}/multi-user.target.wants/"
	refused "enablement link" "an enablement link is refused"
}

# squash DIR IMAGE [MKSQUASHFS_OPTION...]: the image of DIR, made as the
# builder makes it, or with the given options added.
squash() {
	local dir="$1" out="$2"
	shift 2
	rm -f "${out}"
	if [[ $# -eq 0 ]]; then
		"${here}/host-sysext.sh" "${dir}" 1700000000 "${out}"
	else
		mksquashfs "${dir}" "${out}" -comp gzip -no-fragments -no-duplicates -no-sparse -no-exports -no-hardlinks \
			-root-mode 755 -mkfs-time 1700000000 -all-time 1700000000 -noappend -no-recovery -quiet -no-progress "$@" >&2
	fi
}

# tamper_image BASE: as tamper, for a system extension image of BASE.
tamper_image() {
	local base="$1" t="${work}/t"
	refused() {
		local text="$1" desc="$2"
		shift 2
		squash "${t}" "${work}/t.raw" "$@" 2>"${work}/out" || bad "${desc}: no image"
		check 1 "${text}" "image: ${desc}" verify "${work}/t.raw"
		fresh
	}
	fresh() {
		chmod -R u+rwX "${t}" 2>/dev/null || true
		rm -rf "${t}"
		cp -a "${base}" "${t}"
	}
	fresh
	install -D -m 0711 /dev/null "${t}/${lib}/runtimes/qemu-img/10.1.0/qemu-img"
	refused "qemu-img" "a planted qemu-img is refused"
	chmod 0700 "${t}/${lib}/vrtg-helper"
	refused "vrtg-helper has mode 0700, want 0755" "a wrong mode is refused"
	chmod 0700 "${t}/usr/lib"
	refused "usr/lib has mode 0700, want 0755" "a wrong mode of a host directory is refused"
	touch "${t}/${lib}/extra"
	refused "outside the allowlist: ${lib}/extra" "an extra path is refused"
	mkdir "${t}/opt"
	refused "outside the allowlist: opt" "a path outside /usr is refused"
	chmod u+s "${t}/${lib}/vrtg-helper"
	refused "setuid or setgid" "a setuid program is refused"
	ln -s vrtg-agent "${t}/${lib}/current"
	refused "is a symbolic link" "an extra symlink is refused"
	ln -sf /etc/passwd "${t}/${units}/vrtg.slice"
	refused "is a symbolic link" "a listed file replaced by a symlink is refused"
	rm "${t}/${units}/vrtg.slice"
	mkfifo "${t}/${units}/vrtg.slice"
	refused "is a FIFO" "a FIFO is refused"
	refused "is owned by" "the builder's own user as the owner is refused" -no-xattrs -force-uid 1000 -force-gid 0
	refused "options" "an image with an export table or fragments is refused" -all-root -always-use-fragments -exports
	rm "${t}/usr/lib/extension-release.d/extension-release.virtrigaud-host-dev"
	refused "is missing: usr/lib/extension-release.d/extension-release.virtrigaud-host-dev" "no extension-release file is refused"
	mkdir -p "${t}/etc/virtrigaud" && touch "${t}/etc/virtrigaud/helper.json"
	refused "configuration under /etc" "content under /etc is refused"
	mkdir "${t}/${units}/multi-user.target.wants" && ln -s ../vrtg-agent.service "${t}/${units}/multi-user.target.wants/"
	refused "enablement link" "an enablement link is refused"
	squash "${t}" "${work}/t.raw"
	head -c 4096 /dev/zero >>"${work}/t.raw"
	check 1 "trailing data" "image: data after the file system is refused" verify "${work}/t.raw"
}

if [[ "${1:-}" == --bundle ]]; then
	[[ $# -eq 2 && -f "$2" ]] || {
		echo "usage: $0 [--bundle FILE]" >&2
		exit 2
	}
	check 0 "every check passed" "the real bundle passes" verify "$2"
	[[ "${fail}" -eq 0 ]] || finish
	allow="${work}/allow-list.json"
	allowlist() { bash "${here}/verify-host-bundle.sh" --allow-list "$1" >"${allow}"; }
	check 0 "every check passed" "the verifier prints an allow-list for it, and the rest to stderr" allowlist "$2"
	[[ "${fail}" -eq 0 ]] || finish
	bundle="$(realpath "$2")"
	ready() {
		(cd "${here}/.." && VRTG_HOST_BUNDLE="${bundle}" VRTG_HOST_BUNDLE_ALLOW_LIST="${allow}" \
			go test -tags virtrigaud_dev -count=1 -v -run '^TestHostBundle_Real$' ./internal/controller)
	}
	[[ "${bundle}" == *-without-upstream.* ]] ||
		check 0 "--- PASS: TestHostBundle_Real" "a host with exactly its files is Ready with that allow-list" ready
	real="${work}/real"
	if [[ "${bundle}" == *.raw ]]; then
		# Read by another implementation than the verifier's.
		unsquashfs -no-xattrs -no-progress -quiet -d "${real}" "$2" >/dev/null
		tamper_image "${real}"
		# Only the comparison with the image made again sees the content of
		# the same files stored in another order, with the commit's time.
		epoch="$(git -C "${here}/.." log -1 --format=%ct)"
		echo "${lib}/vrtg-launcher 100" >"${work}/order"
		(cd "${real}" && mksquashfs . "${work}/other.raw" -sort "${work}/order" -comp gzip -no-fragments -no-duplicates -no-sparse \
			-no-exports -no-hardlinks -no-xattrs -all-root -root-mode 755 -mkfs-time "${epoch}" -all-time "${epoch}" \
			-noappend -no-recovery -quiet -no-progress) >&2
		check 1 "differs from the one mksquashfs makes" "image: the same files stored in another order are refused" allowlist "${work}/other.raw"
		if [[ -s "${allow}" ]]; then bad "... but give an allow-list"; else ok "... and give no allow-list"; fi
		printf 'x' >>"${real}/${lib}/vrtg-agent"
		squash "${real}" "${work}/changed.raw"
		check 1 "SHA256SUMS does not have the digest of \"${lib}/vrtg-agent\"" "image: a changed program is refused" verify "${work}/changed.raw"
		finish
	fi
	mkdir "${real}"
	# The verifier just accepted every entry: plain files and directories with
	# relative names.
	tar --extract --gzip --preserve-permissions --no-same-owner --directory "${real}" --file "$2"
	tamper "${real}"
	# A changed program and a fake qemu-img under a listed name pass the entry
	# check, so these two go through the whole verifier.
	printf 'x' >>"${real}/${lib}/vrtg-agent"
	pack "${real}" "${work}/changed.tar.gz"
	check 1 "SHA256SUMS does not have the digest of \"${lib}/vrtg-agent\"" "a changed program is refused" allowlist "${work}/changed.tar.gz"
	if [[ -s "${allow}" ]]; then bad "... but gives an allow-list"; else ok "... and gives no allow-list"; fi
	printf 'qemu-img version 10.1.0\n' >"${real}/${lib}/vrtg-launcher"
	pack "${real}" "${work}/changed.tar.gz"
	check 1 "a file holds qemu-img: ${lib}/vrtg-launcher" "qemu-img under another name is refused" verify "${work}/changed.tar.gz"
	finish
fi
[[ $# -eq 0 ]] || {
	echo "usage: $0 [--bundle FILE]" >&2
	exit 2
}

# --- the verifier: entries ---------------------------------------------------
tool() { (cd "${here}/.." && go run ./internal/agent/hostbundle/hostbundletool "$@"); }
check 2 "usage" "verify: no argument" verify
check 2 "usage" "verify: an option" verify --help
check 2 "usage" "verify: an option after --allow-list" verify --allow-list --help
check 2 "usage" "verify: --allow-list without a bundle" verify --allow-list
check 1 "is not a file" "verify: a missing file" verify "${work}/missing"
head -c 4096 /dev/zero >"${work}/zero"
check 1 "malformed host bundle tarball" "verify: a file that is not a tarball" verify "${work}/zero"

# synthetic DIR FORM [-image]: a tree with every entry of a bundle, or of its
# image, its files dummies.
synthetic() {
	local dir="$1" form="$2" type mode path
	shift 2
	mkdir -p "${dir}"
	tool layout -form "${form}" "$@" >"${work}/layout"
	while read -r type mode path; do
		case "${type}" in
		d) install -d -m "${mode}" "${dir}/${path}" ;;
		f)
			mkdir -p "$(dirname "${dir}/${path}")"
			echo "dummy" >"${dir}/${path}"
			chmod "${mode}" "${dir}/${path}"
			;;
		esac
	done <"${work}/layout"
	printf '%s\n' "version: v0.9.0-beta.1+dev" "commit: $(printf '%040d' 0)" "source-date-epoch: 1700000000" \
		"go: go1.26.12" "gcc (recorded by the builder, not verified): gcc (GCC) 13.2.1" "upstream-form: ${form}" >"${dir}/usr/share/doc/virtrigaud-host-dev/BUILD-INFO.txt"
}
for form in with-upstream without-upstream; do
	synthetic "${work}/${form}" "${form}"
	pack "${work}/${form}" "${work}/${form}.tar.gz"
	check 0 "exactly those of a ${form} bundle" "the entries of a synthetic ${form} tree are accepted" tool list "${work}/${form}.tar.gz"
	# The entries pass, so what refuses the dummies is a later step.
	check 1 "exactly those of a ${form} bundle" "a synthetic ${form} tree is refused all the same" verify "${work}/${form}.tar.gz"
done
tamper "${work}/with-upstream"
# Each form's allowlist is its own.
sed 's/^upstream-form: .*/upstream-form: without-upstream/' -i "${work}/with-upstream/usr/share/doc/virtrigaud-host-dev/BUILD-INFO.txt"
pack "${work}/with-upstream" "${work}/mixed.tar.gz"
check 1 "outside the allowlist" "the upstream files in a without-upstream bundle are refused" verify "${work}/mixed.tar.gz"

# --- the verifier: entries of an image --------------------------------------
check 2 "usage" "host-sysext: no argument" "${here}/host-sysext.sh"
check 2 "usage" "host-sysext: a time that is not a number" "${here}/host-sysext.sh" "${work}" now "${work}/x.raw"
mkdir "${work}/fakesquash"
printf '#!/bin/sh\necho "mksquashfs version 4.4 (2019/08/29)"\n' >"${work}/fakesquash/mksquashfs"
chmod +x "${work}/fakesquash/mksquashfs"
check 1 "has version '4.4', want one of" "host-sysext: an unknown mksquashfs is refused" \
	env PATH="${work}/fakesquash:${PATH}" "${here}/host-sysext.sh" --check
if "${here}/host-sysext.sh" --check 2>"${work}/out"; then
	for form in with-upstream without-upstream; do
		synthetic "${work}/image-${form}" "${form}" -image
		squash "${work}/image-${form}" "${work}/${form}.raw"
		check 0 "exactly those of a ${form} system extension image" "the entries of a synthetic ${form} image are accepted" tool list "${work}/${form}.raw"
		check 1 "exactly those of a ${form} system extension image" "a synthetic ${form} image is refused all the same" verify "${work}/${form}.raw"
	done
	check 1 "exists" "host-sysext: an existing file is not replaced" "${here}/host-sysext.sh" "${work}/image-with-upstream" 1 "${work}/with-upstream.raw"
	tamper_image "${work}/image-with-upstream"
elif [[ -n "${VRTG_MKSQUASHFS_REQUIRED:-}" ]]; then
	bad "VRTG_MKSQUASHFS_REQUIRED is set, and there is no known mksquashfs"
else
	echo "skip the image's entries: $(cat "${work}/out")"
fi

# --- the builder: refusals ---------------------------------------------------
# The script finds its repository from its own location, so the test copies it
# into a throwaway repository. go is a stub that reports another version than
# go.mod's, so nothing can be downloaded or built.
repo="${work}/repo"
mkdir -p "${repo}/hack" "${work}/stubbin"
cp "${here}/build-host-bundle.sh" "${here}/host-sysext.sh" "${here}/build-dev-preview.sh" "${here}/tree-changes.sh" "${here}/commit-checkout.sh" "${here}/release-tag.sh" "${here}/module-versions.sh" "${repo}/hack/"
[[ ! -f "${here}/release-source-only.txt" ]] || cp "${here}/release-source-only.txt" "${repo}/hack/"
printf 'module example.test/x\n\ngo 1.1.1\n' >"${repo}/go.mod"
printf 'bin/\nignored.go\n' >"${repo}/.gitignore"
printf '#!/bin/sh\nif [ "$1 $2" = "env GOVERSION" ]; then echo go1.2.3; exit 0; fi\necho "stub go: $*" >&2\nexit 1\n' >"${work}/stubbin/go"
chmod +x "${work}/stubbin/go"
git -C "${repo}" init -q
git -C "${repo}" config user.email test@example.test
git -C "${repo}" config user.name test
git -C "${repo}" add -A
git -C "${repo}" commit -q -m init
build() { PATH="${work}/stubbin:${PATH}" bash "${repo}/hack/build-host-bundle.sh" "$@"; }
v=v0.5.0-beta.1

check 2 "usage" "build: no arguments" build
check 2 "usage" "build: the upstream form is required" build "${v}" "${work}/o"
check 2 "usage" "build: another upstream form" build --upstream yes "${v}" "${work}/o"
check 2 "usage" "build: an unknown option" build --allow-dirty --upstream omit "${v}" "${work}/o"
check 2 "usage" "build: no output directory" build --upstream omit "${v}"
check 1 "has version '4.4', want one of" "build: --sysext with an unknown mksquashfs is refused before anything is built" \
	env PATH="${work}/fakesquash:${work}/stubbin:${PATH}" bash "${repo}/hack/build-host-bundle.sh" --upstream omit --sysext "${v}" "${work}/o"
check 1 "prerelease version only" "build: a stable version is refused" build --upstream omit v0.4.3 "${work}/o"
check 1 "is not a directory" "build: a missing preview directory is refused" build --upstream omit --preview "${work}/missing" "${v}" "${work}/o"
mkdir "${work}/full" && touch "${work}/full/x"
check 1 "is not empty" "build: a non-empty output directory is refused" build --upstream omit "${v}" "${work}/full"
# Control: the clean tree gets past the tree checks, to the toolchain check.
check 1 "go.mod requires go1.1.1" "build: a Go other than go.mod's is refused" build --upstream omit "${v}" "${work}/o"
touch "${repo}/untracked"
check 1 "clean checkout" "build: an untracked file is refused" build --upstream omit "${v}" "${work}/o"
rm "${repo}/untracked"
echo >>"${repo}/go.mod"
check 1 "clean checkout" "build: a modified file is refused" build --upstream omit "${v}" "${work}/o"
git -C "${repo}" checkout -q -- go.mod
# git settings and index flags that hide a change from a plain git status.
git -C "${repo}" config status.showUntrackedFiles no
touch "${repo}/planted.go"
check 1 "clean checkout" "build: an untracked file hidden by status.showUntrackedFiles=no is refused" build --upstream omit "${v}" "${work}/o"
rm "${repo}/planted.go"
git -C "${repo}" config --unset status.showUntrackedFiles
for flag in assume-unchanged skip-worktree; do
	git -C "${repo}" update-index "--${flag}" go.mod
	echo >>"${repo}/go.mod"
	check 1 "clean checkout" "build: a modified file hidden by --${flag} is refused" build --upstream omit "${v}" "${work}/o"
	git -C "${repo}" update-index "--no-${flag}" go.mod
	git -C "${repo}" checkout -q -- go.mod
done
printf '#!/bin/sh\nprintf "token\\0"\n' >"${work}/fsmonitor"
chmod +x "${work}/fsmonitor"
git -C "${repo}" config core.fsmonitor "${work}/fsmonitor"
git -C "${repo}" update-index --fsmonitor
git -C "${repo}" status --porcelain >/dev/null
echo >>"${repo}/go.mod"
check 1 "clean checkout" "build: a modified file hidden by core.fsmonitor is refused" build --upstream omit "${v}" "${work}/o"
git -C "${repo}" config --unset core.fsmonitor
git -C "${repo}" update-index --no-fsmonitor
git -C "${repo}" checkout -q -- go.mod
check 1 "go.mod requires go1.1.1" "build: the restored tree passes the tree checks" build --upstream omit "${v}" "${work}/o"
touch "${repo}/ignored.go"
check 1 "gitignored source file (ignored.go)" "build: a gitignored Go source is refused" build --upstream omit "${v}" "${work}/o"
rm "${repo}/ignored.go"
printf '*.go\n' >"${repo}/.git/info/exclude"
touch "${repo}/planted.go"
check 1 "gitignored source file (planted.go)" "build: an untracked source hidden by .git/info/exclude is refused" build --upstream omit "${v}" "${work}/o"
git -C "${repo}" add -f planted.go
check 1 "gitignored source file (planted.go)" "build: ... also when it is added to the index" build --upstream omit "${v}" "${work}/o"
git -C "${repo}" rm -q --cached planted.go
rm "${repo}/planted.go"
: >"${repo}/.git/info/exclude"
cp "${repo}/.git/index" "${work}/index"
echo garbage >"${repo}/.git/index"
check 1 "cannot compare the working tree" "build: a tree whose index git cannot read is refused" build --upstream omit "${v}" "${work}/o"
echo >>"${repo}/go.mod"
check 1 "cannot compare the working tree" "build: ... also with a modified file" build --upstream omit "${v}" "${work}/o"
cp "${work}/index" "${repo}/.git/index"
check 1 "clean checkout" "build: a clean repository named by GIT_DIR does not stand in for this one" \
	env GIT_DIR="${here}/../.git" PATH="${work}/stubbin:${PATH}" bash "${repo}/hack/build-host-bundle.sh" --upstream omit "${v}" "${work}/o"
git -C "${repo}" checkout -q -- go.mod
# preview DIR VERSION COMMIT DIRTY: an output directory of build-dev-preview.sh.
preview() {
	rm -rf "$1"
	mkdir "$1"
	local name
	while read -r name; do echo "${name}" >"$1/${name}"; done < <(bash "${repo}/hack/build-dev-preview.sh" --list)
	printf '%s\n' "version: $2+dev" "commit: $3" "dirty: $4" >"$1/BUILD-INFO-dev.txt"
	(cd "$1" && sha256sum -- * >"${work}/sums" && mv "${work}/sums" checksums-dev.txt)
}
p="${work}/preview"
head="$(git -C "${repo}" rev-parse HEAD)"
withpreview() { build --upstream omit --preview "${p}" "${v}" "${work}/o"; }
preview "${p}" "${v}" "${head}" false
check 1 "go.mod requires go1.1.1" "build: a clean preview of this commit gets past the preview check" withpreview
preview "${p}" "${v}" "${head}" true
check 1 "records dirty 'true'" "build: a preview built from a dirty tree is refused" withpreview
preview "${p}" "${v}" "$(printf '%040d' 0)" false
check 1 "records commit" "build: a preview of another commit is refused" withpreview
preview "${p}" v0.5.0-beta.2 "${head}" false
check 1 "records version" "build: a preview of another version is refused" withpreview
preview "${p}" "${v}" "${head}" false
echo changed >>"${p}/vrtg-agent-dev-linux-amd64"
check 1 "do not match checksums-dev.txt" "build: a preview whose agent changed is refused" withpreview
rm "${p}/checksums-dev.txt"
check 1 "has no checksums-dev.txt" "build: a preview without checksums is refused" withpreview
for q in qemu-img qemu-img-build; do
	mkdir -p "${repo}/bin/${q}"
	check 1 "bin/${q} is present" "build: bin/${q} is refused" build --upstream include "${v}" "${work}/o"
	rm -r "${repo}/bin/${q}"
done
# Past the refusals, everything runs in a checkout of the commit: with the Go
# version it asks for, the stub fails the first tool and says what it sees.
printf 'module example.test/x\n\ngo 1.2.3\n' >"${repo}/go.mod"
git -C "${repo}" commit -q -a -m go
git -C "${repo}" tag "${v}"
printf '#!/bin/sh\nif [ "$1 $2" = "env GOVERSION" ]; then echo go1.2.3; exit 0; fi\necho "stub go in $PWD: $(git tag | wc -l) tags, $(tail -n 1 go.mod): $*" >&2\nexit 1\n' >"${work}/stubbin/go"
printf 'go.mod filter=hide\n' >"${repo}/.git/info/attributes"
git -C "${repo}" config filter.hide.clean "cat >/dev/null; git cat-file blob HEAD:go.mod"
echo "// planted" >>"${repo}/go.mod"
check 1 "/src: 0 tags, go 1.2.3" "build: the tools run in a checkout of the commit, without its tags or a hidden edit" \
	build --upstream omit "${v}" "${work}/o"
# The first tool to run checks the compiler's version line, before any download.
check 1 "unknown form" "build: the form of gcc's version line is checked before anything is built" build --upstream omit "${v}" "${work}/o"
check 1 "hostbundletool gcc -gcc gcc" "build: ... by the packer's own rule" build --upstream omit "${v}" "${work}/o"
if [[ -e "${work}/o" ]]; then
	: >"${work}/out"
	bad "build: a refused build leaves no output"
else
	ok "build: a refused build leaves no output"
fi
finish
