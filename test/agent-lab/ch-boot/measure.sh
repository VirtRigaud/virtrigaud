#!/usr/bin/env bash
# Measures the Cloud Hypervisor lab loop, so that a run before and a run after
# a change (a smaller image, another pool, another harness setting) can be
# compared on the same host (test tooling only, development builds only):
#
#   measure.sh run [N]          N create/ready/delete cycles (default 5)
#   measure.sh summary TSV...   median, min and max of each column
#   measure.sh compare A B      the medians of two runs side by side
#
# A cycle creates one VirtualMachine (its own name, label
# virtrigaud.io/lab=measure), and records, with sub-second wall-clock times:
#   created_running_s  kubectl apply to the VM's status Running/On;
#   prepare_storage_s, launch_s, boot_s, wait_running_s
#                      the Create plan's steps, from the agent's "operation
#                      step" start and end lines (journal timestamps);
#   running_marker_s   Running/On to the first MARKER line on the serial
#                      console (the lab image's readiness unit, or the
#                      cycle's cloud-init bootcmd on any other image);
#   marker_uptime_s    the guest's own uptime in that line (kernel start to
#                      the marker), when the line carries one;
#   running_cloudinit_s, cloudinit_uptime_s
#                      the same for cloud-init's final message (CLOUDINIT=yes);
#   delete_s           kubectl delete to the VM gone;
#   cycle_s            the whole cycle.
#
# Prerequisites: the boot run of README.md up to and including workload.sh
# (the VMClass and the VMImage exist and the image is served); no other VM
# on the host while measuring (the numbers are per-host). The first cycle
# of a VMImage the agent has never fetched includes the fetch, verify and
# publish of the image: COLD=yes tags it (cold in the summary column); a
# rebuild of the lab image with another SALT gives a never-fetched image.
#
# Environment: IMAGE (VMImage, default noble-raw), CLASS (ch-small), LABEL
# (run label, default the image name), OUT (/root/ev-measure), MARKER
# (VRTG-LAB-READY), CLOUDINIT (yes: also wait for cloud-init's final message;
# no: stop at the marker), COLD (no), POLL (0.5 seconds), TIMEOUT (900
# seconds per wait), H (h1), PROVIDER_NS (infra), PROVIDER_NAME (ch).
#
# Run as root INSIDE A DISPOSABLE TEST VM only. Nothing secret is recorded.
set -uo pipefail

PROVIDER_NS=${PROVIDER_NS:-infra}
PROVIDER_NAME=${PROVIDER_NAME:-ch}
H=${H:-h1}
IMAGE=${IMAGE:-noble-raw}
CLASS=${CLASS:-ch-small}
LABEL=${LABEL:-$IMAGE}
OUT=${OUT:-/root/ev-measure}
MARKER=${MARKER:-VRTG-LAB-READY}
CLOUDINIT=${CLOUDINIT:-yes}
COLD=${COLD:-no}
POLL=${POLL:-0.5}
TIMEOUT=${TIMEOUT:-900}
K="kubectl --kubeconfig /etc/rancher/k3s/k3s.yaml"
AGENT=vrtg-agent-$H
RT=/run/virtrigaud-agent/ch
WWW=/srv/lab-www
CI_LINE="VRTG-MEASURE cloud-init finished"
HERE=$(cd "$(dirname "$0")" && pwd)
# shellcheck source=lab-lib.sh
. "$HERE/lab-lib.sh"

log() { printf '%s %s\n' "$(date -u +%FT%TZ)" "$*" >&2; }
now() { date +%s.%N; }
diff_s() { awk -v a="$1" -v b="$2" 'BEGIN { if (a == "" || b == "") print "-"; else printf "%.1f", b - a }'; }

vm_state() { $K -n "$PROVIDER_NS" get vm "$1" -o jsonpath='{.status.phase}/{.status.powerState}' 2>/dev/null; }
vm_uid() { $K -n "$PROVIDER_NS" get vm "$1" -o jsonpath='{.metadata.uid}' 2>/dev/null; }

# until_true CMD... polls CMD every POLL seconds for at most TIMEOUT seconds.
until_true() {
  local end=$(($(date +%s) + TIMEOUT))
  while [ "$(date +%s)" -lt "$end" ]; do
    "$@" && return 0
    sleep "$POLL"
  done
  return 1
}
is_running() { [ "$(vm_state "$1")" = Running/On ]; }
is_gone() { ! $K -n "$PROVIDER_NS" get vm "$1" >/dev/null 2>&1; }

apply_vm() { # NAME
  $K apply -f - >/dev/null <<EOF
apiVersion: infra.virtrigaud.io/v1beta1
kind: VirtualMachine
metadata: {name: $1, namespace: $PROVIDER_NS, labels: {virtrigaud.io/lab: measure}}
spec:
  providerRef: {name: $PROVIDER_NAME}
  classRef: {name: $CLASS}
  imageRef: {name: $IMAGE}
  powerState: "On"
  userData:
    cloudInit:
      inline: |
        #cloud-config
        bootcmd:
          - [sh, -c, 'read -r up _ < /proc/uptime; echo "VRTG-LAB-READY source=bootcmd uptime=\$up" > /dev/ttyS0']
        final_message: "$CI_LINE after \$UPTIME seconds"
EOF
}

# steps prints the Create plan's step durations of VM uid $1 since $2:
# prepare-storage launch boot wait-running, "-" for a step not seen.
STEPS='
import json, sys
vm = sys.argv[1]
start, dur = {}, {}
for line in sys.stdin:
    try:
        j = json.loads(line)
        m = json.loads(j.get("MESSAGE", ""))
    except (ValueError, TypeError):
        continue
    if not isinstance(m, dict) or m.get("msg") != "operation step" or m.get("vm") != vm \
            or m.get("kind") != "OPERATION_KIND_CREATE":
        continue
    t = int(j["__REALTIME_TIMESTAMP"]) / 1e6
    s = m.get("step")
    if m.get("phase") == "start":
        start.setdefault(s, t)
    elif s in start:
        dur[s] = t - start[s]
print("\t".join("%.1f" % dur[s] if s in dur else "-" for s in ("prepare-storage", "launch", "boot", "wait-running")))
'
steps() { journalctl -u "$AGENT" -o json --no-pager --since "$2" | python3 -I -c "$STEPS" "$1"; }

uptime_of() {
  local u
  u=$(sed -n -E 's/.*(uptime=|after )([0-9]+(\.[0-9]+)?).*/\2/p' <<<"$1" | head -1)
  echo "${u:--}"
}

image_facts() {
  local url f
  url=$($K -n "$PROVIDER_NS" get vmimage "$IMAGE" -o jsonpath='{.spec.source.http.url}' 2>/dev/null)
  f=$WWW/images/${url##*/}
  if [ -n "$url" ] && [ -f "$f" ]; then
    echo "image $IMAGE: $f virtual_mib=$(($(stat -c %s "$f") / 1048576)) allocated_mib=$(($(stat -c %b "$f") * $(stat -c %B "$f") / 1048576))"
  else
    echo "image $IMAGE: file not found under $WWW/images"
  fi
}

run() {
  local n=${1:-5} i name uid since t0 tr tm tc tg mline cline st tsv first=yes
  mkdir -p "$OUT"
  tsv=$OUT/$LABEL-$(date -u +%m%d-%H%M%S).tsv
  {
    echo "# label=$LABEL image=$IMAGE class=$CLASS cloudinit=$CLOUDINIT marker=$MARKER poll=$POLL"
    echo "# $(image_facts)"
    echo "# pool $(findmnt -no FSTYPE,OPTIONS --target /srv/vrtg/pool-a 2>/dev/null)"
    printf 'cycle\tcold\tcreated_running_s\tprepare_storage_s\tlaunch_s\tboot_s\twait_running_s\trunning_marker_s\tmarker_uptime_s\trunning_cloudinit_s\tcloudinit_uptime_s\tdelete_s\tcycle_s\tresult\n'
  } > "$tsv"
  log "measuring $n cycles of $IMAGE into $tsv"
  for i in $(seq 1 "$n"); do
    name=meas-$(printf '%s' "$LABEL" | tr -c 'a-z0-9-' '-' | cut -c1-40)-$i
    local r=PASS cold=no
    [ "$first" = yes ] && [ "$COLD" = yes ] && cold=yes
    first=no
    tr=; tm=; tc=; tg=; mline=; cline=
    since="@$(($(date +%s) - 1))"
    t0=$(now)
    apply_vm "$name"
    uid=$(vm_uid "$name")
    if until_true is_running "$name"; then tr=$(now); else r="FAIL not Running ($(vm_state "$name"))"; fi
    if [ -n "$tr" ]; then
      if mline=$(wait_marker "$uid" "$MARKER" "$TIMEOUT" "$POLL"); then tm=$(now); else r="FAIL no $MARKER line"; fi
      if [ "$CLOUDINIT" = yes ]; then
        if cline=$(wait_marker "$uid" "$CI_LINE" "$TIMEOUT" "$POLL"); then tc=$(now); else r="FAIL no cloud-init final message"; fi
      fi
    fi
    st=$(steps "$uid" "$since")
    local td
    td=$(now)
    $K -n "$PROVIDER_NS" delete vm "$name" --wait=false >/dev/null 2>&1
    if until_true is_gone "$name"; then tg=$(now); else r="FAIL not deleted"; fi
    printf '%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n' "$i" "$cold" "$(diff_s "$t0" "$tr")" "$st" \
      "$(diff_s "$tr" "$tm")" "$(uptime_of "$mline")" "$(diff_s "$tr" "$tc")" "$(uptime_of "$cline")" \
      "$(diff_s "$td" "$tg")" "$(diff_s "$t0" "$tg")" "$r" >> "$tsv"
    log "cycle $i: $(tail -1 "$tsv")"
    if [ "$r" != PASS ]; then
      $K -n "$PROVIDER_NS" delete vm "$name" --wait=false >/dev/null 2>&1
      until_true is_gone "$name"
    fi
  done
  summary "$tsv"
}

SUMMARY='
import statistics, sys
def load(path):
    head, rows = None, []
    with open(path) as f:
        for line in f:
            if line.startswith("#"):
                continue
            cells = line.rstrip("\n").split("\t")
            if head is None:
                head = cells
            else:
                rows.append(dict(zip(head, cells)))
    return head or [], rows
def stats(rows, col, cold):
    v = []
    for r in rows:
        if r.get("result") != "PASS" or (r.get("cold") == "yes") != cold:
            continue
        try:
            v.append(float(r.get(col, "-")))
        except ValueError:
            pass
    return v
mode, paths = sys.argv[1], sys.argv[2:]
if mode == "summary":
    for p in paths:
        head, rows = load(p)
        print("== %s (%d cycles, %d passed)" % (p, len(rows), sum(r.get("result") == "PASS" for r in rows)))
        for cold in (False, True):
            if not any((r.get("cold") == "yes") == cold for r in rows):
                continue
            print("  %s:" % ("cold (first use of the image)" if cold else "warm"))
            for c in head:
                if not c.endswith("_s"):
                    continue
                v = stats(rows, c, cold)
                if v:
                    print("    %-22s median %7.1f  min %7.1f  max %7.1f  (n=%d)" % (c, statistics.median(v), min(v), max(v), len(v)))
else:
    (ha, ra), (hb, rb) = load(paths[0]), load(paths[1])
    print("%-22s %10s %10s %10s   (warm medians, passed cycles)" % ("", "A", "B", "B-A"))
    for c in ha:
        if not c.endswith("_s"):
            continue
        a, b = stats(ra, c, False), stats(rb, c, False)
        if a and b:
            ma, mb = statistics.median(a), statistics.median(b)
            print("%-22s %10.1f %10.1f %+10.1f" % (c, ma, mb, mb - ma))
        else:
            print("%-22s %10s %10s" % (c, "%.1f" % statistics.median(a) if a else "-", "%.1f" % statistics.median(b) if b else "-"))
    print("A: %s\nB: %s" % (paths[0], paths[1]))
'
summary() { python3 -I -c "$SUMMARY" summary "$@"; }
compare() { python3 -I -c "$SUMMARY" compare "${1:?run A tsv}" "${2:?run B tsv}"; }

case "${1:-}" in
run) shift; run "$@" ;;
summary) shift; summary "$@" ;;
compare) shift; compare "$@" ;;
*) sed -n '2,10p' "$0"; exit 2 ;;
esac
