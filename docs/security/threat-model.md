# Security architecture and threat model

This document describes the security architecture of VirtRigaud: what it
protects, where the trust boundaries are, which safeguards are implemented,
and which risks remain. It is written for contributors and for operators who
assess VirtRigaud before deploying it.

Operational guidance, with configuration examples, is on the website:

- [Security model and multi-tenancy](https://virtrigaud.io/docs/security/)
- [Credentials](https://virtrigaud.io/docs/security/credentials/)
- [TLS between the manager and providers](https://virtrigaud.io/docs/security/tls/)
- [Network policies](https://virtrigaud.io/docs/security/network-policies/)
- [Verifying signatures, SBOMs and provenance](https://virtrigaud.io/docs/security/supply-chain/)

To report a vulnerability, see [SECURITY.md](../../SECURITY.md).

## Scope

The model covers the components built from this repository and released:
the manager, the vSphere, libvirt and Proxmox VE providers, the clustered
libvirt provider, the Helm chart, the CLIs and the release pipeline.

The clustered Cloud Hypervisor provider and its per-host agent exist only in
development builds (`-tags virtrigaud_dev`) and are not part of any release.
They are described separately under
[Development-build components](#development-build-components).

## Components and trust boundaries

```mermaid
flowchart LR
    subgraph K8s["Kubernetes cluster"]
        API["Kubernetes API server<br/>(CRDs, RBAC, admission policy)"]
        MGR["VirtRigaud manager"]
        subgraph PNS["Provider namespace"]
            PROV["Provider pod<br/>(one per Provider)"]
            SEC[("Provider Secret<br/>hypervisor credentials")]
        end
        USERS["Users and GitOps tools"]
    end
    subgraph HV["Hypervisor infrastructure"]
        VC["vCenter"]
        LV["libvirt hosts (SSH)"]
        PVE["Proxmox VE API and nodes (SSH)"]
    end
    STG[("Migration staging<br/>S3 or NFS")]

    USERS -->|"B1: kubectl, RBAC"| API
    MGR <-->|"B2: service account"| API
    MGR -->|"B3: gRPC, mTLS"| PROV
    SEC -.->|"mounted"| PROV
    PROV -->|"B4: hypervisor APIs"| VC
    PROV -->|"B4"| LV
    PROV -->|"B4"| PVE
    PROV <-->|"B5"| STG
```

| Boundary | Between | Controls |
|----------|---------|----------|
| B1 | Users and the Kubernetes API | Kubernetes authentication and RBAC; CRD schema and CEL validation; the reserved-keys `ValidatingAdmissionPolicy`; the manager's validating webhooks |
| B2 | The manager and the Kubernetes API | The manager's ClusterRole (no wildcards); the manager trusts only objects and status it can read through the API |
| B3 | The manager and a provider | gRPC over mutual TLS ([ADR-0003](../adr/0003-mtls-and-provider-grpc-auth.md)); providers fail closed without TLS credentials unless explicitly configured otherwise |
| B4 | A provider and a hypervisor | The hypervisor's own authentication with credentials from the Provider's Secret; SSH host-key verification for libvirt ([ADR-0004](../adr/0004-libvirt-ssh-host-key-verification.md)) and for Proxmox VE SSH operations; ownership stamps on every VM a provider creates |
| B5 | A provider and migration staging storage | Credentials from Secrets; per-migration object names; checksums on transferred disks ([ADR-0006](../adr/0006-storage-backend-agnostic-cross-hypervisor-migration.md), [ADR-0011](../adr/0011-migration-staging-cleanup.md)) |

## Assets

| Asset | Why it matters |
|-------|----------------|
| Hypervisor credentials in Provider Secrets | Give control of everything the hypervisor account can reach, often beyond the VMs VirtRigaud manages |
| TLS keys of the manager and the providers | Allow impersonation of either side of the provider connection |
| VM disks, snapshots and staged migration images | Contain tenant data |
| Cloud-init user-data | Often contains credentials and SSH keys for the guest |
| The manager's service account | Can read and write Secrets across the cluster in the default configuration |
| Ownership and provenance stamps on hypervisor objects | Decide which hypervisor VM or image a resource may bind to |
| Release signing identity and published artefacts | Users trust images and binaries signed by the release workflow |

## Trust assumptions

VirtRigaud's safeguards hold only if:

- tenants can create VirtRigaud resources in their own namespaces and nothing
  cluster-scoped;
- only the manager and platform administrators can write the `status` of
  VirtRigaud resources;
- only administrators can read Secrets in Provider namespaces, and can create
  or modify `Provider` resources (a Provider chooses the image and environment
  of a pod that holds hypervisor credentials);
- Secrets are encrypted at rest, and the CNI enforces NetworkPolicy where the
  deployment relies on it;
- each hypervisor's own permissions limit the VirtRigaud account to what it
  needs, and no other system edits VirtRigaud's VMs or their stamps.

VirtRigaud does not defend against a cluster administrator, a compromised
hypervisor or hypervisor administrator, a compromised node, or side channels
between VMs on shared hardware.

## Implemented safeguards

### Kubernetes API and admission

- The Go types in `api/` are the source of the CRD schemas, with OpenAPI and
  CEL validation.
- `VirtualMachine.spec.providerRef` is immutable once the VM is bound
  ([docs/vm-provider-binding.md](../vm-provider-binding.md)).
- Annotations and labels that record a VM's origin are reserved for the manager
  by a `ValidatingAdmissionPolicy` on Kubernetes 1.30 and later
  ([docs/admission-policy.md](../admission-policy.md)). On older clusters the
  policy is not installed.
- References to a `Provider`, `VMClass` or `VMImage` in another namespace are
  refused unless that object grants the namespace through
  `spec.consumerNamespaceSelector`
  ([docs/cross-namespace-references.md](../cross-namespace-references.md)).
- Clone and migration targets in another namespace need a grant on the target
  namespace ([docs/cross-namespace-targets.md](../cross-namespace-targets.md)).
- An administrator can cap disk sizes with `manager.maxDiskSize`.

### Manager

- The chart grants the manager a ClusterRole without wildcards. Its Secret
  access is described in
  [docs/manager-secret-access.md](../manager-secret-access.md), including an
  opt-in namespaced mode.
- The manager container runs as a non-root user with a read-only root
  filesystem and the `RuntimeDefault` seccomp profile.
- A circuit breaker per Provider isolates a failing provider from the rest.
- A `Provider` that resources still depend on cannot be deleted without an
  explicit override ([ADR-0010](../adr/0010-provider-in-use-finalizer.md)).

### Manager to provider

- Mutual TLS with TLS 1.3, server name verification, client certificate
  verification by the provider and certificate hot reload
  ([ADR-0003](../adr/0003-mtls-and-provider-grpc-auth.md)).
- Hypervisor credentials are mounted only into the provider pod. They are not
  sent through the manager.

### Providers and hypervisors

- Every VM a provider creates carries an owner stamp, and a provider binds to
  an existing VM only when the stamp matches
  ([docs/vm-ownership.md](../vm-ownership.md),
  [docs/libvirt-domain-ownership.md](../libvirt-domain-ownership.md)).
- Prepared images carry a provenance stamp and are reused only when it matches
  ([ADR-0009](../adr/0009-prepared-image-artifact-identity.md)).
- libvirt: SSH host keys are verified against `known_hosts` by default, every
  value sent in a shell command is quoted and every value in domain XML is
  escaped; base images are read only from allow-listed directories.
- Provider images run as non-root users.

### Release and supply chain

- Third-party GitHub Actions are pinned to commit SHAs, except the SLSA
  generator, which must be referenced by tag. Dependabot keeps them current.
- Each release image is signed with keyless cosign, carries an SPDX SBOM
  attestation and SLSA provenance, and is built for `linux/amd64` and
  `linux/arm64`. Release files are listed with SHA-256 checksums. How to
  verify them is described in [RELEASING.md](../../RELEASING.md#verifying-a-release).
- CI runs `gosec`, Trivy (repository mode) and `govulncheck`. Any `gosec`
  finding that is not accepted in the code with a reason fails CI; the libvirt
  provider and the rules G104, G204 and G304 are excluded. CI also checks the
  licences of Go dependencies, and verifies the DCO sign-off of pull request
  commits.

## Known limitations and residual risks

- **Broad Secret access.** In the default configuration the manager can read
  and write Secrets in every namespace. Treat its service account as highly
  privileged, or use the namespaced mode.
- **Metrics endpoint.** `--metrics-secure` defaults to `false`, so `/metrics`
  is served over plain HTTP unless it is enabled.
- **libvirt sidecar.** The libvirt provider talks to its sidecar container
  over plaintext gRPC inside the pod.
- **Stamps are only as strong as hypervisor permissions.** Anyone who can edit
  a VM on the hypervisor can rewrite its owner stamp. On Proxmox VE, an
  unstamped VM whose name matches can be treated as the VM's own
  ([ADR-0012](../adr/0012-proxmox-legacy-unstamped-name-rule.md)).
- **Shared Providers share their reach.** A tenant allowed to use a Provider
  can name any template or image its hypervisor account can read.
- **Clones and migrations copy data.** Creating a `VMClone` or `VMMigration`
  is read access to the source VM's disk, and a clone carries its cloud-init
  user-data.
- **User-data at rest.** A libvirt host keeps a VM's user-data in a private
  directory for the life of the VM; Proxmox VE user-data needs a root SSH
  credential.
- **Admission policy needs Kubernetes 1.30.** On older clusters the reserved
  keys are not protected by the chart.
- **NetworkPolicies are off by default** in the chart (`networkPolicy.enabled`).
- **Container image packages.** Provider images include operating system
  packages; scanner findings in those packages are reported in the release
  notes and fixed through base image updates.

## Recommended operational controls

- Restrict who can create or modify `Provider` resources and who can read
  Secrets in Provider namespaces.
- Give each hypervisor account only the permissions VirtRigaud needs, and do
  not point two VirtRigaud installations at the same hypervisor objects.
- Enable `--metrics-secure`, the chart's NetworkPolicies and encryption of
  Secrets at rest.
- Use Kubernetes 1.30 or later so that the reserved-keys policy is installed.
- Use the namespaced Secret access mode where the deployment allows it.
- Verify image signatures before deployment, for example in an admission
  policy, and pin images by digest.
- Apply patch releases promptly, after reading the upgrade notes.

## Development-build components

The clustered Cloud Hypervisor provider and the per-host agent `vrtg-agent`
are built only with the `virtrigaud_dev` tag. Their design:

- Lifecycle operations on a host are carried out by a lightweight per-host
  agent. systemd supervises the agent; it is not used as a protocol for VM
  lifecycle operations, and the provider does not orchestrate VMs over SSH.
- Agents are enrolled with certificates whose identity is bound to the `Host`
  resource, authenticate the provider with TLS 1.3 against a pinned issuer,
  and sign the answers they return
  ([docs/host-agent-enrolment.md](../host-agent-enrolment.md),
  [docs/per-host-agent-development.md](../per-host-agent-development.md)).
- The host key is held by a signer process the agent reaches over a local
  socket; it is a digest oracle, so it stops the key being copied out of the
  agent, not a compromised agent from asking for signatures. A host can also
  be enrolled with a separate host answer key, bound in its enrolment record
  and held by a second process that never terminates TLS and signs only
  well-formed, domain-separated host answers. The manager then verifies that
  host's answers under the answer key only. This removes the TLS stack's
  signing path from answer signing and keeps the answer key out of the agent
  process. It does not stop code running as the agent's user from having
  answers of its choosing signed, and a root compromise of the host defeats
  both signers ([docs/per-host-agent-development.md](../per-host-agent-development.md)).
- Host-scoped fencing lets an agent refuse an operation sent by a manager that
  has lost its leadership, using a per-Provider epoch. Parts of it are not
  implemented yet; see [docs/fencing-authority.md](../fencing-authority.md)
  and [docs/fencing-activation.md](../fencing-activation.md).

These components have not been released, and their safeguards are not
covered by any support statement until they are.

## Keeping this document current

Update this document in the same pull request as a change that adds a
component, a trust boundary, a credential or a safeguard, or that removes a
limitation listed above.
