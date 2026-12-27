#!/usr/bin/env bash
# The first VM NIC through VirtRigaud (development builds only): a Linux
# bridge made INSIDE THE DISPOSABLE TEST VM, the net host helper, one
# VirtualMachine with one network, and the checks of its TAP and its guest.
#
#   network.sh setup             make the lab bridge (a host address, and no
#                                uplink unless UPLINK names one), enable the
#                                net helper and the agent's network section,
#                                restart the agent
#   network.sh bridge            the lab bridge and its uplink only (again
#                                after a reboot; idempotent)
#   network.sh workload [VM]
#                                the VirtualMachine of the check: one network,
#                                a static guest address on the lab bridge;
#                                HOST_PIN=<Host> pins it to that Host,
#                                POLICY_REF=<VMPlacementPolicy> references
#                                that policy instead (it must exist),
#                                PEER_ADDR=<addr> makes the guest ping that
#                                address and write VRTG-PING ok|fail to its
#                                serial console
#   network.sh check-peer [VM]   on the VM's host: wait for the guest's
#                                VRTG-PING line and fail unless it is ok
#   network.sh check [VM]        the TAP (name, stamp, root tun owner, master, up,
#                                host MAC; with VLAN: exactly an access port of
#                                VLAN; with MTU: the MTU), the VMM (holds a tun
#                                queue, no capability, no network namespace of
#                                its own), the guest's MAC on the bridge and a
#                                ping (with MTU: a full-size unfragmented one)
#   network.sh check-isolation [VM]
#                                with VLAN: a host probe on OTHER_VLAN of the
#                                same bridge must NOT reach the guest, and the
#                                host address on VLAN must
#   network.sh stop [VM]         power the VM off: its TAP must be down
#   network.sh start [VM]        power it on again: its TAP must be up
#   network.sh restart-agent [VM]
#                                restart the agent: the running VM's TAP stays
#                                up and is adopted (the reconcile log line)
#   network.sh delete [VM]       delete the VM: its TAP must be gone
#   network.sh teardown          remove the lab bridge (and the probe)
#
# VLAN mode (VLAN=<1-4094>, optional MTU=<1280-9216>): the lab bridge filters
# VLANs (802.1Q), its own port and the uplink carry VLAN (the bridge's port
# untagged, the uplink tagged), VLAN 1 is removed from both, the helper
# allows VLAN on the bridge (network.accessVLANs) and the agent puts every
# VM NIC on it (cloudHypervisor.network.accessVLAN, .mtu). With MTU the
# bridge and the uplink get that MTU, and the workload's guest sets it on its
# interface (nothing else tells the guest: the VMM is given no MTU).
#
# Every step writes its evidence to OUT (default /root/ev-net). It runs after
# host-runtime.sh, enrol-online.sh, components.sh and register-pool.sh.
#
# Several hosts on one L2 segment (one test VM per host, joined by a data
# link): run setup on each host with UPLINK=<data NIC> (enslaved to the
# bridge, no address of its own) and a distinct HOST_ADDR, and give each
# guest a distinct GUEST_ADDR. H names this host's agent instance.
# LAB_KUBECONFIG names the kubeconfig (default the cluster node's own).
#
# BUNDLE=yes: the host was installed from a host bundle
# (packaging/host-bundle/README). The packaged net helper units, helper and
# agent are used as they are (../enrolment/host-names.sh); nothing is
# installed over them.
#
# Run as root INSIDE A DISPOSABLE TEST VM only: it creates a bridge and an
# address, changes helper.json and storage.json, and restarts units. It
# never touches an interface it did not create other than reading it.
set -euo pipefail

what=${1:?setup|bridge|workload|check|check-isolation|check-peer|stop|start|restart-agent|delete|teardown}
H=${H:-h1}
LAB=${LAB:-/root/lab}
PKG=${PKG:-$LAB/repo/packaging/systemd}
OUT=${OUT:-/root/ev-net}
PROVIDER_NS=${PROVIDER_NS:-infra}
PROVIDER_NAME=${PROVIDER_NAME:-ch}
BR=${BR:-vrtgbr0}
PHYSNET=${PHYSNET:-dev}
HOST_ADDR=${HOST_ADDR:-10.77.0.1/24}
GUEST_ADDR=${GUEST_ADDR:-10.77.0.10}
# IMAGE is the VMImage of the workload (default noble-raw; lab-net is the
# lab image built for this test by VARIANT=net lab-image.sh).
IMAGE=${IMAGE:-noble-raw}
# UPLINK: an interface enslaved to the bridge at setup (default none).
UPLINK=${UPLINK:-}
HOST_PIN=${HOST_PIN:-}
POLICY_REF=${POLICY_REF:-}
PEER_ADDR=${PEER_ADDR:-}
# PING_WAIT: how long the guest tries to reach PEER_ADDR (seconds).
PING_WAIT=${PING_WAIT:-600}
# VLAN: the access VLAN of every VM NIC (default none: an untagged bridge
# without VLAN filtering). MTU: the physical network's MTU (default none:
# the bridge's own). OTHER_VLAN: the probe VLAN of check-isolation.
VLAN=${VLAN:-}
MTU=${MTU:-}
OTHER_VLAN=${OTHER_VLAN:-$(( ${VLAN:-1} == 4094 ? 4093 : ${VLAN:-1} + 1 ))}
PROBE_ADDR=${PROBE_ADDR:-10.77.0.2/24}
# The workload's NIC goes through a HostPool catalogue entry (ENTRY, an
# untagged or VLAN access entry with anti-spoofing None on PHYSNET) and a
# VMNetworkAttachment (ATTACHMENT): the agent requires a network authorisation
# by default, and only a catalogue entry yields one. LEGACY_NET=1 is the
# explicit alternative for a pool with no catalogue: setup then writes
# "networkAuthorization": "legacy" and the workload names the physical network.
LEGACY_NET=${LEGACY_NET:-0}
ENTRY=${ENTRY:-ch-net-entry}
ATTACHMENT=${ATTACHMENT:-ch-net-att}
HOSTPOOL=${HOSTPOOL:-}
K="kubectl --kubeconfig ${LAB_KUBECONFIG:-/etc/rancher/k3s/k3s.yaml}"
# shellcheck source=lab-lib.sh
. "$(cd "$(dirname "$0")" && pwd)/lab-lib.sh"
BUNDLE=${BUNDLE:-no}
# shellcheck source=../enrolment/host-names.sh
. "$(cd "$(dirname "$0")/../enrolment" && pwd)/host-names.sh"
# The workload step runs where the cluster is: it needs no host unit, and H may
# then name no host (mh-ctl.sh vm).
AG=
[ "$what" = workload ] || host_names "$H"
STATE=$AG/cloudhypervisor-executor
mkdir -p "$OUT"
log() { printf '%s %s\n' "$(date -u +%FT%TZ)" "$*" | tee -a "$OUT/network.log"; }
fail() { log "FAIL: $*"; exit 1; }

vm_uid() { $K -n "$PROVIDER_NS" get vm "${1:-ch-net}" -o jsonpath='{.metadata.uid}'; }

# tap_name and guest_mac recompute the agent's derivations
# (internal/agent/netlife): "vr" + 13 base32 characters of sha256(uid/net0),
# and 02: + 5 bytes of sha256("virtrigaud-mac/1\0" uid "\0" net0).
tap_name() { printf 'vr%s' "$(printf '%s/net0' "$1" | sha256sum | cut -c1-64 | xxd -r -p | base32 -w0 | tr 'A-Z' 'a-z' | cut -c1-13)"; }
guest_mac() {
  local h
  h=$(printf 'virtrigaud-mac/1\0%s\0net0' "$1" | sha256sum | cut -c1-10)
  printf '02:%s:%s:%s:%s:%s' "${h:0:2}" "${h:2:2}" "${h:4:2}" "${h:6:2}" "${h:8:2}"
}

# json_set FILE PYTHON-EXPRESSION: edits a JSON file in place (root-owned,
# 0644) with python3 in isolated mode.
json_set() {
  python3 -I -c '
import json, sys
p = sys.argv[1]
c = json.load(open(p))
exec(sys.argv[2])
open(p, "w").write(json.dumps(c, indent=2) + "\n")
' "$1" "$2"
}

# catalogue_net makes the catalogue entry of the workload's network in the
# Provider's HostPool and the attachment that names it (idempotent). The
# entry's segment and MTU are the ones of the physical network the agent
# was set up with (VLAN, MTU).
catalogue_net() {
  local pool=$HOSTPOOL
  [ -n "$pool" ] || pool=$($K -n "$PROVIDER_NS" get hostpool -o jsonpath='{.items[0].metadata.name}')
  [ -n "$pool" ] || fail "no HostPool in $PROVIDER_NS (set HOSTPOOL)"
  $K -n "$PROVIDER_NS" get hostpool "$pool" -o json | python3 -I -c '
import json, sys
p = json.load(sys.stdin)
entry, physnet, vlan, mtu = sys.argv[1], sys.argv[2], sys.argv[3], int(sys.argv[4])
nets = [n for n in p["spec"].get("networks", []) if n.get("name") != entry]
seg = {"mode": "Access", "vlanID": int(vlan)} if vlan else {"mode": "Untagged"}
nets.append({"name": entry, "physicalNetwork": physnet, "segmentation": seg, "mtu": mtu, "antiSpoof": "None"})
print(json.dumps({"spec": {"networks": nets}}))
' "$ENTRY" "$PHYSNET" "$VLAN" "${MTU:-1500}" > "$OUT/catalogue-patch.json"
  $K -n "$PROVIDER_NS" patch hostpool "$pool" --type merge --patch-file "$OUT/catalogue-patch.json"
  $K apply -f - <<EOF
apiVersion: infra.virtrigaud.io/v1beta1
kind: VMNetworkAttachment
metadata: {name: $ATTACHMENT, namespace: $PROVIDER_NS}
spec:
  network:
    cloudHypervisor: {catalogEntry: $ENTRY}
EOF
  log "catalogue entry $ENTRY in $pool (physical network $PHYSNET${VLAN:+, access VLAN $VLAN}), attachment $PROVIDER_NS/$ATTACHMENT"
}

make_bridge() {
  # The lab bridge: no uplink, one host address, made here only.
  if ! ip link show "$BR" >/dev/null 2>&1; then
    # STP off, no IPv6 router advertisements accepted from a guest, no
    # uplink. The host address is the lab's ping target only: nothing else
    # may listen on it.
    if [ -n "$VLAN" ]; then
      ip link add "$BR" type bridge stp_state 0 vlan_filtering 1 vlan_protocol 802.1Q
      # The bridge's own port (the host address) is an access port of VLAN.
      bridge vlan add dev "$BR" vid "$VLAN" pvid untagged self
      bridge vlan del dev "$BR" vid 1 self
    else
      ip link add "$BR" type bridge stp_state 0
    fi
    [ -z "$MTU" ] || ip link set "$BR" mtu "$MTU"
    sysctl -qw "net.ipv6.conf.$BR.accept_ra=0" 2>/dev/null || true
    ip addr add "$HOST_ADDR" dev "$BR"
    ip link set "$BR" up
    log "bridge $BR made with $HOST_ADDR${VLAN:+, VLAN filtering, access VLAN $VLAN}${MTU:+, MTU $MTU}"
  fi
  [ "$(cat "/sys/class/net/$BR/bridge/bridge_id" 2>/dev/null | wc -c)" -gt 0 ] || fail "$BR is not a bridge"
  if [ -n "$UPLINK" ]; then
    ip link show "$UPLINK" >/dev/null 2>&1 || fail "no interface $UPLINK"
    [ -z "$(ip -o addr show dev "$UPLINK" scope global)" ] || fail "$UPLINK has an address; an uplink must have none"
    # If systemd-networkd manages the uplink, keep it in the bridge across a
    # reconfiguration (KeepMaster=, systemd 250 and later).
    nf=$(networkctl status "$UPLINK" 2>/dev/null | sed -n 's/^ *Network File: //p') || nf=
    if [ -n "$nf" ] && [ "$nf" != n/a ]; then
      install -d -m 0755 "/etc/systemd/network/$(basename "$nf").d"
      printf '[Network]\nKeepMaster=yes\n' > "/etc/systemd/network/$(basename "$nf").d/vrtg-uplink.conf"
      networkctl reload
    fi
    [ -z "$MTU" ] || ip link set "$UPLINK" mtu "$MTU"
    ip link set "$UPLINK" master "$BR"
    if [ -n "$VLAN" ]; then
      # The uplink carries VLAN tagged (the peer host does the same), and
      # no untagged VLAN 1.
      bridge vlan add dev "$UPLINK" vid "$VLAN"
      bridge vlan del dev "$UPLINK" vid 1
    fi
    ip link set "$UPLINK" up
    [ "$(basename "$(readlink "/sys/class/net/$UPLINK/master")")" = "$BR" ] || fail "$UPLINK is not in $BR"
    log "uplink $UPLINK enslaved to $BR${VLAN:+, carrying VLAN $VLAN tagged}"
  fi
}

case "$what" in
bridge)
  # The bridge and its uplink only (a power-cycled host: mh-host.sh restore).
  make_bridge ;;

setup)
  [ -f /etc/virtrigaud/helper.json ] && [ -f /etc/virtrigaud/storage.json ] || fail "run host-runtime.sh first"
  make_bridge
  # No udev MAC policy for the agent's TAPs: the helper sets their address.
  install -d -m 0755 /etc/systemd/network
  cat > /etc/systemd/network/10-vrtg-tap.link <<EOF
[Match]
OriginalName=vr*
[Link]
MACAddressPolicy=none
EOF
  json_set /etc/virtrigaud/helper.json 'c["network"] = {"bridges": ["'"$BR"'"]}'
  json_set /etc/virtrigaud/storage.json 'c["cloudHypervisor"]["network"] = {"physnet": "'"$PHYSNET"'", "bridge": "'"$BR"'"}'
  if [ -n "$VLAN" ]; then
    json_set /etc/virtrigaud/helper.json 'c["network"]["accessVLANs"] = {"'"$BR"'": ['"$VLAN"']}'
    json_set /etc/virtrigaud/storage.json 'c["cloudHypervisor"]["network"]["accessVLAN"] = '"$VLAN"
  fi
  [ -z "$MTU" ] || json_set /etc/virtrigaud/storage.json 'c["cloudHypervisor"]["network"]["mtu"] = '"$MTU"
  # The agent requires a network authorisation by default; the explicit
  # legacy mode is for a pool with no catalogue only.
  if [ "$LEGACY_NET" = 1 ]; then
    json_set /etc/virtrigaud/storage.json 'c["cloudHypervisor"]["networkAuthorization"] = "legacy"'
  else
    json_set /etc/virtrigaud/storage.json 'c["cloudHypervisor"].pop("networkAuthorization", None)'
  fi
  [ "$BUNDLE" = yes ] || for f in vrtg-helper-net.socket vrtg-helper-net.service; do install -m 0644 "$PKG/$f" "/etc/systemd/system/$f"; done
  # Install only a helper that differs, and then re-run components.sh (it
  # declares the new digest and pins it again).
  if [ "$BUNDLE" != yes ] && ! cmp -s "$LAB/bin/vrtg-helper" /usr/lib/virtrigaud/vrtg-helper; then
    install -m 0755 -o root -g root "$LAB/bin/vrtg-helper" /usr/lib/virtrigaud/vrtg-helper
    log "helper installed; run components.sh $H again before the workload"
  fi
  systemctl daemon-reload
  # Every helper reads helper.json at start and reports its digest: restart
  # them all, then the agent, which identifies the net role.
  systemctl restart vrtg-helper-scope.service vrtg-helper-vmm.service vrtg-helper-fs.service 2>/dev/null || true
  systemctl enable --now vrtg-helper-net.socket
  since="@$(date +%s)"
  systemctl restart "$AGENT_UNIT.service"
  # The agent attaches the network once its storage is up (about a minute
  # in a nested lab).
  for _ in $(seq 1 90); do
    journalctl -u "$AGENT_UNIT.service" --since "$since" -o cat --no-pager | grep -q 'VM network attached' && break
    sleep 2
  done
  journalctl -u "$AGENT_UNIT.service" --since "$since" -o cat --no-pager | grep -E 'VM network' | tee "$OUT/setup-agent.txt" || true
  grep -q 'VM network attached' "$OUT/setup-agent.txt" || fail "the agent did not attach the VM network"
  ip -d link show "$BR" > "$OUT/setup-bridge.txt"
  bridge link show >> "$OUT/setup-bridge.txt"
  log "setup done" ;;

workload)
  VM=${2:-ch-net}
  # The class and the image are workload.sh's (run it first; its own VM may
  # be deleted before this one is made).
  $K -n "$PROVIDER_NS" get vmclass ch-small >/dev/null && $K -n "$PROVIDER_NS" get vmimage "$IMAGE" >/dev/null ||
    fail "run workload.sh first: the VMClass ch-small and the VMImage $IMAGE are missing"
  if [ -n "$POLICY_REF" ]; then
    [ -z "$HOST_PIN" ] || fail "HOST_PIN and POLICY_REF are exclusive"
    $K -n "$PROVIDER_NS" get vmplacementpolicy "$POLICY_REF" >/dev/null || fail "no VMPlacementPolicy $POLICY_REF"
    pin="  placementRef: {name: $POLICY_REF}"
  else
    pin=$(pin_ref "$HOST_PIN") || fail "cannot pin the workload to $HOST_PIN"
  fi
  peer=
  if [ -n "$PEER_ADDR" ]; then
    # The guest pings the peer until it answers or PING_WAIT passes, then
    # writes one VRTG-PING line to its serial console (read by check-peer).
    peer="        write_files:
          - path: /usr/local/sbin/vrtg-ping-peer
            permissions: '0755'
            content: |
              #!/bin/sh
              t0=\$(cut -d. -f1 /proc/uptime); end=\$((t0 + $PING_WAIT))
              while [ \$(cut -d. -f1 /proc/uptime) -lt \$end ]; do
                if ping -c1 -W1 $PEER_ADDR >/dev/null 2>&1; then
                  r=\$(ping -c3 -W1 $PEER_ADDR | tail -n1)
                  echo \"VRTG-PING ok vm=$VM self=$GUEST_ADDR peer=$PEER_ADDR uptime=\$(cut -d' ' -f1 /proc/uptime) \$r\" > /dev/ttyS0
                  exit 0
                fi
                sleep 1
              done
              echo \"VRTG-PING fail vm=$VM self=$GUEST_ADDR peer=$PEER_ADDR after=${PING_WAIT}s\" > /dev/ttyS0
        runcmd:
          - [sh, -c, 'nohup /usr/local/sbin/vrtg-ping-peer >/dev/null 2>&1 &']"
  fi
  # With MTU the guest sets it on its interface: the VMM is given no MTU,
  # so the virtio-net device advertises none.
  guest_mtu=
  [ -z "$MTU" ] || guest_mtu="ip link set \"\$i\" mtu $MTU; "
  if [ "$LEGACY_NET" = 1 ]; then
    netspec="    - name: '$PHYSNET'"
  else
    catalogue_net
    netspec="    - name: net0
      networkRef: {name: $ATTACHMENT}"
  fi
  $K apply -f - <<EOF
apiVersion: infra.virtrigaud.io/v1beta1
kind: VirtualMachine
metadata: {name: $VM, namespace: $PROVIDER_NS}
spec:
  providerRef: {name: $PROVIDER_NAME}
  classRef: {name: ch-small}
  imageRef: {name: $IMAGE}
  powerState: "On"
$pin
  networks:
$netspec
  userData:
    cloudInit:
      inline: |
        #cloud-config
        bootcmd:
          - [sh, -c, 'i=\$(ls /sys/class/net | grep -v "^lo\$" | head -n1); ${guest_mtu}ip link set "\$i" up; ip addr add $GUEST_ADDR/24 dev "\$i"; echo "VRTG-CH-NET iface=\$i mac=\$(cat /sys/class/net/\$i/address) mtu=\$(cat /sys/class/net/\$i/mtu) addr=$GUEST_ADDR" > /dev/ttyS0']
$peer
EOF
  log "VirtualMachine $PROVIDER_NS/$VM created with one network${HOST_PIN:+, pinned to $HOST_PIN}${POLICY_REF:+, policy $POLICY_REF}${PEER_ADDR:+, pinging $PEER_ADDR}" ;;

check-peer)
  VM=${2:-ch-net}
  uid=$(vm_uid "$VM"); [ -n "$uid" ] || fail "no VirtualMachine $VM"
  [ -d "${RT:-/run/virtrigaud-agent/ch}/$uid" ] || fail "VM $VM ($uid) does not run on this host"
  line=$(wait_marker "$uid" "VRTG-PING " "$((PING_WAIT + 300))" 2) || fail "no VRTG-PING line from $VM"
  grep -a -E 'VRTG-(CH-NET|PING)' "$(serial_file "$uid")" > "$OUT/check-peer-$VM.txt" || true
  log "$VM: $line"
  case "$line" in *"VRTG-PING ok "*) log "check-peer passed: $VM reached its peer" ;; *) fail "$VM did not reach its peer" ;; esac ;;

check)
  VM=${2:-ch-net}
  uid=$(vm_uid "$VM"); [ -n "$uid" ] || fail "no VirtualMachine $VM"
  tap=$(tap_name "$uid"); mac=$(guest_mac "$uid")
  f=$OUT/check-$(date -u +%H%M%S).txt
  {
    echo "== VM $VM uid $uid tap $tap guest MAC $mac"
    ip -d link show "$tap"
    echo "alias: $(cat "/sys/class/net/$tap/ifalias")"
    echo "owner: $(cat "/sys/class/net/$tap/owner")"
    echo "group: $(cat "/sys/class/net/$tap/group")"
    echo "tun_flags: $(cat "/sys/class/net/$tap/tun_flags")"
    echo "master: $(basename "$(readlink "/sys/class/net/$tap/master")")"
    echo "operstate: $(cat "/sys/class/net/$tap/operstate")"
    echo "address: $(cat "/sys/class/net/$tap/address")"
    bridge link show dev "$tap"
    echo "vlans:"; bridge -d vlan show dev "$tap"
    echo "mtu: $(cat "/sys/class/net/$tap/mtu") bridge-mtu: $(cat "/sys/class/net/$BR/mtu")"
    bridge fdb show br "$BR" | grep -i "$mac" || true
    ip neigh show dev "$BR"
    pid=$(pgrep -x cloud-hyperviso | head -n1)
    grep -E '^(Uid|Gid|Groups|CapEff|CapPrm|CapBnd|NoNewPrivs|Seccomp|Seccomp_filters):' "/proc/$pid/status"
    echo "netns: $(readlink /proc/$pid/ns/net) (host: $(readlink /proc/1/ns/net))"
    echo "VMM processes: $(pgrep -x cloud-hyperviso | tr '\n' ' ')(checked pid $pid, $(ls "/proc/$pid/fd" | wc -l) descriptors)"
    # A queue is a descriptor whose fdinfo names the TAP (iff). Its path is
    # the opener's (the net helper's private /dev): once that helper
    # restarts, the link reads /net/tun, the queue is unchanged.
    echo "VMM tun queues:"
    for fd in /proc/$pid/fdinfo/*; do
      grep -qs "^iff:[[:space:]]*$tap\$" "$fd" && echo "queue fd ${fd##*/} -> $(readlink "/proc/$pid/fd/${fd##*/}") iff $tap"
    done
    echo "VM record:"; cat "$STATE/vms/$uid.json"; echo
  } > "$f" 2>&1
  cat "$f"
  vmmuid=$(awk '/^Uid:/ {print $2}' "/proc/$(pgrep -x cloud-hyperviso | head -n1)/status")
  grep -Eq "^alias: vrtg1:$uid:[0-9a-f]{32}:net0:$vmmuid:[0-9a-f]{32}\$" "$f" || fail "the TAP is not stamped for the VM and the VMM's uid $vmmuid"
  # The tun owner is root and there is no tun group: only CAP_NET_ADMIN
  # attaches a queue, never the VM's uid.
  grep -q "^owner: 0\$" "$f" || fail "the TAP's tun owner is not root"
  grep -q "^group: -1\$" "$f" || fail "the TAP has a tun group"
  grep -q "^master: $BR\$" "$f" || fail "the TAP is not on $BR"
  grep -q '^CapEff:	0000000000000000' "$f" || fail "the VMM holds a capability"
  grep -q "^queue fd .* iff $tap\$" "$f" || fail "the VMM holds no queue of $tap"
  [ "$(awk '/^address:/ {print $2}' "$f")" = "fe:${mac#02:}" ] || fail "the TAP's host MAC is not fe: and the guest MAC"
  if [ -n "$VLAN" ]; then
    # Exactly one bridge VLAN: VLAN, PVID, egress untagged (no VLAN 1).
    [ "$(bridge -j vlan show dev "$tap" | python3 -I -c '
import json, sys
v = [x for p in json.load(sys.stdin) for x in p.get("vlans", [])]
print(";".join(sorted("%d:%s" % (x["vlan"], ",".join(sorted(x.get("flags", [])))) for x in v)))')" = "$VLAN:Egress Untagged,PVID" ] ||
      fail "the TAP is not exactly an access port of VLAN $VLAN"
  fi
  if [ -n "$MTU" ]; then
    [ "$(cat "/sys/class/net/$tap/mtu")" = "$MTU" ] || fail "the TAP's MTU is not $MTU"
  fi
  [ "$(cat "/sys/class/net/$tap/mtu")" = "$(cat "/sys/class/net/$BR/mtu")" ] || fail "the TAP's MTU is not the bridge's"
  for _ in $(seq 1 90); do ping -c1 -W1 "$GUEST_ADDR" >/dev/null 2>&1 && break; sleep 2; done
  ping -c3 -W2 "$GUEST_ADDR" | tee -a "$f" || fail "the guest does not answer on $GUEST_ADDR"
  if [ -n "$MTU" ]; then
    # A full-size frame, not fragmented, both ways (the guest set its MTU).
    ping -c3 -W2 -M do -s $((MTU - 28)) "$GUEST_ADDR" | tee -a "$f" || fail "a $MTU-byte packet does not reach the guest unfragmented"
  fi
  ip neigh show "$GUEST_ADDR" dev "$BR" | tee -a "$f" | grep -qi "$mac" || fail "the guest answers with another MAC than $mac"
  log "check passed: $f" ;;

check-isolation)
  VM=${2:-ch-net}
  [ -n "$VLAN" ] || fail "check-isolation needs VLAN"
  [ "$OTHER_VLAN" != "$VLAN" ] || fail "OTHER_VLAN is VLAN"
  probe=vrtgprobe
  # A probe port of the same bridge on OTHER_VLAN, with an address of the
  # guest's subnet: only the VLAN separates it from the guest.
  if ! ip link show "$probe" >/dev/null 2>&1; then
    ip link add "$probe" type veth peer name "${probe}p"
    ip link set "${probe}p" master "$BR"
    bridge vlan add dev "${probe}p" vid "$OTHER_VLAN" pvid untagged
    bridge vlan del dev "${probe}p" vid 1
    ip link set "${probe}p" up
    ip addr add "$PROBE_ADDR" dev "$probe"
    ip link set "$probe" up
  fi
  f=$OUT/check-isolation-$(date -u +%H%M%S).txt
  bridge -d vlan show > "$f"
  if ping -c3 -W2 -I "$probe" "$GUEST_ADDR" >> "$f" 2>&1; then
    fail "the guest on VLAN $VLAN answers a probe on VLAN $OTHER_VLAN"
  fi
  ping -c3 -W2 "$GUEST_ADDR" >> "$f" 2>&1 || fail "the guest does not answer on VLAN $VLAN"
  ip link del "$probe"
  log "check-isolation passed: VLAN $OTHER_VLAN does not reach the guest on VLAN $VLAN ($f)" ;;

stop|start)
  VM=${2:-ch-net}
  state=Off; want=DOWN
  if [ "$what" = start ]; then state=On; want=UP; fi
  uid=$(vm_uid "$VM"); tap=$(tap_name "$uid")
  $K -n "$PROVIDER_NS" patch vm "$VM" --type merge -p "{\"spec\":{\"powerState\":\"$state\"}}"
  for _ in $(seq 1 60); do
    flags=$(ip -o link show "$tap" | sed -n 's/.*<\([^>]*\)>.*/\1/p')
    case ",$flags," in *,UP,*) got=UP ;; *) got=DOWN ;; esac
    [ "$got" = "$want" ] && break; sleep 2
  done
  ip -d link show "$tap" | tee "$OUT/$what-$(date -u +%H%M%S).txt"
  [ "$got" = "$want" ] || fail "the TAP of a VM powered $state is $got"
  log "$what: the TAP is $want" ;;

restart-agent)
  VM=${2:-ch-net}
  uid=$(vm_uid "$VM"); tap=$(tap_name "$uid")
  before=$(cat "/sys/class/net/$tap/ifindex")
  since="@$(date +%s)"
  systemctl restart "$AGENT_UNIT.service"
  # The reconcile runs once the agent is attested again (about 40 s here).
  for _ in $(seq 1 90); do
    journalctl -u "$AGENT_UNIT.service" --since "$since" -o cat --no-pager | grep -q 'VM network reconciled' && break
    sleep 2
  done
  journalctl -u "$AGENT_UNIT.service" --since "$since" -o cat --no-pager | grep -E 'VM network' | tee "$OUT/restart-agent.txt"
  grep -q '"adopted":1' "$OUT/restart-agent.txt" || grep -q 'adopted=1' "$OUT/restart-agent.txt" || fail "the TAP was not adopted"
  [ "$(cat "/sys/class/net/$tap/ifindex")" = "$before" ] || fail "the TAP was made again"
  if [ -n "$VLAN" ]; then
    bridge -d vlan show dev "$tap" | tee -a "$OUT/restart-agent.txt" | grep -Eq "^\S*\s+$VLAN PVID Egress Untagged" ||
      fail "the TAP is not an access port of VLAN $VLAN after the restart"
  fi
  ping -c3 -W2 "$GUEST_ADDR" >/dev/null || fail "the guest stopped answering across the agent restart"
  log "restart-agent: the TAP was adopted and the guest still answers" ;;

delete)
  VM=${2:-ch-net}
  uid=$(vm_uid "$VM"); tap=$(tap_name "$uid")
  $K -n "$PROVIDER_NS" delete vm "$VM" --wait=true --timeout=5m
  ! ip link show "$tap" >/dev/null 2>&1 || fail "the TAP $tap is left after the delete"
  ip -o link show | grep -E ': vr[a-z2-7]{13}[:@]' > "$OUT/delete-taps.txt" || true
  log "delete: the TAP is gone ($(wc -l < "$OUT/delete-taps.txt") agent TAPs left on the host)" ;;

teardown)
  if ip link show vrtgprobe >/dev/null 2>&1; then ip link del vrtgprobe; fi
  if ip link show "$BR" >/dev/null 2>&1; then ip link del "$BR"; fi
  log "teardown: bridge $BR removed" ;;

*) echo "unknown step $what" >&2; exit 2 ;;
esac
