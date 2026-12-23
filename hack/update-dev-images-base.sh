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

# update-dev-images-base.sh: move the development images to another build of
# their base image.
#
#   hack/update-dev-images-base.sh [sha256:DIGEST]
#
# Reads the image index of gcr.io/distroless/static (DIGEST, or by default
# what the tag nonroot names now), its linux/amd64 manifest and that image's
# configuration from the registry, without credentials, and checks each
# against its SHA-256. Then it writes the three documents byte for byte to
# packaging/dev-images/base/ and the digest to the FROM line of every
# development image Dockerfile, together: hack/inspect-image.py --dev follows
# the digests from the FROM line to the layers' diff IDs and refuses a record
# that does not match. The digests identify the image; review what changed in
# it yourself.
#
# Needs curl and python3. Not run by CI, and it needs no container engine.
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/.."
DIR=packaging/dev-images
REGISTRY=https://gcr.io/v2/distroless/static
IMAGE=gcr.io/distroless/static:nonroot
ACCEPT="application/vnd.oci.image.index.v1+json, application/vnd.oci.image.manifest.v1+json"

die() {
    echo "update-dev-images-base: $*" >&2
    exit 1
}

[[ $# -le 1 ]] || die "usage: $0 [sha256:DIGEST]"
[[ $# -eq 0 || "$1" =~ ^sha256:[0-9a-f]{64}$ ]] || die "$1 is not a digest"

tmp="$(mktemp -d)"
trap 'rm -rf "${tmp}"' EXIT

fetch() { curl -fsSL --proto '=https' --max-filesize 1048576 -H "Accept: ${ACCEPT}" -o "$2" "${REGISTRY}/$1"; }
digest() { echo "sha256:$(sha256sum "$1" | cut -d' ' -f1)"; }
# fetch_digest KIND DIGEST FILE
fetch_digest() {
    [[ "$2" =~ ^sha256:[0-9a-f]{64}$ ]] || die "bad digest $2"
    fetch "$1/$2" "$3"
    [[ "$(digest "$3")" == "$2" ]] || die "the registry sent other content for $2"
}

if [[ $# -eq 1 ]]; then
    fetch_digest manifests "$1" "${tmp}/index.json"
else
    fetch manifests/nonroot "${tmp}/index.json"
fi
index="$(digest "${tmp}/index.json")"
manifest="$(python3 -I -c 'import json, sys
print(*[d["digest"] for d in json.load(open(sys.argv[1]))["manifests"]
        if (d["platform"]["os"], d["platform"]["architecture"]) == ("linux", "amd64")])' "${tmp}/index.json")"
fetch_digest manifests "${manifest}" "${tmp}/manifest.json"
config="$(python3 -I -c 'import json, sys
print(json.load(open(sys.argv[1]))["config"]["digest"])' "${tmp}/manifest.json")"
fetch_digest blobs "${config}" "${tmp}/config.json"

mkdir -p "${DIR}/base"
cp -- "${tmp}"/{index,manifest,config}.json "${DIR}/base/"
sed -i -E "s|^FROM .*$|FROM ${IMAGE}@${index}|" "${DIR}"/*.Dockerfile
echo "update-dev-images-base: ${IMAGE}@${index}"
