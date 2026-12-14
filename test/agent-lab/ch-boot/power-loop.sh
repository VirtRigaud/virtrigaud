#!/usr/bin/env bash
# A power lifecycle loop on one VirtualMachine, run on the control-plane test
# VM of a multi-host lab (development builds only): until stopped, asks Off,
# waits until the VM reports Off, asks On, waits until it reports On and
# Ready, and logs one line per step with its duration. A step that does not
# finish within STEP_TIMEOUT seconds (default 300) is logged as a timeout
# and the loop asks the same step again.
#
# For a Provider that requires operation identity the manager spaces repeated
# power attempts of one kind on one VM (a gap that doubles over consecutive
# successes within ten minutes), so a tight loop measures that spacing after
# a few cycles, not the host: read a step's duration as end-to-end latency
# including it. PAUSE seconds (default 0) are waited after each On.
#
#   power-loop.sh run VM OUT     appends to OUT; writes its pid to OUT.pid
#   power-loop.sh stop OUT       stops it (that pid only) after the current
#                                step and prints the counts
#   power-loop.sh count OUT      the counts: completed Off and On steps,
#                                timeouts
#
# Run as root INSIDE A DISPOSABLE TEST VM only.
set -euo pipefail

what=${1:?run|stop|count}
shift
PROVIDER_NS=${PROVIDER_NS:-infra}
K="kubectl --kubeconfig /etc/rancher/k3s/k3s.yaml"
now() { date -u +%FT%T.%3NZ; }
count() { local f=$1
  echo "off=$(grep -c ' done Off ' "$f" || true) on=$(grep -c ' done On ' "$f" || true) timeouts=$(grep -c ' timeout ' "$f" || true)"; }

case "$what" in
run)
  vm=${1:?vm}; out=${2:?output file}
  echo $$ > "$out.pid"
  stop=; trap 'stop=1' TERM INT
  while [ -z "$stop" ]; do
    for want in Off On; do
      [ -z "$stop" ] || break
      t0=$(date +%s.%N)
      $K -n "$PROVIDER_NS" patch vm "$vm" --type merge -p "{\"spec\":{\"powerState\":\"$want\"}}" >/dev/null
      ok=
      end=$(( ${t0%.*} + ${STEP_TIMEOUT:-300} ))
      while [ "$(date +%s)" -lt "$end" ]; do
        s=$($K -n "$PROVIDER_NS" get vm "$vm" -o jsonpath='{.status.powerState} {.status.conditions[?(@.type=="Ready")].status}' 2>/dev/null || true)
        if [ "$want" = Off ] && [ "${s%% *}" = Off ]; then ok=1; break; fi
        if [ "$want" = On ] && [ "$s" = "On True" ]; then ok=1; break; fi
        sleep 1
      done
      d=$(awk -v a="$t0" -v b="$(date +%s.%N)" 'BEGIN { printf "%.1f", b - a }')
      if [ -n "$ok" ]; then echo "$(now) $vm done $want ${d}s" >> "$out"; else echo "$(now) $vm timeout $want ${d}s state=$s" >> "$out"; fi
    done
    [ -n "$stop" ] || [ "${PAUSE:-0}" = 0 ] || sleep "$PAUSE"
  done
  rm -f "$out.pid" ;;

stop)
  out=${1:?output file}; p=$(cat "$out.pid" 2>/dev/null || true)
  case "$p" in ''|*[!0-9]*) echo "no loop pid in $out.pid" >&2; exit 1 ;; esac
  if tr '\0' ' ' < "/proc/$p/cmdline" 2>/dev/null | grep -q 'power-loop.sh run'; then kill -TERM "$p"; fi
  for _ in $(seq 1 600); do [ -e "/proc/$p" ] || break; sleep 1; done
  count "$out" ;;

count) count "${1:?output file}" ;;

*) echo "unknown step $what" >&2; exit 2 ;;
esac
