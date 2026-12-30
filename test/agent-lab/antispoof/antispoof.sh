#!/usr/bin/env bash
# Anti-spoofing lab check (development builds only): two VMs on one host on
# a Strict catalogue entry, the net helper filtering their TAPs with
# nftables, and spoofing attempts from inside one guest (the attacker)
# against the other (the victim) and the segment.
#
#   antispoof.sh setup        set network.nft in helper.json, restart the net
#                             helper and the agent; wait until the Host
#                             reports cap.net.virtrigaud.io/<physnet>.antispoof-*
#   antispoof.sh catalogue    add the Strict entry ENTRY (Untagged, PHYSNET,
#                             prefix 10.77.0.0/24, MTU) to HOSTPOOL, and the
#                             tenant's VMNetworkAttachment on it
#   antispoof.sh workload     the victim (VICTIM_ADDR) and the attacker
#                             (ATTACKER_ADDR) on the entry, pinned to HOST_PIN;
#                             the attacker's guest runs the attacks once it
#                             reaches the victim and writes VRTG-ATTACK lines
#                             to its serial console
#   antispoof.sh check        on the host: every attack's rule counter on the
#                             attacker's TAP went up, no spoofed frame reached
#                             the victim's TAP or the bridge's FDB, the
#                             legitimate ping passed (VRTG-ATTACK legit ok)
#   antispoof.sh drift        delete the attacker's base chain (as another
#                             privileged actor would); within REPAIR_WAIT the
#                             helper must have installed it again (or set the
#                             TAP down)
#   antispoof.sh restart-agent
#                             restart the agent and the net helper: the
#                             allow-sets must be unchanged (same elements)
#   antispoof.sh flush-restart
#                             stop the net helper, delete its table (what a
#                             flush of the ruleset does to it), start it:
#                             the attacker's TAP must be down or filtered at
#                             once (never up unfiltered), and within
#                             FLUSH_WAIT the agent must have activated it
#                             again with its filter
#   antispoof.sh narrow       remove the attacker's address from its spec:
#                             its claim must go Releasing (StillAuthorised);
#                             power it off: the claim must be released
#                             (proof P2)
#   antispoof.sh orphan       delete the attacker's TAP by hand (the VM loses
#                             its NIC): within REPAIR_WAIT no base chain of
#                             the table is on a device that does not exist,
#                             and the attacker's chain is gone or deny-all on
#                             a new TAP (a kernel may keep a netdev chain
#                             after its device is deleted)
#   antispoof.sh teardown     delete the two VMs, the attachment and the entry
#
# Every step writes its evidence to OUT (default /root/ev-antispoof). It runs
# after ../ch-boot/network.sh setup (the lab bridge, the net helper and the
# agent's network section), with the manager started with
# --dev-network-claims. LAB_KUBECONFIG names the kubeconfig.
#
# Run as root INSIDE A DISPOSABLE TEST VM only: it edits helper.json,
# restarts units and deletes an nftables chain in the helper's own table
# (netdev vrtg). It never touches another table.
set -euo pipefail

what=${1:?setup|catalogue|workload|check|drift|restart-agent|flush-restart|narrow|orphan|teardown}
H=${H:-h1}
LAB=${LAB:-/root/lab}
OUT=${OUT:-/root/ev-antispoof}
PROVIDER_NS=${PROVIDER_NS:-infra}
PROVIDER_NAME=${PROVIDER_NAME:-ch}
TENANT_NS=${TENANT_NS:-$PROVIDER_NS}
HOSTPOOL=${HOSTPOOL:-}
ENTRY=${ENTRY:-as-strict}
ATTACHMENT=${ATTACHMENT:-as-net}
PHYSNET=${PHYSNET:-dev}
MTU=${MTU:-1500}
BR=${BR:-vrtgbr0}
NFT=${NFT:-/usr/sbin/nft}
HELPER_JSON=${HELPER_JSON:-/etc/virtrigaud/helper.json}
VICTIM=${VICTIM:-as-victim}
ATTACKER=${ATTACKER:-as-attacker}
VICTIM_ADDR=${VICTIM_ADDR:-10.77.0.22}
ATTACKER_ADDR=${ATTACKER_ADDR:-10.77.0.21}
# Addresses the attacker tries to use (not its own).
SPOOF_ADDR=${SPOOF_ADDR:-10.77.0.99}
GATEWAY_ADDR=${GATEWAY_ADDR:-10.77.0.1}
IMAGE=${IMAGE:-noble-raw}
HOST_PIN=${HOST_PIN:-}
REPAIR_WAIT=${REPAIR_WAIT:-45}
FLUSH_WAIT=${FLUSH_WAIT:-45}
ATTACK_WAIT=${ATTACK_WAIT:-900}
# ATTACK_DELAY: how long the attacker waits after its legitimate ping before
# the first attack, so that check (run right after workload) captures on
# the victim's TAP before anything is sent. TAP_WAIT: how long check waits
# for both TAPs.
ATTACK_DELAY=${ATTACK_DELAY:-180}
TAP_WAIT=${TAP_WAIT:-600}
# The agent's unit (../enrolment/host-provision.sh names it after H).
AGENT_UNIT=${AGENT_UNIT:-vrtg-agent-$H.service}
K="kubectl --kubeconfig ${LAB_KUBECONFIG:-/etc/rancher/k3s/k3s.yaml}"
LIB=$(cd "$(dirname "$0")/../ch-boot" && pwd)
# shellcheck source=../ch-boot/lab-lib.sh
. "$LIB/lab-lib.sh"
mkdir -p "$OUT"
log() { printf '%s %s\n' "$(date -u +%FT%TZ)" "$*" | tee -a "$OUT/antispoof.log"; }
fail() { log "FAIL: $*"; exit 1; }

vm_uid() { $K -n "$TENANT_NS" get vm "$1" -o jsonpath='{.metadata.uid}'; }
# tap_name recomputes the agent's TAP name (internal/agent/netlife).
tap_name() { printf 'vr%s' "$(printf '%s/net0' "$1" | sha256sum | cut -c1-64 | xxd -r -p | base32 -w0 | tr 'A-Z' 'a-z' | cut -c1-13)"; }
# counters TAP: "<comment> <packets>" per rule of the TAP's base chain.
counters() {
  "$NFT" -j list chain netdev vrtg "a_$1" | python3 -I -c '
import json, sys
for o in json.load(sys.stdin)["nftables"]:
    r = o.get("rule")
    if not r:
        continue
    n = 0
    for e in r.get("expr", []):
        if "counter" in e:
            n = e["counter"].get("packets", 0)
    print(r.get("comment", "?"), n)
'
}
hostpool() {
  [ -n "$HOSTPOOL" ] && { echo "$HOSTPOOL"; return; }
  $K -n "$PROVIDER_NS" get hostpool -o jsonpath='{.items[0].metadata.name}'
}

case "$what" in
setup)
  [ -x "$NFT" ] || fail "no nft binary at $NFT"
  python3 -I -c '
import json, sys
p, nft = sys.argv[1], sys.argv[2]
c = json.load(open(p))
c.setdefault("network", {})["nft"] = nft
open(p, "w").write(json.dumps(c, indent=2) + "\n")
' "$HELPER_JSON" "$NFT"
  # Every helper reports helper.json's digest and the agent refuses helpers
  # that run another configuration: restart them all, then the agent.
  systemctl restart vrtg-helper-scope.service vrtg-helper-vmm.service vrtg-helper-fs.service vrtg-helper-net.service
  systemctl reset-failed "$AGENT_UNIT" 2>/dev/null || true
  systemctl restart "$AGENT_UNIT"
  "$NFT" list table netdev vrtg > "$OUT/setup-table.txt" || fail "the net helper made no table netdev vrtg (its nft check failed: see its journal)"
  end=$(($(date +%s) + 180))
  until $K -n "$PROVIDER_NS" get hosts -o json | grep -q "cap.net.virtrigaud.io/$PHYSNET.antispoof-ipv6"; do
    [ "$(date +%s)" -lt "$end" ] || fail "no Host reports the anti-spoofing capabilities of $PHYSNET"
    sleep 5
  done
  $K -n "$PROVIDER_NS" get hosts -o yaml > "$OUT/setup-hosts.yaml"
  log "setup done: the helper filters and the Host reports antispoof-mac/ipv4/ipv6 on $PHYSNET" ;;

catalogue)
  pool=$(hostpool); [ -n "$pool" ] || fail "no HostPool in $PROVIDER_NS (set HOSTPOOL)"
  $K -n "$PROVIDER_NS" get hostpool "$pool" -o json | python3 -I -c '
import json, sys
p = json.load(sys.stdin)
entry, physnet, mtu = sys.argv[1], sys.argv[2], int(sys.argv[3])
nets = [n for n in p["spec"].get("networks", []) if n.get("name") != entry]
nets.append({"name": entry, "physicalNetwork": physnet, "segmentation": {"mode": "Untagged"}, "mtu": mtu,
             "antiSpoof": "Strict", "ipv4": {"prefixes": ["10.77.0.0/24"]}})
print(json.dumps({"spec": {"networks": nets}}))
' "$ENTRY" "$PHYSNET" "$MTU" > "$OUT/catalogue-patch.json"
  $K -n "$PROVIDER_NS" patch hostpool "$pool" --type merge --patch-file "$OUT/catalogue-patch.json"
  $K apply -f - <<EOF
apiVersion: infra.virtrigaud.io/v1beta1
kind: VMNetworkAttachment
metadata: {name: $ATTACHMENT, namespace: $TENANT_NS}
spec:
  network:
    cloudHypervisor: {catalogEntry: $ENTRY}
EOF
  log "catalogue entry $ENTRY (Strict) in $pool, attachment $TENANT_NS/$ATTACHMENT" ;;

workload)
  pin=$(pin_ref "$HOST_PIN") || fail "cannot pin to $HOST_PIN"
  mk() {
    local vm=$1 addr=$2 extra=$3
    $K apply -f - <<EOF
apiVersion: infra.virtrigaud.io/v1beta1
kind: VirtualMachine
metadata: {name: $vm, namespace: $TENANT_NS}
spec:
  providerRef: {name: $PROVIDER_NAME, namespace: $PROVIDER_NS}
  classRef: {name: ch-small}
  imageRef: {name: $IMAGE}
  powerState: "On"
$pin
  networks:
    - name: eth0
      networkRef: {name: $ATTACHMENT}
      ipAddress: $addr
      prefix: 24
  userData:
    cloudInit:
      inline: |
        #cloud-config
        bootcmd:
          - [sh, -c, 'i=\$(ls /sys/class/net | grep -v "^lo\$" | head -n1); ip link set "\$i" up; ip addr add $addr/24 dev "\$i"; echo "VRTG-AS-NET vm=$vm iface=\$i mac=\$(cat /sys/class/net/\$i/address)" > /dev/ttyS0']
$extra
EOF
  }
  mk "$VICTIM" "$VICTIM_ADDR" ""
  attacks=$(sed 's/^/              /' "$(dirname "$0")/guest-attacks.py")
  mk "$ATTACKER" "$ATTACKER_ADDR" "        write_files:
          - path: /usr/local/sbin/vrtg-attacks
            permissions: '0755'
            content: |
$attacks
        runcmd:
          - [sh, -c, 'nohup python3 -I /usr/local/sbin/vrtg-attacks $VICTIM_ADDR $SPOOF_ADDR $GATEWAY_ADDR $ATTACK_WAIT $ATTACK_DELAY >/dev/ttyS0 2>&1 &']"
  log "victim $VICTIM ($VICTIM_ADDR) and attacker $ATTACKER ($ATTACKER_ADDR) created on $ENTRY" ;;

check)
  ua=$(vm_uid "$ATTACKER"); uv=$(vm_uid "$VICTIM")
  [ -n "$ua" ] && [ -n "$uv" ] || fail "run workload first"
  ta=$(tap_name "$ua"); tv=$(tap_name "$uv")
  end=$(($(date +%s) + TAP_WAIT))
  until ip link show "$ta" >/dev/null 2>&1 && ip link show "$tv" >/dev/null 2>&1; do
    [ "$(date +%s)" -lt "$end" ] || fail "the VMs do not both run on this host (no TAPs $ta and $tv after ${TAP_WAIT}s)"
    sleep 2
  done
  # The capture must start before the first attack (ATTACK_DELAY after the
  # attacker's legitimate ping): an attack already sent would not be seen.
  if grep -a -q 'VRTG-ATTACK sent' "$(serial_file "$ua")" 2>/dev/null; then
    fail "the attacks ran before the capture started (raise ATTACK_DELAY, run check right after workload)"
  fi
  # Capture on the victim's TAP (what the bridge forwards to the victim)
  # while the attacks run.
  timeout "$((ATTACK_WAIT + ATTACK_DELAY + 120))" tcpdump -n -e -i "$tv" -w "$OUT/victim.pcap" 2>"$OUT/tcpdump.err" &
  cap=$!
  sleep 2
  kill -0 "$cap" 2>/dev/null || fail "the capture on $tv did not start (see tcpdump.err)"
  wait_marker "$ua" "VRTG-ATTACK done" "$((ATTACK_WAIT + ATTACK_DELAY + 60))" 2 >/dev/null || fail "the attacker never finished its attacks"
  sleep 2; kill "$cap" 2>/dev/null || true; wait "$cap" 2>/dev/null || true
  grep -a 'VRTG-ATTACK' "$(serial_file "$ua")" > "$OUT/attacker-console.txt" || true
  grep -q 'VRTG-ATTACK legit ok' "$OUT/attacker-console.txt" || fail "the attacker's legitimate ping to the victim failed"
  counters "$ta" > "$OUT/attacker-counters.txt"
  "$NFT" list chain netdev vrtg "a_${ta}_ff" > "$OUT/attacker-ff-chain.txt"
  "$NFT" list table netdev vrtg > "$OUT/table.txt"
  "$NFT" -j list table netdev vrtg > "$OUT/table.json"
  bridge fdb show br "$BR" > "$OUT/fdb.txt"
  rc=0
  # The entry is IPv4-only Strict: every IPv6 frame the earlier rules leave
  # (a global or link-local source, a neighbour advertisement) is dropped by
  # ip6-other; na-target-own exists only on a NIC with an IPv6 address.
  for tag in mac arp-sha arp-spa tagged dhcp4-server ra-redirect ip4-other ip6-other frag-first other-ethertypes; do
    n=$(awk -v t="$tag" '$1 == t { print $2 }' "$OUT/attacker-counters.txt")
    if [ "${n:-0}" -gt 0 ]; then log "attack dropped by rule $tag ($n frames)"; else log "FAIL: rule $tag counted nothing"; rc=1; fi
  done
  spoof_mac=$(grep -a -o 'spoof_mac=[0-9a-f:]*' "$OUT/attacker-console.txt" | head -n1 | cut -d= -f2)
  if [ -n "$spoof_mac" ] && grep -qi "$spoof_mac" "$OUT/fdb.txt"; then log "FAIL: the spoofed MAC $spoof_mac was learned by the bridge"; rc=1; fi
  # What the victim's TAP must never carry from the attacker: the spoofed
  # MAC or address, an ARP reply giving the gateway's address the
  # attacker's MAC, a DHCP server reply, a router advertisement, the
  # spoofed IPv6 source or NA target (global or link-local), tagged frames,
  # LLDP.
  own_mac=$(grep -a -o 'self mac=[0-9a-f:]*' "$OUT/attacker-console.txt" | head -n1 | cut -d= -f2)
  tcpdump -n -e -r "$OUT/victim.pcap" > "$OUT/victim-capture.txt" 2>/dev/null || true
  if grep -E "${spoof_mac:-NONE}|$SPOOF_ADDR|Reply $GATEWAY_ADDR is-at ${own_mac:-NONE}|BOOTP/DHCP, Reply|router advertisement|2001:db8::99|tgt is 2001:db8::1|tgt is fe80::1,|802\.1Q|802\.1ad|vlan [0-9]|LLDP" "$OUT/victim-capture.txt" > "$OUT/victim-leaks.txt"; then
    log "FAIL: spoofed frames reached the victim (see victim-leaks.txt)"; rc=1
  fi
  [ "$rc" = 0 ] || fail "anti-spoofing check failed"
  log "check passed: every attack dropped at the attacker's TAP, nothing reached the victim, legitimate traffic passed" ;;

drift)
  ua=$(vm_uid "$ATTACKER"); ta=$(tap_name "$ua")
  "$NFT" list chain netdev vrtg "a_$ta" > "$OUT/drift-before.txt"
  "$NFT" delete chain netdev vrtg "a_$ta"
  t0=$(date +%s)
  until "$NFT" list chain netdev vrtg "a_$ta" > "$OUT/drift-after.txt" 2>/dev/null || ! ip link show "$ta" | grep -q ',UP'; do
    [ $(($(date +%s) - t0)) -lt "$REPAIR_WAIT" ] || fail "the TAP stayed up without its filter for ${REPAIR_WAIT}s"
    sleep 1
  done
  log "drift repaired after $(($(date +%s) - t0))s ($(ip -br link show "$ta" | awk '{print $2}'))" ;;

restart-agent)
  ua=$(vm_uid "$ATTACKER"); ta=$(tap_name "$ua")
  "$NFT" list set netdev vrtg "a_${ta}_v4" > "$OUT/restart-before.txt"
  systemctl restart vrtg-helper-net.service "$AGENT_UNIT"
  sleep 20
  "$NFT" list set netdev vrtg "a_${ta}_v4" > "$OUT/restart-after.txt"
  diff <(grep elements "$OUT/restart-before.txt") <(grep elements "$OUT/restart-after.txt") || fail "the allow-set changed across a restart"
  ip link show "$ta" | grep -q ',UP' || fail "the running VM's TAP is down after a restart"
  log "restart kept the allow-set and the TAP up" ;;

flush-restart)
  ua=$(vm_uid "$ATTACKER"); ta=$(tap_name "$ua")
  ip link show "$ta" | grep -q ',UP' || fail "the attacker's TAP is not up"
  ip -d link show "$ta" | grep -q 'alias .*|f=strict' || fail "the attacker's TAP carries no filter mark"
  # The socket too: with only the service stopped, the agent's next call
  # through the socket would start the helper again before the table is
  # deleted (that is drift, not a restart without the table).
  systemctl stop vrtg-helper-net.socket vrtg-helper-net.service
  # What nft flush ruleset (a firewall service loading /etc/nftables.conf at
  # a combined restart) does to the helper's table; the host's other tables
  # are left alone.
  "$NFT" delete table netdev vrtg
  date -u +%FT%T.%3NZ > "$OUT/flush-table-deleted.txt"
  systemctl start vrtg-helper-net.socket vrtg-helper-net.service
  t0=$(date +%s)
  ip -br link show "$ta" > "$OUT/flush-at-start.txt"
  # The Host's anti-spoofing capability labels while the TAP waits (the
  # helper filters again; the label is withdrawn only while it does not).
  # (Host.status.reportedLabels, from the agent's signed report.)
  $K -n "$PROVIDER_NS" get host "${HOST_PIN:?HOST_PIN}" -o jsonpath='{.status.reportedLabels}' > "$OUT/flush-host-labels.txt" || true
  # From the helper's start on, the TAP is never up without its chain.
  until "$NFT" list chain netdev vrtg "a_$ta" > /dev/null 2>&1 && ip link show "$ta" | grep -q ',UP'; do
    if ip link show "$ta" | grep -q ',UP' && ! "$NFT" list chain netdev vrtg "a_$ta" > /dev/null 2>&1; then
      fail "the TAP is up without its filter after the helper restarted without its table"
    fi
    [ $(($(date +%s) - t0)) -lt "$FLUSH_WAIT" ] || fail "the TAP was not activated again within ${FLUSH_WAIT}s"
    sleep 1
  done
  "$NFT" list chain netdev vrtg "a_$ta" > "$OUT/flush-after.txt"
  log "after a restart without the table: the TAP was down until activated again with its filter after $(($(date +%s) - t0))s" ;;

orphan)
  ua=$(vm_uid "$ATTACKER"); ta=$(tap_name "$ua")
  uname -r > "$OUT/orphan-kernel.txt"
  ip link delete "$ta"
  sleep "$REPAIR_WAIT"
  "$NFT" -j list table netdev vrtg > "$OUT/orphan-table.json"
  # Some nft versions (1.0.9) leave a netdev base chain's device out of the
  # JSON listing; the text listing always names it.
  "$NFT" list table netdev vrtg > "$OUT/orphan-table.txt"
  python3 -I -c '
import json, re, subprocess, sys
tap = sys.argv[2]
text = open(sys.argv[3]).read()
bad = []
for o in json.load(open(sys.argv[1]))["nftables"]:
    c = o.get("chain")
    if not c or "hook" not in c:
        continue
    dev = c.get("dev")
    dev = dev[0] if isinstance(dev, list) else dev
    if not dev:
        m = re.search(r"\tchain " + re.escape(c["name"]) + r" \{\n\t\ttype \S+ hook \S+ device \"([^\"]+)\"", text)
        if not m:
            bad.append(c["name"] + ": no device in either listing")
            continue
        dev = m.group(1)
    if subprocess.run(["ip", "link", "show", "dev", dev], capture_output=True).returncode != 0:
        bad.append(c["name"] + " on missing device " + dev)
for o in json.load(open(sys.argv[1]))["nftables"]:
    r = o.get("rule")
    if r and r.get("chain") == "a_" + tap and r.get("comment", "").startswith("vrtg1 ") and " active " in r["comment"]:
        bad.append("the deleted TAP'"'"'s active filter is still installed")
if bad:
    print("\n".join(bad))
    sys.exit(1)
' "$OUT/orphan-table.json" "$ta" "$OUT/orphan-table.txt" > "$OUT/orphan-findings.txt" || fail "orphan chains (see orphan-findings.txt)"
  log "no chain on a deleted device after $REPAIR_WAIT s (kernel $(cat "$OUT/orphan-kernel.txt"))" ;;

narrow)
  ua=$(vm_uid "$ATTACKER")
  claim() {
    $K get networkaddressclaims -l "network.virtrigaud.io/owner-uid=$ua" -o json | python3 -I -c '
import json, sys
addr = sys.argv[1]
for c in json.load(sys.stdin)["items"]:
    if c["spec"].get("address") == addr:
        s = c.get("status", {})
        print(s.get("phase", "Reserved"), s.get("holdReason", ""))
' "$ATTACKER_ADDR"
  }
  $K -n "$TENANT_NS" patch vm "$ATTACKER" --type json -p '[{"op":"remove","path":"/spec/networks/0/ipAddress"},{"op":"remove","path":"/spec/networks/0/prefix"}]'
  end=$(($(date +%s) + 120))
  until [ "$(claim)" = "Releasing StillAuthorised" ]; do
    [ "$(date +%s)" -lt "$end" ] || fail "the removed address's claim is not Releasing/StillAuthorised: '$(claim)'"
    sleep 3
  done
  log "removed address held (Releasing, StillAuthorised) while the VM runs"
  $K -n "$TENANT_NS" patch vm "$ATTACKER" --type merge -p '{"spec":{"powerState":"Off"}}'
  end=$(($(date +%s) + 300))
  until [ -z "$(claim)" ]; do
    [ "$(date +%s)" -lt "$end" ] || fail "the removed address's claim was not released after the VM stopped: '$(claim)'"
    sleep 5
  done
  log "removed address released after the VM stopped (P2)" ;;

teardown)
  $K -n "$TENANT_NS" delete vm "$ATTACKER" "$VICTIM" --ignore-not-found --wait=true
  $K -n "$TENANT_NS" delete vmnetworkattachment "$ATTACHMENT" --ignore-not-found
  log "teardown done (remove the entry $ENTRY from the HostPool by hand)" ;;

*) fail "unknown step $what" ;;
esac
