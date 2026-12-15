# Architecture

This page is an overview of how VirtRigaud is built, for contributors. It
points to the [ADRs](adr/README.md) and the in-tree references for detail.
User-facing concepts are described on the website:
[Concepts](https://virtrigaud.io/docs/start/concepts/).

## What VirtRigaud does

VirtRigaud brings the Kubernetes declarative model to virtual machines on
existing hypervisors. Users describe VMs, classes, images, snapshots, clones
and migrations as Kubernetes resources; VirtRigaud reconciles the hypervisors
towards that description and reports what it observes in the resources'
status.

The same API is used for every supported hypervisor, but the hypervisors
differ. Each provider reports the capabilities it supports, and features that
a hypervisor cannot provide are refused with a reason rather than emulated.
The [provider feature matrix](../README.md#provider-feature-matrix) lists the
differences.

## What VirtRigaud does not manage

- Installing, upgrading or clustering the hypervisors. vCenter, Proxmox VE
  clusters and libvirt hosts are prepared and operated separately.
- Hypervisor storage and networks. VirtRigaud places disks on existing
  datastores, storage pools and storages, and attaches NICs to existing
  port groups, bridges and VLANs; it does not create them.
- High availability of VMs within a hypervisor, such as vSphere HA.
- The guest operating system beyond what cloud-init applies at first boot.
- Live migration between different hypervisors. Cross-hypervisor migration
  exports the source VM's disk, stages it, and imports it on the target; it
  is not a live migration ([ADR-0006](adr/0006-storage-backend-agnostic-cross-hypervisor-migration.md)).

## Components

```mermaid
flowchart TB
    subgraph K8s["Kubernetes cluster"]
        CR["Custom resources<br/>infra.virtrigaud.io/v1beta1"]
        MGR["Manager<br/>reconcilers, webhooks"]
        subgraph Runtime["Provider runtime (one per Provider)"]
            P1["vSphere provider"]
            P2["libvirt provider"]
            P3["Proxmox VE provider"]
        end
    end
    VC["vCenter"]
    LV["libvirt hosts"]
    PVE["Proxmox VE"]

    CR <--> MGR
    MGR -->|"gRPC + mTLS<br/>provider contract"| P1
    MGR --> P2
    MGR --> P3
    P1 --> VC
    P2 -->|"SSH"| LV
    P3 -->|"REST API, SSH"| PVE
```

| Component | Code | Role |
|-----------|------|------|
| Custom resources | [`api/infra.virtrigaud.io/v1beta1`](../api/infra.virtrigaud.io/v1beta1/) | The API. The Go types are the source of the CRDs |
| Manager | [`cmd/manager`](../cmd/manager/), [`internal/controller`](../internal/controller/) | The reconcilers, admission webhooks, the clustered scheduler, metrics |
| Provider contract | [`proto/provider/v1`](../proto/README.md) | The gRPC API between the manager and a provider ([ADR-0001](adr/0001-transport-grpc-and-capi-integration.md)) |
| gRPC client | [`internal/transport/grpc`](../internal/transport/grpc/) | The manager's client: retries, timeouts and one circuit breaker per Provider ([`internal/resilience`](../internal/resilience/)) |
| Providers | [`internal/providers`](../internal/providers/), `cmd/provider-*` | One gRPC server per hypervisor type |
| Provider SDK | [`sdk/`](../sdk/README.md) | Server bootstrapping, capabilities, typed errors and a client, for provider authors |
| Helm chart | [`charts/virtrigaud`](../charts/virtrigaud/) | Installs the CRDs, the manager, RBAC and the admission policies |
| CLIs | `cmd/vrtg`, `cmd/vcts`, `cmd/vrtg-provider`, `cmd/virtrigaud-loadgen` | Inspection, conformance, provider scaffolding, load generation ([cli-tools.md](cli-tools.md)) |

## Resources and how they relate

- A **`Provider`** describes a connection to a hypervisor: its type, endpoint,
  credentials Secret and runtime. For each `Provider` the manager runs a
  provider Deployment and Service from `spec.runtime`, connects to it over
  mutual TLS ([ADR-0003](adr/0003-mtls-and-provider-grpc-auth.md)), and records
  the capabilities the provider reports in `status.reportedCapabilities`.
- A **`VirtualMachine`** references a `Provider`, a **`VMClass`** (CPU, memory,
  disks) and a **`VMImage`** (the template or image to start from), and lists
  its networks, which can reference **`VMNetworkAttachment`** resources.
  Once a VM is bound to a provider, `spec.providerRef` cannot change
  ([vm-provider-binding.md](vm-provider-binding.md)).
- **`VMSnapshot`**, **`VMClone`** and **`VMMigration`** act on an existing
  `VirtualMachine`. A migration creates a VM on the target `Provider` and moves
  the disk through S3 or NFS staging.
- **`Host`** and **`HostPool`** describe the hosts of a clustered Provider
  (`topology: cluster`), and **`VMPlacementPolicy`** carries placement rules
  that its scheduler reads ([ADR-0007](adr/0007-clustered-orchestrator-provider.md)).
- **`VMSet`** is defined but its controller is not implemented yet.

References to a `Provider`, `VMClass` or `VMImage` in another namespace need a
grant ([cross-namespace-references.md](cross-namespace-references.md)).

## Reconciliation

Each resource kind has a reconciler in `internal/controller`. The reconcilers
follow the usual controller-runtime pattern:

- they read the desired state from `spec`, call the provider, and write what
  they observed to `status`, with conditions that carry a reason
  ([vm-status-phase.md](vm-status-phase.md));
- finalizers make sure hypervisor objects are deleted, or explicitly orphaned,
  before the resource goes away; a `Provider` that resources still need is
  held ([ADR-0010](adr/0010-provider-in-use-finalizer.md));
- long-running hypervisor operations return a task reference that the
  manager polls through `TaskStatus`
  ([task-status-outcomes.md](task-status-outcomes.md));
- when the outcome of a call is lost, for example to a manager restart, the
  manager records that it sent it and either re-sends it where that is safe or
  holds the resource until the outcome is known
  ([provider-call-outcomes.md](provider-call-outcomes.md)).

### Ownership and adoption

A provider stamps every VM it creates with the owning resource's identity, and
binds to an existing hypervisor VM only when the stamp matches
([vm-ownership.md](vm-ownership.md)). The adoption controller
(`vmadoption_controller.go`) creates `VirtualMachine` and `VMClass` resources
for VMs that already exist on a hypervisor, when a `Provider` carries the
adoption annotation; it handles single-host and clustered Providers.

### Scheduling and resource accounting

Single-host Providers place a VM where the hypervisor puts it: vSphere,
Proxmox VE and a single libvirt host make their own placement decisions.

A clustered Provider has no hypervisor-level scheduler, so the manager
schedules: [`internal/scheduler`](../internal/scheduler/) filters and scores
the `Host`s of a `HostPool`, records the target host before `Create`, and
accounts for the CPU, memory and storage that placed and pending VMs use,
including reservations held during a resize
([clustered-provider-inventory.md](clustered-provider-inventory.md)).

## Providers

| Provider | Talks to | Notes |
|----------|----------|-------|
| vSphere | vCenter through govmomi | |
| libvirt | libvirt hosts over SSH, with host-key verification ([ADR-0004](adr/0004-libvirt-ssh-host-key-verification.md)); a pure-Go client is being introduced behind a shadow comparison ([ADR-0008](adr/0008-libvirt-pure-go-driver-and-ssh-transport.md)) | Single host, or a clustered pool of hosts |
| Proxmox VE | The Proxmox VE API; SSH to the node for cloud-init seeds and disk transfer | |
| Mock | Nothing | For tests and development |

In development builds only, a clustered Cloud Hypervisor provider places VMs
on hosts that each run a lightweight per-host agent, `vrtg-agent`. The agent
carries out VM lifecycle operations on its host and answers the provider over
mutual TLS with signed answers; systemd supervises the agent process. The
provider does not orchestrate VMs over SSH, and systemd is not used as a
lifecycle protocol. See
[clustered-agent-provider-development.md](clustered-agent-provider-development.md)
and [per-host-agent-development.md](per-host-agent-development.md).

How to write a new provider, in this repository or outside it, is described in
[provider-development.md](provider-development.md).

## Observability

The manager and the providers expose Prometheus metrics (`virtrigaud_*`) and
structured logs. The chart can install a ServiceMonitor and PrometheusRule
resources, and [`deploy/observability`](../deploy/observability/) contains
a Grafana dashboard, Prometheus alert rules and a ServiceMonitor. See [Observability](https://virtrigaud.io/docs/operate/observability/).

## Security

The trust boundaries, safeguards and known limitations are described in
[security/threat-model.md](security/threat-model.md).
