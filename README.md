<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/virtrigaud-horizontal-dark.svg">
    <source media="(prefers-color-scheme: light)" srcset="docs/assets/virtrigaud-horizontal-light.svg">
    <img alt="VirtRigaud" src="docs/assets/virtrigaud-horizontal-light.svg" width="420">
  </picture>
</p>

<p align="center">
  <a href="https://github.com/VirtRigaud/virtrigaud/actions/workflows/ci.yml?query=branch%3Amain"><img alt="CI" src="https://github.com/VirtRigaud/virtrigaud/actions/workflows/ci.yml/badge.svg?branch=main"></a>
  <a href="https://github.com/VirtRigaud/virtrigaud/releases/latest"><img alt="Latest release" src="https://img.shields.io/github/v/release/VirtRigaud/virtrigaud?sort=semver"></a>
  <a href="LICENSE"><img alt="License" src="https://img.shields.io/github/license/VirtRigaud/virtrigaud"></a>
</p>

# VirtRigaud: Virtual Machines, the Kubernetes Way

A Kubernetes operator that manages virtual machines on the hypervisors you
already run: **VMware vSphere**, **Libvirt/KVM** and **Proxmox VE**.

Describe a VM in YAML, apply it, and VirtRigaud creates and keeps it the way
you described it: through GitOps, Kubernetes RBAC and one API across
hypervisors. Your hypervisors stay in place.

## Why VirtRigaud?

- **One API, three hypervisors** - The same `VirtualMachine`, `VMClass` and `VMImage` resources on vSphere, Libvirt/KVM and Proxmox VE, side by side in one cluster
- **Full VM lifecycle** - Create, power, reboot, resize, delete and adopt VMs; snapshots with revert; full clones (linked clones on vSphere)
- **Move VMs between hypervisors** - Migrate a VM's disk between any two providers, in either direction, staged through S3-compatible storage or NFS
- **Credentials stay isolated** - Each `Provider` runs in its own pod, the only pod its credentials are mounted into; the manager talks to it over mutual TLS
- **Honest about differences** - Each provider reports what it supports; the [capabilities matrix](https://virtrigaud.io/docs/providers/#capabilities-matrix) documents the gaps instead of hiding them
- **Built to operate** - Prometheus metrics, a circuit breaker per Provider, and status conditions you can `kubectl wait` on

## How It Works

1. You create a `Provider` that points at a vCenter, a libvirt host or a Proxmox VE node
2. The manager starts a provider pod for it and connects to it over gRPC and mutual TLS
3. You create a `VirtualMachine` that references the Provider, a `VMClass` (size) and a `VMImage` (operating system)
4. The manager reconciles it: the provider pod creates the VM through the hypervisor's own API
5. Power state, IP addresses and conditions are reported back in the VM's `status`

See [How it works](https://virtrigaud.io/how-it-works/) and the [architecture overview](docs/architecture.md).

## Current Status

**Version:** [v0.4.3](https://github.com/VirtRigaud/virtrigaud/releases/tag/v0.4.3), a maintenance release on the stable `infra.virtrigaud.io/v1beta1` API.
It moved the images to `ghcr.io/virtrigaud/virtrigaud/` and the Helm repository to `https://virtrigaud.github.io/virtrigaud`.
Upgrading from an older release? Read [Upgrading](docs/upgrading.md) first: some releases carry breaking changes.

**Experimental:** a clustered libvirt Provider (`topology: cluster`) that places VMs across a pool of hosts.
**In development:** a clustered Cloud Hypervisor provider. It exists in development builds only and is not part of any release.
See the [roadmap](ROADMAP.md).

## Quick Start

### Prerequisites

- Kubernetes 1.25+ (1.30+ for the chart's admission policies; see [compatibility](docs/compatibility.md#compatibility-matrix)), with `kubectl`
- Helm 3.8+
- A vCenter, a libvirt/KVM host or a Proxmox VE node that the cluster can reach

### Install

```bash
helm repo add virtrigaud https://virtrigaud.github.io/virtrigaud
helm repo update virtrigaud
helm install virtrigaud virtrigaud/virtrigaud \
  --version 0.4.3 \
  --namespace virtrigaud-system --create-namespace --wait
kubectl get pods -n virtrigaud-system
```

The chart installs the CRDs and the manager. You don't enable providers with
Helm flags: you create `Provider` resources, and the manager deploys a pod for
each one.

### Create your first VM

Connect a hypervisor (credentials, a TLS certificate and a `Provider`), describe
a size and an image, then create the VM:

```yaml
apiVersion: infra.virtrigaud.io/v1beta1
kind: VirtualMachine
metadata:
  name: web-01
spec:
  providerRef:
    name: libvirt-lab
  classRef:
    name: web-tier
  imageRef:
    name: ubuntu-24
  powerState: "On"
```

```bash
kubectl apply -f web-01.yaml
kubectl get virtualmachine web-01 -w
```

The **[Quickstart](https://virtrigaud.io/docs/start/quickstart/)** walks
through every step on a libvirt/KVM host, from an empty cluster to a running
VM, and shows what changes on vSphere and Proxmox VE. More manifests are in
[`examples/`](examples/).

## Documentation

The user documentation is at **[virtrigaud.io/docs](https://virtrigaud.io/docs/)**:

- [Quickstart](https://virtrigaud.io/docs/start/quickstart/) - From an empty cluster to a running VM
- [Install](https://virtrigaud.io/docs/start/install/) - Helm values, CRD upgrades, admission webhooks
- [Providers](https://virtrigaud.io/docs/providers/) - Connect vSphere, Libvirt/KVM and Proxmox VE; capabilities matrix
- [Virtual machines](https://virtrigaud.io/docs/vms/create/) - Create, power, resize, snapshot and clone VMs
- [Migration](https://virtrigaud.io/docs/migration/) - Move VMs between hypervisors
- [Security](https://virtrigaud.io/docs/security/) - Security model, credentials, mutual TLS, network policies
- [Operate](https://virtrigaud.io/docs/operate/observability/) - Metrics, failure handling, upgrades, troubleshooting
- [Reference](https://virtrigaud.io/docs/reference/resources/) - Custom resources, Helm values, CLI, metrics, provider contract

In this repository:

- [Features, CRDs and provider support](docs/features.md) - Feature list, CRD table, provider feature matrix, migration and troubleshooting notes
- [Architecture](docs/architecture.md), [compatibility](docs/compatibility.md) and [upgrading](docs/upgrading.md)
- [Security architecture and threat model](docs/security/threat-model.md)
- [Design decisions (ADRs)](docs/adr/README.md) and the full [in-tree docs index](docs/README.md)
- [CHANGELOG](CHANGELOG.md)

## Development

```bash
git clone https://github.com/VirtRigaud/virtrigaud.git
cd virtrigaud
make build
make test
```

Go 1.26+ is required. See [CONTRIBUTING.md](CONTRIBUTING.md) for the full set
of checks, and [writing a provider](docs/provider-development.md) to add a
hypervisor.

## Contributing

Contributions are welcome: see [CONTRIBUTING.md](CONTRIBUTING.md) and the
[roadmap](ROADMAP.md) for where help is most useful.

Found a security issue? Please report it privately, as described in
[SECURITY.md](SECURITY.md); do not open a public issue.

This project follows a [Code of Conduct](CODE_OF_CONDUCT.md) and its
[governance](GOVERNANCE.md). See [MAINTAINERS.md](MAINTAINERS.md) for who
maintains it, and [SUPPORT.md](SUPPORT.md) for getting help. If you use
VirtRigaud, please add your organization to [ADOPTERS.md](ADOPTERS.md).

## License

Apache License 2.0 - see [LICENSE](LICENSE).

---

**VirtRigaud** - Declarative virtual machines on the hypervisors you already run.
