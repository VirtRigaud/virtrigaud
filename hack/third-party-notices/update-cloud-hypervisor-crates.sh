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

# update-cloud-hypervisor-crates.sh: regenerate the attribution of the Rust
# packages compiled into the pinned Cloud Hypervisor release binary: those
# of its own Cargo.lock and those of the Rust standard library it is built
# with (development builds only; docs/licensing.md, "Development builds").
#
#   hack/third-party-notices/update-cloud-hypervisor-crates.sh DOWNLOAD_DIR
#
# Downloads, into DOWNLOAD_DIR (which must not exist, or be empty; a
# relative path is taken from the current directory):
#   - the Cargo.lock of the Cloud Hypervisor release tag and the
#     library/Cargo.lock of the Rust release its release workflow builds
#     with, by commit, each accepted only with the SHA-256 pinned below;
#   - every crates.io package they list, accepted only with the SHA-256 that
#     the Cargo.lock pins for it (hack/fetch-pinned.sh);
#   - the Cargo.toml and LICENSE of each git package at its locked commit
#     (the pinned URL must name that commit), and the repository licence
#     files of the crates.io packages that ship none (the *_EXTRA_FILES
#     lists), accepted only with the SHA-256 pinned below.
# Both lists are generated in DOWNLOAD_DIR first; only when both succeed do
# they replace hack/third-party-notices/{cloud-hypervisor,rust-std}-crates.json
# and their licence texts under hack/third-party-notices/texts/ (by
# SHA-256). Nothing is built and no downloaded code is run: the archives
# are only read. Review the diff before committing it; `go run
# ./hack/third-party-notices generate -aggregate dev` then refuses a crate
# whose declared licence is not in the accepted list of host-components.json.
#
# The pins move with CH_VERSION in hack/cloud-hypervisor-static.sh and
# internal/agent/launcher/profile/cloudhypervisor.go: a new release needs a
# new CH_COMMIT, CH_LOCK_SHA256, the Rust toolchain of its release workflow
# (RUST_VERSION, RUST_COMMIT, RUST_LOCK_SHA256) and the file pins here.
set -euo pipefail

[[ $# -eq 1 ]] || {
	sed -n '/^#   hack/p' "$0" | sed 's/^# *//' >&2
	exit 2
}
# Resolve DOWNLOAD_DIR against the caller's directory, before the cd.
case "$1" in
/*) DL="$1" ;;
*) DL="${PWD}/$1" ;;
esac

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "${REPO_ROOT}"

CH_VERSION="55.0"
# The commit the v55.0 tag points to.
CH_COMMIT="96bd3afd6d618102dcd4ca4782276468bb62f3ab"
CH_LOCK_URL="https://raw.githubusercontent.com/cloud-hypervisor/cloud-hypervisor/${CH_COMMIT}/Cargo.lock"
CH_LOCK_SHA256="c1f4091f94fc2521efb0debce841fa754efb65a22e32bc9f9a5b8af304858edf"
# The toolchain of the v55.0 release workflow (.github/workflows/release.yaml,
# toolchain "1.89.0"; the binary's .comment section names rustc 1.89.0
# (29483883e)), and the commit its tag points to.
RUST_VERSION="1.89.0"
RUST_COMMIT="29483883eed69d5fb4db01964cdf2af4d86e9cb2"
RUST_LOCK_URL="https://raw.githubusercontent.com/rust-lang/rust/${RUST_COMMIT}/library/Cargo.lock"
RUST_LOCK_SHA256="9649746aa908c1bcb22ecc1d40f51ef5830cb4834ef2c31d8997fce3bd101684"
# Files taken from upstream repositories, "directory file sha256 url", one
# line per file. NAME-VERSION/ is a git package of the Cargo.lock (its
# Cargo.toml and licence at the locked commit); NAME-VERSION.repository/
# holds the licence files of a crates.io package that ships none, from its
# repository at the commit the package records (.cargo_vcs_info.json) or,
# for a package that records none, at a pinned commit of its repository.
CH_EXTRA_FILES=(
	"micro_http-0.1.0 Cargo.toml 1f7f3aa22d3743cb26b44029bd319422832ccb1d0607327e8b24af8b1e5bbed1 https://raw.githubusercontent.com/firecracker-microvm/micro-http/7975fe0e59000e8c41cb1d58fbd39ffa102e5b27/Cargo.toml"
	"micro_http-0.1.0 LICENSE cfc7749b96f63bd31c3c42b5c471bf756814053e847c10f3eb003417bc523d30 https://raw.githubusercontent.com/firecracker-microvm/micro-http/7975fe0e59000e8c41cb1d58fbd39ffa102e5b27/LICENSE"
	"iced-x86-1.22.0.repository LICENSE.txt 93a47598376fd3f276b631e75149340087153c6ff1635a53c5790249e9124e2d https://raw.githubusercontent.com/icedland/iced/cae65b1e90451f22c65f580d4acc752c8a486754/LICENSE.txt"
	"vhost-0.18.1.repository LICENSE cfc7749b96f63bd31c3c42b5c471bf756814053e847c10f3eb003417bc523d30 https://raw.githubusercontent.com/rust-vmm/vhost/a3a6b988cb4c3b8530278e80b44590c59697793b/LICENSE"
	"vhost-0.18.1.repository LICENSE-BSD-3-Clause 384d909ea26750484e9b5f088aad6de12a900d62a3fe89b05d29768f639c028d https://raw.githubusercontent.com/rust-vmm/vhost/a3a6b988cb4c3b8530278e80b44590c59697793b/LICENSE-BSD-3-Clause"
	"vhost-user-backend-0.24.1.repository LICENSE cfc7749b96f63bd31c3c42b5c471bf756814053e847c10f3eb003417bc523d30 https://raw.githubusercontent.com/rust-vmm/vhost/a3a6b988cb4c3b8530278e80b44590c59697793b/LICENSE"
	"vhost-user-backend-0.24.1.repository LICENSE-BSD-3-Clause 384d909ea26750484e9b5f088aad6de12a900d62a3fe89b05d29768f639c028d https://raw.githubusercontent.com/rust-vmm/vhost/a3a6b988cb4c3b8530278e80b44590c59697793b/LICENSE-BSD-3-Clause"
	"winapi-i686-pc-windows-gnu-0.4.0.repository LICENSE-APACHE b40930bbcf80744c86c46a12bc9da056641d722716c378f5659b9e555ef833e1 https://raw.githubusercontent.com/retep998/winapi-rs/5b1829956ef645f3c2f8236ba18bb198ca4c2468/LICENSE-APACHE"
	"winapi-i686-pc-windows-gnu-0.4.0.repository LICENSE-MIT ce7bc3499fee93d5022ef430d5e4201e79a6d9154f3974e42f41349f0569e09b https://raw.githubusercontent.com/retep998/winapi-rs/5b1829956ef645f3c2f8236ba18bb198ca4c2468/LICENSE-MIT"
	"winapi-x86_64-pc-windows-gnu-0.4.0.repository LICENSE-APACHE b40930bbcf80744c86c46a12bc9da056641d722716c378f5659b9e555ef833e1 https://raw.githubusercontent.com/retep998/winapi-rs/5b1829956ef645f3c2f8236ba18bb198ca4c2468/LICENSE-APACHE"
	"winapi-x86_64-pc-windows-gnu-0.4.0.repository LICENSE-MIT ce7bc3499fee93d5022ef430d5e4201e79a6d9154f3974e42f41349f0569e09b https://raw.githubusercontent.com/retep998/winapi-rs/5b1829956ef645f3c2f8236ba18bb198ca4c2468/LICENSE-MIT"
)
RUST_EXTRA_FILES=(
	"fortanix-sgx-abi-0.5.0.repository LICENSE fab3dd6bdab226f1c08630b1dd917e11fcb4ec5e1e020e2c16f83a0a13863e85 https://raw.githubusercontent.com/fortanix/rust-sgx/4bbac9583f3635026b35e8c17001b20973296301/LICENSE"
)
NOTICES="hack/third-party-notices"

die() {
	echo "update-cloud-hypervisor-crates: $*" >&2
	exit 1
}

if [[ -e "${DL}" ]]; then
	[[ -d "${DL}" && -z "$(ls -A "${DL}")" ]] || die "${DL} must not exist, or be an empty directory"
fi
mkdir -p "${DL}"

grep -q "^CH_VERSION=\"${CH_VERSION}\"$" hack/cloud-hypervisor-static.sh ||
	die "CH_VERSION ${CH_VERSION} is not the version hack/cloud-hypervisor-static.sh pins"

TOOL=(go run ./hack/third-party-notices)

# generate NAME LOCK_URL LOCK_SHA256 EXTRA_FILES...: download one lock's
# packages into DL/NAME/ and write DL/out/NAME-crates.json with its texts
# under DL/out/texts/NAME-crates/.
generate() {
	local name="$1" url="$2" sha="$3"
	shift 3
	local dir="${DL}/${name}"
	mkdir -p "${dir}/crates"
	hack/fetch-pinned.sh "${url}" "${sha}" "${dir}/Cargo.lock"
	"${TOOL[@]}" crates -lock "${dir}/Cargo.lock" -list >"${dir}/fetch-list.txt"

	local n=0 kind a b c
	while read -r kind a b c; do
		[[ "${kind}" == crate ]] || continue
		hack/fetch-pinned.sh "${a}" "${b}" "${dir}/crates/${c}" >/dev/null
		n=$((n + 1))
	done <"${dir}/fetch-list.txt"
	echo "update-cloud-hypervisor-crates: ${name}: ${n} crates.io packages verified against Cargo.lock"

	local entry pkg file fsha furl
	for entry in "$@"; do
		read -r pkg file fsha furl <<<"${entry}"
		mkdir -p "${dir}/crates/${pkg}"
		hack/fetch-pinned.sh "${furl}" "${fsha}" "${dir}/crates/${pkg}/${file}" >/dev/null
		if [[ "${pkg}" == *.repository ]]; then
			echo "${furl%/*}/" >"${dir}/crates/${pkg}/SOURCE"
		fi
	done
	# Every git package needs its pinned files, taken at its locked commit.
	local gname gversion gsource commit
	while read -r kind gname gversion gsource; do
		[[ "${kind}" == git ]] || continue
		[[ -f "${dir}/crates/${gname}-${gversion}/Cargo.toml" ]] ||
			die "${name}: git package ${gname} ${gversion} has no pinned files"
		commit="${gsource##*#}"
		for entry in "$@"; do
			read -r pkg file fsha furl <<<"${entry}"
			[[ "${pkg}" == "${gname}-${gversion}" ]] || continue
			[[ "${furl}" == */"${commit}"/* ]] ||
				die "${name}: ${pkg}/${file} is pinned at ${furl}, not at the locked commit ${commit}"
		done
	done <"${dir}/fetch-list.txt"

	mkdir -p "${DL}/out/texts"
	"${TOOL[@]}" crates -lock "${dir}/Cargo.lock" -lock-url "${url}" -dir "${dir}/crates" \
		-o "${DL}/out/${name}-crates.json" -texts "${DL}/out/texts/${name}-crates"
}

generate cloud-hypervisor "${CH_LOCK_URL}" "${CH_LOCK_SHA256}" "${CH_EXTRA_FILES[@]}"
generate rust-std "${RUST_LOCK_URL}" "${RUST_LOCK_SHA256}" "${RUST_EXTRA_FILES[@]}"

# Both lists are complete: replace the committed ones.
for name in cloud-hypervisor rust-std; do
	rm -rf "${NOTICES:?}/texts/${name}-crates"
	mv "${DL}/out/texts/${name}-crates" "${NOTICES}/texts/${name}-crates"
	mv "${DL}/out/${name}-crates.json" "${NOTICES}/${name}-crates.json"
done
echo "update-cloud-hypervisor-crates: wrote ${NOTICES}/cloud-hypervisor-crates.json and ${NOTICES}/rust-std-crates.json; review the diff before committing"
