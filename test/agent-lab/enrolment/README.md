# Per-host agent enrolment runs

Scripts that exercise per-host agent enrolment end to end against a real
cert-manager: online enrolment, offline enrolment by file copy, revocation
latency and certificate renewal. They are test tooling only: they run as root
**inside a disposable test VM**, never on a shared host or against an
existing cluster. The helper binary is `test/agent-lab/cmd/enrol-lab`.

## Prerequisites

- An unprivileged QEMU test bed on a machine of your own and one disposable
  VM (Ubuntu 24.04, 4 vCPUs, 8 GiB of memory and 20 GiB of disk are enough)
  with outbound HTTPS for the pinned downloads.
- A disposable Kubernetes cluster: `setup-cluster.sh` creates a single-node
  k3s inside that VM. The scripts create and delete cluster-scoped objects
  (CRDs, ClusterIssuers, policies) and stall issuers on purpose; never point
  them at a shared or production cluster, and never run them on a shared
  host. They use the VM's own kubeconfig (`/etc/rancher/k3s/k3s.yaml`) only.

What gets installed in the VM:

- a single-node k3s cluster (pinned version, checksum verified);
- cert-manager with its default `CertificateRequest` approver disabled
  (`--controllers=*,-certificaterequests-approver`), and cert-manager
  approver-policy;
- one of the repository's optional controls on the manager's own requests
  (`config/rbac/host-enrolment/admission/`): the approver-policy sample or the
  deny-only `ValidatingAdmissionPolicy` sample;
- a test root CA and, under it, the host-agent subordinate CA behind a
  `ClusterIssuer` (CA issuer), a separate Provider identity CA, a separate
  manager-to-Provider mTLS CA, the development operation signer key and an
  enrolment administrator client certificate (organisation = the enrolment
  administrator group);
- the VirtRigaud CRDs, `config/rbac` (manager) and `config/rbac/host-enrolment`,
  the Provider inventory-watch Role the chart would render, and an
  administrator Role (create requests, `enrol`/`rekey` on Hosts, patch Hosts);
- the development-built manager as a systemd service on the node, out of
  cluster, with a token kubeconfig of its own ServiceAccount (so the API
  server authorises it exactly as the RBAC says);
- the clustered Cloud Hypervisor Provider as the Deployment the manager
  renders, unpatched, from a local single-layer image of the development
  binary; its identity certificate (URI ending with the Provider UID) issued
  by a cert-manager `Certificate` into the Secret its `credentialSecretRef`
  names, from a second `ClusterIssuer`, approved by the repository's sample
  `config/rbac/host-enrolment/admission/provider-identity-approver-policy.yaml`
  (the default approver is off);
- per-host agents (`vrtg-agent run` with the fake executor, and `vrtg-agent
  signer`) as systemd units generated from `packaging/systemd` (only the
  per-instance places change), with the packaged sysusers/tmpfiles fragments
  and `vrtg-agent-setup.service`, several instances per VM, each with its own
  state, key directory, socket directory and port.

## Build

```sh
for c in manager provider-cloudhypervisor vrtg vrtg-agent; do
  CGO_ENABLED=0 go build -trimpath -tags virtrigaud_dev -o bin/$c ./cmd/$c
done
CGO_ENABLED=0 go build -trimpath -tags virtrigaud_dev -o bin/enrol-lab ./test/agent-lab/cmd/enrol-lab
```

Copy `bin/*` to `$LAB/bin`, the repository's `config/` and
`packaging/systemd/` to `$LAB/repo/`, and the scripts to `$LAB/scripts/`
(`LAB` defaults to `/root/lab`). The fencing profile also needs
`vrtg-authority-signer` (same build line, `./cmd/vrtg-authority-signer`)
in `$LAB/bin` and the repository's `charts/virtrigaud/` in `$LAB/repo/`.

## Scripts

| Script | What it does |
|--------|--------------|
| `setup-cluster.sh` | k3s, cert-manager (default approver disabled), Helm and approver-policy; records versions and sha256 in `$LAB/versions.txt`. |
| `pki.sh` | The test PKI (see above). With `PROVIDER_UID` set it can also issue a Provider identity certificate by hand (the install uses a cert-manager `Certificate` instead). |
| `install-virtrigaud.sh` | CRDs, RBAC (the manager's Secret access namespaced to the Provider namespace, as enrolment requires; `--secret-cache-namespaces`), the host-agent and Provider identity `ClusterIssuer`s, the control selected by `ADMISSION` (`approver-policy`, `admission` or `none`, via `admission.sh`), kubeconfigs, the Provider image, the manager service, the `Provider`/`HostPool` and the Provider identity `Certificate`. With `HOST_LEDGER_KEYS=yes` the manager also gets host ledger keys (a root-only directory and the Secret of the same keys in its namespace), so it attests the agents and they run operations. With `FENCING=yes` (needs `HOST_LEDGER_KEYS=yes`) it installs the fencing profile instead of the single replica: see "Fencing mode" below. |
| `authority-log.sh` | A disposable external authority log store for the fencing authority: MinIO built from pinned module versions with a pinned Go toolchain (the project no longer publishes binaries; the toolchain archive is checked against the `GO_SHA256` pin before it is unpacked, and the module builds run with the Go checksum database and proxy set explicitly), bound to `127.0.0.1:9000`, one bucket with object lock and versioning, and a store identity limited to the log's allow list (deletes and bucket configuration changes denied). Prints the manager's `--dev-authority-log-*` flags. The records it receives are under COMPLIANCE retention for at least a year and a day: use it only in a test VM you will destroy. |
| `admission.sh MODE` | Applies one of the repository's samples in `config/rbac/host-enrolment/admission/` (placeholders replaced) and removes the other: `approver-policy`, `admission` or `none`. |
| `host-provision.sh HOST PORT` | One agent instance: users (packaged sysusers file), trust configuration, directories, provisioning marker, units. Does not start the signer. |
| `enrol-online.sh HOST PORT [DURATION]` | Online enrolment, step by step as documented: Host with an identity, `enroll csr` as the signer's user, `vrtg host enroll`, `--certificate-out` once pinned, signer restart, `enroll install` as the agent's user, agent start; waits for a verified signed host answer. |
| `enrol-offline.sh HOST PORT` | Offline enrolment by file copy: the host and the administrator workstation steps run in an empty network namespace (`unshare -n`), the workstation with no kubeconfig (`--manifest-out`); files move between the three roles by copy, checked by sha256; `kubectl create -f` and `--certificate-out` run where the cluster is reachable. `STEP` runs one part, for a host on another machine (see the header). |
| `revoke-latency.sh FIRST LAST [BASEPORT]` | Per sample: a fresh host enrolled online, then `vrtg host revoke` while `enrol-lab revoke-probe` calls `GetHostInfo` for it through the Provider every 10 ms; one JSON line per sample. |
| `provider-cert-nouid.sh HOST [SECONDS] [INTERVAL]` | Re-issues the Provider identity certificate without the Provider UID in its URI, restarts the Provider, logs how the Host reports it and the agent's refusal lines, then restores it. |
| `manager-sa-requests.sh` | With the manager's token, creates requests for a made-up host (not renewal-shaped, CA, renewal-shaped, renewal-shaped for an existing Host, and a self-approval attempt) and reports what admission refused and how each admitted one ended. |
| `provider-identity-certs.sh` | Creates Provider identity `Certificate`s (the documented shape, another Provider's URI, 721h, an extra usage, an RSA key) and reports how approver-policy decided each request. |
| `renewal-restart.sh HOST midflight\|completed\|withdraw\|withdraw-wait` | Restarts the manager while a renewal is Issued and again after it completed, or revokes the Host while the renewal is Issued (with a manager restart after, or watching for 5 minutes without one), and prints the renewal request's conditions. |
| `handshake-faults.sh HOST PORT [SECONDS]` | Faults that are not a certificate refusal: the host key signer stopped, and TCP resets on the agent port (iptables), each with a Provider restart; reports the Host's cause and the Provider's per-call causes. |
| `pins-conflict.sh HOST [INTERVAL] [TIMEOUT]` | During a host's renewal, rewrites an annotation on its pins Secret every INTERVAL seconds (optimistic-lock conflicts for the manager's writes), then prints the renewal events and the manager's ERROR lines for the host. |
| `rekey-expired.sh HOST` | Re-keys a Host as documented (window, new key, request, certificate, install `--replace`), for example after its certificate expired, and waits for a verified signed answer. |
| `migration-volumes.sh [SECONDS]` | A Bound migration PVC and one VMMigration naming the CH Provider and one naming a control libvirt Provider; logs which Provider pod templates mount the PVC and whether the CH pod keeps running. |
| `expiry-watch.sh HOST [SECONDS]` | Logs, once a second, every change of a Host's Ready, AgentEnrolled, AgentAnswerVerified and AgentInventoryVerified conditions next to its certificate expiry. |
| `withdraw-stalled.sh HOST` | Stalls the host-agent issuer, revokes the Host while its renewal request is approved but unissued, restores the issuer and logs how the request is marked (no manager restart). |
| `first-cert-stalled.sh HOST PORT [HOLD]` | Enrols a host while the issuer is stalled for HOLD seconds, then completes it; logs the manager's `GetHostInfo failed` lines per minute while the Host waited, when the key was pinned and when a signed answer verified. |
| `renewal-slow-issuer.sh HOST [HOLD]` | Stalls the issuer for HOLD seconds as soon as the agent made its renewal request, then restores it; logs the renewal events and whether the agent drew a second key. |
| `watch-renewal.sh HOST [SECONDS] [INTERVAL]` | Logs every change of the Host's `status.agent`, the renewal `CertificateRequest`s, the agent's installed certificate and renewal files, and renewal Events. |


## Fencing mode

`FENCING=yes HOST_LEDGER_KEYS=yes ./install-virtrigaud.sh` installs the
manager with the host-scoped fencing authority (development builds;
[fencing-authority.md](../../../docs/fencing-authority.md),
[fencing-activation.md](../../../docs/fencing-activation.md)). Hosts
enrolled afterwards are enrolled in fencing mode (their certificate carries
`record/mode/fencing`) and are attested and activated under the manager
term's epoch. What it adds to the default install:

- **Two manager replicas** (`MANAGER_REPLICAS`, default 2) with
  `--leader-elect --dev-fencing-authority --dev-fencing-namespace=virtrigaud-system`:
  `virtrigaud-manager.service` (metrics `127.0.0.1:18080`, probes `:18081`)
  and `virtrigaud-manager-2.service` (`:18090`, `:18091`), both out of
  cluster with the same ServiceAccount kubeconfig; `$LAB/run/manager-units`
  lists them, and `components.sh` pins the allow-list in every one.
- **Authority custody** (`CUSTODY`, default `yes` with `FENCING=yes`;
  [authority-custody.md](../../../docs/authority-custody.md)):
  `vrtg-authority-signer init-anchor` and `issue --generation 1` draw the
  anchor (kept in `$LAB/authority-anchor`, in the role of the offline
  workstation) and the generation issuer, whose key directory belongs to a
  user of its own (`vrtg-custody`, `/var/lib/vrtg-custody/keys`, `0400`);
  the sidecar runs as `vrtg-authority-signer.service` on
  `/run/vrtg-custody/signer.sock`, admitting only the managers' user (root);
  the managers run with `--dev-authority-custody-socket`,
  `--dev-authority-custody-key-secret=virtrigaud-system/authority-custody`
  (a name for the manager's own access check; the keys are files here, not
  a Secret) and `--dev-operation-intent-key-file` instead of the
  development signer key. `trust-bundle.sh` then pins the custody anchor in
  `grant-anchors.pem`. The restore and clock-floor reset executors run
  only under custody: with the development signer the manager accepts the
  reset flags but carries out no reset and attaches no time proof.
  Out of cluster, the sidecar and the managers share one VM and the
  managers run as root, so the user separation the chart gives (its own
  user, a key mounted into the sidecar alone) is only modelled.
- **The external authority log** on the store of `authority-log.sh`, with
  static credentials (`--dev-authority-log-credentials-dir`, a root-only
  directory). Without a qualified log every fencing Provider would stay
  held.
- **A development clock-floor reset custody** (`enrol-lab clock-keys`):
  a reset issuer and `RESET_SOURCES` reset time sources (default two,
  `reset-a,reset-b`) plus `PROOF_SOURCES` time proof sources (default
  `proof-a`), key files under `$LAB/clock/` passed with
  `--dev-fencing-reset-issuer-file`, `--dev-fencing-reset-time-source` and
  `--dev-fencing-time-proof-source`. One reset source adds
  `--dev-fencing-reset-single-time-source`. The public pins
  (`reset-pins`, `time-pins`) go into the hosts' trust configuration
  (`trust-bundle.sh`, `host-provision.sh`), and a fencing-mode enrolment
  takes them when it starts. These are key files on the control-plane VM, a
  stand-in for a Roughtime client or an HSM clock.
- **What the chart renders for fencing**, from the repository's chart
  (`helm template`, the manager not being installed with it):
  `experimental.fencing` (the authority objects' Role, the admission policy
  `virtrigaud-authority-objects`, the recovery request kinds) and
  `experimental.agentProviderInventoryWatch.fencingLease` (the Provider's
  grant to follow the election Lease).

Two replicas on one test VM share its fate; they test the election and the
term change, not a node failure.
## Running

An online enrolment end to end, as root in the VM, with `$LAB` laid out as
in "Build":

```sh
cd "$LAB/scripts"
./setup-cluster.sh
./pki.sh
./install-virtrigaud.sh            # the shipped samples, no patches
./host-provision.sh h1 9461
./enrol-online.sh h1 9461
```

The other scripts run on that installation; most take the name and port of
a host that `host-provision.sh` prepared (and, for the renewal and
revocation checks, one that is already enrolled).

## What PASS means

`enrol-online.sh`, `enrol-offline.sh` and `rekey-expired.sh` end with a
`PASS` line (exit code 0) once the Host reports `AgentAnswerVerified=True`,
that is, the manager verified a host answer signed with the enrolled key,
and with a `FAIL` line and exit code 1 otherwise. The setup and install
scripts stop at the first error (`set -e`) and wait for every component to
become ready. The fault and negative checks (revocation, renewal, Provider
certificate, admission, handshake faults, pins conflict, migration volumes)
print timestamped observations: compare them with the behaviour that
`docs/host-agent-enrolment.md` and `docs/per-host-agent-development.md`
describe for that case (for example, a revoked host refused by the Provider,
a renewal request withdrawn, a Provider certificate without its UID reported
as `ProviderCertificateRefused`).

## enrol-lab

- `enrol-lab anchor -signer-key FILE`: the development operation signer's
  grant anchor certificate (for the agent's `grant-anchors.pem`).
- `enrol-lab image -binary FILE -name REF -out TAR [-arg A]...`: a
  single-layer image archive (docker save layout) for `ctr images import`.
- `enrol-lab revoke-probe ...`: probes the Provider over mTLS, runs the
  revocation command, and reports (milliseconds after the command started)
  when it returned, when the Host showed `AgentEnrolled=False/Revoked`, when
  the inventory Secret stopped listing the host and when the Provider first
  refused a call for it.
- `enrol-lab clock-keys -out DIR [-reset-sources a,b] [-proof-sources c]`:
  a development clock-floor reset custody in an empty `DIR` (the reset
  issuer, one Ed25519 key file per time source, all `0600`) and the hosts'
  public `reset-pins` and `time-pins`; prints the manager flags naming the
  key files. Existing keys are never overwritten.

## Lab arrangement notes

- The manager runs out of cluster, so the scripts add the Provider Service's
  name to the node's `/etc/hosts` (the manager dials
  `<service>.<namespace>.svc.cluster.local`).
- All "hosts" share one VM; the Provider pod reaches each agent on the node
  address.

### The Go toolchain pin of `authority-log.sh`

`GO_SHA256` is the sha256 of `go1.25.5.linux-amd64.tar.gz`. It was taken
inside a test VM and checked three ways: it equals the release's published
checksum (`https://dl.google.com/go/go1.25.5.linux-amd64.tar.gz.sha256`) and
the go.dev download index; and the archive's contents equal, file for file,
the `golang.org/toolchain@v0.0.1-go1.25.5.linux-amd64` module zip, which a Go
from the distribution's package archive downloaded and verified against the
Go checksum database (`sum.golang.org`; the module's renamed `_go.mod` files
equal the archive's `go.mod` files). To move to another Go version, repeat
that check and set `GO_VERSION` and `GO_SHA256` together.
