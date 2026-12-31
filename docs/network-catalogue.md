# Network catalogue (Cloud Hypervisor, development builds)

> **Status: API, host report and resolution.** This page describes the
> network catalogue API (new optional fields on `HostPool`,
> `VMNetworkAttachment` and `VirtualMachine`, their CRD validation and the
> `vhostpool.kb.io` admission webhook), the labels the manager derives from
> each host's signed network report
> ([`Host.status.reportedLabels`](#hoststatusreportedlabels)), and how the
> manager [resolves and authorises](#resolution-namespace-grant-and-scheduling)
> a VM's NICs against the catalogue, schedules it and sends the
> authorisation to the host. With `--dev-network-claims`, each NIC's MAC and
> configured addresses are [claimed](network-address-claims.md) before
> anything is sent, and the authorisation carries them. A host whose net
> helper has a working `nft` [enforces](#what-the-host-enforces) `MACOnly`
> and `Strict` on each NIC; `None` provides no isolation. The VM's
> [per-NIC status](#virtualmachine-statusnetworks) shows the enforcement the
> host signed it reads back, and an attachment's
> [status](#vmnetworkattachment-status) whether its entry is usable. A VM may
> have up to ten NICs, each on its own entry (see
> [Several NICs](#several-nics-per-vm)), on the untagged segment or on an
> access VLAN (see [Access VLAN entries on the host](#access-vlan-entries-on-the-host)).
> The fields are additive: existing objects
> and the vSphere, libvirt and Proxmox Providers are unaffected.
>
> **Development builds only.** The fields are part of the v1beta1 API in every
> build and are validated in every build, but a release build never acts on
> them, and Cloud Hypervisor networking stays limited to development builds
> until anti-spoofing enforcement and address ownership have been
> demonstrated. The `cloudhypervisor` Provider type itself exists only in
> development builds (see
> [clustered-agent-provider-development.md](clustered-agent-provider-development.md)).
> Cloud Hypervisor networking will need Kubernetes 1.30 or later.

## Model

A **network catalogue entry** is an item of `HostPool.spec.networks` with
`physicalNetwork` set. It is the administrator's definition of one network:
the physical network the NICs attach to, the access VLAN (or the untagged
segment), the MTU, what the host enforces against spoofing, which static
addresses VMs may configure and which namespaces may use it.

A tenant picks an entry **by name** in a `VMNetworkAttachment`
(`spec.network.cloudHypervisor.catalogEntry`). No field a tenant writes holds a
bridge, a VLAN or a physical network. The VM's own static addresses go in
`VirtualMachine` `spec.networks[].addresses`.

The `HostPool` lives in the Provider's namespace, alongside its `Host`s, so
tenants cannot write it (see
[clustered-provider-inventory.md](clustered-provider-inventory.md#same-namespace-model-security)).

## `HostPool.spec.networks[]`

`spec.networks` holds at most 128 items. An item with only a `name` is
**descriptive**, as before: no controller reads it. An item with
`physicalNetwork` is a catalogue entry and must set all of `physicalNetwork`,
`segmentation`, `mtu` and `antiSpoof`.

| Field | Meaning |
|-------|---------|
| `name` | The entry's identifier, which tenants name in `catalogEntry`. A DNS label (lower-case letters, digits and `-`, at most 63 characters) on a catalogue entry; catalogue entry names are unique in `spec.networks`, including against descriptive items. |
| `physicalNetwork` | Opaque identifier of the physical network (`^[a-z0-9]([a-z0-9-]{0,30}[a-z0-9])?$`). Each host's agent will map it to a bridge in its own configuration. **Immutable.** |
| `segmentation.mode` | `Access` (the VM's TAP is an untagged access port of one VLAN) or `Untagged` (the bridge does not filter VLANs). Trunk ports are not supported. **Immutable.** |
| `segmentation.vlanID` | The access VLAN, 1 to 4094. Required for `Access`, forbidden for `Untagged`. **Immutable.** |
| `mtu` | The physical network's MTU for the entry, 1280 to 9216: the MTU of the bridge and of every VM TAP, and the upper bound of the guest MTU. **Immutable.** |
| `antiSpoof` | `None`, `MACOnly` or `Strict` (below). **Immutable.** |
| `ipv4`, `ipv6` | Address policy of one family: `prefixes` (at most 16 canonical CIDRs a configured address must be inside; absent or empty: no address of that family is permitted) and `reserved` (at most 64 addresses or CIDRs inside the prefixes that no VM may configure: gateways, routers, DHCP servers). The IPv4 network and broadcast addresses of each prefix are always reserved. |
| `macPolicy.tenantSupplied` | `Deny` (the default: a tenant-supplied `macAddress` is refused and the manager generates a stable MAC) or `Allow` (a locally administered unicast `macAddress` is used once claimed). |
| `consumerNamespaceSelector` | The namespaces, other than the `HostPool`'s own, whose attachments may name the entry, with the semantics of the Provider's [`spec.consumerNamespaceSelector`](cross-namespace-references.md): unset, only the `HostPool`'s namespace; `{}`, every namespace; otherwise the namespaces whose labels match. Not allowed with `antiSpoof: None`, nor on any entry of a segment (same `physicalNetwork` and `segmentation`) that carries a `Strict` entry with `ipv6` prefixes (that entry included) or holds entries of more than one `antiSpoof` mode (see [Sharing a segment between namespaces](#sharing-a-segment-between-namespaces)). |

To change an immutable field, add a new entry and move VMs to it. The address
policy, MAC policy and namespace grant can be changed; entries can be added
and removed; a descriptive item can become a catalogue entry.

### Anti-spoofing modes

| Mode | What the host will enforce on each NIC of the entry |
|------|-----------------------------------------------------|
| `None` | Nothing. **It provides no isolation**, not even between VMs of one namespace: a VM can send frames with any source MAC or IP address and impersonate any other VM or host on the segment. Do not use it where isolation matters. Allowed only on an entry with no `consumerNamespaceSelector` (the Provider's namespace only), so it is never granted to tenants. |
| `MACOnly` | The source MAC and the ARP sender MAC are the NIC's; drops DHCP and DHCPv6 server messages, router advertisements, redirects and router renumbering from the VM, VLAN-tagged frames, and every ethertype other than ARP, IPv4 and IPv6. **IPv4 and IPv6**: IP source addresses are not checked, so a VM can claim any IPv4 or IPv6 address on its segment, link-local included: on a segment shared between namespaces, `MACOnly` gives **no inter-tenant anti-spoofing protection**. See [What the host enforces](#what-the-host-enforces). |
| `Strict` | `MACOnly` plus IP source addresses. **IPv4**: only the VM's claimed static addresses may be the source of IPv4 packets and the sender address of ARP messages (apart from a DHCPv4 discovery from `0.0.0.0` and an ARP probe). **IPv6, for a NIC with no claimed IPv6 address**: no IPv6 at all passes, link-local, neighbour discovery, router solicitation, duplicate address detection and multicast listener reports included. **IPv6, for a NIC with a claimed IPv6 address**: only its claimed static addresses and the **one link-local address its MAC gives** ([below](#the-link-local-address-of-a-strict-nic)) may be the source of IPv6 packets (apart from `::` for duplicate address detection and multicast listener reports) and the target of neighbour advertisements and duplicate address detection. Needs at least one `ipv4` or `ipv6` prefix. A VM with no static address cannot send IP traffic other than DHCPv4 discovery. |

### Sharing a segment between namespaces

The tenant boundary is the **layer 2 segment**, not the catalogue entry. A
segment is a `physicalNetwork` and `segmentation` (the access VLAN, or the
untagged segment); two entries with the same ones (another MTU, another
`antiSpoof`, other address policies) are on the same segment, and their VMs
can reach each other and the segment's gateway directly. What a VM can
impersonate depends on its own NIC's mode, not on its neighbours':

| A VM on a ... | can claim, on its segment |
|---|---|
| `MACOnly` NIC | any IPv4 address (gratuitous ARP) and any IPv6 address, link-local included (neighbour advertisement): another VM's, whatever entry or mode it is on, or the gateway's |
| `Strict` NIC with no claimed IPv6 address | nothing: IPv4 sources and ARP sender addresses are bound, and it sends no IPv6 |
| `Strict` NIC with a claimed IPv6 address | nothing, on a host whose net helper binds link-local addresses. A helper of v0.5.0-beta.1 or earlier lets it claim **any IPv6 link-local address** and, on a host that reassembles bridged IPv6 fragments (`br_netfilter`, usual on a Kubernetes node), **another VM's global IPv6 address** with a fragmented neighbour advertisement. The manager cannot tell which helper a host runs |

So entries of a segment may be granted to other namespaces only when that
protects them from each other. **Every entry of a segment is usable only by
VMs of the `HostPool`'s own namespace** when the segment:

1. carries a `Strict` entry with `ipv6` prefixes (that entry included), or
2. holds entries of more than one `antiSpoof` mode (a `MACOnly` entry next
   to a `Strict` one, for example: the `MACOnly` VMs could take over the
   `Strict` VMs' IPv4 addresses, or the gateway's, by gratuitous ARP).

Sharing across namespaces therefore remains possible only on a segment
whose entries are **all `Strict` without `ipv6` prefixes** (no `ipv6`
prefixes, or an empty `ipv6` policy), which protects IPv4 between the
tenants and gives them no IPv6, or **all `MACOnly`**. A segment shared
between namespaces whose entries are all `MACOnly` gives **no inter-tenant
anti-spoofing protection at all**: any tenant's VM can claim any other
tenant's IPv4 or IPv6 addresses, or the gateway's, on that segment. It is
not refused, but do not use it where tenants must be isolated. For IPv6
between tenants, give each namespace a segment of its own (an access VLAN of
its own).

How the rule is enforced:

- the API server (a CEL rule on `spec.networks`) and the `vhostpool.kb.io`
  webhook refuse a `consumerNamespaceSelector` on an entry of such a
  segment: on the entry itself, and when an update changes only a sibling
  (`ipv6` prefixes added to a `Strict` entry, a `Strict` IPv6 entry or an
  entry of another mode added next to a shared one, an entry moved onto the
  segment);
- the manager grants such an entry to no other namespace, whatever selector
  is stored (for an entry stored before the rule existed). A VM of another
  namespace that the selector selects gets `NetworkAuthorized` `False` with
  reason `SegmentSingleNamespace`, and nothing is placed or sent to a host;
  the message names only the VM's own entry;
- the attachment of such a namespace shows `NotGranted`
  ([VMNetworkAttachment status](#vmnetworkattachment-status)).

**VMs already running.** A refusal never stops a VM: a VM of another
namespace that was already running on such a segment before the rule
reached its manager (an upgrade, or an entry stored before the rule)
**keeps its exposure until it stops**. Its `SegmentSingleNamespace`
condition does not end it; it only prevents the VM from being started,
restarted or created again there. Find these VMs:

```bash
kubectl get virtualmachines.infra.virtrigaud.io -A -o json | jq -r '
  .items[]
  | select(any(.status.conditions[]?; .type == "NetworkAuthorized" and .reason == "SegmentSingleNamespace"))
  | "\(.metadata.namespace)/\(.metadata.name) \(.status.powerState // "")"'
```

and stop each one (`spec.powerState: Off`; a power-off is never held), or
delete it and recreate it on an entry of a segment of its own. Its NIC
cannot be removed in place: a placed VM's NICs never change
(`NetworkChangeNeedsRecreate`).

**Residual: segments the manager cannot see.** The manager compares the
`physicalNetwork` and `segmentation` of the entries of **one** `HostPool`.
A `physicalNetwork` is an opaque name that each host's agent maps to a
bridge, so it cannot tell whether an entry of another `HostPool` (of
another Provider, in another namespace), another bridge on the same wire
(for example an untagged physical network on a host interface that also
carries the VLAN of an `Access` entry), or a machine outside VirtRigaud
reaches the same layer 2 segment. None of that is checked, for IPv4 or
IPv6. The operator rule: **a layer 2 segment (VLAN) that carries a
`Strict` entry must not be reachable, by any path (another entry, another
`HostPool`, another Provider or anything outside VirtRigaud), from a NIC of
another namespace unless that NIC is also on an IPv4-only `Strict` entry,
and a segment that carries a `Strict` entry with `ipv6` prefixes must not be
reachable from any NIC or machine of another namespace at all.**

### What the host enforces

A host enforces `MACOnly` and `Strict` (development builds) with nftables:
its net helper, given the absolute path of a root-owned `nft` binary
(`network.nft` in `helper.json`), owns one table, `netdev vrtg`, and gives
each filtered NIC's TAP a chain on the TAP's ingress hook, which runs before
the bridge sees a frame (a dropped frame is never learned or forwarded). It
never lists, changes or flushes any other table or the ruleset. Every change
of a NIC's filter is one `nft` transaction, applied whole or not at all.

| Traffic from the VM | `MACOnly` | `Strict` |
|---|---|---|
| Source MAC other than the NIC's | dropped | dropped |
| ARP with a sender MAC other than the NIC's, or a hardware type other than Ethernet | dropped | dropped |
| ARP with a sender address outside the NIC's addresses (other than `0.0.0.0`, an ARP probe) | passes | dropped |
| 802.1Q, 802.1ad, `0x9100` or `0x88e7` tagged frames | dropped | dropped |
| DHCPv4/DHCPv6 server messages, router advertisements, redirects, router renumbering (also behind IPv6 extension headers) | dropped | dropped |
| An IPv6 first fragment without its layer 4 header, and any fragment to or from a link-scoped IPv6 address | dropped | dropped |
| IPv4 from an address outside the NIC's addresses (other than a DHCPv4 discovery from `0.0.0.0` to `255.255.255.255`) | passes | dropped |
| Any IPv6, on a NIC with no claimed IPv6 address (link-local, neighbour discovery, router solicitation, duplicate address detection and multicast listener reports included) | passes | dropped |
| IPv6 from a global address outside the NIC's addresses | passes | dropped |
| On a NIC with a claimed IPv6 address: IPv6 from the link-local address its MAC gives, or a multicast listener report from `::` | passes | passes |
| On a NIC with a claimed IPv6 address: IPv6 from any other link-local address | passes | dropped |
| On a NIC with a claimed IPv6 address: a neighbour advertisement, or duplicate address detection from `::`, for an address that is neither one of the NIC's addresses nor the link-local address its MAC gives | passes | dropped |
| On a NIC with a claimed IPv6 address: a fragmented neighbour or router solicitation or neighbour advertisement | passes | dropped |
| Any other ethertype (STP, LLDP, ...) | dropped | dropped |

#### The link-local address of a `Strict` NIC

A `Strict` NIC with a claimed IPv6 address may use exactly one link-local
address: `fe80::/64` with the interface identifier that its MAC gives
(modified EUI-64, RFC 4291). For the MAC `02:11:22:33:44:55` it is
`fe80::11:22ff:fe33:4455`. It follows from the MAC only; no field sets it.

The guest must form its link-local address the same way. Many systems use a
stable-privacy or random address instead. On a `Strict` NIC the host drops
what such a guest sends from that address and its answers for it, so **the
guest can lose IPv6, its global addresses included**. In the guest, set:

| Guest | Setting |
|---|---|
| systemd-networkd | `IPv6LinkLocalAddressGenerationMode=eui64` in `[Network]` (the default, unless a stable secret is configured) |
| NetworkManager | `ipv6.addr-gen-mode eui64` on the connection |
| Linux without either | sysctl `net.ipv6.conf.<interface>.addr_gen_mode=0` |
| Windows | `netsh interface ipv6 set global randomizeidentifiers=disabled` |

Then restart the guest, or set the interface down and up: a guest can keep its
old address until then. On Linux, `ip -6 addr show scope link` must list only
the address of the MAC. The cloud-init network configuration the host gives
the guest does not set this.

To see on the host whether a guest is affected, list the NIC's chain (`nft list
table netdev vrtg`) twice: the counters of the rules `ip6-other`,
`na-target-own` and `dad-target-own` grow while the guest tries.

What the host's filter does **not** do:

- It is not a firewall and isolates nothing between VMs of the same segment
  beyond these source checks: a VM can still send any traffic, from its own
  MAC and addresses, to any other VM or host on the segment. Isolation
  between segments is the VLAN's.
- `MACOnly` binds no IP address: such a VM can claim the link-local address
  of another VM or of the gateway on its segment (neighbour-discovery
  spoofing of link-local next hops), whatever entry each is on. So can a VM
  of a `Strict` NIC with a claimed IPv6 address on a host whose net helper is
  of v0.5.0-beta.1 or earlier; where `br_netfilter` reassembles fragments, that
  VM can claim another VM's global IPv6 address too. A host's report does not
  say which helper it runs, and the binding was tested between VMs only once,
  on one nested host with two VMs of one namespace, so still no entry of a segment that carries a `Strict` entry with `ipv6`
  prefixes is shared between namespaces (see
  [Sharing a segment between namespaces](#sharing-a-segment-between-namespaces)).
- The neighbour-discovery link-layer address option is not checked in either
  mode.
- The allow-set is only what the manager signed (the claimed static
  addresses). Nothing is learned from observed traffic, DHCP leases are not
  authorised, and SLAAC or temporary IPv6 addresses do not pass `Strict`.
- DHCP client messages pass in both modes (a `Strict` VM's DHCPv4 discovery
  from `0.0.0.0`, any DHCPv6 client message from its link-local address),
  and neither the DHCPv4 client hardware address (`chaddr`) nor the DHCPv6
  client identifier (DUID) is checked: a VM can ask a DHCP server on its
  segment for lease after lease under made-up identities and exhaust its
  pool (DHCP starvation). Rate-limit or bind leases on the DHCP server.
- `None` provides **no isolation**, whatever namespace uses it.

Fail closed: a filtered TAP is marked filtered (in its interface alias,
next to its ownership stamp) and gets its filter, deny-all, right after it
is made and before it is enslaved to the bridge; it is set up only after
its active filter has been installed and read back as asked; it goes back
to deny-all when the VM stops; its filter's objects are deleted after the
TAP. A filter that cannot be installed leaves the TAP down. The agent sends
a filter only to a net helper that says it understands filters, and checks
that every answer carries the filter it asked for (otherwise it sets the
TAP down).

The helper reads its table back at every network report (every 30
seconds). A filter counts only when every object is what its mode, MAC and
addresses render: the chain's hook, device, priority and drop policy, each
rule's comment, verdict and counter in order, a table that is not dormant,
and rules whose expressions are the ones read when the helper installed
them. A running TAP whose filter was deleted or changed by somebody else
gets it installed again, or is set down; a table that was deleted is made
again; a table that cannot be read (after a second try) sets every filtered
TAP down and the host reports no anti-spoofing capability until it can be
read. The agent reconciles its NICs at the same report and brings a TAP
that was set down back up with its filter. Root can change any nftables
table: a TAP's chain deleted by another privileged actor while the helper
runs leaves that TAP forwarding unfiltered until the helper's next read of
its table, at the agent's next report (at most about 30 seconds; a lab run
measured 20 seconds), when the filter is installed again or the TAP set
down. In the same class: a root actor who deletes the helper's table (or
flushes the ruleset) while the helper is **not** running leaves every
filtered TAP that is up forwarding unfiltered until the helper starts
again; the helper then sets each such TAP down before it answers anything
(see below), and the agent brings it back up with its filter at its next
report.

When the helper starts (after a crash, an upgrade, or a restart during
which the ruleset was flushed, for example by a firewall service loading
`/etc/nftables.conf`), it reads its table, knows every marked TAP as a
filtered one even when the table no longer holds its filter, and sets any
such TAP that is up without an intact active filter down before it answers
anything; the agent's reconcile at the next report (within 30 seconds)
activates it again. The start check exercises what the helper does for a
NIC: it makes a throwaway TAP (`vrfilterprobe22`, down, never on a bridge),
installs a deny-all, an active dual-stack `Strict`, an active IPv4-only
`Strict` and an active `MACOnly` filter on it
in turn, reads each back as it reads every NIC's filter, and deletes the
TAP and its filter's objects. A helper whose start check fails (an
expression nft cannot load, a probe filter that does not read back as
installed, a table that cannot be made or read) filters nothing, sets every
marked TAP that is up down, refuses to set one up, and retries the check
with a growing delay; the host then reports no anti-spoofing capability, so
no `MACOnly` or `Strict` NIC is placed on it. Each failure is logged ("TAPs
are not filtered until the check passes", with its cause); a check that
passes logs `filter start check passed: TAPs are filtered` once, with the
nft version and whether the devices came from the text listing. A
filter counts only when it is of the TAP's marked mode (a `MACOnly` filter
on a TAP marked `Strict` does not). A filter whose TAP is gone (a kernel that
keeps a device's chain after the device is deleted) is deleted at the next
report, and a new TAP always starts deny-all. After a host reboot the TAPs
are made again, deny-all, and activated when their VMs start. A helper
without a working `nft` (the binary missing or not owned and writable by
root only, a symbolic link or a writable directory on its path, or its
start check failing) filters nothing and refuses a filtered TAP, and the
agent reports no anti-spoofing capability.

The read-back takes each chain's device from `nft -j list table netdev
vrtg`. nft 1.0.9 (the version Ubuntu 24.04 ships) leaves a netdev base
chain's device out of that listing (nft 1.1.7 prints it); the helper then
reads the device from the text listing (`nft -a list table netdev vrtg`),
only when that listing holds the same table and a chain of the same name
and handle with exactly one device. A device neither listing establishes
makes the filter not intact; it is never assumed from the chain's name.

A VM's signed answer reports a NIC as not forwarding only when its TAP is
down or behind an intact deny-all filter (a TAP that is up with a filter
that is not intact may forward, and enforces nothing), and gives no answer
while the host has a TAP of the VM's placement that the agent's record of
the VM does not name.

## `VMNetworkAttachment` `spec.network.cloudHypervisor`

| Field | Meaning |
|-------|---------|
| `catalogEntry` | Required. The name of a catalogue entry of the `HostPool` of the VM's Provider (a DNS label, at most 63 characters). **Immutable**, and the block cannot be removed once set: create another attachment instead. An attachment without the block can gain one. |
| `mtu` | Optional guest MTU, 1280 to 9216, at most the entry's `mtu`; absent means the entry's `mtu`. Configuration in the guest, not enforcement. |

With a `cloudHypervisor` block, the top-level `spec.network.mtu` must stay
`1500` (its default, which the API server fills in when it is omitted): a
`cloudhypervisor` Provider never reads it. Without the block, `mtu` keeps its
old range (68 to 9000) and meaning. The `vsphere`, `libvirt` and `proxmox`
blocks are unchanged, and other Provider types ignore the `cloudHypervisor`
block.

## `VirtualMachine` `spec.networks[].addresses`

At most 8 static addresses per NIC, each `{address, prefix}`:

- `address` is an IPv4 or IPv6 address without a prefix length or zone
  (2 to 39 characters of hexadecimal digits, `.` and `:`).
- `prefix` is the on-link prefix length configured in the guest: at most 32
  for an IPv4 address and at most 128 for an IPv6 address. It never widens what
  the NIC is authorised to send.
- `addresses` and `ipAddress` are mutually exclusive on one NIC.

Other Provider types read `ipAddress`/`prefix` only, as before.
`spec.networks[].macAddress` is unchanged (accepted, not sent to any
provider). The same list type is used in `VMClone` and `VMMigration`
`spec.target.networks` and in `VMSet` `spec.template.spec.networks`, with the same rules.

## Validation

### CRD schema and CEL rules (always on)

The API server enforces, on every create and update:

- the field shapes, bounds and enums in the tables above;
- `physicalNetwork`, `segmentation`, `mtu` and `antiSpoof` set together or not
  at all; `ipv4`, `ipv6`, `macPolicy` and `consumerNamespaceSelector` only on a
  catalogue entry; a catalogue entry's name is a DNS label;
- `antiSpoof: None` with no `consumerNamespaceSelector`; `antiSpoof: Strict`
  with at least one prefix, and with no `consumerNamespaceSelector` when it
  has `ipv6` prefixes; `vlanID` required for `Access`, forbidden for
  `Untagged`;
- catalogue entry names unique in `spec.networks`; an entry's
  `physicalNetwork`, `segmentation`, `mtu` and `antiSpoof` unchanged on update;
- the top-level `mtu` is 1500 with a `cloudHypervisor` block; `catalogEntry`
  unchanged once set;
- `addresses` and `ipAddress` not both set; the `prefix` bound by family.

IP and CIDR parsing is not done in CEL (the CEL IP library needs Kubernetes
1.31). It is done by the webhook below and, through
`internal/netcatalog.ValidateEntry`, by the controllers that will read the
catalogue.

### The `vhostpool.kb.io` webhook

The manager serves a validating webhook for `HostPool` create and update
(`api/infra.virtrigaud.io/v1beta1/hostpool_webhook.go`) whenever webhooks are
enabled (chart `webhooks.enabled: true`, see
[Enabling the webhook via Helm](clustered-provider-inventory.md#enabling-the-webhook-via-helm)). The chart renders it with
`webhooks.validating.failurePolicy` (default `Fail`). For each catalogue entry
it checks that:

- every prefix parses as a CIDR, has no host bits set (`192.0.2.0/24`, not
  `192.0.2.1/24`), is written in canonical form (`2001:db8::/64`, not
  `2001:DB8::/64` or `2001:db8:0:0::/64`), and is of the policy's family; an
  IPv4-mapped IPv6 prefix and a zone are refused;
- the prefixes of one family do not overlap;
- every reserved item parses the same way (an address or a CIDR) and lies
  inside one of the prefixes of its family;
- the shape, namespace grant and immutability rules of the CRD hold, with the
  entry named in the refusal.

The webhook **ratchets**: on an update it checks only the catalogue entries
that are new or changed, so an entry stored before the webhook was installed
never blocks a finalizer, label or status write, another entry's change, or
the deletion of its `HostPool`. Descriptive items are never checked by the
webhook.

Without webhooks, only the CRD rules apply: an entry with a malformed or
overlapping prefix is stored. Enable webhooks before defining catalogue
entries.

## `Host.status.reportedLabels`

For a host of a `cloudhypervisor` Provider, the manager asks the host's agent
for the state of its physical networks in every signed host answer and, from
each verified answer and the catalogue of the Host's `HostPool`, sets:

| Label | Set when |
|-------|----------|
| `physnet.net.virtrigaud.io/<physicalNetwork>: "true"` | the host reports the physical network ready |
| `cap.net.virtrigaud.io/<physicalNetwork>.<capability>: "true"` | the host reports it enforces `antispoof-mac`, `antispoof-ipv4` or `antispoof-ipv6` on that physical network |
| `agent.net.virtrigaud.io/multi-nic: "true"` | the answer comes from an agent of API version 10 or later, which realises a VM with more than one NIC |
| `entry.net.virtrigaud.io/<entry>: "true"` | the entry is valid (the webhook's checks), its physical network is ready, its segment is available (an `Access` VLAN in the host's allow-list on a bridge that filters VLANs, or `Untagged` on one that does not), the host's MTU equals the entry's, and the host reports every protection the entry's `antiSpoof` needs (`MACOnly`: `antispoof-mac`; `Strict`: `antispoof-mac`, plus `antispoof-ipv4` with IPv4 prefixes and `antispoof-ipv6` with IPv6 prefixes; `None`: none) |

The labels come only from the verified report, never from `Host.spec.labels`.
They are replaced as a whole on each heartbeat that verifies a fresh answer,
removed on any heartbeat that does not (no answer, a refused answer, an
unreachable Provider, a revoked or expired host, an agent that does not report
its network), and recomputed when the `HostPool` changes.

In this release the agent reports every physical network of its configuration
(one to eight, each a bridge of its own; see
[VM networking](per-host-agent-development.md#vm-networking-development-builds)),
each on its own (a bridge that is missing or has another MTU leaves only its own
physical network not ready). A physical network configured without access
VLANs is reported untagged, and only while its bridge does not filter VLANs
(`FILTERING` otherwise). One configured with access VLANs is reported with
the VLANs its agent configuration permits and its net helper's allow-list
allows on the bridge, and only while its bridge filters VLANs with 802.1Q
(`NOT_FILTERING` otherwise): an `Access` entry is labelled only on such a
host, for a VLAN it lists. It reports `antispoof-mac`, `antispoof-ipv4` and
`antispoof-ipv6` (all three, or none) only while its net helper enforces TAP
filters ([What the host enforces](#what-the-host-enforces)), so `MACOnly` or
`Strict` entries are labelled only on such a host. The capabilities in an answer are those of the net helper's
latest `TAP_LIST` answer (the agent lists the TAPs at least every 30
seconds; a list that fails counts as not filtering), not of the previous
report: they are withdrawn, or given back, by the first list that says so,
and the labels follow at the next heartbeat that verifies an answer (every
60 seconds). Right after an agent restart the physical network is reported
not ready until the agent has identified the net helper and attached the
network, so the labels are absent until the first heartbeat after that. `None` provides no
isolation (see [Anti-spoofing modes](#anti-spoofing-modes)). The scheduler
reads the entry labels (see below). See
[Network state](operation-grants-wire-shape.md#network-state) for the wire
format.

## Resolution, namespace grant and scheduling

A development-build manager resolves the NICs of every VM of a
`cloudhypervisor` Provider against the catalogue of the Provider's
`HostPool` on every reconcile, and records the outcome on the VM's
`NetworkAuthorized` condition. A refusal holds only the VM's **creation and
power-on** (and a restart): nothing is placed, no image is prepared and
nothing is sent to the Provider. **A running VM is never stopped by a
refusal**, and a power-off is never held.

**Modes.** A `HostPool` with at least one catalogue entry is in *catalogue
mode*; without one it is in *legacy mode*:

- legacy mode: the host-configured network is used as before and no
  authorisation is sent; a NIC whose attachment names a catalogue entry is
  refused (`EntryNotFound`), and so is a VM whose NICs were placed on entries
  that are now all gone (it never falls back to the host-configured network);
- catalogue mode: every NIC must reference a `VMNetworkAttachment` with a
  `cloudHypervisor` block (`CatalogEntryRequired`). A `libvirt`, `vsphere` or
  `proxmox` block, and the top-level `mtu`, are never read for such a VM.

**Checks** (catalogue mode, per NIC, in order):

| Reason | When |
|--------|------|
| `CatalogEntryRequired` | the NIC has no `networkRef`, or its attachment has no `cloudHypervisor` block |
| `NetworkChangeNeedsRecreate` | the VM was placed and its NICs changed since (count, order, names or catalogue entry): a NIC is never moved |
| `MultipleGateways` | more than one NIC sets `gateway` (checked first, in legacy mode too): the guest gets one default route |
| `EntryNotFound` | no catalogue entry has the name |
| `EntryInvalid` | the entry fails the webhook's checks (a cluster without the webhook fails closed here) |
| `EntryChanged` | the VM was placed and the entry now has another physical network, segmentation, MTU or anti-spoofing mode than when the NIC was placed on it (it was removed and re-added under the same name) |
| `NotGranted` / `GrantRevoked` | the VM's namespace is not the `HostPool`'s and the entry's `consumerNamespaceSelector` does not select it (`GrantRevoked` once the VM was placed). Same semantics as a Provider's selector: unset grants no other namespace, `{}` grants every namespace |
| `SegmentSingleNamespace` | the VM's namespace is not the `HostPool`'s, the entry's selector selects it, and the entry is on a segment (same `physicalNetwork` and `segmentation`) that carries a `Strict` entry with `ipv6` prefixes or holds entries of more than one `antiSpoof` mode: every entry of such a segment is usable only by the `HostPool`'s namespace ([why](#sharing-a-segment-between-namespaces)). The message names only the VM's own entry. A placed VM keeps running (and keeps its exposure until it stops) and is not started again |
| `MACNotPermitted` | `macAddress` is set and the entry's `macPolicy.tenantSupplied` is not `Allow`, or the MAC is not a locally administered unicast address, or it starts with `02:` (derived MACs) or `fe:` (host-side TAP MACs) |
| `ClaimStoreUnavailable` | a tenant `macAddress` or a configured address must be claimed before use, and the manager has no claim store (it was not started with `--dev-network-claims`), or the claim store or its admission policy failed (the manager log has the cause); also when a stored request is about to be delivered again and the VM no longer holds its claims |
| `AddressInUse` / `MACInUse` | another VM holds the claim of a configured address on its segment, or of the NIC's MAC on its physical network (a derived MAC is first retried with up to three alternate derivations). The first claim wins; a VM is never pre-empted, and the message names no other VM |
| `ClaimHeldByPreviousBinding` | the VM itself still holds the address for an earlier host binding that is not proven gone |
| `ClaimCollision` | an object under a claim's name does not match its address (fail closed) |
| `AddressOutsidePolicy` | a configured address (`ipAddress` or `addresses[]`) does not parse as a plain unicast address (it is parsed and canonicalised, not trusted from the schema's shape check), is outside the entry's prefixes of its family, is reserved, is an IPv4 prefix's network or broadcast address, lacks a valid prefix length, or is configured twice on one segment; or the guest `mtu` exceeds the entry's |

When every NIC passes, the condition is `True` (`Authorized`). Messages name
only the VM's own NICs and entry names, never another namespace, physical
network or VLAN. A release build refuses every VM that names or needs a
catalogue entry with `DevelopmentBuildRequired`.

**Entry identity.** When a VM is first placed, the manager records, in the
same status write as its pending host, each NIC's entry name and a digest
of the entry's physical network, segmentation, MTU and anti-spoofing mode in
`status.networks[]` (`name`, `catalogEntry`, `entryIdentity`). The digest is
a version tag (`v1:`) followed by a truncated, unkeyed SHA-256 of those
values: it is the same on every manager and survives a re-created Provider,
and it only detects a change. It is **not** confidential: anyone who can
read the VM's status can test guesses of the physical network, VLAN and MTU
against it, so do not rely on it to hide them. Before each later
create attempt, power-on or restart the current entry must have the
recorded identity (`EntryChanged` otherwise). Per-name immutability of an
entry cannot stop a delete followed by a re-add; this check does. To move a
VM to a changed network, recreate it. A VM placed before its `HostPool` had a
catalogue is authorised against the current entries and recorded at its next
start.

**Re-checks.** A change of the `HostPool` spec, of a Namespace's labels (for
a VM that uses a Provider in another namespace) or of the VM re-drives the
check at once; a refusal is otherwise re-checked every 5 minutes.

**Scheduling.** A VM in catalogue mode is placed only on a host whose
`Host.status.reportedLabels` carries `entry.net.virtrigaud.io/<entry>: "true"`
for every entry it uses. `Host.spec.labels` never satisfy this requirement.
Entry labels are not qualified by pool, so they are matched only on a `Host`
of the `HostPool` whose catalogue defines the entry (`spec.poolRef`), that is
not being deleted, and whose `AgentAnswerVerified` condition is `True` (labels
left in status by a manager that stopped are not trusted).

**Authorisation on the wire.** The manager sends the authorised NICs as a
`NetworkAuthorization` inside the signed request of the `Create`, power-on or
reboot (`CreateRequest.network_authorization`,
`PowerRequest.network_authorization`): per NIC its name, entry name, physical
network, access VLAN, MTU, guest MTU, anti-spoofing mode, and the NIC's
claimed MAC and claimed addresses (see
[Claimed MACs and addresses on the agent](#claimed-macs-and-addresses-on-the-agent)).
It is sent only to a host that can carry it:
its last verified answer came from an agent of API version 8 or later, and
its `Host` passes the scheduling rules above for every entry the VM uses
(same `HostPool`, not being deleted, `AgentAnswerVerified` `True`, the entry
label in `reportedLabels`). Otherwise the VM is held with `HostCannotEnforce`
and nothing is sent; that hold is decided again on every reconcile, so it
writes the VM and records its Warning event once, not on every reconcile. It
is never sent on an unsigned call. The agent
checks it before admitting the operation and refuses it definitely
(`GRANT_MISMATCH`, with ErrorInfo metadata
`cause: network_authorization_not_realisable`) when it asks for anything the
agent cannot realise exactly: an access VLAN that the NIC's physical
network does not report now (ready, filtering VLANs, the VLAN listed),
`MACOnly` or `Strict` on a
physical network that does not report the mode's capabilities now (all three
for `Strict`), a MAC
that is not exactly six bytes, unicast, locally administered and non-zero (or
that starts with `0xfe`, which the host side of the NIC's TAP uses), a MAC two
NICs share, addresses that are not valid unicast addresses or exceed the
bounds below, or addresses without a MAC. The manager then reports `HostCannotEnforce` naming the agent's
refusal and does not deliver the same authorisation to that host again
until the first of: the host's verified network report (`reportedLabels`)
changes and covers the VM's entries (a report that stopped showing an entry
and shows it again counts, so a host that can enforce again is used at
once), the VM's authorisation changes, or 10 minutes pass. The
`HostCannotEnforce` message (and `Ready`, which then no longer promises the
next attempt after its backoff) says so, with the latest time. Nothing is
sent while the host's report does not show the entries. The refusal is
unsigned, so it is only ever a reason not to send. A Create the agent
refused this way is held (never closed on that refusal) and delivered again
under the same rules per VM and host, and once more after a manager restart
(the refusal is remembered in memory only), until the VM is deleted or the
cause is fixed.
When it runs, the agent checks that every NIC is on
the physical network its authorisation names, which must be one of the host's
configured physical networks, reported ready and at exactly the authorised
MTU; an untagged NIC's bridge must not filter VLANs, and an access VLAN
NIC's VLAN must be one the agent's configuration permits on that physical
network and its current report lists. It also checks that a power-on's NICs
are the ones the VM was created with, on the access VLAN (or the untagged
segment) they were created with. Each NIC records the authorisation it
was realised under (at its Create, or at the first authorised start of a VM
created without one), and a power-on or restart that carries no
authorisation is refused for a VM whose NICs have one. A power-on or restart
resumed without its request after an agent restart (the request is kept in
memory only) is never started unchecked: a NIC with a recorded authorisation
is checked against it, and a NIC without one against the host's current
physical network (the NIC's, reported ready, and untagged, or
VLAN-filtering for a NIC on an access VLAN of the host's own
configuration). A NIC's anti-spoofing mode is checked again at every
power-on and restart against the then current report, and never changes
under a NIC. Because the report (and the labels the manager schedules on)
can lag the host by up to a report period and a heartbeat, the agent also
asks its net helper, at that moment, whether it filters: at a Create's
first step, before anything of the VM is claimed or made, at its launch
before the VMM is started, and at a power-on's or restart's first step. A
helper that does not filter now (or does not answer) refuses the operation
as not performed. Refused at its first step, a Create fails clean (signed
`FailedClean`, `not_performed`) leaving nothing on the host, and the manager
sends a new attempt after its usual backoff. Refused at its launch (the
helper stopped filtering while the disk was prepared, or the first step was
run again after an agent restart), it fails dirty (`FailedDirty`,
`not_performed`): nothing was started, the prepared disk is left, and a
plain Delete removes it. A power-on or restart fails clean before it starts
anything; a restart of a running VM with a filtered NIC is therefore refused
while the helper does not filter (fail closed). A helper whose TAP list
is incomplete (more than 4096 TAPs of the agent's shape on the host, or a list that
changed on every attempt to read it) cannot say whether it filters, and is treated as
not filtering (the agent logs that cause separately; see
[The TAP list](per-host-agent-development.md#the-tap-list)). A mode is never realised weaker than
authorised.
A power-on of a stopped VM may carry other addresses than the
ones recorded (they replace them; its NIC forwards nothing meanwhile); a
restart of a running VM may not (a running NIC's allow-set is never
narrowed or widened in place). A power-on resumed without its request never
starts a `Strict` NIC from its recorded addresses (they may have been
released while it was stopped): it is not performed, and the manager sends
a new attempt. In this release, therefore, `Untagged` and `Access` entries
can be realised: `None` in the Provider's own namespace (**no isolation**), and
`MACOnly` or `Strict` on hosts that enforce them; `Access` entries only on
hosts configured for their VLAN (see
[Access VLAN entries on the host](#access-vlan-entries-on-the-host)).

### Access VLAN entries on the host

An entry with `segmentation.mode: Access` puts each of its NICs on its
`vlanID`: the agent makes the NIC's TAP exactly an access port of that VLAN
on the physical network's bridge (the VLAN as its PVID, egress untagged, and
no other VLAN, the bridge's default PVID removed), read back before the NIC
forwards. The host must be configured for it twice, and the bridge must
filter VLANs with 802.1Q:

- the agent's configuration lists the VLAN in the physical network's
  `accessVLANs` (see
  [VM networking](per-host-agent-development.md#vm-networking-development-builds));
- the net helper's configuration allows it on the bridge
  (`network.accessVLANs`).

The agent reports the VLAN (and the manager labels the entry) only when both
allow it and the bridge filters VLANs; an agent whose configuration lists a
VLAN the net helper does not allow refuses to start its network. What the
host does with each NIC:

- **Refused, not performed.** A Create, power-on or reboot whose NIC asks
  for a VLAN the host does not report, a VLAN on an untagged physical
  network, or the untagged segment on a physical network whose bridge filters
  VLANs, is refused before anything is made or started.
- **Recorded, never moved.** The VLAN is recorded with the NIC at its
  Create. A power-on or reboot whose authorisation names another VLAN (or
  the untagged segment) is refused, not performed: a NIC is never moved to
  another VLAN, running or stopped. An entry whose VLAN changed under a
  placed VM is `EntryChanged` on the manager; the VM needs a new Create.
- **Several VLANs.** Several NICs of one VM may be on different VLANs of
  one physical network, or on different physical networks: each is its own
  access port, with its own anti-spoofing filter.
- **Recovery.** After an agent restart or a host reboot, the network
  reconcile (at start and every 30 seconds) makes each recorded TAP again,
  or re-asserts it, exactly on its recorded VLAN. A NIC whose recorded VLAN
  is no longer in the agent's configuration, or is not the VLAN of its
  recorded authorisation, is failed closed: its TAP is set down and never
  re-asserted on any VLAN, and its VM cannot be started again on this host.
  The net helper also refuses to set up, or re-assert, a TAP whose VLAN it
  no longer allows, and sets it down.
- **Bridge stops filtering.** When the bridge stops filtering VLANs with
  802.1Q at runtime, every port and the uplink become one segment. The
  physical network is then reported `NOT_FILTERING` (its entry labels go),
  the VM's signed NIC state names no VLAN for its NICs there, and the next
  network reconcile (which runs right after the report is refreshed) sets
  their TAPs down; the net helper refuses to re-assert them and sets them
  down too. The manager shows a NIC `Degraded` (no address `Authorized`)
  while its TAP is still up on a bridge that does not enforce its VLAN, and
  `Inactive` once the TAP is set down, which normally happens before the
  manager's next answer from the host. The status can lag the host by up to
  the manager's refresh interval (2 minutes at most).

  The fail-closed latency is the time between the bridge changing and its
  TAPs going down. The net helper watches the kernel's link notifications
  (the link group and, where the kernel has it, the bridge VLAN group): a
  notification that concerns a bridge or a bridge port makes it read the
  links and the ports' VLANs once and set down every TAP of the agent whose
  bridge no longer filters VLANs with 802.1Q, as it is, or whose VLANs are
  no longer the ones it set the TAP up with. The tests measure the path
  from a notification to the set-down, on a fake host and a fake event
  source, at about one millisecond (the slowest of twenty runs under four);
  on a real host the kernel's notification and two netlink dumps come on
  top, milliseconds, which the lab run measures. The helper's watch is
  bounded: looks are coalesced and at least 50 ms apart, its memory is the
  event socket's receive buffer and one datagram, and an overflow of the
  socket (notifications lost), a message it cannot decode, its own start
  and a reopened socket are each a full look. A look that cannot read the
  links is tried again with a backoff, and nothing is guessed from it. The
  agent's periodic reconcile stays the backstop: if the watch is not
  running (no event socket could be opened; the helper logs it) the TAPs
  keep forwarding across the merged segment until the next network report,
  at most about 30 seconds. Once the bridge filters again, the TAPs are
  re-asserted on their recorded VLAN by the agent's reconcile only and
  forward again; the watch never sets a TAP up. A NIC on the host's own
  access VLAN (without a catalogue entry) is set down the same way. The
  watch sets down only a TAP of the helper's shape whose stamp names it,
  never another link.
- **A bridge replaced under its name.** The agent records the interface
  index of each physical network's bridge when it attaches its network (the
  first report that can read it, for a bridge that is not there yet), and
  compares it at every report and before it makes or re-asserts a TAP. A
  bridge deleted and made again under the same name has another index: its
  physical network is reported not ready (`BRIDGE_MISSING`), nothing is
  enslaved to it, and it is ready again only when the recorded bridge is back
  or the agent restarts and attaches to the bridge as it is then. The net
  helper keeps its own record (the index it first saw under each configured
  name, forgotten at its restart), refuses to enslave to another and sets
  down a TAP of the agent that is up on one, and uses a bridge only when its
  primary name is the configured one (the kernel resolves an alternative
  name of an interface to that interface; one that is not the bridge by its
  primary name is refused).
- **Verified status.** The VM's signed NIC state carries the VLAN the host
  reads the NIC's TAP back on. A NIC its host shows active on another VLAN
  than its entry's is shown `Degraded` (treat it as unprotected), and none of
  its addresses `Authorized` (see
  [`status.networks[]`](#virtualmachine-statusnetworks)). The VLAN itself is
  not shown in the VM's status.

Address uniqueness is per segment: a configured address is claimed on its
physical network and access VLAN (or the untagged segment), so the same
address may be used once on each VLAN of one physical network; a MAC is
claimed per physical network, whatever its VLAN.

A NIC without a catalogue entry (legacy mode) is refused on a physical
network that has catalogue VLANs and no `accessVLAN` of its own: it would
have no VLAN.

### Several NICs per VM

A VM of a `cloudhypervisor` Provider may have up to ten NICs
(`spec.networks` allows ten): Cloud Hypervisor places every virtio device
on one PCI segment of 31 device slots, and ten NICs leave room for the root,
seed and data disks the agent attaches. Each NIC is resolved, granted,
claimed and authorised on its own, against the entry its attachment names;
two NICs may use the same entry or entries on different physical networks.

- **All or nothing.** One NIC that does not pass a check refuses the whole
  VM: nothing is placed or sent, not even the NICs that pass, and the
  condition names the NIC (`spec.networks[<i>] (<name>)`).
- **Placement.** A host is a placement only when its verified report carries
  the entry label of every entry the VM's NICs use and, for more than one
  NIC, `agent.net.virtrigaud.io/multi-nic` (an older agent refuses a second
  NIC on every attempt). A Cloud Hypervisor VM with more than one NIC and no
  catalogue (legacy mode) needs that label too.
- **Order and names.** The `i`-th item of `spec.networks` is the host's NIC
  `net<i>`, so its TAP, its derived MAC and its place in the guest's PCI
  order are the same at every power-on, after an agent restart and after a
  host reboot. Reordering, adding or removing a NIC of a placed VM is
  refused with `NetworkChangeNeedsRecreate`.
- **On the host.** The agent checks every NIC against its own physical
  network (configured on the host, ready, on the NIC's access VLAN or
  untagged as its entry says, at the authorised MTU, enforcing the NIC's
  anti-spoofing mode now) before anything is made. At the
  launch it prepares, opens, adds (`vm.add-net`) and reads back each NIC in
  order; a failure at any NIC discards the VMM and releases every TAP of the
  launch (the Create is not performed), or, when a TAP cannot be released,
  leaves the Create in doubt with the TAPs recorded. A VM is never started
  with fewer NICs than it asks for. A host with several physical networks
  realises no NIC without an authorisation: which physical network a NIC is
  on is chosen by its catalogue entry, never by a name in the request.
- **Status.** `status.networks` has one item per NIC, in spec order, each
  with its own MAC, MTU and enforcement.

The guest's cloud-init network configuration matches each NIC by its MAC.
The guest gets one default route: at most one NIC may set
`spec.networks[].gateway`. A VM that sets it on more than one NIC is
refused before anything is sent, never given only one of them: by the
VirtualMachine webhook when its Provider is in its own namespace (advisory;
the webhook is served only when the chart's `webhooks.enabled` is on, which
is off by default),
by the manager in every case (`MultipleGateways`, in catalogue and legacy
mode, naming both NICs), and by the host's agent (the Create is not
performed).

### Claimed MACs and addresses on the agent

The agent accepts the MAC and the addresses the manager claimed for a NIC:

- **MAC.** A claimed MAC (either the derived MAC the agent computes, or a
  tenant-supplied locally administered unicast MAC) becomes the NIC's MAC: it
  is the MAC of the TAP's guest side, the one passed to the VMM and the one
  kept in the VM's record. A Create without a claimed MAC keeps the derived
  MAC, as every VM did before. A power-on or restart must carry the MAC the
  NIC was created with; another MAC is refused definitely and the VM stays
  off.
- **Addresses.** Each claimed address is a 4- or 16-byte unicast address
  (not unspecified, loopback, multicast, link-local or IPv4-mapped) with a
  prefix length of 1 to 32 (IPv4) or 1 to 128 (IPv6); a NIC carries at most
  16, none twice, and only together with a claimed MAC. The record keeps them
  in canonical text. A power-on or restart of a NIC created under an
  authorisation must carry exactly the recorded addresses; widening or
  narrowing a NIC's addresses is not supported yet and is refused. A
  `networks_json` entry's `StaticIP` (and `Prefix`, when given) must be one of
  its NIC's authorised addresses, and is refused when the NIC has none.
- **Guest configuration.** A Create under an authorisation puts a
  cloud-init `network-config` (version 2) in the NoCloud seed: one ethernet
  per authorised NIC, matched by the NIC's MAC, with the authorised guest MTU.
  A NIC with addresses uses exactly those (DHCP off), an IPv4 default route
  through the entry's `Gateway` (which must be an IPv4 address inside one of
  the NIC's IPv4 prefixes) and the entry's `DNS` servers that are valid IP
  addresses; a NIC without addresses uses DHCP (IPv4). Addresses are never
  taken from `networks_json` or from observation. A Create without an
  authorisation has no `network-config`, as before.

**Claims and enforcement.** A claimed MAC or address is an ownership claim
between VirtualMachines; on a `MACOnly` or `Strict` NIC the host also
enforces it ([What the host enforces](#what-the-host-enforces)): the NIC's
filter lets through only the claimed MAC and, `Strict`, the claimed
addresses. On a `None` NIC nothing is enforced and a guest can use any MAC
or address: `None` provides **no isolation**. The host reports, in its
signed answer about a VM, the anti-spoofing it reads back from each NIC's
filter, which the manager uses to release an address the VM no longer wants
(see [network-address-claims.md](network-address-claims.md#releasing-an-address-a-running-vm-no-longer-wants)).
The addresses of a VM removed without the host's proof that it is gone
(force-delete, orphan-on-delete) stay claimed (`Orphaned`) until an approved
`claim_release` recovery request releases them on the host's signed answer
that the VM's placement is deleted
([network-address-claims.md](network-address-claims.md#releasing-an-orphaned-claim));
an `antiSpoof: None` NIC is never taken as evidence that an address is unused.

**Redelivery.** A Create, power-on or restart whose delivery was lost (its
host signs that it holds no record of the operation) is delivered again only
after the network gate is decided again on its host and the authorisation in
the stored request equals the one the gate gives now. Otherwise nothing is
sent: a power-on is superseded (a later power-on is a new, newly authorised
attempt), a restart is closed as cancelled, and a Create is held with the
gate's reason (`EntryChanged` when only the stored authorisation differs);
as for every held Create, it ends only on the host's signed retirement, a
Delete or a force-delete. The same decision is made before an operation the
host accepted under an earlier manager term is adopted (delivered again
under the new term, which lets its next steps run), and before the request
of an operation the host waits for after its agent restarted is delivered
again: when it does not hold, the operation is not adopted and not closed
(what it already did is unknown); it is held with `OperationOutcomeUnknown`
naming the network reason and never delivered again. On a host in fencing mode
the host then refuses a Delete of the VM too, so a deletion waits until the
authorisation holds again; `virtrigaud.io/orphan-on-delete=true` releases the
VM without waiting. On any other host a Delete supersedes a held power-on or
restart.

**Waiting for the host's report.** A refusal that comes only from a host
report that is not available yet is not a refusal of the operation's
authorisation. That is the case when the manager holds no verified answer
from the host younger than the host answer lifetime (two heartbeats) and
none it holds shows an agent that takes network authorisations, or when the
Host's `AgentAnswerVerified` is not `True` (for example after the host's
agent or the manager restarted, before the host re-reports its network
capability). The operation is then held waiting: nothing is delivered,
adopted or closed; Ready is `False` with reason `WaitingForHostReport` and a
message naming the host; `NetworkAuthorized` is `HostCannotEnforce`; the
VM's phase stays `Provisioning` (or its power state) and is never `Failed`.
The gate is decided again every 30 seconds, and at once when the Host's
reported labels or its `AgentAnswerVerified` status change; once the host's
verified report shows it can carry the authorisation, the operation goes
ahead. During the wait a Delete of the VM supersedes a waiting power-on or
restart that its host does not hold, or on a host that is not in fencing mode
(it is never delivered), and the signed Delete follows; a waiting
Create is not superseded (as for any Create in flight), and
`virtrigaud.io/force-delete=true` releases the VM, with the bounds of
[operation-grants-manager.md](operation-grants-manager.md). A waiting power-on whose
host signed it holds no record of it is superseded once the spec no longer
asks the VM to run. The wait is bounded: after one hour from
when `NetworkAuthorized` became `HostCannotEnforce`, the operation is held
with `OperationOutcomeUnknown` (the VM is `Failed`), still never delivered,
so a cause that lasts is visible; a host that reports again still ends it.
A definite refusal (a current verified answer from an older agent, a Host
that is gone, being deleted or in another pool, a verified report without
the VM's entries, an agent's refusal, a changed or revoked entry) is held as
described above at once.

**Lab check** (two namespaces). A `MACOnly` or `Strict` entry gets an entry
label only on a host whose net helper enforces TAP filters (`network.nft`
set and working); a `None` entry cannot be granted to another namespace.
On a host without a working `nft`, a tenant VM can be authorised but never
placed. The anti-spoofing attacks themselves are checked by
`test/agent-lab/antispoof` (see its README). Define an `Untagged`/`None`
entry and a `MACOnly` entry granted to namespaces labelled `team=a`, on a
host without `network.nft`:

- a VM in the Provider's namespace on the `None` entry is created and boots
  on the bridge, with `NetworkAuthorized` `True` and `status.networks[]`
  recorded;
- a VM in an unlabelled tenant namespace on the `MACOnly` entry reports
  `NotGranted` and the Provider receives no call;
- labelling that namespace `team=a` makes it `Authorized`, but it stays
  unschedulable (no host reports the `MACOnly` entry's label) and nothing is
  sent to the Provider.

`GrantRevoked` needs a running tenant VM and cannot happen in a lab in this
release; a lost delivery and an agent's refusal cannot be produced on
demand. They are covered by the controller's envtest
(`internal/controller/virtualmachine_network_auth_envtest_test.go`), as are
`EntryChanged` and `HostCannotEnforce`.

## Status

Two status views show tenants what the catalogue gives them, without
showing any physical network, VLAN or anything of another namespace. Both
are written only when they change and carry no timestamps; a release build
does not write the VM's per-NIC state, and marks an attachment with a
`cloudHypervisor` block `Failed` (`DevelopmentBuildRequired`).

### `VirtualMachine` `status.networks[]`

Besides the recorded `name`, `catalogEntry` and `entryIdentity` (see
[entry identity](#resolution-namespace-grant-and-scheduling)), each NIC of a
created VM shows:

| Field | Source |
|---|---|
| `mac` | The MAC the VM holds a [claim](network-address-claims.md) on for the NIC; without the claim store, the MAC the host signed it configured. |
| `mtu` | The guest MTU the NIC was authorised with (the attachment's `cloudHypervisor.mtu`, or the entry's MTU). |
| `antiSpoof` | The anti-spoofing the host read back from the NIC's filter, in a signed answer the manager verified (`VMAnswer.network`, agent API 9 or later) for the VM's current placement. Never taken from the entry's definition. |
| `enforcement` | How current `antiSpoof` is (below). |
| `addresses[]` | Each configured address with its claim's `state` (below), sorted by address. |

`enforcement`:

| Value | Meaning |
|---|---|
| `Current` | The host's latest verified answer shows the NIC active, enforcing `antiSpoof`, at least as strong as its entry asks. |
| `Degraded` | That answer shows the NIC active with weaker enforcement than its entry asks (its filter is missing or not intact), or on another access VLAN than its entry's (or not exactly an access port of it): treat the NIC as unprotected; no address is shown `Authorized`. A `NICEnforcementDegraded` Warning event marks the change. |
| `Inactive` | That answer shows the NIC down, deny-all or absent: it forwards nothing. |
| `Stale` | No fresh verified answer was had for the VM's placement in the last 2 minutes (host or Provider unreachable, answer not verified, VM held for any reason): `antiSpoof` is the last verified value and may no longer hold. |
| `Unknown` | No verified answer shows the NIC's enforcement for its current placement (the VM has no hypervisor VM, its binding changed, or the host's agent is older than API 9; `antiSpoof` is then empty), or the NIC's entry does not resolve now (`EntryChanged`, `GrantRevoked`, ...), so what the host reads back cannot be compared with what the entry asks. |

The manager asks the VM's host again at most every 2 minutes per VM (at
once after a change of the VM's spec or binding), only while no operation
of the VM is in flight. An answer that does not verify is never shown: the
NIC goes `Stale`. Every reconcile of the VM, whatever it does (a hold, an
unreachable Provider, an operation in flight), ends by checking that a
fresh verified answer was had for the VM's current placement in the last 2
minutes; otherwise what was observed is shown `Stale` (or `Unknown`), and
no address stays `Authorized`. A manager that restarts has seen no answer
yet: it shows `Stale` until it gets one.

`addresses[].state`:

| State | Meaning |
|---|---|
| `Authorized` | The VM holds the address's claim, and the host's latest verified answer shows it in the NIC's `Strict` allow-set. |
| `Claimed` | The VM holds the claim; the host has not shown it enforced (always so on a `MACOnly` or `None` entry, which do not check source addresses). |
| `Conflict` | Another VM holds the address on the segment. Nothing names that VM or its namespace. |
| `Releasing` | The address was removed from the spec; its claim is held until the host proves it unused. |

**`None` provides no isolation.** A NIC with `antiSpoof: None` can send
with any source MAC or IP address on its segment. Its status says
`antiSpoof: None`, and the VM's `NetworkAuthorized` message names it as
having no anti-spoofing and no isolation; it is never presented as
isolated.

### `VMNetworkAttachment` status

For an attachment with a `cloudHypervisor` block only, the
`VMNetworkAttachment` controller writes, for each `cloudhypervisor`
Provider that a VM of the attachment's namespace uses it with,
`status.providerStatus["<provider namespace>/<provider name>"]`:

| `state` | `available` | Meaning |
|---|---|---|
| `Granted` | `true` | The entry exists, is valid and grants this namespace. For an entry with `antiSpoof: None`, the message says it has no anti-spoofing and no isolation. |
| `NotGranted` | `false` | The Provider or the entry does not grant this namespace (no entry of a segment that carries a `Strict` entry with `ipv6` prefixes or mixes `antiSpoof` modes is granted to another namespace). A Provider that does not grant the namespace (or, in another namespace, does not exist) is listed `NotGranted` whatever its type: nothing else about it is shown. |
| `EntryNotFound` | `false` | The Provider's `HostPool` has no catalogue entry of that name. |
| `EntryInvalid` | `false` | The entry fails validation; the administrator must correct it. |

`id` is the entry name, `message` is fixed per state, and `lastUpdated` is
never set. `ready` is `true` when the entry is available on every listed
Provider, with `phase` `Ready` (`Failed` otherwise, `Pending` while no VM
uses the attachment with a `cloudhypervisor` Provider, or while its VMs use
more than 32 Providers, of which only the first 32 are listed, reason
`TooManyProviders`), and the `Validated` condition gives the reason. `connectedVMs`, `ipAllocations` and
`availableOn` are not populated. The status of any other attachment is not
written.

## Compatibility

- **Existing `HostPool`s**: name-only items are unchanged, and every new rule
  holds for them. The new 128-item cap applies to `spec.networks` writes; on
  Kubernetes 1.30 or later (CRD validation ratcheting), a stored `HostPool`
  with more items can still be updated as long as `spec.networks` is left
  unchanged.
- **Existing `VMNetworkAttachment`s**: no new rule applies without a
  `cloudHypervisor` block; the top-level `mtu` keeps its default and meaning.
  Only an attachment with a `cloudHypervisor` block gets a status
  ([above](#vmnetworkattachment-status)); the manager needs
  `vmnetworkattachments/status` (in the chart's manager role).
- **Existing `VirtualMachine`s**: `ipAddress`/`prefix` keep their meaning for
  every Provider; `addresses` is absent.
- **A stored entry with a `consumerNamespaceSelector` on a segment that
  carries a `Strict` entry with `ipv6` prefixes or mixes `antiSpoof` modes**
  (admitted before the rule existed): it stays usable by the `HostPool`'s
  namespace, and by no other one (`SegmentSingleNamespace`). Running VMs of
  other namespaces are not stopped and **keep their exposure until they
  stop**: find them and stop or recreate them as described in
  [Sharing a segment between namespaces](#sharing-a-segment-between-namespaces). A write
  that leaves `spec.networks` unchanged (finalizers, labels, status) is
  admitted. The webhook ratchets the entry, but `spec.networks` is one list,
  so the CEL rule can refuse any other change of `spec.networks` until the
  selectors are removed (or the segment's entries are made sharable): do it
  in that same change.
- **Running VMs on an IPv4-only `Strict` entry** (or on a `Strict` NIC with
  no IPv6 address) lose all IPv6, link-local included, when their host's net
  helper is upgraded: the filter an older helper installed reads back as not
  the one the new helper renders, so the new helper installs the new filter
  at its start (or sets the TAP down until the agent's next reconcile
  brings it back up with it). Guests that relied on IPv6 link-local there
  (for example IPv6 router discovery) need an entry with `ipv6` prefixes and
  an IPv6 address.
- **No new defaults** on existing fields: reading an existing object
  materialises no new field. The only new default is
  `macPolicy.tenantSupplied: Deny`, inside a `macPolicy` block an
  administrator adds.
- **CRD downgrade**: an older CRD prunes the new fields on the next write of
  each object.

## See also

- [`examples/hostpool-network-catalog.yaml`](../examples/hostpool-network-catalog.yaml)
- [clustered-provider-inventory.md](clustered-provider-inventory.md) (`Host` and `HostPool`)
- [cross-namespace-references.md](cross-namespace-references.md) (`consumerNamespaceSelector` semantics)
