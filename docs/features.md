# Features, CRDs and provider support (v0.4.3)

The reference detail that used to live in the top-level [README](../README.md):
the feature list, the CRDs, the provider feature matrix, security notes, first
steps with each provider, VM migration, observability, troubleshooting and
development. The user documentation is at [virtrigaud.io/docs](https://virtrigaud.io/docs/);
the [architecture overview](architecture.md) explains how the pieces fit.

## Features

- **Multi-Hypervisor Support**: vSphere, Libvirt/KVM, and Proxmox VE simultaneously
- **Cross-Provider VM Migration**: Storage-backend-agnostic disk migration between any two hypervisors — **S3** and **NFS** staging backends, validated across vSphere ⇄ Libvirt/KVM ⇄ Proxmox VE in **both directions** (ADR-0006). The disk is staged through object storage or an NFS export and moved with `qemu-img`; it never traverses a CSI PVC (PVC is compat-only). NFS uses qemu-img's native libnfs transport (kernel-mount on Proxmox). (v0.3.11)
- **VM Cloning (VMClone)**: Full clones on vSphere, Proxmox and Libvirt, linked clones on vSphere only (libvirt linked clones are disabled in this release; Proxmox makes full clones only), MVP — `source.vmRef`, same-provider
- **VMSet CRD defined; controller not yet active**: Multi-VM replica set is defined but the controller is a stub that reports `Ready=False / ControllerNotImplemented`; rolling updates and replica management are roadmap
- **VMPlacementPolicy (reference-only)**: Placement rules (affinity, anti-affinity, resource constraints) expressed as a policy object referenced by `VirtualMachine.spec.placementRef`; no standalone enforcement controller; only the scheduler of a clustered Provider (`topology: cluster`) reads it
- **Declarative v1beta1 API**: Stable CRDs with OpenAPI validation
- **Cloud-Init Support**: Cross-provider VM initialisation via cloud-init
- **Power Management**: On/Off/Graceful-Shutdown through `spec.powerState`, and one reboot per request through `spec.rebootRequestedAt` (`vrtg vm reboot`, [docs/vm-reboot.md](vm-reboot.md))
- **Async Task Tracking**: Long-running vSphere and Proxmox operations tracked via TaskStatus RPC
- **Resource Reconfiguration**: CPU, memory, disk changes (online for vSphere/Proxmox; online for Libvirt when VM was created with `cpuHotAddEnabled`/`memoryHotAddEnabled`, otherwise power-cycle)
- **G6 Circuit Breaker**: One circuit breaker per Provider CR for automatic failure isolation (v0.3.6+)
- **Secure-by-default gRPC**: mTLS wired end-to-end (TLS 1.3, SNI, certwatcher hot-reload); provider pods fail closed without credentials (#147/#148, v0.3.7)
- **Libvirt SSH host-key verification**: `known_hosts` enforced by default; TOFU removed (#149, v0.3.7)
- **Observability**: 11 `virtrigaud_*` Prometheus metric families (1 deprecated in v0.3.6; still exposed in v0.4.3, removal scheduled for a later release)

## Security status (v0.4.3)

The following issues were open in v0.3.6 and resolved in v0.3.7; they are closed in this release:

- **mTLS wired end-to-end (#147, v0.3.7)**: manager↔provider gRPC TLS is wired through the provider `Resolver` with cert/key/CA loaded, TLS 1.3, SNI, and certwatcher hot-reload. Provider servers require and verify client certificates. Exception: the libvirt provider uses plaintext gRPC to its sidecar container and separately enforces SSH `known_hosts` — this is a documented maintainer choice, not a defect.
- **Provider gRPC auth enforced, fail-closed (#148, v0.3.7)**: provider pods require TLS credentials and fail closed (crash-loop) at startup if credentials are absent, unless explicitly opted into insecure mode via the provider runtime config.
- **Libvirt SSH host-key verification ON by default (#149, v0.3.7)**: the `no_verify=1` flag is removed; `known_hosts` is sourced from the credentials Secret. Trust-on-first-use (TOFU) is no longer the default.

Verify these controls are correctly configured before relying on them in regulated environments. For full security guidance, see the [Security Operations Guide](https://virtrigaud.io/docs/security/).

## Since v0.3.11

A full codebase security review closed several cross-tenant and
privilege-escalation issues: vSphere and libvirt `Create`/`Clone` no longer
bind to or clone a VM/domain/template they don't own; every libvirt command
sent over SSH is shell-quoted (closing a command-injection path) and every
value in generated domain XML is escaped (closing an XML-injection path);
cross-namespace `VMClone`/`VMMigration` targets require an explicit grant;
`VirtualMachine.spec.providerRef` is immutable once a VM is bound; and libvirt
VMs created without `spec.userData` no longer get a default SSH key or sudo
grant. Several of these are breaking — see
**[Upgrading from v0.3.11](upgrading.md)**. The same release adds snapshot revert
(`spec.snapshot.revertToRef`), Proxmox cloud-init storage and network handling, and an
experimental clustered libvirt Provider; see the
[v0.4.0 release notes](https://github.com/virtrigaud/virtrigaud/releases/tag/v0.4.0).

**Treat `create` on `VMClone` as read access to the source VM's data.** A
clone is a full copy of its source's disk and boots cloud-init user-data as
root. On libvirt, and on Proxmox for a source created with user-data, that
user-data can be the `VMClone`'s own
(`spec.customization.userData.cloudInit.inline`). See
[VM ownership: a clone's host identity](vm-ownership.md#a-clones-host-identity).

## CRDs

The released CRDs, all `infra.virtrigaud.io/v1beta1`. API versions and compatibility rules are described in [docs/compatibility.md](compatibility.md).

| CRD | Short name | Controller | Description |
|-----|-----------|------------|-------------|
| VirtualMachine | vm | active | A virtual machine instance |
| VMClass | vmclass | active | Resource profile (CPU, memory, disk) |
| VMImage | vmimg | active | Base template or image reference |
| VMNetworkAttachment | vmnet | reference-only | Network configuration referenced by `VirtualMachine.spec.networks[].networkRef`; no controller acts on it or writes its status |
| Provider | prov | active | Hypervisor connection + runtime config |
| VMMigration | vmmig | active | Cross-provider VM migration |
| VMSnapshot | vmsnap | active | Snapshot lifecycle management |
| VMClone | vmclone | active (MVP) | Cloning operations — MVP: `source.vmRef` source, same-provider, full & linked clones |
| VMSet | vmset | not yet active | Multi-VM replica set — controller is a stub that reports `Ready=False / ControllerNotImplemented` |
| VMPlacementPolicy | vmpp | reference-only | Placement rules (affinity, resources) — a policy object referenced by `VirtualMachine.spec.placementRef`; no standalone controller; only the scheduler of a clustered Provider reads it |
| Host | hvh | active (experimental) | One hypervisor host of a clustered libvirt Provider (`topology: cluster`); the controller writes the provider's inventory of it to `status` |
| HostPool | hp | active (experimental) | A pool of Hosts of a clustered libvirt Provider, from which the scheduler places VMs |

Note: VMAdoption is a **controller** built into the manager, not a CRD.

## Provider Feature Matrix

Per the [provider documentation](https://virtrigaud.io/docs/providers/), verified against provider `GetCapabilities` responses (v0.3.11: the **NFS** migration staging backend is implemented across all three providers, both directions — alongside the **S3** backend; v0.3.9 added Libvirt Clone, ImagePrepare, online disk expansion, online reconfigure, and memory snapshots):

| Feature | vSphere | Libvirt | Proxmox | Notes |
|---------|---------|---------|---------|-------|
| **Core Operations** | ✅ | ✅ | ✅ | Create/Delete/Power/Describe |
| **Reconfiguration** | ✅ | ✅ | ✅ | Libvirt: online via `setvcpus/setmem --live` when VM was created with `cpuHotAddEnabled`/`memoryHotAddEnabled` (hotplug headroom provisioned at create, grows up to ~4× ceiling, vCPU hard cap 64); otherwise power-cycle ([#203]) |
| **Disk Expansion** | ✅ | ✅ | ✅ | Libvirt: online grow via `virsh blockresize` (grow-only; desired ≤ current is a no-op) + best-effort in-guest FS grow via guest agent ([#201]) |
| **Snapshots** | ✅ | ✅ | ✅ | Point-in-time captures |
| **Memory Snapshots** | ✅ | ✅ | ✅ | RAM-inclusive checkpoints for a **running** VM. vSphere: `CreateSnapshot(memory=true)`. Libvirt: `snapshot-create-as` without `--disk-only`; a stopped VM is honestly downgraded to disk-only with a WARN ([#202]). |
| **Cloning (full)** | ✅ | ✅ | ✅ | Libvirt: full copy of resolved disk path (qemu-img convert / vol-clone), same-provider ([#153]) |
| **Linked Clones** | ✅ | ❌ | ❌ | Proxmox: every clone is a full clone; a `LinkedClone` VMClone is refused (`LinkedCloneUnsupported`). Libvirt: disabled (`SupportsLinkedClones=false`, so a `LinkedClone` VMClone is refused): the source disk is not frozen at clone time, so its writes would corrupt the clone. |
| **Clone RPC** | ✅ | ✅ | ✅ | Libvirt Clone implemented: full copy (a linked request is refused), `source.vmRef`, same-provider ([#153]) |
| **ImagePrepare RPC** | ✅ | ✅ | ✅ | Libvirt: import/convert image into a storage pool ([#154]) |
| **Task Tracking** | ✅ | N/A | ✅ | Async operation monitoring |
| **Console URLs** | ✅ | ✅ | ⚠️ | Proxmox console URL: planned |
| **Guest Agent** | ✅ | ✅ | ✅ | IP detection and guest info |
| **Image Import** | ✅ | ✅ | ⚠️ | Libvirt: import into storage pool ([#154]). vSphere: OVA/content library. Proxmox: URL import (`source.http`) is refused with `InvalidSpec` in this release (ADR-0009 D10); prepare a template on PVE and reference it by `source.proxmox.templateID`. |
| **Multi-NIC** | ✅ | ✅ | ✅ | Multiple network interfaces |
| **Static IP** (`spec.networks[]` `ipAddress`, `prefix`, `gateway`, `dns`) | ✅ | ✅ | ✅ | vSphere: `guestinfo.network.*`. Libvirt: the seed's cloud-init `network-config`, each NIC matched by a MAC the provider chooses ([libvirt networks](libvirt-networks.md)). Proxmox: `ipconfigN`/`nameserver`, or the seed's `network-config` with user-data ([Proxmox networks](proxmox-networks.md)). Needs cloud-init (vSphere: a guest that reads `guestinfo`). |
| **Circuit Breaker** | ✅ | ✅ | ✅ | One CB per Provider CR (v0.3.6) |
| **Cross-Provider Migration** | ✅ | ✅ | ✅ | **S3 + NFS** staging backends, both directions, all pairs (ADR-0006, [#236]). vSphere stages pod-side; libvirt host-side; Proxmox node-side over SSH (NFS via kernel mount). PVC is compat-only. |

[#153]: https://github.com/virtrigaud/virtrigaud/issues/153
[#236]: https://github.com/virtrigaud/virtrigaud/issues/236
[#154]: https://github.com/virtrigaud/virtrigaud/issues/154
[#201]: https://github.com/virtrigaud/virtrigaud/issues/201
[#202]: https://github.com/virtrigaud/virtrigaud/issues/202
[#203]: https://github.com/virtrigaud/virtrigaud/issues/203

## First steps

Install the chart as described in the [README](../README.md#quick-start), then:

1. **Create credentials secrets**:

   ```bash
   # Libvirt — SSH key (recommended)
   kubectl create secret generic libvirt-creds -n default \
     --from-literal=username=your-ssh-username \
     --from-file=ssh-privatekey=~/.ssh/id_rsa \
     --from-file=known_hosts=./known_hosts

   # Libvirt — password
   kubectl create secret generic libvirt-creds -n default \
     --from-literal=username=your-ssh-username \
     --from-literal=password='your-ssh-password' \
     --from-file=known_hosts=./known_hosts

   # vSphere
   kubectl create secret generic vsphere-creds -n default \
     --from-literal=username=administrator@vsphere.local \
     --from-literal=password='your-password'

   # Proxmox VE — API token (required; keys: token_id, token_secret)
   kubectl create secret generic proxmox-creds -n default \
     --from-literal=token_id='virtrigaud@pve!vrtg-token' \
     --from-literal=token_secret='xxxxxxxx-xxxx-4xxx-xxxx-xxxxxxxxxxxx'
   ```

   > **libvirt: `known_hosts` is required.** The provider verifies the host's
   > SSH key against the Secret's `known_hosts` and refuses an unknown host; it
   > does not trust on first use. Create the file with `ssh-keyscan` and compare
   > the fingerprint with the host's before you use it.

   > The Proxmox provider reads its API token from files mounted at `/etc/virtrigaud/credentials/{token_id,token_secret}`. The token is the only way it logs in: username and password login is not supported. Do NOT use `envFrom: secretRef` for Proxmox credentials — that pattern is not implemented.

   > **vSphere account privileges:** the vCenter account needs **Virtual machine > Change Configuration > Advanced configuration** (`VirtualMachine.Config.AdvancedConfig`) on the target VM folder and resource pool. Every create writes an ExtraConfig owner stamp, and a create fails without that privilege. `VMImage` `templateName` must name a real vSphere template; a regular VM is never cloned. See [`docs/vm-ownership.md`](vm-ownership.md#required-vcenter-privileges).

2. **Create a Provider CR**:

   ```yaml
   # Libvirt/KVM
   apiVersion: infra.virtrigaud.io/v1beta1
   kind: Provider
   metadata:
     name: libvirt-kvm
     namespace: default
   spec:
     type: libvirt
     endpoint: "qemu+ssh://192.168.1.10/system"
     credentialSecretRef:
       name: libvirt-creds
     runtime:
       image: "ghcr.io/virtrigaud/virtrigaud/provider-libvirt:v0.4.3"
       service:
         port: 9443
         tls:
           enabled: true
           secretRef:
             name: libvirt-kvm-tls     # keys: tls.crt, tls.key, ca.crt
   ```

   ```yaml
   # vSphere
   apiVersion: infra.virtrigaud.io/v1beta1
   kind: Provider
   metadata:
     name: vsphere-datacenter
     namespace: default
   spec:
     type: vsphere
     endpoint: "https://vcenter.example.com:443"
     credentialSecretRef:
       name: vsphere-creds
     runtime:
       image: "ghcr.io/virtrigaud/virtrigaud/provider-vsphere:v0.4.3"
       service:
         port: 9443
         tls:
           enabled: true
           secretRef:
             name: vsphere-datacenter-tls     # keys: tls.crt, tls.key, ca.crt
   ```

   A Provider with no `tls` block is not deployed (`TLSConfigured=False`,
   reason `TLSBlockMissing`); the [Quickstart](https://virtrigaud.io/docs/start/quickstart/)
   shows how to create the certificate Secret.

   When you apply a Provider CR, the controller creates a dedicated Deployment and Service for the provider pod in the same namespace. Each Provider CR has isolated credentials.

   > **libvirt: the host's `default` storage pool must be at
   > `/var/lib/libvirt/images`.** The provider creates it there when it is
   > missing, but never changes an existing pool: a `default` pool at another
   > path fails VM creation with an actionable `InvalidSpec`. Mount shared
   > storage at `/var/lib/libvirt/images` instead of moving the pool — see
   > [host prerequisites](clustered-provider-inventory.md#host-prerequisites).

   > **libvirt: `spec.userData` is required for SSH access.** A `VirtualMachine`
   > created without `spec.userData` gets a minimal default cloud-init that only
   > sets the hostname and starts `qemu-guest-agent` — it does **not** create a
   > user, an SSH key, or a sudo grant. Supply your own `spec.userData` if you
   > need to log in.

3. **Deploy a VM**:

   ```bash
   kubectl apply -f examples/vm-ubuntu-small.yaml
   kubectl get virtualmachine -w
   ```

   See [`examples/`](../examples/) for more examples.

## VM Migration

VirtRigaud migrates VMs between providers by staging the disk on a **storage-agnostic
backend** — S3-compatible object storage or an NFS export (ADR-0006). The disk
never traverses a CSI PVC; the source exports its native disk format and the target
converts on import.

- **S3**: the **provider pod is the S3 client**, so the bytes flow host → pod → S3 →
  pod → host (the universal `relay` path).
- **NFS**: the disk is staged on an NFS export and moved with `qemu-img`'s native
  transport — libvirt (host-side) and vSphere (pod-side) use the `nfs://` libnfs
  driver; Proxmox kernel-mounts the export (its `qemu-img` ships no libnfs). NFS
  needs `nfs.uid/gid` set to the export owner; see [`examples/vmmigration-nfs.yaml`](../examples/vmmigration-nfs.yaml).

**Validated**: all three providers in **both directions** over **both backends** —
vSphere ⇄ Libvirt/KVM ⇄ Proxmox VE (ADR-0006 Slices 1–4). The Proxmox provider
participates as a full source and target and advertises **s3 and nfs** (not PVC: its
disks live on the node, which a pod-mounted PVC can never reach).

**Into a clustered libvirt Provider (experimental)**: a `VMMigration` may target a
libvirt Provider with `topology: cluster` (`s3` or `nfs`, target VM in the
migration's namespace). The target VM is created and placed first, and the disk is
imported onto the host it was placed on. A single-host libvirt VM migrated into a
two-host cluster over S3 and NFS was run in the lab; other sources were not. See
[Migration into a clustered provider](clustered-provider-inventory.md#migration-into-a-clustered-provider-addendum-b).

```yaml
apiVersion: infra.virtrigaud.io/v1beta1
kind: VMMigration
metadata:
  name: vm-migration-example
  namespace: default
spec:
  source:
    vmRef:
      name: source-vm
  target:
    name: target-vm
    providerRef:
      name: target-provider
  storage:
    type: s3
    transferMode: relay        # relay (implemented); auto → relay
    s3:
      bucket: virtrigaud
      endpoint: http://minio.example:9000   # omit for AWS S3
      region: us-east-1
      usePathStyle: true                     # true for MinIO/Ceph/rustfs; false for AWS
      credentialsSecretRef:
        name: s3-migration-credentials       # keys: accessKeyID, secretAccessKey
```

> A legacy `storage.type: pvc` model (ReadWriteMany StorageClass) remains for the
> vSphere/libvirt directions but is compat-only — it does not work for Proxmox or
> for host-resident libvirt disks. See [`examples/migration/`](../examples/migration/)
> for per-direction examples.

> **Cross-namespace targets need a grant on the target namespace.** A
> `VMMigration` or `VMClone` creates its VM in its own namespace unless
> `spec.target.namespace` names another one. Another namespace is used only if
> it carries `infra.virtrigaud.io/allowed-source-namespaces` listing the source
> namespace. Whoever can update that `Namespace` can set the annotation.
> Without that annotation the object waits with `Ready=False` /
> `TargetNamespaceNotAllowed` and creates nothing there. A migration's
> `spec.source.providerRef`, if set, must name the source VM's own Provider.
> See [`docs/cross-namespace-targets.md`](cross-namespace-targets.md).

> **Cross-namespace `Provider`, `VMClass` and `VMImage` references need a
> grant on the referenced object.** A `VirtualMachine` (and the clones,
> migrations and snapshots that act on it) may use one in another namespace
> only if its `spec.consumerNamespaceSelector` selects the referencing
> namespace; unset means its own namespace only, `{}` means every namespace.
> Otherwise the object waits with `Ready=False` / `ConsumerNotAllowed` and no
> provider call is made. **Breaking on upgrade:** set the selector on shared
> objects after applying the new CRDs and before rolling the manager. See
> [`docs/cross-namespace-references.md`](cross-namespace-references.md).

For full migration documentation including provider restart behaviour, see the [Migration Guide](https://virtrigaud.io/docs/migration/).

## Observability

The manager exposes Prometheus metrics at `:8080/metrics` (HTTP by default; flip `--metrics-secure=true` for HTTPS).

11 of 12 `virtrigaud_*` metric families are active. `virtrigaud_queue_depth` was deprecated in v0.3.6 (use `workqueue_depth{name}` instead); it is still exposed in v0.4.3 and removal is scheduled for a later release.

For the full metric catalog see [Observability](https://virtrigaud.io/docs/operate/observability/).

## Troubleshooting

### Missing CRDs after Helm install

```bash
# Check if CRDs were skipped
helm get values virtrigaud -n virtrigaud-system | grep skip-crds

# Manually install CRDs, from a source checkout of the same version
# (charts/virtrigaud/crds/ is empty there)
kubectl apply --server-side -f config/crd/bases/

# Or reinstall
helm uninstall virtrigaud -n virtrigaud-system
helm install virtrigaud virtrigaud/virtrigaud --version 0.4.3 \
  -n virtrigaud-system --create-namespace
```

## Development

### Building

```bash
make build          # Build the manager binary (requires Go 1.26+)
make docker-build   # Build container image
make test           # Run unit tests
make generate manifests  # Regenerate CRDs and DeepCopy
```

### Local Testing

```bash
# Quick lint check (before every commit)
./hack/test-lint-locally.sh

# Comprehensive CI testing (before PRs)
./hack/test-ci-locally.sh

# Test Helm charts with Kind cluster
./hack/test-helm-locally.sh
```

See [CONTRIBUTING.md](../CONTRIBUTING.md#testing) for the full set of tests and local checks.

