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
#   mh-host.sh enrol-offline STEP HOST one host-side part of an offline
#                                      enrolment (host-csr, host-install;
#                                      ../enrolment/enrol-offline.sh), the
#                                      same hand-off files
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
#   mh-host.sh boot-units HOST         install the packaged boot units for
#                                      this host's agent: vrtg-vm-shutdown
#                                      (stops the VMs while the host shuts
#                                      down) and vrtg-agent-boot-start
#                                      (starts the agent once per boot), both
#                                      upheld by multi-user.target as
#                                      packaged; see below
#   mh-host.sh boot-units-check HOST   the units' state and this boot's and
#                                      the previous boot's lines from them
#
# boot-units adapts the packaged units to the lab's per-host agent instance
# with drop-ins only (the unit files are installed unchanged):
#   - the agent's unit here is vrtg-agent-HOST.service, and boot-start starts
#     vrtg-agent.service: an alias symlink vrtg-agent.service names the
#     instance (an alias is "enabled" for systemctl is-enabled, and adds no
#     .wants link, so nothing but boot-start starts the agent at boot);
#   - the shutdown action runs with the instance's flags (its state
#     directory, executor and storage configuration) and may write its state
#     directory;
#   - boot-start runs after vrtg-lab-restore.service, and restore no longer
#     starts the agent itself (RESTORE_AGENT=no): the lab scaffolding (pool
#     mount, extensions, bridge) is back before the agent starts.
# runtime, network and images record what restore needs in
# $LAB/run/mh-host.env. restore touches only what the lab scripts set up by
# hand and the product does not own: it never edits the agent's state, its
# configuration or a VM, and it does not enable the agent or signer units
# (it starts them once their prerequisites are back).
#
# Run as root INSIDE A DISPOSABLE TEST VM only.
set -euo pipefail

what=${1:?runtime|enrol-csr|enrol-install|enrol-offline|components|pool|images|network|check-peer|mode|restore|persist|boot-units|boot-units-check}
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
enrol-offline)
  # enrol-offline STEP HOST: one host-side part of ../enrolment/enrol-offline.sh
  # (host-csr, host-install), run in an empty network namespace.
  case "${1:?step}" in host-csr|host-install) STEP=$1 bash "$EN/enrol-offline.sh" "${2:?host}" ;;
    *) echo "enrol-offline: $1 is not a host-side step" >&2; exit 2 ;; esac ;;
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
  # 6. The signer, then the agent (unless boot-units leaves the agent's
  #    start to vrtg-agent-boot-start.service: RESTORE_AGENT=no).
  systemctl start "vrtg-agent-signer-$H.service"
  if [ "${RESTORE_AGENT:-yes}" = no ]; then
    log "the agent is left to vrtg-agent-boot-start.service"
    systemctl is-active "vrtg-agent-signer-$H.service"
  else
    systemctl start "vrtg-agent-$H.service"
    systemctl is-active "vrtg-agent-signer-$H.service" "vrtg-agent-$H.service"
  fi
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
boot-units)
  H=${1:?host}
  PKG=${PKG:-$LAB/repo/packaging/systemd}
  [ -f /etc/systemd/system/vrtg-lab-restore.service ] || { echo "run persist first" >&2; exit 1; }
  au=/etc/systemd/system/vrtg-agent-$H.service
  [ -f "$au" ] || { echo "no $au" >&2; exit 1; }
  if [ -e /etc/systemd/system/vrtg-agent.service ] && [ "$(readlink /etc/systemd/system/vrtg-agent.service)" != "vrtg-agent-$H.service" ]; then
    echo "/etc/systemd/system/vrtg-agent.service exists and is not an alias of vrtg-agent-$H.service" >&2; exit 1
  fi
  [ -z "$(find /etc/systemd/system -path '*.wants/*' -name "vrtg-agent-$H.service" 2>/dev/null)" ] \
    || { echo "vrtg-agent-$H.service is enabled (.wants link): boot-start would not be the one starting it" >&2; exit 1; }
  # The instance's flags: its effective ExecStart (the executor drop-in's).
  args=$(systemctl show -p ExecStart --value "vrtg-agent-$H.service" | sed -n 's/.*argv\[\]=\([^;]*\);.*/\1/p' | head -n 1)
  args=${args% }
  case "$args" in "/usr/lib/virtrigaud/vrtg-agent run "*) ;; *) echo "unexpected ExecStart '$args'" >&2; exit 1 ;; esac
  flags=${args#/usr/lib/virtrigaud/vrtg-agent run }
  for f in vrtg-vm-shutdown.service vrtg-agent-boot-start.service; do install -m 0644 "$PKG/$f" "/etc/systemd/system/$f"; done
  install -d -m 0755 /etc/systemd/system/multi-user.target.d /etc/systemd/system/vrtg-vm-shutdown.service.d \
    /etc/systemd/system/vrtg-agent-boot-start.service.d /etc/systemd/system/vrtg-lab-restore.service.d
  install -m 0644 "$PKG/multi-user.target.d/virtrigaud-agent.conf" /etc/systemd/system/multi-user.target.d/virtrigaud-agent.conf
  # Reloading systemd while the agent runs, after an alias to its unit is made,
  # leaves the unit shown inactive with the process still running (a stop then
  # does nothing and a start fails on the held journal lock). Stop the agent
  # first, make the alias, reload, and start it again.
  systemctl stop "vrtg-agent-$H.service"
  ln -sfn "vrtg-agent-$H.service" /etc/systemd/system/vrtg-agent.service
  printf '[Service]\nExecStop=\nExecStop=/usr/lib/virtrigaud/vrtg-agent shutdown-vms %s\nReadWritePaths=\nReadWritePaths=/var/lib/vrtg-agent-%s\n' \
    "$flags" "$H" > /etc/systemd/system/vrtg-vm-shutdown.service.d/lab-instance.conf
  printf '[Unit]\nWants=vrtg-lab-restore.service\nAfter=vrtg-lab-restore.service\n' \
    > /etc/systemd/system/vrtg-agent-boot-start.service.d/lab-restore.conf
  printf '[Service]\nEnvironment=RESTORE_AGENT=no\n' > /etc/systemd/system/vrtg-lab-restore.service.d/lab-boot-start.conf
  systemctl daemon-reload
  systemctl start "vrtg-agent-$H.service"
  # The unit must be active with a live main process of the agent, and its
  # alias must show the same one; anything else is a failure here, not later.
  state=$(systemctl show -p ActiveState --value "vrtg-agent-$H.service")
  pid=$(systemctl show -p MainPID --value "vrtg-agent-$H.service")
  apid=$(systemctl show -p MainPID --value vrtg-agent.service)
  if [ "$state" != active ] || [ -z "$pid" ] || [ "$pid" = 0 ] || [ "$apid" != "$pid" ] \
    || ! tr '\0' ' ' < "/proc/$pid/cmdline" 2>/dev/null | grep -q '/vrtg-agent run '; then
    echo "vrtg-agent-$H.service is not active with the agent as its main process (state '$state', main pid '$pid', alias main pid '$apid')" >&2
    exit 1
  fi
  systemctl start vrtg-vm-shutdown.service vrtg-agent-boot-start.service
  echo "is-enabled vrtg-agent.service: $(systemctl is-enabled vrtg-agent.service 2>&1 || true)"
  systemctl is-active vrtg-vm-shutdown.service vrtg-agent-boot-start.service
  log "boot units installed for $H (shutdown action: vrtg-agent shutdown-vms $flags)" ;;

boot-units-check)
  H=${1:?host}
  for u in vrtg-vm-shutdown.service vrtg-agent-boot-start.service vrtg-lab-restore.service "vrtg-agent-$H.service"; do
    echo "$u: $(systemctl show -p ActiveState,SubState,ActiveEnterTimestamp,NRestarts --value "$u" | tr '\n' ' ')"
  done
  echo "is-enabled vrtg-agent.service: $(systemctl is-enabled vrtg-agent.service 2>&1 || true)"
  for b in -1 0; do
    echo "== boot $b"
    journalctl -b "$b" -o short-iso-precise --no-pager -u vrtg-vm-shutdown.service -u vrtg-agent-boot-start.service \
      -u vrtg-lab-restore.service -u "vrtg-agent-$H.service" -u vrtg-vms.scope 2>/dev/null |
      grep -E 'shutdown|boot-start|every VM|Started|Stopping|Stopped|Killing|timed out|queued|already|restore|not enabled' | cut -c1-400 | tail -n 40 || true
  done ;;

*) echo "unknown step $what" >&2; exit 2 ;;
esac
