#!/usr/bin/env bash
# Manager and Provider failures for a fencing-mode multi-host lab, run on the
# control-plane test VM (mh-ctl.sh install with FENCING=yes: the manager
# replicas are systemd units listed in $LAB/run/manager-units; development
# builds only). Every kill is a SIGKILL of exactly one pid, checked to be the
# unit's main pid; systemd starts the killed replica again (Restart=on-failure)
# and it rejoins as a follower.
#
#   leader-kill.sh now
#       SIGKILL the leading replica.
#   leader-kill.sh on-log REGEX [DELAY_MS]
#       follow the leading replica's journal from now; at the first line
#       matching REGEX (grep -E), wait DELAY_MS (default 0), then SIGKILL it.
#       Gives up after WAIT_S seconds (default 300) without a match.
#   leader-kill.sh term-start [DELAY_MS]
#       SIGKILL the leading replica, then follow every other replica's
#       journal; the one that logs it acquired the election Lease is killed
#       DELAY_MS (default 0) after that line: a kill during the new term's
#       start (epoch, floor, Lease commit, activation of the hosts).
#   leader-kill.sh graceful
#       stop the leading replica with systemctl stop (it releases the Lease
#       on the way out), wait until another replica holds the Lease, then
#       start the stopped one again.
#   leader-kill.sh provider
#       SIGKILL the Provider's process (the main process of its container,
#       found through the pod's container id and the container runtime).
#   leader-kill.sh wait-leader [TIMEOUT_S]
#       wait until a replica holds the Lease; print the time it took.
#
# Each step prints one line per event with the UTC time (millisecond) and the
# unit, pid and matched line, so a run's log carries the trigger timing. A
# log-triggered kill is as close to the logged point as journald and this
# script allow (typically tens of milliseconds): the replica may have done
# more work after the line. It is not an in-process crash point.
#
# Run as root INSIDE A DISPOSABLE TEST VM only.
set -euo pipefail

what=${1:?now|on-log|term-start|graceful|provider|wait-leader}
shift
LAB=${LAB:-/root/lab}
PROVIDER_NS=${PROVIDER_NS:-infra}
PROVIDER_NAME=${PROVIDER_NAME:-ch}
K="kubectl --kubeconfig /etc/rancher/k3s/k3s.yaml"
MANAGER_NS=virtrigaud-system
LEASE=8da97394.virtrigaud.io
log() { printf '%s [leader-kill] %s\n' "$(date -u +%FT%T.%3NZ)" "$*"; }
units() { cat "$LAB/run/manager-units" 2>/dev/null || echo virtrigaud-manager; }
mainpid() { systemctl show -p MainPID --value "$1"; }
holder() { $K -n "$MANAGER_NS" get lease "$LEASE" -o jsonpath='{.spec.holderIdentity}' 2>/dev/null || true; }
# identity UNIT: the election identity the unit's current process logged.
identity() { local p; p=$(mainpid "$1"); [ "${p:-0}" != 0 ] || return 0
  journalctl _SYSTEMD_UNIT="$1.service" _PID="$p" -o cat --no-pager | grep -m1 'fencing authority is enabled' |
    grep -o '"identity": *"[^"]*"' | sed 's/.*"\([^"]*\)"$/\1/' || true; }
# leader: "unit pid" of the replica whose identity holds the Lease.
leader() { local h u; h=$(holder); [ -n "$h" ] || return 1
  for u in $(units); do [ "$(identity "$u")" = "$h" ] && { echo "$u $(mainpid "$u")"; return 0; }; done; return 1; }
# kill_exact UNIT PID: SIGKILL PID if it is still UNIT's main pid.
kill_exact() { local u=$1 p=$2
  case "$p" in ''|0|*[!0-9]*) echo "bad pid '$p' for $u" >&2; return 1 ;; esac
  [ "$(mainpid "$u")" = "$p" ] || { echo "$p is no longer $u's main pid; not killed" >&2; return 1; }
  kill -KILL "$p"; log "SIGKILL $u pid $p"; }
ms_sleep() { if [ "${1:-0}" -gt 0 ]; then sleep "$(awk -v m="$1" 'BEGIN { printf "%.3f", m / 1000 }')"; fi; }

case "$what" in
now)
  read -r u p < <(leader) || { echo "no replica holds the Lease" >&2; exit 1; }
  kill_exact "$u" "$p" ;;

on-log)
  re=${1:?regex}; d=${2:-0}
  read -r u p < <(leader) || { echo "no replica holds the Lease" >&2; exit 1; }
  log "following $u pid $p for /$re/ (then ${d} ms)"
  line=$(timeout "${WAIT_S:-300}" journalctl -f -n 0 _SYSTEMD_UNIT="$u.service" _PID="$p" -o cat | grep -m1 -E -- "$re" || true)
  [ -n "$line" ] || { log "no match within ${WAIT_S:-300} s; nothing killed"; exit 3; }
  log "matched: $(echo "$line" | cut -c1-300)"
  ms_sleep "$d"; kill_exact "$u" "$p" ;;

term-start)
  d=${1:-0}
  read -r u p < <(leader) || { echo "no replica holds the Lease" >&2; exit 1; }
  others=$(units | grep -vx "$u" || true)
  [ -n "$others" ] || { echo "only one replica" >&2; exit 1; }
  args=()
  for o in $others; do args+=("_SYSTEMD_UNIT=$o.service"); done
  # The follower's acquisition line is client-go's (klog on stderr).
  tmp=$(mktemp); trap 'rm -f "$tmp"' EXIT
  (timeout "${WAIT_S:-120}" journalctl -f -n 0 "${args[@]}" -o json | python3 -I -c '
import json, sys
for l in sys.stdin:
    e = json.loads(l)
    if "successfully acquired lease" in e.get("MESSAGE", ""):
        print(e.get("_SYSTEMD_UNIT", "").removesuffix(".service"), e.get("_PID", ""), flush=True)
        break' > "$tmp") &
  fp=$!
  sleep 0.5
  kill_exact "$u" "$p"
  wait "$fp" || true
  read -r nu np < "$tmp" || { log "no replica acquired the Lease within ${WAIT_S:-120} s; nothing more killed"; exit 3; }
  log "$nu pid $np acquired the Lease"
  ms_sleep "$d"; kill_exact "$nu" "$np" ;;

graceful)
  read -r u p < <(leader) || { echo "no replica holds the Lease" >&2; exit 1; }
  h0=$(holder)
  log "stopping $u pid $p (holder $h0)"
  systemctl stop "$u"
  log "stopped $u"
  for _ in $(seq 1 600); do h=$(holder); [ -n "$h" ] && [ "$h" != "$h0" ] && break; sleep 0.1; done
  log "Lease holder now ${h:-none}"
  systemctl start "$u"
  log "started $u again (pid $(mainpid "$u"))" ;;

provider)
  pod=$($K -n "$PROVIDER_NS" get pods -l "app.kubernetes.io/instance=virtrigaud-provider-$PROVIDER_NS-$PROVIDER_NAME" -o jsonpath='{.items[0].metadata.name}' 2>/dev/null || true)
  [ -n "$pod" ] || pod=$($K -n "$PROVIDER_NS" get pods -o name | grep -m1 "virtrigaud-provider-$PROVIDER_NS-$PROVIDER_NAME" | cut -d/ -f2 || true)
  [ -n "$pod" ] || { echo "no Provider pod" >&2; exit 1; }
  cid=$($K -n "$PROVIDER_NS" get pod "$pod" -o jsonpath='{.status.containerStatuses[0].containerID}' | sed 's|^containerd://||')
  [ -n "$cid" ] || { echo "no container id for $pod" >&2; exit 1; }
  p=$(k3s crictl inspect -o go-template --template '{{.info.pid}}' "$cid")
  case "$p" in ''|0|*[!0-9]*) echo "no pid for container $cid" >&2; exit 1 ;; esac
  kill -KILL "$p"; log "SIGKILL Provider pod $pod container ${cid:0:12} pid $p" ;;

wait-leader)
  t0=$(date +%s.%N)
  for _ in $(seq 1 $(( ${1:-120} * 5 ))); do
    if l=$(leader); then log "leader $l after $(awk -v a="$t0" -v b="$(date +%s.%N)" 'BEGIN { printf "%.1f", b - a }') s"; exit 0; fi
    sleep 0.2
  done
  log "no leader after ${1:-120} s"; exit 1 ;;

*) echo "unknown step $what" >&2; exit 2 ;;
esac
