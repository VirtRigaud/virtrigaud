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
#   mh-host.sh mode HOST               the enrolment mode the host's
#                                      certificate carries (record/mode/...)
#                                      and the agent's fencing log lines
#   mh-host.sh restore                 after a reboot: bring the lab
#                                      scaffolding back (pool loop device,
#                                      volume group and mount, merged
#                                      extensions, lab bridge and uplink,
#                                      image server), then start the signer
#                                      and the agent; idempotent
#   mh-host.sh persist                 run restore at every boot (a oneshot
#                                      unit, vrtg-lab-restore.service)
#
# runtime, network and images record what restore needs in
# $LAB/run/mh-host.env. restore touches only what the lab scripts set up by
# hand and the product does not own: it never edits the agent's state, its
# configuration or a VM, and it does not enable the agent or signer units
# (it starts them once their prerequisites are back).
#
# Run as root INSIDE A DISPOSABLE TEST VM only.
set -euo pipefail

what=${1:?runtime|enrol-csr|enrol-install|components|pool|images|network|check-peer|mode|restore|persist}
shift
LAB=${LAB:-/root/lab}
HERE=$(cd "$(dirname "$0")" && pwd)
EN=$HERE/../enrolment
HANDOFF_ROOT=${HANDOFF_ROOT:-$LAB/handoff}
LAB_KUBECONFIG=${LAB_KUBECONFIG:-$HANDOFF_ROOT/kube/host.kubeconfig}
export LAB LAB_KUBECONFIG
ENVF=$LAB/run/mh-host.env
log() { printf '%s [host] %s\n' "$(date -u +%FT%T.%3NZ)" "$*"; }
# remember KEY=VALUE...: records restore's inputs (one line per key; the
# value shell-quoted, as restore sources the file).
remember() {
  install -d -m 0755 "$LAB/run"; touch "$ENVF"
  local kv k
  for kv in "$@"; do
    k=${kv%%=*}
    case "$k" in ''|*[!A-Z_]*) echo "remember: bad key '$k'" >&2; exit 1 ;; esac
    sed -i "/^$k=/d" "$ENVF"; printf '%s=%q\n' "$k" "${kv#*=}" >> "$ENVF"
  done
}
[ ! -e "$LAB/pki/signer.pem" ] || { echo "$LAB/pki/signer.pem is on a host: refused" >&2; exit 1; }

case "$what" in
runtime)
  [ -d "$HANDOFF_ROOT/trust" ] || { echo "no $HANDOFF_ROOT/trust (mh-ctl.sh bundle)" >&2; exit 1; }
  TRUST_DIR=$HANDOFF_ROOT/trust bash "$HERE/host-runtime.sh" "${1:?host}" "${2:?port}"
  remember "H=$1" "POOL=${POOL:-pool-a}"
  kubectl --kubeconfig "$LAB_KUBECONFIG" auth can-i get hosts >/dev/null ;;
enrol-csr) STEP=host-csr bash "$EN/enrol-online.sh" "${1:?host}" ;;
enrol-install) STEP=host-install bash "$EN/enrol-online.sh" "${1:?host}" ;;
components) PART=host bash "$HERE/components.sh" "${1:?host}" ;;
pool) PART=host bash "$HERE/register-pool.sh" "${1:?host}" ;;
images) PART=serve bash "$HERE/workload.sh" "${1:?image file}" -; remember "IMAGE=$1" ;;
network)
  H=${1:?host} UPLINK=${2:?uplink} HOST_ADDR=${3:?host address/prefix} bash "$HERE/network.sh" setup
  remember "UPLINK=$2" "HOST_ADDR=$3" ;;
check-peer) H=${1:?host} bash "$HERE/network.sh" check-peer "${2:?vm}" ;;

mode)
  h=${1:?host}
  openssl x509 -in "/var/lib/vrtg-agent-$h/pki/host.crt" -noout -ext subjectAltName | tr ',' '\n' | grep -o 'record/mode/[a-z]*'
  journalctl -u "vrtg-agent-$h.service" -o cat --no-pager | grep -iE 'fencing|activat|epoch|clock' | tail -n "${LINES_MAX:-20}" || true ;;

restore)
  [ -s "$ENVF" ] || { echo "no $ENVF: nothing was set up here (mh-host.sh runtime)" >&2; exit 1; }
  H='' POOL='' UPLINK='' HOST_ADDR='' IMAGE=''
  # shellcheck disable=SC1090
  . "$ENVF"
  [ -n "$H" ] && [ -n "$POOL" ] || { echo "$ENVF names no host or pool" >&2; exit 1; }
  t0=$(date +%s.%N)
  log "restore $H: start (boot $(cut -d' ' -f1 /proc/uptime) s ago)"
  # 1. The pool: its loop device (host-runtime.sh's file), the volume group
  #    on it, and the mount unit.
  img=/var/lib/vrtg-lab/$POOL.img
  [ -f "$img" ] || { echo "no pool image $img" >&2; exit 1; }
  if [ -z "$(losetup -j "$img" -O NAME -n)" ]; then losetup -f "$img"; log "loop $(losetup -j "$img" -O NAME -n) for $img"; fi
  vgchange -q -ay vrtglab >/dev/null
  udevadm settle
  unit=$(systemd-escape -p --suffix=mount "/srv/vrtg/$POOL")
  systemctl start "$unit"
  findmnt -n "/srv/vrtg/$POOL" >/dev/null || { echo "/srv/vrtg/$POOL is not mounted" >&2; exit 1; }
  # 2. The signer's socket directory (tmpfiles, normally at boot).
  systemd-tmpfiles --create "/etc/tmpfiles.d/vrtg-signer-$H.conf"
  # 3. The extensions (components.sh): merged again; helpers that started
  #    on the unmerged files are stopped (their sockets start them again).
  if [ -d /var/lib/extensions ] && ! systemd-sysext status --no-pager 2>/dev/null | grep -q cloud-hypervisor; then
    systemd-sysext merge
    systemctl stop vrtg-helper-scope.service vrtg-helper-vmm.service vrtg-helper-fs.service vrtg-helper-net.service 2>/dev/null || true
    log "extensions merged"
  fi
  # 4. The lab bridge and its uplink (network.sh).
  if [ -n "$HOST_ADDR" ]; then
    H=$H UPLINK=$UPLINK HOST_ADDR=$HOST_ADDR OUT=$LAB/run bash "$HERE/network.sh" bridge
  fi
  # 5. The image server (workload.sh's unit).
  if [ -n "$IMAGE" ] && [ -f /etc/systemd/system/vrtg-lab-images.service ]; then
    systemctl start vrtg-lab-images.service
  fi
  # 6. The signer, then the agent.
  systemctl start "vrtg-agent-signer-$H.service"
  systemctl start "vrtg-agent-$H.service"
  systemctl is-active "vrtg-agent-signer-$H.service" "vrtg-agent-$H.service"
  log "restore $H: done in $(awk -v a="$t0" -v b="$(date +%s.%N)" 'BEGIN { printf "%.1f", b - a }') s" ;;

persist)
  [ -s "$ENVF" ] || { echo "no $ENVF: run the host steps first" >&2; exit 1; }
  cat > /etc/systemd/system/vrtg-lab-restore.service <<EOF
[Unit]
Description=Lab: restore the host's lab scaffolding and start the agent after a boot
Wants=network-online.target
After=network-online.target local-fs.target systemd-tmpfiles-setup.service
[Service]
Type=oneshot
RemainAfterExit=yes
Environment=LAB=$LAB
ExecStart=/bin/bash $HERE/mh-host.sh restore
[Install]
WantedBy=multi-user.target
EOF
  systemctl daemon-reload
  systemctl enable vrtg-lab-restore.service
  log "restore runs at every boot (vrtg-lab-restore.service)" ;;
*) echo "unknown step $what" >&2; exit 2 ;;
esac
