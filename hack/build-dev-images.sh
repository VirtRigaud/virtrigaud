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

# build-dev-images.sh: build the development container images of the manager
# and the Cloud Hypervisor Provider into local OCI archives.
#
# Usage:
#   hack/build-dev-images.sh PREVIEW_DIR OUTDIR
#       Build one linux/amd64 image per development image Dockerfile
#       (packaging/dev-images/) from the programs in PREVIEW_DIR, the output
#       of hack/build-dev-preview.sh for the commit checked out here, into
#       OUTDIR (which must not exist, or be empty) as
#       <component>-dev-image.oci.tar. Everything else an image holds or is
#       made with (the Dockerfiles, the attribution and its generator) is
#       taken from a fresh checkout of that commit, which the image's
#       revision label names: changes in the working tree are not used, and this
#       script itself must be the commit's. Each image is checked with
#       hack/inspect-image.py --dev, against the SHA-256 of the program in
#       PREVIEW_DIR.
#   hack/build-dev-images.sh --compare DIR_A DIR_B
#       Check every image of two output directories and compare the manifest
#       digests. Exit 0 only when every digest is identical. Symbolic links
#       and two names of one file are refused, but a copy cannot be told from
#       a second build: that the two are separate builds is up to the caller.
#
# NOT FOR PRODUCTION USE, and not release artefacts. The script never logs in
# to a registry and never pushes: the only output is the local archives.
#
# The images are meant to be reproducible: the Dockerfiles only copy files,
# the base image is pinned by digest, the timestamps are those of the commit
# (SOURCE_DATE_EPOCH with rewrite-timestamp), the attestations that record
# the build's own time are off, and BuildKit, whose compressor decides the
# layer bytes, is pinned below. Each run stages its own build context,
# generates the attribution again and uses a new builder with an empty cache.
# Another BuildKit or base image may give other digests.
#
# Needs docker with buildx (the builder runs as a container), Go and python3.
#
# Exit status: 0 on success, 1 on a refusal, a failed build or a difference,
# 2 on a usage error.
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# Where the checks are taken from: this tree, or the checkout of the commit.
SRC="${REPO_ROOT}"

COMPONENTS=(manager provider-cloudhypervisor)
SUFFIX=dev-linux-amd64
IMAGE_SUFFIX=dev-image.oci.tar
SUMS=checksums-dev.txt
INFO=BUILD-INFO-dev.txt
# A different BuildKit may compress a layer to different bytes.
BUILDKIT_IMAGE="moby/buildkit:v0.35.2@sha256:806a47f64ca083ba5729962932a9a5221cce2caf09948e20e671161835091f0c"

die() {
    echo "build-dev-images: $*" >&2
    exit 1
}

usage() {
    sed -n '/^# Usage:/,/^# NOT FOR/p' "${BASH_SOURCE[0]}" | sed '$d' | sed 's/^# \{0,1\}//' >&2
    exit 2
}

# inspect COMPONENT ARCHIVE [SHA256]: check the archive (and that its program
# has that SHA-256), show the report and set DIGEST to its manifest digest.
inspect() {
    local out expect=()
    [[ -f "$2" && ! -L "$2" ]] || die "$2 does not exist or is not a regular file"
    [[ $# -lt 3 ]] || expect=(--program-sha256 "$3")
    out="$(python3 -I "${SRC}/hack/inspect-image.py" --dev "${expect[@]}" "$1" "$2")" || {
        echo "${out}" >&2
        die "$2 is not a valid development image"
    }
    echo "${out}"
    DIGEST="$(sed -n 's/^digest \(sha256:[0-9a-f]\{64\}\)$/\1/p' <<<"${out}")"
    [[ "${DIGEST}" =~ ^sha256:[0-9a-f]{64}$ ]] || die "no manifest digest for $2"
}

compare() {
    local c a b differ=0
    [[ -d "$1" && -d "$2" ]] || die "$1 or $2 is not a directory"
    [[ ! "$1" -ef "$2" ]] || die "$1 and $2 are the same directory; compare two separate builds"
    for c in "${COMPONENTS[@]}"; do
        [[ ! "$1/${c}-${IMAGE_SUFFIX}" -ef "$2/${c}-${IMAGE_SUFFIX}" ]] ||
            die "the two ${c}-${IMAGE_SUFFIX} are the same file; compare two separate builds"
        inspect "${c}" "$1/${c}-${IMAGE_SUFFIX}"
        a="${DIGEST}"
        inspect "${c}" "$2/${c}-${IMAGE_SUFFIX}"
        b="${DIGEST}"
        if [[ "${a}" == "${b}" ]]; then
            echo "build-dev-images: ${c}: identical manifest digest ${a}"
        else
            echo "build-dev-images: ${c}: the manifest digests differ: ${a} and ${b}" >&2
            differ=1
        fi
    done
    [[ "${differ}" -eq 0 ]] || die "the images are not reproducible"
}

# info KEY: the value of KEY in the preview's build information.
info() {
    sed -n "s/^$1: //p" "${PREVIEW}/${INFO}"
}

# program_sha256 COMPONENT: the program's digest in the preview's checksums.
program_sha256() {
    awk -v n="$1-${SUFFIX}" '{ f = $2; sub(/^\*/, "", f) } f == n { print $1 }' "${PREVIEW}/${SUMS}"
}

case "${1:-}" in
--compare)
    [[ $# -eq 3 ]] || usage
    compare "$2" "$3"
    exit 0
    ;;
-*) usage ;;
esac
[[ $# -eq 2 ]] || usage
PREVIEW="$1"
OUT="$2"

[[ -f "${PREVIEW}/${SUMS}" && -f "${PREVIEW}/${INFO}" ]] ||
    die "${PREVIEW} is not an output directory of hack/build-dev-preview.sh"
PREVIEW="$(cd "${PREVIEW}" && pwd)"
(cd "${PREVIEW}" && sha256sum --check --strict --quiet "${SUMS}") ||
    die "the files of ${PREVIEW} do not match ${SUMS}"
VERSION="$(info version)"
COMMIT="$(info commit)"
[[ "${VERSION}" =~ ^v[0-9A-Za-z.-]+\+dev$ ]] || die "${INFO} has no valid version"
[[ "${COMMIT}" =~ ^[0-9a-f]{40}$ ]] || die "${INFO} has no valid commit"
[[ "$(info dirty)" == false ]] || die "the programs were built from a tree with uncommitted files"
for c in "${COMPONENTS[@]}"; do
    # sha256sum checked every listed file; make sure this one is listed once.
    [[ "$(program_sha256 "${c}")" =~ ^[0-9a-f]{64}$ ]] || die "${SUMS} does not list ${c}-${SUFFIX} once"
    [[ -f "${PREVIEW}/${c}-${SUFFIX}" && ! -L "${PREVIEW}/${c}-${SUFFIX}" ]] || die "${c}-${SUFFIX} is not a regular file"
done
if [[ -e "${OUT}" ]]; then
    [[ -d "${OUT}" ]] || die "${OUT} exists and is not a directory"
    [[ -z "$(ls -A "${OUT}")" ]] || die "${OUT} is not empty"
fi
mkdir -p "${OUT}"
OUT="$(cd "${OUT}" && pwd)"
cd "${REPO_ROOT}"
head="$(git rev-parse --verify HEAD)" || die "cannot read the commit checked out here"
[[ "${head}" == "${COMMIT}" ]] || die "the programs are of commit ${COMMIT}, which is not checked out here"

work="$(mktemp -d)"
builder="virtrigaud-dev-images-$$-${RANDOM}"
cleanup() {
    docker buildx rm --force "${builder}" >/dev/null 2>&1 || true
    rm -rf "${work}"
}
trap cleanup EXIT

# The revision label names the commit, so everything in the image must come
# from it. No check of the working tree can show that: git status leaves out
# what the configuration, the exclude file or an index flag hides. So the
# commit is fetched into a new repository, which has its own configuration,
# attributes and index, and no replacement objects or hooks of this one. A
# fetch, unlike a local clone, also computes every object's name again, so a
# missing or damaged object is an error.
SRC="${work}/src"
unset "${!GIT_@}"
export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1 GIT_NO_REPLACE_OBJECTS=1
git init --quiet --template= -- "${SRC}"
git -C "${SRC}" fetch --quiet --no-tags --depth 1 -- "${REPO_ROOT}" HEAD || die "cannot read commit ${COMMIT} here"
git -C "${SRC}" checkout --quiet --detach FETCH_HEAD || die "cannot check out ${COMMIT}"
[[ "$(git -C "${SRC}" rev-parse --verify HEAD)" == "${COMMIT}" ]] || die "the fetched commit is not ${COMMIT}"
status="$(git -C "${SRC}" status --porcelain --ignored)" || die "cannot check the files of ${COMMIT}"
[[ -z "${status}" ]] || die "the files checked out are not those of ${COMMIT}: ${status}"
cmp -s "${REPO_ROOT}/hack/build-dev-images.sh" "${SRC}/hack/build-dev-images.sh" ||
    die "this script is not the one of commit ${COMMIT}"
SOURCE_DATE_EPOCH="$(git -C "${SRC}" show -s --format=%ct "${COMMIT}")"
[[ "${SOURCE_DATE_EPOCH}" =~ ^[0-9]+$ ]] || die "no commit time for ${COMMIT}"
export SOURCE_DATE_EPOCH
cd "${SRC}"
# As in hack/build-dev-preview.sh: no Go setting from outside the commit.
export GOENV=off GOFLAGS= GOWORK=off

./hack/retry.sh docker pull --quiet "${BUILDKIT_IMAGE}"
docker buildx create --name "${builder}" --driver docker-container --driver-opt "image=${BUILDKIT_IMAGE}" --bootstrap

for c in "${COMPONENTS[@]}"; do
    ctx="${work}/${c}"
    archive="${OUT}/${c}-${IMAGE_SUFFIX}"
    mkdir "${ctx}"
    cp -- "${PREVIEW}/${c}-${SUFFIX}" "${ctx}/"
    # Also checks that every module compiled into the program is attributed.
    go run ./hack/third-party-notices generate -component "${c}-dev" -binary "${ctx}/${c}-${SUFFIX}" -o "${work}/notices"
    # COPY keeps these modes.
    install -m 0644 -- "${work}/notices/${c}-dev/"{LICENSE,THIRD_PARTY_NOTICES,third-party-components.json} "${ctx}/"
    echo "build-dev-images: ${c} (${VERSION}, commit ${COMMIT}, SOURCE_DATE_EPOCH ${SOURCE_DATE_EPOCH})"
    ./hack/retry.sh docker buildx build --builder "${builder}" --platform linux/amd64 \
        --no-cache --provenance=false --sbom=false --progress=plain \
        --build-arg "VERSION=${VERSION}" --build-arg "REVISION=${COMMIT}" \
        --build-arg "SOURCE_DATE_EPOCH=${SOURCE_DATE_EPOCH}" \
        --file "packaging/dev-images/${c}.Dockerfile" \
        --output "type=oci,dest=${archive},rewrite-timestamp=true" \
        "${ctx}"
    inspect "${c}" "${archive}" "$(program_sha256 "${c}")"
done
echo "build-dev-images: ${#COMPONENTS[@]} development images in ${OUT}; nothing was pushed"
