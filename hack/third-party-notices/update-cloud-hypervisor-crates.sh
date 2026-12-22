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
# packages compiled into the pinned Cloud Hypervisor release binary
# (development builds only; docs/licensing.md, "Development builds").
#
#   hack/third-party-notices/update-cloud-hypervisor-crates.sh DOWNLOAD_DIR
#
# Downloads, into DOWNLOAD_DIR (which must not exist, or be empty):
#   - the Cargo.lock of the Cloud Hypervisor release tag, by commit, accepted
#     only with the SHA-256 pinned below;
#   - every crates.io package it lists, accepted only with the SHA-256 that
#     Cargo.lock pins for it (hack/fetch-pinned.sh);
#   - the Cargo.toml and LICENSE of each git package at its locked commit,
#     and the repository licence files of the crates.io packages that ship
#     none (EXTRA_FILES), accepted only with the SHA-256 pinned below.
# Then writes hack/third-party-notices/cloud-hypervisor-crates.json and the
# licence texts under hack/third-party-notices/texts/cloud-hypervisor-crates/
# (by SHA-256, replacing what is there). Nothing
# is built and no downloaded code is run: the archives are only read. Review
# the diff before committing it; `go run ./hack/third-party-notices generate
# -aggregate dev` then refuses a crate whose declared licence is not in
# the accepted list of host-components.json.
#
# The pins move with CH_VERSION in hack/cloud-hypervisor-static.sh and
# internal/agent/launcher/profile/cloudhypervisor.go: a new release needs a
# new CH_COMMIT, LOCK_SHA256 and git package pins here.
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "${REPO_ROOT}"

CH_VERSION="55.0"
# The commit the v55.0 tag points to.
CH_COMMIT="96bd3afd6d618102dcd4ca4782276468bb62f3ab"
LOCK_URL="https://raw.githubusercontent.com/cloud-hypervisor/cloud-hypervisor/${CH_COMMIT}/Cargo.lock"
LOCK_SHA256="c1f4091f94fc2521efb0debce841fa754efb65a22e32bc9f9a5b8af304858edf"
# Files taken from upstream repositories, "directory file sha256 url", one
# line per file. NAME-VERSION/ is a git package of the Cargo.lock (its
# Cargo.toml and licence at the locked commit); NAME-VERSION.repository/
# holds the licence files of a crates.io package that ships none, from its
# repository at the commit the package records (.cargo_vcs_info.json) or,
# for a package that records none, at a pinned commit of its repository.
EXTRA_FILES=(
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
OUT="hack/third-party-notices/cloud-hypervisor-crates.json"
TEXTS="hack/third-party-notices/texts/cloud-hypervisor-crates"

die() {
	echo "update-cloud-hypervisor-crates: $*" >&2
	exit 1
}

[[ $# -eq 1 ]] || {
	sed -n '/^#   hack/p' "$0" | sed 's/^# *//' >&2
	exit 2
}
DL="$1"
if [[ -e "${DL}" ]]; then
	[[ -d "${DL}" && -z "$(ls -A "${DL}")" ]] || die "${DL} must not exist, or be an empty directory"
fi
mkdir -p "${DL}/crates"
DL="$(cd "${DL}" && pwd)"

grep -q "^CH_VERSION=\"${CH_VERSION}\"$" hack/cloud-hypervisor-static.sh ||
	die "CH_VERSION ${CH_VERSION} is not the version hack/cloud-hypervisor-static.sh pins"

hack/fetch-pinned.sh "${LOCK_URL}" "${LOCK_SHA256}" "${DL}/Cargo.lock"
TOOL=(go run ./hack/third-party-notices)
"${TOOL[@]}" crates -lock "${DL}/Cargo.lock" -list >"${DL}/fetch-list.txt"

n=0
while read -r kind url sha name; do
	[[ "${kind}" == crate ]] || continue
	hack/fetch-pinned.sh "${url}" "${sha}" "${DL}/crates/${name}" >/dev/null
	n=$((n + 1))
done <"${DL}/fetch-list.txt"
echo "update-cloud-hypervisor-crates: ${n} crates.io packages verified against Cargo.lock"

for entry in "${EXTRA_FILES[@]}"; do
	read -r pkg file sha url <<<"${entry}"
	mkdir -p "${DL}/crates/${pkg}"
	hack/fetch-pinned.sh "${url}" "${sha}" "${DL}/crates/${pkg}/${file}" >/dev/null
	if [[ "${pkg}" == *.repository ]]; then
		echo "${url%/*}/" >"${DL}/crates/${pkg}/SOURCE"
	fi
done
# Every git package of the Cargo.lock needs its pinned files.
while read -r kind name version _; do
	[[ "${kind}" == git ]] || continue
	[[ -f "${DL}/crates/${name}-${version}/Cargo.toml" ]] || die "git package ${name} ${version} has no pinned files in EXTRA_FILES"
done <"${DL}/fetch-list.txt"

rm -rf "${TEXTS}"
"${TOOL[@]}" crates -lock "${DL}/Cargo.lock" -lock-url "${LOCK_URL}" -dir "${DL}/crates" -o "${OUT}" -texts "${TEXTS}"
