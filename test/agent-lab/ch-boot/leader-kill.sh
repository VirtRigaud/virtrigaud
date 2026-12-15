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
#   leader-kill.sh crash-arm POINT[:N]
#       make one replica the leader with the manager's development crash hook
#       armed (--dev-crash-at=POINT[:N]: the manager exits with code 86 the
#       N-th time a reconcile reaches POINT): a runtime drop-in for a
#       follower appends the flag and sets Restart=no (so the exited replica
#       is not restarted armed), the follower is restarted, then the leader
#       is stopped (it releases the Lease), the armed replica takes the
#       Lease, and the old leader is started again as a follower, unarmed.
#       Arm with no operation in flight: the armed replica's own takeover
#       may already reach POINT. A replica that does not start with the
#       flag (for example a point this build does not accept) is started
#       again unarmed, and the step fails with the replica's last error.
#   leader-kill.sh crash-arm-next POINT[:N]
#       after crash-arm, arm the other replica too (it stays a follower):
#       the replica that takes the Lease at the first crash exits at its own
#       point. For a point only a new leader reaches, such as one in the
#       handling of an attempt inherited from the previous leader.
#   leader-kill.sh crash-wait [TIMEOUT_S]
#       wait until the armed replica has exited with code 86, then until
#       another replica holds the Lease; print both times.
#   leader-kill.sh crash-disarm
#       remove the drop-in and start the replica again, unarmed (it rejoins
#       as a follower).
#   CRASH_SLOT=next leader-kill.sh crash-wait|crash-disarm
#       the same for the replica armed by crash-arm-next. Disarm the first
#       replica (crash-disarm) as soon as it has exited, so that a replica
#       is there to take the Lease at the second crash.
#
# Each step prints one line per event with the UTC time (millisecond) and the
# unit, pid and matched line, so a run's log carries the trigger timing. A
# log-triggered kill is as close to the logged point as journald and this
# script allow (typically tens of milliseconds): the replica may have done
# more work after the line. It is not an in-process crash point.
#
# Run as root INSIDE A DISPOSABLE TEST VM only.
set -euo pipefail

what=${1:?now|on-log|term-start|graceful|provider|wait-leader|crash-arm|crash-arm-next|crash-wait|crash-disarm}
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
CRASH_DROPIN=50-lab-dev-crash.conf
CRASH_STATE=/run/vrtg-lab-crash-unit
# CRASH_SLOT=next selects the second armed replica (crash-arm-next) for
# crash-wait and crash-disarm.
case "${CRASH_SLOT:-first}" in
  first) ;;
  next) CRASH_DROPIN=51-lab-dev-crash-next.conf; CRASH_STATE=/run/vrtg-lab-crash-unit-next ;;
  *) echo "CRASH_SLOT must be first or next" >&2; exit 2 ;;
esac
# exec_start UNIT: the unit file's ExecStart line, continuation lines joined.
exec_start() { awk '/^ExecStart=/ { f = 1 } f { l = l $0; if ($0 ~ /\\$/) { sub(/\\$/, "", l) } else { print l; exit } }' \
  "/etc/systemd/system/$1.service" | sed 's/^ExecStart=//; s/  */ /g'; }
ms_sleep() { if [ "${1:-0}" -gt 0 ]; then sleep "$(awk -v m="$1" 'BEGIN { printf "%.3f", m / 1000 }')"; fi; }
# arm_refused UNIT DROPIN STATE: when the armed replica is not running (it
# refused the flag, for example a crash point this build does not accept),
# print its last error, remove the drop-in and the state file, start it
# again unarmed and fail; otherwise return.
arm_refused() { local u=$1 d=$2 s=$3
  [ "$(mainpid "$u")" = 0 ] || return 0
  echo "$u is not running with the crash hook armed; its last error:" >&2
  journalctl -u "$u" -n 50 -o cat --no-pager | grep -E 'ERROR|error' | tail -n 1 | cut -c1-400 >&2 || true
  rm -f "/run/systemd/system/$u.service.d/$d" "$s"
  systemctl daemon-reload
  systemctl reset-failed "$u" 2>/dev/null || true
  systemctl restart "$u"
  log "$u started again, unarmed (pid $(mainpid "$u"))"
  exit 1; }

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

crash-arm)
  pt=${1:?POINT[:N]}
  case "$pt" in *[!a-z0-9:-]*) echo "bad crash point '$pt'" >&2; exit 2 ;; esac
  [ ! -s "$CRASH_STATE" ] || { echo "already armed: $(cat "$CRASH_STATE") (crash-disarm first)" >&2; exit 1; }
  read -r lu _ < <(leader) || { echo "no replica holds the Lease" >&2; exit 1; }
  f=$(units | tr -s " " "\n" | grep -v -x -e "$lu" -e "" | head -n 1 || true)
  [ -n "$f" ] || { echo "only one replica" >&2; exit 1; }
  es=$(exec_start "$f"); [ -n "$es" ] || { echo "no ExecStart in $f's unit file" >&2; exit 1; }
  install -d -m 0755 "/run/systemd/system/$f.service.d"
  printf '[Service]\nExecStart=\nExecStart=%s --dev-crash-at=%s\nRestart=no\n' "$es" "$pt" > "/run/systemd/system/$f.service.d/$CRASH_DROPIN"
  echo "$f" > "$CRASH_STATE"
  systemctl daemon-reload
  systemctl restart "$f"
  for _ in $(seq 1 300); do [ -n "$(identity "$f")" ] && break; [ "$(mainpid "$f")" != 0 ] || break; sleep 0.2; done
  arm_refused "$f" "$CRASH_DROPIN" "$CRASH_STATE"
  fid=$(identity "$f"); [ -n "$fid" ] || { echo "$f did not log its identity" >&2; exit 1; }
  armed=0
  for _ in $(seq 1 50); do
    armed=$(journalctl _SYSTEMD_UNIT="$f.service" _PID="$(mainpid "$f")" -o cat --no-pager | grep -c 'exits at an operation crash point' || true)
    [ "${armed:-0}" -ge 1 ] && break; sleep 0.2
  done
  [ "${armed:-0}" -ge 1 ] || { echo "$f did not log that the crash hook is armed" >&2; exit 1; }
  log "$f pid $(mainpid "$f") armed at $pt (identity $fid); handing it the Lease"
  systemctl stop "$lu"
  for _ in $(seq 1 600); do [ "$(holder)" = "$fid" ] && break; sleep 0.1; done
  [ "$(holder)" = "$fid" ] || { systemctl start "$lu"; echo "$f did not take the Lease" >&2; exit 1; }
  log "$f holds the Lease"
  systemctl start "$lu"
  log "started $lu again (pid $(mainpid "$lu")), unarmed" ;;

crash-arm-next)
  # After crash-arm: arm the other replica (a follower) at a second point,
  # so that the replica taking the Lease after the first crash exits at its
  # own point. The Lease does not move.
  pt=${1:?POINT[:N]}
  case "$pt" in *[!a-z0-9:-]*) echo "bad crash point '$pt'" >&2; exit 2 ;; esac
  first=$(cat /run/vrtg-lab-crash-unit 2>/dev/null || true)
  [ -n "$first" ] || { echo "crash-arm first" >&2; exit 1; }
  nd=51-lab-dev-crash-next.conf; ns=/run/vrtg-lab-crash-unit-next
  [ ! -s "$ns" ] || { echo "already armed: $(cat "$ns") (CRASH_SLOT=next crash-disarm first)" >&2; exit 1; }
  read -r lu _ < <(leader) || { echo "no replica holds the Lease" >&2; exit 1; }
  [ "$lu" = "$first" ] || { echo "the leader $lu is not the armed replica $first" >&2; exit 1; }
  f=$(units | tr -s " " "\n" | grep -v -x -e "$first" -e "" | head -n 1 || true)
  [ -n "$f" ] || { echo "only one replica" >&2; exit 1; }
  es=$(exec_start "$f"); [ -n "$es" ] || { echo "no ExecStart in $f's unit file" >&2; exit 1; }
  install -d -m 0755 "/run/systemd/system/$f.service.d"
  printf '[Service]\nExecStart=\nExecStart=%s --dev-crash-at=%s\nRestart=no\n' "$es" "$pt" > "/run/systemd/system/$f.service.d/$nd"
  echo "$f" > "$ns"
  systemctl daemon-reload
  systemctl restart "$f"
  armed=0
  for _ in $(seq 1 100); do
    armed=$(journalctl _SYSTEMD_UNIT="$f.service" _PID="$(mainpid "$f")" -o cat --no-pager | grep -c 'exits at an operation crash point' || true)
    [ "${armed:-0}" -ge 1 ] && break; [ "$(mainpid "$f")" != 0 ] || break; sleep 0.2
  done
  arm_refused "$f" "$nd" "$ns"
  [ "${armed:-0}" -ge 1 ] || { echo "$f did not log that the crash hook is armed" >&2; exit 1; }
  [ "$(leader | cut -d' ' -f1)" = "$first" ] || { echo "the Lease moved while arming $f" >&2; exit 1; }
  log "$f pid $(mainpid "$f") armed at $pt as the follower; $first still holds the Lease" ;;

crash-wait)
  f=$(cat "$CRASH_STATE" 2>/dev/null || true); [ -n "$f" ] || { echo "nothing armed" >&2; exit 1; }
  t0=$(date +%s.%N); st=
  for _ in $(seq 1 $(( ${1:-600} * 5 ))); do
    [ "$(systemctl show -p MainPID --value "$f")" = 0 ] && { st=$(systemctl show -p ExecMainStatus --value "$f"); break; }
    sleep 0.2
  done
  [ -n "$st" ] || { log "$f still running after ${1:-600} s"; exit 3; }
  log "$f exited with status $st after $(awk -v a="$t0" -v b="$(date +%s.%N)" 'BEGIN { printf "%.1f", b - a }') s"
  journalctl -u "$f" -n 200 -o short-iso-precise --no-pager | grep -m1 'exiting at an armed crash point' | cut -c1-400 || true
  [ "$st" = 86 ] || { log "unexpected exit status $st"; exit 4; }
  "$0" wait-leader "${2:-120}" ;;

crash-disarm)
  f=$(cat "$CRASH_STATE" 2>/dev/null || true); [ -n "$f" ] || { echo "nothing armed" >&2; exit 0; }
  rm -f "/run/systemd/system/$f.service.d/$CRASH_DROPIN" "$CRASH_STATE"
  systemctl daemon-reload
  systemctl reset-failed "$f" 2>/dev/null || true
  # restart, not start: an armed replica that never reached its point is
  # still running with the flag.
  systemctl restart "$f"
  log "$f started again, unarmed (pid $(mainpid "$f"))" ;;

*) echo "unknown step $what" >&2; exit 2 ;;
esac
