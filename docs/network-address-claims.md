# Network address claims (development builds only)

A `NetworkAddressClaim` (`infra.virtrigaud.io/v1beta1`, cluster-scoped, short
name `nac`) records that one VirtualMachine owns one IP address or MAC on one
network segment of the [network catalogue](network-catalogue.md) of a
`cloudhypervisor` Provider. It is the source of truth for address ownership:
an address is to be authorised on a NIC only while its VM holds its claim.

> **Status.** The kind, its admission policy, the claim store, the claim
> controller and the VirtualMachine controller's claims (see
> [Claims of a VirtualMachine](#claims-of-a-virtualmachine)) are
> implemented, and so is the `claim_release` recovery action that releases
> `Orphaned` claims on their host's signed proof (see
> [Releasing an orphaned claim](#releasing-an-orphaned-claim)).
> Every install has the CRD; only a development manager (built with the
> `virtrigaud_dev` tag and started with `--dev-network-claims`) acts on
> claims. A release manager refuses that flag.

## The claim

| Field | Meaning |
|---|---|
| `spec.type` | `IPv4`, `IPv6` or `MAC` |
| `spec.segment.physicalNetwork`, `spec.segment.vlanID` | The uniqueness domain: an IP address is unique per physical network and access VLAN (absent: untagged), a MAC per physical network (never a `vlanID`). Uniqueness is cluster-wide, across entries and Providers. |
| `spec.address` | The canonical address: dotted IPv4, RFC 5952 IPv6, or a lower-case colon-separated MAC |
| `spec.owner` | The holder: the VM's `uid`, `namespace` and `name`, its host `binding` (`host` and the 32-hexadecimal binding `id`), the NIC (`interface`, a `spec.networks[].name`), and `hostRef`: the binding Host's `namespace` and its Provider's uid (`providerUID`), recorded by the manager when it creates the claim (a Host name is unique only per namespace). Claims made by an earlier manager have no `hostRef` |
| `status.phase` | `Reserved`, `InUse`, `Releasing`, `Orphaned` or `Released` (empty: `Reserved`) |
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
  changed since never applies. The manager first records phase `Released`,
  then deletes the claim, then removes its finalizer. **Only a deleted claim
  in phase `Released` loses its finalizer.** A claim deleted any other way
  (by someone while the admission policy was absent, or by the API server
  when the CRD is deleted) keeps its finalizer, and so keeps its address
  taken; the manager reports it (Warning event `NetworkClaimUnreleasedDelete`,
  metric `virtrigaud_network_claims_unreleased_deletes_total`) and never
  marks it `Released` afterwards. A `Released` claim is never adopted again;
  a manager that restarts after the mark completes the release.

Nothing is kept in memory: a manager that restarts between any two steps
finds the claims as the API server holds them (a claim created without its
first status write counts as `Reserved` and is adopted by its VM's next
pass).

### Release table

| Phase | Situation | Action |
|---|---|---|
| `Reserved` | its VM is gone, or no longer wants it | released (nothing carrying it was sent) |
| `InUse` | its VM no longer wants it | `Releasing` |
| `Releasing` | signed proof from the claim's binding that the VM is deleted on its host, or that no active NIC there carries the address in its enforced allow-set (no attempt in flight, no pending host); or the VM was never placed | released |
| `Releasing` | no such proof | held (`holdReason`) |
| `InUse`, `Releasing` | its VM object is gone, or the name now holds another VM | `Orphaned` (`OwnerGone`), Warning event `NetworkClaimOrphaned`, metric `virtrigaud_network_claims_orphaned_total` (once per claim, whichever controller orphans it: the VirtualMachine controller when the VM is deleted without proof, or the claim controller when it finds the owner gone) |
| `Orphaned` | an approved `claim_release` recovery request whose claims' host signs, fresh, that the VM's placement of the claims' binding is deleted | released |
| `Orphaned` | anything else | kept: never released, never reused |
| `Released` | any | deleted and finalized (a release resumed) |
| any but `Released`, deleted | any | finalizer kept, Warning event, metric |
| any | a delete by anyone but the manager | refused by the admission policy |

An orphaned address is never released or reused automatically: a VM deleted
with orphan-on-delete, or force-deleted, may still run on a host the manager
cannot reach. Only an approved `claim_release` recovery request releases it,
with a signed answer of its host that the VM is gone (see
[Releasing an orphaned claim](#releasing-an-orphaned-claim)).

In this release the claim controller applies the rows for a gone owner and
completes the releases the manager recorded; the rows that need the VM's signed
host answers come with the VirtualMachine controller's use of claims.

## Claims of a VirtualMachine

A development manager started with `--dev-network-claims` claims, for each
NIC of a `cloudhypervisor` VM authorised on the catalogue, its MAC (on the
entry's physical network) and each configured address (`ipAddress`,
`addresses[]`, on the entry's segment):

1. **Binding.** When the VM is first placed, a binding id is drawn and
   recorded as `status.placement.pendingBindingID` in the same
   `resourceVersion`-checked write as its pending host; its first Create
   attempt records it as `status.placement.bindingID`. Every claim is bound
   to the VM's uid, that host and binding id, and the NIC.
2. **Order.** The claims admission policy is verified; the claims are
   acquired; they are marked `InUse`; then the attempt is recorded; then the
   request is sent. A failure at any step sends nothing
   (`ClaimStoreUnavailable`), and a manager that restarts in between finds
   the claims and continues (a `Reserved` claim is adopted).
3. **What is sent.** The network authorisation inside the signed Create,
   power-on or reboot carries each NIC's MAC and addresses **from the held
   claims only**. The MAC is the tenant's `macAddress` (on an `Allow` entry)
   or the MAC the host derives from the VM; when another VM holds that
   derived MAC, the next of three alternate derivations is used (a Create
   only; a power-on keeps the MAC the NIC was created with).
4. **Redelivery.** A stored request delivered again (its host signs it has
   no record of it) or adopted from an earlier manager term goes ahead only
   while the VM still holds its claims `InUse` for that attempt's binding,
   and only with exactly those MACs and addresses.
5. **Release.** When the VM is deleted, the claims of a binding are released
   only with proof: the host signs that the VM's placement of that binding
   is deleted, or that no Create of it was ever performed. Until then the VM
   keeps its finalizer (for example while its host is unreachable). A
   `virtrigaud.io/force-delete` while the host is reachable still sends the
   signed Delete and releases the claims on the host's answer. A VM removed
   without that proof (`virtrigaud.io/orphan-on-delete`, or a force-delete
   while the host cannot be reached) leaves its sent claims `Orphaned` (hold
   reason `OwnerGone`): the address stays taken, because the old VM may still
   run on its host. A claim never sent (`Reserved`) is released.
   These two annotations are never blocked by the claims: when the claims
   admission policy cannot be verified, the VM is released and the claim
   controller orphans its sent claims once the policy is back.
   The "never performed" proof is never used for a VM whose host was
   recorded because its own domain was found there (a re-attach): its claims
   are orphaned instead. A VirtualMachine status that is edited or restored
   from a backup can hide that, as it can hide an attempt record; restoring
   VM status is not supported while claims are in use.
6. **A pending host that moved.** When the VM's pending host changes before
   any Create attempt is recorded, the claims made for the previous host
   are released (nothing was sent under them) and claimed again for the new
   one. When an attempt was recorded, or the host was a re-attach, they are
   kept and the VM is held `ClaimHeldByPreviousBinding`.
7. **MAC ranges.** Derived MACs start with `02:` and the host side of a
   NIC's TAP with `fe:`; a tenant `macAddress` may start with neither
   (`MACNotPermitted`), so it can never be another VM's derived MAC. The
   host agent admits a `02:` MAC only as one of the VM's own derivations.

### Releasing an address a running VM no longer wants

When an address is removed from a living VM's spec (or a claim is otherwise
no longer wanted for the VM's current binding), its claim goes `Releasing`
and is released only when the VM's host proves it unused: the manager asks
the host (an agent of API version 9 or later) for a fresh signed answer
about the VM's placement with the state of its NICs, as the host reads them
back from each NIC's filter (`VMAnswer.network`). The claim is released when
no active NIC carries it:

- a NIC that is not active (its TAP is down, its filter deny-all, or it is
  absent) carries nothing;
- an active `Strict` NIC carries exactly the addresses of its enforced
  allow-set;
- an active `MACOnly` or `None` NIC may send from any address, so it may
  carry any address (and, `None`, any MAC).

Until then the claim is held: `StillAuthorised` while the host shows it in
an active allow-set (or the NIC enforces less than `Strict`),
`OperationInDoubt` while an operation of the VM is in flight or a create is
pending, `HostUnreachable` while no such answer can be had. A running NIC's
allow-set is never narrowed in place: the address is released once the VM
stops (its NIC is then not active) or is recreated, and the next power-on
carries only the addresses the VM still wants. The host's answer is a
statement of what it enforces now, never of what it was asked for.

A VM's `status.networks[].addresses[]` shows each configured address's
claim (`Authorized`, `Claimed`, `Conflict` with no name of the other VM, or
`Releasing`), and `status.networks[].mac` the MAC the NIC holds a claim on;
see [the VM's per-NIC status](network-catalogue.md#virtualmachine-statusnetworks).

Without `--dev-network-claims`, nothing is claimed: a VM whose NICs use only
the derived MAC is created as before, and one with a tenant MAC or a
configured address is refused `ClaimStoreUnavailable` with nothing sent.

### Releasing an orphaned claim

An `Orphaned` claim carries the condition `RecoveryRequired` (`True`, reason
`OwnerGone`), whose message names the way out: a `claim_release`
[fencing recovery request](fencing-recovery-requests.md#orphaned-network-address-claims)
naming the claims (name and uid), their owner uid, their binding id and, as
its one host, the binding's host, filed in the namespace of the claims'
`hostRef` against the Provider of its `providerUID` (a claim without
`hostRef` is never released this way). A requester and a distinct approver file
and approve it; the manager releases the claims only when the claims' host
signs, for a request made after the claims were read `Orphaned` and at most 2
minutes before the release, that the VM's placement of that binding is
`DELETED` (its VM tombstone). It writes the release to the Provider's
authority log (the request, its approvers, the claims and the proof's
digest) before it changes any claim, then releases each claim with
`resourceVersion` and uid preconditions.

Nothing else releases an orphaned claim: not a host that is unreachable,
quarantined, revoked or retired (its VMs keep running on the network), not a
placement the host still signs present (`PRESENT`, `CREATING`,
`OTHER_BINDING`) or does not know (`NO_RECORD`), and not a NIC on an
`antiSpoof: None` entry (which enforces nothing). A `DELETED` answer exists
only if the host completed a Delete of that placement: a Delete the host
completed while the manager could not reach it, followed by a force-delete of
the VirtualMachine, or the host's own Delete of the placement carried out by an
approved `placement_delete` recovery request. After `orphan-on-delete` the host
keeps the VM running and signs `PRESENT`: file a `placement_delete` for the
gone VM's placement first (it may stop the VM only when the approved request
says `whenRunning: Stop`), and once it is `Completed` the host signs the
placement `DELETED` and the `claim_release` completes on that answer (see
[Placements of a gone VirtualMachine](fencing-recovery-requests.md#placements-of-a-gone-virtualmachine)).
The `placement_delete` never releases claims itself. The requests need a
development manager with the fencing authority, an external authority log,
per-host agent enrolment (an agent of API version 11 or later, development
build, for `placement_delete`) and `--dev-network-claims`.

A `claim_release` that waits for such an answer says which of the two it is: file a
`placement_delete` (`PRESENT`, `CREATING`), or no placement to delete (`NO_RECORD`,
`OTHER_BINDING`), see the limitations.

### Known limitations

- An `Orphaned` claim whose host signs the placement `NO_RECORD` (its records
  are gone) or `OTHER_BINDING`, whose host's tombstone was pruned, or whose host is quarantined,
  revoked, retired or cannot be reached stays `Orphaned`, its address taken:
  no `DELETED` answer can be had. An operation the host holds with its
  outcome unknown (a launch, or a `placement_delete`'s own Delete) keeps the
  placement until an `operation_reinspect` or `operation_release` settles it,
  in the gone-VM form once the VirtualMachine object is gone (see
  [fencing-recovery-requests.md](fencing-recovery-requests.md#when-the-virtualmachine-is-gone)).
  Prefer a plain delete over the two annotations whenever the host can be
  reached.

## Who may write claims

Only the manager. With `experimental.networkClaims.enabled` the chart renders
the ValidatingAdmissionPolicy `virtrigaud-network-claims` and its binding
(Kubernetes 1.30 or later; rendering fails otherwise): every create, update
(metadata, spec or status) and delete of a claim by anyone but the manager's
ServiceAccount is refused, **cluster administrators included**. Only removing or
changing the policy or its binding gets around it.

| Values | Renders |
|---|---|
| Helm: `experimental.networkClaims.enabled: true` and `developmentBuild: true` | The manager's ClusterRole and binding (claims `get`, `list`, `watch`, `create`, `update`, `delete`; `networkaddressclaims/status` `update`, `patch`; `networkaddressclaims/finalizers` `update`; `get` on the policy and its binding by name), the policy and its binding, the opt-in ClusterRole `virtrigaud-network-claims-viewer` (`get`, `list`, `watch`, bound to nobody), and `--dev-network-claims` on the manager |

No role is aggregated to `edit`, `admin` or `view`: tenants cannot read or
write claims. Claim events and messages name no other tenant's object.

The default manager role (`config/rbac/role.yaml`, applied by
`config/default`) grants nothing on claims. A kustomize install that wants
them applies the opt-in overlay `config/rbac/network-claims` as a whole: the
same grants, the policy and its binding, and the viewer role (see its
README).

The manager changes no claim (no release, orphaning or finalizer removal)
unless the installed policy and binding are exactly the ones expected for its
own identity (failure policy `Fail`, same rules and validation, `Deny`,
nothing narrowed; checked through the API server at most every 30 seconds).
While they are missing or differ it logs, records the Warning event
`NetworkClaimPolicyUnverified` and the metric
`virtrigaud_network_claims_policy_unverified_total`, and retries every
minute. Someone who can write claims while the policy is absent can still
forge the `Released` mark; keep the policy installed whenever claims exist.

## Upgrades and downgrades

- Deleting the `NetworkAddressClaim` CRD deletes the claims without the
  manager's release mark: they keep their finalizers, so the CRD deletion
  does not complete until an administrator removes them by hand, which
  discards all knowledge of who owns which address. Do not remove or
  downgrade the CRD while Cloud Hypervisor VMs use catalogue entries.
- Turning `experimental.networkClaims` off removes the policy but leaves the
  claims: a claim deleted meanwhile keeps its finalizer and its address.
- A manager without `--dev-network-claims` ignores claims and leaves them
  untouched.
