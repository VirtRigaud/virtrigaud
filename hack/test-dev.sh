#!/usr/bin/env bash
# Runs go vet and the tests of a development build (the virtrigaud_dev build
# tag) with the race detector. The per-host agent, its enrolment and the
# clustered Cloud Hypervisor paths exist only in that build, so `make test`
# never runs their tests.
#
# This script only vets and tests; it builds no artefact. The build tag is named
# here, not in the Makefile or a workflow, because
# internal/devgate.TestNoReleaseBuildUsesTheDevTag refuses it there, so that no
# release build can compile the development gate in.
#
# Needs KUBEBUILDER_ASSETS (exported by `make test-dev`) and helm: the chart
# render tests skip without helm.
#
# CI splits the work so that no job runs for most of its time limit. The
# controller package (envtest) takes most of the time, so it is split by test
# name (the ordinary tests) and by source file (the Ginkgo specs) into shards
# (hack/shard-tests.py), and the rest runs in one job:
#
#   TEST_DEV_SCOPE=all         (default) vet everything, test every package.
#   TEST_DEV_SCOPE=rest        vet everything, test every package but
#                              internal/controller.
#   TEST_DEV_SCOPE=controller  test internal/controller only; needs
#                              TEST_DEV_SHARD=K/N (shard K of N) and runs the
#                              tests of that shard (no vet: `rest` vets).
#
# After the shards, every test and spec of the controller package ran once and
# only once, and `rest` ran every other package: hack/shard-tests.py check
# proves the first part (each shard job runs it), and `rest` is the
# complement by construction.
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "${REPO_ROOT}"

TAG=virtrigaud_dev
CONTROLLER_PKG=./internal/controller
SCOPE="${TEST_DEV_SCOPE:-all}"

if [[ -z "${KUBEBUILDER_ASSETS:-}" ]]; then
  echo "test-dev: KUBEBUILDER_ASSETS is not set; run make test-dev" >&2
  exit 1
fi
if ! command -v helm >/dev/null 2>&1; then
  echo "test-dev: helm is not installed; the chart render tests would skip" >&2
  exit 1
fi

# The per-package timeout must stay below the CI job's 60 minutes. The whole
# controller package under the race detector took about 27 minutes on a CI
# runner before it was sharded (nine tenths of it the one Ginkgo suite).
TEST_FLAGS=(-tags "${TAG}" -race -count=1 -timeout 45m)

vet() {
  echo "test-dev: go vet (development build)"
  go list -tags "${TAG}" ./... | grep -v '/test/integration' | xargs go vet -tags "${TAG}"
}

case "${SCOPE}" in
all)
  vet
  echo "test-dev: go test (development build, race detector)"
  go list -tags "${TAG}" ./... | grep -v '/test/e2e' | grep -v '/test/integration' | \
    xargs go test "${TEST_FLAGS[@]}"
  ;;
rest)
  vet
  echo "test-dev: go test (development build, race detector), every package but ${CONTROLLER_PKG}"
  # go list prints import paths; the controller's is the module path plus the
  # package directory.
  controller_import="$(go list -tags "${TAG}" "${CONTROLLER_PKG}")"
  go list -tags "${TAG}" ./... | grep -v '/test/e2e' | grep -v '/test/integration' | \
    grep -vx "${controller_import}" | xargs go test "${TEST_FLAGS[@]}"
  ;;
controller)
  shard="${TEST_DEV_SHARD:-}"
  if [[ ! "${shard}" =~ ^[1-9][0-9]*/[1-9][0-9]*$ ]]; then
    echo "test-dev: TEST_DEV_SCOPE=controller needs TEST_DEV_SHARD=K/N" >&2
    exit 1
  fi
  echo "test-dev: every test and spec of ${CONTROLLER_PKG} is in exactly one of ${shard#*/} shards"
  hack/shard-tests.py check "${CONTROLLER_PKG}" "${shard#*/}" -tags "${TAG}"
  # Captured with $(...), not read from a process substitution: a failure of
  # the script must fail the shard, and an empty argument list would run the
  # whole package.
  args_out="$(hack/shard-tests.py args "${CONTROLLER_PKG}" "${shard}" -tags "${TAG}")" || {
    echo "test-dev: hack/shard-tests.py args failed" >&2
    exit 1
  }
  mapfile -t shard_args <<<"${args_out}"
  if [[ "${#shard_args[@]}" -lt 1 || -z "${shard_args[0]}" ]]; then
    echo "test-dev: hack/shard-tests.py printed no arguments for shard ${shard}" >&2
    exit 1
  fi
  echo "test-dev: go test ${CONTROLLER_PKG} shard ${shard} (development build, race detector)"
  go test "${TEST_FLAGS[@]}" "${CONTROLLER_PKG}" "${shard_args[@]}"
  ;;
*)
  echo "test-dev: unknown TEST_DEV_SCOPE ${SCOPE} (all, rest or controller)" >&2
  exit 1
  ;;
esac
