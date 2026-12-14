#!/usr/bin/env bash
# The control-plane side of a multi-host lab (development builds only): k3s,
# cert-manager, the manager and the clustered Cloud Hypervisor Provider run
# on this test VM; each Cloud Hypervisor host is another test VM reached over
# a point-to-point control link. mh-host.sh is the host side. The two never
# talk to each other directly: the files named below are carried between
# them by whoever drives the run (for example scp), in the order of the
# README's "Several hosts" section.
#
#   mh-ctl.sh install ADDR...          k3s (its certificate also names every
#                                      ADDR: this VM's control-link
#                                      addresses), the PKI, the manager with
#                                      host ledger keys, the Provider. With
#                                      FENCING=yes: two manager replicas
#                                      with leader election and the fencing
#                                      authority, its authority log store
#                                      and reset custody (install-
#                                      virtrigaud.sh); the bundle then
#                                      carries the reset pins
#   mh-ctl.sh bundle HOST ADDR         $HANDOFF_ROOT/HOST/: trust/ (no signer
#                                      key) and kube/host.kubeconfig (a
#                                      read-only identity for Hosts and
#                                      VirtualMachines, server https://ADDR:6443)
#                                      -> copy to the host's $HANDOFF_ROOT/
#   mh-ctl.sh enrol-begin HOST NODE_IP PORT
#                                      the Host, endpoint grpc://NODE_IP:PORT;
#                                      writes /run/vrtg-enrol-HOST/request-uris
#                                      -> copy to the host, same path
#   mh-ctl.sh enrol-sign HOST          needs /run/vrtg-enrol-HOST/host.csr
#                                      (from the host); writes host-cert.pem
#                                      -> copy to the host, same path
#   mh-ctl.sh enrol-wait HOST          the signed host answer verified
#   mh-ctl.sh enrol-offline STEP HOST [NODE_IP PORT]
#                                      one cluster-side part of an offline
#                                      enrolment (ctl-host NODE_IP PORT,
#                                      ws-manifest, ctl-request, ctl-wait;
#                                      ../enrolment/enrol-offline.sh); the
#                                      same hand-off files as online
#   mh-ctl.sh components HOST...       needs $HANDOFF_ROOT/HOST/component-
#                                      allow-list.json of every HOST (from
#                                      the hosts); pins it, restarts the
#                                      manager, waits for ComponentsReady
#   mh-ctl.sh wait-storage HOST        StorageReady
#   mh-ctl.sh objects IMAGE_FILE SHA256
#                                      the VMClass and the VMImage (the file
#                                      name as every host serves it)
#   mh-ctl.sh vm NAME HOST GUEST_ADDR [PEER_ADDR]
#                                      a VirtualMachine with one network,
#                                      pinned to HOST (HOST "-": not
#                                      pinned, the scheduler chooses;
#                                      HOST "policy:NAME": references the
#                                      VMPlacementPolicy NAME),
#                                      pinging PEER_ADDR
#   mh-ctl.sh status                   Hosts and VirtualMachines
#   mh-ctl.sh managers                 each manager replica: unit, main pid,
#                                      election identity, and which one
#                                      holds the election Lease
#   mh-ctl.sh leader                   the leading replica's unit and pid
#   mh-ctl.sh fencing                  the fencing evidence: the Lease's
#                                      epochs, the Provider's fencing status,
#                                      each Host's enrolment mode record
#                                      and conditions
#
# Run as root INSIDE A DISPOSABLE TEST VM only.
set -euo pipefail

what=${1:?install|bundle|enrol-begin|enrol-sign|enrol-wait|enrol-offline|components|wait-storage|objects|vm|status|managers|leader|fencing}
shift
LAB=${LAB:-/root/lab}
HERE=$(cd "$(dirname "$0")" && pwd)
EN=$HERE/../enrolment
PROVIDER_NS=${PROVIDER_NS:-infra}
HANDOFF_ROOT=${HANDOFF_ROOT:-$LAB/handoff}
K="kubectl --kubeconfig /etc/rancher/k3s/k3s.yaml"
log() { printf '%s [ctl] %s\n' "$(date -u +%FT%T.%3NZ)" "$*"; }
MANAGER_NS=virtrigaud-system
LEASE=8da97394.virtrigaud.io
# replicas: one line per manager replica, "unit pid identity leader|-"; the
# identity is the one the replica's process logged at start (fencing only).
replicas() {
  local holder u pid id
  holder=$($K -n "$MANAGER_NS" get lease "$LEASE" -o jsonpath='{.spec.holderIdentity}' 2>/dev/null || true)
  for u in $(cat "$LAB/run/manager-units" 2>/dev/null || echo virtrigaud-manager); do
    pid=$(systemctl show -p MainPID --value "$u")
    id=-
    if [ "${pid:-0}" != 0 ]; then
      id=$(journalctl _SYSTEMD_UNIT="$u.service" _PID="$pid" -o cat --no-pager | grep -m1 'fencing authority is enabled' |
        grep -o '"identity": *"[^"]*"' | sed 's/.*"\([^"]*\)"$/\1/' || true)
      [ -n "$id" ] || id=-
    fi
    if [ "$id" != - ] && [ "$id" = "$holder" ]; then echo "$u $pid $id leader"; else echo "$u $pid $id -"; fi
  done
}
export LAB PROVIDER_NS

case "$what" in
install)
  [ "$#" -ge 1 ] || { echo "install needs this VM's control-link addresses" >&2; exit 2; }
  (cd "$EN" && K3S_TLS_SAN="$*" ./setup-cluster.sh && ./pki.sh && HOST_LEDGER_KEYS=yes ./install-virtrigaud.sh)
  log "control plane installed" ;;

bundle)
  H=${1:?host}; A=${2:?control-link address of this VM as the host sees it}
  d=$HANDOFF_ROOT/$H
  rm -rf "$d/trust" "$d/kube"
  bash "$EN/trust-bundle.sh" "$d/trust"
  # A read-only identity for the host's waits (its Host, its VMs' UIDs).
  $K apply -f - <<YAML
apiVersion: v1
kind: ServiceAccount
metadata: {name: lab-host-reader, namespace: $PROVIDER_NS}
---
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata: {name: lab-host-reader, namespace: $PROVIDER_NS}
rules:
- apiGroups: ["infra.virtrigaud.io"]
  resources: ["hosts", "virtualmachines"]
  verbs: ["get", "list", "watch"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata: {name: lab-host-reader, namespace: $PROVIDER_NS}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: Role, name: lab-host-reader}
subjects:
- {kind: ServiceAccount, name: lab-host-reader, namespace: $PROVIDER_NS}
YAML
  # The API server's certificate must name ADDR.
  echo | openssl s_client -connect 127.0.0.1:6443 2>/dev/null | openssl x509 -noout -ext subjectAltName | grep -q "IP Address:$A\\b" \
    || { echo "the API server certificate does not name $A (mh-ctl.sh install $A ...)" >&2; exit 1; }
  tok=$($K -n "$PROVIDER_NS" create token lab-host-reader --duration=48h) && [ -n "$tok" ] \
    || { echo "cannot create a token for lab-host-reader" >&2; exit 1; }
  install -d -m 0700 "$d/kube"
  f=$d/kube/host.kubeconfig
  $K config view --raw -o jsonpath='{.clusters[0].cluster.certificate-authority-data}' | base64 -d > "$d/kube/ca.crt"
  KUBECONFIG=$f kubectl config set-cluster lab --server="https://$A:6443" --certificate-authority="$d/kube/ca.crt" --embed-certs >/dev/null
  KUBECONFIG=$f kubectl config set-credentials lab-host-reader --token="$tok" >/dev/null
  KUBECONFIG=$f kubectl config set-context lab --cluster=lab --user=lab-host-reader --namespace="$PROVIDER_NS" >/dev/null
  KUBECONFIG=$f kubectl config use-context lab >/dev/null
  chmod 0600 "$f"; rm -f "$d/kube/ca.crt"
  find "$d" -type f | sort
  ! find "$d" -name signer.pem | grep -q . || { echo "signer.pem in the bundle" >&2; exit 1; }
  log "bundle for $H at $d (server https://$A:6443)" ;;

enrol-begin)
  H=${1:?host}; ip=${2:?NODE_IP}; P=${3:?port}
  NODE_IP=$ip STEP=ctl-host bash "$EN/enrol-online.sh" "$H" "$P" ;;
enrol-sign) STEP=ctl-sign bash "$EN/enrol-online.sh" "${1:?host}" ;;
enrol-wait) STEP=ctl-wait bash "$EN/enrol-online.sh" "${1:?host}" ;;
enrol-offline)
  # enrol-offline STEP HOST [NODE_IP PORT]: one cluster-side part of
  # ../enrolment/enrol-offline.sh (ctl-host, ws-manifest, ctl-request, ctl-wait).
  st=${1:?step}; H=${2:?host}
  case "$st" in ctl-host) NODE_IP=${3:?NODE_IP} STEP=ctl-host bash "$EN/enrol-offline.sh" "$H" "${4:?port}" ;;
    ws-manifest|ctl-request|ctl-wait) STEP=$st bash "$EN/enrol-offline.sh" "$H" ;;
    *) echo "enrol-offline: $st is not a cluster-side step" >&2; exit 2 ;; esac ;;

components)
  [ "$#" -ge 1 ] || { echo "components needs the hosts" >&2; exit 2; }
  lists=
  for h in "$@"; do lists="$lists $HANDOFF_ROOT/$h/component-allow-list.json"; done
  ALLOW_LISTS="$lists" PART=manager bash "$HERE/components.sh" "$@" ;;

wait-storage) PART="wait" bash "$HERE/register-pool.sh" "${1:?host}" ;;

objects)
  PART=apply IMAGE_SHA256=${2:?sha256} bash "$HERE/workload.sh" "${1:?image file name}" - ;;

vm)
  VM=${1:?name}; H=${2:?host or -}; GA=${3:?guest address}
  pin=$H; pol=
  case "$H" in -) pin= ;; policy:*) pin=; pol=${H#policy:} ;; esac
  export H; HOST_PIN=$pin POLICY_REF=$pol GUEST_ADDR=$GA PEER_ADDR=${4:-} OUT=${OUT:-/root/ev-net} bash "$HERE/network.sh" workload "$VM" ;;

status)
  $K -n "$PROVIDER_NS" get hosts -o wide
  $K -n "$PROVIDER_NS" get hosts -o jsonpath='{range .items[*]}{.metadata.name}{" endpoint="}{.spec.endpoint}{" maxVMs="}{.status.agentInventory.maxVMs}{" "}{range .status.conditions[*]}{.type}{"="}{.status}{" "}{end}{"\n"}{end}'
  $K -n "$PROVIDER_NS" get vm -o wide 2>/dev/null || true
  $K -n "$PROVIDER_NS" get vm -o jsonpath='{range .items[*]}{.metadata.name}{" host="}{.status.placement.host}{" phase="}{.status.phase}{" power="}{.status.powerState}{"\n"}{end}' 2>/dev/null || true ;;

managers)
  echo "lease holder: $($K -n "$MANAGER_NS" get lease "$LEASE" -o jsonpath='{.spec.holderIdentity} transitions={.spec.leaseTransitions} renew={.spec.renewTime}' 2>/dev/null || echo none)"
  replicas ;;

leader)
  l=$(replicas | awk '$4 == "leader" { print $1, $2 }')
  [ -n "$l" ] || { echo "no replica holds the Lease" >&2; exit 1; }
  echo "$l" ;;

fencing)
  echo "== Lease $MANAGER_NS/$LEASE"
  $K -n "$MANAGER_NS" get lease "$LEASE" -o jsonpath='{"holder="}{.spec.holderIdentity}{" transitions="}{.spec.leaseTransitions}{"\n"}' 2>/dev/null || true
  $K -n "$MANAGER_NS" get lease "$LEASE" -o json 2>/dev/null | python3 -I -c '
import json, sys
a = json.load(sys.stdin)["metadata"].get("annotations", {})
for k in sorted(a):
    if k.startswith("fencing.virtrigaud.io/"):
        print(" ", k, "=", a[k])' || true
  echo "== authority ConfigMaps"
  $K -n "$MANAGER_NS" get configmap -o name 2>/dev/null | grep 'virtrigaud-authority-' || true
  echo "== Provider $PROVIDER_NS/ch fencing status"
  $K -n "$PROVIDER_NS" get provider ch -o jsonpath='{.status.fencing}{"\n"}{range .status.conditions[*]}{.type}{"="}{.status}{"/"}{.reason}{" "}{end}{"\n"}' 2>/dev/null || true
  echo "== Hosts: enrolment mode record and conditions"
  for h in $($K -n "$PROVIDER_NS" get hosts -o jsonpath='{.items[*].metadata.name}'); do
    echo "-- $h mode=$($K -n "$PROVIDER_NS" get host "$h" -o jsonpath='{.status.agent.mode}') enrolment=$($K -n "$PROVIDER_NS" get host "$h" -o jsonpath='{.status.agent.enrolmentID}')"
    $K -n "$PROVIDER_NS" get host "$h" -o jsonpath='{range .status.conditions[*]}{"   "}{.type}{"="}{.status}{"/"}{.reason}{"\n"}{end}'
  done ;;

*) echo "unknown step $what" >&2; exit 2 ;;
esac
