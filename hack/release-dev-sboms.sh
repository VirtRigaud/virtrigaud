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

# release-dev-sboms.sh: write an SPDX SBOM for each file of the development
# preview, with syft.
#
#   SYFT=/path/to/syft hack/release-dev-sboms.sh PREVIEW BUNDLES INVENTORY OUTDIR
#
# PREVIEW is the output directory of hack/build-dev-preview.sh, BUNDLES that
# of hack/build-host-bundle.sh --sysext, INVENTORY the third-party-components
# file of the development builds. For each program, tarball and image,
# OUTDIR/sbom-dev-<file>.spdx.json is written.
#
# syft finds the Go modules of a program. It does not look inside a system
# extension image, and does not know the launcher, a C program: so the host
# bundle is unpacked and scanned as a directory, and the launcher and the
# components INVENTORY records for it are added. The document describes one
# package, the published file, with its SHA-256.
#
# The host bundle must be the form without the upstream Cloud Hypervisor files:
# nothing here would list what those contain.
#
# Exit status: 0 on success, 1 on a failure, 2 on a usage error.
set -euo pipefail

die() {
    echo "release-dev-sboms: $*" >&2
    exit 1
}

if [[ $# -ne 4 || ! -d "$1" || ! -d "$2" || ! -f "$3" || -z "$4" ]]; then
    echo "usage: SYFT=PATH $0 PREVIEW BUNDLES INVENTORY OUTDIR" >&2
    exit 2
fi
preview="$1" bundles="$2" inventory="$3" out="$4"
syft="${SYFT:-syft}"
command -v "${syft}" >/dev/null || die "syft is required (SYFT names it)"
launcher=usr/lib/virtrigaud/vrtg-launcher

tmp="$(mktemp -d)"
trap 'chmod -R u+rwX "${tmp}" 2>/dev/null; rm -rf "${tmp}"' EXIT
mkdir -p "${out}"
export SYFT_CHECK_FOR_APP_UPDATE=false

sha256() { sha256sum "$1" | cut -d' ' -f1; }

for f in "${preview}"/*-dev-linux-amd64; do
    [[ -f "${f}" ]] || die "${preview} holds no program"
    name="${f##*/}"
    "${syft}" scan "file:${f}" --quiet --output spdx-json >"${out}/sbom-dev-${name}.spdx.json" ||
        die "syft cannot scan ${name}"
done

# bundle_sbom FILE TREE: the SBOM of FILE, whose content is unpacked in TREE.
bundle_sbom() {
    local name="${1##*/}" tree="$2"
    [[ -f "${tree}/${launcher}" ]] || die "${name} holds no ${launcher}"
    [[ ! -e "${tree}/usr/lib/virtrigaud/runtimes" ]] ||
        die "${name} holds the upstream Cloud Hypervisor files, which this SBOM does not describe"
    "${syft}" scan "dir:${tree}" --source-name "${name}" --quiet --output spdx-json >"${tmp}/syft.json" ||
        die "syft cannot scan ${name}"
    jq --arg name "${name}" --arg sha "$(sha256 "$1")" --arg launcher "$(sha256 "${tree}/${launcher}")" \
        --arg path "/${launcher}" --slurpfile inventory "${inventory}" '
        ([.relationships[] | select(.spdxElementId == "SPDXRef-DOCUMENT" and .relationshipType == "DESCRIBES")
          | .relatedSpdxElement]) as $roots |
        if ($roots | length) != 1 then error("the document does not describe one package") else . end |
        $roots[0] as $root |
        [$inventory[0].components[] | select(any(.artefacts[]; startswith("host bundle " + $path + " ")))] as $parts |
        if ($parts | length) == 0 then error("the inventory records nothing for the launcher") else . end |
        .packages |= map(if .SPDXID == $root then
            .name = $name | .versionInfo = "sha256:" + $sha |
            .checksums = [{algorithm: "SHA256", checksumValue: $sha}] | .primaryPackagePurpose = "FILE"
          else . end) |
        .packages += [{
            name: "vrtg-launcher", SPDXID: "SPDXRef-Package-vrtg-launcher", versionInfo: ("sha256:" + $launcher),
            supplier: "NOASSERTION", downloadLocation: "NOASSERTION", filesAnalyzed: false,
            checksums: [{algorithm: "SHA256", checksumValue: $launcher}],
            licenseConcluded: "NOASSERTION", licenseDeclared: "Apache-2.0", copyrightText: "NOASSERTION"}] |
        .relationships += [{spdxElementId: $root, relationshipType: "CONTAINS",
            relatedSpdxElement: "SPDXRef-Package-vrtg-launcher"}] |
        reduce $parts[] as $p (.; ("SPDXRef-Package-launcher-" + $p.name) as $id |
            .packages += [{
                name: $p.name, SPDXID: $id, versionInfo: $p.version, supplier: "NOASSERTION",
                downloadLocation: (if ($p.sourceCode // "" | startswith("https://")) then $p.sourceCode else "NOASSERTION" end),
                filesAnalyzed: false, licenseConcluded: "NOASSERTION", licenseDeclared: ($p.licenses | join(" AND ")),
                copyrightText: "NOASSERTION", comment: ($p.artefacts | join("; "))}] |
            .relationships += [{spdxElementId: "SPDXRef-Package-vrtg-launcher", relationshipType: "CONTAINS",
                relatedSpdxElement: $id}])
    ' "${tmp}/syft.json" >"${out}/sbom-dev-${name}.spdx.json" || die "cannot write the SBOM of ${name}"
}

found=0
for f in "${bundles}"/*; do
    tree="${tmp}/${f##*/}"
    case "${f}" in
    *.tar.gz)
        mkdir "${tree}"
        tar -xzf "${f}" --no-same-owner --no-same-permissions -C "${tree}"
        ;;
    *.raw)
        unsquashfs -quiet -no-progress -no-xattrs -dest "${tree}" "${f}" >/dev/null ||
            die "cannot read ${f##*/} (unsquashfs is in the squashfs-tools package)"
        ;;
    *) die "${f##*/} is not a host bundle" ;;
    esac
    bundle_sbom "${f}" "${tree}"
    found=$((found + 1))
done
[[ "${found}" -eq 2 ]] || die "expected the tarball and the image, got ${found} files"
echo "release-dev-sboms: $(find "${out}" -name 'sbom-dev-*.spdx.json' | wc -l) SBOMs in ${out}"
