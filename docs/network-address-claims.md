# Network address claims (development builds only)

A `NetworkAddressClaim` (`infra.virtrigaud.io/v1beta1`, cluster-scoped, short
name `nac`) records that one VirtualMachine owns one IP address or MAC on one
network segment of the [network catalogue](network-catalogue.md) of a
`cloudhypervisor` Provider. It is the source of truth for address ownership:
an address is to be authorised on a NIC only while its VM holds its claim.

> **Status.** This release adds the kind, its admission policy, the claim
> store and the claim controller. The VirtualMachine controller does **not**
> acquire claims yet: a configured address is still only checked against the
> entry's policy, and a tenant-supplied MAC is still refused with
> `ClaimStoreUnavailable`. The recovery action that releases orphaned claims
> is not implemented yet either: an `Orphaned` claim stays until it is.
> Every install has the CRD; only a development manager (built with the
> `virtrigaud_dev` tag and started with `--dev-network-claims`) acts on
> claims. A release manager refuses that flag.

## The claim

| Field | Meaning |
|---|---|
| `spec.type` | `IPv4`, `IPv6` or `MAC` |
| `spec.segment.physicalNetwork`, `spec.segment.vlanID` | The uniqueness domain: an IP address is unique per physical network and access VLAN (absent: untagged), a MAC per physical network (never a `vlanID`). Uniqueness is cluster-wide, across entries and Providers. |
| `spec.address` | The canonical address: dotted IPv4, RFC 5952 IPv6, or a lower-case colon-separated MAC |
| `spec.owner` | The holder: the VM's `uid`, `namespace` and `name`, its host `binding` (`host` and the 32-hexadecimal binding `id`), and the NIC (`interface`, a `spec.networks[].name`) |
| `status.phase` | `Reserved`, `InUse`, `Releasing` or `Orphaned` (empty: `Reserved`) |
| `status.holdReason` | Why a `Releasing` or `Orphaned` claim is held: `HostUnreachable`, `OperationInDoubt`, `StillAuthorised` or `OwnerGone` |

The whole `spec` is immutable (CRD validation): a claim never passes to
another VM, NIC or binding. A VM re-placed on a new binding takes new claims
once the old ones are released.

The owner is recorded in the spec, not as an `ownerReference`: garbage
collection must never release an address. The claim carries the label
`network.virtrigaud.io/owner-uid` and the finalizer
`network.virtrigaud.io/claim`.

### The name is the ownership decision

A claim's name is derived from its key, so two claims for one address are the
same object, and the API server lets exactly one create succeed:

```
<t>-<first 32 hex characters of SHA-256(key)>      t = ip4 | ip6 | mac
key = "virtrigaud-claim/1" NUL type NUL physicalNetwork NUL (vlanID in decimal | "-") NUL address
```

For example, IPv4 `192.0.2.10` on physical network `physnet-a`, VLAN 120, is
`ip4-0b961f76f8adead3c19f1145125efba2`:

```sh
printf 'virtrigaud-claim/1\0%s\0%s\0%s\0%s' IPv4 physnet-a 120 192.0.2.10 | sha256sum | cut -c1-32
```

The manager checks every claim it reads: an object whose name is not the
name of its own key (a hand-made object, or a digest collision) is never
acted on (event `NetworkClaimCollision`).

## How the manager decides

Ownership is decided only through authoritative API operations:

- **Acquire**: the manager creates each wanted claim under its name, in name
  order (so two VMs wanting overlapping sets cannot hold each other off
  forever). `AlreadyExists` is resolved by a read from the API server (never
  from the informer cache): the claim is held when it names the same VM uid,
  binding and NIC; otherwise the first claim wins, the acquisition stops and
  the claims it created that are still `Reserved` are deleted again. A
  running VM's claim is never taken over. A claim that is being deleted also
  answers `AlreadyExists`, so there is no window in which two VMs hold one
  address. Any other API error means nothing is sent.
- **InUse before send**: before a request that carries a claim may reach a
  host, its status must be written `InUse`, with the `resourceVersion` of a
  fresh read. A manager working from a stale read fails here with a conflict
  and sends nothing.
- **Release**: every delete and status change carries the `resourceVersion`
  of the read it was decided on, so a decision taken on an object that has
  changed since never applies.

Nothing is kept in memory: a manager that restarts between any two steps
finds the claims as the API server holds them (a claim created without its
first status write counts as `Reserved` and is adopted by its VM's next
pass).

### Release table

| Phase | Situation | Action |
|---|---|---|
| `Reserved` | its VM is gone, or no longer wants it | deleted (nothing carrying it was sent) |
| `InUse` | its VM no longer wants it | `Releasing` |
| `Releasing` | signed proof from the claim's binding that the VM is deleted on its host, or that no NIC there still authorises the address; or the VM was never placed | deleted |
| `Releasing` | no such proof | held (`holdReason`) |
| `InUse`, `Releasing` | its VM object is gone, or the name now holds another VM | `Orphaned` (`OwnerGone`), Warning event `NetworkClaimOrphaned`, metric `virtrigaud_network_claims_orphaned_total` |
| `Orphaned` | anything but an approved recovery request | kept: never released, never reused |
| any | a delete by anyone but the manager | refused by the admission policy |

An orphaned address is never released or reused automatically: a VM deleted
with orphan-on-delete, or force-deleted, may still run on a host the manager
cannot reach. Only an approved recovery request (see
[fencing recovery requests](fencing-recovery-requests.md)), with fencing or
quarantine evidence of the old host or a signed answer that the VM is gone,
will release it; that action is not implemented yet.

In this release the claim controller applies the rows for a gone owner and
finishes deletes the manager started; the rows that need the VM's signed
host answers come with the VirtualMachine controller's use of claims.

## Who may write claims

Only the manager. With `experimental.networkClaims.enabled` the chart renders
the ValidatingAdmissionPolicy `virtrigaud-network-claims` and its binding
(Kubernetes 1.30 or later; rendering fails otherwise): every create, update
(metadata, spec or status) and delete of a claim by anyone but the manager's
ServiceAccount is refused, **cluster administrators included**. Only removing or
changing the policy or its binding gets around it.

| Values | Renders |
|---|---|
| `experimental.networkClaims.enabled: true` and `developmentBuild: true` | The manager's ClusterRole and binding (claims `get`, `list`, `watch`, `create`, `update`, `delete`; `networkaddressclaims/status` `update`, `patch`; `networkaddressclaims/finalizers` `update`; `get` on the policy and its binding by name), the policy and its binding, the opt-in ClusterRole `virtrigaud-network-claims-viewer` (`get`, `list`, `watch`, bound to nobody), and `--dev-network-claims` on the manager |

No role is aggregated to `edit`, `admin` or `view`: tenants cannot read or
write claims. Claim events and messages name no other tenant's object.

`netclaim.CheckPolicy` verifies that the installed policy and binding are
exactly the ones the chart renders for the manager (failure policy `Fail`,
same rules and validation, `Deny`, nothing narrowed). The VirtualMachine
controller's use of claims (not in this release) acquires no claim while it
fails.

## Upgrades and downgrades

- Deleting the `NetworkAddressClaim` CRD deletes every claim, and with them
  all knowledge of who owns which address. Do not remove or downgrade the CRD
  while Cloud Hypervisor VMs use catalogue entries.
- A manager without `--dev-network-claims` ignores claims and leaves them
  untouched.
