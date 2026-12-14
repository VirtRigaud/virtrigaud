#!/usr/bin/env bash
# Partitions between the control plane and one host of a multi-host lab, made
# on the control-plane test VM only (mh-ctl.sh's VM), on its control link to
# that host. Nothing is changed on the host or between the hosts: the data
# link between the hosts, and so the guests' network, is left alone.
# Development lab only.
#
#   partition.sh cut IFACE          link down (both directions)
#   partition.sh heal IFACE         link up again, and the cut's drop rules
#                                   (if any) removed; waits until IFACE has
#                                   its address back
#   partition.sh drop IFACE DIR     an nftables drop of the traffic on IFACE,
#                                   DIR one of: out (from this VM and from
#                                   the pods it routes, to the host), in
#                                   (from the host), both. The link stays up
#   partition.sh undrop IFACE       removes the drop rules of IFACE
#   partition.sh status [IFACE]     the link state, addresses and drop rules
#   partition.sh ping-log ADDR OUT  until stopped: one timestamped line per
#                                   echo reply or loss to ADDR (ping -D -O,
#                                   every 0.2 s), appended to OUT; writes its
#                                   pid to OUT.pid (run it on the VM the ping
#                                   leaves from)
#   partition.sh ping-stop OUT      stops that ping (that pid only) and prints
#                                   the sent, received and lost counts
#
# Every change prints a line with the UTC time. The rules live in their own
# nftables table (inet vrtg_lab_partition), one chain per hook, so removing
# them never touches another table. The Provider runs in a pod: its traffic
# to a host is forwarded by this VM, so "out" drops in the forward hook too.
#
# Run as root INSIDE A DISPOSABLE TEST VM only.
set -euo pipefail

what=${1:?cut|heal|drop|undrop|status|ping-log|ping-stop}
shift
T=vrtg_lab_partition
log() { printf '%s [partition] %s\n' "$(date -u +%FT%T.%3NZ)" "$*"; }
iface() { case "$1" in ''|*[!a-zA-Z0-9_.-]*) echo "bad interface '$1'" >&2; exit 2 ;; esac
  [ -d "/sys/class/net/$1" ] || { echo "no interface $1" >&2; exit 2; }; }
table() { nft list table inet "$T" >/dev/null 2>&1 || nft -f - <<EOF
table inet $T {
  chain input { type filter hook input priority filter - 10; policy accept; }
  chain output { type filter hook output priority filter - 10; policy accept; }
  chain forward { type filter hook forward priority filter - 10; policy accept; }
}
EOF
}
# undrop_rules IFACE deletes the rules whose comment names IFACE.
undrop_rules() {
  local c h
  nft list table inet "$T" >/dev/null 2>&1 || return 0
  for c in input output forward; do
    for h in $(nft -a list chain inet "$T" "$c" | awk -v t="\"vrtg-lab $1\"" 'index($0, t) { print $NF }'); do
      nft delete rule inet "$T" "$c" handle "$h"
    done
  done
}

case "$what" in
cut)
  i=${1:?interface}; iface "$i"
  ip link set "$i" down
  log "cut $i: link down" ;;

heal)
  i=${1:?interface}; iface "$i"
  undrop_rules "$i"
  ip link set "$i" up
  for _ in $(seq 1 50); do ip -4 -br addr show dev "$i" | grep -q ' UP .*[0-9]/' && break; sleep 0.2; done
  log "heal $i: $(ip -4 -br addr show dev "$i")" ;;

drop)
  i=${1:?interface}; d=${2:?in|out|both}; iface "$i"
  table
  case "$d" in
    out|both)
      nft add rule inet "$T" output oifname "$i" counter drop comment "\"vrtg-lab $i\""
      nft add rule inet "$T" forward oifname "$i" counter drop comment "\"vrtg-lab $i\"" ;;&
    in|both)
      nft add rule inet "$T" input iifname "$i" counter drop comment "\"vrtg-lab $i\""
      nft add rule inet "$T" forward iifname "$i" counter drop comment "\"vrtg-lab $i\"" ;;
    out) ;;
    *) echo "direction must be in, out or both" >&2; exit 2 ;;
  esac
  log "drop $i $d" ;;

undrop)
  i=${1:?interface}; iface "$i"
  undrop_rules "$i"
  log "undrop $i" ;;

status)
  if [ -n "${1:-}" ]; then iface "$1"; ip -br link show dev "$1"; ip -4 -br addr show dev "$1"; else ip -br link; fi
  nft list table inet "$T" 2>/dev/null || echo "no $T table" ;;

ping-log)
  a=${1:?address}; out=${2:?output file}
  echo $$ > "$out.pid"
  exec ping -D -O -i 0.2 -W 1 "$a" >> "$out" 2>&1 ;;

ping-stop)
  out=${1:?output file}; p=$(cat "$out.pid" 2>/dev/null || true)
  case "$p" in ''|*[!0-9]*) echo "no ping pid in $out.pid" >&2; exit 1 ;; esac
  if [ -r "/proc/$p/cmdline" ] && tr '\0' ' ' < "/proc/$p/cmdline" | grep -q '^ping '; then kill -INT "$p"; fi
  for _ in $(seq 1 20); do [ -e "/proc/$p" ] || break; sleep 0.1; done
  rm -f "$out.pid"
  rx=$(grep -c 'bytes from' "$out" || true)
  lost=$(grep -c 'no answer yet' "$out" || true)
  echo "ping $out: replies=$rx no-answer=$lost $(grep -E 'packets transmitted' "$out" | tail -1)" ;;

*) echo "unknown step $what" >&2; exit 2 ;;
esac
