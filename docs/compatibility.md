# Compatibility and support

This document describes what VirtRigaud keeps compatible between releases,
which releases receive fixes, and what has been tested. It describes the
current practice; it is not a service-level commitment.

## Versioning

VirtRigaud follows [Semantic Versioning](https://semver.org/) and is pre-1.0:

- A **minor release** (`v0.Y.0`) may contain incompatible changes. Each one is
  listed under *Compatibility* in the release notes
  ([`docs/release-notes/`](release-notes/)) with the upgrade steps in
  [upgrading.md](upgrading.md).
- A **patch release** (`v0.Y.Z`) contains fixes and compatible additions.
  When a fix needs a behaviour change, for example a security fix, the release
  notes say so.

Release mechanics are in [RELEASING.md](../RELEASING.md).

## Supported releases

The project is maintained on a best-effort basis by volunteers:

- **The latest minor release line** (currently v0.4.x, on the
  `release/v0.4.x` branch) receives patch releases with bug fixes and security
  fixes.
- **Older release lines** receive no further releases. Users are expected to
  upgrade to the latest minor release, following [upgrading.md](upgrading.md).
- **`main`** is the development branch. It is not a release.
- **Development builds** (`-tags virtrigaud_dev`) are not releases and are not
  supported.

When a release line stops receiving fixes, this is stated in the release notes
of the release that replaces it. There are no long-term support releases.

## Kubernetes API

All resources are in the API group `infra.virtrigaud.io`.

| Version | Status | Resources |
|---------|--------|-----------|
| `v1beta1` | Served and stored | The released resources: `VirtualMachine`, `VMClass`, `VMImage`, `VMNetworkAttachment`, `Provider`, `VMSnapshot`, `VMClone`, `VMMigration`, `VMSet`, `VMPlacementPolicy`, `Host`, `HostPool` |
| `v1beta1` | On `main`, used by development builds only | `NetworkAddressClaim` ([network-address-claims.md](network-address-claims.md)) |
| `v1alpha1` | Development builds only | `FencingRecoveryRequest`, `FencingRecoveryApproval` ([fencing-recovery-requests.md](fencing-recovery-requests.md)) |

Each CRD serves a single version, so there is no conversion webhook. The
original `v1alpha1` versions of the released resources were removed before
v0.4.0; `cmd/alpha-to-beta-dryrun` now only reports that.

Some resources are defined but not acted on by a controller, or are
experimental; see the CRD table in the [README](../README.md#crds).

### Changes within v1beta1

- New fields are optional, or have a default that keeps the previous
  behaviour.
- Existing fields are not removed or renamed, and their meaning is not
  changed incompatibly, within a minor release line.
- Validation can become stricter when the old behaviour was unsafe, for
  example when a field becomes immutable after binding. Such changes are made
  only in a minor release and are listed in the release notes and the upgrade
  guide.
- A field that is to be removed is first marked deprecated in its GoDoc and in
  the release notes, and keeps working for at least one minor release.
- Upgrading needs the CRDs to be upgraded before the manager. A manager that
  needs a newer CRD reports itself not ready and names the missing field.

An incompatible change to the API needs an ADR
([GOVERNANCE.md](../GOVERNANCE.md#decision-making)).

## Provider gRPC contract

The contract is the `provider.v1` package in
[`proto/provider/v1`](../proto/README.md).

- It is additive within `v1`. The *Proto Breaking Changes* CI job runs
  `buf breaking` against the target branch of every pull request: a removed or
  retyped field, a removed RPC or a removed enum value fails it.
- New behaviour is negotiated through capabilities: a provider reports what it
  supports in `GetCapabilities`, and the manager checks the capability before
  it uses an optional operation. A provider that does not implement an RPC returns
  `Unimplemented`.
- Requests from older managers remain served where the release notes say so,
  for example identity-less image preparation
  ([ADR-0009](adr/0009-prepared-image-artifact-identity.md)).
- An incompatible contract change would need a new package version
  (`provider.v2`) and an ADR.
- The manager and the providers of one release are tested together.
  Upgrade the manager first and then the providers, as the upgrade guide
  describes; running providers from a newer release than the manager is not
  tested.

## Provider SDK and Go modules

The root module, `sdk/` and `proto/` are released together with the same
version ([go-modules.md](go-modules.md)). Use the same version of the SDK and
the proto module. Pre-1.0, the Go APIs of these modules may change in a minor
release; such changes are listed in the release notes.

## Helm chart

- The chart version and `appVersion` equal the release version.
- Values keep their meaning within a minor release line. Renamed or removed
  values are listed in the release notes.
- The chart installs CRDs on install, and a pre-upgrade hook applies the
  CRDs of the new chart on upgrade.
- Upgrade with `helm upgrade --reset-then-reuse-values`, not
  `--reuse-values`, so that the image tags of the new chart are used
  ([upgrading.md](upgrading.md)).
- Features behind `experimental.*` values are for development builds and are
  not supported.

## Feature gates

VirtRigaud has no runtime feature-gate mechanism. Unreleased features are
kept out of release builds with the `virtrigaud_dev` build tag, and the chart
renders them only when the corresponding `experimental.*` values are set.

## Compatibility matrix

The table records what has been tested and how. The evidence levels are:

- **CI**: tested by the CI workflows on every change.
- **Lab**: validated on the maintainer's non-production integration lab
  for a release, as recorded in that release's notes. Lab validation is
  functional; it does not test scale or production workloads.
- **Built**: built and published by the release, not tested.
- **Declared**: stated as the minimum, not tested.

| Area | Version or variant | Evidence |
|------|--------------------|----------|
| Kubernetes | 1.37 (envtest API server, from the `k8s.io/api` version) | CI |
| Kubernetes | 1.31 (kind, chart CRD installation test) | CI |
| Kubernetes | 1.34 | Lab (v0.4.0, v0.4.1, v0.4.2) |
| Kubernetes | 1.30 and later | Needed for the chart's `ValidatingAdmissionPolicy` resources; on older clusters they are not installed |
| Kubernetes | 1.25 | Declared minimum (README), not tested |
| vSphere | vCenter 8 | Lab |
| Libvirt/KVM | libvirt 10.0, QEMU 8.2, Ubuntu 24.04; single host and two-host clustered on a shared NFS pool | Lab (v0.4.0, v0.4.1) |
| Libvirt/KVM | snapshot revert needs libvirt 9.9 or later | Documented requirement |
| Proxmox VE | 9.2, single node | Lab (v0.4.0, v0.4.1); a Proxmox VE cluster has not been validated |
| Migration staging | S3 and NFS | Lab |
| Installation | Helm chart | CI (kind) and Lab |
| Installation | Kustomize (`config/`) | CI generates and checks the manifests; installation is not tested |
| CPU architecture | `linux/amd64` and `linux/arm64` images | Built; the release notes do not record the architecture of the lab nodes |
| CLI binaries | Linux, macOS (amd64, arm64), Windows (amd64) | Built |
| Cloud Hypervisor provider and per-host agent | Development builds only | Not released |

No configuration in this table has been reported by users through
[ADOPTERS.md](../ADOPTERS.md) yet. Anything not listed is not tested; it may
work, and reports are welcome.
