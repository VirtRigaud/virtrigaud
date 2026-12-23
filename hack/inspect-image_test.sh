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

# Regression tests for hack/inspect-image.py with synthetic image fixtures:
# root filesystem directories, docker export and docker save archives, and
# OCI image layouts. No network, no container engine. The tests of --dev
# (development images) are in hack/inspect-image-dev_test.py, run at the end.

set -euo pipefail

here="$(cd "$(dirname "$0")" && pwd)"
script="${here}/inspect-image.py"
repo_license="${here}/../LICENSE"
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

# expect_out PATTERN: the last check's output matches PATTERN (grep -E).
expect_out() {
    if grep -Eq "$1" "${work}/out"; then
        pass=$((pass + 1))
        echo "ok     output has: $1"
    else
        fail=$((fail + 1))
        echo "FAIL   output lacks: $1"
        sed 's/^/     /' "${work}/out"
    fi
}

inspect() { python3 -I "${script}" "$@"; }

# config FILE ENTRYPOINT USER [ARCH]: docker inspect style configuration.
config() {
    printf '[{"Os":"linux","Architecture":"%s","Config":{"Entrypoint":%s,"User":"%s"}}]\n' \
        "${4:-amd64}" "$2" "$3" > "$1"
}

# attribution DIR COMPONENT: the files hack/third-party-notices writes.
attribution() {
    mkdir -p "$1/usr/share/licenses/virtrigaud"
    cp "${repo_license}" "$1/usr/share/licenses/virtrigaud/LICENSE"
    printf 'notices\n' > "$1/usr/share/licenses/virtrigaud/THIRD_PARTY_NOTICES"
    printf '{"component":"%s","platforms":["linux/amd64","linux/arm64"],"modules":[{"path":"example.com/m"}]}\n' \
        "$2" > "$1/usr/share/licenses/virtrigaud/third-party-components.json"
}

# distroless DIR: a manager image filesystem (dpkg status.d, no shell).
distroless() {
    rm -rf "$1"
    mkdir -p "$1/var/lib/dpkg/status.d" "$1/usr/share/doc/base-files" "$1/usr/share/doc/tzdata" "$1/etc"
    printf 'Package: base-files\nStatus: install ok installed\nVersion: 1\n' > "$1/var/lib/dpkg/status.d/base-files"
    printf 'd41d8cd98f00b204e9800998ecf8427e  etc/issue\n' > "$1/var/lib/dpkg/status.d/base-files.md5sums"
    printf 'Package: tzdata\nVersion: 1\n' > "$1/var/lib/dpkg/status.d/tzdata"
    printf 'copyright\n' > "$1/usr/share/doc/base-files/copyright"
    printf 'copyright\n' > "$1/usr/share/doc/tzdata/copyright"
    printf 'root:x:0:0:root:/root:/sbin/nologin\nnonroot:x:65532:65532::/home/nonroot:/sbin/nologin\n' > "$1/etc/passwd"
    printf '#!/bin/true\n' > "$1/manager"
    chmod 0755 "$1/manager"
    attribution "$1" manager
}

# debian DIR: a provider-vsphere image filesystem (dpkg status, qemu-utils).
debian() {
    rm -rf "$1"
    mkdir -p "$1/var/lib/dpkg/info" "$1/usr/share/doc/libc6" "$1/usr/share/doc/qemu-utils" \
        "$1/usr/share/doc/gcc-12-base" "$1/usr/local/bin" "$1/usr/bin" "$1/etc"
    {
        printf 'Package: libc6\nStatus: install ok installed\nArchitecture: amd64\nDescription: C library\n multi-line\n\n'
        printf 'Package: qemu-utils\nStatus: install ok installed\n\n'
        printf 'Package: libgcc-s1\nStatus: install ok installed\n\n'
        printf 'Package: removed-pkg\nStatus: deinstall ok config-files\n'
    } > "$1/var/lib/dpkg/status"
    printf 'copyright\n' > "$1/usr/share/doc/libc6/copyright"
    printf 'copyright\n' > "$1/usr/share/doc/qemu-utils/copyright"
    printf 'copyright\n' > "$1/usr/share/doc/gcc-12-base/copyright"
    # Debian links some doc directories to another package's.
    ln -s gcc-12-base "$1/usr/share/doc/libgcc-s1"
    printf '/.\n/usr\n/usr/bin\n/usr/bin/qemu-img\n' > "$1/var/lib/dpkg/info/qemu-utils.list"
    printf 'qemu-img\n' > "$1/usr/bin/qemu-img"
    chmod 0755 "$1/usr/bin/qemu-img"
    printf 'root:x:0:0:root:/root:/bin/bash\napp:x:65532:65532::/home/app:/bin/bash\n' > "$1/etc/passwd"
    printf '#!/bin/true\n' > "$1/usr/local/bin/provider-vsphere"
    chmod 0755 "$1/usr/local/bin/provider-vsphere"
    attribution "$1" provider-vsphere
}

# alpine DIR: a kubectl image filesystem.
alpine() {
    rm -rf "$1"
    mkdir -p "$1/lib/apk/db" "$1/usr/local/bin" "$1/etc" \
        "$1/usr/share/licenses/kubernetes/LICENSES/vendor/example.com/m" "$1/usr/share/licenses/virtrigaud"
    printf 'P:busybox\nV:1\nL:GPL-2.0-only\n\nP:musl\nV:1\nL:MIT\n' > "$1/lib/apk/db/installed"
    printf 'apache\n' > "$1/usr/share/licenses/kubernetes/LICENSE"
    printf 'mit\n' > "$1/usr/share/licenses/kubernetes/LICENSES/vendor/example.com/m/LICENSE"
    cp "${repo_license}" "$1/usr/share/licenses/virtrigaud/LICENSE"
    printf 'root:x:0:0:root:/root:/bin/sh\nnonroot:x:65532:65532::/home/nonroot:/bin/sh\n' > "$1/etc/passwd"
    printf '#!/bin/true\n' > "$1/usr/local/bin/kubectl"
    chmod 0755 "$1/usr/local/bin/kubectl"
}

r="${work}/rootfs"
cfg="${work}/inspect.json"
mcfg() { config "${cfg}" '["/manager"]' "${1-65532:65532}" "${2:-amd64}"; }

# --- manager (distroless) from a root filesystem directory ---------------------

distroless "${r}"; mcfg
check 0 "manager: complete filesystem passes" inspect --config "${cfg}" manager "${r}"
expect_out "2 Debian packages carry"

distroless "${r}"; rm "${r}/usr/share/licenses/virtrigaud/THIRD_PARTY_NOTICES"; mcfg
check 1 "manager: missing THIRD_PARTY_NOTICES" inspect --config "${cfg}" manager "${r}"

distroless "${r}"; : > "${r}/usr/share/licenses/virtrigaud/LICENSE"; mcfg
check 1 "manager: empty LICENSE" inspect --config "${cfg}" manager "${r}"

distroless "${r}"; printf 'other licence\n' > "${r}/usr/share/licenses/virtrigaud/LICENSE"; mcfg
check 1 "manager: LICENSE is not the repository LICENSE" inspect --config "${cfg}" manager "${r}"

distroless "${r}"; attribution "${r}" provider-libvirt; mcfg
check 1 "manager: inventory of another component" inspect --config "${cfg}" manager "${r}"

distroless "${r}"; printf 'not json' > "${r}/usr/share/licenses/virtrigaud/third-party-components.json"; mcfg
check 1 "manager: inventory is not JSON" inspect --config "${cfg}" manager "${r}"

distroless "${r}"; mcfg 65532:65532 s390x
check 1 "manager: inventory does not cover the image platform" inspect --config "${cfg}" manager "${r}"

distroless "${r}"; config "${cfg}" '["/bin/sh"]' 65532:65532
check 1 "manager: unexpected entrypoint" inspect --config "${cfg}" manager "${r}"

distroless "${r}"; chmod 0644 "${r}/manager"; mcfg
check 1 "manager: entrypoint is not executable" inspect --config "${cfg}" manager "${r}"

distroless "${r}"; mcfg ""
check 1 "manager: no user (root)" inspect --config "${cfg}" manager "${r}"

distroless "${r}"; mcfg 0:0
check 1 "manager: user 0" inspect --config "${cfg}" manager "${r}"

distroless "${r}"; mcfg nonroot
check 0 "manager: user name resolved through /etc/passwd" inspect --config "${cfg}" manager "${r}"

distroless "${r}"; mcfg root
check 1 "manager: user name that resolves to root" inspect --config "${cfg}" manager "${r}"

distroless "${r}"; rm "${r}/usr/share/doc/tzdata/copyright"; mcfg
check 1 "manager: distroless package without copyright" inspect --config "${cfg}" manager "${r}"
expect_out "without /usr/share/doc/<package>/copyright: tzdata"

distroless "${r}"; rm -r "${r}/var/lib/dpkg"; mcfg
check 1 "manager: no dpkg database" inspect --config "${cfg}" manager "${r}"

for dev in vrtg-helper vrtg-agent vrtg-launcher-qemu-img qemu-img cloud-hypervisor vrtg-authority-signer; do
    distroless "${r}"; mkdir -p "${r}/usr/libexec"; printf 'x' > "${r}/usr/libexec/${dev}"; mcfg
    check 1 "manager: development-only program ${dev}" inspect --config "${cfg}" manager "${r}"
done

distroless "${r}"; mkdir -p "${r}/usr/share/doc/vrtg-helper-notes"; mcfg
check 0 "manager: a directory of a similar name is not a program" inspect --config "${cfg}" manager "${r}"

# A symlink that points outside the image must not reach the host.
distroless "${r}"
mkdir -p "${work}/host/virtrigaud"
cp "${r}/usr/share/licenses/virtrigaud/"* "${work}/host/virtrigaud/"
rm -r "${r}/usr/share/licenses/virtrigaud"
ln -s "${work}/host/virtrigaud" "${r}/usr/share/licenses/virtrigaud"
mcfg
check 1 "manager: absolute symlink is resolved inside the image" inspect --config "${cfg}" manager "${r}"

distroless "${r}"
mv "${r}/usr/share/licenses/virtrigaud" "${r}/usr/share/licenses/vr"
ln -s vr "${r}/usr/share/licenses/virtrigaud"
mcfg
check 0 "manager: relative symlink inside the image is followed" inspect --config "${cfg}" manager "${r}"

# --- provider-vsphere (Debian) ---------------------------------------------------

vcfg() { config "${cfg}" '["/usr/local/bin/provider-vsphere"]' "${1:-app}"; }

debian "${r}"; vcfg
check 0 "vsphere: Debian filesystem with a packaged qemu-img passes" inspect --config "${cfg}" provider-vsphere "${r}"
expect_out "note  /usr/bin/qemu-img is installed by a Debian package"
expect_out "3 Debian packages carry"

debian "${r}"; printf 'x' > "${r}/usr/local/bin/qemu-img"; vcfg
check 1 "vsphere: an unpackaged qemu-img fails" inspect --config "${cfg}" provider-vsphere "${r}"
expect_out "development-only programs present: /usr/local/bin/qemu-img"

debian "${r}"; rm "${r}/usr/share/doc/libc6/copyright"; vcfg
check 1 "vsphere: package without copyright" inspect --config "${cfg}" provider-vsphere "${r}"
expect_out "copyright: libc6$"

debian "${r}"; rm "${r}/usr/share/doc/gcc-12-base/copyright"; vcfg
check 1 "vsphere: dangling doc directory link" inspect --config "${cfg}" provider-vsphere "${r}"
expect_out "copyright: libgcc-s1$"

debian "${r}"; printf 'Package: ghost\nStatus: install ok installed\n' > "${r}/var/lib/dpkg/status"; vcfg
check 1 "vsphere: installed package with no doc directory" inspect --config "${cfg}" provider-vsphere "${r}"

debian "${r}"; vcfg 65532
check 0 "vsphere: numeric user" inspect --config "${cfg}" provider-vsphere "${r}"

debian "${r}"; vcfg nobody
check 1 "vsphere: user missing from /etc/passwd" inspect --config "${cfg}" provider-vsphere "${r}"

# --- kubectl (Alpine) -------------------------------------------------------------

kcfg() { config "${cfg}" '["/usr/local/bin/kubectl"]' 65532:65532; }

alpine "${r}"; kcfg
check 0 "kubectl: licence material present" inspect --config "${cfg}" kubectl "${r}"

alpine "${r}"; rm -r "${r}/usr/share/licenses/kubernetes"; kcfg
check 1 "kubectl: no Kubernetes licence material (the v0.4.3 image)" inspect --config "${cfg}" kubectl "${r}"
expect_out "kubernetes/LICENSE missing"

alpine "${r}"; rm -r "${r}/usr/share/licenses/kubernetes/LICENSES/vendor"; kcfg
check 1 "kubectl: no vendored licences" inspect --config "${cfg}" kubectl "${r}"

alpine "${r}"; : > "${r}/usr/share/licenses/kubernetes/LICENSES/vendor/example.com/m/LICENSE"; kcfg
check 1 "kubectl: an empty vendored licence" inspect --config "${cfg}" kubectl "${r}"

alpine "${r}"; rm "${r}/usr/share/licenses/virtrigaud/LICENSE"; kcfg
check 1 "kubectl: no VirtRigaud LICENSE" inspect --config "${cfg}" kubectl "${r}"

alpine "${r}"; printf 'P:busybox\nV:1\n\nP:musl\nL:MIT\n' > "${r}/lib/apk/db/installed"; kcfg
check 1 "kubectl: Alpine package without a licence" inspect --config "${cfg}" kubectl "${r}"
expect_out "without a recorded licence: busybox"

alpine "${r}"; rm "${r}/lib/apk/db/installed"; kcfg
check 1 "kubectl: no Alpine package database" inspect --config "${cfg}" kubectl "${r}"

# --- archive formats -----------------------------------------------------------------

# docker export: the flat filesystem in one tar.
distroless "${r}"; mcfg
tar -cf "${work}/export.tar" -C "${r}" .
check 0 "docker export archive" inspect --config "${cfg}" manager "${work}/export.tar"
check 2 "docker export archive without --config" inspect manager "${work}/export.tar"

# layers DIR: split the manager filesystem into a base layer and an
# application layer, plus a third layer that the caller may fill.
layers() {
    rm -rf "$1"
    mkdir -p "$1/l1" "$1/l2" "$1/l3"
    distroless "${work}/full"
    cp -a "${work}/full/var" "${work}/full/etc" "$1/l1/"
    mkdir -p "$1/l2/usr/share"
    cp -a "${work}/full/manager" "$1/l2/"
    cp -a "${work}/full/usr/share/licenses" "$1/l2/usr/share/"
    cp -a "${work}/full/usr/share/doc" "$1/l1/usr-doc"
    mkdir -p "$1/l1/usr/share"
    mv "$1/l1/usr-doc" "$1/l1/usr/share/doc"
}

# image_config FILE: an OCI image configuration.
image_config() {
    printf '{"architecture":"amd64","os":"linux","config":{"Entrypoint":["/manager"],"User":"65532:65532"},"rootfs":{"type":"layers","diff_ids":[]}}\n' > "$1"
}

# docker_save DIR OUT: a docker save archive of the layers in DIR.
docker_save() {
    local s="${work}/save"
    rm -rf "${s}"
    mkdir -p "${s}"
    image_config "${s}/config.json"
    local list="" sep="" i
    for i in 1 2 3; do
        mkdir -p "${s}/layer${i}"
        tar -cf "${s}/layer${i}/layer.tar" -C "$1/l${i}" .
        list+="${sep}\"layer${i}/layer.tar\""
        sep=","
    done
    printf '[{"Config":"config.json","RepoTags":["t:latest"],"Layers":[%s]}]\n' "${list}" > "${s}/manifest.json"
    tar -cf "$2" -C "${s}" .
}

# oci_layout DIR OUT: an OCI image layout (directory) of the layers in DIR,
# gzip-compressed, behind an index with two platforms.
oci_layout() {
    local o="$2" d i layers="" sep=""
    rm -rf "${o}"
    mkdir -p "${o}/blobs/sha256"
    printf '{"imageLayoutVersion":"1.0.0"}\n' > "${o}/oci-layout"
    put() { d="$(sha256sum "$1" | cut -d' ' -f1)"; mv "$1" "${o}/blobs/sha256/${d}"; }
    for i in 1 2 3; do
        tar -czf "${work}/blob" -C "$1/l${i}" .
        put "${work}/blob"
        layers+="${sep}{\"mediaType\":\"application/vnd.oci.image.layer.v1.tar+gzip\",\"digest\":\"sha256:${d}\",\"size\":1}"
        sep=","
    done
    image_config "${work}/blob"; put "${work}/blob"
    printf '{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":"sha256:%s","size":1},"layers":[%s]}\n' \
        "${d}" "${layers}" > "${work}/blob"
    put "${work}/blob"
    local amd64="${d}"
    printf '{"schemaVersion":2,"config":{"digest":"sha256:0000"},"layers":[]}\n' > "${work}/blob"
    put "${work}/blob"
    printf '{"schemaVersion":2,"manifests":[{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":"sha256:%s","size":1,"platform":{"os":"linux","architecture":"arm64"}},{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":"sha256:%s","size":1,"platform":{"os":"linux","architecture":"amd64"}}]}\n' \
        "${d}" "${amd64}" > "${o}/index.json"
}

l="${work}/layers"

layers "${l}"
docker_save "${l}" "${work}/save.tar"
check 0 "docker save archive" inspect manager "${work}/save.tar"

layers "${l}"
mkdir -p "${l}/l3/usr/share/licenses/virtrigaud"
: > "${l}/l3/usr/share/licenses/virtrigaud/.wh.THIRD_PARTY_NOTICES"
docker_save "${l}" "${work}/save.tar"
check 1 "docker save: a whiteout in a later layer removes a file" inspect manager "${work}/save.tar"
expect_out "THIRD_PARTY_NOTICES missing"

layers "${l}"
mkdir -p "${l}/l3/usr/share/licenses/virtrigaud"
: > "${l}/l3/usr/share/licenses/virtrigaud/.wh..wh..opq"
printf 'notices\n' > "${l}/l3/usr/share/licenses/virtrigaud/THIRD_PARTY_NOTICES"
docker_save "${l}" "${work}/save.tar"
check 1 "docker save: an opaque directory hides the lower layers" inspect manager "${work}/save.tar"
expect_out "LICENSE missing"

layers "${l}"
mkdir -p "${l}/l3/usr/libexec"
printf 'x' > "${l}/l3/usr/libexec/vrtg-helper"
docker_save "${l}" "${work}/save.tar"
check 1 "docker save: development-only program in a later layer" inspect manager "${work}/save.tar"

layers "${l}"
mkdir -p "${l}/l2/usr/libexec" "${l}/l3/usr/libexec"
printf 'x' > "${l}/l2/usr/libexec/vrtg-helper"
: > "${l}/l3/usr/libexec/.wh.vrtg-helper"
docker_save "${l}" "${work}/save.tar"
check 0 "docker save: a program removed by a whiteout is gone" inspect manager "${work}/save.tar"

layers "${l}"
oci_layout "${l}" "${work}/oci"
check 0 "OCI layout: the amd64 manifest is picked from the index" inspect manager "${work}/oci"
check 2 "OCI layout: a platform the index does not list" inspect --platform linux/ppc64le manager "${work}/oci"

layers "${l}"
oci_layout "${l}" "${work}/oci"
tar -cf "${work}/oci.tar" -C "${work}/oci" .
check 0 "OCI layout in a tar file" inspect manager "${work}/oci.tar"

layers "${l}"
oci_layout "${l}" "${work}/oci"
config "${cfg}" '["/manager"]' 0:0
check 1 "--config replaces the image's own configuration" inspect --config "${cfg}" manager "${work}/oci"

# --- usage -----------------------------------------------------------------------------

distroless "${r}"; mcfg
check 2 "unknown component" inspect --config "${cfg}" provider-mock "${r}"
check 2 "missing image" inspect --config "${cfg}" manager "${work}/none"
check 2 "a directory needs --config" inspect manager "${r}"
check 2 "missing --license file" inspect --config "${cfg}" --license "${work}/none" manager "${r}"
check 2 "no arguments" inspect
printf 'garbage' > "${work}/garbage.tar"
check 2 "a file that is not an archive" inspect --config "${cfg}" manager "${work}/garbage.tar"

check 0 "--dev: development images (hack/inspect-image-dev_test.py)" python3 "${here}/inspect-image-dev_test.py"

echo "${pass} passed, ${fail} failed"
[[ "${fail}" -eq 0 ]]
