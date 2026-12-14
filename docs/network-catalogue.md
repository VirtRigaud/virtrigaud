# Network catalogue (Cloud Hypervisor, development builds)

> **Status: API and host report only.** This page describes the network
> catalogue API: new optional fields on `HostPool`, `VMNetworkAttachment` and
> `VirtualMachine`, their CRD validation, the `vhostpool.kb.io` admission
> webhook, and the labels the manager derives from each host's signed network
> report ([`Host.status.reportedLabels`](#hoststatusreportedlabels)). **No
> controller acts on the tenant fields yet.** Nothing resolves a catalogue
> entry for a VM, checks a namespace grant, schedules on an entry, claims an
> address or enforces anti-spoofing, and the `cloudhypervisor` Provider does
> not read `spec.network.cloudHypervisor` or `spec.networks[].addresses`.
> Those come in later changes. The fields are additive: existing objects and the vSphere,
> libvirt and Proxmox Providers are unaffected.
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
| `consumerNamespaceSelector` | The namespaces, other than the `HostPool`'s own, whose attachments may name the entry, with the semantics of the Provider's [`spec.consumerNamespaceSelector`](cross-namespace-references.md): unset, only the `HostPool`'s namespace; `{}`, every namespace; otherwise the namespaces whose labels match. |

To change an immutable field, add a new entry and move VMs to it. The address
policy, MAC policy and namespace grant can be changed; entries can be added
and removed; a descriptive item can become a catalogue entry.

### Anti-spoofing modes

| Mode | What the host will enforce on each NIC of the entry |
|------|-----------------------------------------------------|
| `None` | Nothing. **It provides no isolation**, not even between VMs of one namespace: a VM can send frames with any source MAC or IP address and impersonate any other VM or host on the segment. Do not use it where isolation matters. Allowed only on an entry with no `consumerNamespaceSelector` (the Provider's namespace only), so it is never granted to tenants. |
| `MACOnly` | The source MAC, the ARP sender MAC and the IPv6 neighbour-discovery link-layer options; drops DHCP server, router advertisement, redirect and router messages from the VM, VLAN-tagged frames, and ethertypes outside an allow-list. IP source addresses are not checked. |
| `Strict` | `MACOnly` plus IP source addresses: only the VM's claimed static addresses (and its EUI-64 IPv6 link-local address). Needs at least one `ipv4` or `ipv6` prefix. A VM with no static address cannot send IP traffic. |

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
  with at least one prefix; `vlanID` required for `Access`, forbidden for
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
- the shape and immutability rules of the CRD hold, with the entry named in the
  refusal.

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
| `entry.net.virtrigaud.io/<entry>: "true"` | the entry is valid (the webhook's checks), its physical network is ready, its segment is available (an `Access` VLAN in the host's allow-list on a bridge that filters VLANs, or `Untagged` on one that does not), the host's MTU equals the entry's, and the host reports every protection the entry's `antiSpoof` needs (`MACOnly`: `antispoof-mac`; `Strict`: `antispoof-mac`, plus `antispoof-ipv4` with IPv4 prefixes and `antispoof-ipv6` with IPv6 prefixes; `None`: none) |

The labels come only from the verified report, never from `Host.spec.labels`.
They are replaced as a whole on each heartbeat that verifies a fresh answer,
removed on any heartbeat that does not (no answer, a refused answer, an
unreachable Provider, a revoked or expired host, an agent that does not report
its network), and recomputed when the `HostPool` changes.

In this release the agent reports one physical network, on the untagged
segment only, and **no anti-spoofing capability** (it enforces none), so only
`Untagged` entries with `antiSpoof: None` can be labelled. `None` provides no
isolation (see [Anti-spoofing modes](#anti-spoofing-modes)). The scheduler does
not read these labels yet. See
[Network state](operation-grants-wire-shape.md#network-state) for the wire
format.

## Compatibility

- **Existing `HostPool`s**: name-only items are unchanged, and every new rule
  holds for them. The new 128-item cap applies to `spec.networks` writes; on
  Kubernetes 1.30 or later (CRD validation ratcheting), a stored `HostPool`
  with more items can still be updated as long as `spec.networks` is left
  unchanged.
- **Existing `VMNetworkAttachment`s**: no new rule applies without a
  `cloudHypervisor` block; the top-level `mtu` keeps its default and meaning.
- **Existing `VirtualMachine`s**: `ipAddress`/`prefix` keep their meaning for
  every Provider; `addresses` is absent.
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
