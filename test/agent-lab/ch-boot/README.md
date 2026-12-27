# First Cloud Hypervisor VM through VirtRigaud (development builds only)

Scripts that take one disposable test VM from nothing to a real Cloud
Hypervisor guest booted through the manager, the clustered Cloud Hypervisor
Provider and one per-host agent running the `cloudhypervisor` executor on the
host helpers. They are test tooling only: they run as root **inside a
disposable test VM with nested KVM**, never on a shared host or against an
existing cluster.

## What gets installed in the VM

Everything the enrolment runs install (`../enrolment/README.md`: k3s,
cert-manager, the test PKI, the development manager, the clustered CH
Provider), with the manager given host ledger keys so that it attests the
agent (`HOST_LEDGER_KEYS=yes`), and on top of that (`host-runtime.sh`):

- the static Cloud Hypervisor v55.0 binary and its firmware, root-owned, at
  the paths the launcher profile compiles in
  (`/usr/lib/virtrigaud/runtimes/cloud-hypervisor/55.0/...`), each checked
  against the release pin;
- `vrtg-launcher` (built with `hack/cloud-hypervisor-static.sh install` done
  first, so the cloud-hypervisor profile carries both digests) and
  `vrtg-helper` (built after it, so it pins the launcher);
- a storage pool: ext4 with project quotas (`POOL_FS=xfs` for XFS with
  reflink), mounted `nosuid,nodev` on an LVM volume (a device with a stable
  identity) over a loop file. The scope helper proves a registered pool's
  UUID through a path descriptor, which only ext4 allows: on XFS the VM
  scope can be created only before the pool is registered;
- `/etc/virtrigaud/helper.json` with VM leaves enabled (`vmLeaves`,
  `kvmGID`) and the VM uid range, and `/etc/virtrigaud/storage.json` with the
  pool, a loopback-only image source and the `cloudHypervisor` section (the
  profile's firmware path, runtime directory `/run/virtrigaud-agent/ch`);
- the packaged helper units, with a drop-in that makes the pool writable in
  the `fs` and `vmm` helpers' namespaces (the VMM inherits the `vmm`
  helper's);
- one agent instance (`../enrolment/host-provision.sh`) whose unit runs
  `--executor cloudhypervisor --dev-host-helper storage`, with
  `RuntimeDirectory=virtrigaud-agent`, `RuntimeDirectoryMode=0700` and
  `RuntimeDirectoryPreserve=yes` (a VMM's API socket and serial file outlive
  an agent restart).

## Build (on the build machine, unprivileged)

```sh
hack/cloud-hypervisor-static.sh install <dir with cloud-hypervisor-static and CLOUDHV.fd>
hack/launcher.sh build
hack/helper-nocgo.sh build
V=$(git describe --tags --match 'v[0-9]*' --always)
for c in manager provider-cloudhypervisor vrtg vrtg-agent; do
  CGO_ENABLED=0 go build -trimpath -tags virtrigaud_dev \
    -ldflags "-X github.com/projectbeskar/virtrigaud/internal/version.Version=$V" -o bin/$c ./cmd/$c
done
CGO_ENABLED=0 go build -trimpath -tags virtrigaud_dev -o bin/enrol-lab ./test/agent-lab/cmd/enrol-lab
```

The manager must carry a semantic version: a manager whose version is `dev`
refuses a Host whose persisted ledger state names a minimum manager version.

Copy `bin/*` to `$LAB/bin`, `cloud-hypervisor-static` and `CLOUDHV.fd` to `$LAB/dl`, the repository's `config/`, `packaging/` and `test/agent-lab/` to
`$LAB/repo/`, and a raw guest image (for example the Ubuntu 24.04 cloud image
converted to raw) into the VM (`LAB` defaults to `/root/lab`).

### Upgrading the testbed artefact (Cloud Hypervisor v55.0)

The profile pins Cloud Hypervisor v55.0. A testbed whose `$LAB/dl` still
holds v54.0 fails `host-runtime.sh` at its `sha256sum -c` check, before
anything is installed. The lab run downloads the v55.0 release assets into
the testbed's `dl/` and verifies them against the pinned SHA-256 values
(`host-runtime.sh`, `internal/agent/launcher/profile/cloudhypervisor.go`),
from <https://github.com/cloud-hypervisor/cloud-hypervisor/releases/tag/v55.0>:

| Asset | SHA-256 |
|-------|---------|
| `cloud-hypervisor-static` (7,709,448 bytes) | `ce7133bf535ed5a4e2a63ea1f26025445a5b1241f73ddfb81ff2fbcb2e803a59` |

The firmware (`CLOUDHV.fd`, build `ch-13b4963ec4`) is unchanged. On the build
machine, run `hack/cloud-hypervisor-static.sh install` again with the new
binary, then rebuild the launcher and the helper (in that order, so each
pins the new digests). The runtime directory moves to
`/usr/lib/virtrigaud/runtimes/cloud-hypervisor/55.0/`; the v54.0 directory
is no longer used and may be removed with the test VM.

## Running

As root in the VM:

```sh
cd "$LAB/repo/test/agent-lab/enrolment"
./setup-cluster.sh && ./pki.sh && HOST_LEDGER_KEYS=yes ./install-virtrigaud.sh
cd ../ch-boot
./host-runtime.sh h1 9461
../enrolment/enrol-online.sh h1 9461
./components.sh h1
./register-pool.sh h1
./workload.sh /path/to/noble.raw ch-boot
./evidence.sh vmm ch-boot      # and serial, status, clean
```

`components.sh` makes the host schedulable: the manager keeps a host out of
placement until every component is declared, compatible and allow-listed.
It writes a manifest of Cloud Hypervisor (the binary and the firmware), the
helper, the launcher and the agent with the digests of the installed files,
which are the ones the launcher and the units run, pins an allow-list of the
same digests in the manager's flags, and restarts the helpers, the manager and
the agent. An earlier version of the script put copies of the files in directory
system extensions, among them a Cloud Hypervisor in `/usr/bin` that no VM ran.
The script removes those extensions.

### A host installed from a host bundle

With `BUNDLE=yes` the same scripts run on a host installed from a host bundle:
no program, runtime file, unit or manifest comes from the lab. Put the manager's
programs in `$LAB/bin` (`manager`, `provider-cloudhypervisor`, `vrtg`,
`enrol-lab`), and in place of `host-runtime.sh`, `enrol-online.sh` and
`components.sh` above:

```sh
# the allow-list is the one hack/verify-host-bundle.sh --allow-list printed
# install the bundle as its README says, then:
export BUNDLE=yes
./host-runtime.sh h1 9461
../enrolment/enrol-online.sh h1 9461
PART=manager ALLOW_LISTS=/path/to/allow-list.json ACCEPTED_ORIGINS=read-only ./components.sh h1
```

The agent and the signer are then the packaged `vrtg-agent.service` and
`vrtg-agent-signer.service` with their default directories
(`../enrolment/host-names.sh`), one instance per machine, and
`host-runtime.sh` adds drop-ins under `/etc/systemd/system` and a mount unit for the pool. Give
`evidence.sh` `BUNDLE=yes` too. With `BUNDLE=yes` every script refuses to run unless
the agent, signer and helper units in use are the bundle's own files in
`/usr/lib/systemd/system`, and `components.sh` also needs `PART=manager` and `ALLOW_LISTS`. `components.sh` without `PART=manager` writes a
second set of manifests in `/etc`, which a bundle host refuses
(`duplicate_declaration`).

These scripts are still written for the lab's own units and directories
(`vrtg-agent-HOST`, `vrtg-agent-signer-HOST`, `/var/lib/vrtg-agent-HOST`), so
they do not fit a bundle host: in `ch-boot`, `crash-matrix.sh` (except its
`image` step), `measure.sh` and `mh-host.sh`; and in `../enrolment`,
`enrol-offline.sh`, `first-cert-stalled.sh`, `handshake-faults.sh`,
`provider-cert-nouid.sh`, `rekey-expired.sh`, `renewal-slow-issuer.sh`,
`revoke-latency.sh` and `watch-renewal.sh`.

`network.sh` and `op-audit.sh` take `BUNDLE=yes`, and
`../antispoof/antispoof.sh` takes the packaged unit
(`AGENT_UNIT=vrtg-agent.service`). Run on a bundle host so far: `op-audit.sh`,
`network.sh setup`, and the `setup` and `catalogue` steps of `antispoof.sh`.

`workload.sh` serves the image on `127.0.0.1` from a sandboxed
`python3 http.server` (nothing is downloaded), and creates the VMClass (1 vCPU,
1 GiB), the VMImage (raw, sha256) and the VirtualMachine (no network, a
cloud-init user data that writes `VRTG-CH-BOOT` marker lines to the serial
console).

## The first NIC

On a bundle host only `setup` has run; the other steps have not.

`network.sh` checks one virtio-net NIC end to end. It needs the run above up
to `workload.sh` (the VMClass and the VMImage exist) and the build's
`vrtg-helper` with the `net` role in `$LAB/bin`. It makes the lab bridge
`vrtgbr0` **inside the test VM** (the host address `10.77.0.1/24`, and no
uplink unless `UPLINK` names one, see "Several hosts" below), names it in
`helper.json` (`network.bridges`) and in the
storage configuration (`cloudHypervisor.network`, physical network `dev`),
installs and enables the `net` helper's units, and restarts the helpers and
the agent.

```sh
./network.sh setup
./network.sh workload ch-net     # one network; the guest takes 10.77.0.10/24
IMAGE=lab-net ./network.sh workload ch-net   # the same on the lab image (VARIANT=net)
./network.sh check ch-net        # TAP stamp, tun owner, bridge, host MAC; VMM caps; ping
./network.sh restart-agent ch-net
./network.sh stop ch-net         # the TAP goes down
./network.sh start ch-net        # and up again
./network.sh delete ch-net       # the TAP is gone
./network.sh teardown
```

**Network authorisation.** The agent requires a network authorisation for any
NIC by default (`cloudHypervisor.networkAuthorization`, absent means
`required`), so `workload` exercises the secure path: it adds a catalogue entry
(`ENTRY`, default `ch-net-entry`: untagged, or an access entry when `VLAN` is
set, the MTU of `MTU` or 1500, anti-spoofing `None`, on the physical network
`dev`) to the Provider's `HostPool`, creates a `VMNetworkAttachment`
(`ATTACHMENT`, default `ch-net-att`) naming it, and gives the VM
`networkRef`. The `HOSTPOOL` variable names the pool when the namespace holds
more than one. `LEGACY_NET=1` (on `setup` and on `workload`) is the explicit
alternative for a pool with no catalogue: `setup` writes
`"networkAuthorization": "legacy"` and the workload names the physical network
as before, so the NIC goes without an authorisation. The same switch works
through `mh-host.sh network` (setup) and `mh-ctl.sh vm` (workload); `mh-host.sh
restore` changes no configuration, so it keeps whatever `setup` wrote. These
steps were checked with `bash -n` only (not run: no lab).

`check` recomputes the TAP name and the guest MAC from the VM UID the way the
agent derives them and fails unless: the TAP is stamped for the VM and the
VMM's uid, its tun owner is root with no tun group, it is enslaved to `vrtgbr0`, with the host MAC `fe:` and the guest
MAC's last five octets; the VMM holds a `/dev/net/tun` queue and no
capability (it runs in the vmm helper's private network namespace: the
TAP is reached only through the queue it was handed); and the guest
configures its address at every boot and answers a ping from
`10.77.0.1` with the derived MAC. Evidence goes to `OUT` (default
`/root/ev-net`).

### Access VLAN and MTU (not run yet)

With `VLAN=<1-4094>` (and optionally `MTU=<1280-9216>`) set on every step,
`setup` makes `vrtgbr0` a VLAN-filtering bridge whose own port is an access
port of `VLAN` (VLAN 1 removed), carries `VLAN` tagged on the uplink, gives
the bridge and the uplink the MTU, allows the VLAN in `helper.json`
(`network.accessVLANs`) and sets `cloudHypervisor.network.accessVLAN` and
`.mtu`. The workload's guest sets the MTU on its interface itself: the VMM
is given no MTU, so nothing else tells the guest.

```sh
export VLAN=120 MTU=9000
./network.sh teardown            # a bridge made without VLAN filtering is not changed
./network.sh setup
./network.sh workload ch-net
./network.sh check ch-net        # also: exactly one bridge VLAN (120, PVID, untagged), MTU 9000, a 9000-byte ping
./network.sh check-isolation ch-net   # a probe on VLAN 121 of the same bridge does not reach the guest
./network.sh restart-agent ch-net     # the TAP is adopted and still an access port of 120
./network.sh stop ch-net && ./network.sh start ch-net
./network.sh delete ch-net
```

After a host reboot (`network.sh bridge` again, then the agent's start),
`check` must pass again on the same VM without a new Create: the agent
makes the TAP again on its recorded VLAN and MTU. A bridge without VLAN
filtering with `VLAN` set, or a bridge MTU other than `MTU`, must make the
Create fail (the agent log names the helper's `vlan` or `mtu` refusal) and
leave no TAP.

## Several hosts (control plane and hosts on separate test VMs)

The same scripts run a lab whose control plane (k3s, cert-manager, the
manager, the clustered Provider) is on one test VM and whose Cloud
Hypervisor hosts are each on another. With no new variable set, every
script behaves as in the single-VM run above.

Each test VM needs, besides its own management network:

- a **control link** between the control-plane VM and each host, with a
  static address on each end (the examples use `192.168.77.1/30` and
  `192.168.77.2/30` for the first host, `192.168.77.5/30` and
  `192.168.77.6/30` for the second). The Provider dials the agent on the
  host's address (`Host.spec.endpoint`); the host's scripts read the
  cluster through the API server on the control-plane end;
- a **data link** between the hosts, without an address, that each host
  enslaves to its lab bridge, so the guests of all hosts share one L2
  segment.

Two entry points carry the split: `mh-ctl.sh` on the control-plane VM and
`mh-host.sh` on each host. They never reach each other: the files below are
copied between the VMs by whoever drives the run (scp, for example), at the
arrows.

| # | Where | Step | Hand-off |
|---|---|---|---|
| 1 | ctl | `mh-ctl.sh install 192.168.77.1 192.168.77.5` (k3s's certificate names the control-link addresses) | |
| 2 | ctl | `mh-ctl.sh bundle h1 192.168.77.1` | `$LAB/handoff/h1/{trust,kube}` to the host's `$LAB/handoff/` |
| 3 | host | `kubectl` on `PATH` (the k3s binary is enough); `mh-host.sh runtime h1 9461` | |
| 4 | ctl | `mh-ctl.sh enrol-begin h1 192.168.77.2 9461` | `/run/vrtg-enrol-h1/request-uris` to the host |
| 5 | host | `mh-host.sh enrol-csr h1` | `/run/vrtg-enrol-h1/host.csr` to ctl |
| 6 | ctl | `mh-ctl.sh enrol-sign h1` | `/run/vrtg-enrol-h1/host-cert.pem` to the host |
| 7 | host | `mh-host.sh enrol-install h1` | |
| 8 | ctl | `mh-ctl.sh enrol-wait h1` | |
| 9 | host | `mh-host.sh components h1` | `$LAB/run/component-allow-list.json` to ctl's `$LAB/handoff/h1/` |
| 10 | ctl | `mh-ctl.sh components h1 h2` (once, for every host) | |
| 11 | host | `mh-host.sh pool h1`, then ctl `mh-ctl.sh wait-storage h1` | |
| 12 | host | `mh-host.sh images /root/lab/img/noble.raw` | the image's sha256 to ctl |
| 13 | ctl | `mh-ctl.sh objects noble.raw <sha256>` | |
| 14 | host | `mh-host.sh network h1 d0 10.77.0.1/24` | |
| 15 | ctl | `mh-ctl.sh vm vm-a h1 10.77.0.11 10.77.0.12` | |
| 16 | host | `mh-host.sh check-peer h1 vm-a` | |
| 17 | host | `mh-host.sh persist` (optional: restore the lab state at every boot) | |

Steps 3 to 9, 11, 12, 14 and 16 run on every host, with its own name,
addresses and bridge address (`10.77.0.2/24` on the second); step 15 once per
VM, with the guest addresses swapped for the other host's VM.

What the split changes, script by script:

- **Trust.** `enrolment/trust-bundle.sh` writes the files the agents trust
  (the host-agent CA, the Provider identity CA, the operation signer's
  public grant anchors and the Provider's URI); `host-provision.sh` installs
  them from `TRUST_DIR` instead of deriving them. The operation signer key
  stays on the control-plane VM: `host-provision.sh` and `mh-host.sh` refuse
  to run on a host where `signer.pem` is present, and the bundle is checked
  for private keys.
- **Enrolment.** `enrol-online.sh` takes `STEP` (`ctl-host`, `host-csr`,
  `ctl-sign`, `host-install`, `ctl-wait`; default `all`), the same steps in
  the same order, with the hand-off files under `/run/vrtg-enrol-HOST`. The
  Host's endpoint is `grpc://NODE_IP:PORT`; `NODE_IP` is required when the
  Host is created on another machine (on a single VM it defaults to the
  address of the default route, as before; `enrol-offline.sh` takes
  `NODE_IP` too). `enrol-offline.sh` also takes `STEP` (`ctl-host`,
  `host-csr`, `ws-manifest`, `ctl-request`, `host-install`, `ctl-wait`)
  for a host on another machine: `mh-ctl.sh enrol-offline STEP HOST` runs
  the cluster-side parts and `mh-host.sh enrol-offline STEP HOST` the host
  parts, with the same hand-off files as online.
- **Boot units.** `mh-host.sh boot-units HOST` installs the packaged
  `vrtg-vm-shutdown.service` and `vrtg-agent-boot-start.service` (and the
  `multi-user.target` drop-in that upholds them) for the host's agent
  instance, with drop-ins only: an alias `vrtg-agent.service` names
  `vrtg-agent-HOST.service` (the unit boot-start starts), the shutdown
  action gets the instance's flags, and boot-start runs after the lab's
  restore unit, which then leaves the agent's start to it.
  `boot-units-check HOST` prints the units' state and their lines from this
  boot and the previous one.
- **Cluster access from a host.** `bundle` creates a read-only identity
  (get, list and watch on Hosts and VirtualMachines in the Provider's
  namespace) and a kubeconfig for it whose server is the control-link
  address. `components.sh`, `register-pool.sh`, `workload.sh` and
  `network.sh` read the cluster through `LAB_KUBECONFIG` (default the
  cluster node's own kubeconfig). `setup-cluster.sh` takes `K3S_TLS_SAN`
  (and `K3S_NODE_IP`) when it installs k3s. The identity's token is valid
  for 48 hours: for a longer run, run `bundle` again and copy the new
  kubeconfig to each host. All hosts share this one identity, so each host
  can read every Host and VirtualMachine in the namespace, including a VM's
  user data; that is acceptable for a disposable lab only.
- **Components.** `components.sh` takes `PART`: `host` writes the
  manifests and the allow-list and restarts the agent;
  `manager` pins the allow-list of every host named (`ALLOW_LISTS`; the
  hosts' lists must be identical, they run the same build), restarts the
  manager and waits for `ComponentsReady` on each.
- **Pool and images.** `register-pool.sh` takes `PART=host|wait`.
  `workload.sh` takes `PART=serve` (the loopback image server, on every
  host: the agent fetches from `127.0.0.1` only) and `PART=apply` with
  `IMAGE_SHA256` (the objects, where the cluster is); a VM name `-` creates
  the VMClass and the VMImage only.
- **Placement.** `HOST_PIN=<Host>` (`workload.sh`, `network.sh workload`,
  `mh-ctl.sh vm`) applies a VMPlacementPolicy `pin-<Host>` whose hard
  constraint admits that Host only, and references it from the VM.
- **Network.** `network.sh setup` with `UPLINK=<data NIC>` enslaves it to
  the bridge (it must have no address; if systemd-networkd manages it, a
  drop-in keeps it in the bridge across a reconfiguration). Each host takes
  its own `HOST_ADDR`, each guest its own `GUEST_ADDR`. `PEER_ADDR` makes the
  guest ping that address until it answers or `PING_WAIT` (600 s) passes,
  and write `VRTG-PING ok ...` or `VRTG-PING fail ...` to its serial console;
  `network.sh check-peer VM`, on the VM's host, waits for that line.

Sizing: with three test VMs (control plane 6 GiB, each host 9 GiB) keep
`VM_LEAVES=2` per host and the 1 GiB class: each host's VM scope reserves
`VM_LEAVES` x 2 GiB.

### Fencing mode

`FENCING=yes mh-ctl.sh install ADDR...` installs the control plane with
the fencing profile of `enrolment/install-virtrigaud.sh` (two manager
replicas with leader election and the fencing authority, an external
authority log store in the control-plane VM, a development clock-floor
reset custody; see `enrolment/README.md`, "Fencing mode"). Every other step
is unchanged: `bundle` then also carries the reset pins, and hosts enrolled
afterwards are in fencing mode. Three more steps read the result:

- `mh-ctl.sh managers`: each replica's unit, main pid and election
  identity, and which one holds the election Lease;
- `mh-ctl.sh leader`: the leading replica's unit and pid (to stop or kill
  exactly that process);
- `mh-ctl.sh fencing`: the Lease's fencing annotations (term nonce,
  generation, one epoch per fencing Provider), the authority ConfigMaps,
  the Provider's `status.fencing` and conditions, each Host's conditions;
  `mh-host.sh mode HOST`, on the host, prints the enrolment mode its
  certificate carries and the agent's fencing log lines.

### A power-cycled host

The lab sets some of a host's state up by hand: the pool's loop device and
volume group, the pool mount, the lab bridge and its uplink, the image server; and it starts the signer and the agent
without enabling them. A host test VM that is powered off and on comes back
without them. `mh-host.sh restore` brings exactly these back, in that
order, then starts the signer and the agent; it is idempotent, and
`mh-host.sh persist` runs it at every boot (a oneshot unit,
`vrtg-lab-restore.service`). `runtime`, `network` and `images` record what
it needs in `$LAB/run/mh-host.env`. It never edits the agent's state or
configuration and never touches a VM: what the agent and the manager do
after the restart (re-attestation, recovery of interrupted operations,
powering a VM on again) is the product's.

Not covered yet: the crash matrix, `measure.sh` and `evidence.sh` read the
VM's host locally and still expect one machine.

### Observing, partitions and manager failures

Three more scripts run on the control-plane VM. They change nothing on the
hosts.

- `mh-observe.sh` only reads the cluster:
  - `timeline OUT [INTERVAL]` records, until `timeline-stop OUT`, one
    timestamped line per Host and VM each time its observed state changes
    (every Host condition as `type=status/reason`; a VM's host, phase, power
    state and Ready condition with its message). The heartbeat is printed
    but is not a change on its own.
  - `host HOST` and `vm VM` print the conditions with their last
    transition times and messages (a VM also its operation attempts and
    events).
  - `placement [PREFIX]` prints, per Host, the VMs bound to it, the VMs
    bound to none with their `Placed` condition, and `spread max= min=
    diff=` over the Hosts. `order VM...` prints each VM's creation time and
    when its `Placed` condition last changed.
- `partition.sh` cuts the control link to one host on the control-plane
  VM only: `cut IFACE` / `heal IFACE` (link down and up) or `drop IFACE
  in|out|both` / `undrop IFACE` (nftables drop rules in a table of their
  own, `inet vrtg_lab_partition`; `out` also drops what this VM forwards,
  since the Provider runs in a pod). The data link between the hosts is
  never touched, so the guests' network stays up. `ping-log ADDR OUT` and
  `ping-stop OUT` keep a timestamped ping running (on whichever VM it is
  started) and count the replies and the losses.
- `leader-kill.sh` (fencing profile) SIGKILLs exactly one manager
  replica's main pid: `now` (the leader), `on-log REGEX [DELAY_MS]` (the
  leader, at the first matching line of its journal), `term-start
  [DELAY_MS]` (the leader, then the replica that acquires the Lease after
  it, that long after its acquisition line), `graceful` (systemctl stop of
  the leader, wait for the new holder, start it again), `provider` (the
  Provider container's main process) and `wait-leader`. systemd starts a
  killed replica again. A log-triggered kill lands shortly after the logged
  point (journald latency, typically tens of milliseconds), not at an exact
  in-process position. For an exact position, `crash-arm POINT[:N]` gives
  the Lease to a replica started with the manager's development crash hook
  (`--dev-crash-at`, through a runtime drop-in that also sets `Restart=no`),
  `crash-wait` waits for its exit (code 86) and the next leader, and
  `crash-disarm` starts it again without the flag.
- A point that only a new leader reaches (for example the retirement of an
  attempt the previous leader prepared but never sent) needs two armed
  replicas: `crash-arm after-prepared`, then `crash-arm-next
  before-retire-cover` arms the follower too. After the first exit,
  `crash-disarm` starts the first replica again unarmed (so a replica is
  there to take the Lease at the second exit), then `CRASH_SLOT=next
  crash-wait` and `CRASH_SLOT=next crash-disarm` do the same for the second.

```bash
./leader-kill.sh crash-arm after-prepared
./leader-kill.sh crash-arm-next before-retire-cover
kubectl -n infra patch vm VM --type merge -p '{"spec":{"powerState":"Off"}}'
./leader-kill.sh crash-wait 240 120
./leader-kill.sh crash-disarm
CRASH_SLOT=next ./leader-kill.sh crash-wait 300 120
CRASH_SLOT=next ./leader-kill.sh crash-disarm
```

`mh-ctl.sh vm NAME - GUEST_ADDR` creates a VM that is not pinned: the
scheduler chooses its host. `mh-ctl.sh vm NAME policy:POLICY GUEST_ADDR`
references an existing VMPlacementPolicy instead (`POLICY_REF` of
`network.sh workload`).

`power-loop.sh run VM OUT` (control-plane VM) keeps one VM cycling Off and
On, logging each step's duration or timeout to OUT, until `power-loop.sh
stop OUT`; it is the load that runs on every host while a failure is
injected.

`op-audit.sh HOST [SINCE]` (on a host) reads the agent's JSON journal and
prints, per operation id, how many times it was accepted, how many times
each step started and ended, and its terminal state; then
`ops= accepted-twice= step-started-twice= no-terminal=` and a `REPEAT` line
with timestamps for each operation accepted, or step started, more than
once. Whether a repeat is a duplicate execution or an allowed recovery
replay is for the reader to judge from the timestamps. A run again of a
Delete step the executor refused not ready (its `operation step` lines carry
`retry` above 0; the refused run did nothing) is not counted as a start: it
shows as `+Nr/Me/Kf` after the step's counts (N runs again started, M ended,
K of them failed).

## Crash recovery and leaks

`crash-matrix.sh` kills one component at a chosen executor step and checks
that the VM converges; its leak mode runs create and delete cycles. It
needs the run above up to `workload.sh` (the VMClass and a VMImage exist)
and no other VM on the host.

```sh
./crash-matrix.sh matrix                         # every cell
OPS=delete TARGETS=agent ./crash-matrix.sh matrix
./crash-matrix.sh cell create launch vmm         # one cell
./crash-matrix.sh image /root/lab/img/tiny.raw tiny-raw
IMAGE=tiny-raw ./crash-matrix.sh leak 1000
./crash-matrix.sh check                          # nothing left?
```

A cell runs one operation (`create`, `poweroff`, `poweron` or `delete`) on
a VM of its own and kills the agent, the vmm helper or the manager (also
the scope or fs helper, or the Provider's pod) when the agent logs that the
executor starts the step (`operation step`, phase `start`; `PHASES=end` for
the moment the step returned, `KILL_DELAY` to land inside it). The steps
are the executor's plans: Create `prepare-storage`, `launch`, `boot`,
`wait-running`; PowerOff `power-off`; PowerOn `boot`, `wait-running`;
Delete `stop`, `kill`, `storage-delete`, `forget`. A cell passes when the
killed component runs again, the VM reaches the operation's goal, at most
one VMM runs for it (in its leaf), no operation ended OutcomeUnknown (unless
its reason is listed in `ALLOW_UNKNOWN`), and nothing is left once the VM is
deleted. A cell whose step line never appeared is recorded `NOKILL`, not
passed.

The leak mode creates, powers off and deletes VMs in a loop, checks every
`LEAK_CHECK_EVERY` cycles (default 50) and at the end that no VMM or
launcher process, VM leaf, uid claim (agent or vmm helper), binding or
staging file, VM record or runtime directory is left, and samples the
agent's and the helpers' memory, descriptors and threads and the agent's
state directory size. The executor copies the image for every VM, so a
small raw image keeps a cycle short; the VMM reports Running without a
bootable guest.

`leakpar W SECONDS` runs W loops at once; each loop checks only its own
VM's leftovers, and the host-wide check runs once every loop has ended.
Keep W within the helper's `vmLeaves.maxVMLeaves` (`VM_LEAVES` of
`host-runtime.sh`): a create beyond the cap is refused by the vmm helper.

Long runs: every long phase has a wall-clock cap (`RUN_MAX_SECONDS`; the
matrix defaults to 4 h, the leak mode to 10 h, `LEAK_MAX_SECONDS` still
applies), `OUT/progress.txt` is rewritten every minute with the phase,
iteration, completed count, failures and time, a TERM or INT records the
completed count before exiting, and each run writes
`OUT/manifest-<time>.txt` with the commit under test (set `RUN_COMMIT`), the
installed binaries' digests and the agent's reported version.

Results go to `OUT` (default `/root/ev-crash`): `summary.tsv`, and per cell
or leak run the agent, helper and manager journals and the checks.

A delete cell lets the guest boot before it deletes the VM: it waits for
the first `VRTG-LAB-READY` line on the VM's serial console (`GUEST_MARKER`),
at most `WAIT_GUEST` seconds (default 60). The lab image below writes that
line from a unit after `basic.target`; on any other image the cell's
cloud-init `bootcmd` writes it. `GUEST_MARKER=` (empty) restores the fixed
wait. State polls run every `POLL` seconds (default 1).

## A faster loop: lab fixtures

These are test fixtures only. They change nothing in the agent: the image
identity (the VMImage's sha256), the disk ownership and the binding's copy
and verify stay as they are.

The baseline they address (nested KVM, warm image cache, medians): created
to Running 56 s, about 48 s of it the copy of the raw noble image into the
VM's binding (ext4 pool, no reflink); VMM start about 0.5 s; guest ready
(cloud-init finished) about 172 s after boot; cold create 182 s, about 93 s
of it the image fetch, verify and publish.

### A small lab image

`lab-image.sh` builds a small raw image from the verified noble raw image,
inside the test VM, through a loop device (no `virt-customize`, no
`qemu-nbd`, no chroot, nothing from the image runs):

```sh
export SRC_SHA256=$(kubectl --kubeconfig /etc/rancher/k3s/k3s.yaml -n infra \
  get vmimage noble-raw -o jsonpath='{.spec.source.http.checksum}')
./lab-image.sh /root/lab/img/noble.raw /root/lab/img/lab-min.raw
VARIANT=net ./lab-image.sh /root/lab/img/noble.raw /root/lab/img/lab-net.raw
./crash-matrix.sh image /root/lab/img/lab-min.raw lab-min
./crash-matrix.sh image /root/lab/img/lab-net.raw lab-net
IMAGE=lab-min ./crash-matrix.sh leak 100
```

`SRC_SHA256` (or a `<source>.sha256` file) is the digest the lab already
pins for the raw noble image: the `noble-raw` VMImage's checksum, recorded
when the image was converted from the verified upstream cloud image. The
script refuses a source that does not match it.

| Edit | min | net |
|---|---|---|
| cloud-init `datasource_list: [NoCloud, None]`, `growpart` and `resize_rootfs` off, ed25519 host keys only | yes | yes |
| cloud-init `network: {config: disabled}` | yes | no |
| `systemd-networkd-wait-online` | masked | `--any --timeout=20` (`WAIT_ONLINE_TIMEOUT`) |
| snapd and its seeding, apt, motd and other timers, multipathd, the Pro client | masked | masked |
| `vrtg-lab-ready.service` (after `basic.target`): `VRTG-LAB-READY variant=<v> uptime=<s> boot_id=<id>` on `ttyS0` | yes | yes |
| pruning (`PRUNE`): documentation, manual pages, firmware blobs, driver trees for hardware a VM does not have, snap seeds, apt caches, logs | yes | no |
| `fstrim`, root filesystem shrunk to its minimum plus `SLACK_MIB` (384), partition and file shrunk, backup GPT moved | yes | yes |

The partition table is rewritten by `lab-image-table.py`, which keeps the
disk and partition GUIDs, types and names and changes only the root
partition's size (the root partition must be the last on the disk, as in
the noble image). `SALT=<anything>` gives a rebuild another digest, so its
first create is a cold-cache sample without evicting the agent's cache. The
test VM needs e2fsprogs 1.47 or newer (Ubuntu 24.04).

With `growpart` off, a VMClass disk larger than the image leaves the extra
space unpartitioned in the guest. The net variant is for the NIC test; its
network waits are bounded, not removed.

On the Ubuntu 24.04 cloud image the root filesystem is not shrunk:
resize2fs estimates its minimum at 2539 MiB of a 2559 MiB filesystem with
1487 MiB used, so with `SLACK_MIB` added nothing is gained, the partition
and the file keep their size (virtual 3584 MiB) and only pruning and
`fstrim` reduce the allocated size (1784 to 1655 MiB for `min`). The cold
create therefore does not get faster from this image.

### The source is sparse, and the agent keeps it sparse

The agent already preserves holes, so no product change is needed for a
sparse source to pay off:

- the image fetch (`internal/agent/storage/cache/fetch.go`, `Stream`) does
  not write aligned all-zero 64 KiB chunks, so a cache entry is sparse;
- the binding's root disk is a reflink (`FICLONE`) or, on ext4, a sparse
  copy (`fsx.CopySparse`, `SEEK_DATA` and `SEEK_HOLE`), so the warm create
  copies the allocated bytes only, not the virtual size.

What the virtual size still costs: the fetch transfers and hashes every byte
of the image, holes included (the VMImage's sha256 is over the whole file),
so the cold create scales with the virtual size. Both the allocated and the
virtual size shrink with the lab image. `measure.sh` records both in each
run's header.

Candidate product improvements, not made here and not measured yet:
`copy_file_range` for the data extents in `CopySparse` (an in-kernel copy
on ext4, without the user-space buffer), and skipping all-zero chunks inside
data extents as the fetch does. Measure the copy first: `prepare_storage_s`
in `measure.sh` against the image's allocated size gives the copy rate.

### Reflink (XFS) pools: not usable for this loop

The agent supports XFS pools with reflink: the pool probes detect it and the
binding's root disk is then a clone, which would remove the copy (about
48 s) almost entirely. The Cloud Hypervisor loop cannot use one yet. The
scope helper proves a registered pool's filesystem UUID through a path
descriptor (`internal/agent/hostsup/server/scope_mount_linux.go`). The only
route there is `fstatfs`, which identifies ext4 only. XFS needs an ioctl
on a readable descriptor, which the scope role cannot open on the agent's
pool root (mode 0711). The check runs whenever the scope is created
(`scopeBackend.create`): at the first start, after a reboot of the test VM,
and whenever the scope is lost. On XFS, a run would therefore depend on a
scope created before the pool was registered that never has to be created
again. No run has shown that this holds through a crash matrix, so XFS is
not offered as a lab option here. `POOL_FS=xfs` stays in `host-runtime.sh`
for storage-only runs. Making it usable needs a route for XFS in the scope's
identity check, which is a product change.

### Readiness without waiting for cloud-init

Nothing in the crash matrix or the leak test needs cloud-init to finish:
`Running/On` is the VMM's state, and the delete cells need only a booted
guest (the serial marker). `measure.sh` waits for cloud-init's final message
only with `CLOUDINIT=yes` (the default, so that the before and after runs
record it). Every wait polls instead of sleeping a fixed time: the VM's
state every `POLL` seconds (1 in the crash matrix, 0.5 in `measure.sh`),
the serial file every 0.25 s in the crash matrix and every `POLL` seconds in
`measure.sh`.

### Fixtures kept across phases

Build and install once, then run every phase against the same fixtures:

| Kept for the whole run | Created and removed per cycle |
|---|---|
| k3s, cert-manager, the manager and the clustered Provider | the VirtualMachine |
| the agent instance, its enrolment, the helpers, the pool | the VM's binding, leaf, uid claim, runtime directory and VM record |
| the loopback image server (`vrtg-lab-images`) | |
| the VMClass, the VMImages and the agent's image cache | |

`workload.sh` restarts the image server only when its unit changed, and both
it and `crash-matrix.sh image` reuse the image's digest from
`<image>.sha256` while the file is unchanged (size and modification time),
instead of hashing a multi-GiB image in every phase. Publish each image once
and select it per phase with `IMAGE=`. Do not rerun `host-runtime.sh` or
the enrolment between phases. `./crash-matrix.sh check` confirms that a
phase left nothing behind before the next one starts.

### Parallel runs

Each VM has its own binding, leaf, uid and runtime directory, so VMs can run
side by side. The limits are the host's:

- **Concurrent VMs** are capped by the helper's VM leaves:
  `VM_LEAVES=<n> ./host-runtime.sh ...` (default 2; the VM scope's memory
  budget is n x 2 GiB, which the test VM must have to spare), and by the
  pool's free space (each binding holds the image's allocated bytes plus
  headroom).
- **Crash cells never run in parallel** with anything. A kill of the agent,
  the vmm helper or the manager hits every VM on the host, and the cell's
  checks would see the other VMs' operations.
- **Leak loops** can run side by side only with distinct VM names. Their
  global leftover checks see each other's VMs as leftovers; a separate
  harness change makes those checks per loop.
- **`measure.sh` runs alone**: its numbers are per host, and a parallel
  copy or boot changes them.
- **`lab-image.sh`** needs no agent and can run at any time, but its I/O
  changes measurements: build images before measuring.

### Measuring before and after

`measure.sh` runs N create, ready and delete cycles and writes one TSV per
run (`OUT`, default `/root/ev-measure`):

```sh
IMAGE=noble-raw LABEL=before ./measure.sh run 5
IMAGE=lab-min   LABEL=after  ./measure.sh run 5
./measure.sh compare /root/ev-measure/before-*.tsv /root/ev-measure/after-*.tsv
# a cold sample: a never-fetched image
SALT=$(date +%s) ./lab-image.sh /root/lab/img/noble.raw /root/lab/img/lab-cold.raw
./crash-matrix.sh image /root/lab/img/lab-cold.raw lab-cold
IMAGE=lab-cold LABEL=cold COLD=yes ./measure.sh run 1
```

Columns: `created_running_s`; the Create plan's steps (`prepare_storage_s`,
`launch_s`, `boot_s`, `wait_running_s`, from the agent's step lines);
`running_marker_s` and `marker_uptime_s` (wall clock from Running/On, and
the guest's own uptime, at the first `VRTG-LAB-READY` line);
`running_cloudinit_s` and `cloudinit_uptime_s` (the same at cloud-init's
final message); `delete_s`; `cycle_s`. `summary` reports the warm and the
cold cycles apart. Record the before and after medians with the image's
allocated and virtual size from the header.

Expected effect, **estimated, to be confirmed by the next lab run**:

| Change | Baseline | Expected |
|---|---|---|
| Guest ready (marker instead of cloud-init finished, no network waits) | about 172 s after boot | tens of seconds after boot: the `systemd-networkd-wait-online` timeout (120 s by default) and the datasource and snapd waits are gone |
| Delete cells' guest wait | 60 s fixed | the time to the marker |
| Warm create (copy scales with allocated bytes) | about 48 s copy | lower in proportion to the allocated size the build reports |
| Cold create (fetch and hash scale with the virtual size) | about 93 s fetch, verify and publish | lower in proportion to the virtual size (the noble raw image is 3.5 GiB) |
| State polls | every 2 s | every 1 s: about 0.5 s less per wait |

## Known limits (this version)

The second run reached the VMM spawn and stopped there:

- **The vmm helper cannot start a workload under its packaged unit.** The
  helper starts the launcher directly into its leaf with `clone3`
  (`CLONE_INTO_CGROUP`), and the unit allows `clone3` by name, but it also
  sets `RestrictNamespaces=yes`, under which systemd answers `ENOSYS` to
  every `clone3` (it cannot inspect `clone3`'s flags). Every SPAWN fails
  with `fork/exec ...: function not implemented`. The unit keeps the
  setting; the spawn path needs another way to start a process in its leaf.


The first run stopped before the guest booted, on three findings:

1. **The agent unit and the storage layer.** The packaged agent unit sets
   `RestrictSUIDSGID=yes`; systemd then answers `ENOSYS` to every `openat2`
   (it cannot inspect `openat2`'s mode argument), and the storage layer
   (`internal/agent/storage/fsx`) refuses to run without `openat2`. The agent
   logs `the local storage cannot be started ... openat2 is not available`
   and runs no storage operation. The unit keeps the setting; the storage
   layer is to gain a resolver with the same guarantees for that case (a
   separate change), and this run waits for it.
2. **The VM scope and a registered XFS pool.** `ENSURE_SCOPE` opens each
   pool's mount root as a path descriptor (search permission only) and proves
   its UUID through it. On ext4 that works after registration (`f_fsid`); on
   XFS the UUID needs an ioctl on a readable descriptor, which the `scope`
   role (no effective capability) cannot open on a registered pool root (the
   agent's, mode `0711`), so the scope is refused there.
3. **Scheduling on the clustered Provider.** The manager holds a new clustered
   VirtualMachine before scheduling unless its Provider reports the
   owner-filtered `ListVMs` (`Placed=False`, `ProviderLacksListOwnerFilter`);
   the clustered Cloud Hypervisor Provider does not serve `ListVMs` yet (a
   separate change adds it, with the agent's `ListVMs`), so no Create is
   sent.
