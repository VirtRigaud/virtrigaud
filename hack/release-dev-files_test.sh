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

# Tests of the checks of a development preview's files:
# hack/verify-release-artifacts.sh --dev, hack/release-checksums.sh --dev and
# hack/release-dev-assets.sh. The files are fakes (hack/release-dev-fixture.sh);
# nothing is built or published. Without squashfs-tools the tests are skipped,
# or fail when VRTG_MKSQUASHFS_REQUIRED is set.
set -euo pipefail

here="$(cd "$(dirname "$0")" && pwd)"
if ! command -v mksquashfs >/dev/null || ! command -v unsquashfs >/dev/null; then
    [[ -z "${VRTG_MKSQUASHFS_REQUIRED:-}" ]] || {
        echo "FAIL squashfs-tools is required" >&2
        exit 1
    }
    echo "squashfs-tools is not installed: skipped"
    exit 0
fi
work="$(mktemp -d)"
trap 'rm -rf "${work:?}"' EXIT
export CHECK_BINARIES=0 LC_ALL=C
v=v0.6.0-beta.1
tarball="virtrigaud-host-dev-${v}-linux-amd64-without-upstream.tar.gz"
image="virtrigaud-host-dev-${v}-x86-64-without-upstream.raw"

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
# refused TEXT DESC CMD...: CMD exits 1 and says TEXT.
refused() {
    local text="$1" desc="$2"
    shift 2
    check 1 "${desc}" "$@"
    if grep -q -F -- "${text}" "${work}/out"; then
        pass=$((pass + 1))
    else
        fail=$((fail + 1))
        echo "FAIL ${desc}: does not say \"${text}\""
        sed 's/^/     /' "${work}/out"
    fi
}

# Every case works on a new directory, so nothing is cleared between them.
n=0
d=""
dev() {
    n=$((n + 1))
    d="${work}/dev${n}"
    bash "${here}/release-dev-fixture.sh" "${d}" "${v}"
}
sums() { bash "${here}/release-checksums.sh" --dev "${d}" >/dev/null; }
verify() { bash "${here}/verify-release-artifacts.sh" "$@"; }

# --- verify-release-artifacts.sh --dev ---------------------------------------
dev
check 0 "a complete set verifies" verify --dev "${d}"
check 1 "a development set is not a release" verify "${d}"
printf 'bundle\n' >"${d}/checksums-dev.txt.bundle"
printf '{}\n' >"${d}/provenance-dev.sigstore.json"
check 0 "the signature bundle and the provenance are allowed and not listed" verify --dev "${d}"
sums
check 0 "release-checksums.sh --dev does not list them" verify --dev "${d}"
check 0 "the programs are those hack/build-dev-preview.sh builds" bash -c \
    'diff <(bash "$1/build-dev-preview.sh" --list | sort) <(cd "$2" && printf "%s\n" *-dev-linux-amd64 | sort)' \
    _ "${here}" "${d}"

for f in manager-dev-linux-amd64 provider-cloudhypervisor-dev-linux-amd64 vrtg-dev-linux-amd64 \
    vrtg-agent-dev-linux-amd64 vrtg-authority-signer-dev-linux-amd64 "${image}" \
    THIRD_PARTY_NOTICES-dev third-party-components-dev.json LICENSE-dev BUILD-INFO-dev.txt \
    sbom-dev-manager-dev-linux-amd64.spdx.json "sbom-dev-${tarball}.spdx.json" "sbom-dev-${image}.spdx.json"; do
    dev
    mv "${d}/${f}" "${work}/gone"
    sums
    refused "missing ${f}" "${f} is missing" verify --dev "${d}"
done
dev
mv "${d}/${tarball}" "${work}/gone"
sums
refused "no host bundle" "${tarball} is missing" verify --dev "${d}"
dev
mv "${d}/checksums-dev.txt" "${work}/gone"
refused "missing checksums-dev.txt" "no checksums" verify --dev "${d}"
dev
: >"${d}/LICENSE-dev"
sums
refused "LICENSE-dev is empty" "an empty licence" verify --dev "${d}"

for f in checksums.txt vrtg-linux-amd64 vrtg-helper-dev-linux-amd64 cloud-hypervisor \
    "virtrigaud-host-dev-${v}-linux-amd64.tar.gz" "virtrigaud-host-dev-${v}-x86-64.raw"; do
    dev
    printf 'x\n' >"${d}/${f}"
    sums
    refused "${f} is not a file of the development preview" "the extra file ${f}" verify --dev "${d}"
done
dev
printf 'x\n' >>"${d}/manager-dev-linux-amd64"
refused "a checksum does not match" "a modified program" verify --dev "${d}"
sums
refused "names the SHA-256 of manager-dev-linux-amd64" "an SBOM of another program" verify --dev "${d}"
dev
sed -i '/ LICENSE-dev$/d' "${d}/checksums-dev.txt"
refused "LICENSE-dev has no entry in checksums-dev.txt" "a file without a checksum" verify --dev "${d}"
dev
printf '%064d  checksums-dev.txt.bundle\n' 0 >>"${d}/checksums-dev.txt"
refused "checksums-dev.txt lists checksums-dev.txt.bundle" "a listed signature" verify --dev "${d}"
for c in 's/^dirty: false/dirty: true/' 's/^version: .*/version: v0.6.0-beta.2+dev/' 's/^NOT FOR.*//'; do
    dev
    sed -i "${c}" "${d}/BUILD-INFO-dev.txt"
    sums
    refused "BUILD-INFO-dev.txt has no line" "build information changed by ${c}" verify --dev "${d}"
done

# qemu-img, by name and by content, in a file and in each form of the bundle.
dev
printf 'x\n' >"${d}/qemu-img-dev-linux-amd64"
sums
refused "qemu-img is in the development preview" "a file named qemu-img" verify --dev "${d}"
dev
printf 'qemu-img version 10.1.0\n' >>"${d}/vrtg-dev-linux-amd64"
sums
refused "qemu-img's version banner is in" "qemu-img under another name" verify --dev "${d}"
for form in tarball image; do
    FIXTURE_EXTRA_IN="${form}" FIXTURE_EXTRA=usr/lib/virtrigaud/qemu-img=x dev
    refused "qemu-img is in the development preview" "a qemu-img in the ${form}" verify --dev "${d}"
    FIXTURE_EXTRA_IN="${form}" \
        FIXTURE_EXTRA='usr/lib/virtrigaud/tool=Fabrice Bellard and the QEMU Project developers' dev
    refused "qemu-img's version banner is in" "qemu-img under another name in the ${form}" verify --dev "${d}"
done
# The upstream Cloud Hypervisor files, by path and by digest, in each form.
for form in tarball image; do
    for f in usr/lib/virtrigaud/runtimes usr/lib/virtrigaud/cloud-hypervisor usr/lib/virtrigaud/cloudhv.fd; do
        FIXTURE_EXTRA_IN="${form}" FIXTURE_EXTRA="${f}=x" dev
        refused "an upstream Cloud Hypervisor file is in" "${f} in the ${form}" verify --dev "${d}"
    done
    FIXTURE_EXTRA_IN="${form}" FIXTURE_EXTRA="usr/lib/virtrigaud/tool=upstream" dev
    pins="${work}/pins-${form}.json"
    jq -n --arg s "$(printf 'upstream\n' | sha256sum | cut -d' ' -f1)" \
        '{components: [{name: "cloud-hypervisor", sha256: ("0" * 64)}, {name: "cloud-hypervisor-firmware", sha256: $s}]}' >"${pins}"
    refused "an upstream Cloud Hypervisor file is in" "the pinned firmware under another name in the ${form}" \
        env UPSTREAM_PINS="${pins}" bash "${here}/verify-release-artifacts.sh" --dev "${d}"
done
FIXTURE_EXTRA=usr/share/virtrigaud/host-components.d/cloud-hypervisor.json=x dev
check 0 "the manifest that names Cloud Hypervisor may be there" verify --dev "${d}"
printf '{"components":[]}\n' >"${work}/no-pins.json"
refused "cannot read the pins" "no pins to look for" \
    env UPSTREAM_PINS="${work}/no-pins.json" bash "${here}/verify-release-artifacts.sh" --dev "${d}"
for f in "${tarball}" "${image}"; do
    dev
    printf 'not a bundle\n' >"${d}/${f}"
    sums
    refused "${f} cannot be read" "an unreadable ${f}" verify --dev "${d}"
done
# An image that cannot be looked into is refused, not passed.
mkdir "${work}/bin"
for t in awk bash cat chmod cut dirname find grep gzip head jq mktemp rm mkdir sed sha256sum sort tar; do
    ln -s "$(command -v "${t}")" "${work}/bin/${t}"
done
dev
refused "unsquashfs is required" "no unsquashfs" \
    env PATH="${work}/bin" bash "${here}/verify-release-artifacts.sh" --dev "${d}"

# --- release-dev-assets.sh ----------------------------------------------------
assets() { bash "${here}/release-dev-assets.sh" "$@"; }
# asset ID FILE: one entry of a release's asset list.
asset() {
    jq -n -c --argjson id "$1" --arg n "${2##*/}" --arg d "sha256:$(sha256sum "$2" | cut -d' ' -f1)" \
        '{id: $id, name: $n, size: 1, digest: $d, state: "uploaded", label: "", content_type: "x",
          created_at: "t", updated_at: "t"}'
}
# snapshots: the release before (b) and after (a) a correct upload of d.
b="" a=""
snapshots() {
    dev
    printf 'bundle\n' >"${d}/checksums-dev.txt.bundle"
    printf '{}\n' >"${d}/provenance-dev.sigstore.json"
    b="${work}/before${n}" a="${work}/after${n}"
    local r="${work}/release${n}" f i=100
    mkdir "${b}" "${a}" "${r}"
    for f in LICENSE THIRD_PARTY_NOTICES vrtg-linux-amd64; do printf '%s\n' "${f}" >"${r}/${f}"; done
    bash "${here}/release-checksums.sh" "${r}" >/dev/null
    jq -n --arg t "${v}" '{id: 7, tag_name: $t, name: $t, body: "n", draft: false, prerelease: true,
        immutable: false, published_at: "t", updated_at: "1", target_commitish: "main", assets: []}' >"${b}/release.json"
    jq '.updated_at = "2"' "${b}/release.json" >"${a}/release.json"
    printf '{"id":3,"tag_name":"v0.5.0"}\n' | tee "${b}/latest.json" >"${a}/latest.json"
    cp "${r}/checksums.txt" "${b}/"
    cp "${r}/checksums.txt" "${a}/"
    for f in "${r}"/*; do asset $((i++)) "${f}"; done >"${work}/list"
    jq -s '[.[:2], .[2:]]' "${work}/list" >"${b}/assets.json"
    for f in "${d}"/*; do asset $((i++)) "${f}"; done >>"${work}/list"
    jq -s '[.]' "${work}/list" >"${a}/assets.json"
}
# change FILE FILTER: rewrite a JSON file of a snapshot.
change() {
    jq "$2" "$1" >"${work}/changed"
    mv "${work}/changed" "$1"
}

snapshots
check 0 "assets: a published prerelease" assets release "${v}" "${b}/release.json" "${b}/latest.json" "${b}/assets.json"
check 0 "assets: before a correct upload" assets before "${v}" "${b}" "${d}"
check 0 "assets: after a correct upload" assets after "${v}" "${b}" "${a}" "${d}"
refused "already an asset" "assets: a second upload" assets before "${v}" "${a}" "${d}"
for c in '.prerelease = false' '.draft = true' '.tag_name = "v0.6.0"' '.immutable = true' '.published_at = null'; do
    snapshots
    change "${b}/release.json" "${c}"
    check 1 "assets: release: ${c}" assets release "${v}" "${b}/release.json" "${b}/latest.json" "${b}/assets.json"
    check 1 "assets: before: ${c}" assets before "${v}" "${b}" "${d}"
done
snapshots
printf '{"message":"Not Found"}\n' >"${b}/latest.json"
refused "cannot be read" "assets: no latest release" assets release "${v}" "${b}/release.json" "${b}/latest.json" "${b}/assets.json"
cp "${b}/release.json" "${b}/latest.json"
refused "is the latest one" "assets: the release is the latest" assets release "${v}" "${b}/release.json" "${b}/latest.json" "${b}/assets.json"
snapshots
change "${b}/assets.json" '.[0] += [{id: 1, name: "vrtg-dev-linux-amd64"}]'
refused "already an asset" "assets: a name to upload exists" assets before "${v}" "${b}" "${d}"
snapshots
change "${b}/assets.json" '.[0] += [{id: 1, name: "old-dev.txt"}]'
refused "already has development files" "assets: release: a leftover development file" \
    assets release "${v}" "${b}/release.json" "${b}/latest.json" "${b}/assets.json"
refused "already has development files" "assets: another development file exists" assets before "${v}" "${b}" "${d}"
snapshots
change "${b}/assets.json" 'map(map(select(.name != "checksums.txt")))'
refused "has no checksums.txt" "assets: release: an incomplete release" \
    assets release "${v}" "${b}/release.json" "${b}/latest.json" "${b}/assets.json"
printf '{}\n' >"${b}/assets.json"
refused "is not a list" "assets: release: an unreadable asset list" \
    assets release "${v}" "${b}/release.json" "${b}/latest.json" "${b}/assets.json"
snapshots
printf '%064d  vrtg-dev-linux-amd64\n' 0 >>"${b}/checksums.txt"
refused "in both checksums.txt" "assets: a file in both checksum lists" assets before "${v}" "${b}" "${d}"
snapshots
printf '%064d  other\n' 0 >>"${b}/checksums.txt"
refused "is not the asset" "assets: a checksums.txt that is not the asset" assets before "${v}" "${b}" "${d}"
snapshots
: >"${b}/checksums.txt"
refused "has no checksums.txt" "assets: a release without checksums.txt" assets before "${v}" "${b}" "${d}"
for f in checksums-dev.txt.bundle provenance-dev.sigstore.json vrtg-dev-linux-amd64; do
    snapshots
    mv "${d}/${f}" "${work}/gone"
    check 1 "assets: ${f} is not there to upload" assets before "${v}" "${b}" "${d}"
done
snapshots
printf 'x\n' >"${d}/extra-dev.txt"
refused "is not exactly what" "assets: a file checksums-dev.txt does not list" assets before "${v}" "${b}" "${d}"

# What an upload must not have done: FILE~CHANGE~WHAT.
while IFS='~' read -r f c desc; do
    snapshots
    change "${a}/${f}" "${c}"
    check 1 "assets: after: ${desc}" assets after "${v}" "${b}" "${a}" "${d}"
done <<'EOF'
release.json~.prerelease = false~the release became stable
release.json~.name = "x"~the release was renamed
release.json~.body = "x"~the notes changed
release.json~.target_commitish = "x"~the target changed
release.json~.draft = true~the release became a draft
latest.json~.id = 7 | .tag_name = "v0.6.0-beta.1"~the release became the latest
latest.json~.id = 8~the latest release moved
assets.json~map(map(if .name == "vrtg-linux-amd64" then .digest = "sha256:0" else . end))~an earlier asset changed
assets.json~map(map(if .name == "vrtg-linux-amd64" then .id = 999 else . end))~an earlier asset was replaced
assets.json~map(map(select(.name != "vrtg-linux-amd64")))~an earlier asset is gone
assets.json~map(map(select(.name != "vrtg-dev-linux-amd64")))~a development file is missing
assets.json~map(map(if .name == "vrtg-dev-linux-amd64" then .digest = "sha256:0" else . end))~a development file has another content
assets.json~map(map(if .name == "vrtg-dev-linux-amd64" then .state = "starter" else . end))~a development file is incomplete
assets.json~. + [[{id: 1, name: "stray-dev.txt"}]]~a stray development file
EOF
snapshots
printf 'x\n' >>"${a}/checksums.txt"
check 1 "assets: after: checksums.txt changed" assets after "${v}" "${b}" "${a}" "${d}"

echo "${pass} passed, ${fail} failed"
[[ "${fail}" -eq 0 ]]
