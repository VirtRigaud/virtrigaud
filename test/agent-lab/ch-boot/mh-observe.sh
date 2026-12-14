#!/usr/bin/env bash
# Observation steps for a multi-host lab, run on the control-plane test VM
# (mh-ctl.sh's VM; development builds only). They only read the cluster.
#
#   mh-observe.sh timeline OUT [INTERVAL]
#                     until stopped: every INTERVAL seconds (default 2) one
#                     line per Host and per VirtualMachine whose observed
#                     state changed since the previous line for it, prefixed
#                     with the UTC time (Host: every condition as
#                     type=status/reason, the heartbeat; VM: placement host,
#                     phase, power state, Ready status/reason and message).
#                     Appends to OUT; writes its pid to OUT.pid
#   mh-observe.sh timeline-stop OUT
#                     stops the timeline OUT.pid names (that pid only)
#   mh-observe.sh host HOST
#                     the Host's conditions with their last transition time
#                     and message, its heartbeat and agent status
#   mh-observe.sh vm VM
#                     the VM's placement, conditions with messages, its
#                     operation attempts and its events
#   mh-observe.sh placement [VM_PREFIX]
#                     per Host: Ready, schedulable, maxVMs and the VMs bound
#                     to it (only those whose name starts with VM_PREFIX when
#                     given); the VMs bound to no host with their Placed
#                     condition; then "spread max=.. min=.. diff=.." over
#                     the Hosts
#   mh-observe.sh order VM...
#                     for each VM: its creation time, its Placed condition
#                     and that condition's last transition time, its host
#
# Run as root INSIDE A DISPOSABLE TEST VM only.
set -euo pipefail

what=${1:?timeline|timeline-stop|host|vm|placement|order}
shift
PROVIDER_NS=${PROVIDER_NS:-infra}
K="kubectl --kubeconfig ${KUBECONFIG_FILE:-/etc/rancher/k3s/k3s.yaml}"

# snapshot prints one line per Host and VM: "host NAME ..." / "vm NAME ...".
snapshot() {
  { $K -n "$PROVIDER_NS" get hosts -o json; echo '---SPLIT---'; $K -n "$PROVIDER_NS" get vm -o json; } | python3 -I -c '
import json, sys
raw = sys.stdin.read().split("---SPLIT---")
hosts, vms = json.loads(raw[0]), json.loads(raw[1])
for h in hosts["items"]:
    st = h.get("status", {})
    c = " ".join("%s=%s/%s" % (x["type"], x["status"], x.get("reason", "")) for x in st.get("conditions", []))
    print("host %s hb=%s maxVMs=%s sched=%s %s" % (h["metadata"]["name"], st.get("lastHeartbeatTime", "-"),
          (st.get("agentInventory") or {}).get("maxVMs", "-"), h.get("spec", {}).get("schedulable", True), c))
for v in vms["items"]:
    st = v.get("status", {})
    r = next((x for x in st.get("conditions", []) if x["type"] == "Ready"), {})
    msg = " ".join(r.get("message", "").split())[:220]
    dl = " deleting" if v["metadata"].get("deletionTimestamp") else ""
    print("vm %s host=%s pending=%s phase=%s power=%s Ready=%s/%s%s msg=%s" % (v["metadata"]["name"],
          (st.get("placement") or {}).get("host", "-"), (st.get("placement") or {}).get("pendingHost", "-"),
          st.get("phase", "-"), st.get("powerState", "-"), r.get("status", "-"), r.get("reason", "-"), dl, msg))
'
}

case "$what" in
timeline)
  out=${1:?output file}; iv=${2:-2}
  echo $$ > "$out.pid"
  declare -A last=()
  while :; do
    ts=$(date -u +%FT%T.%3NZ)
    if s=$(snapshot 2>&1); then
      declare -A seen=()
      while IFS= read -r l; do
        k=$(echo "$l" | cut -d' ' -f1-2); seen[$k]=1
        # The heartbeat changes every poll; it is printed, not compared.
        # shellcheck disable=SC2001 # a regex, not a fixed string
        cmp=$(echo "$l" | sed 's/ hb=[^ ]*//')
        if [ "${last[$k]:-}" != "$cmp" ]; then echo "$ts $l" >> "$out"; last[$k]=$cmp; fi
      done <<< "$s"
      for k in "${!last[@]}"; do [ -n "${seen[$k]:-}" ] || { echo "$ts $k gone" >> "$out"; unset "last[$k]"; }; done
      unset seen
    else
      echo "$ts read failed: $(echo "$s" | tail -1)" >> "$out"
    fi
    sleep "$iv"
  done ;;

timeline-stop)
  out=${1:?output file}; p=$(cat "$out.pid" 2>/dev/null || true)
  case "$p" in ''|*[!0-9]*) echo "no timeline pid in $out.pid" >&2; exit 1 ;; esac
  if tr '\0' ' ' < "/proc/$p/cmdline" 2>/dev/null | grep -q 'mh-observe.sh timeline'; then kill "$p"; fi
  rm -f "$out.pid" ;;

host)
  h=${1:?host}
  $K -n "$PROVIDER_NS" get host "$h" -o json | python3 -I -c '
import json, sys
h = json.load(sys.stdin); st = h.get("status", {})
print("generation=%s heartbeat=%s schedulable=%s" % (h["metadata"].get("generation"), st.get("lastHeartbeatTime"), h["spec"].get("schedulable", True)))
print("agent=%s" % json.dumps(st.get("agent", {}), sort_keys=True))
inv = st.get("agentInventory") or {}
print("agentInventory=%s" % json.dumps({k: inv.get(k) for k in ("maxVMs", "state", "observedTime", "snapshotAgeSeconds", "enrolmentID")}, sort_keys=True))
for c in st.get("conditions", []):
    print("%-24s %-7s %-26s %s gen=%s %s" % (c["type"], c["status"], c.get("reason", ""), c.get("lastTransitionTime"),
          c.get("observedGeneration"), " ".join(c.get("message", "").split())[:400]))' ;;

vm)
  v=${1:?vm}
  $K -n "$PROVIDER_NS" get vm "$v" -o json | python3 -I -c '
import json, sys
v = json.load(sys.stdin); st = v.get("status", {})
print("created=%s deleting=%s phase=%s power=%s spec.power=%s" % (v["metadata"]["creationTimestamp"], v["metadata"].get("deletionTimestamp", "-"),
      st.get("phase"), st.get("powerState"), v["spec"].get("powerState", "")))
print("placement=%s" % json.dumps(st.get("placement", {}), sort_keys=True))
for c in st.get("conditions", []):
    print("%-22s %-7s %-28s %s %s" % (c["type"], c["status"], c.get("reason", ""), c.get("lastTransitionTime"), " ".join(c.get("message", "").split())[:400]))
for k in ("operationAttempts",):
    if k in st:
        print("%s=%s" % (k, json.dumps(st[k], sort_keys=True)[:2000]))'
  $K -n "$PROVIDER_NS" get events --field-selector "involvedObject.name=$v" --sort-by=.lastTimestamp \
    -o custom-columns=LAST:.lastTimestamp,COUNT:.count,REASON:.reason,MSG:.message --no-headers 2>/dev/null | cut -c1-300 | tail -40 ;;

placement)
  pre=${1:-}
  { $K -n "$PROVIDER_NS" get hosts -o json; echo '---SPLIT---'; $K -n "$PROVIDER_NS" get vm -o json; } | PRE="$pre" python3 -I -c '
import json, os, sys
raw = sys.stdin.read().split("---SPLIT---")
hosts, vms = json.loads(raw[0]), json.loads(raw[1])
pre = os.environ.get("PRE", "")
bound, unbound = {}, []
for v in vms["items"]:
    n = v["metadata"]["name"]
    if not n.startswith(pre):
        continue
    st = v.get("status", {}); h = (st.get("placement") or {}).get("host", "")
    if h:
        bound.setdefault(h, []).append("%s(%s)" % (n, st.get("phase", "-")))
    else:
        p = next((x for x in st.get("conditions", []) if x["type"] == "Placed"), {})
        unbound.append("%s pending=%s Placed=%s/%s %s" % (n, (st.get("placement") or {}).get("pendingHost", "-"), p.get("status", "-"),
                       p.get("reason", "-"), " ".join(p.get("message", "").split())[:200]))
counts = []
for h in sorted(hosts["items"], key=lambda x: x["metadata"]["name"]):
    n = h["metadata"]["name"]; st = h.get("status", {})
    r = next((x["status"] for x in st.get("conditions", []) if x["type"] == "Ready"), "-")
    b = sorted(bound.get(n, [])); counts.append(len(b))
    print("host %s Ready=%s schedulable=%s maxVMs=%s bound=%d %s" % (n, r, h["spec"].get("schedulable", True),
          (st.get("agentInventory") or {}).get("maxVMs", "-"), len(b), " ".join(b)))
for u in unbound:
    print("unbound %s" % u)
if counts:
    print("spread max=%d min=%d diff=%d" % (max(counts), min(counts), max(counts) - min(counts)))' ;;

order)
  [ "$#" -ge 1 ] || { echo "order needs VMs" >&2; exit 2; }
  for v in "$@"; do
    $K -n "$PROVIDER_NS" get vm "$v" -o json | python3 -I -c '
import json, sys
v = json.load(sys.stdin); st = v.get("status", {})
p = next((x for x in st.get("conditions", []) if x["type"] == "Placed"), {})
print("%s created=%s Placed=%s/%s at=%s host=%s" % (v["metadata"]["name"], v["metadata"]["creationTimestamp"], p.get("status", "-"),
      p.get("reason", "-"), p.get("lastTransitionTime", "-"), (st.get("placement") or {}).get("host", "-")))'
  done ;;

*) echo "unknown step $what" >&2; exit 2 ;;
esac
