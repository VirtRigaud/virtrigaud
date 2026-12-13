#!/usr/bin/env bash
# The host side of a multi-host lab (development builds only): one Cloud
# Hypervisor host per test VM, its control plane on another (mh-ctl.sh, whose
# header lists the files carried between the two). Every step reads the
# cluster, where it must, through the read-only kubeconfig of the bundle
# ($HANDOFF_ROOT/kube/host.kubeconfig, from mh-ctl.sh bundle), with
# kubectl on PATH.
#
#   mh-host.sh runtime HOST PORT       host-runtime.sh with the bundle's trust
#                                      configuration (TRUST_DIR): no signer
#                                      key on this host
#   mh-host.sh enrol-csr HOST          needs /run/vrtg-enrol-HOST/request-uris;
#                                      writes host.csr -> copy to the control
#                                      plane, same path
#   mh-host.sh enrol-install HOST      needs host-cert.pem; installs it, starts
#                                      the signer and the agent
#   mh-host.sh components HOST         the extensions and manifests; writes
#                                      $LAB/run/component-allow-list.json ->
#                                      copy to the control plane's
#                                      $HANDOFF_ROOT/HOST/
#   mh-host.sh pool HOST               registers the pool
#   mh-host.sh images IMAGE_FILE       serves the image on this host's loopback
#   mh-host.sh network HOST UPLINK HOST_ADDR
#                                      the lab bridge with UPLINK enslaved
#   mh-host.sh check-peer HOST VM      the guest's VRTG-PING line
#
# Run as root INSIDE A DISPOSABLE TEST VM only.
set -euo pipefail

what=${1:?runtime|enrol-csr|enrol-install|components|pool|images|network|check-peer}
shift
LAB=${LAB:-/root/lab}
HERE=$(cd "$(dirname "$0")" && pwd)
EN=$HERE/../enrolment
HANDOFF_ROOT=${HANDOFF_ROOT:-$LAB/handoff}
LAB_KUBECONFIG=${LAB_KUBECONFIG:-$HANDOFF_ROOT/kube/host.kubeconfig}
export LAB LAB_KUBECONFIG
[ ! -e "$LAB/pki/signer.pem" ] || { echo "$LAB/pki/signer.pem is on a host: refused" >&2; exit 1; }

case "$what" in
runtime)
  [ -d "$HANDOFF_ROOT/trust" ] || { echo "no $HANDOFF_ROOT/trust (mh-ctl.sh bundle)" >&2; exit 1; }
  TRUST_DIR=$HANDOFF_ROOT/trust bash "$HERE/host-runtime.sh" "${1:?host}" "${2:?port}"
  kubectl --kubeconfig "$LAB_KUBECONFIG" auth can-i get hosts >/dev/null ;;
enrol-csr) STEP=host-csr bash "$EN/enrol-online.sh" "${1:?host}" ;;
enrol-install) STEP=host-install bash "$EN/enrol-online.sh" "${1:?host}" ;;
components) PART=host bash "$HERE/components.sh" "${1:?host}" ;;
pool) PART=host bash "$HERE/register-pool.sh" "${1:?host}" ;;
images) PART=serve bash "$HERE/workload.sh" "${1:?image file}" - ;;
network) H=${1:?host} UPLINK=${2:?uplink} HOST_ADDR=${3:?host address/prefix} bash "$HERE/network.sh" setup ;;
check-peer) H=${1:?host} bash "$HERE/network.sh" check-peer "${2:?vm}" ;;
*) echo "unknown step $what" >&2; exit 2 ;;
esac
