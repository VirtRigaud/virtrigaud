# Anti-spoofing lab check (development builds only)

Checks that a host's net helper enforces `Strict` anti-spoofing on Cloud
Hypervisor VM NICs with nftables (see
[docs/network-catalogue.md](../../../docs/network-catalogue.md#what-the-host-enforces)),
with two VMs on one host: an attacker whose guest sends spoofed frames, and a
victim. Nothing here runs in CI; run it **as root inside a disposable test
VM only** (it edits `helper.json`, restarts units, and deletes a chain in the
helper's own table `netdev vrtg`).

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
./antispoof.sh narrow                        # removed address: held while running, released once stopped
./antispoof.sh teardown
```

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
| Router advertisement | `ra-redirect` | the victim sees none |
| Neighbour advertisement for a foreign global target | `na-target` | |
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
- **narrow**: removing the attacker's address from its spec while it runs
  leaves its claim `Releasing` with hold reason `StillAuthorised` (the host
  still enforces it in the running NIC's allow-set, which is never narrowed
  in place); powering the VM off releases it (the host signs the NIC is not
  active: proof P2).

What the check does **not** show (by design, see the doc): isolation between
two VMs of one segment beyond the source checks (the attacker can still send
from its own address to the victim), and link-local IPv6 binding (a
link-local source is accepted from any VM).
