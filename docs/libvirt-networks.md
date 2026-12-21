# libvirt: a VM's networks and static IP settings

How the entries of a `VirtualMachine`'s `spec.networks` reach a libvirt
domain and its guest: the interface each entry becomes, and how its static IP
settings (`ipAddress`, `prefix`, `gateway`, `dns`) are applied. Code:
`internal/providers/libvirt/guest_network.go` (the plan),
`internal/providers/nocloudnet/` (validation and rendering, shared with the
Proxmox provider), `createVMWithCloudInit` and
`generateNetworkInterfacesXMLFor` in `internal/providers/libvirt/provider_virsh.go`.

Before this change the libvirt provider dropped the static IP settings
without an error (issue #696): the guest got whatever its image and user-data
configured, usually DHCP.

## The interfaces

Entry `i` of `spec.networks` becomes interface `i` of the domain, in order.
With a `networkRef`, the `VMNetworkAttachment`'s `spec.network.libvirt` block
sets it: `bridge.name` gives a `type='bridge'` interface, `networkName` a
`type='network'` one (a libvirt-managed network), and `model` the NIC model
(`virtio` when unset). An entry with neither, or without a `networkRef`, gets a
`type='user'` interface (QEMU user networking). A VM with no entry gets one
`type='user'` interface.

## Static IP settings

When **any** entry sets `ipAddress`, `prefix`, `gateway` or `dns`, the
provider writes a `network-config` file (cloud-init NoCloud, version 2) into
the VM's seed ISO, next to the user-data and meta-data. This happens on both
create paths: with the VM's own user-data and with the provider's default one
(no `spec.userData`). For example, one static entry and one without IP
settings:

```yaml
# Rendered by VirtRigaud from the VirtualMachine's spec.networks.
ethernets:
  eth0:
    addresses:
    - 192.0.2.10/24
    match:
      macaddress: 52:54:00:3a:9c:01
    nameservers:
      addresses:
      - 192.0.2.53
    routes:
    - to: 0.0.0.0/0
      via: 192.0.2.1
    set-name: eth0
  eth1:
    dhcp4: true
    dhcp6: true
    match:
      macaddress: 52:54:00:7e:15:c2
    set-name: eth1
version: 2
```

- **Matched by MAC.** Guest interface names are not predictable, so each entry
  is matched by its interface's MAC address. libvirt would choose the MACs only
  when the domain is defined, after the seed is built, so the provider chooses
  them first: a random address in QEMU's `52:54:00` range, different from every
  other interface of the VM. It writes the same MAC into the domain XML
  (`<mac address='...'/>`) and into the `network-config`.
- **Named `eth<i>`.** Entry `i` is named `eth<i>` and the guest interface is
  renamed to it (`set-name`), as the Proxmox provider does.
- **Static entries** get the address with its prefix and, with a `gateway`, a
  default route through it (`0.0.0.0/0`, or `::/0` for IPv6).
- **Entries without `ipAddress`** get `dhcp4: true` and `dhcp6: true`, as the
  provider's default meta-data asks for, so a dual-stack network keeps DHCPv6
  on them. A `network-config` replaces cloud-init's own fallback (DHCP on the
  first NIC), so every interface is listed. A static entry gets no DHCP of
  either family. (Proxmox writes `dhcp4: true` only.)
- **DNS servers** are per interface: each entry's own `dns` (comma-separated)
  becomes that interface's `nameservers`. A `dns` on an entry without
  `ipAddress` is applied to that DHCP interface. (On Proxmox the servers of all
  entries are given to every NIC, because PVE's `nameserver` is VM-wide.) No
  search domain is set; the CRD has none.

**A VM that sets none of these fields is created as before**: no
`network-config`, and libvirt chooses the MACs.

The `network-config` replaces the network settings in the seed's meta-data
(DHCP on a list of common interface names). cloud-init applies it on the
guest's first boot as that instance and writes it into the guest's own network
configuration (netplan, NetworkManager, ...), so the address stays the same
after a reboot.

**The same path runs on a clustered libvirt Provider**: the create runs on
the host the VM is scheduled to, with the same plan and the same seed.

### Your user-data

The provider never edits the user-data: it is written into the seed as it is,
and the `network-config` is a separate file in the same seed. This is what the
Proxmox provider does too. cloud-init does not take network configuration from
user-data, so the two do not conflict inside cloud-init. But user-data that
configures the network itself, for example by writing a netplan file with
`write_files` and running `netplan apply` (the workaround for this issue),
still runs, after the `network-config` has been applied. Both then reach the
guest, and the guest's own rules decide which wins (netplan, for example,
reads its files in name order). Remove such a workaround from the user-data
when you set the fields.

### What is refused

A setting the provider cannot apply is refused as `InvalidSpec` before anything
is written on a host (`ValidationError` on the `VirtualMachine`). A clustered
Provider refuses it before a host is leased. A single-host Provider first checks
for the VM's own domain, so a create re-sent after the domain was defined (its
`status.id` write lost) binds that domain instead of being refused. The message
names the entry's index and the rule, never the value:

- `ipAddress` is not a unicast address (not `0.0.0.0`, loopback, multicast, an
  IPv4-mapped IPv6 address or a zoned address);
- `ipAddress` has **no prefix length** (1 to 32, or 1 to 128 for IPv6), or is
  written as `address/prefix` with a `prefix` that disagrees. The CRD allows an
  `ipAddress` without `prefix`; libvirt, like Proxmox, refuses it;
- `gateway` is not a unicast address of the same family as `ipAddress`;
- a `dns` entry is not an IP address. A hostname, or a space-separated list, is
  refused; the list is comma-separated;
- `prefix` or `gateway` is set on an entry **without** `ipAddress`: there is no
  address to apply them to. (Proxmox ignores them on such an entry.)

The rules for `ipAddress`, `prefix`, `gateway` and `dns` are the same code as
on Proxmox (`nocloudnet.ParseIPSettings`).

A create that needs a `network-config` also fails, retryably, when the default
seed cannot be built. Without IP settings, a default seed that cannot be built
is logged and the VM is created without it, as before.

**IPv6.** The provider renders IPv6 addresses and routes, but the
`VirtualMachine` CRD does not let one reach it yet: `ipAddress` and `gateway`
are IPv4-only patterns and `prefix` is at most 32. `spec.networks[].addresses`
is for `cloudhypervisor` Providers only.

## Clones

A clone gets fresh MACs (see [libvirt clones](libvirt-clones.md)). The
`network-config` of a source VM created with static IP settings holds the
source's addresses, matched by the source's MACs: copied as it is, it would
match none of the clone's interfaces. A clone of such a source gets, in place
of it, DHCP (`dhcp4` and `dhcp6`) on every one of its interfaces, matched by
the clone's own MACs (logged). The provider does not apply a clone's `customization.networks`. A
`network-config` the provider did not render (one starting without the line
`# Rendered by VirtRigaud from the VirtualMachine's spec.networks.`) is carried
to the clone as it is.

## Limits

- **cloud-init is required.** The settings reach the guest only through
  cloud-init's NoCloud datasource. An image without cloud-init (or with the
  NoCloud datasource disabled) ignores them.
- **Applied once, at the first boot.** The seed is built at create.
  Changing `ipAddress`, `prefix`, `gateway` or `dns` on an existing VM does not
  change its seed or the guest; the manager does not report that today.
- **QEMU user networking.** On a `type='user'` interface (an entry without a
  bridge or libvirt network), QEMU's built-in network decides which addresses
  work (by default `10.0.2.0/24`, gateway `10.0.2.2`).
- **`spec.networks[].macAddress`** is not sent to the provider: the provider
  chooses the MACs.
