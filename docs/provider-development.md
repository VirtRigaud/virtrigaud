# Provider development

A VirtRigaud provider is a gRPC server that implements the provider contract
in [`proto/`](../proto/README.md) for one hypervisor platform. The manager
reconciles the Kubernetes resources and calls the provider; the provider talks
to the hypervisor. This page describes the kinds of providers the project
has, how to write one, and how a provider relates to this repository.

## Kinds of providers

### In-tree providers

In-tree providers live in [`internal/providers/`](../internal/providers/) and
[`cmd/`](../cmd/). The project builds, tests and releases them with VirtRigaud,
and keeps them in step with every change to the provider contract.

| Provider | Release status | Notes |
|----------|----------------|-------|
| vSphere | Released, maturity `beta` in the [catalog](../providers/catalog.yaml) | Image published with each release |
| Libvirt/KVM | Released, maturity `beta` | Image published with each release |
| Proxmox VE | Released, maturity `beta` | Image published with each release |
| Clustered libvirt (`topology: cluster`) | Released, experimental | Placement across a pool of libvirt hosts ([ADR-0007](adr/0007-clustered-orchestrator-provider.md)) |
| Cloud Hypervisor (clustered, per-host agent) | Development builds only | Not part of release builds; see [clustered-agent-provider-development.md](clustered-agent-provider-development.md) and [per-host-agent-development.md](per-host-agent-development.md) |
| Mock | Testing only | No published image; build it from `cmd/provider-mock/Dockerfile` |

The capabilities each provider reports are listed in the
[provider feature matrix](../README.md#provider-feature-matrix). The
`maturity` values in [`providers/catalog.yaml`](../providers/catalog.yaml) are
the project's own assessment; they are not the result of a conformance run.

### External providers

An external provider is developed and released in its own repository by its
own authors, using the SDK and the published contract modules. The project
does not build, test, release or support external providers, and a change to
the provider contract is not held back for them beyond the compatibility rules
in [compatibility.md](compatibility.md#provider-grpc-contract).

An external provider can be listed in
[`providers/catalog.yaml`](../providers/catalog.yaml) through a pull request.
A listing records what the provider's authors state (repository, image,
capabilities, maturity, licence, maintainer contact). Conformance profiles
are recorded as `pass` only when a conformance run backs them. The catalog
currently lists in-tree providers only.

### In-tree or external

A new provider starts as an external provider unless the maintainers agree,
in a provider request issue, to take it into this repository. Moving a
provider in-tree means the project commits to building, testing and releasing
it with every VirtRigaud release, so the maintainers consider:

- whether someone will maintain it over time, ideally as a reviewer or
  maintainer for that provider;
- whether it can be tested in CI, and whether a hypervisor is available for
  integration testing;
- how much of the contract it implements, and how it reports what it does not
  implement through its capabilities;
- its dependencies and their licences.

## Writing a provider

1. Read the contract in [`proto/`](../proto/README.md) and the SDK in
   [`sdk/`](../sdk/README.md). The capabilities a provider reports from
   `GetCapabilities` tell the manager which operations it supports; report
   only what is implemented.
2. Scaffold a project with `vrtg-provider init`, from a release binary, which
   requires the SDK and proto modules at that release's version
   ([cli-tools.md](cli-tools.md#vrtg-provider)).
3. Implement the operations. Return `Unimplemented` for an operation the
   provider does not support and leave its capability unset.
4. Test against the conformance profiles with `vcts`
   ([cli-tools.md](cli-tools.md#vcts)). A clustered provider can reuse the
   clustered conformance suite by writing an adapter
   ([test/conformance/README.md](../test/conformance/README.md)).
5. Run the provider with mutual TLS between the manager and the provider, as
   the in-tree providers do ([ADR-0003](adr/0003-mtls-and-provider-grpc-auth.md)),
   and keep hypervisor credentials in the Provider's Secret.

How the SDK and contract modules are versioned is described in
[go-modules.md](go-modules.md), and the compatibility rules for the contract
in [compatibility.md](compatibility.md#provider-grpc-contract).

## Contributing to an in-tree provider

Changes to an in-tree provider follow [CONTRIBUTING.md](../CONTRIBUTING.md).
A change that adds an RPC or a capability to the contract must be implemented,
or answered with `Unimplemented` and left out of the capabilities, by every
in-tree provider in the same change.
