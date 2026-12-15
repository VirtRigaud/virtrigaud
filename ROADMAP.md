# Roadmap

This roadmap lists the areas VirtRigaud is working on and the areas where
contributions are especially welcome. It is based on the open
[issues](https://github.com/VirtRigaud/virtrigaud/issues), the
[ADRs](docs/adr/README.md) and the work on `main`. It contains no dates or
release commitments: priorities change as work is done and as users report
needs. To propose a change to the roadmap, open an issue.

## Current focus

- **Clustered Cloud Hypervisor provider.** A clustered provider for Cloud
  Hypervisor hosts, in which a lightweight per-host agent carries out VM
  lifecycle operations, with host enrolment, signed host answers and
  host-scoped fencing. It is available in development builds only
  ([docs/clustered-agent-provider-development.md](docs/clustered-agent-provider-development.md)).
- **Clustered libvirt provider.** Correctness of placement and resource
  accounting in clustered pools, including resize reservations
  ([#468](https://github.com/VirtRigaud/virtrigaud/issues/468),
  [#473](https://github.com/VirtRigaud/virtrigaud/issues/473)), and routing of
  the remaining operations to the VM's host
  ([ADR-0007](docs/adr/0007-clustered-orchestrator-provider.md)).
- **Native libvirt client.** Replacing the libvirt provider's `virsh` over SSH
  with a pure-Go client, gated on a shadow comparison of reads
  ([ADR-0008](docs/adr/0008-libvirt-pure-go-driver-and-ssh-transport.md),
  [#257](https://github.com/VirtRigaud/virtrigaud/issues/257)).

## Near-term priorities

- **Disks.** Attaching `spec.disks` at create on libvirt and Proxmox VE, and
  on every provider after create
  ([#580](https://github.com/VirtRigaud/virtrigaud/issues/580)); disk resize
  as its own flow ([ADR-0013](docs/adr/0013-disk-resize-flow.md), proposed).
- **Reliability under load.** Provider calls that exhaust their deadline
  under reconcile concurrency
  ([#290](https://github.com/VirtRigaud/virtrigaud/issues/290)).
- **Secure defaults.** Serving `/metrics` over HTTPS by default
  ([#150](https://github.com/VirtRigaud/virtrigaud/issues/150)); retiring the
  Proxmox VE unstamped-name rule
  ([ADR-0012](docs/adr/0012-proxmox-legacy-unstamped-name-rule.md)).
- **Migrated guests.** The remaining slices of
  [ADR-0014](docs/adr/0014-migrated-guest-network.md), which keep a migrated
  guest's identity and network working on the target.

## Longer-term opportunities

- **Lower-downtime migration** between hypervisors (snapshot, delta sync and
  cutover) ([#258](https://github.com/VirtRigaud/virtrigaud/issues/258)).
- **VMSet.** A controller for the `VMSet` resource, which is defined but not
  acted on yet.
- **Provider ecosystem.** Providers for other platforms, developed in-tree or
  externally with the SDK, for example Incus
  ([#241](https://github.com/VirtRigaud/virtrigaud/issues/241)).
- **API stability.** Working towards a stable `v1` API and a documented
  long-term compatibility policy ([docs/compatibility.md](docs/compatibility.md)).
- **Compatibility testing.** Running the conformance profiles against the
  in-tree providers in CI, and testing more Kubernetes and hypervisor
  versions.

## Where contributions are welcome

- **Testing and reports** on hypervisor versions, Kubernetes versions and CPU
  architectures that are not in the
  [compatibility matrix](docs/compatibility.md#compatibility-matrix).
- **Providers** for other hypervisors
  ([docs/provider-development.md](docs/provider-development.md)).
- **Documentation**: guides, examples and corrections, here and on the
  website.
- **Issues** labelled
  [`good first issue`](https://github.com/VirtRigaud/virtrigaud/labels/good%20first%20issue)
  and [`help wanted`](https://github.com/VirtRigaud/virtrigaud/labels/help%20wanted).

See [CONTRIBUTING.md](CONTRIBUTING.md) to get started.
