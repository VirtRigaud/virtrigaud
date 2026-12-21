# Anti-spoofing lab check (development builds only)

Checks that a host's net helper enforces `Strict` anti-spoofing on Cloud
Hypervisor VM NICs with nftables (see
[docs/network-catalogue.md](../../../docs/network-catalogue.md#what-the-host-enforces)),
with two VMs on one host: an attacker whose guest sends spoofed frames, and a
victim. Nothing here runs in CI; run it **as root inside a disposable test
VM only** (it edits `helper.json`, restarts units, deletes a chain and the
helper's own table `netdev vrtg`, and deletes a TAP).

## Prerequisites

- The lab of [../ch-boot/README.md](../ch-boot/README.md) up to
  `network.sh setup` (the lab bridge `vrtgbr0`, the net helper, the agent's
  network section) and `workload.sh` (the `ch-small` class and the image).
- `nft` installed on the host (`/usr/sbin/nft`, root-owned), and `tcpdump`.
- The manager started with `--dev-network-claims` (and its claims admission
  policy installed), with a HostPool in the Provider's namespace.
- An image whose guest has `python3` and `ping` (the default `noble-raw`).

## Steps

```sh
cd /root/lab/repo/test/agent-lab/antispoof
HOST_PIN=<Host> ./antispoof.sh setup         # network.nft; Host reports antispoof-*
./antispoof.sh catalogue                     # Strict entry as-strict + attachment as-net
HOST_PIN=<Host> ./antispoof.sh workload      # as-victim 10.77.0.22, as-attacker 10.77.0.21
./antispoof.sh check                         # attacks dropped, nothing leaked, legit ok
./antispoof.sh drift                         # chain deleted by hand: repaired (or TAP down) within 45 s
./antispoof.sh restart-agent                 # allow-set and TAP state survive restarts
HOST_PIN=<Host> ./antispoof.sh flush-restart # helper restarted without its table: TAP down, then filtered again
./antispoof.sh narrow                        # removed address: held while running, released once stopped
./antispoof.sh orphan                        # TAP deleted by hand: no chain left on a missing device
./antispoof.sh teardown
```

Run `check` right after `workload`: the attacker waits `ATTACK_DELAY`
(180 s) after its legitimate ping before the first attack, and `check`
waits for both TAPs (`TAP_WAIT`, 600 s), starts the capture on the
victim's TAP and fails if an attack was already sent. `AGENT_UNIT`
(default `vrtg-agent-$H.service`) names the agent's unit.

Evidence goes to `OUT` (default `/root/ev-antispoof`): the attacker's
console lines, the per-rule counters of its TAP's chain, the table, the
bridge FDB, a capture on the victim's TAP.

## The attacks and what must happen

| Attempt (from the attacker's guest) | Rule whose counter must go up | Also checked |
|---|---|---|
| Frames with another source MAC | `mac` | the spoofed MAC is not in the bridge FDB |
| ARP reply with another sender MAC | `arp-sha` | |
| Gratuitous ARP claiming the gateway's address | `arp-spa` | the victim sees no such ARP |
| UDP from an address that is not the VM's | `ip4-other` | the victim's TAP sees nothing from it |
| DHCP offer (server port 67) | `dhcp4-server` | the victim sees no offer |
| 802.1Q and 802.1ad (Q-in-Q) tagged frames | `tagged` | |
| IPv6 from a global address that is not the VM's | `ip6-other` | |
| Neighbour advertisement claiming the gateway's link-local address (`fe80::1`) | `ip6-other` | the victim sees none |
| Router advertisement | `ra-redirect` | the victim sees none |
| Neighbour advertisement for a foreign global target | `ip6-other` (the entry is IPv4-only: no IPv6 passes; `na-target` exists only on a NIC with an IPv6 address) | |
| IPv6 first fragment with its layer 4 header missing | `frag-first` | |
| LLDP (another ethertype) | `other-ethertypes` | |
| An address alias added in the guest kernel, pinged from | `ip4-other` | |
| A ping from the VM's own address to the victim | (passes) | `VRTG-ATTACK legit ok` |

Then:

- **drift**: deleting the attacker's base chain (`nft delete chain netdev
  vrtg a_<tap>`) is repaired at the agent's next network report (every 30
  seconds): the chain is back, or the TAP is down. A TAP never stays up
  unfiltered longer than `REPAIR_WAIT`.
- **restart-agent**: restarting the net helper and the agent keeps the
  running VM's TAP up with the same allow-set.
- **flush-restart** (a helper restart that loses the table: a crash, an
  upgrade, or `nft flush ruleset` from `/etc/nftables.conf` at a combined
  restart): with the attacker running, stop the net helper, delete its table
  while it is stopped (`nft delete table netdev vrtg`: what a flush of the
  ruleset does to it, without wiping the host's other tables), and start
  it. The attacker's TAP carries the filter mark (`ip -d link show` shows
  its alias ending in `|f=strict`), so the restarted helper sets it down at
  its start, before it answers anything: from then on the TAP is never up
  without its chain. Within `FLUSH_WAIT` (45 s: the agent's next network
  report, every 30 s) the agent attaches and activates it again and the TAP
  is up with its filter. The Host's `antispoof-*` capability labels are
  recorded (`flush-host-labels.txt`); they are withdrawn only while the
  helper does not filter (its start check fails, or its table cannot be
  read), never while a filtered TAP is up without its filter.
- **narrow**: removing the attacker's address from its spec while it runs
  leaves its claim `Releasing` with hold reason `StillAuthorised` (the host
  still enforces it in the running NIC's allow-set, which is never narrowed
  in place); powering the VM off releases it (the host signs the NIC is not
  active: proof P2).

- **orphan** (after `narrow`; the attacker loses its NIC until it is
  recreated): delete the attacker's TAP by hand (`ip link delete`). Some
  kernels keep a netdev base chain after its device is deleted (and attach
  it again to a later device of the same name). Within `REPAIR_WAIT` no
  base chain of `netdev vrtg` may be on a device that does not exist, and
  the deleted TAP's active filter must be gone (the TAP the agent makes
  again starts deny-all). The kernel version is recorded
  (`orphan-kernel.txt`) with the table (`orphan-table.json`).

What the check does **not** show (by design, see the doc): isolation between
two VMs of one segment beyond the source checks (the attacker can still send
from its own address to the victim), and link-local IPv6 binding on a NIC
with an IPv6 address (there, a link-local source is accepted from any VM;
the entry here is IPv4-only, so its NICs send no IPv6 at all).
