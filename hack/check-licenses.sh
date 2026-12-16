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

# check-licenses.sh check|report|tool
#
#   check   Fail if a Go dependency of the root, sdk or proto module is under
#           a licence outside ALLOWED_LICENSES, or its licence is unknown.
#   report  Print a CSV of every Go dependency and its licence, for
#           third-party attribution (module, licence URL, licence).
#   tool    Install go-licenses if needed and print its path (used by
#           make verify-notices and make update-notices-review).
#
# Uses go-licenses at the pinned GO_LICENSES_VERSION. Only Go module
# dependencies are covered: container base images and binaries added to
# images (for example qemu-img) are reviewed separately.

set -euo pipefail

GO_LICENSES_VERSION="${GO_LICENSES_VERSION:-v2.0.1}"
# Licences of the current dependency tree. Adding a licence here is a
# maintainer decision; see docs/licensing.md. Keep the "accepted" list of
# hack/third-party-notices/licenses.json in step with this one.
ALLOWED_LICENSES="${ALLOWED_LICENSES:-Apache-2.0,BSD-2-Clause,BSD-3-Clause,MIT,ISC}"
MODULES=(. sdk proto)
SELF="github.com/projectbeskar/virtrigaud"

mode="${1:-check}"
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
gobin="${root}/bin"
tool="${gobin}/go-licenses-${GO_LICENSES_VERSION}"

if [[ ! -x "${tool}" ]]; then
    mkdir -p "${gobin}"
    tmp="$(mktemp -d)"
    trap 'rm -rf "${tmp}"' EXIT
    GOBIN="${tmp}" go install "github.com/google/go-licenses/v2@${GO_LICENSES_VERSION}"
    mv "${tmp}/go-licenses" "${tool}"
fi

status=0
for m in "${MODULES[@]}"; do
    case "${mode}" in
        check)
            echo "==> ${m}: checking licences (allowed: ${ALLOWED_LICENSES})"
            if ! (cd "${root}/${m}" && "${tool}" check ./... \
                    --ignore "${SELF}" \
                    --allowed_licenses="${ALLOWED_LICENSES}"); then
                status=1
            fi
            ;;
        report)
            (cd "${root}/${m}" && "${tool}" report ./... --ignore "${SELF}" 2>/dev/null)
            ;;
        tool)
            # Print the path of the pinned go-licenses binary (installed above).
            echo "${tool}"
            exit 0
            ;;
        *)
            echo "usage: $0 check|report|tool" >&2
            exit 2
            ;;
    esac
done

if [[ "${mode}" == "report" ]]; then
    exit 0
fi
if [[ ${status} -ne 0 ]]; then
    echo "A dependency is under a licence that is not allowed, or its licence is unknown." >&2
    echo "See docs/licensing.md for how to handle it." >&2
fi
exit ${status}
