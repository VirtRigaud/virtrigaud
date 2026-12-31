# Per-host agent (development builds only)

`vrtg-agent` is the agent a clustered Provider with one agent per host
(`spec.type: cloudhypervisor`) will route to: one process per host, serving
that Provider over mutually authenticated TLS. This page describes the agent
as it is today: a process that starts, checks its host, opens and recovers
its operation store and answers reads with host-signed answers. A
**development build** also executes signed operations, at most once each,
through its development fake executor, and answers `TaskStatus` and
`Describe` from its store with signed, request-bound answers (see
[Operations](#operations)), and the owner-filtered `ListVMs` from the owners
its store recorded (see
[Owner-filtered ListVMs](clustered-agent-provider-development.md#owner-filtered-listvms));
a release build refuses every mutating call. It
creates no VM, scope, cgroup or process, and holds no Linux capability. It
does not hold its host private key either: a separate signer process, run as
its own user, does (see [Host key signer](#host-key-signer)).

Nothing here is part of a release. No release workflow, container image or
make target builds `vrtg-agent` (a test in `cmd/vrtg-agent` checks the
release workflow, the CI workflow and the `Makefile`).
`hack/build-dev-preview.sh` builds it, with the other development-build
programs of a technology preview, on your own machine and publishes nothing
(see [Releasing: prereleases](../RELEASING.md#prereleases)); a separate
workflow can build, sign and publish them for a listed prerelease, but it has
never run and lists no tag (see
[Development preview files](dev-preview-artefacts.md)); the same commit
gives the same bytes in any directory, and `--compare` checks two builds. The Provider that
routes to it, also for development builds only, is described in
[`clustered-agent-provider-development.md`](clustered-agent-provider-development.md).

## Builds

| Build | Command | Executor | Development flags |
|-------|---------|----------|-------------------|
| Development | `go build -tags virtrigaud_dev -o bin/vrtg-agent ./cmd/vrtg-agent` | `none` (default) or `fake` | accepted |
| Release (no tag) | `go build -o bin/vrtg-agent ./cmd/vrtg-agent` | `none` only | `--executor=fake`, `--dev-trust-dir`, `--dev-enrolment-file` refuse the start (exit 2) |

The `none` executor implements no operation kind and performs nothing. The
`fake` executor (`internal/agent/executor/fake`) keeps small JSON files under
`<state dir>/fake-executor/` that stand in for VMs; it is compiled only with
the `virtrigaud_dev` tag, so a release binary does not contain it (a test
checks the release build's dependency list). It appends a line naming each
effect to `intents.log` before performing it and to `effects.log` after, so a
crash never leaves an effect that neither log names; a Create's define writes
the VM file before its effect marker, so a crash between the two leaves a VM
that inspection recognises as the define's effect, never a marker without its
VM. Neither build links Kubernetes or the VirtRigaud API packages.

## Subcommands and flags

| Command | What it does |
|---------|--------------|
| `vrtg-agent run` | Runs the agent until SIGTERM or SIGINT. |
| `vrtg-agent signer` | Runs the host key signer until SIGTERM or SIGINT: a separate process and user that holds the host private key and signs for the agent over a Unix socket (see [Host key signer](#host-key-signer)). The same in a release and a development build; it has no development-only setting. |
| `vrtg-agent shutdown-vms` | Stops every VM of the executor, only while the host is shutting down (see [Units](#systemd-units)). |
| `vrtg-agent boot-start` | Development builds only (a release build prints that it is not available and exits 1). Starts the agent at most once per boot (a soft reboot counts as a boot), while `vrtg-agent.service` is enabled: the action of `vrtg-agent-boot-start.service` (see [Units](#systemd-units)). `--runtime-dir` (default `$RUNTIME_DIRECTORY`, then `/run/vrtg-agent-boot-start`) holds the once-per-boot markers. |
| `vrtg-agent enroll csr` / `enroll install` | Development builds only (a release build prints that it is not available and exits 1). The two steps of host enrolment: `csr`, run as the signer's user, creates the host key and writes the certificate signing request; `install`, run as the agent's user, checks and installs the issued certificate (see [Enrolment](#enrolment)). |
| `vrtg-agent pool register` / `reregister` / `adopt` / `ack-fault` / `resume-grow` / `status` | Development builds only (a release build prints that it is not available and exits 1). Local storage pool administration, run as root, through the running agent's root-only admin socket (see [Storage pools](#storage-pools-development-builds)). |
| `vrtg-agent store set-aside` | Development builds only (a release build prints that it is not available and exits 1). Run as the agent's user on a stopped agent: moves a quarantined operation store, whole, into an archive, for a fresh store under a new enrolment (see [Recovering a quarantined host](#recovering-a-quarantined-host)). |
| `vrtg-agent version` | Prints the version. |

`run` and `shutdown-vms` take the same flags:

| Flag | Default | Meaning |
|------|---------|---------|
| `--state-dir` | `/var/lib/virtrigaud-agent` | State directory: clean absolute path. |
| `--listen-address` | `:9460` | Address served to the Provider. |
| `--drain-timeout` | `30s` | How long a stop waits for running calls. |
| `--scrub-interval` | `1h` | How often the operation store reads every record and verifies it against its live-state digest. Must be positive; the scrub cannot be switched off. A scrub that finds damage quarantines the store (`journal_corrupt`), and the service status shows it. |
| `--inventory-interval` | `60s` | How often the agent collects its host inventory, from `30s` to `600s` (see [Host inventory](#host-inventory)); a change in a manifest or extension directory also triggers a collection. |
| `--signer-socket` | `/run/virtrigaud-signer/signer.sock` | The signer's Unix socket: clean absolute path. The agent signs only through it. |
| `--signer-user` | `virtrigaud-signer` | The signer's user, a name or a uid. The agent talks to no other peer on the socket. |
| `--signer-key-file` | `/var/lib/virtrigaud-signer/host.key` | The host key file the signer reads. The agent never opens it; it checks that it cannot read it (see [Host checks](#host-checks)). |
| `--executor` | `none` | `none`, or in a development build `fake`, `fakestorage` (fake VMs on real local storage) or `cloudhypervisor` (real Cloud Hypervisor VMs on real local storage, Linux only; needs `--dev-storage-config` and `--dev-host-helper=storage`, see [Cloud Hypervisor executor](#cloud-hypervisor-executor-development-builds)). |
| `--dev-trust-dir` | (empty: `/usr/share/virtrigaud/trust`) | Development builds only: another trust configuration directory. The start-up checks still apply to it. |
| `--dev-enrolment-file` | (empty) | Development builds only: the development enrolment file. |
| `--state-disk-reserve-bytes` | `0` (128 MiB) | Development builds only: the free space the state directory's filesystem must have for new operations (see [Free space on the state filesystem](#free-space-on-the-state-filesystem)). At most 2^50; negative is refused; the check cannot be switched off. |
| `--state-disk-reserve-inodes` | `0` (16,384) | Development builds only: the same bound for free inodes. |
| `--dev-host-helper` | (empty: off) | Development builds only: `off`; `identify`: at start, identify the three privileged host helpers and refuse to start unless each one authenticates and matches; or `storage` (needs `--executor=fakestorage` or `cloudhypervisor`): identify them, then run the VM scope watcher and set the local storage's per-binding project quotas and security labels through them (see [Host helpers](#host-helpers-development-builds) and [Per-binding project quotas and labels](#per-binding-project-quotas-and-labels-development-builds)). A release build refuses the flag with any value. |

`shutdown-vms` also takes `--timeout` (default `5m`).

`signer` takes its own flags:

| Flag | Default | Meaning |
|------|---------|---------|
| `--socket` | `/run/virtrigaud-signer/signer.sock` | The Unix socket to serve: clean absolute path. Its directory must be owned by the signer's user and grant nothing to others and no write to its group. |
| `--key-file` | `/var/lib/virtrigaud-signer/host.key` | The host private key: a regular file (not a symbolic link) owned by the signer's user with no permission for group or others, ECDSA P-256, PEM. |
| `--agent-user` | `virtrigaud-agent` | The only user served, a name or a uid. It must not be the signer's own user. |
| `--max-signs-per-second` | `50` | The sustained rate limit of the answer budget (signed host answers). |
| `--sign-burst` | `100` | The answer budget's burst size. |
| `--max-handshake-signs-per-second` | `20` | The sustained rate limit of the handshake budget (TLS handshakes). |
| `--handshake-sign-burst` | `40` | The handshake budget's burst size. |
| `--log-interval` | `1m` | How often the signature counters are logged (only while they change). |

The signer refuses to run as root.

## Supported host kernels

The per-host agent of the clustered Cloud Hypervisor Provider needs **Linux
6.8 or newer** on every host it runs on. Hosts on an older kernel are not
supported; that includes RHEL 9, Rocky Linux 9 and AlmaLinux 9 (kernel 5.14),
whatever the distribution backported. Ubuntu 24.04 LTS (6.8), Fedora 40 and
later, and Debian 13 meet the floor.

The agent enforces the floor itself: it reads the running release with
`uname(2)` and compares its major and minor version with the floor
(`kernelrel.AgentFloor` in `internal/agent/internal/kernelrel`, the one place
it is written down). A distribution suffix is ignored, so
`6.8.0-55-generic` and `6.12.9-200.fc41.x86_64` pass and
`5.14.0-503.el9.x86_64` is refused. On an older kernel, or when the release
cannot be read or parsed:

- the agent refuses to start, before it opens its store, with the reason
  `KernelTooOld` (check `kernel-floor`; see [Host checks](#host-checks)), and
  the message names the floor and the running release, for example
  `KernelTooOld (kernel-floor): the running kernel "5.14.0-503.el9.x86_64"
  (5.14) is below the agent's kernel floor 6.8; the per-host agent needs
  Linux 6.8 or newer`;
- `vrtg-agent enroll csr` makes no host key and writes no request, and
  `vrtg-agent enroll install` installs no certificate (see
  [Enrolment](#enrolment)), so a host the agent would refuse to start on is
  never enrolled.

The floor is not reported in the host inventory. Every agent that answers
has passed the check, and adding the kernel release or a floor result to the
inventory would need a new inventory version (a contract change). The
inventory's kernel-derived feature probes (`clone_into_cgroup`,
`pidfd_info_exit`) use the same release parser.

Some sections below describe what the agent does on a 5.14 kernel. Those
descriptions are kept because they explain the code, but the agent no longer
starts on such a host.

## Host layout

| Path | Owner, mode | Content |
|------|-------------|---------|
| `/var/lib/virtrigaud-agent/` | agent user, `0700` | State directory, on persistent block-device-backed storage. |
| `…/state.db`, `anchor.log`, `store.marker`, `state.db.lock`, `quarantine`, `witness/` | agent user | The operation store (journal, anchor log, markers, witness files). |
| `…/set-aside-stores/`, `store-set-aside.json` | agent user, `0700` and `0600` | Only after a recovery: the operation stores that were set aside, and the record the agent checks at start (see [Recovering a quarantined host](#recovering-a-quarantined-host)). Keep both. |
| `…/host-id` | agent user, `0600` | Provisioning marker: the host's URI identity, `spiffe://<trust domain>/virtrigaud/host/<namespace>/<host>`, written when the host is provisioned. |
| `…/pki/` | agent user, `0700` | `host.crt` only: the host identity certificate, PEM, the leaf only, `0600`. The host private key is **not** here, and the agent refuses to start when a file of that name is. |
| `/var/lib/virtrigaud-signer/` | signer user, `0700` | The signer's state directory. `host.key`: the host private key, ECDSA P-256, PEM, PKCS #8 or SEC 1, `0600`, owned by the signer's user. The agent's user cannot read it. Never put it in a backup. |
| `/run/virtrigaud-signer/` | signer user, group agent, `2750` | The socket directory; `signer.sock` (`0660`) takes the agent's group from the setgid directory. No access for others, and the agent's group cannot write the directory, so it cannot replace the socket. |
| `…/fake-executor/` | agent user, `0700` | Fake VMs (development builds with `--executor=fake`). |
| `/usr/share/virtrigaud/trust/` | root, not writable by the agent | Trust configuration, meant to come from the host's signed, read-only system image (see [Limits](#limits): today the agent checks only that it cannot write it). |

The trust configuration directory holds four files, all required:

| File | Content |
|------|---------|
| `host-ca.pem` | The CA certificate(s) that issue host identity certificates. |
| `provider-ca.pem` | The CA certificate(s) that issue Provider identity certificates. This issuer is a development stand-in until the Provider identity path is defined. |
| `grant-anchors.pem` | The operation grant anchors. Under custody, the authority anchor's `anchor.crt` (see [Authority custody](authority-custody.md)). Grants are accepted only from a chain whose issuer names its authority generation and whose leaf is valid for at most one hour and five minutes ([Generation binding](operation-grants-manager.md#generation-binding)). |
| `provider-sans` | The Providers the agent serves, one per line: `spiffe://<trust domain>/virtrigaud/provider/<namespace>/<name>`. Blank lines and `#` comments are ignored. |
| `reset-pins` | Optional (development builds, fencing mode). The clock-floor reset issuers, one per line: the SHA-256 digest of the issuer's DER `SubjectPublicKeyInfo` (64 hex digits) and the end of its cryptoperiod (RFC 3339). See [The reset at the host](fencing-recovery-requests.md#the-reset-at-the-host). |
| `time-pins` | Optional (development builds, fencing mode). The authenticated time sources, one per line: the source's name, its Ed25519 public key (64 hex digits) and the end of its cryptoperiod (RFC 3339). |

The grant anchors, the host identity CA and the Provider identity CA must be
three separate hierarchies: the agent refuses a trust configuration in which
any two of them share a certificate, a key or an issuer, or in which one
signed, or chains to, the other. Whoever holds the key of one of them must
not be able to issue a credential of another role (for example, the host
identity CA's key holder must not be able to issue a grant signer).

Every file of the trust configuration and of `pki/` (and the signer's key file) is opened without
following a symbolic link and checked on the open descriptor before it is
read: a regular file of at most 1 MiB, owned by root (trust configuration,
not writable by group or others) or by the agent's user (`pki/`, no
permission for group or others).

The host certificate must chain to `host-ca.pem`, certify the host key (the
public key the signer reports), carry
the server-authentication usage, not be a CA, be valid now, and carry exactly
these URI subject alternative names (see
[`host-agent-enrolment.md`](host-agent-enrolment.md#the-enrolment-record)):
the host's URI identity and, under the same trust domain,
`spiffe://<td>/virtrigaud/record/enrolment/<32 hex>`,
`spiffe://<td>/virtrigaud/record/provider/<Provider UID>`,
`spiffe://<td>/virtrigaud/record/install/<32 hex>` and
`spiffe://<td>/virtrigaud/record/mode/identity`.

## Start-up order

| Step | What happens | On failure |
|------|--------------|------------|
| 0 | Host checks (below); the signer is reached and its public key fetched (if the signer is not there yet, the agent waits for it without a time limit, serving nothing (no listener, no store opened), and sends `READY=1` with `STATUS=waiting for the host key signer`, so that a signer that is down for minutes neither holds up the boot (`multi-user.target`) nor `systemctl start`, nor uses up the agent's start rate limit; here "ready" means started and waiting, and every call fails until the signer arrives; `READY=1` follows again, with the trust state, when start-up ends; a stop during the wait exits 0); then the trust configuration and the host identity are loaded, the host certificate must certify the signer's key, and the provisioning marker must name the host. | The start is refused (exit 1) with a reason; nothing on the host changes. |
| 1 | The store's single-writer lock. Then, before any file of the store is looked at, the record of a [store set-aside](#recovering-a-quarantined-host), if there is one. | A second agent on the same state directory exits. A set-aside that is not finished, or a certificate that is not later than the store that was set aside, refuses the start (reason `StoreSetAside`). |
| 2 | The pages of the store file are checked before anything is read from it ([Damaged pages](#damaged-pages)). The store opens with full fsync and checks its schema. Every build refuses a store that holds a storage bucket it did not enable, and a store that holds storage records while its executor does not keep them; a development build also checks the executor it was started with against the one the store remembers (see [Storage records](#storage-records-development-builds)). | A store written for a newer agent, or one that holds the buckets of a feature this agent does not enable, refuses the start, naming what it needs. A store that holds storage records, or an operation that is not terminal under another executor, refuses the start (exit 1, reason `ExecutorChanged`). A check that cannot read the store refuses it too (reason `ExecutorUnverified`) and records nothing. A file with damaged pages is quarantined (`journal_corrupt`). A disk that fails to read the store refuses the start (`StoreUnreadable`) and records nothing, unless the store is quarantined already. So does a store file that cannot be opened (`StoreNotAccessible`). |
| 3 | Local continuity checks: chain, anchor log, store marker, quarantine record. | The store is quarantined: every mutation is refused. Reads still answer when the store file can be opened and read, from the parts of it that are not damaged. |
| 4 | The clock floor record is read from the store and raised in memory from the host's own clocks. Nothing is written. | A missing floor for an enrolled store, or an unreadable one, quarantines the store (`inconsistent_store`); clocks the floor cannot use refuse the start. |
| 5 | The server starts serving, unattested. Nothing is committed before step 6. A development build then awaits its first attestation by the manager's host ledger (`HostAuthority` `Challenge` and `Attest`, see [Host ledger attestation](#host-ledger-attestation)): it sends `READY=1` with `STATUS=awaiting attestation by the manager; operations are refused until then`, refuses every mutation `UNATTESTED` (cause `awaiting_attestation`), and runs steps 6 to 8 only after the first attestation. The commits before it are those of an enrolment change (step 6 for a store whose active enrolment is not the certificate's), without which no answer could be signed, and from then on the clock floor's own, about once a minute, so the store's position keeps moving while the agent waits; recovery still waits. The first attestation a store ever receives also commits, once its ledger position has passed the checks: the store's attestation record (see [Host ledger attestation](#host-ledger-attestation)) and, when the store has not established continuity yet, steps 6 up to recovery before it. A release build goes on at once. | An attestation that quarantines the store ends the start-up as a quarantine. |
| 6 | Continuity is established. The clock floor is committed as the first write. The store's active enrolment is brought to the one the host certificate carries: in a development build a store that was never enrolled is enrolled, and a store with another (or no) active enrolment is re-enrolled with the [freeze](#re-enrolment-freeze) (see [Enrolment](#enrolment)); a release build does neither. | A floor that cannot be committed quarantines the store (`io_error`). |
| 7 | Recovery of interrupted operations. A development build starts a runner for every operation that recovery left runnable, so that no operation stays running without one. | |
| 8 | systemd is notified `READY=1`; the agent's trust state is READY. A development build now runs signed operations. | |

A quarantined store also sends `READY=1`, with `STATUS=AGENT_STATE_QUARANTINED
(<reason>)`, so that systemd keeps the agent running instead of restarting it. A
store that is lost while the agent runs is shown in `STATUS=` within a few
seconds, and the log names the reason and, for a failed write (`io_error`), the
error.

**A quarantine is not lifted in place.** No command lifts it, and enrolling the
same state directory again does not lift it either: a reload with a certificate
of a new enrolment is refused (`ReenrolmentRefused`), and an agent that starts
with such a certificate on the quarantined store signs no answer, because the
store's active enrolment is not the one the certificate names. The host takes
operations again only with a fresh store under a new enrolment, and a fresh
store must not be used on a host that still runs VMs: see
[Recovering a quarantined host](#recovering-a-quarantined-host). Do not remove the `quarantine` file: the anchor log
normally holds the reason too, and the next start writes the file again.

On a full disk the `quarantine` file is usually created and stays empty, because only
its content needs space. An empty file is enough: the store stays quarantined after a
restart. Each start then takes the reason from the anchor log or from the store's own
record, or it is what the start-up checks find, and it is recorded. If none of them
names one, the agent shows `io_error`, records nothing and leaves the file empty. The
empty file is then the only record: **do not remove it as if it were debris, that lifts
the quarantine** of a store that nobody has shown to be sound. Only a
quarantine of which nothing at all reached the disk does not survive: the file could
not even be created, or the host lost power before it was durable, and the anchor log
took no record. The store's checks then decide again, and a store that passes them is
used.

**After a failed write in a running agent** (`io_error`) the store is closed, and
nothing is read from it until the agent is restarted. Until then:

- The host's signed answers about itself (`GetHostInfo`, `Hello`) and to an
  attestation challenge say `QUARANTINED` with the reason. They are made from
  what the agent remembers of the last commit the store acknowledged: the
  enrolment, the chain position and the fencing state. The commit that failed is
  not in them. The store's capacity and the residue report are not measured, and
  every storage pool is reported not ready.
- If the agent does not remember the chain head the manager asks about (it keeps
  at least the last 4,096, as far as the store still held them when the agent
  started), it gives no signed answer.
- A question about an operation or a VM, and an authority grant, gets no signed
  answer. The question is refused `Unavailable` with the reason `QUARANTINED`, which
  says nothing about the operation or the VM; it only keeps the circuit breakers of
  the Provider and the manager from taking the host for one that cannot be reached. For the manager, an operation in flight on the host has no answer, not
  an outcome. After a restart, the agent answers these from the quarantined
  store when it can be read. Until then a force-delete of a VM with an operation in
  flight waits longer than on a host that is down
  ([how long](operation-grants-manager.md#a-host-whose-operation-store-was-lost)).

### Damaged pages

The store file is a set of page trees, one for each kind of record. A damaged page
that refers to itself, or to a page above it, would be followed without end: the agent
would use up its memory and be started again, over and over. So at every start the agent
first walks all pages of the file. If they are not whole:

- the start ends in a quarantine, `journal_corrupt`. It is recorded beside the store, in
  the `quarantine` file and the anchor log. Nothing is written to the store file, and
  the file is opened read-only.
- records are read only from trees in which no damage was found. A question about an
  operation or a VM that needs another one gets no signed answer.
- when the damage is in what the host's answers about itself are read from (the root,
  the chain, the store's identity, the enrolments, the fencing state), or in the list of
  free pages, nothing is read, and the host gives no signed answer at all. To the
  manager it is then silent. The same holds when the chain position in the file is not
  the one the anchor log records.

The walk finds broken trees, and older trees that a damaged reference brought back: their
pages are on the list of free pages. It does not show that a tree holds every record. A
record that is missing for another reason is found by the live-state digest, which
quarantines the store too. A quarantined store may then still answer that it does not
know an operation it once had. The manager does not act on such an answer: it needs an
agent that is `READY`.

[Recovering a quarantined host](#recovering-a-quarantined-host) works in every case.

A store file written for a newer agent is still refused as such, and not quarantined.
For a store of 275 MiB the walk takes about 0.2 seconds.

**A disk that fails to read.** An error of the disk says nothing about the store, so it
does not quarantine it. The agent tries each read three times. If the error stays:

- a store that is quarantined already, by the `quarantine` file or the anchor log, keeps
  its reason. The agent starts and shows `AGENT_STATE_QUARANTINED`, reads nothing from
  the store, and signs no answer.
- any other store refuses the start (`StoreUnreadable`), and nothing is recorded. If the
  disk reads again at a later start, the store is used.

The same holds for a store file that the agent cannot open at all
(`StoreNotAccessible`): a wrong owner or mode, for example after a copy by hand, or a
limit of the unit or the host (open files, memory). The log names the cause. The file must
belong to the agent's user, mode `0600`. Correct that and start the agent; there is
nothing to recover, and `--accept-unreadable-store` does not apply.

For `StoreUnreadable`, look at the kernel log and the disk first (`dmesg`, `smartctl`), then start the agent once
more. If the error stays, the store is lost to this host, although it may have been
sound: follow [Recovering a quarantined host](#recovering-a-quarantined-host), and in
step 7 add `--accept-unreadable-store`.

### The clock floor

This section describes the floor of a host in identity mode. A host enrolled in
fencing mode keeps it under other rules: see
[Clock floor of a host in fencing mode](#clock-floor-of-a-host-in-fencing-mode).

The clock floor is one record in the operation store, so it is covered by
the store's record trailers and its live-state digest, and rolling the floor
back is rolling the store back, which the anchor checks of step 3 detect
(`rolled_back` or `inconsistent_store`). A `clock.floor` file left in the
state directory by an earlier build is not read and not written.

The store must not commit before its continuity is established, so the floor
has two phases:

- Steps 4 to 5: the agent only reads the stored floor and raises it in memory
  from the wall clock and `CLOCK_BOOTTIME`. The in-memory floor starts from the
  stored one and only goes up, so nothing is ever verified against a lower
  floor than the store holds, whatever the store holds (including a rolled-back
  copy that step 6 then quarantines).
- Step 6: right after continuity is established, and before the enrolment or
  any recovery write, the raised floor is committed. Every later commit is of a
  floor at least that high, and the commit's own transaction reads the stored
  record and refuses a lower one. No window exists in which a lower floor is
  used or written.

After that the floor is committed again only when it has advanced by one
minute since the last commit, at most once per observe period (5 seconds)
even if the clock jumps, and once at drain. A crash loses at most an unsaved
advance of about one minute plus an observe period, never a committed value.
Within the same boot, the boot-time credit restores that advance after a
restart. After a power loss, or a crash followed by a reboot (another
`boot_id`), no credit is possible. A clean drain therefore commits the floor
marked as drained (and the first write of the next run clears the mark); when
the agent opens the store in a new boot and the last commit was not a clean
drain, it raises the stored floor by that bound (one minute plus the observe
period, 65 seconds), whatever the wall clock reads, but never beyond the wall
clock plus the floor's ahead bound (5 minutes) and never below the stored
floor. The raise lives in memory until the first commit, so it does not stack
across reboots that never commit; nothing is added after a clean drain. The
residual ratchet is repeated unclean fast reboots that each commit: each can
add up to 65 seconds, capped at the wall clock plus the ahead bound. The bound
against grant expiry: after a power loss an expired grant-signing key stays
expired unless the wall clock was rolled back below the lost floor by more
than the 65 second raise and the host then ran on that clock.

A quarantined store cannot commit; the floor then keeps running in memory (a
commit that fails because the store was quarantined stops persisting, it does
not fail the floor).

The caveat of every store-held value applies: a joint restore of the store and
its anchor log is not detected on the host (the manager-side check that a
host's reported chain position does not go backwards covers it), and that
restore brings back an older floor with it.

**Floor ahead of the clock.** If the floor is ahead of the wall clock by more
than 5 minutes, the floor is `ClockFloorAhead` (it is left only when the lead
has fallen 10 seconds below that bound, so a clock jittering at the edge does
not flip the state): grants are refused and the host
refuses every mutating call. Export the floor's ahead state as a metric and
alert on it: it is the primary control, because the state can have two very
different causes. A wall clock that was rolled back heals without a restart as
soon as it is corrected. A clock that jumped forward and was corrected leaves
the floor at the jump: it persists within a boot, and across restarts and
reboots, until the wall clock reaches it, so the host stays refused for the
length of the jump. The only ways out are to wait for the clock to reach the
floor, to power the host off for longer than the lead, or to enrol the host
again (which starts a new floor).

While the floor is ahead, failed or missing (and while a re-enrolment's freeze
is incomplete) the host reports `AGENT_STATE_UNATTESTED` with no state reason
(the signed answer's contract is unchanged), reads (`Hello`, `GetHostInfo`)
keep answering, and every mutating call is refused with the reserved
`UNATTESTED` reason and the cause in the `ErrorInfo` metadata
(`cause: clock_floor_ahead`, `clock_floor_unavailable` or `freeze_incomplete`)
and in the message. The cause is also in the service status
(`STATUS=AGENT_STATE_UNATTESTED (clock_floor_ahead)`, refreshed when it
changes) and in a log line when it appears or goes. The per-call check of the
Provider's certificate uses the later of the host clock and the floor only
while the floor is healthy.

### Re-enrolment freeze

Re-enrolling freezes every operation of the previous enrolment that is still
open (retired when it has no step intent, otherwise outcome unknown) before the
new enrolment becomes active. The freeze commits in chunks of at most 128
operations, so one transaction's size and latency do not depend on how many
operations were open, and one transaction reads at most 8 times that many
records (open or finished: a freeze scan over a predecessor with very many
finished operations advances its cursor over them in several transactions, and
may freeze none in some of them). The first chunk marks the old enrolment frozen (no
enrolment is active from then on, so the host refuses every operation) and
writes a freeze-in-progress marker that each chunk advances. A crash between
chunks leaves the marker: recovery finishes the freeze at the next start, or
the next re-enrolment does, before the new enrolment is activated. Every
operation is frozen once. A freeze that stops partway without a crash keeps
the host refusing every operation, and the host reports `AGENT_STATE_UNATTESTED`
(cause `freeze_incomplete`, as above). A marker that cannot be read quarantines the
store (`inconsistent_store`) and keeps the host refusing; reads still answer.

### Freeze confirmation

The manager confirms, through the Provider, that it holds no open operation
under frozen predecessor enrolments, so that the host may discard their
records (`agent.v1 AgentStatus`: `confirm_frozen_enrolment_ids` and
`confirm_for_enrolment_id`). The confirmation is unsigned. A development
build applies it only while the agent is `READY`, only when
`confirm_for_enrolment_id` is the store's active enrolment, only for at most
16 ids of 16 bytes, and only to enrolments the store holds as frozen
predecessors; the active enrolment, unknown, already discarded, repeated and
malformed ids are skipped, and a confirmation made for another enrolment (a
stale relay) changes nothing. It is idempotent: confirming a predecessor
that is already retired, whether its records are still being removed or
already gone, changes no record. Each discard is logged with
the enrolment id. After it, an operation of the discarded enrolment is
answered `UNKNOWN_TO_AGENT` (never a definite not-performed), and a re-sent
grant of it is refused without running anything. A false confirmation
therefore costs only liveness. A release build ignores the field.

The answer reports what the agent did with each confirmed id
(`AgentStatusResponse.freeze_results`, one result per id, in the order of
the request, each echoing its id):

| Outcome | Meaning | The Provider |
|---------|---------|--------------|
| `ACCEPTED` | This request retired the frozen predecessor in a committed transaction. | Settled. |
| `ALREADY_APPLIED` | The predecessor was retired before; nothing changed. | Settled. |
| `NOT_APPLICABLE` | Not an enrolment the store holds or retired (unknown), malformed, repeated in the request, or the active enrolment. | Settled. |
| `REFUSED_OVER_CAPACITY` | 32 discards are pending (see below); the predecessor stays frozen and nothing changed. | Relays it again. |
| `DEFERRED` | Not applied now: the agent is not `READY`, the confirmation was made for an enrolment that is not the active one, a freeze is in progress, or the store could not be read or written in time. | Relays it again. |

A request with no ids or more than 16 gets no results, and so does every
request to an agent that applies no confirmation (a release build). The
results are not part of the signed `HostAnswer`: only the Provider reads
them, from the mutually authenticated connection the request went on, to
decide whether to relay the confirmation again. The manager decides only on
its own signed probe (see
[Confirming a predecessor's freeze](host-agent-enrolment.md#confirming-a-predecessors-freeze)),
so a result that is wrong costs at most one more relay, or a predecessor
that stays listed until the next connection relays it.

Applying a confirmation commits one transaction and returns, so the call
that relayed it is not held up. That transaction retires the enrolment
(from then on its operations are answered as discarded), releases the VMs
its operations held, records it as a discard in progress and removes its
first 2,048 records; a small predecessor is removed completely. The agent's
compaction removes the rest at its next check (within a minute while the
store is recovered and not in a freeze or quarantined, whatever the
compaction backoff), in transactions of at most 2,048 records each with the
store lock released between them, so the memory and the latency of one
commit do not depend on how many records the predecessor left. A full store
holds hundreds of thousands of them, and removing them in one transaction
exceeded the unit's `MemoryMax=256M`. The discard in progress survives a
crash or a restart; a repeated confirmation of the same enrolment changes
nothing. The store shrinks chunk by chunk; a full store refuses new
operations until it is below its threshold. The first transaction also
reads every VM record of the host once, so its cost grows with the host's
VMs, not with the predecessor's records. Compaction holds the discard lock
for one transaction at a time, so a confirmation relayed meanwhile waits for
one chunk at most. At most 32 discards can be pending at once; a further
confirmation is refused until compaction has finished one: the agent logs
the refusal with the enrolment id and answers `REFUSED_OVER_CAPACITY`, the
predecessor stays frozen and nothing is written. The Provider does not count
a refused confirmation as delivered: it relays it again, with a backoff,
until the agent answers `ACCEPTED`, `ALREADY_APPLIED` or `NOT_APPLICABLE`. Compaction removes records only of an enrolment the store
has retired; a discard marker naming any other quarantines the store
(`inconsistent_store`).

### Host checks

| Check | Refusal reason |
|-------|----------------|
| The agent does not run as root (effective uid 0). | `RunsAsRoot` |
| The running kernel is Linux 6.8 or newer (see [Supported host kernels](#supported-host-kernels)). A release that cannot be read or parsed is refused too. Both enrolment steps make the same check before they write anything. | `KernelTooOld` |
| The agent runs in the host's initial PID, cgroup, user and time namespaces (a kernel without time namespaces passes that one). | `UnsupportedHost` |
| `/sys/fs/cgroup` is a unified cgroup v2 hierarchy. | `UnsupportedHost` |
| The state directory is a directory (not a symbolic link), owned by the agent's user, with no permission for group or others. | `StateDirInsecure` |
| The state directory, and `pki/` in it (which may be a mount of its own), are on ext4, ext3, XFS, Btrfs, F2FS (mounted from a `/dev/` device that is not a loop device) or ZFS; never tmpfs, ramfs, overlay, a loop device or a network file system. A directory that does not exist is refused too, saying so. | `StateNotPersistent` |
| The signer's key directory (the directory of `--key-file`, `/var/lib/virtrigaud-signer/` by default) is on persistent storage by the same rule as the state directory. This is checked by the signer, which refuses to start, and by `enroll csr` before it makes a key; it is not a check of the agent, which never sees that directory. The key file's own mount is checked too when the file exists. The signer logs `start refused` with this reason and exits 1; systemd restarts it within the unit's start limit, after which the unit stays failed until the directory is fixed. | `SignerKeyNotPersistent` |
| `host-id` exists, is a regular file owned by the agent's user that group and others cannot write, and names the host of the certificate. | `StateNotPersistent` |
| `pki/` and every file in it are owned by the agent's user, grant nothing to group or others, and are not symbolic links. | `PKIInsecure` |
| The agent is shown not to be able to read the host private key: an attempt to open `--signer-key-file` for reading (never read from) is refused by permission (`EACCES`). A file that opens, and also a missing path, a symbolic link or any other error, refuses the start, so a misspelled key path cannot pass for a protected one. `pki/` holds no file named `host.key` at all, readable or not. | `HostKeyReadable` |
| The signer's socket directory is a directory (not a symbolic link), owned by the signer's user, with nothing for others and no write permission for its group. | `SignerSocketInsecure` |
| Every directory from `/` to the trust directory, and every file in it, is owned by root, not writable by group or others, not a symbolic link; and the agent's process cannot write the directory or its files. | `TrustConfigInsecure` |
| The trust configuration and the host identity load, including the checks on the open files (see above), and the host certificate certifies the signer's key. | `IdentityInvalid` |
| The signer's user (`--signer-user`) is neither root nor the agent's own user, and the signer answers on its socket, run by that user (checked with `SO_PEERCRED`), with an ECDSA P-256 key. A signer that is not there yet is waited for (see [Start-up order](#start-up-order)); a signer of the wrong user or with an unusable key is refused at once: the agent exits 1, and `Restart=always` starts it again every 2 seconds until the unit's start limit is reached and it stays failed, which is intended (a configuration that waiting cannot cure fails closed and is visible, not retried for ever). | `SignerUnavailable` |

A release build also refuses to start when a caller of the agent's Go
packages sets one of the daemon's test overrides (another trust directory,
host probe, uid, listener, file owner, file system, clock sources, clock or
hooks); the agent binary never sets them.

## Peer authentication

The agent speaks TLS 1.3 only, with its host certificate; the signature of
each handshake is made by the signer process (see
[Host key signer](#host-key-signer)). A
connection is accepted only from a client certificate that chains to
`provider-ca.pem`, carries exactly one URI subject alternative name, and
whose name is `spiffe://<trust domain>/virtrigaud/provider/<namespace>/<name>/<Provider UID>`
with the trust domain, namespace and name in `provider-sans`. Anything else
fails the handshake. Every call then verifies the client certificate again,
against the current `provider-ca.pem` and the current time, so that a reload
that replaces the Provider identity CA, or a certificate that expires while
its connection is open, cuts the connection off (`PermissionDenied`). It then
compares the Provider UID with the Provider the host certificate is enrolled
with, and refuses another one with `FailedPrecondition` and the ErrorInfo
reason `PROVIDER_MISMATCH` before any other check.

Before the TLS handshake, a throttle limits what a peer that can reach the
port can cost. This matters because in TLS 1.3 the server signs its
CertificateVerify before it looks at the client certificate: every
ClientHello from any peer that can connect would otherwise cost the host key
one signature.

- A source address may open 2 new connections per second, with a burst of 10
  (IPv6 sources are counted per /64). The table of sources keeps the most
  recently seen ones (up to 8192) and forgets the others in constant time; a
  forgotten source starts again with a full bucket.
- A new connection must send its ClientHello within 2 seconds or it is closed;
  until then it holds nothing. When the ClientHello arrives, the connection
  takes a handshake slot, before anything is signed: at most 16 handshakes run
  at once and at most 2 from one source. After the hello the client has 2.5
  seconds for each next flight (its certificate and Finished) or the
  connection is closed. The slot is given back when the handshake ends. A source that opens connections and stays silent therefore
  cannot use the slots up, and one source cannot hold more than 2 of them.
- A refused connection or handshake never reaches the signer. Refusals are
  logged once per 30 seconds with the count held back, as is the "no signed
  answer" error.
- A handshake refused after the client sent its certificate (in TLS 1.3 the
  agent checks the client certificate after the client finished its
  handshake) is not closed outright. The agent shuts its side of the
  connection after the alert and reads and discards what the client sends
  until the client hangs up. Otherwise the client's writes, already under way,
  would meet a reset, and a gRPC client could close the connection before
  reading the alert, so a refused Provider would report the agent as
  unreachable. A refused connection lingers for at most 2 seconds and 64 KiB,
  holds no handshake slot, at most 64 linger at once, and stopping the agent
  ends them; beyond that, or
  for a silent client, a handshake refused before the client's certificate,
  or a client that stalls during the handshake, the connection is closed
  outright.
- Signed answers are limited per Provider identity (the verified client
  certificate's URI): 10 per second, burst 20; a read above that is answered
  without a signed answer, and the signer is not asked. Answers to `Hello`
  have their own limit (1 per second, burst 5), so that reads at the limit
  cannot starve the `Hello` a Provider makes on each new connection.

This bounds what a peer that can connect costs; it authenticates nobody, and
the signer's handshake budget (below) is shared with every peer that gets
through it, so a determined set of sources can still use that budget up and
make the Provider's reconnects fail until they stop. **Only the Provider's
pods may reach the agent's port.** A host firewall on the agent's address is
not enough when the Provider runs in a cluster: traffic from other pods on
the Provider's node can leave that node with the node's address, which is
inside the firewall. A Kubernetes NetworkPolicy (or an equivalent control)
that lets only the Provider's pods reach the agent's address and port is a
requirement, in addition to firewalling the port to the Provider's node
address ranges. A pod NetworkPolicy does not cover pods that use the node's
network (`hostNetwork`) or traffic from the node itself, so the host firewall
is still what restricts those.

Connections are closed after 30 minutes (and a minute of grace for running
calls), so each is authenticated again with a new handshake. A handshake must
finish within 10 seconds, a connection carries at most 64 concurrent calls,
and a client may not send keepalive pings more often than every 15 seconds
(with or without calls in flight; the Provider pings every 20 seconds).

## What the agent serves

| Method | Answer |
|--------|--------|
| `provider.v1.Provider/GetHostInfo` | `HostInfo` with `id` (the Host name) and `health` (`READY` once the agent is ready). With `answer_nonce`, a signed `HostAnswer` in `host_answer`; with `inventory_version` of at least 1 as well, that answer carries the host inventory (see [Host inventory](#host-inventory)); with `renewal_version` of at least 1, a development build puts its pending renewal request in it (see [Certificate renewal](#certificate-renewal)). `host_id` naming another host, a nonce that is not 16 bytes, or `continuity_seq`, `inventory_version` or `renewal_version` without a nonce: `InvalidArgument`. |
| `provider.v1.HostAuthority/Challenge`, `Attest`, `LedgerMark`, `RetireIfUnknown` | Development builds: attestation against the manager's host ledger, ledger marks and the retirement of operations the store never received (see [Host ledger attestation](#host-ledger-attestation)). Release builds: every method `Unimplemented`. |
| `provider.v1.HostAuthority/Activate` | Development builds, for a host enrolled in fencing mode: applies an activation grant (see [Host-scoped fencing](#host-scoped-fencing-development-builds)). A host in identity mode, and every release build: `Unimplemented`. |
| `provider.v1.HostAuthority/TimeSync` | Development builds, for a host enrolled in fencing mode: applies a time synchronisation grant (see [Clock floor of a host in fencing mode](#clock-floor-of-a-host-in-fencing-mode)). A host in identity mode, and every release build: `Unimplemented`. |
| `provider.v1.HostAuthority/Admin` | Development builds, for a host enrolled in fencing mode: applies an administrative grant, an approved quarantine or jump approval (see [Administrative grants](#administrative-grants)). A host in identity mode, and every release build: `Unimplemented`. |
| `agent.v1.AgentService/Hello` | A signed `HostAnswer`. The nonce (16 bytes) and `caller_api_version` (at least 1) are required. |
| `agent.v1.AgentService/AgentStatus` | A signed `HostAnswer`. The nonce is required. A freeze confirmation it carries is applied first, and the outcome for each confirmed id is returned in `freeze_results` (see [Freeze confirmation](#freeze-confirmation)). |
| `agent.v1.AgentService/InstallRenewedCertificate` | Development builds: stages a renewed certificate (`activate` false) or puts the staged one in use (`activate` true), and answers with a signed `HostAnswer` (see [Certificate renewal](#certificate-renewal)). The nonce and a certificate are required. Release builds: `Unimplemented`. |
| Every mutating Provider method (the operation kind table) | `Unavailable` with `UNATTESTED` before the agent is ready; `FailedPrecondition` with `QUARANTINED` while the store is quarantined. Once ready: a release build answers `Unimplemented`; a development build runs the operation path (see [Operations](#operations)). |
| `provider.v1.Provider/TaskStatus` | Development builds: the operation's state from its record or tombstone, by task reference, or by `op_id` with a signed `OperationAnswer` (see [Operations](#operations)). Release builds: `Unimplemented`. |
| `provider.v1.Provider/Describe` | Development builds: whether the owner's VM has a placement on the host, and with `answer_nonce` a signed `VMAnswer` about one placement (see [Operations](#operations)). Release builds: `Unimplemented`. |
| Every other Provider method | `Unimplemented`. |

A signed answer is made only for a request with a nonce, and only while the
store's active enrolment is the one the host certificate names; otherwise the
read answers without `host_answer`. Its body carries the nonce, the enrolment,
the store's chain position, newest checkpoint and trust state (read together),
the agent's API version (13), grant versions (`[2]`, or `[3]` for a host enrolled
in fencing mode), mode (`identity`, or `fencing`), store schema version, clock floor and, in a development build, the digest of a
staged renewed certificate (`staged_certificate_sha256`). It is signed with the host key, by the signer process, over
`"virtrigaud.host-signed.v1" 0x00 ‖ be16(len(body_type)) ‖ body_type ‖ be32(len(body)) ‖ body`
(ECDSA P-256, SHA-256, low-S), as defined in
[`operation-grants-wire-shape.md`](operation-grants-wire-shape.md#the-signature-input); a test
reproduces the published test vector.

## Host ledger attestation

Development builds only. A development-build manager started with host ledger keys
(`--dev-host-ledger-key-dir`) attests the agent through the clustered Cloud Hypervisor
Provider's host authority relay, signs its operations at grant version 2 once it is
attested, and raises its ledger mark over every operation it accepted (see
[Manager driver](operation-grants-wire-shape.md#manager-driver-development-builds)).
Against any other manager a development-build agent stays awaiting attestation and runs
no operation (its VMs keep running). The wire rules are in
[`operation-grants-wire-shape.md`](operation-grants-wire-shape.md#agent-attestation-development-builds).

**Upgrade order: Providers, then agents, then the manager.** A Provider refuses an agent newer
than itself, and accepts agents from the version of the last published release on
(`MinimumAgentAPIVersion`, version 11, the agent of v0.5.0-beta.1). The steps are in
[Upgrading the Cloud Hypervisor preview](upgrading.md#upgrading-the-cloud-hypervisor-preview-from-v050-beta1-development-builds).
Just before replacing the
manager, let the old one stop gracefully: a manager with host ledger keys persists every
host's latest verified store position when it stops, so the new manager starts each
host ledger from a fresh position. A store attested by an agent from before the
store's attestation record reports it as never attested only from its next
attestation on; until the agent reports the record the manager starts no ledger for
it and holds the host.

- After every start the agent awaits an attestation: a `Challenge` (purpose `ATTEST`)
  gives a single-use nonce valid for 300 seconds, and an `Attest` with a
  manager-signed attestation grant (grant version 2) naming that nonce and the
  manager's ledger position for the store applies it. The agent compares the
  position with its own chain: the same store, not beyond its chain, and the same
  head at that position (or at a held checkpoint at or below it). A position that
  fails any of these quarantines the store with `ledger_store_mismatch`,
  `ledger_ahead`, `ledger_mismatch` or `ledger_unverifiable`; the quarantine is durable
  and is reported as `rolled_back` to a manager that did not ask for the ledger
  protocol.
- An attested agent can be re-attested (`REATTEST`), which replaces its session and
  never lowers its mark. The session and mark are kept in memory only; a restart
  awaits a new attestation.
- From the attestation on, no checkpoint prunes a chain entry at or above the mark.
- The store records its origin enrolment (the first one it was enrolled under) and
  how many enrolments were activated in it, in the activation itself; a store
  enrolled before this record existed reports none.
- The store records that it has been attested. The first attestation a store ever
  receives, once its position passed the checks, commits the store's attestation
  record in its own chain transaction before the attestation is applied: the
  ledger position's sequence number, the enrolment active then and the sequence
  number of that transaction. When the commit fails, the attestation fails and no
  session exists. When the store has not established continuity yet (an enrolled
  store restarted before its first attestation ever), the agent first runs the
  start-up steps that precede any other commit (continuity, the clock floor, the
  enrolment from the certificate) and then commits the record; recovery still waits
  for the attestation to be applied. Later attestations, re-attestations and
  attestations after a restart commit nothing. The record is never cleared or
  rewritten, survives restarts, and is reported in every host ledger state of
  version 2 (`store_ever_attested` and fields 12 to 14). A store rolled back below
  the record's transaction is quarantined `rolled_back` at open by the anchor log;
  a joint restore of the store and its anchor log is not detectable on the host,
  but is by a manager whose ledger is at or above the record's sequence number
  (the attestation then fails `ledger_ahead` or `ledger_mismatch`). A store attested
  by an agent from before this record reports `false` until its next attestation.
- Operation grants must be grant version 2; version 1 is refused.
- Every operation accepted while attested is answered with a host-signed receipt
  (in the `CreateResponse` or `TaskResponse`) naming the operation, the store, the
  chain position and head at which it was accepted, the session and the delivered
  grant. The operation is then held back, committing nothing and having no effect,
  until a `LedgerMark` (a manager-signed ledger mark grant for the current session)
  raises the mark to or above that position; its request bytes are held in memory
  meanwhile. After a restart, an operation accepted above the new attestation's
  position is held back again, and one whose request bytes the restart lost waits
  for a delivery of the same op_id (the fake executor needs none).
- An operation that a restart left with a step intent (it had begun) whose next step
  needs the request bytes the restart lost (a Cloud Hypervisor Create resumed at
  `prepare-storage` or `launch`; the `boot` and `wait-running` steps run from the VM
  record) is not run without them: it commits nothing, waits, and its signed answer
  sets `awaiting_request` (state `EXECUTING`). A step decided by inspection alone (a
  Once step whose witness exists, an irreversible step whose intent is recorded) does
  not wait: the first step that will actually run decides. The manager answers by delivering the same op_id again from its intent
  Secret, under the same gates as an adoption (the network gate and, for a Create, the
  Host-Ready gate). It delivers at most once a minute and at most 10 times per manager
  process, and never more than 6 hours after the attempt was sent (its marker's Sent
  time, which survives a manager restart; a Sent time in the future counts as past
  the window); past those bounds the attempt is held
  `OperationOutcomeUnknown` and still asked about. A Create of a VirtualMachine being
  deleted is not delivered again: the agent's bounded wait ends it. A delivery whose
  request bytes do not fit the parked request budget is dropped visibly (counted in
  the store's backlog and logged by the agent with the op_id and size, never the
  bytes); the operation keeps waiting. The host verifies the delivered
  request against the grant's intent digest, and admits it only as the same operation:
  every identity field, the intent digest recorded at the acceptance included, must
  equal its record, so another request under the op_id is `OP_ID_CONFLICT` and never
  resumes it. The request bytes, which can carry cloud-init user data, are still held
  in memory only and never written. The wait is bounded (15 minutes from the first
  time the restarted agent parked the operation): after it, the step runs without the
  request, the executor refuses it not performed, and the operation fails as it did
  before this wait existed (`not_performed`; a dirty `not_performed` failure does not
  hold the VM, and deleting the VM removes what the Create began).
- A ledger mark is checked against the chain like an attestation (another store, a
  position beyond the chain, another head, or a head above the mark the store no
  longer holds quarantine it); a mark for another session is refused and changes
  nothing.
- While 4096 accepted operations wait above the mark, or when a new request would
  take the held request bytes above 256 MiB, new operations are refused
  `RESOURCE_EXHAUSTED` `LEDGER_BEHIND` (definitely not performed). A grant with
  `expect_known` for an op_id the store knows nothing of is refused
  `UNKNOWN_TO_AGENT`.
- A `RetireIfUnknown` grant (a manager-signed retirement naming an operation's
  identity and the current session) retires an operation the store never received:
  the store commits a `RETIRED` tombstone with reason `never_received` and raises the
  attempt mark of the operation's VM and kind, so a later delivery of the op_id is
  answered `RETIRED` and never runs. It first scans what the executor owns for a trace
  of the operation, without the store lock (the fake executor's intent and effect
  logs and effect files, and for a Create its VM file of that placement); a trace no
  record explains quarantines the store `unknown_op_trace`. An executor that cannot
  scan (the release `none` executor) retires nothing (`trace_scan_unavailable`). An
  operation the store already knows is not scanned for, and each Provider may ask for
  at most 2 retirements a second (burst 10), checked before any work. Then, under the store lock and
  in one transaction, a record or tombstone of the op_id makes the retirement not
  applicable (or `op_known` with other identity fields), and a witness file or a VM
  record naming the operation busy without its record quarantines the store
  `inconsistent_store`. A retirement for another session, another enrolment or an
  agent that is not ready is refused and changes nothing. The exact rules are in
  [the wire shape](operation-grants-wire-shape.md#agent-attestation-development-builds).

## Host-scoped fencing (development builds)

Development builds only, and only for a host whose certificate carries a
fencing-mode enrolment record (see [The enrolment record](#the-enrolment-record)). A
release build loads no such certificate, and a host in identity mode behaves exactly as
before. No manager draws a fencing-mode record or signs a fencing grant yet: the manager
side (activation, adoption of inherited operations, the leader epoch and the external
authority log) is a later change, so today only tests drive this path.

The agent keeps, durably in its store and for the enrolment, the fencing state:

| Field | Meaning |
|-------|---------|
| activated epoch | The manager epoch (counter, holder) the host accepts mutations under. It starts at the record's fencing floor with an all-zero holder, written in the transaction that activates the enrolment, and only an activation raises it. The grant that set it is kept with it. |
| minimum generation | The lowest authority generation the host accepts: 0 until the first activation, then the highest activated generation. A grant whose generation is below it is refused, and one that exceeds it by more than 16 is refused `JUMP_TOO_LARGE`, unless it carries a ceremony record that allows more (see below). It is never lowered. |
| authority log position | The highest position (generation, sequence) of the manager's external authority log the host has accepted, with the exact manager-signed grant that set it. The grant is the evidence: a position without it would be a bare claim. |
| consumed requests | A bounded journal (1024) of approved requests executed under the enrolment; a full journal refuses every further one. An applied ceremony record journals its request here. |
| applied ceremony | The SHA-256 digest of the body of the last ceremony record an attestation or activation applied. |
| jump approval | The one epoch an approved jump approval lets an activation raise the activated epoch to beyond 2^20 (see [Administrative grants](#administrative-grants)); unset when none is held. |

A host in fencing mode verifies grants at grant version 3 only, and applies, under the
store lock every activation takes:

- **Activation** (`HostAuthority/Activate`, an `ACTIVATE` grant): the grant must name the
  current attestation session (`stale_attestation` otherwise, `not_attested` before the
  first attestation), its generation must pass the minimum and its jump, and its log
  position must not be below the host's (`EAL_BEHIND`). Then the epoch: below the
  activated one `STALE_EPOCH`, equal `ALREADY_APPLIED`, above it by more than 2^20
  `JUMP_TOO_LARGE` (a larger jump needs a restore ceremony record, see below), otherwise
  `APPLIED`. The new state is committed before the answer. The signed answer carries the
  activated epoch and its grant, the minimum generation, the log position and its grant,
  and one page (ascending `op_id`) of the operations the new epoch has not
  adopted, with `after_op_id` echoed for the next page. A page holds at most 1024
  operations and at most 48 KiB of encoded entries together with the two grants the
  answer carries, so the answer always fits the signed-answer bound; the rest follows
  with `inherited_truncated` set. The operations are found through the VM records each
  running operation holds, a scan bounded by the host's VMs (at most 65,536 records per
  page): beyond that the page says truncated and may miss an operation, and the manager
  falls back to its own markers. Grants of more than about 24 KiB each would leave no
  room for entries; real grants are a few KiB.
- **Attestation** at grant version 3: before the ledger position is acted on, an
  acknowledged epoch (`ledger_hw_acked`) above the store's activated epoch quarantines
  the store (`hw_regressed`; the answer says `HW_REGRESSED`), an epoch below the
  manager's issued floor is refused `STALE_ISSUED`, and then the activation rules apply;
  an accepted attestation commits its fencing state in the same transaction as the
  store's attestation record. The acknowledged epoch is scoped to the grant's enrolment:
  the manager must reset it when the host enrols again, because a new enrolment starts at
  (fencing floor, all-zero holder) and an acknowledgement carried over from the previous
  enrolment, even at the same counter, is above it and quarantines the store. The agent
  does not start a new enrolment at the higher of the floor and an acknowledgement: it
  cannot know the acknowledgement when it enrols, and the floor is already safe, since it
  is a counter the manager's lease had committed when the record was drawn, so no deposed
  term holds an epoch at or above it. Its answer carries the same fencing fields and the first
  page of inherited operations.
- **Every grant** (operations, ledger marks and retirements as well as activations and
  attestations): the authority generation must not be below the minimum (an operation is
  refused `STALE_EPOCH` with the cause `generation_below_minimum`, an authority grant
  `grant_invalid`) nor above it by more than 16 (`JUMP_TOO_LARGE`; an attestation or
  activation with a ceremony record may move further, see below), checked under the
  store lock before anything else; neither is a definite not-performed.
- **Operations**: the grant's epoch must be the activated one (`STALE_EPOCH` below,
  `EPOCH_NOT_ACTIVATED` above; neither is a definite not-performed). A new operation's
  grant must name the current attestation session (`GRANT_MISMATCH`, cause
  `stale_attestation`, definite: the store holds no trace of the `op_id`). A known
  operation is answered from its record; one still running that was accepted under an
  earlier epoch is adopted when it is re-sent under the activated epoch with the same
  identity fields. The session is not checked for a known operation, so a re-delivery
  that names an older session of the same term (one a re-attestation replaced) still
  adopts it: its acceptance was decided in its own session, and the adoption only lets it
  continue under the epoch the host has activated.
- **Steps**: each step of an operation starts only while the operation was accepted or
  adopted at the activated epoch, and so does a step whose intent an earlier run recorded
  (resumed after a restart, or retried), before its witness and its effect. Otherwise the step waits (nothing is committed, the
  operation does not fail) until a re-delivery adopts it.
- **Ledger marks and retirements**: the grant's epoch must be the activated one.

A `Challenge` or `GetHostInfo` that asks for a `fencing_version` gets the host's signed
fencing state (`HostFencingState`, version 1): the activated epoch and its grant, the
minimum generation, the log position and its grant, the clock floor and the clock
alarms. A request that asks for none gets none, and the host answer always reports the
fencing mode and grant version 3.

### Clock floor of a host in fencing mode

A host enrolled in fencing mode opens its clock floor under the corroborated rules
instead of the rules of [The clock floor](#the-clock-floor). The floor is still one record
in the operation store (record version 3), committed as described there.

- **Own raw clock only.** The floor has one anchor per boot on `CLOCK_MONOTONIC_RAW`,
  kept in milliseconds; between corroborations it advances by the raw time since the
  anchor, derated by 500 ppm (about 43 seconds a day of credit withheld). The wall clock
  never raises it, and suspended time earns nothing. The periodic tick never moves the
  anchor, so no credit is lost to rounding; it keeps the current floor as the starting
  floor of the next boot and commits it once a minute of raw time. A restart in the same
  boot keeps the anchor; a new boot anchors at the committed floor at the raw clock when
  the floor opens, and earns nothing for the downtime or for the boot's time before the
  agent started.
- **Saves and catch-ups.** Every committed catch-up raises a catch-up sequence in the
  record. A periodic save carries the sequence of the state it was taken from, so a save
  taken before a catch-up committed is refused by the store as stale and the catch-up's
  record stays; the floor does not fail, and the next save writes the current state.
  The refusals in a row are counted (`Status.StaleSaves`, not an alarm and not signed;
  cleared by a save that goes through or a committed catch-up), and the daemon logs once
  when the count reaches 3 and once when it clears. A catch-up whose sequence is at its
  largest value is refused (`ErrSeqExhausted`) and its plan aborted, never wrapped.
- **Verification.** Every grant certificate is verified at the later of the wall clock
  and the floor, computed when the grant is verified. A floor ahead of the wall clock by
  more than 5 minutes still refuses every grant (`clock_floor_ahead`).
- **Unset, or never corroborated, until corroborated.** A new enrolment's floor is
  unset (grants verify at the wall clock). A floor kept under the identity-mode rules (a
  store re-enrolled in place from identity mode) opens set, so it still protects
  verification, but marked never corroborated in the record. The host refuses an
  attestation that would leave the floor unset or never corroborated
  (`CLOCK_UNCORROBORATED`), so no host in fencing mode is attested without a
  corroborated floor; the mark clears only with the committed catch-up of a fresh,
  agreeing attestation, which raises a carried-over floor to the target whatever the
  budget (never lowering it).
- **Catch-up.** Only an accepted version 3 attestation or time synchronisation moves the
  anchor, each bound to a challenge the host issued (the challenge records the raw and
  wall clocks when it was issued). It corroborates only when it arrives within five
  minutes of raw time after the challenge, and its `issued_at` lies between the wall
  clock at the challenge less five minutes and that wall clock plus the raw time since
  plus five minutes, and within five minutes of the wall clock now. Then the floor rises
  towards the earlier of the wall clock and `issued_at` plus five minutes: an unset
  floor is set there, a never-corroborated one raised there; a set floor rises by at
  most its budget, which refills one for one
  with credited uptime while the floor is set, is capped at seven days, and never refills
  with downtime. The catch-up is committed in the same transaction as the attestation or
  time synchronisation; a refused grant changes nothing.
- **Time challenges and time synchronisation.** An attested host issues challenges of
  purpose `TIME` (`not_attested` before its first attestation). `HostAuthority/TimeSync`
  takes a `GRANT_KIND_TIME_SYNC` grant at grant version 3 (the common fields and the
  challenge nonce, nothing else) that must name an outstanding `TIME` challenge (an
  attestation challenge serves only an attestation, and the reverse), its enrolment must
  be the active one and its generation pass the minimum, and its epoch must be the
  activated one (`STALE_EPOCH`, `EPOCH_NOT_ACTIVATED`). A fresh, agreeing corroboration
  is `APPLIED`; a stale or disagreeing one commits nothing, keeps its alarm and is
  refused `CLOCK_UNCORROBORATED`. A `RESET` challenge is still refused.
- **Alarms** are a set, reported in the fencing state as lower-case words in ascending
  order and saved with the floor: `clock_challenge_stale` and `clock_disagreement` (a
  corroboration that did not move the floor), `clock_floor_lag` (after a catch-up the
  floor still lags the wall clock by more than five minutes: the budget was short),
  `clock_rate_divergence` (the wall clock moved away from the raw clock since the anchor
  by more than 1000 ppm plus two seconds: it was stepped or slewed),
  `clock_source_unavailable` (the raw clock could not be read; the floor fails and every
  grant is refused) and `clock_corroboration_overdue` (no fresh, agreeing corroboration
  for three hours of raw time in this boot, or since the boot started, raised by the
  tick). A fresh, agreeing catch-up clears all of them but `clock_source_unavailable`.
  Alarms change nothing the host accepts.
- **Mode changes.** The rules are chosen when the agent starts, from the certificate's
  mode. A reload whose new enrolment has the other mode is refused
  (`reenrolment_refused`); the new enrolment takes effect at the next start.

Mutation guards: `clock-floor-verify-at-feff`, `clock-floor-derate`,
`clock-floor-tick-no-rebase`, `clock-floor-no-wall-raise`, `clock-catch-up-fresh`,
`clock-catch-up-agree`, `clock-catch-up-budget`, `clock-budget-cap`,
`clock-corroboration-overdue`, `clock-uncorroborated-first`, `clock-catch-up-committed`,
`time-sync-epoch-fenced`, `time-sync-refuses-attest-challenge`,
`attest-refuses-time-challenge`, `clock-floor-stale-save-benign`,
`clock-migrated-uncorroborated`, `clock-no-downtime-credit`, `clock-merge-never-lower`, `clock-merge-seq-overflow`.

Residuals of this build: the first catch-up of an enrolment is not budget-bounded, so a
host and a manager whose clocks are wrong together at that moment set the floor wrong;
a host and a manager wrong together later move it by at most the budget; between
corroborations the floor lags by the derate, and after a reboot by the downtime until
the budget catches up; a floor ahead of the wall clock has no reset (the reset ceremony
is not implemented), so the host stays refused until the wall clock reaches it or the
host is enrolled again.

The store schema is 4 for a development agent (the fencing bucket and the accepted and
adopted epochs of operation records). Its migration leaves the minimum reader version
alone, so a store with identity-mode enrolments only stays readable by older agents; the
transaction that first writes a fencing-mode enrolment raises the minimum reader version
to 4, so from then on an agent without fencing refuses the store.

A new fencing-mode enrolment of the same Provider and installation starts at the highest
minimum generation an earlier enrolment of both held in the store, never lower, so a
re-enrolment does not reopen authority generations the previous enrolment had retired.
Authority generations belong to one installation: after a manager reinstall (a new
install id, whose generations start again at 1) nothing is carried. When an enrolment is
replaced, its fencing state is trimmed to its Provider, installation and minimum
generation in the activation transaction: the grant evidence and the consumed request
journal are dropped, since a frozen or discarded enrolment accepts no grant; the trimmed
state stays after the discard so that later enrolments can carry the minimum generation (a store that was lost or
replaced starts from none: the minimum then comes back with the first activation).

**Across a restore ceremony.** An attestation or activation at grant version 3 may carry
a ceremony record beside its grant (`authority_record`). The grant names the record by
the SHA-256 digest of its body (`ceremony_record_digest`). One is never present without
the other. The grant verifier checks the record on its own:

- it is an authority log record within 1 MiB whose digest is the one the grant names;
- it is signed, with a low-S ECDSA P-256 signature over the authority record framing, by
  the very issuer certificate in the grant's chain, and that issuer carries the authority
  log role;
- it decodes strictly and is for the grant's installation and Provider, signed under the
  grant's authority generation g;
- it is either the restore record that opens incarnation g (sequence 1, action
  `authority_restore`, an old head in an older incarnation, a counter floor in g's
  counter region, acknowledged tails that list exactly their keys) or the generation
  advance to g;
- it names its request.

A record that fails any of these is `grant_invalid`. Under the store lock the record
then changes the rules, and nothing else does:

- the generation may exceed the minimum by up to 256 + 1 + 16 when the record's ceremony
  took the margin (not verified current), and by 16 otherwise;
- only a restore record lets the activated epoch jump beyond 2^20, and only to just
  above its counter floor, at most 2^20 above it. A generation advance moves no epoch;
- the host's own log position must be consistent with the restore record. A position
  names the authority generation of the grant that set it, and the sequence number in
  the incarnation that was then the newest. A generation advance moves the generation
  past the incarnation, so the position is placed in the highest incarnation the record
  names (its old head's, or an acknowledged tail's) at or below its generation. There it
  must lie at or before the old head, both by sequence and by the old head record's
  authority generation (`old_head_generation`). Otherwise it must lie at or before a
  tail's head, or on exactly one of the tail's keys, at a generation no higher than the
  tail names (`after_generation`, `max_generation`). Anything else means the ceremony did
  not see a record the host saw: the host refuses (`EAL_BEHIND`) and keeps its evidence.
  A position below every incarnation the record names lies in an incarnation an earlier
  ceremony closed while the host was away: the record cannot judge it, so the host
  refuses (`EAL_BEHIND`) and must be enrolled again. A tail's after-sequence rule (a
  position at or before the sequence it follows) applies only when that record was read
  (`after_generation` set) or the tail lies below the old head's incarnation; a tail of a
  newer incarnation than the old head's covers exactly its keys.
  A restore record without `old_head_generation` is refused;
- the record's request must not be in the consumed request journal under another record
  (`REQUEST_CONSUMED`: a replay). The record last applied may come again from a retried
  attestation and changes nothing. A request that needs a new entry in a full journal
  is refused `REQUEST_JOURNAL_FULL`;
- an accepted record journals its request and its digest in the same commit as the
  fencing state it sets, before the answer. The minimum generation only rises.

The manager sends records only on attestations
([Attestation at the new generation](fencing-recovery-requests.md#attestation-at-the-new-generation)).

### Restored mode after a site restore

A site restore's restore record (action `site_restore`) is verified like an authority
restore's and reported as a site restore; any other restore action is refused. When the
host applies it (in an attestation or an activation), its enrolment enters restored
mode in the same commit: every operation of the enrolment that is accepted or executing
and has no runner in the agent becomes `OutcomeUnknown{site_restore}` (it keeps holding
its VM). An operation that had a runner, minted below the epoch of the grant that
carried the record, becomes `OutcomeUnknown{site_restore}` in the commit that ends its
current step (or when its run stops), unless that step ended it. From then on a
retire-if-unknown of any operation minted below that epoch is refused `SITE_RESTORED`,
whether or not the store holds a record of it, before any trace scan. The mode is recorded in the fencing
state (the request and that epoch) and survives a restart; the same record again
changes nothing, and a later, different site restore replaces the epoch. A generation
advance never enters restored mode, whatever its cause.

### Administrative grants

A host in fencing mode serves `HostAuthority/Admin`: an `ADMIN` grant at grant version 3
carrying one host's part of an approved recovery request. Five actions exist:

- **`quarantine`**: the host quarantines its operation store;
- **`jump_approval`**: the host may activate once at the grant's epoch even when that
  epoch is more than 2^20 above its activated one;
- **`operation_reinspect`** and **`operation_release`**: the host settles one operation
  held `OutcomeUnknown` (see
  [Operation actions](#operation-actions) below, also for the one other case a release
  covers on the host);
- **`placement_delete`**: the host runs its own Delete plan for one VM placement whose
  VirtualMachine is gone (see [Placement deletes](#placement-deletes) below; agent API
  version 11).

The grant verifier checks, beyond the common fields (an epoch holder that is not all
zero): `target_namespace` (1 to 63 bytes), `request_uid` (1 to 253 bytes), `action` (one
of the five above), `spec_digest` (32 bytes), `single_use_nonce` (16 bytes), `precondition`
naming exactly a 16-byte `store_id` (no other precondition field), and `eal_seq` of at
least 1. No operation field (except the operation identity of an operation action or a
placement delete, below), `reset_floor`, ledger field, `attestation_id` (except for a
placement delete), `issued_floor` or `ledger_hw_acked` may be set. A quarantine and an
`operation_reinspect` name no `ceremony_record_digest` and carry no `authority_record`. An
`operation_release` may name and carry one
([Release of a stopped operation](#release-of-a-stopped-operation)), and a
`placement_delete` must ([Placement deletes](#placement-deletes)). A jump approval must name one
and carry the record it names: a host action record (`EAL_RECORD_KIND_HOST_ACTION`,
action `jump_approval`) signed like a ceremony record by the very issuer in the grant's
chain, holding the authority log role, for the grant's installation, Provider and
authority generation, naming the grant's host, enrolment, request and spec digest, the
precondition's store, and the grant's epoch counter as its target counter. A grant that
fails any of these is `grant_invalid`.

Under the store lock, in order, and with nothing changed on a refusal:

1. the precondition's store must be this store (`PRECONDITION_FAILED` otherwise);
2. the authority generation must pass the minimum and its jump (`grant_invalid`,
   `JUMP_TOO_LARGE`);
3. the epoch must not be below the activated one (`STALE_EPOCH`: a deposed manager term
   cannot act); a jump approval at or below it is refused `STALE_EPOCH` too, since it
   could never be used;
4. the request must not be in the consumed request journal (`REQUEST_CONSUMED`), unless
   it is the very jump approval the host already holds, which is answered
   `ALREADY_APPLIED`, or a quarantine, which is applied again (an agent that stopped
   after journalling the request and before quarantining the store quarantines it when
   the grant comes again); a request that needs a new entry in a full journal is
   refused `REQUEST_JOURNAL_FULL`.

No attestation session is needed: a quarantine must reach a host the manager cannot
attest. The effects:

- **quarantine**: the request is journalled (when the store can commit) and the store is
  quarantined with the reason `admin_quarantine`, recorded durably like every other
  quarantine (the quarantine file, the anchor log and the store), so it survives a
  restart. The answer is `QUARANTINED`; from then on the store refuses every commit and
  the host reports the reason in its state. The quarantine is not
  lifted in place, and enrolling the same state directory again does not lift it (see
  [Start-up order](#start-up-order)).
- **jump approval**: the approval (the epoch and the request) and the journalled request
  are committed before the answer, which is `APPLIED`. An activation (or a version 3
  attestation) at exactly that epoch then passes the 2^20 bound; any other epoch, a
  different counter or holder, stays refused. The activation that raises the activated
  epoch to the approval's epoch, or past it, clears it. A newer approval replaces an
  older unused one.

The answer to an administrative grant carries no fencing state; the host's next host or
challenge answer that asks for it shows the approval or the quarantine. The single-use
nonce is fresh for each grant the manager mints; the consumed request journal is what
makes each approved request apply once per enrolment.

Not implemented yet: the clock-floor reset with its probation. The manager side (attestation
with the authority half, activation, inherited operations, time synchronisation,
version 3 grants) and the Cloud Hypervisor Provider's routing of `Activate`,
`TimeSync` and `Admin` are described in [Fencing activation](fencing-activation.md).


### Operation actions

`operation_reinspect` and `operation_release` are administrative grants that name one
operation: `op_id` and `binding_id` (16 bytes each), `vm_uid` (1 to 128 bytes), `kind`
(one the verifier implements) and `attempt` (at least 1). Every other operation field
(`intent_digest`, `digest_salt`, `mint_epoch`, `expect_known`) stays unset, and every other
administrative action names none of them. The agent applies them under the store's rules
for administrative grants (store precondition, generation, epoch, consumed requests), and
then:

1. the operation's record (or tombstone) under the grant's enrolment, which must be the
   active one, must carry exactly the grant's kind, attempt, VM UID and binding: no record
   is refused `op_not_found`, other identity fields `op_known`;
2. a request the store journalled already is answered `ALREADY_APPLIED` while the
   operation is in the action's state, and refused `REQUEST_CONSUMED` otherwise;
3. an operation that is not `OutcomeUnknown` is answered `NOT_APPLICABLE` with its state
   (except a stopped one, [below](#release-of-a-stopped-operation)); its VM record must
   name it as busy under its binding (`op_known` otherwise), and it must have no runner
   (`store_busy`);
4. **`operation_reinspect`** probes every step and never runs one (the probes are those of
   restart recovery; a goal check may drop a kept boot handle of a VM whose VMM is gone, as
   recovery does): a step done in the journal is
   proven; a step whose intent is durable is proven by the executor's `Inspect` (a once or
   idempotent step: effect present) or `Goal` (an irreversible step: goal state holds); a
   step that never began (no intent, or a once step's intent without its witness) is not.
   Only when every step is proven does the store record the operation
   `COMPLETED{reinspected}` (its tombstone, the VM record's update and the request uid in
   one commit; answer `APPLIED`). Otherwise nothing changes, and the answer is
   `NOT_APPLICABLE` with state `OUTCOME_UNKNOWN` and the first unproven step's reason:
   `evidence_absent` (an effect or goal positively absent), `evidence_undecided` (a probe
   failed or could not decide, or a witness without its intent), `step_not_started`. No
   step ever runs, and an absent effect is never taken for "not performed": it may still
   appear;
5. **`operation_release`** records the operation `FAILED_DIRTY{operation_release}` in such
   a commit (answer `APPLIED`). The VM stays busy for every kind but a Delete: the next
   operation the store admits for that VM is a Delete of the same placement, which removes
   whatever the released operation may have begun.

The signed answer names the operation (`op_id`) and its state after the grant. Each step's
proof is logged by the agent with the request uid, and the store's audit log records the
commit with the actor `recovery-request/<uid>`. That audit event also names what the
operation was before the commit: its state, the epochs it was accepted and adopted at, and
its first step that was not done.

#### Release of a stopped operation

An operation of a VirtualMachine that is gone can stay `ACCEPTED` or `EXECUTING` for good:
once a later epoch is activated the host starts no step of it until a re-delivery adopts it,
and the manager re-delivers only operations of a VirtualMachine that exists. From agent API
version 12, the host can end such an operation on an `operation_release`.

The manager's side, and the sequence for an operator, are in
[Left-over operations](fencing-recovery-requests.md#left-over-operations).

The grant must name, and the request carry, the host action record of the release
(`ceremony_record_digest`, `authority_record`). The host verifies that the record is signed by
the issuer in the grant's chain, for the grant's installation, Provider,
authority generation, host, enrolment, request, spec digest and store, with action
`operation_release`. Its `operation` must be exactly the grant's, and must name the two signed
host answers it was read from (`residue_answer_digest`, `operation_answer_digest` and their
times), which a manager sets only after it read the VirtualMachine gone. Anything else is
`grant_invalid`. A release without a record is as before: it acts on an `OutcomeUnknown`
operation only, and any other is `NOT_APPLICABLE` with its state and no reason.

What the record does **not** prove to the host:

- **That the VirtualMachine is gone.** That is the manager's signed statement. The host cannot
  check it: it only checks that the two answer digests and their times are present, not what
  they say.
- **That the release was approved.** Only the manager enforces the approvals of a release, in
  every recovery profile. The record carries no approver, and the host verifies none. A
  `placement_delete` differs: a host in the regulated profile verifies its approvers'
  signatures.

With the record, an `ACCEPTED` or `EXECUTING` operation is ended only when, under the store
lock and again in the commit:

- no run of it is in progress (`store_busy` otherwise; the manager asks again);
- the grant's epoch **equals** the activated one (`STALE_EPOCH` below, `EPOCH_NOT_ACTIVATED`
  above);
- it was neither accepted nor adopted at that epoch. Otherwise it may still run, nothing
  changes, and the answer is `NOT_APPLICABLE` with the reason `operation_runnable`.

It is then recorded `FAILED_DIRTY{operation_release}` like any released operation: also when it
never started, so that the placement stays recorded and can be deleted. Its step flags and
witnesses stay as they were. A release proves nothing about effects and is not a retirement. An
adoption that arrives later is answered with the final state, and no step runs. If the adoption
came first, the release is not applicable. The release changes nothing outside the store: a
running guest keeps running until the placement is deleted.

### Placement deletes

`placement_delete` (agent API version 11) removes one VM placement (VM UID and binding)
whose VirtualMachine is gone. The host does not get a new way to delete: it admits an
ordinary Delete operation, with the `op_id` the manager minted, that runs the executor's
unchanged Delete plan (for Cloud Hypervisor: stop, kill, storage-delete, forget) with its
step journal, witnesses, restart recovery, deadline and `OutcomeUnknown`, and whose
terminal transaction writes the VM tombstone. Only the admission is new.

**The grant.** An `ADMIN` grant at grant version 3 with action `placement_delete`:

- the operation identity: `op_id` and `binding_id` (16 bytes each), `vm_uid`, `kind`
  `DELETE` and `attempt` 1 (a placeholder: the host assigns the attempt);
- `attestation_id`: the host's current attestation session (16 bytes). The host runs steps
  for it, so, like an operation, it is admitted only in that session. Every other
  administrative action still names no session;
- `ceremony_record_digest` naming the host action record the request carries in
  `authority_record`. The host verifies it before it acts: an `EAL_RECORD_KIND_HOST_ACTION`
  record signed by the issuer in the grant's chain, for the grant's installation,
  Provider, authority generation, host, enrolment, request and spec digest, with action
  `placement_delete`, the precondition's store, and a `placement_delete` payload naming
  the grant's `op_id`, VM UID and binding, a 32-byte evidence digest and whether a running
  VM may be stopped (`allow_running`, from the approved request's `whenRunning: Stop`). A
  record with a field of another action (a target counter, an operation, a claim release,
  a re-key request, a finished flag) is refused. **The host refuses to act without a valid
  audit record**: any mismatch is `grant_invalid`.

**Admission** (`opstore.Store.AdminDelete`), in order, writing nothing on a refusal:

1. the store must admit operations (`UNATTESTED` otherwise), the active enrolment must be
   in fencing mode and be the grant's (`enrolment_not_active`), the precondition must name
   this store (`PRECONDITION_FAILED`); the authority generation (`grant_invalid`,
   `JUMP_TOO_LARGE`), the epoch, which must **equal** the activated one, as for an
   operation (`STALE_EPOCH` below, `EPOCH_NOT_ACTIVATED` above), and clock probation
   (`CLOCK_PROBATION`); the grant's session must be the current one (`UNATTESTED` without
   one, `stale_attestation` otherwise);
2. the **request index**: one entry per approved request, under the enrolment, naming the
   one `op_id` it admitted. The same request with the same `op_id` is answered
   `ALREADY_APPLIED` with the operation's current state (from its record or tombstone; a
   runnable Delete not yet adopted at the activated epoch is adopted, as a re-delivered
   operation is); with another `op_id` it is `REQUEST_CONSUMED`. A request uid in the
   consumed request journal (another action's) is `REQUEST_CONSUMED`, and a request uid in
   the index is `REQUEST_CONSUMED` for every other action. The index replaces, for this
   action only, the consumed request journal and its 1024-entry bound: it holds at most
   65,536 entries per enrolment (about 100 bytes each, counted in the store's size;
   `REQUEST_JOURNAL_FULL` beyond), survives compaction, and is removed with the
   enrolment's other records when a re-key discards it;
3. the `op_id`: a record or tombstone with the same identity is answered as in step 2; any
   other is `OP_ID_CONFLICT` (an ordinary Delete grant can never name an admitted
   placement delete's operation: its recorded intent digest is the host action record's
   digest);
4. the VM record: none `VM_NOT_OWNED`, another binding `VM_BINDING_STALE`, another
   Provider `PROVIDER_MISMATCH`, held by an operation `VM_BUSY` (an operation an approved
   `operation_release` ended lets this Delete in, as it lets an ordinary Delete in);
5. the store above its size threshold (`STORE_FULL`), its filesystem low on free space or
   not measurable (answered `STORE_FULL` too, because the reasons of this answer are a
   closed set; the agent's log names the filesystem), or the ledger gate's backlog bound
   (`LEDGER_BEHIND`);
6. **under the executor's VM lock** (every step of the VM holds it; the wait is bounded at
   10 seconds, `store_busy` after it): if a VMM of the VM is found (running or not) and
   the record does not allow a running VM, the answer is `NOT_APPLICABLE` with the reason
   `vm_running`, the `op_id` and `NO_RECORD`. The store records the refusal durably as one
   audit event (`placement_delete_refused`, actor `recovery-request/<uid>`, the `op_id`,
   the VM UID and the reason `vm_running binding=<hex>`) and changes nothing else: no
   operation record, no index entry, no busy or attempt mark. An executor that cannot
   hold a VM's lock admits no placement delete;
7. still under the VM lock, and under the store lock, steps 1 to 5 run again in the
   commit's own transaction, and one commit writes the Delete's record (`ACCEPTED`, kind
   `DELETE`, attempt one above the host's mark of the VM's Deletes, the host action
   record's digest as its intent digest, the request uid), the VM's busy mark, the attempt
   mark, the index entry and an audit event with the actor `recovery-request/<uid>`.

Once committed, the Delete holds the VM's busy slot, so nothing can start the VM before the
plan's own stop and kill steps run; the agent never starts a VM on its own. The answer is
`APPLIED` with the state `ACCEPTED`, and the agent starts the Delete's runner. With the
ledger gate it waits, like any accepted operation, for a ledger mark that covers its
acceptance, then runs without request bytes (the Cloud Hypervisor executor runs every
kind but Create without them). When it completes, the host's signed answer for the
placement is `DELETED` with `delete_op_id` the minted `op_id`, and `TaskStatus` of the
`op_id` answers the operation like any other. A crash at any point is recovered exactly as
an ordinary Delete stopped at the same point.

**Versions and downgrade.** Agent API version 11 serves the action and always answers
the residue report a `GetHostInfo` asks for; a manager refuses an answer from such an agent
that lacks it. An agent of an earlier version refuses the action `grant_invalid` (an
action it does not know) and changes nothing. The journal changes are additive (a field on
the operation record and the index bucket): an earlier agent opening the store finishes an
admitted Delete through recovery and never admits the request again (its replay is
`grant_invalid` there). Update the Cloud Hypervisor Providers before the agents: a
Provider of version 13 routes agents of versions 11 to 13, and no other.

## Operations

A development build (`-tags virtrigaud_dev`) executes signed operations of
the seven kinds a manager marks with operation identity (Create, Delete, the
four power kinds and Reconfigure) with the executor it is started with: the
`fake` executor performs them on its stand-in VMs; the `none` executor
implements no kind, so every such call is refused `Unimplemented` after its
grant is verified. A release build has no operation path at all.

**Check order of a mutating call.** Each call is checked in this order; the
first check that fails answers it, and nothing after it runs:

1. the caller is the Provider the host is enrolled with (mutual TLS,
   `PROVIDER_MISMATCH` otherwise);
2. the store is ready: not quarantined (`QUARANTINED`), continuity
   established, recovery run, no incomplete re-enrolment freeze and a
   healthy clock floor (`UNATTESTED`, with the cause in the `ErrorInfo`
   metadata). The floor is read again, once, for the call: a floor that
   stopped being healthy since the gate refuses the call the same way, never
   with a definite reason;
3. the grant, with the shared verifier, at that one reading of the floor: an envelope (`IDENTITY_REQUIRED`
   without one), no other field of the outer request (`INVALID_ARGUMENT`),
   the signature and certificate chain to a pinned grant anchor, the
   certificate and grant validity judged at the later of the host clock and
   the clock floor (`GRANT_UNAUTHENTICATED`), the body rules, the kind
   against the method and request type, the request decoded with no
   unknown field, the intent digest, and the installation and host
   (`GRANT_MISMATCH`);
4. the store is read for the `op_id`. A known `op_id` (record or tombstone)
   goes straight to the store, which answers it from its record: the same
   identity fields give the same task reference and nothing runs again; other
   fields give `OP_ID_CONFLICT`. Only an `op_id` the store does not know is
   checked further:
   - the grant's VM and Provider UIDs have the shape of a UID, and the
     decoded request names this host and, as its owner, the grant's VM
     (`GRANT_MISMATCH`);
   - a kind the executor does not implement: `Unimplemented`;
   - the store's active enrolment is the one the host certificate names
     (`UNATTESTED`, cause `enrolment_mismatch`, never definite);
5. the operation store decides, under its lock. The grant's Provider and
   enrolment are compared with the active enrolment: another Provider is `GRANT_MISMATCH`; an enrolment the store
   holds no record of is `UNKNOWN_TO_AGENT`, never a definite refusal,
   because it may be a predecessor whose records were lost. Then the
   first-delivery rule for `mint_epoch` (`GRANT_MISMATCH`), the VM's other
   open operation (`VM_BUSY`), the placement binding (`VM_BINDING_STALE`,
   `VM_NOT_OWNED`), an attempt that does not increase for the VM and kind
   (`OP_ID_CONFLICT`) and a full store (`RESOURCE_EXHAUSTED`);
6. an accepted operation is answered with its task reference
   (`op-<enrolment id><op_id>` in hex) once its record is durable and
   anchored, and a runner drives its steps.

Every decision is logged as one structured line (`operation decision` and
`operation event`) with identity fields only: the decision, the reason, the
method, `op_id`, enrolment, VM, kind, attempt and the caller's identity.
Request bytes, cloud-init user data and grant bytes are never written to the
store, the anchor log, the logs, an error or an answer.

Each step the executor runs is logged when it starts and when the executor
returns (`operation step`: `op`, `vm`, `kind`, `step`, `index`, `phase`
`start` or `end`, `failed`, and `retry`: 0 for the step's first run, `n` for
its run after `n` not-ready refusals, see below). The line is a
trace for operators and test harnesses only: it is not stored and decides
nothing.

A step that fails is also logged at WARN (`operation step failed`, with
`error`), and so is a failed inspection or goal check of a step (`operation
step inspection failed`, with `error`: the cause of a `probe_error`). Both
texts are kept with the step in the store too (the journal's `Step.error`
and `Step.inspect_error`), where they are read by no decision. Each is
redacted, then bounded to 512 bytes of one printable line (control characters
and invalid bytes become `?`; guards `step-error-redacted` and
`step-error-bounded`). The executors' errors name steps, files and states;
they never quote request bytes, keys or credentials. As defence in depth
against a helper, a library or the VMM that quotes one anyway, every secret
the redaction recognises is replaced with `[REDACTED]` before the text is
recorded or logged: URL userinfo and credential query parameters
(`X-Amz-Signature`, `sig`, `token`, ...), `Authorization` (its scheme is
kept), `Cookie` and credential `X-` headers, bearer credentials, PEM blocks,
cloud-init user-data bodies (`#cloud-config`, a boothook or a script, to the
end of the text), `password=`, `secret=`, `token=` style pairs (also as JSON,
a Go map or header, YAML, `key = value`, `password: value` in prose and
`--flag value`), JSON Web Tokens and AWS access key ids. The text is redacted
before it is cut, from a window of four times the bound (2 KiB) whose edge
drops the token it would split, so the scan is bounded whatever the error's
length, a secret across the bound is removed whole, and the cut never splits a
marker. The Cloud Hypervisor API client redacts and bounds an error answer's
body the same way before it keeps 256 bytes of it, and the binding recovery's
audit detail and the network reconcile's finding detail are redacted and
bounded too. The redaction's cost is linear in the text it scans. A secret
written without anything that names it (a bare password, a key without its PEM
armour, the part of an unquoted value after a space, a short value of a key
that is also an ordinary word such as `sig: MEUCIQ`) is not recognised: the
redaction backs up the producers, it does not replace them.
The text stays on the host: the manager's attempt status keeps
the closed-set `outcomeReason` only, and the provider answer's `error` is
not changed.

**Runners and step deadlines.** One runner per operation drives its steps
through the store's step journal: the intent is durable before the effect, a
once-only step's witness file before its effect, and the terminal state, its
tombstone and, for a completed Delete, the placement's VM tombstone in one
transaction. Every step has a deadline (10 minutes per kind by default); a
step that has not ended by then is resolved by inspection: its effect found
is done, its definite absence a failure (dirty after an irreversible step),
no evidence an unknown outcome, so a step that never returns ends the
operation instead of leaving it running. A drain stops runners between
steps; the next start's recovery resumes them. A run that fails on a store
error that neither quarantines nor stops it is resumed with a bounded
backoff for at least the longest step deadline; only then is its outcome
recorded unknown (`run_failed`). A run that panics is counted durably, and
the agent stops so that its next start's recovery resolves the step; after
three panicked runs the operation is not run again (`run_panicked`).

**A Delete step refused not ready.** After a power loss a host can resume a
Delete before something its steps depend on is ready again: a storage pool
whose start-up recovery has not finished (on a slow host, for example while
the VM scope's no-VMM evidence cannot be read yet, the bindings' recovery
fails and is retried a minute later). The storage-delete step is then
refused definitely not performed (`STORAGE_NOT_READY`, which carries
`executor.ErrHostNotReady`; nothing was recorded). When such a refusal comes
after a once-only or irreversible step of the Delete began (the kill), so
that failing now would end the Delete dirty, the store commits the refusal
instead: the step's intent is cleared (the refused run recorded nothing)
and its refused runs are counted (`Step.not_ready_runs`), in one commit
(guard `step-retry-not-ready-durable`). The run then ends without holding
the operation, and the runner calls it again after a doubling wait (2
seconds, then 4, 8 and 15 at most; `Options.NotReadyBackoff`), counting no
failure. A drain ends the wait at once and runs nothing. A drain, a crash
or a power cut during the wait loses nothing:
the step has no intent, so the next start's recovery runs it again instead
of deciding it by its goal. Each run again starts the step afresh, under
every check a step start has: the record must still be executing (no
freeze, re-enrolment or operator action moved it on), and the activated
epoch must allow the step. Since no run holds the operation during the
wait, a re-enrolment, a freeze or an operator request is not held up by it.
A refused run did nothing, so a run again is not a second effect. Each run's
own checks still apply: the storage delete still needs positive no-VMM
evidence and a confirmed kill. A step that succeeds ends the Delete as usual.

The bound is 24 refused runs in all (`Options.NotReadyAttempts`), counted
across runs and restarts. With the default waits that is about five minutes
of waits; each run is also bounded by its own step deadline, so the total
can be longer by that much. A step still refused at the bound ends the
Delete `OUTCOME_UNKNOWN{step_not_ready}`, with the step recorded not
started. The Delete keeps holding the VM. An approved `operation_release`
settles it, and the manager then sends a new Delete (see
[fencing-recovery-requests.md](fencing-recovery-requests.md#operations-held-with-their-outcome-unknown)).
`operation_reinspect` cannot settle it, because the refused step and the
steps after it never began.
Only a Delete is run again this way, never a once-only step (guard
`step-retry-not-ready-dirty-delete`): any other not-ready refusal ends its
operation as before, clean when no once-only or irreversible step began
(the manager sends a new attempt), dirty with `not_performed` otherwise.

**A host helper that does not answer.** While the vmm helper is stopped, or
does not answer in time, an operation that needs it waits for it, however long
that takes, and then goes on by itself. It stays running (`EXECUTING`) and
holds its VM meanwhile; the agent logs the step's error and asks again every
15 seconds. The wait has no bound because only the helper's return can let the
operation go on: neither a new attempt nor a recovery request can. What the
next try does depends on the step:

- the `stop` and `forget` steps of a Delete, the steps of a power-off,
  shutdown, power-on or reboot, and a Create's `boot` and `wait-running` run
  again (their class allows it);
- a Delete's `kill` and `storage-delete` ask the helper before they do
  anything. Without an answer they did nothing: their intent is cleared, as
  for a step refused not ready, but the refusal is not counted;
- a step whose effect is in doubt for another reason is inspected again and
  not run again, for as long as the agent runs. After an agent restart,
  recovery decides as always: an idempotent step runs again, a once-only or
  irreversible one is only inspected. An irreversible step in doubt is never
  run again, restart or not.

A window remains: the helper answers the question, then dies before it serves
the kill that follows (the kill may also wait at the helper's socket and be
dropped when the helper keeps crashing). If the VMM then still runs, the
Delete ends `FAILED_DIRTY` (`effect_error` or `goal_not_observed`) at the
`kill`, or `OUTCOME_UNKNOWN{probe_error}` at the `storage-delete`, and needs
an operator. The wait covers the vmm helper only, not the net or scope helper.

The manager shows the wait as `Ready=False/OperationStillExecuting`, and an
operator can release the VirtualMachine meanwhile: see "An operation that
keeps running on its host" in
[operation-grants-manager.md](operation-grants-manager.md).

A step whose run fails in doubt on other evidence that cannot be read yet (a stop
or kill whose VMM scan reports the VM scope not verified) is not run again:
it is decided by its inspection or goal check, which is itself retried for up
to a minute while it cannot read its evidence, and ends `probe_error` when
it never can.

**Which outcomes hold the VM.** An operation that is not over, an unknown
outcome, and a dirty failure whose effect was in doubt hold their VM: any
other operation of it is refused `VM_BUSY`. A dirty failure on a step the
executor reported definitely not performed (`not_performed`) does not:
every step before it is done and that step did nothing, so nothing is in
doubt. It stays dirty, because the earlier steps' effects are on the host
(for a Create: its storage and uid claim), so the VM's record is kept. The
VM is no longer held: its Delete is admitted and removes them (for the
Cloud Hypervisor executor: the binding, the VM's leaf, uid binding,
record, runtime directory and TAPs), and the store then answers the
placement `DELETED`, the proof the manager releases the VM's address
claims with. Other operations are admitted too; the manager sends no new
Create after a dirty Create failure and sends the Delete when the
VirtualMachine is deleted without `orphan-on-delete` or `force-delete`
(which never reach the host and leave all of this in place; see
docs/operation-grants-manager.md, "A Create that failed dirty on a step
not performed"). Each operation's own checks (one VMM per VM, kill
confirmed before storage removal) still apply. An agent from before this rule
kept such a VM busy; admission reads the busy operation's tombstone and
admits the next operation all the same.

**TaskStatus.** A request with a task reference is answered from the
operation's record or tombstone: running while it is accepted or executing,
then its typed outcome (`SUCCEEDED`, `FAILED_CLEAN`, `FAILED_DIRTY`,
`UNKNOWN`, `RETIRED`). A request with `answer_nonce` names the operation by
`op_id`, `op_enrolment_id` and `target_host_id` (this host; no task) and is
answered with a signed `OperationAnswer` made from the same store read as
the unsigned fields: the operation's state number for number, its kind,
attempt, VM, binding and intent digest, `tombstoned` when it is over. An
operation the store holds no record of is `NotFound` with `UNKNOWN_TO_AGENT`,
never done, with the signed answer (`NO_RECORD` when the store holds the
enrolment, `UNKNOWN_TO_AGENT` when it does not) as a status detail.

**Outcome reasons.** An operation's `outcome_reason` (in `TaskStatus` and in
the signed `OperationAnswer`) names why it ended as it did. None is ever a
secret, a path or an address.

| Reason | State | Means |
|--------|-------|-------|
| `not_performed` | `FAILED_CLEAN`, or `FAILED_DIRTY` after an irreversible step | The executor reported a step definitely not performed. A `FAILED_DIRTY` with this reason does not hold the VM. |
| `host_capacity` | `FAILED_CLEAN` only | The executor reported a step definitely not performed because the host had no room for it now (`executor.ErrNoCapacity`; the Cloud Hypervisor executor: the vmm helper's VM leaf cap), before any once-only or irreversible step began. The manager shows `Ready=False/OperationHostAtCapacity` and sends a new attempt after its backoff. The same refusal after a once-only or irreversible step began is `not_performed` (guard `capacity-reason-clean-only`), and so is a Cloud Hypervisor prepare step refused at the cap while a uid claim (and maybe a prepared binding) of an earlier run of the step is kept on the host, since the manager may place a VM refused for capacity on another host (guard `ch-capacity-only-own-claim`). |
| `step_deadline` | `FAILED_CLEAN`, `FAILED_DIRTY` or `OUTCOME_UNKNOWN` | A step ran past its deadline; inspection found its effect absent (a failure) or could not decide (unknown). |
| `effect_error` | as `step_deadline` | A step failed in a way that left its effect in doubt, and inspection decided as above. |
| `witness_no_effect` | `OUTCOME_UNKNOWN` | A once-only step's witness exists and inspection did not find its effect: it is never run again. |
| `goal_not_observed` | `FAILED_DIRTY` or `OUTCOME_UNKNOWN` | An irreversible step's intent was durable and its goal state was not observed after a restart. |
| `probe_error` | `OUTCOME_UNKNOWN` | An inspection or goal check failed, for another reason than a vmm helper that does not answer. |
| `inconsistent_store` | `OUTCOME_UNKNOWN` | A witness exists without its step intent; the store is quarantined. |
| `provider_changed` | `RETIRED` or `OUTCOME_UNKNOWN` | A re-enrolment froze the operation. |
| `run_failed` | `OUTCOME_UNKNOWN` | Its runs failed on store errors for longer than the longest step deadline. |
| `run_panicked` | `OUTCOME_UNKNOWN` | Its runs panicked three times, each stopping the agent; it is not run again. |
| `step_not_ready` | `OUTCOME_UNKNOWN` | A Delete's step after its kill (or another once-only or irreversible step) was refused definitely not performed because something it depends on was not ready on the host (a storage pool still recovering), and was still refused after 24 runs (about five minutes of waits by default). Settled by `operation_release` (then a new Delete); `operation_reinspect` cannot prove it, because the refused step is recorded not started. |

An `OUTCOME_UNKNOWN` operation keeps its VM busy. Clearing it, once an operator
has established what happened, is an operator path that a later change adds.

**Describe.** The owner's UID is required. Without a nonce, the VM exists
while the store records a placement of it, and the executor reports its power
state. With `answer_nonce` and `binding_id`, the signed `VMAnswer` says
`DELETED`, naming the Delete, only when that placement's Delete completed (its
VM tombstone); otherwise `CREATING`, `PRESENT`, `OTHER_BINDING` or
`NO_RECORD`. The absence of a record never says deleted.

### Store size

The operation store refuses new operations (`RESOURCE_EXHAUSTED` with the
ErrorInfo reason `STORE_FULL` in the agent's `provider.virtrigaud.io` domain,
definitely not performed; the message names a re-key as the remedy) while
its live size is above 256 MiB. The clustered Provider relays that answer
unchanged, and the manager keeps a `RESOURCE_EXHAUSTED` answer out of its
circuit breaker (a refused call, not a failing Provider). A development build
compacts it (`opstore.Store.Compact`) and trims its audit window
(`opstore.Store.TrimAudit`): once the agent is ready, then every hour, and at
once when the store reaches three quarters of the threshold (checked every
minute).

- **Compaction** drops the record and step journal of finished operations
  only. It never drops an op_id tombstone (a re-delivery of a finished
  operation is answered from it and never runs again), a VM tombstone, an
  attempt mark, a witness file, or the record of an operation that still
  holds its VM (an unknown outcome, or a dirty failure in doubt). The op_id
  tombstones, attempt marks and witness files are kept while the enrolment
  lasts and the VM tombstones for good, so the store grows by a few hundred
  bytes per Create and Delete for the life of an enrolment (no horizon
  drops them yet). The anchor log is rotated at 1 MiB, and the audit
  events are bounded by their retention.
- **Audit retention.** Every admission decision and state change is written
  to the store's audit bucket and emitted as a structured line to the system
  journal, with the event's commit sequence (`seq`; the commit time is not
  stored). Emission hands the line to the logging pipeline. The system
  journal is the durable audit record only when it is not rate-limited and
  is retained or forwarded: the agent's unit sets
  `LogRateLimitIntervalSec=0`, and in regulated environments forward the
  journal (`systemd-journal-upload`, or the host's log shipper) to a store
  that outlives the host, or size the journal (`SystemMaxUse=`) to hold at
  least the audit window. The events the store does not keep, a
  re-delivery answered `known` and an admission `refused`, which a caller
  with a valid operation signature can repeat at will, are limited inside
  the agent instead: at most 20 per second, and one warning, `operation
  events not logged`, for the rest of each window: their count, the counts
  by kind (`known`, `refused:<reason>`) and the actor named most often
  (`topActor`). It is logged at the next such event, or within five seconds
  of the window closing if the flood stopped, and at the agent's drain.
  Stored events are never limited. The store keeps a bounded window of the newest
  events: at
  most 100,000 events and 32 MiB of record bytes, whichever is smaller
  (`--audit-retain-events`, `--audit-retain-bytes`, development builds). The
  oldest events beyond it are removed, in commit order, in later
  transactions than the ones that wrote them; nothing else is touched. The
  journal's chain commits to the store's state digest, which a removal
  updates like any other change, so the store verifies after a trim and a
  reopen (tested).

  Only events known to have reached the system journal are removed. The
  journal line is written after the commit, so an event can be committed
  and the agent stop before it is logged. The store keeps an audit cursor:
  the highest commit sequence through which every event was logged (it never
  passes a transaction whose events are not logged yet). Each trim first
  writes that cursor to the store in a transaction of its own (one per
  compaction, none per operation) and removes only events at or below it.
  At start a development build logs again the events above the persisted
  cursor, with `"replayed"=true` and their original `seq`: after a crash the
  system journal may hold an event twice, never miss one. The replay
  streams (it holds no events in memory) and replays at most the window's
  event count, the newest events; for any older ones above the cursor it
  logs one warning, `audit replay capped`, with their count and sequence
  range (`firstSeq`, `lastSeq`). Such a backlog loses detail: that warning
  is then the only record of the skipped events. A store written before the cursor existed (no cursor) is replayed
  the same way: the builds that wrote it logged each event at its commit,
  so its older events reached the journal then. Once ready, the agent
  writes the cursor (one transaction), so a crash loop does not replay the
  same events at every start. A release build replays nothing. A replay
  that fails (an event that cannot be decoded, say) is logged once as an
  error, `audit replay failed`, and for the rest of that process the cursor
  never passes the last transaction whose events were all emitted, so
  nothing above it is trimmed; when the cursor itself cannot be read, it is
  neither written nor anything trimmed until the next start.

Each batch drops at most 256 records in one transaction and reads at most
4,096 records before it lets go of the store's lock, and the next batch
resumes where it stopped, so operations are admitted and run between
batches and one compaction reads the store once. Near the threshold, after
an early compaction that dropped nothing, the wait before the next early one
doubles (from a minute up to the hour) until the store has grown by a
sixty-fourth of the threshold. The agent logs each compaction (`store
compacted`: the records dropped, the audit events trimmed, the live size
before and after, and `bucketBytes`, the page bytes each bucket holds), and
logs once, as an error, when a compacted store stays above three quarters of
the threshold. A release build runs no operation and does not compact.

**The warning on the Host.** The agent log is not the only warning. A
development build's agent reports how full its store is in the signed answer
to each heartbeat of the manager (`HostAnswer.store_capacity`: the live size,
the threshold and a level, see
[Store capacity](operation-grants-wire-shape.md#store-capacity)). The live size
is the one admission compares with the threshold, read from two counters the
store keeps, as of its last committed transaction, so reporting it adds no scan
of the store. The manager sets the Host condition `AgentStorePressure` from
each verified answer:

| Level | Condition | Meaning |
|-------|-----------|---------|
| `OK` | `False`, reason `StoreCapacityOK` | below three quarters of the threshold, or, after a `True`, below 70% of it |
| `OK` | `True`, reason `StoreNearlyFull` | after a `True` only: below three quarters of the threshold but at or above 70% of it (the manager's hysteresis, so a store hovering at the bound does not flap) |
| `WARNING` | `True`, reason `StoreNearlyFull` | at or above three quarters of the threshold (the point at which compaction also starts running early); new operations are still accepted |
| `FULL` | `True`, reason `StoreFull` | above the threshold; new operations are refused `STORE_FULL` |
| `NOT_MEASURED` | `Unknown`, reason `StoreCapacityNotMeasured` | the agent cannot measure its store (it lost its persistence guarantee, or the agent is a release build) |

The agent's signed levels use the bounds 3/4 and the threshold; the 70%
recovery bound is applied by the manager, to the condition only. An `Unknown`
or absent condition resets the hysteresis: the next report is judged by the
agent's level alone. The message
gives the live size and the threshold (in MiB and bytes) and the recovery
described in this section. The manager emits a `Warning` event, with the
condition's reason, only when the severity rises: from `StoreCapacityOK`, an
`Unknown` or no condition to `StoreNearlyFull` or `StoreFull`, and from
`StoreNearlyFull` to `StoreFull`. A fall in severity, or a heartbeat that
leaves it unchanged, emits nothing. Only a verified answer sets the condition
`True` or `False`. An answer from an agent older than the report (agent API
version below 4) carries no capacity: the condition stays absent on a Host that
never reported one, and goes to `Unknown` (reason `StoreCapacityNotReported`) on
a Host that did. An agent of API version 4 or later always answers the capacity
when asked, and echoes the version asked for in the signed report, so a request
whose `store_capacity_version` was stripped or changed in transit makes the
answer fail verification instead of reading as "not reported". A heartbeat that
gets no verified answer from a host it still polls keeps a `True` (beside
`AgentAnswerVerified`: `False` if the answer failed verification, else `True` for up
to 120 s after the last verified answer and then `Unknown`, reason `AnswerStale`) and turns a `False` into `Unknown` (reason
`StoreCapacityStale`), so an old "OK" is never shown as current. The condition
is removed when the Host is no longer polled for, or cannot be checked with,
signed answers: its Provider no longer requires operation identity, is gone, is not clustered or does not implement `GetHostInfo`; the manager has no host answer verification configured, or the Provider's client cannot ask for signed answers; the manager holds no trust state for the Host (no Host or no current enrolment; a trust state that cannot be read for a moment counts as a failed heartbeat); the Host's store regressed; or the Host is revoked or its agent certificate expired. To alert, watch for the condition or
the events, for example:

```sh
# Hosts whose store is at WARNING or FULL.
kubectl get hosts -A -o json | jq -r '.items[] | .metadata as $m
  | .status.conditions[]? | select(.type == "AgentStorePressure" and .status == "True")
  | "\($m.namespace)/\($m.name)\t\(.reason)\t\(.message)"'

# Rises in severity, as events (one per rise, none while it holds or falls).
kubectl get events -A --field-selector involvedObject.kind=Host,reason=StoreNearlyFull
kubectl get events -A --field-selector involvedObject.kind=Host,reason=StoreFull
```

An `Unknown` condition means the store's state is not known (stale, not
measured, or not reported); treat a long-lived `Unknown` like a missing
heartbeat. At `StoreNearlyFull`, act before the store reaches the threshold: resolve the
operations that still hold their VMs, then re-key the Host (below); if the store
is held mostly by VM tombstones, plan the fresh-store recovery described below.

What the store keeps, measured through the store's real paths with
Kubernetes-shaped uids and the lifecycle mix of the agent lab's soak loops
(create and delete; create, power off, power on and delete; create, power
off and delete: three operations per lifecycle on average), compacted and
trimmed every 40 lifecycles (`TestRetentionMeasure` in
`internal/agent/opstore` prints the table; `TestGrowthBreakdown` does the
same for create, power and delete cycles), in page bytes:

| Bucket | Kept for | Bytes | Protects |
|--------|----------|-------|----------|
| op_id tombstones | every finished operation, for its enrolment's lifetime | about 420 B per operation | at most one execution per op_id: a re-delivery is answered from it, and the same op_id with other identity fields is refused (`OP_ID_CONFLICT`) |
| attempt marks | every VM and operation kind, for its enrolment's lifetime | about 180 B per operation | attempts per VM and kind only increase: a late grant of a superseded attempt is refused |
| VM tombstones | every deleted VM, for the store's lifetime | about 215 B per deleted VM | a deleted placement is never created again, and the signed `DELETED` answer the manager releases address claims with |
| witness files | every once-only step, for its enrolment's lifetime | one empty file each (an inode and a directory entry), outside the store and its threshold | a once-only step never runs twice, even after the store is lost or rolled back |
| audit events | the retention window only (100,000 events by default) | about 190 B per event (about 2 events per operation): about 18 MiB once the window is full | the store's own copy of the audit trail, trimmed only once emitted to the system journal |
| chain entries | the last two checkpoints' worth (bounded) | about 0.25 MiB in all | the store's continuity checks |
| operation records and step journals | until compaction | about 600 B per operation more | recovery of a running operation |

The audit bucket, the chain and its checkpoints are written in key order,
so their pages are filled before they split (a store written by an earlier
build used twice the page bytes for them; its old pages go as the audit
window moves and the chain is pruned). Per lifecycle of that mix, the store
therefore grows by about 3.4 KB until the audit window is full (about
16,000 lifecycles at the default window), and by about 2 KB after: the
op_id tombstones, attempt marks and VM tombstone of each lifecycle, which
compaction never drops. At 1,000 lifecycles a day on one host that is
about 3.4 MB a day for the first two weeks or so, then about 2 MB a day:
the default threshold is reached after about four months. That is inherent:
an enrolment's op_id tombstones and attempt marks are kept for as long as
the enrolment is the store's, and one VM tombstone per deleted VM for as
long as the store exists. Under unbounded churn within one enrolment the
store reaches the threshold and then refuses new operations: fail-closed,
nothing is run that cannot be recorded. Re-keying the Host is the recovery
([Store pressure procedure](#store-pressure-procedure)): the new enrolment
starts with no tombstones, and once the manager confirms the predecessor's
freeze ([Freeze confirmation](#freeze-confirmation)), the store discards
the predecessor's records, tombstones, attempt marks and witness files. VM
tombstones stay.

#### Free space on the state filesystem

The size threshold above says nothing about the disk. A write that fails because
the state directory's filesystem is full quarantines the store for good (see
[Start-up order](#start-up-order)), so the agent stops taking new operations
before that.

At each admission of a new operation the agent measures the filesystem of its
state directory (`statfs`: the space an unprivileged user can still write, and
the free inodes). All of the store is there: the store file, the anchor log, the
markers, the quarantine file and the witness files, one inode for each once-only
step. Do not mount another filesystem inside the state directory's `witness/`.

| State | New operations |
|-------|----------------|
| less than 128 MiB or fewer than 16,384 inodes free | refused, until twice that much of what was short is free again |
| the free space cannot be measured | refused, until a measurement succeeds |
| otherwise | accepted |

- **The refusal.** `RESOURCE_EXHAUSTED` with the ErrorInfo reason
  `STATE_DISK_LOW` in the agent's `provider.virtrigaud.io` domain: definitely not
  performed, nothing written. A failed measurement has the same reason, another
  message and the metadata `cause=state_disk_not_measured`. When the store is also
  above its size threshold, the reason is `STORE_FULL`. A retire-if-unknown is
  answered `store_busy` and a placement delete `STORE_FULL`, as for a full store.
- **What is refused.** Every new operation, a Delete included, a placement delete
  and a retire-if-unknown. The host's VMs keep running as they are. An `op_id`
  the store knows is answered as ever.
- **What is still written.** The steps, witnesses and results of accepted
  operations, recovery, a re-enrolment's freeze and activation, confirmed
  discards, compaction, attestation, the clock floor and quarantine records.
- **What the manager does.** It treats the refusal as no decision and asks the
  host about the `op_id`. The host signs that it has no record of it. What
  follows depends on the [host ledger](operation-grants-manager.md):
  - with the ledger, the normal case for this agent, the manager asks the host to
    retire the operation. The host refuses that too while space is low
    (`store_busy`), and the manager asks again about every 15 seconds. Once space
    is free, the host retires the operation, the attempt closes `Retired`, and
    after the retry backoff a new attempt with a new `op_id` does the work;
  - without the ledger, or for an attempt the ledger does not retire, the manager
    sends the same `op_id` again until the host accepts it.

  Nothing has to be repeated by hand in either case.
- **What a VirtualMachine shows.** With the ledger, `Ready=False`, reason
  `OperationAnswerUnverified`, and a message with "the host refused its retirement
  (store_busy)". A VM that has been waiting for its deletion for two minutes shows
  `OperationStillExecuting` instead. Once the host has signed that it holds no record
  of the operation, and either the Host condition below shows that it refuses new
  operations or the host signed `store_busy`, that message says that the host had
  not taken the operation when it last answered, gives the cause and what to do about
  it, and warns against the two annotations below instead of offering them. For
  `store_busy` alone, which has other causes too, it names the Host's conditions to
  check. Once the host signs a record of the operation, or that its store is
  quarantined, the message no longer says so. The manager's log quotes the refusal of the operation.
- **Do not force-delete or orphan a VM in this state.** A refused Delete counts as
  sent, so `virtrigaud.io/force-delete=true` releases the VirtualMachine about 20
  minutes after that, and `virtrigaud.io/orphan-on-delete=true` at once. The host
  never took the Delete: the guest keeps running, nobody manages it, and its
  address claims stay `Orphaned`. The manager honours both annotations here as
  anywhere: only its message warns. Free space, and the Delete goes on by itself.
- **What the host's log says.** One line when the state changes, not one for each
  refusal: an error when space is low or cannot be measured (with the numbers,
  or the error), and a line when new operations are accepted again. The state is
  measured at start, when an operation asks, and for each heartbeat of a manager
  that asks for it. The agent does not remember across a restart that space was
  low: it then accepts again at the reserve itself, not at twice the reserve.
- **What to do.** Free space on that filesystem, or make it larger.
  **Neither a compaction nor a re-key gives disk space back**: the store file never
  shrinks, only the space inside it is used again. (A re-key does free inodes, once its
  discard has removed the predecessor's witness files.) A Delete through
  VirtRigaud cannot free the space either, because it is refused.

**What the Host shows.** From agent API version 13 the agent puts the same
measurement in its signed answer to each heartbeat, and the manager sets the Host
condition `AgentStateDiskPressure` from it. It is another measure than
`AgentStorePressure` (above), with another cure, so it is a condition of its own,
and both can be `True` at once:

| The agent reports | Condition | Meaning |
|-------|-----------|---------|
| `OK` | `False`, reason `StateDiskOK` | at least four times the reserve is free, in bytes and in inodes |
| `OK` | `True`, reason `StateDiskNearlyLow` | after a `True` only: less than five times the reserve is free (the manager's hysteresis, so that free space near four times the reserve does not flap) |
| `NEARLY_LOW` | `True`, reason `StateDiskNearlyLow` | less than four times the reserve is free (512 MiB or 65,536 inodes by default); new operations are still accepted |
| `LOW` | `True`, reason `StateDiskLow` | the agent refuses new operations, until twice the reserve is free |
| `NOT_MEASURED` by a ready agent that measures its store | `Unknown`, reason `StateDiskNotMeasured` | the measurement fails, and the agent refuses new operations until one succeeds; the agent's log names the error |
| `NOT_MEASURED` otherwise | `Unknown`, reason `StateDiskNotMeasured` | the agent accepts no operation for another reason: its store is quarantined or not ready yet, or it is a release build. The message tells the two apart |

The message gives the free space, the size and the reserve, in MiB and in inodes, and
what to do; it never names a path. A `Warning` event with the condition's reason
marks each rise in severity, and the start of a failing measurement. While the
measurement fails on and off, the manager repeats each of these events at most once
an hour; an event held back for that is told once the hour is over if the state still
lasts. The other rules are those of `AgentStorePressure`: a
heartbeat without a verified answer keeps a `True` and turns a `False` into
`Unknown`, reason `StateDiskStale`; an answer of an older agent leaves the
condition absent, or `Unknown`, reason `StateDiskNotReported`, once a report was
seen; and the condition is removed in the same cases. The gauges
`virtrigaud_host_agent_state_disk_*` and two alerts follow it
([Host state filesystem](clustered-observability.md#host-state-filesystem)).
Nothing is scheduled, refused or released by this condition: the refusal is the
agent's own.

```sh
# Hosts whose state filesystem is low, nearly low or not known.
kubectl get hosts -A -o json | jq -r '.items[] | .metadata as $m
  | .status.conditions[]? | select(.type == "AgentStateDiskPressure" and .status != "False")
  | "\($m.namespace)/\($m.name)\t\(.reason)\t\(.message)"'
```

**Upgrade order.** As for every upgrade: Providers, then agents, then the manager
([Host ledger attestation](#host-ledger-attestation)). A Provider of version 12 does not
route an agent of version 13. This report does not depend on the manager's place in the
order: an older agent answers a newer manager without it, and an agent of version 13
answers an older manager as before.

A filesystem without a fixed number of inodes (Btrfs reports 0) is judged by its
free space only. A user quota is not seen: do not set one on the agent's user.

This is a check, not a guarantee. Another program that writes to the same
filesystem can use up the rest at any time, and a write that then fails
quarantines the store as before. Give the state directory a filesystem of its
own. This is recommended, not required.

Do not put a storage pool on the state directory's filesystem. Guests write to
thin disks whenever they want, so one guest that fills its disk could take the
free space below the limit and block new operations, Deletes included, for every
VM on the host. The agent does not check this.

At start the agent logs a warning when
the filesystem is smaller than the store's size threshold plus twice the reserve
(512 MiB by default), or has fewer inodes than twice the reserve.

The limits are set with `--state-disk-reserve-bytes` and
`--state-disk-reserve-inodes` (development builds).

#### Store pressure procedure

The signals, earliest first: the alert `VirtRigaudHostAgentStoreFillsWithin14Days`
(the last day's growth reaches the threshold within 14 days), the Host condition
`AgentStorePressure=True/StoreNearlyFull` with its Warning event and the alert
`VirtRigaudHostAgentStoreNearlyFull` (three quarters of the threshold), then
`StoreFull` and `VirtRigaudHostAgentStoreFull`. The gauges
`virtrigaud_host_agent_store_live_bytes` and `virtrigaud_host_agent_store_threshold_bytes`
carry the sizes ([Host store capacity](clustered-observability.md#host-store-capacity)).
Act at the first of them; nothing on the host needs to stop. The gauges, and
so the alerts, go away while the host's heartbeats get no verified answer: a
`VirtRigaudHostAgentStoreFull` that resolves then does not mean the store has
room. The condition `AgentStorePressure` keeps its `True` until a verified
answer lifts it; check it before treating the store as recovered.

1. **Read what fills the store.** The agent's `store compacted` log line names the
   page bytes of each bucket (`bucketBytes`). Mostly `tombstones` and `attempts`:
   a re-key frees them. Mostly `vm_tombstones`: a re-key frees nothing of it; see
   the fresh-store recovery below. Mostly `ops`: operations that hold their VMs
   (an unknown outcome, a dirty failure in doubt) keep their records; resolve
   them first ([Fencing recovery requests](fencing-recovery-requests.md)), since a re-key only
   freezes them.
2. **Re-key the Host**
   ([Re-keying an enrolled Host](host-agent-enrolment.md#re-keying-an-enrolled-host)).
   The agent freezes the predecessor's open operations (retired when no step intent
   exists, otherwise outcome unknown, still holding their VMs), then activates the
   new enrolment. This works on a full store, including one with operations still
   open or of unknown outcome: only admission compares the store with its threshold,
   so the freeze's writes are always made (an open operation retired on a full store is covered by
   `TestRetention_PressureRefusalRekeyRecovery`, one with a step intent held as
   unknown by `TestReenrol_FreezeRetiresOrHolds`).
3. **Let the manager confirm the freeze** ([Freeze confirmation](#freeze-confirmation)).
   The agent then discards the predecessor's records in chunks of 2,048 (its next
   compactions finish the rest) and removes its witness directory. The live size
   falls by what the predecessor held (the store file keeps its size on the disk, see
   [Free space on the state filesystem](#free-space-on-the-state-filesystem)); `AgentStorePressure` returns to `False` below
   70% of the threshold.

What holds through it, tested at a reduced threshold with thousands of lifecycles
(`TestRetention_PressureRefusalRekeyRecovery`):

- While the store is above its threshold every new operation is refused
  `STORE_FULL`, definitely not performed, a Delete included; nothing runs on the
  host and its VMs keep running as they are. A re-delivery of a finished operation
  is still answered from its tombstone (and one with other identity fields refused
  `OP_ID_CONFLICT`). Compaction never brings a store filled by that evidence below the threshold.
- Do not force-delete or orphan a VM whose Delete is refused `STORE_FULL`: the
  refused Delete counts as sent, so a force-delete releases the VirtualMachine about
  20 minutes later although its guest keeps running, unmanaged, with its address
  claims `Orphaned`. Once the store has room, the Delete goes on by itself. See
  [Free space on the state filesystem](#free-space-on-the-state-filesystem).
- A crash at any step (between the freeze and the activation, after the first
  discard transaction, between discard chunks) resumes at the next start or call:
  every step is idempotent, and a confirmed discard is finished by the next
  compaction.
- Until the confirmation, the predecessor's op_ids are answered from its records.
  After it, each is refused `UNKNOWN_TO_AGENT`, never definitely not performed and
  never run again, and a grant of the predecessor is refused the same way. A Create
  of a placement whose Delete completed is still refused (its VM tombstone is kept).
- Guarantee given up, by design: the manager can no longer learn the outcome of a
  predecessor's operation from the host. It confirms the freeze only once it holds
  every such operation itself.

Everything else the clustered path keeps per operation or per VM, on the
host and in the cluster, and its bound, is listed in
[Retention and garbage collection](clustered-agent-provider-development.md#retention-and-garbage-collection).

**VM tombstones bound the store per host, not per enrolment.** A deleted VM
stays deleted across re-keys, so its tombstone is kept for as long as the
store exists. At about 215 B each, the default threshold holds roughly 1.2
million deleted VMs (more than three years at 1,000 a day), fewer while the current enrolment's own tombstones
share it. A store filled by VM tombstones stays full after a re-key. It is
recovered with a fresh store, as for a host whose disk was reinstalled:
once no VM is left on the host, the operation store is replaced by a fresh one
(`vrtg-agent store set-aside` does this only for a quarantined store) and the Host is re-keyed with a new key
([Re-keying an enrolled Host](host-agent-enrolment.md#re-keying-an-enrolled-host)).
The agent enrols a fresh store under the certificate it finds when it starts, so
a fresh store that is started with the old certificate belongs to the old
enrolment, and the manager then holds the host.
A fresh store has no record of the VMs a host runs, so it must not be used on
a host that still runs VMs.

**Crash hook.** A development build reads `VRTG_AGENT_DEV_CRASH_AT`, a
comma-separated sequence of crash points of the journal and the operation
store (for example `before-accept,after-store-commit`), and kills its own
process with SIGKILL when the last point is reached after the earlier ones;
`VRTG_AGENT_DEV_ANCHOR_ROTATE_BYTES` shrinks the anchor log's rotation size.
They exist for the crash-point tests (`test/conformance/clustered/agenttarget`);
a release build refuses to start with either set (start refusal `CrashHookInvalid`,
before any store is opened), and a development build refuses a point name it does not know,
so that a typo never arms nothing. When the last point of the sequence is reached, the agent
logs `DEVELOPMENT: exiting at an armed crash point` with the sequence, then kills itself.

The plain points are the journal's (`before-store-commit`, `after-store-commit`,
`after-anchor`, `mid-anchor-rotation`) and the operation store's (`before-accept`,
`after-intent`, `after-witness`, `after-effect`, `after-last-done`, `after-terminal`,
`mid-compaction`, `mid-reenrolment`, `mid-freeze`, `mid-discard`, `before-admin-quarantine`).

**Step-qualified points.** The three step points also exist for one named step of one
operation kind, written `<point>@<kind>/<step>` with the kind in lower case and dashes
(`delete`, `power-on`) and the step the executor plan's name:

| Point | Where the agent stops |
|---|---|
| `after-intent@<kind>/<step>` | The step's intent record is durable and anchored; the executor has not run it (and, for a once step, no witness exists yet). An irreversible step that may have started is never run again: recovery decides by inspecting its goal, and ends the operation `OutcomeUnknown` (`goal_not_observed`) when the goal is not observed. |
| `after-witness@<kind>/<step>` | A once step's witness is durable; the executor has not run it. Recovery cannot prove the effect did not happen, so it never runs the step again and ends the operation `OutcomeUnknown` (`witness_no_effect`). |
| `after-effect@<kind>/<step>` | The executor returned; the step's `done` record is not written. Recovery completes the step without running it again, or inspects it. |

An admitted Delete on the Cloud Hypervisor executor runs the steps `stop`, `kill` (irreversible),
`storage-delete` (irreversible) and `forget`, so for example
`VRTG_AGENT_DEV_CRASH_AT=after-effect@delete/storage-delete` kills the agent after the
VM's storage is gone and before the step is recorded done, and
`after-intent@delete/kill` after the kill step's intent is durable and before the VM is
killed. A sequence combines points, for example `before-accept,after-effect@delete/forget`
(the `n`-th hit is not selectable: a point fires the first time it is reached after the
earlier points of the sequence). The qualified point is reached right after its plain point,
so a sequence naming only the plain point is unaffected. A qualifier that names no step the
operation runs never fires. The agent's own unit tests are in
`internal/agent/opstore/stepcrash_test.go` and
`internal/agent/daemon/devhooks_dev_internal_test.go`.

### Recovering a quarantined host

> **Run twice as a whole, each time on one nested host.** That host was in fencing
> mode, with real VMs, one storage pool and a manager. Both runs started from a full
> state filesystem and ended with a new VM on the fresh store. Not run: physical hardware,
> identity mode, several pools, a host answer key, `--accept-unreadable-store` and a
> replaced disk. Automated tests cover `vrtg-agent store set-aside`, the refusals
> around it and the start of a fresh store under the new enrolment.

A quarantined host has one supported way back: stop every VM on it, set its
operation store aside, and start a fresh store under a new enrolment. The
quarantine is never lifted in place, and the old store is archived, never
deleted.

**What is lost and what stays**

| | |
|---|---|
| Running VMs | Must stop. The fresh store does not know them and cannot take them over. |
| Disks | Lost for VirtRigaud. The last step moves everything in the storage pool to its trash, which is emptied later. Copy what you need first (step 4). |
| IP and MAC addresses of the VMs | Stay reserved. Their claims become `Orphaned`, and only a signed `DELETED` from the host releases them. A quarantined host cannot sign it, and the fresh store answers `NO_RECORD` ([limitations](network-address-claims.md#known-limitations)). |
| Operations in flight | Their outcome cannot be learned from the host any more. They are never sent again. |
| The old store | Kept whole in the archive on the host. It uses as much space as before. |
| The Host object, `host-id`, `pki/` | Kept. The host gets a new key and a new enrolment. |

**What to back up first:** the data inside the guests, and any disk image you want
to keep. Keep the archive afterwards: it is the only record of what ran on the
host. Do not back up the host key.

**Steps**

`<ns>` and `<host>` are the Host's namespace and name.

1. **Remove the cause, then check whether the store is really quarantined.** For a
   full disk, free some space, but never delete anything in the state directory.
   Restart the agent (`systemctl restart vrtg-agent`) and look at
   `systemctl status vrtg-agent`. In most cases the quarantine is still there, also
   after a full disk. It is gone only if nothing of it could be recorded. The store
   has then passed every check and is sound: **if the agent becomes `READY`, stop
   here, nothing else is needed.** If it shows `AGENT_STATE_QUARANTINED`, go on. Never
   remove the `quarantine` file by hand. If the agent does not start and logs
   `StoreUnreadable`, the disk fails to read the store: see
   [Damaged pages](#damaged-pages) first.

   The Host does not show the disk any more: once the host is quarantined,
   `AgentStateDiskPressure` is `Unknown`, also when a full disk was the cause. Look for
   an earlier `StateDiskLow` event of the Host, and at `df` and `df -i` on the host. A VM
   may be shown as `Failed` with an unknown power state while its guest still runs; its
   Ready message then names the quarantine.
2. **Cordon the Host, move the workloads and back up the data.**

   ```sh
   kubectl -n <ns> patch hosts.infra.virtrigaud.io <host> --type merge -p '{"spec":{"schedulable":false}}'
   ```

   Move the workloads at the application level: a VM of this host cannot be
   deleted, stopped or moved by VirtRigaud any more. The VMs keep running and stay
   on the network until step 3. After a restart of the agent nothing repairs
   their network interfaces.
3. **Stop every VM: reboot the host.** `vrtg-vm-shutdown.service` presses each
   guest's power button and does not need the operation store, but it needs its
   drop-in ([Cloud Hypervisor executor](#cloud-hypervisor-executor-development-builds)).
   Shutting the guests down from inside first is safer. After the reboot nothing
   starts the VMs again. With a persistent journal, `journalctl -b -1 -u
   vrtg-vm-shutdown` then shows `every VM stopped for the host shutdown`, or an error if
   guests may have been killed. The line does not prove that every guest shut down cleanly:
   one that ignored the power button is switched off. Check the disks you copy in step 4.
4. **Copy the disks you need out of the storage pool.** Step 9 discards them. Use a
   plain `cp`, which does not keep the access entries of the old VMs' users: a new VM
   may get the same user id. A VM's root disk is
   `<pool>/vms/<vm-uid>/<binding>/disk.raw`. The UIDs are gone after step 5, so note
   them now. The VMs of a host can be in several namespaces:

   ```sh
   kubectl get virtualmachines.infra.virtrigaud.io -A -o custom-columns=NAMESPACE:.metadata.namespace,NAME:.metadata.name,UID:.metadata.uid,HOST:.status.placement.host,PENDING:.status.placement.pendingHost
   ```

   Only the rows that name this host, under `HOST` or `PENDING`, are its VMs.
5. **Delete the VirtualMachine objects of this host, before the re-key.** Note
   their addresses first: they stay reserved. Set
   `virtrigaud.io/force-delete=true` on each and delete it, with `--wait=false`:
   `kubectl delete` otherwise waits until the object is gone. While the restarted
   agent still signs that it is quarantined, a Create or a Delete in flight is
   released at once; other cases wait about 20 minutes, and in host-scoped fencing
   a power operation may need `virtrigaud.io/orphan-on-delete=true`
   ([details](operation-grants-manager.md#a-host-whose-operation-store-was-lost)).
   Once the agent is stopped in step 6, the host signs nothing until it has its
   new enrolment, and these waits get longer.
6. **Re-key the Host with a new key.**
   1. Open the re-key window while the agent still runs:
      `vrtg -n <ns> host rekey --host <host>`. For a Host in fencing mode, file an
      approved `reenrol` request instead
      ([Host actions](fencing-recovery-requests.md#host-actions)). That request is
      carried out only at a signed answer of the host, so it never completes if the
      agent is stopped first. The window stays open for one hour.
      A host that signs no answer at all (the agent does not start, or reads nothing
      from the store: [Damaged pages](#damaged-pages)) cannot complete it either: open
      the window with `vrtg host rekey`, which works in both modes. Such a host counts
      as silent, so step 5 takes longer.

      **Wait until the Host shows `status.agent.pendingEnrolmentID` before you stop the
      agent.** Then make a hand-off directory for the files of this re-key. Do not use
      the state directory, and use one that a reboot keeps: a directory in `/run` is gone
      after a reboot, and the Host stops publishing the request URIs once the re-key is
      complete. As root on the host:
      `install -d -m 0755 -o root -g root /var/lib/vrtg-enrol`. This prints the request
      URIs, one per line; save them there as `request-uris`:

      ```sh
      kubectl -n <ns> get hosts.infra.virtrigaud.io <host> \
          -o jsonpath='{range .status.agent.requestURIs[*]}{@}{"\n"}{end}'
      ```
   2. Stop the agent: `systemctl stop vrtg-agent`. Do not start it before step 8.
      If the host reboots meanwhile, stop it again. `systemctl is-active vrtg-agent`
      must not say `active` or `activating`: an agent that still waits for the signer
      holds no lock on the state directory, so step 7 cannot see it.
   3. Make the new key and the request, restart the signer and have the
      certificate issued, up to `--certificate-out`, as in steps 2 to 4 of
      [Enrolment](#enrolment) and in
      [Re-keying an enrolled Host](host-agent-enrolment.md#re-keying-an-enrolled-host).
      The old `host.key` must be removed first. A host with a
      [host answer key](#host-answer-signer-development-builds) must bind one again.
   4. Put the request, the certificate and the request URIs in the hand-off
      directory, as `host.csr`, `host-cert.pem` and `request-uris`. Make the certificate
      readable for the agent's user:
      `chmod 0644 /var/lib/vrtg-enrol/host-cert.pem` (`vrtg host enroll` writes it with
      mode `0600`; it is not secret). **Do not install the certificate yet:**
      `enroll install` refuses it on a quarantined store.

      If the files are lost, make them again. Fetch the certificate with the same
      `vrtg host enroll --request <CertificateRequest> --certificate-out <file>` as
      before, and copy it into the directory. The URIs are in the certificate, and the
      same key signs the request again, as root:

      ```sh
      chmod 0644 /var/lib/vrtg-enrol/host-cert.pem
      openssl x509 -in /var/lib/vrtg-enrol/host-cert.pem -noout -ext subjectAltName |
          grep -o 'spiffe://[^, ]*' > /var/lib/vrtg-enrol/request-uris
      sudo -u virtrigaud-signer /usr/lib/virtrigaud/vrtg-agent enroll csr \
          --uris-file /var/lib/vrtg-enrol/request-uris --out - > /var/lib/vrtg-enrol/host.csr
      ```

      On a host with a [host answer key](#host-answer-signer-development-builds) the
      certificate also names that key. After the last command, remove the line with
      `/record/answerkey/` from `request-uris`: it is not one of the Host's request URIs, and
      steps 7 and 8 refuse it. This variant has not been run.
7. **Set the old store aside,** as the agent's user, first as a dry run:

   ```sh
   sudo -u virtrigaud-agent /usr/lib/virtrigaud/vrtg-agent store set-aside --dry-run \
       --csr /var/lib/vrtg-enrol/host.csr --certificate /var/lib/vrtg-enrol/host-cert.pem \
       --uris-file /var/lib/vrtg-enrol/request-uris
   ```

   For a store without a quarantine record that the disk still fails to read
   (`StoreUnreadable`), add `--accept-unreadable-store`. It is not needed for a
   quarantined store, and changes nothing for a store that can be read.

   It prints every check, and what would move where. Read the notes too. Run it again
   without `--dry-run`. It prints the archive directory and what to do next.
8. **Install the new certificate and start the agent.**

   ```sh
   sudo -u virtrigaud-agent /usr/lib/virtrigaud/vrtg-agent enroll install --replace \
       --csr /var/lib/vrtg-enrol/host.csr --certificate /var/lib/vrtg-enrol/host-cert.pem \
       --uris-file /var/lib/vrtg-enrol/request-uris
   systemctl start vrtg-agent
   ```

   With the old certificate the agent refuses to start (`IdentityInvalid`: it does
   not certify the new host key). With the new one it refuses (`StoreSetAside`) while the
   set-aside of step 7 is not finished. If it
   was started too often meanwhile, `systemctl reset-failed vrtg-agent` first.
   If the agent runs with `--dev-enrolment-file`, remove that flag first: the file is
   for the old enrolment, and the fresh store would not enrol.
9. **Give the storage pools to the fresh store.** This discards everything on them.
   For each pool, as root:

   ```sh
   /usr/lib/virtrigaud/vrtg-agent pool adopt --name <pool> --purge
   ```

   Run it again if it reports skipped bindings ([Storage pools](#storage-pools-development-builds)).
10. **Clear the user ids of the old VMs,** as root, while the Host is still cordoned.
    The `vmm` host helper still binds each old VM to its user id, in
    `/var/lib/virtrigaud-helper-vmm/vm-uids.json`, and nothing in VirtRigaud releases
    these bindings: only the agent that lost its store could. Each one uses up one of
    the host's `vmLeaves.maxVMLeaves` for good, so a host that was full takes no new
    VM, and a new VM that draws a bound user id is refused at every try.

    **Do this only when all of the following hold.** A file of an old VM that is left
    would be open to a new VM that gets its user id.

    - Every pool this host ever used is adopted (step 9) without skipped bindings.
    - Their trash is empty. The agent empties it once an hour, so this can take about an
      hour. For each pool, this must
      print nothing:
      `find <pool>/vms <pool>/staging <pool>/trash <pool>/snaps -mindepth 1 -print -quit`
    - No VM was placed on the host since step 3, and none runs:
      `cat /sys/fs/cgroup/vrtg.slice/vrtg-vms.scope/vms/cgroup.events` says
      `populated 0`.

    Then stop the agent and the helper with its socket, move the file aside (do not
    delete it), and start them again:

    ```sh
    systemctl stop vrtg-agent vrtg-helper-vmm.socket vrtg-helper-vmm.service
    mv -n /var/lib/virtrigaud-helper-vmm/vm-uids.json \
        /var/lib/virtrigaud-helper-vmm/vm-uids.json.$(date -u +%Y%m%dT%H%M%SZ)
    systemctl start vrtg-helper-vmm.socket vrtg-agent
    ```

    Never do this on a host that has VMs: it would let two VMs share a user id. If one
    of the conditions cannot be met, leave the file: the host then takes fewer VMs.
11. **Check, then uncordon.** On the Host: `status.agent.enrolmentID` is the new
    enrolment, `status.agentLedger.storeIDPrefix` has changed, `AgentLedgerHeld` is
    `False` and `StorageReady` is `True`. On the host, `vm-uids.json` is not there, or
    `jq '.bindings | length'` of it prints `0`. If it prints more, the host has that
    many places less for VMs (step 10). Then set `spec.schedulable` to `true`.

A VirtualMachine object that you did not delete in step 5 reports that its VM is
missing on the host; the VM is not created again. Revoking the Host
(`spec.revoked`) is no shortcut: a revocation cannot be cleared, and it does not
stop the VMs.

#### What `store set-aside` does

It moves every entry of the state directory, except `host-id`, `pki/`, the lock
file, `lost+found` and its own two entries, into
`set-aside-stores/<time>-<store id>/` in the same directory. That is the store, its
witness files and the executor's records. Each entry is moved by a rename, so
nothing is copied, owners and modes stay, and a symbolic link moves as a link. It
deletes nothing and never writes into an existing archive. The archive is inside the
state directory because only that place is always on the same file system,
persistent, and private to the agent's user.

It refuses, and changes nothing, when:

- an agent holds the state directory;
- the store has no quarantine record (or there is no store). It is not for a store
  that is only full. The one exception is a store that the disk fails to read at that
  moment, and only with `--accept-unreadable-store`. The command does not need to read
  it to move it. A store it cannot read proves nothing, so `store.marker` and
  `pki/start-epoch` are both needed;
- a process lives in the VM scope, other than the scope's anchor, or the scope
  cannot be read. It looks twice, the second time just before the move. A scope that does not exist holds no process: that is the normal
  case after a reboot, since a quarantined agent does not create it;
- `enroll install` would refuse the certificate, or its enrolment is one this host
  had before, or its start epoch is not later than every one before. It reads those
  from the old store, its marker, `pki/start-epoch` and the installed certificate;
- nothing on the host says which enrolments it had
  ([below](#when-nothing-proves-the-hosts-enrolments));
- it does not run as the agent's user, or the host fails the agent's checks of the
  state directory;
- an entry cannot be moved by a rename (a mount point, another file system, another
  owner), or less than 1 MiB is free.

**Interrupted, or the disk is full.** Before it moves anything it writes
`store-set-aside.json` in the state directory, and it syncs after each rename. If it
stops half way, nothing is lost: every entry is either in the state directory or in
the archive. The agent then refuses to start (`StoreSetAside`) until you run the
command again and it reports success; it goes on with the same archive. If the disk
is full, first free some space outside the state directory. Do not move the rest by
hand.

`store-set-aside.json` stays afterwards. The agent checks it at every start and refuses
a certificate that is not later than the old store, so an old certificate put back by
mistake cannot start the fresh store. Do not remove it. An agent from before this
check does not know the file: do not roll the agent back during the recovery.

#### When the disk must be replaced

The archive and the fresh store lie on the same disk. A disk with one unreadable block
often gets more: plan to replace it. The best time is in step 6, once the agent is
stopped and **before** you make the new key (step 6.3): `/var/lib/virtrigaud-signer`,
with the host key, is usually on the same disk. If the new key was made already, it is
lost with the disk: do step 6 again for a new key and certificate, and open the window
with `vrtg host rekey`, since the host signs nothing now.

1. Copy what can still be read of `/var/lib/virtrigaud-agent` to other storage, owners
   and modes included, and keep the old disk or an image of it. It is the evidence.
2. On the new disk, provision the state directory as for a new host
   ([Host layout](#host-layout)): `host-id`, and `pki/` empty. Copy `pki/start-epoch`
   and, if there is one, `store-set-aside.json` back. Do not copy the old certificate,
   the old store or parts of it.
3. Skip step 7. Install the re-key's certificate (step 8) before the agent's first
   start. Without the old store nothing on the host refuses an older certificate, except
   `pki/start-epoch`: check that the certificate is the one from this re-key. A fresh
   store under the old enrolment is held by the manager (`ledger_store_mismatch`).
4. `/var/lib/virtrigaud-helper-vmm/vm-uids.json` is usually gone with the disk too, so
   step 10 has nothing left to move. **Its conditions still hold:** a storage pool on
   another disk survived, with files that are open to the old VMs' user ids, and a new VM
   may get one of these. Do not uncordon the Host before every pool is adopted and its
   trash is empty.

If the state directory was already set aside, copy it whole to the new disk instead,
archives included, with the agent stopped. This has not been tried on a real disk.

#### When nothing proves the host's enrolments

A fresh store must never start under an enrolment the old store had. The files on the
host say which ones it had only when the old store passes every check the agent makes
when it opens it (the marker, the chain, the anchor log and each record), apart from
its quarantine, and when the pages of its file are whole. A store lost to a failed write (`io_error`) normally passes. For a store
that does not pass, the command needs both of these, and refuses otherwise:

- the store's marker (`store.marker`), which names the last enrolment;
- `pki/start-epoch`, which holds the last start epoch. The agent writes it before the
  store starts an epoch, and refuses the enrolment when it cannot, so it is never
  behind the store.

A store that names no enrolment proves nothing either.

**A restored copy looks sound.** When the whole state directory was put back from an
older copy, all its files agree, and none of them knows an enrolment made after the
copy. Only the manager can tell, and the quarantine then has a reason such as
`rolled_back`, `inconsistent_store` or `ledger_ahead`. For these reasons the command
prints a note: go on only with a certificate from a re-key made **after** the
quarantine, as in step 6. The manager draws every new enrolment after all earlier ones.

If the command says *it cannot be shown that the new certificate is later*, look first
whether one of the two files is there but cannot be read (it must belong to the agent's
user, mode `0600`), and correct that. Never write, edit or copy in either of them by
hand: that would switch the check off. Another re-key does not help, because no
certificate can show what the old store had.

What is left is to give up the host's identity and treat the machine as a replaced one.
This has not been tried as a whole:

1. Do steps 1 to 5 above, then stop the agent.
2. Revoke the old Host (`spec.revoked: true`), which cannot be undone.
3. As root, move the whole directory `/var/lib/virtrigaud-agent` to another name on
   persistent storage and keep it. It is the evidence now. Do not start the agent on it
   again. If the directory is a mount of its own, `mv` fails (`Device or resource
   busy`). Then unmount it and, for a volume, mount that volume somewhere else and a
   new, empty persistent volume in its place. For a bind mount, rename the source
   directory, make a new empty one under the old name and mount it again. Change
   `/etc/fstab` or the mount unit to match.
   A new ext4 volume has a `lost+found` directory that belongs to root, and the setup
   unit then refuses the state directory: remove it first (`rmdir`), or use a
   subdirectory of the volume.
   Then run `systemctl restart vrtg-agent-setup.service`: it creates the state directory
   and its `pki/` again, with the right owner and mode. This also restarts the signers
   and host helpers that are running, because they require that unit.
4. Provision the machine as a new host: a new Host object **with another name** and a
   new `spec.identity`, a new `host-id`, a new host key and a first enrolment
   ([Enrolment](#enrolment)). With another name no old certificate fits the new
   `host-id`.
5. Adopt each pool, as root ([Storage pools](#storage-pools-development-builds)):

   ```sh
   /usr/lib/virtrigaud/vrtg-agent pool adopt --name <pool> --purge \
       --take-over-from-host <old host> --confirm-host-down
   ```

   Then go on with step 10 above.

#### When the record cannot be used

`the record of a store set-aside cannot be used` means that `store-set-aside.json` is
there but cannot be read or understood. The agent does not start and the command
refuses, because the record may say that the move is not finished. Do not delete it.
With the agent stopped:

1. If the message says that the agent does not understand it, a newer agent wrote it:
   use that agent.
2. Check that it is a regular file of the agent's user with mode `0600`, and correct
   that.
3. If its content is damaged, put a copy in its place. Next to each archive,
   `set-aside-stores/<archive>.json` is a copy of the record. Take the newest one:

   ```sh
   cd /var/lib/virtrigaud-agent
   sudo -u virtrigaud-agent mv -n store-set-aside.json store-set-aside.json.damaged
   sudo -u virtrigaud-agent install -m 0600 set-aside-stores/<archive>.json store-set-aside.json
   ```

   If the newest archive directory has no copy, it is empty: nothing had moved yet.
   Use the newest copy there is, or, if there is none at all, go on without the file.
4. Run `store set-aside` again, as in step 7, before you start the agent. It finishes
   the move, or says that there is nothing left to do.

### Long-history tests of the store

Two tests in `internal/agent/opstore` run the store through histories that its unit tests do not.

- **Reference model** (`model_test.go`): a randomised schedule runs against the store and a small
  model of the operation state machine, and compares them after every event, with a crash armed at
  every crash point listed above, including the middle of a compaction, of a confirmed discard
  and of an anchor rotation (each seed also draws a small anchor rotation size, discard chunk and
  compaction batch). A history has 14 events unless `VIRTRIGAUD_MODEL_EVENTS` says otherwise;
  `VIRTRIGAUD_MODEL_RUNS` sets the number of seeds and `VIRTRIGAUD_MODEL_SEED` runs one.
  For a crash in the middle of a discard the model takes the store's word on whether the point was
  reached, since it does not count the records a discard removes.
- **Ageing test** (`ageing_test.go`, `ageing_run_test.go`): one store ages through simulated days
  of lifecycles, operations left accepted, failed dirty or in doubt, compaction and audit trim
  with a crash armed inside them, restarts, clock floor commits and re-keys confirmed at once,
  late, twice and after the next re-key. Three fixed seeds run in identity mode with the ledger
  gate, in fencing mode with the gate, and in identity mode without it. The runs include a day on
  which the store is full; the gate runs also include days without a ledger mark and
  `RetireIfUnknown`. An oracle kept outside the store and the executor records what it issued and
  checks, at every re-key and at the end, that every operation of a held enrolment is answered
  with the same result, every discarded one is `UNKNOWN_TO_AGENT` and never definitely not
  performed, a changed identity is a conflict, old attempts and deleted placements are refused, no
  once or irreversible step ran more than once, the witness files are there, scrub and chain
  verify, and the audit, chain, enrolment and discard-marker buckets stay constant while the live
  size stays within a linear bound of the counts that may grow. The run fails if an event it meant
  to produce (each crash point, each re-key style, the full store, a retirement) did not happen. A
  failure names the seed and the simulated day.
- **Write faults in maintenance** (`maintenance_fault_test.go`, `maintenance_fault_linux_test.go`,
  `journal/commit_linux_test.go`): every maintenance operation of the store (accept, step, terminal
  commit, witness creation, compaction, audit trim, audit cursor, re-enrolment freeze, activation,
  discard, witness removal, clock floor, checkpoint, enrolment) is run against every target (the
  store file, the anchor log's append and rotation, the store marker, a witness file, the
  quarantine file itself) and every fault (ENOSPC, EIO and a short write on a write; EIO on fsync;
  ENOSPC on creating a file; EIO on removing one). The in-memory file system fails one call (a
  fault that goes away) or stays full from that call on (a volume that stays full until the test
  gives the space back), then the store restarts as after a power cut and as after a process
  restart that keeps the kernel's cache, and an oracle kept outside the store compares what it
  finds. Real errnos run too, without a privilege and without filling a file system: an open
  descriptor of the store file or the anchor log is replaced by `/dev/full`, and a child process
  lowers `RLIMIT_FSIZE` so that an append is cut short. The volume that stays full is run
  with the free space measured as enough and as none, and `TestMaintenanceBelowReserve` runs every
  operation with too few and with no bytes or inodes free and with a failed measurement: only the acceptance of a
  new operation is refused, without one file call. The cells that cannot exist are listed in
  the test with their reasons, and the test fails when a cell is neither run nor listed, when a
  listed operation stops writing to a target, or when an injected fault never fires. Asserted: a
  failed write or fsync inside a commit, a rotation, a marker write or a witness creation
  quarantines the store with `io_error` and the call returns the loss; no read is served through
  the store after it; every acknowledged commit and operation is still there and at most one
  commit that was not acknowledged is; no once step runs twice; no operation whose step ran is
  answered as definitely not performed; a quarantine with a record on the disk survives every
  restart, and the open writes a missing record again. Where a single fault never leaves a store
  without a quarantine record, a volume that stays full can: when neither the quarantine file
  nor the anchor record could be written, the store opens again without a quarantine and
  carries on, and the oracle then also checks that it is sound, finishes what it holds and
  survives another restart. Left open: which commit of the failed call is present, the text of an
  error, the lost reason after a restart when a quarantine record was torn, and whether a failed
  witness removal quarantines (it fails the call today).

The default run is 24 simulated days per seed (also with `-short`, since fewer days do not reach every event; `VIRTRIGAUD_AGEING_DAYS`,
`VIRTRIGAUD_AGEING_SEED` and `VIRTRIGAUD_AGEING_LIFECYCLES` change it). `make test-agent-ageing`
runs 360 days on each seed, then the model with 1,000 events per history.

### Stores of earlier releases

`internal/agent/opstore/testdata/release-stores` holds small operation stores
that the code of a released agent wrote, with made-up content. The tests
`TestReleaseStore_*` open copies of them with the current code and check that:

- the records, the operations and the store's position read as they did in
  that release, and its audit events are replayed;
- steps that were running at a power cut are resolved as that release would
  have, and no once or irreversible step runs again;
- what the release recorded still refuses new operations: on a deleted VM, on
  one whose last outcome is unknown, with a used attempt number, or minted
  before the enrolment;
- a store without the newer records gets them and keeps the ones it had;
- a quarantined store stays quarantined for the same reason;
- the current code, opened without the newer kinds of record, refuses a store
  that has them and does not change it.

The host's side of the operations is simulated. The tests do not cover an
agent package upgrade on a host, or going back to an older agent.

After a release, add its stores as the `README.md` in that directory says.
Never change the stores of an earlier release to make a test pass.

### Storage records (development builds)

The store has a second set of records for local storage: pools, the image
cache, the disk bindings of VMs, and the storage operations that change them.
They are ordinary client records of the same store (same file, same record
trailers, same chain), in buckets of their own. The library for them is
`internal/agent/storage`; pool records are written by the pool package (see
[Storage pools](#storage-pools-development-builds)), cache entries and the
cache's internal operations by the image cache (see
[Image cache](#image-cache-development-builds)), no executor writes any of
them yet, and a release build neither opens the buckets nor changes its schema.

| Bucket | Key | Holds | Kept |
|--------|-----|-------|------|
| `stor_pools` | length-prefixed pool name | One record per registered pool, with its identity facts, probes, latched fault, last marker and the **epoch high-water mark**. | Always. The high-water mark is a field of the record, never derived from other records, and a write that would lower it is refused. |
| `stor_ops` | enrolment id, operation id, 2-byte sub-key | The sub-journal of one step of an operation: kind, pool, VM, binding, sub-step (`intent`, `staged`, `publishing`, `published`, `trashed`, `done`, `not_performed`, `hold`), staged file identities, hold reason. Sub-keys from `0x4000` up are reserved for a later compensation of the step with the low bits as its number; they never overwrite the step's own record. | Until compaction (below). |
| `stor_internal` | 16-byte agent-generated id | Operations the agent starts itself (cache publish, eviction, trash collection). They live apart from `stor_ops` so that no enrolment id, not even the all-zero one, can alias them. | Until they are done or not performed and no entry on a pool carries their id. |
| `stor_bindings` | VM uid and binding id (the key of a VM tombstone) | One record per placement with files on a pool: pool, creating operation, file identities, state (`live`, `deleting`, `held`), and the operation that holds it, if any. | Removed only in the transaction that ends a fenced delete, which refuses unless the storage tombstone of the same key exists. |
| `stor_tombstones` | the same key | Written at a delete's intent, before anything is destroyed, so that a late create of the binding is refused. | Until the operation store's VM tombstone of the same key exists, no binding record remains and the delete operation is done. |
| `stor_cache` | pool, 32-byte digest, format | One record per image cache entry (`publishing`, `published`, `evicting`). | Removed only by eviction. |

No record holds request bytes, user data, a URL or a credential. A cache
publish records the SHA-256 of its source URL, never the URL.

**Schema.** The records are schema 3. A store opened with the storage options
(`storage.JournalOptions`) records `min_reader_version` 3, a fresh store at
once and an older one by a migration that runs after continuity is
established, so an agent without the storage records (a release agent, or a
development agent of an earlier build) refuses the store with the usual
"needs a newer agent" start refusal instead of answering for disks it does not
know. The schema numbers are listed in one table (`journal.Schemas`), each
feature taking the next free one.

**Bucket fence.** The schema numbers are linear, and the fence they give
depends on every writer raising `min_reader_version`: a store already at a
higher schema (another feature took the next number first) skips the storage
migration, and an agent that reads that higher schema but has no storage
records would open it. So `journal.Open`, in every build, also refuses a store
that holds any bucket named `stor_*` unless the opener registered it in its
buckets, whatever the schema numbers say (the error wraps `ErrSchemaTooNew`).
The buckets are the evidence of the feature that no migration can hide. In
every build the agent also refuses, at start, a store that holds a pool,
binding or storage operation record when its executor does not keep storage
records (no executor does yet), reason `ExecutorChanged`.

**Executor identity.** A development build records the executor name and plan
version in the store once recovery is about to run, and checks them at every
start. The identity is recorded only for a run whose check passed: a check that
cannot read the store refuses the start (`ExecutorUnverified`), and a
quarantined store records nothing. The check runs when the store opens, before
continuity: a store restored from a backup shows older records, but continuity
then quarantines it before any operation runs. Another executor is refused (`ExecutorChanged`) while the store holds
any pool, binding or storage operation record, or while an operation is not
terminal: the other executor would resolve a storage step by its own
inspection, find nothing, and report a definite failure while disks exist. The
same executor with another plan version is refused only while an operation is
not terminal. A store that remembers no executor accepts any, unless it
already holds storage records.

**Discard of a retired enrolment.** Before the store discards a frozen
enrolment's records (see [Freeze confirmation](#freeze-confirmation)), the
discard hook folds each held or unfinished storage operation of the enrolment
into the record of its binding, creating a `held` binding record when the
create was held before it published, and removes the enrolment's finished
storage operations. A hold therefore survives the discard and is never
answered as "definitely not performed". A binding that already carries a hold
keeps a later one beside it (`extra_holds`); none is dropped. A finished
operation that a staging, trash or cache-tmp entry still references is kept, as
compaction keeps it, and goes at a later pass. A malformed record (a VM
identifier or key that fits no layout) is left in place and reported, and does
not stop the pass. The hook runs only when the discard itself would start
(no freeze in progress, the enrolment not already being discarded, the enrolment
frozen, another active), so a refused confirmation changes nothing. An error from the hook postpones the
discard: the confirmation fails and may be retried. Storage compaction repeats
the same pass for every retired enrolment until nothing of it remains.

**Compaction.** After the operation store's own compaction, storage compaction
drops:

- a storage operation that is `done` or `not_performed`, when its owning
  operation has an op_id tombstone (or its enrolment is retired), when a
  finished create or delete is reflected by its binding record or storage
  tombstone, and when no staging, trash or cache-tmp entry still carries its
  id. It never drops a `hold`, nor an operation whose owning operation is
  `OutcomeUnknown` or `FailedDirty` in a live enrolment;
- an agent-internal operation that is done or not performed and not
  referenced by a pool entry;
- a storage tombstone, once its VM tombstone exists (see the table).

It never drops a pool, a binding or a cache entry. Each decision is made again
inside the transaction that acts on it. A development build runs it right
after each compaction of the operation store (see [Store size](#store-size)).

**For code that commits storage records.** `opstore.OpRunnableTx` answers, in
the caller's own transaction, whether an operation is `Executing` in the
current enrolment, which is neither frozen nor retired; a step uses it in the
transaction that commits a publish, and refuses (definitely not performed)
when it says no. The storage package reads operation-store records only
through such helpers and never calls an `opstore.Store` method: recovery holds
the store's lock while it asks the executor.

### Storage pools (development builds)

A **pool** is the root of a mounted XFS or ext4 filesystem that will hold the
image cache and the per-VM disk bindings. Pools are handled by
`internal/agent/storage/pool`, part of the development build only (a release
binary links neither it nor `internal/agent/storage/fsx`), and Linux-only.
With `--executor fakestorage` or `--executor cloudhypervisor`
([`agentStorage.start`](../internal/agent/daemon/storage_dev.go)) the agent
starts the pool manager and its administration socket, by default
`/run/virtrigaud-agent/admin.sock` (the storage configuration's `adminSocket`
changes it). If the socket cannot be bound the agent logs `the pool
administration socket is not available` and keeps running, and then
`vrtg-agent pool` cannot reach it. The unit it runs in needs a runtime
directory for the socket (see
[the agent's unit for this executor](#cloud-hypervisor-executor-development-builds)).
With any other executor no pool manager runs. A pool is still registered by
hand with `vrtg-agent pool register` (below), as root, with the agent's full
path `/usr/lib/virtrigaud/vrtg-agent`, which is not on `PATH`.

**Path resolution.** Every path under a pool, and under the agent's state
directory, is resolved relative to an open directory descriptor with
`openat2` and the `RESOLVE_BENEATH`, `RESOLVE_NO_SYMLINKS`,
`RESOLVE_NO_MAGICLINKS` and `RESOLVE_NO_XDEV` restrictions
(`internal/agent/storage/fsx`). The packaged unit sets
`RestrictSUIDSGID=yes`, and systemd implements that with a seccomp filter
that cannot read the mode inside `openat2`'s argument struct, so it answers
`ENOSYS` to every `openat2`. When, and only when, `openat2` answers `ENOSYS`,
`fsx` resolves the same path with an equivalent walk from the same directory
descriptor, remembered per root. It refuses, before any system call,
absolute paths, `..`, empty components (a double or trailing slash) and NUL
bytes. (The helpers' `openat2` calls use the same walk through
`fsx.NewOpenat2`, a drop-in for `unix.Openat2` that is the kernel call until
it answers `ENOSYS`; a resolve set the walk cannot enforce, such as
`RESOLVE_IN_ROOT`, is refused, not weakened.) It then opens each intermediate component with `openat` (`O_PATH`,
`O_DIRECTORY`, `O_NOFOLLOW`) and checks the new descriptor with `statx`: a
symbolic link is `ELOOP`, anything but a directory `ENOTDIR`, and a mount id
other than the start directory's is `EXDEV`. The final component is opened
with the caller's flags plus `O_NOFOLLOW`, so `O_CREAT|O_EXCL` behaves as
with `openat2`, and its mount id is checked after the open. `openat2` with
`RESOLVE_BENEATH` ends with a check that the result is still beneath the
start directory, which a step-by-step walk does not get for free: a directory
the walk has opened could be renamed out of the start directory (on the same
mount) while the rest of the path is still being resolved. So the walk makes
the same check itself. From the directory the final component is opened in it
climbs with `openat(fd, "..", O_PATH|O_DIRECTORY|O_NOFOLLOW)`, comparing
device and inode with the start directory's at every step; it stops with
success at the start directory and refuses (`EXDEV`, `ErrEscape` for a pool)
at a directory that is its own parent, or after as many ascents as the path
has components plus four. A create runs the check before the entry is made
and again after it; if the second check fails, the walk unlinks the entry it
just created (through the same directory descriptor, exclusive creates only)
and refuses. The check is a snapshot taken after the walk, as `openat2`'s is:
a rename that completes after it returns is not seen by either resolver, and
the descriptor handed back is of an inode that was beneath the start
directory when the check ran. A type that `statx` cannot report for a strict
`O_PATH` final component is refused, never taken as "not a symbolic link".
Every descriptor opened on the way is closed on every path. The errors are
the errnos and sentinels the `openat2` path returns, with these known
differences: an `O_CREAT` over a directory that is a mount point is `EISDIR`
from the walk where `openat2` answers `EXDEV`; and `openat2`'s `EINVAL` for
`O_PATH` combined with flags other than `O_DIRECTORY`, `O_NOFOLLOW` and
`O_CLOEXEC` is not reproduced (the walk opens the descriptor as asked). The
walk also reports `ErrNoOpenat2` (with `ENOSYS`) where it cannot work at all:
a filtered or type-less `statx`, or no mount ids. The walk is not a degraded mode: the unit
keeps `RestrictSUIDSGID=yes` and no setting is relaxed. Any other error from
`openat2` (`EPERM`, `EINVAL`, `E2BIG`, and so on) is returned as it is and
never selects the walk. A kernel that reports no mount ids from `statx`
(before Linux 5.8) cannot enforce the mount rule, so with `openat2` filtered
the pool is refused with `ErrNoOpenat2` rather than walked without it. The
`fsx` tests, and those of the binding, pool and cache packages, run twice, once per resolver.

**Layout.** Registration creates, on the pool's root (mode `0711`, owned by
the agent's user):

| Entry | Mode | Purpose |
|-------|------|---------|
| `.vrtg-pool` | `0600` | The sealed pool marker (below), readable by the agent's user only. |
| `.vrtg-pool.part` | `0600` | The next marker, with its space reserved in advance, so that a marker write never needs new space. |
| `.vrtg-probe/` | `0700` | Scratch space for the capability probes, emptied after use. |
| `cache/`, `cache/tmp/`, `cache/sha256/`, `cache/trash/` | `0700` | The image cache. |
| `staging/` | `0700` | Bindings being prepared. |
| `vms/` | `0711` | Published bindings, `vms/<vm-uid>/<binding>/`. |
| `trash/` | `0700` | Entries moved out, one directory per operation, awaiting removal. |
| `snaps/` | `0700` | Reserved for snapshots. |

**Registration** is an explicit, local operator action, never automatic:

```sh
# as root on the host, against the running agent
/usr/lib/virtrigaud/vrtg-agent pool register --name pool-a --path /srv/pool-a
```

The name and path must be a pool listed in the agent's configuration. The
agent must be enrolled: the marker binds the pool to the enrolled host
identity, never to a host name. Registration refuses (and audits the refusal)
unless:

- the path is a mount point of the root of a filesystem (not a subdirectory,
  not a bind mount of one), resolved with no symbolic link in any component
  (`openat2` from `/` with `RESOLVE_NO_SYMLINKS`, or the equivalent walk when `openat2` is filtered), and the opened root is on
  the device the mount table names and carries `STATX_ATTR_MOUNT_ROOT`
  (`NOT_MOUNTED`);
- the filesystem is XFS or ext4; btrfs, ZFS, tmpfs, overlay, NFS, CIFS, Ceph
  and FUSE are refused by name (`UNSUPPORTED_FS`);
- the mount root holds nothing but `lost+found`, and is owned by the agent's
  user (the agent needs no capability for storage);
- the filesystem has a UUID, read with `FS_IOC_GETFSUUID` where the kernel has
  it (it is not available on 6.8 for ext4), else from udev's database
  (`/run/udev/data/b<major>:<minor>`, `ID_FS_UUID`), else from exactly one
  `/dev/disk/by-uuid` link whose target name resolves through
  `/sys/class/block/<name>/dev` to the pool's device. No device node is opened
  or stat-ed, so the probe works with `PrivateDevices=yes`, and `f_fsid` is
  never used (`no_fs_uuid`);
- the top-level device the filesystem is mounted from has a stable identity:
  a dm UUID (LVM, multipath, dm-crypt), an md UUID, or for a partition the
  parent disk's WWN, NVMe identifier or virtio serial plus the partition's
  UUID (or number). A bare loop device, a partition of one or a dm device
  without a UUID is refused (`unstable_device`). The whole device chain down
  through `slaves/` is recorded for information only, which is why ordinary
  LVM, multipath, md and dm-crypt stacks need no special case;
- with the regulated profile, every path from the top-level device down to
  each leaf disk passes through a LUKS1 or LUKS2 dm-crypt mapping (a
  `CRYPT-LUKS1-` or `CRYPT-LUKS2-` dm UUID); plain dm-crypt (`CRYPT-PLAIN-`)
  and a volume that spans an encrypted and an unencrypted device are refused
  (`not_encrypted`). The mount must also enforce project quotas
  (`no_prjquota`). The encryption rule catches a misconfigured device stack;
  it is no defence against a hostile root, who can build any stack;
- the capability probes pass (`probe_<name>`): birth time from `statx`,
  `user.*` xattrs, POSIX ACLs (set and verified exactly), no default ACL on
  the pool root or any pool directory, reflink (`FICLONE`; on ext4 its absence
  is the degraded, copying mode, on XFS it is required), `O_DIRECT`,
  `RENAME_NOREPLACE`, a rename between every pair of `cache`, `staging`, `vms`,
  `trash` and `snaps` with all of them on one device, and an OFD write pin
  visible to another open file description. Project quotas (the mount's
  `prjquota` or `pquota` option and a working `FS_IOC_FSGETXATTR`; XFS
  `pqnoenforce` only accounts and does not count) and SELinux labels are
  recorded, not required (except quotas for the regulated profile).

The regulated profile checks project quotas again at every start: a pool
registered without them (by a standard agent, for one), or whose mount no
longer enforces them (remounted with `pqnoenforce` or without `prjquota`),
stays not ready with `unsupported_fs` (`no_prjquota`), so no binding work runs
on it. A pool's `quota` status means that per-binding project quotas are
applied on it: its mount enforces project quotas and the agent sets them
through the host helper (`--dev-host-helper=storage`). A standard agent
without the helper reports `quota: false`.

The write order is resumable: create the subdirectories and fsync each, fsync
the root, commit the pool record (`registering`), write the marker of epoch 1
(fsync, rename, fsync of the root), commit the record `ready`, then reserve
the next marker. An interrupted registration is reported
`NOT_REGISTERED` (`registration_incomplete`) and is finished by running the
same command again.

**The marker** is canonical JSON with integers as decimal strings and a
CRC-32C seal as its last field: `pool_uuid` (random, kept for the pool's
life), `pool_name`, `host_id`, `fs_type`, `fs_uuid`, `device`, `epoch`, and the
writer of that epoch (`enrolment_id`, `op_id`, `step`, `journal_seq`). A
marker that does not decode exactly, or whose seal does not verify, is
invalid.

**The epoch.** Every completed binding operation bumps the marker's epoch
under the pool's mutex, and its terminal record is committed with the new
epoch in the same transaction. Before writing, the bump reads the marker
again and requires it to be the one the store last wrote; any difference
latches `MARKER_CHANGED`, writes nothing to the pool, and holds the operation.
Once the marker rename is issued, the next commit for the pool records the
new epoch whatever happened (a fault, a hold, a repair), so that the store
never mistakes its own marker for a lost commit.

**At every start**, each configured pool goes through these checks; the first
failure gives its reason and the pool is not ready:

| Check | Reason |
|-------|--------|
| The store has a record of the pool (detail `foreign_store` when the path holds a marker of a pool the store does not know; `registration_incomplete` for an interrupted registration) | `NOT_REGISTERED` |
| The path is a mount point of a filesystem root, on the named device | `NOT_MOUNTED` |
| The marker reads and its seal verifies | `MARKER_INVALID` |
| The marker names this host | `FOREIGN_HOST` |
| Filesystem type, filesystem UUID, device identity and pool UUID match the record | `IDENTITY_MISMATCH` (detail names the field) |
| Regulated profile: the device chain is encrypted | `UNSUPPORTED_FS` |
| No other mounted filesystem carries this pool's UUID (bind and repeated mounts of one filesystem count once), and the scan finished in time | `DUPLICATE_POOL` |
| The epoch rule (below) | `MARKER_INVALID`, `POOL_ROLLED_BACK`, `JOURNAL_LOST`, `FSYNC_FAULT` |
| No latched fault | `FSYNC_FAULT`, `MARKER_CHANGED` |
| The next marker could be reserved | `LOW_SPACE` |
| No verification pass is owed (after `ack-fault` or `reregister` of a pool with bindings or cache entries) | `RECOVERING` (detail `verify_pass`) |
| Storage recovery has finished | `RECOVERING` |

The epoch rule compares the marker with the store's high-water mark and last
marker; it has a row for every case:

| Marker on the pool | Meaning | Result |
|--------------------|---------|--------|
| The store's last marker (same epoch and writer), or the marker the store was reconciled to after a lost rename | consistent | ready |
| At the store's epoch, another writer | a marker this store never wrote (a clone, or tampering) | `MARKER_INVALID` |
| One before the store's epoch, equal to the marker the store's last one replaced, after a rename that was not confirmed durable | the rename was lost in a power failure | `FSYNC_FAULT`; acknowledging the fault makes the store follow the marker on the pool, keeping the high-water mark, so the next epoch skips one and never repeats one |
| One ahead, naming an unfinished storage operation of this pool at exactly its last record | a crash between the bump and the terminal commit | `RECOVERING`: that operation's recovery runs, and its first commit, whatever it is, absorbs the marker |
| One ahead, any other case | a lost store commit cannot be told apart | `JOURNAL_LOST` |
| Behind | the pool was restored from an older backup or snapshot | `POOL_ROLLED_BACK` |
| More than one ahead | the store is older than the pool | `JOURNAL_LOST` |

The epoch detects a rollback of the control state only: a pool restored to a
point after which no binding operation ran is not detected.

**Faults.** An fsync or I/O error on the pool latches at once (nothing is ever
fsynced again through that pool's handles, since Linux marks the pages clean
after a writeback error), holds the operation that met it, and is committed
to the pool record. It stays across restarts until an operator acknowledges
it:

```sh
/usr/lib/virtrigaud/vrtg-agent pool ack-fault --name pool-a
```

The acknowledgement checks the pool's identity again, fsyncs the root, and
compares the marker with the store's (reconciling after a lost rename). A
`MARKER_CHANGED` fault is not acknowledged; it is cleared by re-registration.

**The verification pass.** When bindings or cache entries live on the pool,
the commit that clears the fault also holds every binding of the pool for
reverification (hold reason `reverify`; a binding whose Delete began stays
deleting) and records that the pool owes a verification pass. From then on,
and across restarts, the pool is `RECOVERING` with detail `verify_pass`
(`pool status` also reports `verifyPass: true`): it accepts no storage
operation, only its own recovery, which is the pass. The agent runs it at
once, and again at every start until it ends:

1. The pool's recovery runs as at start: unfinished storage operations are
   resolved (a disk grow held by the fault is retried), staging and trash are
   collected.
2. Every binding held for reverification is verified again under its binding
   lock, read-only and in full: `READY` (its seal, pool, VM, binding and
   generation against the store) and every file's identity (inode, birth
   time, stamp), size, type, link count, owner, exact ACL and label. A binding
   that verifies loses its `reverify` hold, and only that hold; it is live
   again when it has no other hold and no Delete began on it. A disk grow whose
   `READY` rewrite was left pending is completed for it. A binding that does
   not verify stays held, the reason found (`unverifiable`, `binding_missing`,
   `journal_behind`, `pool_behind`) is recorded on its hold, shown by its
   verification, and audited (`binding_reverify_failed`); the next pass tries
   it again.
3. Every cache entry is deep-scrubbed (re-hashed at the scrub rate); an entry
   whose content no longer has its digest is quarantined and fetched again on
   demand.
4. The pass ends the request it started under (a newer acknowledgement or
   re-registration means another full pass), and the pool becomes ready.

A pass that fails anywhere (a store error, a read error, a new fault) keeps
the pool not ready (`RECOVERY_FAILED`) and runs again on the recovery
backoff, or at once when a new pass is requested; a fault latched during the
pass must be acknowledged again, which requests a new pass. A newer request
(a second acknowledgement or a re-registration) renews every binding's
`reverify` hold, and a binding verified before it is not released: the newer
pass verifies it again. The pass is idempotent: every release is one commit
made under the binding lock and only when the binding's record and the
pool's pass request are still the ones read before the verification, so a
crash at any point leaves bindings either held or released, never
half-released. The deep scrub keeps the pool down for as long
as re-hashing the cache takes at the configured scrub rate.

A disk grow that the fault held (`fsync_error`, recorded on the grow's
operation) is resolved by the pass's recovery from `READY` and the store; it
never extends the disk. A binding that carries any other hold (for example
one folded in from a held operation of a retired enrolment) stays held after
the pass, which removes only the `reverify` hold; in this build only a
fenced Delete resolves such a binding.

**Do not downgrade the agent while a pass is owed.** An older agent ignores
the owed pass: it would serve the pool, and its cache, without the pass.

**The pass cannot vouch for guest data.** It proves identity and size only.
After a writeback error, data a guest wrote before the fault may be lost
even on a binding the pass released, so check the guest's filesystems (or
restore its application data) before the VM is used again.

An fsync error during `register`, `reregister` or `adopt` latches a fault the
same way (on a placeholder record when the pool has none yet): the command is
refused until `ack-fault`, then run again to finish.

**Re-registration** follows an identity change (a replaced device, a
restored filesystem) or an invalid or changed marker:

```sh
/usr/lib/virtrigaud/vrtg-agent pool reregister --name pool-a --i-understand-ops-become-lost
```

It keeps the pool UUID, records the current identity, holds every unfinished
storage operation of the pool (`pool_reregistered`) and every binding on it
until a verification pass releases it (`reverify`), and writes the next epoch.
When bindings or cache entries live on the pool, it owes the same
verification pass as after an acknowledged fsync fault (see above) and is not
ready until the pass ends.
An fsync fault must be acknowledged first. A marker that names another host is
refused unless `--take-over-from-host <host>` names exactly that host and the
host is known to be revoked or `--confirm-host-down` is given (audited).
Without this rule, an operator on one host could take a shared LUN that
another host is using, and both would write one filesystem. A missing or
invalid marker names no host at all, so it needs `--no-marker` together with
`--confirm-host-down` (no other host uses the pool). A filesystem UUID that
differs from the record needs `--replaced-device`, the acknowledgement that
the device or filesystem was replaced on purpose.

**The duplicate scan** reads the marker at the root of every mounted XFS and
ext4 filesystem. It opens markers without blocking, so a FIFO or a device
node in a marker's place cannot stall it, and counts only a regular file
owned by the agent's user or root, in a mount root that no group or other
user can write: anyone else could plant a marker to make a pool
`DUPLICATE_POOL`. It reads a mount only when the opened directory is that
mount's root on that mount's device, so a path something else was mounted
over since the mount table was read is skipped, and that device is read
through its next visible entry instead. The scan is bounded in time:
one walk runs at a time in the agent (a walk stuck on an unresponsive mount
holds that slot until it returns); a scan waits at most 10 seconds for the
slot and then at most 10 seconds for its own walk. A scan that does not get
the slot leaves the pool `DUPLICATE_POOL` (`another duplicate-pool scan is
still in flight`), and one that does not finish leaves it `DUPLICATE_POOL`
(`the duplicate-pool scan did not finish`).

**Shared storage.** A filesystem mounted read-write by two hosts is corrupted
by the first metadata write, whatever the agent does; the marker checks only
detect it afterwards. The real control is on the fabric: zone or mask each
pool LUN to one host, or have the owning host hold a SCSI-3 persistent
reservation. On shared fabrics, create ext4 pools with the `mmp` feature
(multi-mount protection); XFS has no equivalent. Never mount a block snapshot
or clone of a pool on the pool's host while the agent may start: every copy is
`DUPLICATE_POOL`.

**Adoption.** A host recovered with a fresh store, or an agent whose store was
lost, finds a pool it has no record of (`NOT_REGISTERED`, `foreign_store`):

```sh
/usr/lib/virtrigaud/vrtg-agent pool adopt --name pool-a --purge
```

Everything on the pool goes to the trash, under one recorded purge operation
(`trash/<op>/`), committed before anything moves. The command refuses while
the VM scope (the cgroup v2 scope VMs run under, with one leaf `vms/<vm-uid>`
per VM) cannot be verified or its own `cgroup.events` reports a process
anywhere under it. The scope is verified by its filesystem (cgroup v2) and by
the inode recorded when it was created: the agent must pass that inode
(`CgroupScope.Ino`), so that a scope removed and created again is never taken
for the recorded one. The scope must be a cgroup dedicated to VMs, with no
process of its own and no other process below it (not the agent's own service
cgroup, for one): any other process there makes adoption always report the
scope busy. Each
binding `vms/<vm>/<binding>` moves only when its VM's leaf is verified empty,
with a write pin on every file of the binding taken in inode order, the leaf
checked again after the pins, and the pins held across the move and both
directory fsyncs. A binding without that evidence (a VMM holds a file, the
leaf is populated or unreadable, an entry is not a regular file, a name is
not a VM uid or a binding id) is skipped and reported; the pool then stays
unregistered until the command is run again, and the re-run continues the
same purge operation. An interrupted command is finished only by running the
same command again: registration and re-registration refuse a pool whose
adoption is incomplete, and re-registration and adoption refuse one whose
registration is incomplete. A resumed adoption continues only on the
filesystem and device it started on: the probe is compared with the record
the first run wrote, while the old marker (the lost store's, perhaps written
on another device) is checked only by its pool UUID until the adoption
replaces it. Staging and cache entries move without
evidence: no VMM opens them. The pool is then registered with its old pool UUID (so that the
duplicate scan still finds clones of it) and the epoch after the marker's.
The foreign-host rule applies as for re-registration. Every moved entry is
audited.

**Administration socket.** `vrtg-agent pool <command>` sends one command to the
running agent over `/run/virtrigaud-agent/admin.sock` (`--socket` to change
it). The agent binds the socket inside a private `0700` directory next to
it, sets it to mode `0600` there and renames it into place, so it is never
reachable with a wider mode and the process umask is never changed. A
private directory left by a crash is removed at the next start. Its
directory that must be owned by the agent's user or root and
not group- or world-writable; the unit provides it with
`RuntimeDirectory=virtrigaud-agent`, `RuntimeDirectoryMode=0700` (or `0750`)
and `RuntimeDirectoryPreserve=yes`. The agent serves a peer only when its uid,
read with `SO_PEERCRED`, is 0, and the command talks only to a socket whose
server runs as the agent's user (`--agent-user`, default `virtrigaud-agent`,
a name or a uid), so that nothing else that bound the path receives it. Every
command, refused or not, is audited with the peer's uid and pid (from the
kernel), its advisory `/proc/<pid>/loginuid` (the login user behind `sudo`;
`4294967295` means unset and is recorded as such) and `/proc/<pid>/sessionid`,
the command and its result. The login uid and session are advisory: root can
change them. Where the kernel has `SO_PEERPIDFD`, the agent holds the peer
process through a pidfd while it reads them and records whether the pid was
still that process (`PIDVerified`). Names read from a pool are quoted in audit
details and answers. The command never opens the agent's store itself. There
is no remote path to register a pool or acknowledge a fault: a compromised
control plane could otherwise clear a durability fault.

| Command | Flags |
|---------|-------|
| `register` | `--name`, `--path` |
| `reregister` | `--name`, `--i-understand-ops-become-lost`; optional `--take-over-from-host` with `--confirm-host-down`; `--no-marker` with `--confirm-host-down` for a missing or invalid marker; `--replaced-device` for a new filesystem UUID |
| `adopt` | `--name`, `--purge`, optional `--take-over-from-host` with `--confirm-host-down` |
| `ack-fault` | `--name` |
| `resume-grow` | `--vm-uid`, `--binding` (32 lower-case hex digits): runs a disk grow held for a retryable reason again now (see *Held grows* under [Disk bindings](#disk-bindings-development-builds)); a hard hold is refused (`GROW_HARD_HOLD`), a grow of a frozen or retired enrolment too (`GROW_ENROLMENT_FROZEN`), a binding with no held grow (`GROW_NOT_HELD`), a binding whose lock is not free within 30 seconds (`GROW_BINDING_BUSY`: try again), and a pool that is not ready with the pool's reason. A run may end held again, also for a hard reason when it finds new evidence |
| `status` | none: prints every configured pool's status (ready, reason, detail, pool UUID, filesystem, epoch, reflink, quota, SELinux) |

Every command also takes `--socket` and `--agent-user`. The command prints the
agent's answer as JSON and exits 0 on success, 1 when the agent refused or
could not be reached (or the socket is not served by the agent's user), and 2
on a usage error.

**What the agent unit needs.** Read-only access to `/sys` and to
`/run/udev/data` (or `/dev/disk/by-uuid`), read-write access to the pool mount
points, and the admin socket's runtime directory (above) kept across
restarts.

**Acceptance run.** `hack/pool-acceptance.sh` runs the agent side
(`TestPoolAcceptance`) against real loop, LVM, dm-crypt and partitioned
devices, real XFS and ext4 filesystems and a cgroup v2 VM scope. It must run as
root inside a disposable guest only: it refuses to run unless it is root in a
virtual machine with `POOL_ACCEPT_DISPOSABLE_GUEST=yes` set and a new, empty
work directory under `/srv` or `/var/tmp`.

### Storage state on the Host (development builds)

An agent that runs local storage (the `fakestorage` executor today) reports the
state of its configured pools in the signed answer to each heartbeat of the
manager (`HostAnswer.storage`, see
[Storage state](operation-grants-wire-shape.md#storage-state)). Each pool is
named by its configured name only, the default pool first; a pool that is not
ready carries one reason of a closed set. The agent's own reasons map onto it:
a pool that waits for, or retries, its storage recovery is `RECOVERING`, and a
pool that owes a verification pass (after `pool reregister` or `pool ack-fault`)
is `REREGISTERED_VERIFYING`. The reason's detail (a probe or field name) stays in
the agent log and audit; it never leaves the host. Before the storage has
started (or when it failed to start: the cause is in the agent log), every
configured pool is reported `RECOVERING`. The free space is the pool's free
space less what image downloads in progress have reserved.

The report is a snapshot the agent refreshes in the background every 5
seconds (and at once after a pool's recovery or verification pass); the
binding and cache counts are taken again at most once a minute. A
`GetHostInfo` only reads the snapshot, so a pool busy with a slow commit or a
wedged filesystem never delays the host's signed answers. A pool whose space
cannot be read because its lock stays busy keeps its last figures for 30
seconds, then is reported `RECOVERING`; a snapshot older than 30 seconds (its
refresh is stuck) is not served, and every pool is reported `RECOVERING`
until a refresh completes. The storage configuration accepts at most 32
pools, the most a signed answer carries. `cache_bytes` is not bounded by
`capacity_bytes`: a pool that is not ready reports a capacity of 0 while its
cache records still count.

The manager renders the last verified report in `Host.status.agentStorage`
(`observedAt` and `pools[]`: `name`, `ready`, `reason`, `fsType`, `reflink`,
`capacityBytes`, `freeBytes`, `cacheBytes`, `bindings`, `heldBindings`) and sets
the Host condition `StorageReady` from it:

| Report | Condition |
|--------|-----------|
| the default pool is ready | `True`, reason `StoragePoolsReady`; the message names any other pool that is not ready |
| the default pool is not ready | `False`, the reason of the first pool that is not ready (the default pool's), for example `NOT_MOUNTED` or `FSYNC_FAULT` |
| no pools (the agent runs no local storage) | absent; `agentStorage` lists no pools |
| no storage state (an agent older than API version 7) on a Host that never reported one | absent |
| no storage state after the Host reported one (the agent was downgraded) | a `True` becomes `Unknown` (reason `StorageStateStale`); a `False` is kept; `agentStorage` removed; one `Warning` event, reason `StorageReportWithdrawn` |
| a heartbeat without a verified answer, a `GetHostInfo` the Provider answers `Unimplemented`, or no current enrolment for the Host | a `True` becomes `Unknown` (reason `StorageStateStale`); a `False` is kept |

The condition carries `observedGeneration`. The manager emits an event each
time its status changes: `Warning` with the pool reason when it becomes `False`,
`Normal` with `StoragePoolsReady` when it becomes `True` (but not when it
returns to `True` from a stale `Unknown`). Only a verified report or the Host's
own spec (its Provider gone, not clustered or no longer running per-host
agents, the Host revoked or not polled) lifts a `False`. A store regression
keeps it too, until the re-enrolled host reports again.

**After a deliberate agent downgrade.** An agent older than API version 7 never
reports its storage, so a `False` it leaves behind stays until one of:

- the agent is upgraded again (API version 7 or later): its next verified
  report sets the condition from the pools' actual state;
- the Host is revoked (`spec.revoked: true`), which removes the condition and
  `agentStorage` and takes the host out of placement for good, and the machine
  is enrolled again as a new Host (a revocation cannot be cleared; see
  [`host-agent-enrolment.md`](host-agent-enrolment.md)). The new Host has no
  condition until its agent's first verified report.

A re-key of the same Host does not lift the `False`: only a report from an
agent of API version 7 or later does.

Do not edit the Host status by hand: the next heartbeat writes the stale
verdict back. A Host whose
`StorageReady` is `False` is not a placement candidate for new VMs of its
Provider (`host storage not ready`); an absent or `Unknown` condition never
excludes a host by itself, so upgrading the manager before its agents strands
no host. Existing VMs keep running and can always be powered off, shut
down or deleted; only their power-on (and the Create of a VM pending on the
host) waits, with `Ready=False/WaitingForHostReady`, while `StorageReady` is
not `True` (see
[Power-on waits for the Host to be Ready](clustered-provider-inventory.md#power-on-waits-for-the-host-to-be-ready)).
The condition and the mirror are
removed when the Host is no longer polled for signed answers, as
`AgentStorePressure` is.

A default pool that is full is handled apart from readiness. While the
report is current (`StorageReady` `True`, `observedAt` within the maximum host
inventory age) and the default pool's `freeBytes` is at or below the 1 GiB
the agent leaves free, the host is rejected for new VMs as `insufficient
storage for the VM's disk` (`default storage pool is full`); `StorageReady`
stays `True`, so running VMs, their power operations and their deletes are
unaffected, and the host is a candidate again once space is freed. A Create
the agent refuses for want of space (`INSUFFICIENT_SPACE`, from the binding's
space check or from the image cache) fails clean with the capacity reason
(`host_capacity`): the VM shows `Ready=False/OperationHostAtCapacity` with
the attempt's backoff, and is placed on another host when one is left.
The refusal also asks the agent for an eviction pass of that pool, without
waiting for the hourly one: it evicts least recently used cached images until
the pool's free space reaches what the refused Create needed, never an image
an operation holds, at most once a minute per pool and bounded to five
minutes as a whole.

```sh
# Hosts whose default storage pool is not ready.
kubectl get hosts -A -o json | jq -r '.items[] | .metadata as $m
  | .status.conditions[]? | select(.type == "StorageReady" and .status == "False")
  | "\($m.namespace)/\($m.name)\t\(.reason)\t\(.message)"'

# The pools of one Host.
kubectl get host <name> -n <namespace> -o jsonpath='{.status.agentStorage.pools}'
```

### Network state on the Host (development builds)

An agent of API version 8 or later reports the state of each configured physical
network in every signed answer to a `GetHostInfo` that asks for it (see
[Network state](operation-grants-wire-shape.md#network-state)); the manager asks on
every heartbeat. The agent reads the bridge of each physical network of the storage
configuration's `cloudHypervisor.network` or `cloudHypervisor.networks` section from
sysfs every 30 seconds, off the request path, and changes nothing: a physical network
is ready when its bridge exists, is a Linux bridge and has an MTU from 1280 to 9216,
and, for a physical network configured without access VLANs, does not filter VLANs
(it is then reported untagged; `FILTERING` otherwise), or, for one configured with
access VLANs (`accessVLAN` or `accessVLANs`), filters VLANs with 802.1Q (it is then
reported with the configured VLANs the net helper's `network.accessVLANs` allows on
the bridge; `NOT_FILTERING` otherwise). Each is reported on its own, sorted by name:
one whose bridge is missing leaves the others as they are. It reports no
anti-spoofing capability, because it enforces none yet. The report names the physical
network only, never the bridge.

From each verified report and the catalogue of the Host's `HostPool`, the manager sets
`Host.status.reportedLabels` (see
[network-catalogue.md](network-catalogue.md#hoststatusreportedlabels)); an agent of API
version 10 or later also gets `agent.net.virtrigaud.io/multi-nic`, without which no VM
with more than one NIC is placed on the host. The labels are
cleared on every heartbeat that does not verify a fresh answer (no answer, a refused
answer, an unreachable Provider, a revoked or expired host, an agent older than API
version 8), and recomputed when the `HostPool` changes. They are never copied from
`Host.spec.labels`.

```sh
kubectl -n <provider-namespace> get host <host> -o jsonpath='{.status.reportedLabels}'
```

### Residue report (development builds)

The agent of the Cloud Hypervisor executor takes a read-only snapshot of what the
host holds for VM placements, and puts its report in every signed answer to a
`GetHostInfo` that asks for it (see
[Residue report](operation-grants-wire-shape.md#residue-report)); the manager asks on
every heartbeat. The report itself removes nothing: it is evidence and a discovery
tool. Only tombstoned residue is collected, by the agent, re-checked item by item
([Tombstoned residue collection](#tombstoned-residue-collection-development-builds)).

- **What a snapshot reads.** The executor's VM records (`vms/<vm>.json`), uid claims
  (`uids/<uid>`) and temporary files (`vms/<vm>.json.tmp`, `uids/.claim-<vm>`), the
  runtime directories, the VM leaves of the VM scope (from the agent's own read of the
  scope, with whether each is populated), the TAPs of the agent's name shape with
  their stamps (and, for a TAP with an anti-spoofing filter, its filter chain), then,
  in one read transaction of the operation store, every store VM record (with its
  owner and busy operation), the storage binding records, and the VM tombstones of
  every VM the snapshot names. It takes no VM's lock and changes nothing. A snapshot
  during which the executor did something that may change what it lists (a step
  started or ended, the network reconcile made or released a TAP, every VM was
  stopped) is discarded and taken again, at most three times; a lock taken only to
  read (the network reconcile's check of a VM with nothing to do) does not count. A
  read that fails keeps the previous snapshot, and a snapshot older than five minutes
  is reported `NOT_MEASURED`, never as current. A snapshot is taken at most once a
  minute, off the request path. A record or claim name that is not a regular file is
  counted as `INCONSISTENT` and never opened; a TAP list that is incomplete (over the host
  maximum, or never held still, see [The TAP list](#the-tap-list)) counts no TAP.
- **Classes.** Each item is in exactly one class:
  - `OWNED`: the store records the item's VM, and the item is of that record's
    placement (or is keyed by the VM UID alone: a leaf, a runtime directory, a
    temporary file);
  - `TOMBSTONED`: all of these hold: the store holds a VM tombstone of the item's
    placement (any tombstone of the VM, for an item keyed by the VM UID alone); no
    live store VM record of the VM exists; no executor record or uid claim names
    the item's placement (any placement of the VM, for an item keyed by the VM UID
    alone); the VM's leaf is not populated; and the item's stamp parsed. This is
    what a crash after a Delete's last step can leave;
  - `UNRECORDED`: the item names a placement (VM UID and binding) of a VM the store
    holds no record of, and no tombstone of that placement (a lost or replaced
    store);
  - `INCONSISTENT`: anything else, for example an executor record or uid claim of
    a tombstoned placement, an item of another placement of a recorded VM, a leaf
    or runtime directory of a VM with no record, or a TAP whose stamp does not
    parse.

  A VM removed with `virtrigaud.io/force-delete` or `virtrigaud.io/orphan-on-delete`
  before its Delete ran keeps its store record, so its items stay `OWNED`: the agent
  cannot tell that its VirtualMachine is gone.
- **What the report names.** Counts by class and kind; at most 64 placements, each
  by VM UID and binding, with the Provider and owner namespace and name the store
  recorded (only of the shapes Kubernetes admits), the placement's presence, its busy
  operation and that operation's state, whether a VMM runs, the kinds of its items
  and its class. Never a path, a TAP name, an address, a MAC or error text. More
  placements (or a report above 16 KiB) list none and keep the counts (`over_limit`).
  A report the contract's rules refuse is replaced by `NOT_MEASURED` before it is
  signed, so a fault in the report never costs the host its answer; an answer above
  its size bound first loses the report's placements (counts kept, `over_limit`),
  before anything else of the answer is reduced.
- **When there is none.** An agent of another executor, a release build, and an
  agent before its first snapshot answer `NOT_MEASURED`.

The manager mirrors a verified report into `Host.status.agentResidue` and the
`HostResidue` condition, without the owner names (see
[Host residue](clustered-observability.md#host-residue)).

### Tombstoned residue collection (development builds)

After each snapshot (so at most once a minute), the agent of the Cloud Hypervisor
executor removes the items the snapshot classified `TOMBSTONED`: what a crash or a
partial failure after a Delete's `forget` step left of a placement whose Delete the
host itself completed. The snapshot only nominates candidates; it is never acted on.
Nothing of another class is ever removed: `OWNED`, `UNRECORDED` and `INCONSISTENT`
items (a force-deleted or orphaned VM whose Delete never ran, a lost or replaced
store, an unstamped TAP, an executor record without its store record) stay reported.

- **The rule.** An item is removed only when it is provably unowned. Under the VM's
  lock, taken only when it is free (a VM whose step or network reconcile is running is
  left for the next pass), the agent reads again, in this order, and leaves the item at
  the first condition that does not hold or cannot be read:
  1. the executor holds no VM record and no uid claim of the item's placement (of the
     VM at all, for an item keyed by the VM UID alone);
  2. the VM's leaf is absent or empty, and no VMM of the VM is found (a process in the
     leaf is unknown, never "not found");
  3. in one write transaction of the operation store, which must admit operations
     (not quarantined, recovered, continuity established, no re-enrolment freeze;
     checked before the transaction and after its commit): the store holds the VM
     tombstone of the item's placement (any of the VM's, for an item keyed by the VM
     UID alone) and no VM record of the VM at all, and that transaction commits the
     intent audit record (below). Nothing is removed unless it committed.

  A Create of a new placement of the same VM admitted after that transaction cannot touch the
  host before the removal ends: its steps wait for the VM's lock, and from then on its
  store record leaves every item of the old placement in place.
- **What is removed.** A TAP: every TAP whose stamp parses and names exactly the VM
  and the placement's binding, under the name the stamp's VM and NIC derive (the net
  helper checks the stamp again at `TAP_DELETE`); its filter chain goes with it. A VM
  leaf (the VMM helper refuses a leaf a process lives in). A runtime directory, only
  when it is a directory and nothing below it is on another file system (a symbolic
  link of its name, or a mount inside it, leaves it whole; nothing inside is followed).
  A temporary file (`vms/<vm>.json.tmp`, `uids/.claim-<vm>`), only when it
  is a regular file. Never an executor record, a uid claim, a storage binding (storage
  tombstones keep their own retention, see
  [Storage pools](#storage-pools-development-builds)) or a store record. TAPs are not
  collected while the TAP list is incomplete (see [The TAP list](#the-tap-list)).
- **Bounds and failures.** At most 16 items and 30 seconds a pass, none while the store does not
  admit operations or the agent is stopping its VMs. Each item is removed on its own
  and idempotently: a missing item is already collected, a removal that fails stays
  for the next pass, and an agent that stops mid-pass leaves only items that still
  satisfy the rule or are gone.
- **Audit.** Before each removal, `residue_collect_intent` (actor `agent/residue`)
  records the kind, the VM UID, the binding and the proof: the VM tombstone's Delete
  (its op_id and enrolment as the event's operation, and its terminal position); if it
  cannot be written, nothing is removed. After the removal, `residue_collected` records
  the kind, the VM UID, the binding and how many objects went. Neither names a path, a
  TAP name or an address; the audit reaches the system journal like every audit
  event. An intent without its `residue_collected` is a removal that failed, was
  already done, or was cut short by a stop. A pass that removed anything
  takes the snapshot again, so the report's counts show what is left.

Guards: `residue-collect-store-ready`, `residue-collect-tombstone`,
`residue-collect-no-live-record`, `residue-collect-no-executor-claim`,
`residue-collect-no-vmm`, `residue-stamp-exact`, `residue-collect-vm-lock`,
`residue-collect-bounded`, `residue-collect-shape`, `residue-collect-intent`.

### Binding codecs (development builds)

Two pure packages hold the formats a pool's per-VM binding directory will be
written in. Neither does file system work and nothing in the agent calls them
yet (the binding operations come later); a release build has no Go file of
either, which `cmd/vrtg-agent`'s release test checks.

**READY v2** (`internal/agent/storage/ready`). The sealed record beside a
binding's disks, `vms/<vm>/<binding>/READY` (written as `READY.part`, then
renamed). It mirrors the file identities of the binding: for each file its
inode number, birth time and stamp, plus `size_min` for a disk and the exact
size and SHA-256 for the seed ISO. It is a mirror, not the authority: the
store's binding record is.

- The encoding is canonical JSON: members in a fixed order (`v` first, `crc`
  last), no white space, and every 64-bit integer and the VM's unix uid a
  decimal string. The seal is the CRC-32C of the encoding without `crc`; it
  detects torn and damaged writes and is not a MAC.
- A decoder accepts only what the encoder writes, byte for byte: unknown
  members, duplicate members, other letter case, escapes, white space,
  leading zeros, trailing data, a record over 64 KiB and any version other
  than 2 are refused. Files are listed root disk, data disks by name, seed,
  and a record in any other order is refused even with a valid seal; exactly
  one root disk and one seed; a birth time is positive; at most 64 data disks; every stamp is
  `<binding>/<operation>` and names the record's own binding.
- `Verify` decodes a record and compares it with what the caller observed
  through one open descriptor per file, in this order: pool, VM and binding
  match (`ready_mismatch`); generation equal to the store's (newer is
  `journal_behind`, older `pool_behind`); every file observed exactly once
  (`file_set`) with a birth time (a file system that returns none makes the
  file `unverifiable`, never a pass); inode, birth time and stamp equal
  (`file_identity`); a disk at least `size_min` and the seed exactly its
  size (`file_size`); at boot the seed's SHA-256 (`seed_hash`). A record that
  does not decode, or is handed to `Check` already broken, is `unverifiable`.
  The caller must always pass the store's file identities (inode, birth time,
  stamp, seed hash), and the record must equal them (`store_mismatch`; an
  empty list or a missing seed hash never verifies): the store is the
  authority and the record its mirror. Every outcome other than
  verified is a hold of the binding. `Verify` does **not** check that a file
  is a regular file with link count 1, its owner, the exact ACL entry set, the
  SELinux label or the absence of a default ACL on the directory: those are
  the caller's job, made on the same descriptor the observations come from.

**Seed ISO** (`internal/agent/storage/seed`). A deterministic ISO 9660 image
for cloud-init's NoCloud datasource, built in process and streamed to any
`io.Writer` (the caller hashes it on its way into `seed.iso.part`). No
plaintext copy of the user data is written anywhere and no external tool runs.

- Volume label `cidata` in a primary and a Joliet volume descriptor, Rock
  Ridge names on the primary tree; files `user-data` and `meta-data` always
  and `network-config` when it is not empty, each starting on a 2048-byte
  sector. The layout is in the package documentation.
- Caps: `user-data` 1 MiB, `meta-data` 64 KiB, `network-config` 256 KiB; the
  names are fixed, so the file count and name lengths are too. An input above
  a cap is refused, and the error carries sizes, never content.
- The same input gives the same bytes (every date is 2000-01-01 00:00 UTC,
  every owner zero), so the hash can be recomputed from a request.
- The tests read the image back with a small reader of their own, in both
  trees, compare it byte for byte with golden images, and, when `isoinfo`,
  `xorriso` or `blkid` is installed, with their reading of it (skipped when
  absent).

**Fuzzing.** Every decoder has a `testing.F` target with seed corpora checked
in (`FuzzDecode` and `FuzzVerify` in `ready`; `FuzzWrite` and `FuzzReadISO`
in `seed`). Run one for a while with, for example,
`go test -tags virtrigaud_dev -run XXX -fuzz '^FuzzDecode$' -fuzztime 60s ./internal/agent/storage/ready`.

### Image cache (development builds)

Each pool holds an **image cache** under `cache/`: digest-verified base
images, keyed by source digest and format, on the pool's own filesystem so
that disks can later be cloned from them. The cache is
`internal/agent/storage/cache`, part of the development build only (a release
binary does not link it) and Linux-only. The agent starts it only with the
`fakestorage` executor (below). The package is tested on its own and against a
registered pool.

**Who fetches.** The agent downloads images itself, in process, with Go's
HTTP client and no helper. A request names the pool, the source URL, the
SHA-256 digest of the source bytes and the format. Raw images are published
as downloaded. `qcow2` images are accepted only when the agent runs the host
helpers (`--dev-host-helper=storage`), which give the cache its confined
converter (see **qcow2 images** below); otherwise `qcow2` is
refused with `IMAGE_FORMAT_UNSUPPORTED`, as is every other format.

**Image source allow-list.** Default deny: a URL is fetched only when it
matches an entry. An entry is structured, never a string prefix:

```yaml
# shape of one entry (imageSources in the storage configuration file)
- id: mirror            # lower-case letters, digits and dashes; used in audit
  scheme: https         # https (default) or http, which must be named explicitly
  host: mirror.example.org   # exact host in canonical lower-case ASCII, or an IP literal
  port: 443             # optional; the scheme's default
  pathPrefix: /images/  # starts and ends with "/"
  allowedCIDRs:         # optional: restricts the dialled address
    - 203.0.113.0/24
```

The URL is parsed and refused before matching when it carries userinfo, a
fragment, a percent-encoded `/` or `\`, a `.` or `..` segment (raw or
encoded), no host, or a host whose IDNA (UTS-46) form differs from what it
says other than in case (a full-width or other look-alike spelling). The host
is compared exactly (no suffix match: `mirror.example.org.evil.net` never
matches), the port explicitly or by the scheme's default, and the prefix on
the decoded path. An invalid entry refuses the whole list, and so do two
entries that name the same host and port (whatever their scheme or path) with
different `allowedCIDRs`: the address a download dials belongs to the host, so
one entry's path must not widen another's ranges.

**Fetching.** For every connection the host is resolved once and each address
is checked; the agent then dials the checked address itself, so a second
resolution (DNS rebinding) cannot change the target. An IPv4-mapped answer
is checked as the IPv4 address it carries. Only global unicast addresses are
dialled by default: loopback, link-local, unspecified, multicast and broadcast
addresses, private ranges (RFC 1918 and unique local `fc00::/7`), shared
address space (`100.64.0.0/10`), `0.0.0.0/8` and the other reserved IPv4
ranges, the IPv4-compatible (`::/96`), NAT64 (`64:ff9b::/96`,
`64:ff9b:1::/48`), 6to4 (`2002::/16`) and Teredo forms, the deprecated
site-local range (`fec0::/10`), and the agent's own
addresses are refused unless the entry's `allowedCIDRs` name them; an entry
with `allowedCIDRs` admits only those ranges. **An internal mirror (on a
private or otherwise non-global address) must be named with `allowedCIDRs`**:
security over convenience, so that an allowed host name that resolves inward
(or is made to) cannot reach internal services. Every redirect is checked against the allow-list
again, at most three hops. No proxy is taken from the environment. The client
never asks for compression and never decodes a body: the bytes are hashed as
received, and a response with a `Content-Encoding` other than `identity` is
refused. A size cap (64 GiB by default; a declared length above it is refused
before the body is read), an idle timeout (2 minutes without a byte) and a
total timeout (the cap at 50 MB/s plus 10 minutes) bound each download. A
digest mismatch is a definite failure. TLS uses the system roots or a
configured pool of roots.

Errors are closed reasons, never the URL (which may carry a token in its
query): `IMAGE_SOURCE_NOT_ALLOWED{url|redirect|address}`,
`IMAGE_FETCH_FAILED{dns|connect|tls|http_status|timeout|abandoned}`,
`IMAGE_DIGEST_MISMATCH`, `IMAGE_TOO_LARGE`, `IMAGE_FORMAT_UNSUPPORTED`,
`INSUFFICIENT_SPACE`, `STORAGE_NOT_READY`, `DEADLINE`, `CACHE_INTERNAL`. A Go
`*url.Error` is never wrapped, logged or recorded. Every failure is definite
for the requester: the cache is not visible to tenants, and nothing of the
requester's binding exists before its image is in the cache.

**Publishing is an agent-internal operation.** A miss starts a cache publish
whose record lives in `stor_internal`, keyed by an agent-generated id, with
the agent's own context and deadline. Concurrent requests for the same image
in the same pool **through the same URL** (compared in canonical form, so
`HTTPS://Mirror.example.org/a` and `https://mirror.example.org:443/a` are one
URL) join it: one download, many
waiters. A requester never joins a download from another URL, so a tenant
whose URL is wrong or slow cannot fail or delay another tenant's request;
downloads of one image from different URLs run in parallel (within the
per-pool limit) and the first to publish wins the name: the others are
cancelled (a download that has not started yet sees the entry and does not
start), their waiters get the published entry, and a copy that was already
complete is discarded. A requester's deadline or cancellation ends only its own wait;
the download goes on for the others. When the entry is evicted between the
end of a download and the requester's hit check, the requester fetches it
again (at most three downloads per request).
While it waits, a requester releases what it holds (its storage-operation
slot and its binding lock, through the `Waiter` it passes) and takes it back
afterwards, so image downloads never starve deletes or grows; it re-checks its
own operation after taking them back. Downloads are bounded per pool (4 by
default) and take no storage-operation slot. Each one reserves its expected
size (the declared length when there is one and it is below the cap, else the
cap) plus headroom (1 GiB by default) against the pool's free space, and every
free-space check (`Cache.Available`) subtracts the part of the running
reservations not written yet (written bytes are already gone from the free
space), so concurrent downloads cannot all pass it. A download nobody has
waited for during a whole grace period (5 minutes by default; a waiter that
joins and leaves restarts it) is stopped and ends not performed
(`abandoned`). Once its body is complete and verified, a publish is no longer
abandoned or cancelled, and has no deadline: the steps left (an fsync of the
whole image, which cannot be interrupted and may take long on a slow pool,
renames and short commits) are local, and a deadline would only turn a slow
but successful fsync into a discarded image. A
publish whose publishing record cannot be committed, or whose rename fails
without a storage fault, removes its staged image at once. A closing cache
starts no new download and waits for the running ones; a download stopped by
the close keeps its records for recovery.

The publish, in order (P is the pool, J the store; each fsync is a named
durability point):

| Step | What | Durable after |
|------|------|---------------|
| 1 | The response's headers are checked, the space is reserved. | — |
| 2 | J: the intent (digest, format, expected size, the SHA-256 of the URL, the reservation). | J |
| 3 | P: `cache/tmp/<op>` created, then fsync of `cache/tmp` (`cache-sync-tmp-mkdir`). | P |
| 4 | P: the body streamed into `source.part`, hashed as received; aligned all-zero 64 KiB chunks are left as holes. A mismatch, the cap, a timeout or an abandonment removes `cache/tmp/<op>`, fsyncs `cache/tmp` (`cache-sync-discard-tmp`) and ends the publish not performed with its reason. | — |
| 5 | P: `source.part` renamed `image.raw`; the stamp `user.virtrigaud.stamp=cache/<op>` set, then mode `0400`; fsync of the image (`cache-sync-image`) and of `cache/tmp/<op>` (`cache-sync-tmp-op`). | P |
| 6 | J: publishing, with the image's identity (inode, birth time, stamp, size). | J |
| 7 | P: `cache/tmp/<op>` renamed `cache/sha256/<digest>.<format>` (never replacing); an unrecorded directory already there is moved to `cache/trash/<op>q` first (`cache-sync-quarantine-sha256`, `cache-sync-quarantine-trash`); then fsync of `cache/sha256` (`cache-sync-sha256-publish`) and `cache/tmp` (`cache-sync-tmp-publish`). | P |
| 8 | J, under the pool mutex: the operation done and the entry `published`, one transaction. The pool marker is not bumped: cache content is verified on use. | J |

**Hits.** A hit is served only when the entry is `published` and its image,
opened beneath the pool root without following links and without blocking
(a FIFO planted in its place is refused, never waited on), is a regular file owned
by the agent, mode `0400`, with one link, the recorded inode and birth time,
the recorded stamp and size. The requester gets the image opened read-only;
while it is open the entry cannot be evicted. An entry that does not verify is
quarantined (moved to `cache/trash/<op>q` by an eviction operation, audit
`cache_corrupt`) and fetched again. A hit refreshes the entry's persisted last use at
most hourly, which bounds the journal writes. Every hit also records, in memory
only, when the image was last handed out; eviction orders entries by the later
of the two, so an image used moments ago is not taken ahead of images nobody
used. After an agent restart only the persisted last use remains.

**Eviction.** `Cache.Evict` removes least recently used entries while the
cache is above its quota (the pool record's, a fifth of the filesystem by
default) or the pool's free space is below the low watermark (5% by default).
It never evicts an entry with an open image or one that a storage operation
that is not terminal names in its intent. An eviction is an agent-internal
operation: under the entry's mutex, held from the pin check through the move,
it commits its intent together with the entry's `evicting` state, renames the
entry to `cache/trash/<op>` and fsyncs `cache/sha256` and `cache/trash`
(`cache-sync-evict-sha256`, `cache-sync-evict-trash`), removes it and fsyncs
`cache/trash` (`cache-sync-evict-rmtree`), then removes the entry's record
and ends the operation in one transaction. An `evicting` entry is never
served; a request that meets one finishes the eviction first.

**Trash, scrub and recovery.** `Cache.CollectTrash` removes `cache/trash`
entries whose operation is terminal or unknown, and keeps those of operations
still open (`cache-sync-gc-trash` after each removal). `Cache.Scrub` re-hashes
every published entry at a bounded rate (50 MiB/s by default, one entry at a
time, never on a pool that is not ready) and quarantines an entry whose
content changed; hits check identity and size only, the scrub catches bit
rot. `Cache.Recover` runs at start, before the pool is ready: a publish
stopped before its publishing record (or held there) has its scratch removed
and ends not performed; from the publishing record on it is rolled forward
when the final or the staged image verifies against the recorded identity,
and otherwise whatever exists is quarantined and it ends not performed
(`lost_staged`: the image is fetched again on demand; the staged directory is
moved to `cache/trash/<op>q`, `cache-sync-recover-quarantine-tmp`,
`cache-sync-recover-quarantine-trash`). An eviction is rolled forward (a
quarantine keeps its `q` name, also after a fault held it). Scratch in `cache/tmp` no open operation owns is removed
(`cache-sync-recover-tmp`), entries in `cache/sha256` without a record are
quarantined (audit `cache_unexplained_entry`), and the trash is collected.
`Cache.Referenced` tells storage compaction whether a pool entry still carries
a finished internal operation's id.

**Faults.** An fsync or I/O error on the pool latches the pool's fault (the
file is never synced again) and is recorded with the pool layer, which then
refuses new work until an operator acknowledges it (`vrtg-agent pool
ack-fault`); the cache operation is held (`fsync_error`) and decided by
recovery afterwards. Running out of space while downloading ends the publish
not performed (`INSUFFICIENT_SPACE`), never held.

**Audit and logs.** `cache_published`, `cache_hit`, `cache_evicted`,
`cache_corrupt`, `cache_unexplained_entry`, `cache_publish_not_performed`,
`cache_publish_held`, `cache_recovered`, with the pool, operation id, digest,
format, allow-list entry id and closed reason. Never a URL, a header or a
path.

**Mutation guards.** Every single check above has a guard named `cache-*` in
`internal/agent/internal/guard`, each with a test that fails when it is
switched off (`hack/agent-mutation.sh`); a static test checks that every fsync
of the package goes through a named durability point.

**qcow2 images.** With a converter configured (`cache.Options.Converter`,
built by the agent with `--dev-host-helper=storage` from the
[helper workload runner](#the-helper-workload-runner-development-builds)), a
`qcow2` request runs the same publish operation, keyed by (source digest,
`qcow2`), with these steps between the verified download and the publish:

1. the pre-check: `qemu-img info` on `source.part` through the runner. The
   runner first refuses a header that names a backing file or an external
   data file, is encrypted (a crypt method other than none), is marked dirty
   or corrupt, or has an incompatible feature bit qemu does not know; the
   JSON answer (at most 1 MiB, never logged) is then read into fixed fields,
   by exact key only (an object with a key that is not lower case is
   refused), and refused for any backing key, an external data file,
   encryption, a corrupt or dirty image, a cluster size that is not a power
   of two from 512 bytes to 2 MiB, or a virtual size of zero or above the
   cap. The cap is the storage configuration's `maxVirtualBytes` (at least
   1 MiB, at most 16 TiB, the convert profile's output limit), 256 GiB when
   unset: above common cloud images' virtual sizes (a root disk grows past
   its image at create), and small enough that the output reservation of
   step 2 stays a fraction of a pool. A refusal, or qemu-img's own non-zero
   exit when nothing else went wrong in the run, is
   `IMAGE_FORMAT_UNSUPPORTED`; a non-zero exit joined with a host fault (the
   runner's `ErrACLResidue` or `ErrFileChanged`, a leaf that could not be
   killed or released) is the host's failure, `CACHE_INTERNAL`, logged as
   an error;
2. the output's virtual size is reserved beyond the download's reservation
   (`INSUFFICIENT_SPACE` when the pool cannot hold it);
3. `image.raw` is created agent-only (`0600`), pre-sized to the virtual size,
   and `qemu-img convert` writes it through the runner (its size cap is the
   virtual size); `source.part` is then removed;
4. the publish-time check, on the output's own descriptor: no access or
   default ACL, no group or other permission, owned by the agent, one link
   (the slot uid of the workload could reach the file while it ran);
5. the image is hashed while the publish can still be cancelled (a
   cancellation is an ordinary discard), then stamped, made `0400` and
   fsynced as a raw image is; the publishing record holds the raw digest,
   and the entry records the raw image's own digest and size (and the
   source's size), so hits and the deep scrub check the converted bytes.

One publish runs under a single deadline. Without a converter it is the
download's total timeout (the image cap at 50 MB/s plus 10 minutes). With a
converter it also covers the conversion and the hash of the output: the
`maxVirtualBytes` cap at 50 MB/s (at most 24 hours) is added, so a large,
mostly allocated image on a slow pool is not discarded on every retry for
want of time. The deadline is bounded above (24 hours for the download and 24
hours for the conversion, plus the 10 minutes).

The entry's format (and a binding's READY image format) is the *source*
format. The published file, and every disk cloned from it, is always raw:
a converted image's bytes are raw and guest-controlled, so any consumer must
open them explicitly as raw, never as qcow2 and never with format probing.
No separate published-format field was added (the published format is
always raw); `cache.Image.Format` and `ready.Image.Format` say so.

The conversion runs on the publish's own context: abandonment, the publish
deadline and a shutdown stop it (the runner kills its helper leaf). Any
failure (the runner's `ErrACLResidue` or `ErrFileChanged` included) discards
the staging, but only after the operation's helper leaf was killed through
the real fence and found empty; a kill that fails leaves the staging and the
open intent to recovery. Recovery kills the helper leaf of every open publish
whose record is not a raw image before it removes, quarantines or rolls
forward anything; without a converter it removes nothing and the pool's
recovery fails (it is retried). A roll-forward of a converted image hashes
the file it verified against its identity and publishes it only when the
hash matches the raw digest of the publishing record (journal field
`StorageOp.raw_sha256`); otherwise the staging is quarantined and the
publish ends not performed. Guards: `storage-helper-kill-first`,
`cache-converted-acl-check`, `cache-convert-reserves-output`,
`convert-virtual-size-cap`, `convert-refusal-sole-error`,
`cache-hash-before-detach`, `cache-roll-forward-raw-digest` and
`cache-format-check`. The unit tests use a
fake converter; `TestQcow2CacheEndToEnd` converts a qcow2 image made by the
static qemu-img through the cache with the real runner and the launcher's
test build (`make test-launcher`). An agent killed during a long conversion
on a real host (its leaf killed by the next start's recovery, no deleted
files held open on the pool, the space returned) is not shown yet.

**Not implemented yet.**

- Formats other than raw and `qcow2`.
- Authenticated sources: headers and credentials are not supported, so every
  source is public and an entry may serve every tenant. When authenticated
  sources arrive, a hit must not bypass the source's authorisation.
- An explicit proxy setting and a configured TLS trust bundle location.
- Metrics.

The agent starts the cache only with the `fakestorage` executor (see
[Disk bindings](#disk-bindings-development-builds)): it reads the allow-list
from the storage configuration file, recovers the cache in the start-up order,
runs eviction, trash collection and the scrub hourly, and passes
`Cache.Referenced` to storage compaction.

### Disk bindings (development builds)

A **binding** is the storage of one VM placement on a pool:
`vms/<vm-uid>/<binding>/` holding the root disk `disk.raw` (cloned from the
image cache with reflinks, or sparse-copied where the filesystem has none),
the empty data disks `data-<name>.raw` created with it, the NoCloud seed
`seed.iso` and the sealed `READY` record that mirrors their identities. The
package is `internal/agent/storage/binding`, part of the development build
only and Linux-only. The executor that uses it is `fakestorage` (fake VMs,
real storage); the Cloud Hypervisor executor will use the same API.

**Files and access.** Every directory and file is owned by the agent; the
VM's allocated unix uid reaches its disks and seed only through a POSIX
access ACL. Each new file is created exclusively, given its base mode with
`fchmod` (`0600`), stamped (`user.virtrigaud.stamp` = `<binding>/<op_id>`),
and only then given the complete ACL `{user::rw-, user:<vm-uid>:<perm>,
group::---, mask::<perm>, other::---}` (`rw-` for disks, `r--` for the seed);
`fchmod` is never called afterwards, since it would rewrite the mask. The
binding directory is `0700` with `user:<vm-uid>:--x`, mask `--x`; no pool
directory carries a default ACL. `vms/<vm-uid>` is `0711`. The seed stays
writable by the agent so that the agent's write pin can conflict with a
running VMM's read lock.

**Create** (the Create plan's `prepare-storage` step), under the binding lock:

1. Preconditions, before any record: the pool is ready, the owning operation
   is executing in the current enrolment, neither the storage nor the VM
   tombstone exists, the binding has no record and no directory (an existing
   directory is never overwritten: the step holds `inconsistent_store`).
2. Intent record (write-ahead: nothing exists on the pool before it).
3. The image from the cache. While the cache downloads, the step releases its
   storage-operation slot and its binding lock, and afterwards takes them
   back and checks again that its operation runs and its binding is not
   tombstoned. The intent record keeps the cache entry from being evicted.
4. Root size at least the image's (`SIZE_BELOW_IMAGE` otherwise, never a
   shrink); free space for the copy, the seed and a headroom
   (`INSUFFICIENT_SPACE`).
5. `staging/<vm-uid>.<binding>.<op_id>` with the directory ACL, fsynced; the
   root disk, the data disks and the seed, each fsynced and renamed from its
   `.part` name; the staging directory fsynced; each file's identity read
   on its own descriptor (birth time mandatory); `READY` written as
   `READY.part`, fsynced, renamed and the directory fsynced.
6. `staged` record, then `publishing` in one transaction that reads the
   owning operation (still executing in a current enrolment) and both
   tombstones; otherwise the staging is removed and the step is not
   performed.
7. The staging is renamed to `vms/<vm-uid>/<binding>` (never replacing
   anything), both directories fsynced, and the terminal commits with the
   pool marker bump: the operation done and the binding record live.

**Fenced delete** (the Delete plan's `storage-delete` step), under the
binding lock: the intent, the storage tombstone and the binding's
`deleting` state in one transaction (after which a create of the binding is
refused); the VM's processes killed and positive no-VMM evidence required;
every file opened for writing and pinned (an OFD write lock on the whole
file) in inode order, the evidence checked again; the binding directory
renamed to `trash/<op_id>` with both directory fsyncs under the pins; the
binding's staging entries removed (their helpers killed first); the trash
entry and an empty `vms/<vm-uid>` removed; the terminal with the marker
bump removes the binding record. The removal of an empty `vms/<vm-uid>`
and a publish's creation of it and rename into it both run under the pool
mutex, so one binding's delete never removes the directory under another
binding's publish. A delete of a binding with no record commits the
tombstone when no pool has its directory, and holds when one does.
`DeleteBinding` always writes the tombstone; only `UndoCreate`, the storage
half of a future compensation (sub-key with the compensation flag), does
not. Under the binding lock and before recording anything, an undo refuses
(`NOT_CREATED_BY_OPERATION`, not performed) a binding its own create did not
make, one that may have booted (or whose boot history cannot be read) and
one whose VM may run; it never kills a VMM (not even when it holds later).

**Disk grow** (the Reconfigure plan's `storage-grow` step, and the record of
a grow the VMM made itself). Only the root disk grows; a data disk is
created with the binding and keeps its size. Both entry points run under the
binding lock, and both refuse before recording anything when the owning
operation no longer runs, the binding has no record, is deleting, held or
tombstoned, a pending `READY` rewrite of an earlier grow cannot be completed,
the binding does not verify, or the target is zero or above the 2^62 cap.

- `GrowOffline(ref, vm, binding, target)` (VM stopped). A target below the
  disk's recorded smallest size (`size_min`) is refused definitely
  (`SHRINK_REFUSED`); a target equal to it, with the disk at least that
  large, is done with nothing changed and no marker bump. Otherwise the pool
  needs the growth plus the headroom (`INSUFFICIENT_SPACE`, overflow-checked
  like a create). Then: the write-ahead intent (re-reading the owning
  operation in the same transaction); positive no-VMM evidence (it never
  kills: `VMM_PRESENT` or `VMM_EVIDENCE_UNKNOWN`, both definite, recorded as
  not performed because nothing has changed yet); the OFD write pin on the
  verified descriptor of the disk (a lock holder is `VMM_PRESENT`); the
  evidence again; `ftruncate` to the target, only when the disk is below it
  (a disk already larger is never truncated down); `fsync` of the disk; the
  `READY` rewrite; the terminal with the marker bump (done, the binding's
  `size_min` and generation). The pin is released after the fsync.
- `RecordOnlineGrow(ref, vm, binding, target)` (VM running; the VMM's own
  resize step came first and holds its lock by design). No evidence, no pin
  and no extension: the disk is verified, and a disk below the target holds
  (`grow_size_below_target`: the VMM reported success). Otherwise the intent,
  `fsync` of the disk, the `READY` rewrite and the terminal are the same.
- `GrowGoal(ref, vm, binding, target)` follows the result table: done (also
  a grow whose `READY` rewrite is pending) is true; not performed is false,
  a positive observation; a hold or an unfinished record is an error. With
  no record it is true only when the binding's recorded `size_min` is
  exactly the target (a target below it is a refused shrink, never reached).

**The READY rewrite** (inside a grow). Under the binding lock: a stale
`READY.part` is removed; `READY.part` is created exclusively with the record
of the binding (generation plus one, the grow's `op_id` as writer, the root
disk's `size_min` at the target, everything else unchanged), written and
fsynced; renamed over `READY`; the binding directory fsynced; and the new
generation is committed in the grow's terminal transaction. A `READY.part`
left in the directory makes the binding unverifiable, so a crashed rewrite's
leftover is removed first by recovery and by the next rewrite.

*Recovery of a grow* (an open `resize` record, under the binding lock):

| Pool at recovery | Result |
|---|---|
| `READY` already rewritten for this operation (generation plus one) | the terminal is committed (also for a frozen enrolment: nothing new reaches the pool) |
| `READY` at the record's generation, the disk at or above the target | the disk is fsynced, `READY` rewritten, terminal committed |
| same, but the enrolment is frozen or retired | held (`frozen_resize`); nothing is rewritten |
| `READY` at the record's generation, the disk below the target | not performed (`GROW_REVERTED`); recovery never extends a disk: the extension never reached the disk, or power loss took it back |
| an online grow, the disk below the target | held (`grow_size_below_target`) |
| a generation that is neither the record's nor the next one | held (`ready_gen_mismatch`) |

**A `READY` rewrite that does not fit on the pool.** Only when creating or writing
`READY.part` fails for lack of space (ENOSPC or EDQUOT) after the disk grew, the grow is done:
the terminal commits with the binding's `size_min` at the target and a
*pending rewrite* (`{op, file, size_min, generation}`) in the binding record;
`READY` and the record's generation stay as they were, and the binding still
verifies because a file's size is only a lower bound. The pass of start-up
recovery that verifies every live binding completes a pending rewrite
(rewrite through `READY.part`, or find it already renamed by an interrupted
completion; one commit then stores the generation and clears the mark, with
no marker bump since the grow's own terminal bumped); a rewrite that still
does not fit stays pending, and the next grow of the binding completes it
first. An fsync or I/O fault, even one that reports ENOSPC or EDQUOT, is never
"no space": it holds the grow (`fsync_error`), latches the pool and records
the fault, in a grow and in a completion alike. A binding is marked held only
on definite evidence: a `READY` generation that fits neither case
(`ready_gen_mismatch`), or a disk below the size the grow recorded on a file
whose identity verified (`unverifiable`); a held binding refuses a grow
(`BINDING_NOT_LIVE`). Any other failure to verify leaves the rewrite pending,
reported like the start-up verification pass reports it, and retried.

**An open resize record.** The binding record carries an open-resize mark
(`open_resize`), set in the grow's intent transaction and cleared in its
terminal one (done or not performed). While it names a grow, another grow of
the binding is refused (`GROW_IN_DOUBT`) and so is a boot; both read the mark
from the binding record they already read, not the operation records. A grow
that failed after its extension without recording a hold, or that is held,
keeps the mark. Recovery keeps the mark in step with the resize records, which
win: a binding with an unfinished or held resize record is marked with it, a
mark for a finished or missing record is cleared. The repair derives each
mark again from the resize records under the binding lock, in the
transaction that writes it, so a record that changed after the scan (a grow
finished by a retry, say) never leaves a stale mark.

*Held grows.* A grow held for a retryable reason (`fsync_error`,
`pool_not_ready`, `unverifiable` and `binding_missing`) is run again:

- by recovery (start-up, and every later run of the pool's recovery,
  including the verification pass that `ack-fault` or `reregister` starts).
  An fsync fault latches the pool until `ack-fault`, so a grow held with
  `fsync_error` is resolved by the verification pass the acknowledgement
  starts, even on a pool that holds bindings;
- by the maintenance loop while the agent runs, on each ready pool: a batch of
  at most eight held grows per pass, the least recently tried first, so every
  held grow gets a turn (a binding whose lock stays busy for 30 seconds, a
  boot holding it say, is left for a later pass). A pass is bounded to five
  minutes over all pools. The first pass runs a minute after start; the wait
  doubles up to 30 minutes while a grow is held again or a retry fails, and
  goes back to a minute otherwise. A pool where the last pass found no
  retryable held grow is not scanned again until a grow hold is written on it;
- by a boot of the binding, under the binding lock the boot holds, after the
  boot's cheap checks (the pool is ready, else the boot is refused with
  `pool_not_ready`; READY names the boot's VM unix uid) and before it refuses
  the boot: when the cause has cleared, the grow finishes and the boot goes
  on; otherwise the boot is refused (`GROW_IN_DOUBT`) as before. After a
  retry the boot checks the pool again (a fault the retry met latches it) and
  refuses with `pool_not_ready` unless it is still ready. The grow's outcome
  is recorded even when the boot is refused;
- by the operator, with `vrtg-agent pool resume-grow --vm-uid <uid> --binding
  <id>` (root only, audited like `ack-fault`, with the binding it named, its
  pool and the outcome). It runs the grow the binding's open-resize mark
  names (else a grow held for a retryable reason), and answers done, not
  performed, or an error with what held it again. A held grow whose binding
  record is gone ends not performed (`NO_BINDING`).

None of these runs a grow whose enrolment is frozen or retired (the
maintenance pass leaves such grows out before it fills its batch): the
re-enrolment discard folds such a grow into its binding (which it holds),
and only a fenced Delete resolves it; start-up recovery keeps its own rule
for them (no new pool effect). Every commit of a retry checks, in its
transaction, that the grow's record still exists and is held and that its
enrolment is still current, so a discard that folds the grow while a retry
runs it wins and nothing is written back.

Each run reads the grow's record again under the binding lock and goes on
only while it is still held for a retryable reason, on a ready pool. Resuming
decides from `READY` and the store's generation and never extends a disk, so
it is safe: the grow ends done (READY and the store agree, the mark is
cleared and the VM boots), not performed when the disk is below the target
(`GROW_REVERTED`, the mark is cleared), or held again, possibly for a hard
reason when the run finds new evidence (a generation that fits no case, for
one). Every run is audited (`binding_grow_retried`, with who ran it, the
outcome and, when it is held again, the error it ended with).

Every other reason is *hard* and stays held through every recovery, retry and
boot, among them `ready_gen_mismatch`, `inconsistent_store`, `frozen_resize`,
`grow_size_below_target`, `pool_reregistered` (a grow that was open during a
reregister) and `marker_changed`. `resume-grow` refuses a hard hold
(`GROW_HARD_HOLD`) and has no force: the only resolver of a hard hold is a
fenced Delete, which destroys the binding's data. A held binding refuses
another grow and a boot until then.

Recovery of a grow refuses a tombstoned binding (`BINDING_TOMBSTONED`, not
performed, since the disk is going away) and holds one that is not live
(`inconsistent_store`), and reads the mode recorded in the intent strictly
(offline or online; anything else holds as `inconsistent_store`).

**Downgrade.** An older agent keeps the unknown `pending_ready_rewrite`
field when it rewrites a binding record and verifies against `READY`'s
smaller `size_min`, so a binding with a pending rewrite still verifies; the
plan version check refuses a downgrade while operations are open.

**Verification** (read-only): `READY` (seal, pool, VM, binding, generation
against the store's record), every file's inode, birth time and stamp
against `READY` and the store, its size, that it is a regular file with one
link owned by the agent, the exact access ACL entry set (never the `st_mode`
group bits) and, on labelling hosts, the label. At boot the seed's SHA-256
is compared too. **Boot** verifies, checks that `READY` names the VM uid it
is given and that no VMM runs (it never kills), and returns a handle that
keeps the binding lock and the verified files open until the VMM holds its
own lock on those inodes (`ConfirmLocked` probes with `F_OFD_GETLK`).
`Release` drops the binding lock only after `ConfirmLocked` succeeded on the
handle; before that it refuses with `ErrNotConfirmed` and keeps the lock, and
the caller kills the VMM, confirms its absence and calls `Abort`. Ignoring
that error without calling `Abort` leaks the binding lock and the handle's
descriptors for the life of the process; `Release` after `Abort` returns
`ErrNotConfirmed` harmlessly. `READY`
itself must be agent-only (`0600`, no extended ACL), and a store file record
without a role is unverifiable.

**Results** (normative for every storage step):

| Storage record of the step | `Run` returns | `Inspect` | `Goal` |
|---|---|---|---|
| `done` | nil | present | true |
| `not_performed` | wraps `ErrNotPerformed` (closed reason) | absent | false |
| none (`prepare-storage`), no request bytes | wraps `ErrNotPerformed` (`NO_REQUEST`) | absent | false |
| unfinished (only while a run is in progress) | in doubt | unknown | error |
| `hold{reason}` | in doubt (wraps `binding.ErrInDoubt`) | unknown | error |
| store read error | in doubt | unknown, error | error |

A hold is durable: a re-run of the step with the same reference answers
from it and never retries, even when it came from a transient failure (a
deadline during the kill or the no-VMM evidence); a new operation (a fenced
Delete) or an operator resolves it. The hold reasons are a closed set:
`publish_unverifiable`, `inconsistent_store`, `frozen_publish`,
`frozen_delete`, `binding_missing`, `journal_behind`, `pool_behind`,
`ready_gen_mismatch`, `frozen_resize`, `grow_size_below_target`,
`unverifiable`, `vmm_present`, `vmm_evidence_unknown`, `fsync_error`,
`marker_changed`, `pool_not_ready` and `pool_reregistered`. Every size of a binding is capped
at 2^62 bytes and the space computations are overflow-checked; a missing
birth time on a new file before the publish ends the step not performed
(`NO_BIRTH_TIME`).

A hold therefore ends `OutcomeUnknown` on both of the operation store's
paths (a live run that returned in doubt, and recovery), never
`FailedDirty`. Before the publish is recorded, a deadline or a stop removes
the staging synchronously (helpers killed first, on a bounded detached
context) and the step is not performed (`DEADLINE`); once the publish is
recorded it is finished, on a bounded detached context. Nothing keeps
running after a step method returns. An fsync or I/O fault holds the
operation (`fsync_error`) and latches the pool; running out of space before
the publish is not performed, never held.

**Plan order.** In every plan, `prepare-storage` is the last reversible
step before the first Once (or Irreversible) step, whose intent marks the
operation irreversible before it runs: no clean failure can follow a
published binding. `executor.CheckPlanOrder` checks a plan; a test runs it
over every executor's plans.

The `fakestorage` plans are Create `prepare-storage, define (Once), start`,
Delete `destroy (Irreversible), storage-delete (Irreversible)` and
Reconfigure `storage-grow (Irreversible), reconfigure`. The grow target is
the Reconfigure request's class default disk size (`DiskDefaults.SizeGiB`
in the desired configuration); a request that names none leaves the step a
no-op, and a Reconfigure, like a Create, needs its request bytes (an
accepted one that lost them waits for a redelivery). A grow step is
irreversible, so an operation that fails after it ends dirty, and a grow
interrupted before it left a storage record is `OutcomeUnknown` in recovery
(the goal is not observed, since recovery has no request bytes). The plans'
version is 2 (`executorPlanVersion`): an agent whose store holds an
operation that is not terminal from a version 1 plan refuses to start with
it.

**Recovery and start-up order** (with `--executor=fakestorage`):

1. Before attestation (no commit): every storage helper leaf is killed.
   Over the host helpers (`--dev-host-helper=storage`) the real fence acts
   only on the VM scope the scope watcher verified, and the watcher's first
   pass runs at step 2: the kill then runs there, right after that pass and
   before the pools, the cache and the bindings open. (Asked before it, the
   fence waited its scope wait and answered `no-VMM evidence unknown: the VM
   scope is not verified` on every start, logged at ERROR, and killed
   nothing.)
2. After continuity is established: the pools open and run their start-up
   checks (identity, epoch rule); the image cache and the bindings open, and
   the executor is attached.
3. For each pool whose checks passed: the cache's recovery, then the
   bindings' recovery: every unfinished create, grow or delete is finished or
   discarded from its records and the pool's state, under its binding lock,
   the operation the pool marker names first (its first commit absorbs the
   marker); an operation of a frozen or retired enrolment never has an
   effect rolled forward (`frozen_publish`, `frozen_delete`); staging no open
   create explains is removed, trash of finished deletes is collected, a
   binding directory without a record is reported (`unexplained_entry`),
   never removed; every live binding is verified, after completing a pending
   `READY` rewrite of a grow.
4. The pools become ready, the administration socket listens, then the
   operation store's recovery runs and reads the storage outcomes through
   the executor. A pool whose cache recovery fails, or whose binding
   recovery fails or leaves an operation it could not resolve, stays not
   ready (`RECOVERY_FAILED`, with `image_cache` or `bindings` as detail);
   its recovery runs again after one minute, doubling up to 30 minutes, for
   as long as the agent runs, and the pool becomes ready only once it
   succeeds: an administration command that re-checks the pool (refused or
   not) keeps it `RECOVERY_FAILED`. A recovery that runs again kills only
   the helpers of that pool's operations, and resumes an operation only when
   its record, read again under the binding lock, is still open (a live
   operation may have held it meanwhile). Live storage operations use only
   a ready pool, never a recovering or failed one.

At stop, after the runs drain, the storage operations reach a durable
sub-step and the cache's downloads stop, both bounded by the drain timeout.
Storage compaction runs after the operation store's own; the retired
enrolment discard hook folds held storage operations into their bindings.

**The storage API** (frozen; the Cloud Hypervisor executor calls it):

```go
type StepRef struct{ EnrolmentID, OpID []byte; Step uint16 }
type ImageRef struct{ URL string; Digest [32]byte; Format cache.Format }
type DataDisk struct{ Name string; Size uint64 }
type SeedContent struct{ UserData, MetaData, NetworkConfig []byte }
type BindingSpec struct {
	Pool      string
	VMUID     string
	BindingID []byte
	VMUnixUID uint32
	Image     ImageRef
	RootSize  uint64 // 0: the image's size
	DataDisks []DataDisk
	Seed      *SeedContent
}

func (m *Manager) PrepareBinding(ctx context.Context, ref StepRef, spec *BindingSpec) error
func (m *Manager) ResolvePrepare(ctx context.Context, ref StepRef) (executor.Evidence, error)
func (m *Manager) GrowOffline(ctx context.Context, ref StepRef, vm string, b []byte, target uint64) error
func (m *Manager) RecordOnlineGrow(ctx context.Context, ref StepRef, vm string, b []byte, target uint64) error
func (m *Manager) GrowGoal(ctx context.Context, ref StepRef, vm string, b []byte, target uint64) (bool, error)
func (m *Manager) DeleteBinding(ctx context.Context, ref StepRef, vm string, b []byte) error
func (m *Manager) UndoCreate(ctx context.Context, ref StepRef, vm string, b []byte) error
func (m *Manager) DeleteGoal(ctx context.Context, ref StepRef, vm string, b []byte) (bool, error)
func (m *Manager) Verify(ctx context.Context, vm string, b []byte) (Verification, error)
func (m *Manager) Boot(ctx context.Context, vm string, b []byte, vmUnixUID uint32) (*BootHandle, error)
func (m *Manager) Traces(ctx context.Context, op executor.Operation) (executor.Trace, error)

type BootHandle struct{ Disks []Attachment /* root, data disks by name, seed */ }
type Attachment struct{ ID, Path string; ReadOnly bool; Size uint64 }
func (h *BootHandle) ConfirmLocked(ctx context.Context) error // ErrNotLocked on timeout
func (h *BootHandle) Release()
func (h *BootHandle) Abort()
```

`StepRef.Step` is the step's index in its plan (a compensation sets
`storage.CompensationFlag`). Errors are `*binding.Error` with a closed
reason; `binding.ReasonOf` returns it. `Recover`, `CollectTrash` and
`Referenced` serve the agent's start-up, maintenance and compaction.

**Configuration** (development builds): `--executor=fakestorage
--dev-storage-config=<file>`. The file (a regular file, not writable by group
or others, at most 64 KiB, no unknown member):

```json
{
  "pools": [{"name": "pool-a", "path": "/srv/pool-a"}],
  "defaultPool": "pool-a",
  "profile": "standard",
  "imageSources": [{"id": "mirror", "host": "mirror.example.org", "pathPrefix": "/images/"}],
  "maxImageBytes": 0,
  "maxVirtualBytes": 0,
  "vmUIDBase": 200000,
  "vmUIDCount": 100000,
  "adminSocket": "/run/virtrigaud-agent/admin.sock"
}
```

A pool must still be registered with `vrtg-agent pool register` before it is
used; until then creates are not performed (`STORAGE_NOT_READY`). The
binding lock file `locks/bindings.lock` in the state directory is created
once and never unlinked. The Create step deadline defaults to the cache's
download timeout plus a copy of the size cap at 50 MiB/s plus 5 minutes; the
Delete step deadline to 15 minutes. `fakestorage` reads the image (`URL`,
`Checksum` as SHA-256, `Format`, raw when empty), the class's default disk
size (else the image's) and the disks from the Create request; the manager
fills the image from the VMImage's `spec.source.http` (see
[Cloud Hypervisor: `source.http`](image-preparation.md#cloud-hypervisor-sourcehttp)); meta-data defaults to the
instance id. A store that holds a storage record is refused to every
executor other than `fakestorage` and `cloudhypervisor`. With the development fence a fake VM has
no process: the evidence is "absent" and the kill does nothing.

**Mutation guards.** Every single check above has a guard named `storage-*`
in `internal/agent/internal/guard` (write-ahead intent, positive evidence,
fsync fault latch, tombstone re-check, delete tombstone, no-VMM evidence,
pins, helper kill first, binding lock, owner re-check at the publish and
after the cache wait, hold mapping, space and size checks, existence guard,
frozen enrolments, undo ownership, trash collection, every verification and
boot check, the grow's checks (no shrink, no truncation of a larger disk, live
binding, owner re-check, size below target, marker generation, stale
`READY.part`, recovery's generation and size checks, the pending rewrite's
record, completion and precedence, frozen enrolments) and one per durability
point, including the grown disk's fsync and the two of the `READY` rewrite),
each with a test that fails when
it is switched off; a static test checks that every fsync of the package
goes through a named durability point and that no `flock` is used.

**Not implemented yet.**

- Growing a data disk, and the Cloud Hypervisor call that makes an online
  grow (`RecordOnlineGrow` is its storage half).
- A cluster-wide VM uid allocator: the `cloudhypervisor` executor claims
  uids per host (below), and the fakestorage executor's fake VMs keep a
  hash of the VM UID. The `cloudhypervisor` executor's bindings use the
  real no-VMM fence (VM scope, per-VM leaf, privileged kill); the
  fakestorage executor keeps the development fence. Per-binding project
  quotas and SELinux labels are set through the host helper with
  `--dev-host-helper=storage`
  ([below](#per-binding-project-quotas-and-labels-development-builds)).
- The boot record `UndoCreate` needs (it refuses without one) and the
  compensation mechanism that would call it.
- Reporting storage readiness to the manager, metrics, the exhaustive crash
  model and the testbed and hardware evidence runs.

### Cloud Hypervisor executor (development builds)

`--executor=cloudhypervisor` runs real Cloud Hypervisor VMs on the agent's
local storage: one host, up to ten NICs, each on one of the host's
preconfigured Linux bridges
(see [VM networking](#vm-networking-development-builds)), development builds on Linux only
(package `internal/agent/executor/cloudhypervisor`). It needs
`--dev-storage-config` with a `cloudHypervisor` section and
`--dev-host-helper=storage`: the VMMs start through the host helpers, and
the bindings' fence is the real one over the VM scope (never the
development fence).

```json
{
  "cloudHypervisor": {
    "firmware": "/usr/share/cloud-hypervisor/CLOUDHV.fd",
    "runtimeDir": "/run/virtrigaud-agent/ch",
    "maxVCPUs": 16,
    "maxMemoryMiB": 65536,
    "serialMaxBytes": 1048576
  }
}
```

`firmware` is required: a clean absolute path to a regular file owned by
root and not writable by group or others (the executor refuses to start
otherwise). The agent also requires it to be the cloud-hypervisor launcher
profile's firmware path,
`/usr/lib/virtrigaud/runtimes/cloud-hypervisor/firmware/ch-13b4963ec4/CLOUDHV.fd`
(the launcher verifies that file and Landlock lets the VMM read no other), and
refuses to start the executor otherwise; give the path itself, not a symbolic
link to it. `runtimeDir` must be a private directory of the agent (mode
0700, not a symbolic link; created when missing). Every directory above the
runtime directory and above the firmware, both as written and with symbolic
links resolved, must be owned by root or the agent and not writable by group
or others: a path below a shared temporary directory is refused. The agent's
own uid must not be inside the VM uid range. The other members are
optional and show their defaults. The section sits beside the other members
of the storage configuration file.

**The agent's unit for this executor.** The packaged `vrtg-agent.service`
runs `vrtg-agent run` with no executor. A drop-in selects the executor, and
gives the unit the two things its `ProtectSystem=strict` otherwise withholds:
a writable runtime directory under `/run` and write access to each pool. For
one pool at `/srv/vrtg/pool-a` (a mount unit named
`srv-vrtg-pool\x2da.mount`; use `systemd-escape -p --suffix=mount <path>` for
yours),
`/etc/systemd/system/vrtg-agent.service.d/cloudhypervisor.conf`:

```ini
[Unit]
After=srv-vrtg-pool\x2da.mount

[Service]
ExecStart=
ExecStart=/usr/lib/virtrigaud/vrtg-agent run --executor cloudhypervisor --dev-storage-config /etc/virtrigaud/storage.json --dev-host-helper storage
RuntimeDirectory=virtrigaud-agent
RuntimeDirectoryMode=0700
RuntimeDirectoryPreserve=yes
ReadWritePaths=/srv/vrtg/pool-a
```

Then `systemctl daemon-reload` and `systemctl restart vrtg-agent.service`.

- The empty `ExecStart=` clears the packaged command line; without it systemd
  refuses a second one. The three flags are the ones the executor needs (see
  above). The other flags keep the defaults of the packaged layout (state
  directory `/var/lib/virtrigaud-agent`, signer socket
  `/run/virtrigaud-signer/signer.sock`, signer key file
  `/var/lib/virtrigaud-signer/host.key`, listen address `:9460`;
  [`internal/agent/config`](../internal/agent/config/config.go)). Add
  `--listen-address` to serve another port.
- `RuntimeDirectory=virtrigaud-agent` makes `/run/virtrigaud-agent`, owned by
  the agent's user. The executor's runtime directory (`cloudHypervisor.runtimeDir`,
  default `/run/virtrigaud-agent/ch`) and the pool administration socket
  (`/run/virtrigaud-agent/admin.sock`) live in it. The executor's directory
  must be private (`0700`), so keep `RuntimeDirectoryMode=0700`.
- `RuntimeDirectoryPreserve=yes` keeps the directory when the agent stops, so
  a running VMM's API socket and serial file are still there after an agent
  restart.
- `ReadWritePaths=` lists each pool's mount point and nothing else: the agent
  reads and writes the pool directly, and every other path stays read-only. The
  two helper units that touch the pool (`vrtg-helper-fs.service` and
  `vrtg-helper-vmm.service`) need the same line in their own drop-ins (see
  [Filesystem role](#filesystem-role) and
  [VM leaves and VMMs](#vm-leaves-and-vmms-development-builds)), and
  `/etc/virtrigaud/helper.json` and the storage configuration must name the pool
  (see [Units and configuration](#units-and-configuration) and
  [Storage pools](#storage-pools-development-builds)).
- No capability, device or system call setting of the packaged unit is
  relaxed.

This drop-in is what ran in the first test of a host installed from
a bundle (with `--listen-address :9461` and the packaged paths written out; the
packaged defaults are the same paths).

**The unit that stops VMs at host shutdown needs a drop-in too.** The packaged
`vrtg-vm-shutdown.service` runs `vrtg-agent shutdown-vms` with no flags, so its
executor is `none`, which has no VM to stop
([`StopAll`](../internal/agent/executor/none/none.go)): at a host shutdown the
guests would not be stopped gracefully, only killed when the VM scope stops.
`shutdown-vms` takes the same flags as `run`
([`shutdownCommand`](../cmd/vrtg-agent/shutdown.go)), and with
`--executor cloudhypervisor` the flag check requires `--dev-storage-config` and
`--dev-host-helper storage` as well (it asks no helper at shutdown, but it
refuses the flags without them). `/etc/systemd/system/vrtg-vm-shutdown.service.d/cloudhypervisor.conf`:

```ini
[Service]
ExecStop=
ExecStop=/usr/lib/virtrigaud/vrtg-agent shutdown-vms --executor cloudhypervisor --dev-storage-config /etc/virtrigaud/storage.json --dev-host-helper storage
```

The packaged unit already has write access to the agent's state directory and
runs as the agent's user; the drop-in changes nothing else. The service must be
active before any VM runs, because a oneshot unit with `RemainAfterExit=yes`
runs its `ExecStop=` only when it is active at the shutdown. After the drop-in,
without a reboot:

```bash
systemctl daemon-reload
systemctl start vrtg-vm-shutdown.service
```

Check, before you start a VM and after every change of the storage
configuration, that the unit is loaded and active and carries the flags:

```bash
systemctl show -p LoadState,ActiveState,ExecStop vrtg-vm-shutdown.service
```

`LoadState=loaded`, `ActiveState=active`, and an `ExecStop` line whose `argv[]` has `--executor
cloudhypervisor`, is what to expect. Neither starting the unit nor a
maintenance stop of it stops a VM (the unit has no `ExecStart=`, and
`shutdown-vms` stops VMs only while the host is shutting down). The log line `every VM stopped for the host shutdown`
means only that the executor's `StopAll` returned without error: no VMM was left
running and no step failed. It does not say how each guest ended. A guest that
did not stop on the power button within the shutdown wait is killed (its VMM is
asked to exit, then ended), and that is not an error, so the line is the same
for a guest that shut down cleanly and for one that was killed after the wait.
With executor `none`, which a unit without the agent's executor flags uses, the
command does not log that line: a development build logs a warning that no
executor is configured, so it stopped nothing and did not look for VMs, and a
release build logs plain information that it has no executor. Neither says
anything about guests. With this drop-in, two shutdowns of one nested host
installed from the system extension image stopped every VM cleanly before the VM
scope stopped, and so did one shutdown of a nested host installed from the
tarball.

**The VMM interface.** The executor never starts or signals a process
itself. It calls a narrow interface, which the agent wires to the host
helpers' VM leaves and VM spawns:

```go
type VMM interface {
	EnsureLeaf(ctx context.Context, vmUID string, unixUID uint32, memoryMiB uint64) error
	Spawn(ctx context.Context, s VMSpawn) (Process, error) // refuses a populated leaf
	Find(ctx context.Context, vmUID string) (p Process, found bool, err error)
	Kill(ctx context.Context, vmUID string) error   // returns once the leaf is empty
	Remove(ctx context.Context, vmUID string) error // the empty leaf and its uid binding
}
```

`VMSpawn` carries the VM UID (the leaf name), the VM's unix uid, its vCPUs
and memory, the API listener, the firmware, the root disk, the data disks,
the seed, the serial output file and the VMM log file. An implementation
must keep two promises: the VMM never calls `listen()` again on the
inherited API descriptor (nor binds another socket at its path), and the uid
it runs the VMM under is never the agent's uid. The executor refuses every
step without an implementation, and the agent refuses to start the executor
(`StorageConfigInvalid`) rather than run it without one.

**The implementation over the host helpers.** The agent wires the interface
to the `vmm` helper (`internal/agent/daemon/chvmm_dev.go`), following the
contract in the GoDoc of `internal/agent/hostsup`:

- `EnsureLeaf` is `CREATE_LEAF` of kind VM with the VM record's uid
  (`vm_uid`), the verified scope generation, a `memory.max` of the guest
  memory plus 512 MiB and the configured maximum `pids.max`; an answer that
  does not bind that uid is refused.
- `Spawn` is `SPAWN` of kind VM with the `cloud-hypervisor` profile, the
  vCPUs and memory parameters, and four descriptors: the serial file as
  standard output, the VMM log as standard error, the API listener and the
  binding directory (the directory holding the root disk, the seed and every
  data disk, opened `O_RDONLY|O_DIRECTORY`). The binding directory must be
  on the default pool's mount and the VM scope's spawn gate must allow the
  pool (the scope is ordered after the pool's mount), and the firmware must
  be the profile's. The pidfd of the answer is not kept: the VMM is
  identified by its pid and start time and found through its leaf.
- `Find` reads the leaf through the real fence: an empty or absent leaf is
  not found. A populated leaf is found with the one process `SCAN_VMM` (about
  this VM alone) lists
  in it (its pid and start time), running as the uid the VM claims (the
  executor passes it; the helper bound it to the leaf). A start in flight
  (pid 0), no listed process, several, a process of another uid (or any
  process, for a VM that claims no uid), an incomplete scan, or an
  overflowed one (`overflow` or `vmms_overflow`, even with exactly one
  match: another process may have been cut off) is an error, never not
  found.
- `Kill` is the real fence's kill (`KILL_LEAF`, then the agent's own read of
  the leaf); `Remove` is `REMOVE_LEAF`, which releases the helper's binding
  of the uid to the leaf.

**The API socket is the agent's.** The agent creates
`<runtimeDir>/<vm-uid>/` and its `api/` directory (owned by the agent, mode
0700, checked to be private directories, never symbolic links), binds and
listens on `api/api.sock` (mode 0600) itself, and hands the listening
descriptor to the VMM (`cloud-hypervisor --api-socket fd=N`); the VM uid
needs no access to the directory. The agent connects to the socket it
created, by path, and refuses every connection whose peer uid
(`SO_PEERCRED`) is not the agent's: for a unix stream socket the
credentials are those of the process that called `listen()`, so a socket
put at the path under any other uid is refused before a request is sent.
The pid is not compared: it is that of the agent process that listened,
which an agent restart replaces while the VMM keeps serving the socket. The
identity of the VMM process itself comes from its leaf (`Find`), not from
the socket.

**Configuration over the API.** The VMM is started with its API socket
only. The agent sends the whole VM configuration with `vm.create`: vCPUs
(boot and maximum equal), memory, the firmware payload, the root disk (raw,
read-write), the data disks, the NoCloud seed (raw, read-only), serial
output to the VMM's standard output (`Tty`), no console and no network
device; a NIC is added afterwards with `vm.add-net` (see
[VM networking](#vm-networking-development-builds)). The API client dials only the socket derived from the VM UID under
the runtime directory (`<runtimeDir>/<vm-uid>/api/api.sock`, at most 107
bytes), keeps no connection, follows no redirect, bounds every call by a
timeout (5 s, 30 s for `vm.create` and `vm.boot`) and refuses a response
above 256 KiB.

**Plans.**

| Kind | Steps |
|------|-------|
| Create | `prepare-storage`, `launch` (Once), `boot`, `wait-running` |
| Delete | `stop`, `kill` (Irreversible), `storage-delete` (Irreversible), `forget` |
| Power on | `boot`, `wait-running` |
| Power off | `power-off` |
| Reboot | `reboot`, `wait-running` |
| Graceful shutdown | `shutdown` |

- `prepare-storage` claims the VM's unix uid, creates the VM's leaf
  (`CREATE_LEAF` kind VM, which binds the uid to it in the vmm helper) and
  prepares the binding, in that order. The leaf is created here, before the
  once-only `launch` step's intent, because the vmm helper caps the VM
  leaves (`vmLeaves.maxVMLeaves`): a Create beyond the cap is refused
  (`OUT_OF_RANGE/leaf_count`) while its failure is still clean, so it ends
  `FAILED_CLEAN` with reason `host_capacity` and the manager retries it
  after its backoff (`Ready=False/OperationHostAtCapacity`), instead of a
  launch failure that would leave the VM Failed. The leaf a Create holds is
  never refused by the cap again: `launch` re-limits it. The agent also
  reports the cap in its signed host inventory (`max_vms`, see
  [VM limit](#vm-limit)), so the manager's scheduler does not place a new
  VM on a host whose placed VMs already reach it while another host has
  room; the refusal remains for whatever the scheduler cannot see. When the leaf or
  the binding is definitely not made (the cap, no space, an image failure),
  the step removes the leaf and releases the uid claim, when it made the
  claim itself, so the clean failure that follows leaves nothing on the
  host; a claim that was already there, and its leaf, are kept. A leaf that
  cannot be removed keeps the claim and leaves the step in doubt. The NIC
  intent is recorded later, by `launch`, so a cap refusal at this step
  leaves no NIC record and no TAP: the network backend is never asked
  anything. A uid claim that cannot be read (the listing fails, or a claim
  file is unreadable or corrupt) may be this VM's own, with its leaf or
  binding from an earlier run: the step then fails in doubt, never
  `not_performed`, and its inspection is unknown (the VM is held
  `OUTCOME_UNKNOWN`) when the claim cannot be read, or when it finds the
  binding absent while a claim of this VM for this binding exists (guard
  `ch-prepare-inspect-claim`). Guards:
  `ch-prepare-reserves-leaf`, `ch-prepare-removes-own-leaf`.
- `launch` writes the VM record, verifies the binding for a boot (the
  storage API's `Boot`), spawns the VMM, waits for `vmm.ping` and sends
  `vm.create`. It refuses, having done nothing, while a VMM of the VM is
  found. A failure after the spawn kills the VMM; once the leaf is seen
  empty, the step reports that it did nothing, and the killed VMM's process
  (pid and start time) is cleared from the VM record (guard
  `ch-discard-clears-pid`; a record that cannot be cleared leaves the step
  in doubt). The Create then fails dirty,
  because its binding, uid claim, leaf and runtime directory are on the
  host, but it does not hold the VM: the VM's Delete is admitted and
  removes them all. A VMM not confirmed gone keeps holding the VM.

  **A launch counts as done only with every NIC the VM asks for.** The
  launch records, with the NICs, how many the Create asked for
  (`requestedNICs`). A launch step in doubt (a NIC whose TAP could not be
  made and then not released either, a VMM whose kill did not take, an
  agent stop or a host reboot) is decided by inspection:
  - never done while a NIC of the record is being released (guard
    `ch-launch-inspect-nics`), or while the record holds fewer NICs than
    its launch recorded or than the Create's request asks for (guard
    `ch-launch-inspect-request`);
  - otherwise done, whether or not its VMM is still there, unless a VMM is
    found under a boot handle the agent keeps, which must then hold exactly
    the recorded NICs (guard `ch-launch-inspect-nics`). No `vm.boot` was
    ever sent while the launch is in doubt (the boot step's intent is
    recorded only once the launch is done), and the boot step kills a VMM
    it keeps no handle for, sees its leaf empty, and spawns a new one under
    a fresh verification, with every NIC added and read back. So an agent
    stopped between the spawn and `vm.create`, or in the middle of the
    NICs' `vm.add-net`, or a host rebooted after the launch, ends with the
    Create completed and the VM running with all its NICs;
  - a record written before `requestedNICs`, read without the Create's
    request, counts as done only when its VMM is found holding the recorded
    NICs; a recorded pid is no evidence (guard `ch-launch-inspect-vmm`).

  A launch that is not done holds the Create `OUTCOME_UNKNOWN`: its `boot`
  never runs, so the VM never starts without a NIC it asks for. For
  example, with the net helper
  stopped during a Create, the NIC's prepare fails, the VMM is discarded,
  and the NIC's release fails too: the NIC stays recorded, marked
  releasing, and the Create is `OUTCOME_UNKNOWN` (when the release
  succeeds, nothing of the launch is left and the Create fails dirty with
  `not_performed`). The network reconcile finishes the release once the
  helper is back; nothing can start the held VM, and after an approved
  `operation_release` its plain Delete cleans the host.
- **A SPAWN lost to the vmm helper is spawned again.** When the spawn's
  call was lost to the helper (its socket or listener missing while it
  restarts, the connection reset or closed before the answer, or a
  `LAUNCHER_UNVERIFIED/helper_changed` or `BUSY/draining` refusal of a
  helper about to restart: `ErrHelperLost`), and the discard above then
  killed the leaf and found no VMM in it, `launch` waits until the helper
  identifies itself again (`IDENTIFY` on the vmm role, with the same
  protocol version and configuration digest, and a verified scope), probing
  after a wait that starts at the poll interval and doubles up to 5 s, then
  verifies the binding afresh and spawns again, in the same run: under the
  same step intent and witness. At most `SpawnRetries` (default 3, at most
  10) more spawns, and at most `SpawnRetryWait` (default 30 s, at most
  2 min) of waiting in all; when they run out the step is not performed, as
  before. A spawn that may have run (the kill not confirmed, a VMM still
  found, a find that fails) is never spawned again: it stays in doubt and
  goes to inspection, and the boot handle keeps the binding locked. Any
  other spawn failure (the helper answered with another refusal, a timeout,
  a protocol error) is not retried either. The `boot` step's relaunch (after
  an agent restart, and power on) uses the same rule. Guards:
  `ch-spawn-retry-confirmed-empty`, `ch-spawn-retry-helper-lost`,
  `ch-spawn-retry-awaits-helper`, `ch-spawn-lost-classified`,
  `ch-leaf-cap-is-capacity`.

  At most once: the step's effect is a VM created by `vm.create`. A retry
  follows only a spawn whose leaf the agent killed and then read empty, so
  any VMM that spawn started is gone, and it was never sent `vm.create` (the
  agent sends it only after a spawn answers) and never opened a disk (Cloud
  Hypervisor opens them at `vm.boot`). The witness and the step intent are
  the same ones: after a crash during a retry, recovery inspects the step by
  the operation's launch identity as before and never runs it again.

  With a NIC: the NIC intent is recorded in the VM record before the first
  spawn, and stays recorded across the retries (nothing is released between
  them). A retry only follows a lost SPAWN, which comes before `vm.create`
  and so before the NIC is prepared and its queue opened: no queue was ever
  passed to a VMM that is retried away (a VMM killed by a discard closes
  whatever it held). Each attempt that reaches `vm.create` runs the whole
  NIC path for its own VMM: `Prepare` finds the TAP when it exists (a power
  on, a relaunch) and never makes a second one, a new queue is opened and
  passed with `vm.add-net`, the agent's copy is closed, and `vm.info` must
  show exactly the recorded NIC. Each discard sets the TAP down; the boot
  sets it up again right before `vm.boot`. When the retries run out, the
  launch releases its TAPs as for any launch that did not happen, or is in
  doubt when it cannot.
- `boot` reads the VMM (its leaf and `SCAN_VMM`), sends `vm.boot`, waits
  until the VMM holds a lock on every verified file (`ConfirmLocked`), then
  releases the binding lock. A read that is unknown is read again every poll
  interval within the socket wait (10 s; guard `ch-boot-read-settles`): a
  scan can answer unknown for a moment, and the step never decides on one
  such answer. A read still unknown then, with the boot handle this
  operation's own launch kept (`vm.create` done, no `vm.boot` ever sent),
  discards the VMM: no boot is sent to a VMM that cannot be read, the leaf
  is killed and read empty (the fence's own read, not the scan), the handle
  is dropped and the step is not performed (guard
  `ch-boot-unread-discarded`). The Create then fails `not_performed`, which
  does not hold the VM, and its Delete removes the rest. Any other unknown
  read keeps the handle and the step goes to inspection, as before.
  Cloud Hypervisor opens the disks at `vm.boot`, not at `vm.create`, and the
  boot handle lives in memory: after an agent restart between `launch` and
  `boot`, the step kills the never-booted VMM, sees its leaf empty, and
  launches it again under a fresh verification. Two VMMs of one VM never
  exist at once. A VMM found booted is done; a VMM that is gone is launched
  again (this is also power on). A boot (a Create's, a power-on's, a
  restart's of a stopped VM) refuses, not performed and before anything is
  booted or spawned, while a NIC of the VM record is being released, the
  record holds fewer NICs than its launch recorded, a NIC the Create asks
  for is not recorded, or a created VMM it would boot does not hold the
  recorded NICs (that VMM is discarded); guard
  `ch-boot-refuses-missing-nic`. Before a Create's boot spawns a new VMM, the
  net helper is asked again, at that moment, whether it enforces the
  recorded NICs' anti-spoofing modes (after a host reboot or a helper
  restart its state may differ from what the launch checked); when it does
  not, the boot is not performed and nothing is spawned (guard
  `ch-boot-respawn-filter-checked`; a power-on or restart asks the same in
  its network authorisation check). A Create's boot of a created VMM it
  holds is checked the same way before anything is booted: a helper that
  stopped filtering since the launch gets the VMM discarded and the boot
  refused, not performed (guard `ch-boot-held-filter-checked`). A launch
  inspection that finds no VMM while a boot handle of the VM is kept (a kill
  the agent could not confirm) is unknown, never done (guard
  `ch-launch-held-absent-unknown`). A boot whose `vm.boot` was sent (its
  answer failed, or the VMM then did not hold the verified files) is in
  doubt even once its VMM is discarded: the guest may have run (guard
  `ch-boot-sent-in-doubt`). A power-on whose NIC's TAP cannot be made
  (the net helper is down) fails `not_performed` with nothing started and
  the NIC still recorded, and succeeds with it once the helper is back.
- `wait-running` waits, up to one minute, until `vm.info` reports `Running`.
  A Create's `wait-running` resumed after an agent restart or a host power loss
  (the store's recovery found the step's intent, recorded by an earlier agent
  process) that finds the VM's VMM positively gone
  (the VMM interface finds the VM's leaf empty or absent in the verified VM scope)
  boots the VM again exactly as `boot` does for a VMM whose handle was lost (a fresh
  verification of the binding, the NIC and filtering checks of a respawn), then
  waits again (guard `ch-resumed-wait-boots`). The launch is never run again. A VMM
  read that is unknown (an unverified scope, a scan that could not complete) spawns
  nothing and fails the wait as before, and a wait that was not resumed (including a
  retry in the same agent process after a store error), or of a power-on or reboot,
  never boots.
- `stop` presses the power button and waits up to one minute; a guest that
  does not stop is left to `kill`. `shutdown` does the same and fails when
  the guest does not stop: a graceful shutdown never forces.
- `power-off` sends `vmm.shutdown`, waits up to 10 s, then kills the leaf.
- `kill` kills the leaf and checks it is empty; its goal is the leaf's
  absence.
- `forget` releases the VM's TAPs (those its record lists, then every other
  TAP whose stamp names exactly the VM and the placement: a crash between a
  TAP's creation and the record's write), then removes the runtime directory,
  the VM leaf (which releases the helper's uid binding), the VM record and the
  uid claim, in that order, and refuses while a VMM is found. A leaf that
  cannot be removed keeps the record and the claim.

Reconfigure is not supported yet. A Create needs its request bytes; every
other kind runs from the VM record.

**State.** Describe reports a VM that exists while its record or its VMM
does, and powered on while `vm.info` reports `Running` or `Paused`. A VMM
whose API does not answer is unknown: nothing is decided from it. The agent's
`Describe` of an existing VM then reports the power state `Unknown`
(likewise while the VM scope is not verified, so the fence cannot read the
leaf), never an empty one: the manager acts on no power state it cannot
classify, where an empty state read as a mismatch and powered the VM on.
Guard: `describe-unknown-power`.

**VM unix uids.** Each VM gets a uid of its own from the configured range
(`vmUIDBase`, `vmUIDCount`), claimed exclusively on this host: the claim is a
file named by the uid, linked into place, so two VMs never hold the same
uid. `forget` releases it.

**Serial output.** The VMM writes the guest's serial output to a pipe
(its standard output; the helper refuses a file there) that the agent drains
into `<runtimeDir>/<vm-uid>/serial.log` (mode 0600, owned by the agent, opened
without following a symbolic link). The VMM never holds the file. The drain
itself keeps the file bounded: after every 64 KiB it writes, every byte older
than the newest `serialMaxBytes` (rounded down to a page) is deallocated (a
hole is punched; a file system without holes gets the file truncated to
zero), so the space the file holds never exceeds `serialMaxBytes` plus about
100 KiB, whatever the guest writes. (A periodic trim once a second does the
same, but it is not what bounds the file.) The drain also reads at most
64 KiB a second per output (bursts of 256 KiB). Out of that budget it stops
reading until the budget refills: a flooding VMM's output waits in its own
pipe, and once the pipe is full the VMM's writes fail (below) and it drops
them, so a flood costs the agent no CPU. When the drain resumes after such
a pause it writes a marker line, `[virtrigaud: output paused, limited to N
bytes/s; the VMM may have dropped output meanwhile]` (at most one a
second). A read that answers `EAGAIN` is retried after a short wait (and
logged once), never taken for the pipe's end. Nothing grows while the agent
is down.

The write ends the VMM gets are non-blocking (`O_NONBLOCK`, set by the agent
before it hands them over, without ever putting them in blocking mode; the
`vmm` helper accepts a non-blocking write-only pipe and starts the VMM
without changing the flag). A serial write therefore never stalls the vCPU
that makes it. Three cases:

- **With the file descriptor store** (the packaged unit sets
  `FileDescriptorStoreMax=512`), the agent keeps the read end of each pipe
  in systemd's store when it launches the VMM, named `<vm-uid>-serial` and
  `<vm-uid>-log`. systemd keeps the store across the unit's automatic
  restarts (`Restart=`, after the agent exits or fails), so the pipe keeps a
  reader and, while the agent is down, the VMM's output waits in the pipe (its capacity is raised to 1 MiB where the
  host allows it). At start, the agent takes the descriptors systemd gives
  back (`LISTEN_FDS`, `LISTEN_FDNAMES`) and drains each one into its file
  again, but only when its name is a VM's serial or log pipe, it is the read
  end of a pipe, and the VM has a record on this host. Any other descriptor
  is closed and dropped from the store (`FDSTOREREMOVE=1`). Forgetting a VM
  drops its two pipes from the store, a relaunch replaces them, and systemd
  drops a pipe by itself once its VMM has exited (the pipe hangs up).
- **A full pipe** (the agent down for longer than 1 MiB of output takes):
  the VMM's writes fail with `EAGAIN` and never block. Cloud Hypervisor
  drops the byte of a failed serial write (rechecked on v55.0: its serial
  port still writes each byte once and keeps none on failure), so output
  past the buffered 1 MiB is lost and the guest keeps running.
- **Without the store** (no notification socket, or a unit without
  `FileDescriptorStoreMax=`), the read ends live only in the agent: when it
  stops, the VMM's serial and log writes fail with `EPIPE`, never block, and
  what the VMM writes until its next launch is lost.

The flag belongs to the open file description the VMM holds, so a VMM could
clear it; that only lets its own writes block on a full pipe, stalling
itself and no one else.

Whether the store survives a stop of the agent is systemd's rule, not the
agent's. The systemd manual says the store is closed when the service is fully
stopped and no job is queued or running for it, and, from systemd 254, that
`FileDescriptorStorePreserve=` changes this (default `restart`: kept while the
unit is active or restarting, or a job is queued for it). What is known:

- An automatic restart (`Restart=`) keeps the store. This is what the unit's
  `FileDescriptorStoreMax=` is for.
- `systemctl restart vrtg-agent.service` kept it in the one test of it, on
  systemd 255: the serial file of a running VM went on growing across the
  restart. Other systemd versions were not tested.
- `systemctl stop` leaves the unit stopped with no job, so by the manual the
  store is closed then. Not tested. After it, a running VMM's serial and log
  writes fail with `EPIPE` as without the store, and what it writes until its
  next launch is lost.

Do not rely on serial output surviving a stop or a restart of the agent. On
systemd 254 or later a drop-in keeps the store across a stop as well (it stays
until the unit is removed from memory); it has not been tested either:

```ini
# /etc/systemd/system/vrtg-agent.service.d/fdstore-preserve.conf
[Service]
FileDescriptorStorePreserve=yes
```

followed by `systemctl daemon-reload`.

The tail is available to the agent
for debugging and evidence; it is never put into a Kubernetes status. The
VMM's own log (its standard error) is another pipe the agent drains into
`<runtimeDir>/<vm-uid>/vmm.log`, opened and bounded the same way.

**Files.** The VM records and uid claims live in
`<state-dir>/cloudhypervisor-executor/`; the store's executor check refuses
a switch between this executor and any other. A record is written to
`<vm-uid>.json.tmp` and renamed into place, and a claim is written to
`uids/.claim-<vm-uid>`, linked onto its uid's name and then removed, so an
agent that stops in between leaves a temporary file that nothing reads. At
each start, once the operation store is open (the state directory locked)
and before its recovery, the agent removes these temporary files and only
these (regular files of exactly those names, with a well-formed VM UID):
never a record or a claim. It logs how many it removed; a failure is logged
and the rest are removed at the next start.

**Mutation guards.** `ch-temp-sweep-only-temps`, `ch-vmm-required`, `ch-socket-path-checked`,
`ch-response-bounded`, `ch-launch-refuses-live`, `ch-discard-clears-pid`,
`ch-launch-inspect-vmm`, `ch-launch-inspect-nics`, `ch-boot-refuses-missing-nic`,
`ch-launch-inspect-request`, `ch-boot-respawn-filter-checked`, `ch-boot-sent-in-doubt`,
`ch-launch-held-absent-unknown`, `ch-boot-held-filter-checked`, `ch-prepare-inspect-claim`,
`ch-relaunch-kill-confirmed`, `ch-serial-bounded`,
`ch-uid-claim-exclusive`, `ch-held-boot-unknown`, `ch-api-peer-checked`,
`ch-firmware-root-owned`, `ch-reboot-confirms-held`,
`ch-path-parents-private`, `ch-leaf-uid-bound`, `ch-spawn-pool-gated`,
`ch-find-populated-unknown`, `ch-firmware-profile-path`,
`ch-prepare-reserves-leaf`, `ch-prepare-removes-own-leaf`,
`ch-spawn-retry-confirmed-empty`, `ch-spawn-retry-helper-lost`,
`ch-spawn-retry-awaits-helper`, `ch-leaf-cap-is-capacity`,
`ch-spawn-lost-classified`, `capacity-reason-clean-only`,
`ch-boot-read-settles` and `ch-boot-unread-discarded`, each with a test that
fails when it is switched off.

**Unconfirmed boots.** While a boot handle of a VM is kept (its lock
confirmation did not finish, or a failed VMM could not be confirmed gone),
the inspection of a boot, reboot or wait-running step is unknown, never
done, even though the VMM runs, and a reboot of that running VM confirms it
first or fails: the operation ends `OutcomeUnknown` and the
binding stays locked. The kill that cleans up a failed launch or boot runs
even after the step's deadline, bounded by 10 s.

**Known limits.**

- A VM found running after an agent restart is taken as booted: there is no
  durable record that a boot was still waiting for its lock confirmation
  (closing that needs re-probing the VMM's locks, or a kill and relaunch).
- The serial pipe's read end is kept in systemd's file descriptor store, not
  only in the agent: whether a running VMM's serial output is still captured
  after an agent stop or restart depends on systemd (see **Serial output**
  above). A VMM's output is lost whenever the store is closed, until the VM's
  next start.
- A guest that does not answer the power button within the executor's
  power-off wait (60 s) is ended with `vmm.shutdown` at a host shutdown: the
  host's shutdown does not stall, but that guest is not stopped cleanly.
- uid claims whose VM record is gone are not collected. A clean Create
  failure releases a claim its own run made, but a run that resumes after
  an agent restart finds the claim already there and keeps it, so a claim
  can still be left behind in that case, with the VM leaf `prepare-storage`
  made for it (which counts against the VM leaf cap). The same holds when
  the step's own leaf removal fails: the step is in doubt, but its
  inspection decides on the binding alone, so the Create can still end
  clean. A new attempt of the same placement (the manager reuses the binding
  id) takes the claim and the leaf over; a VM released without one leaves
  them.
- Placement does not know the VM leaf cap: the scheduler can pick a host
  that is at its cap, and the Create is then refused there (`host_capacity`)
  and retried on the same host after the backoff until a leaf is freed.
- A boot handle kept by a failed launch is held in memory until a kill of
  the VM confirms it gone; nothing collects it otherwise.
- An operation that already ended `OUTCOME_UNKNOWN` keeps its VM busy, even
  when its VMM is later readable (for example a Create whose boot read was
  unknown, its VMM left in `Created`, as before the scan and boot fixes
  above): its Delete is refused (`VM_BUSY`) and the manager holds the VM
  `OperationOutcomeUnknown`. No inspection runs again on a terminal outcome.
  Today the operator's path is the VM's force-delete, which releases the
  VirtualMachine and leaves the host's VMM, leaf, uid claim, VM record and
  binding behind for a manual cleanup on the host (or the host's rebuild);
  clearing such an operation is the operator path a later change adds.
- One VM record that cannot be read fails the scans of every VM (Describe of
  others is unaffected, but the trace scan and the stop of all VMs are).

**Not implemented yet.** Reconfigure and online grow; a cluster-wide uid
allocator. Networking is limited to the first NIC (below).

### VM networking (development builds)

A Cloud Hypervisor VM can have up to ten virtio-net NICs, each attached
through a TAP to one of the Linux bridges the host's administrator made
beforehand (one bridge per physical network), optionally as an access port of
the physical network's VLAN with a set MTU. A NIC without a catalogue
authorisation (see [network-catalogue.md](network-catalogue.md)) has no MAC or
IP authorisation and no anti-spoofing, so its guest can send any frame into
its VLAN (or onto the bridge without one). Use it only on disposable
development hosts and isolated bridges.

**What the access VLAN isolates, and what it does not.** The access VLAN is
the host administrator's choice, per host, for every VM NIC on that host;
no field of a VirtualMachine or a VMNetworkAttachment selects it. The
manager never runs a VM on a `cloudhypervisor` Provider without a network
**security control** its VMNetworkAttachment asks for and the Provider does
not enforce: a segment selector, which names another hypervisor's network
(`libvirt.networkName`, `libvirt.bridge`, `proxmox.bridge`,
`vsphere.portgroup`, `vsphere.distributedSwitch`: the NIC would land on the
host's own physical network instead; none is accepted, not even one naming
the host's bridge), a network type other than `bridged` (`network.type`:
`isolated`, `nat`, `host-only`, `external`), a VLAN, trunk or private VLAN
(`vsphere.vlan`, `proxmox.vlanTag`), port security (`vsphere.security`), a
filter (`libvirt.filterRef`), a firewall (`proxmox.firewall: true`, or any
`security.firewall` block), isolation (`security.isolation`) or any
`security.encryption` block (a block counts even when it is not marked
enabled, for example a default policy or a key alone):

- **Not created yet:** no Create is sent, not even an image prepare or a
  placement. Ready and Provisioning are False with reason
  `NetworkNotSupported`, naming the fields, and a Warning event is recorded.
- **A Create already in flight** (its attempt marker exists, it may have
  been sent) is never sent again. The host is asked about its op_id through
  the operation-identity answers, and nothing new is executed:
  - the host signs it has no record of it: that alone does not prove the
    Create will not run (a delivery may still be in transit under its grant,
    and the grant's expiry is defence in depth, never proof of what a host
    executed), so the attempt is held (`NetworkNotSupported`, "held and
    never delivered again") and closed only on durable evidence: on a host
    the host ledger drives (in identity or fencing mode), for an attempt
    prepared under its host ledger, the manager has the host sign its
    retirement of the op_id (`Retired`). The VM is then held as not created, as above, and
    a plain Delete releases it (the host signs `RETIRED` again). Without a
    signed retirement it stays held: remove the refused fields to let the
    Create complete, or force-delete the VM (any VM the Create made is then
    left on the host);
  - the host ran it (also a copy that arrived after a `NO_RECORD` answer):
    the VM is recorded as created (its id and host), then powered off (a hard
    power-off) and kept off, with Ready=False and `NetworkNotSupported` ("The
    VM exists and is kept powered off"), never reported as not created;
  - the outcome is unknown, or the attempt is held for another reason: the
    existing operation-identity hold (`OperationOutcomeUnknown`, ...) and its
    operator recovery path stay as they are, and the hold's message names the
    refused fields too.
- **A VM that exists** (or whose attachment is edited later to ask for such a
  control) is powered off and kept off: no power-on, reboot or reconfigure is
  sent while the field is set, and an in-flight power-on or reboot the host
  has no record of is closed as `Cancelled`, never delivered again (should a
  delivery in transit still run it, the next Describe sees the VM running
  and it is powered off). A Delete of the VM never delivers an in-flight
  Create again either (an attachment it cannot read counts as refused).
  Remove the field, or delete the VM.

**Configuration hints** the Provider ignores are said, not refused: an MTU
other than the default 1500 (`network.mtu`, `proxmox.mtu`; the MTU is the
host's physical network's), `spec.qos`, `proxmox.rateLimit` and
`vsphere.trafficShaping` (no bandwidth is shaped). The VM is created and
runs; the condition `NetworkSettingsApplied` is False with reason
`IgnoredByProvider`, naming them, and a Warning event is recorded once per
generation. VMs of other Provider types are unaffected. The agent also refuses
a Create request whose network entry names a VLAN. It keeps the VMs' frames on that
VLAN, apart from the other VLANs of the same bridge (for example the host's
own management VLAN): the bridge drops a guest's frame tagged with any
other VLAN, and frames of other VLANs never reach the guest. It does **not**
isolate tenants from one another: every namespace that may use the Provider
lands on the same VLAN of the hosts it is placed on, and within that VLAN a
guest can still spoof MACs and addresses, answer as a DHCP server or send
router advertisements to the other guests. Per-namespace network grants
and anti-spoofing come with later slices; until then, treat one VLAN as one
trust domain.

**What an unprotected bridge port exposes.** Nothing filters a guest's
frames before they reach the bridge. A guest can therefore:

- send with any source MAC or IP address, and poison other hosts' ARP
  caches and IPv6 neighbour caches (ARP and ND spoofing);
- answer as a DHCP server, or send IPv6 router advertisements, and so
  redirect or capture other hosts' traffic;
- send STP BPDUs and disturb the bridge's topology;
- send 802.1Q-tagged frames, which reach other VLANs through a trunk uplink
  while the bridge's `vlan_filtering` is off (VLAN hopping); with an access
  VLAN the bridge filters VLANs and drops a frame tagged with another VLAN,
  but an 802.1ad (`0x88a8`) or `0x9100` outer tag is not a VLAN tag to an
  802.1Q bridge: such a frame enters the access VLAN with its tags, and a
  switch upstream that reads them could forward it elsewhere;
- fill the bridge's forwarding database with made-up MACs (FDB exhaustion),
  so the bridge floods every frame to every port;
- reach every host service that listens on the bridge's own address.

The administrator must therefore:

- give the bridge no host address, or put a firewall in front of every host
  service reachable on it;
- set `accept_ra=0` on the bridge interface (`net.ipv6.conf.<bridge>.accept_ra`),
  so a guest's router advertisement cannot configure the host;
- connect no trunk uplink to the bridge (no uplink at all, or an access
  port), unless the bridge filters VLANs and the VMs use an access VLAN; then
  the uplink should carry only the VLANs the host needs, never VLAN 1
  untagged;
- keep STP off on the bridge.

**What the agent can do with a queue.** `TAP_OPEN` hands the agent an
attached queue of a VM's TAP, and the agent passes it to the VMM. Whoever
holds such a queue reads and writes raw Ethernet frames on that bridge: the
agent therefore has raw layer 2 access to every configured bridge (it asks
for a TAP on any bridge `network.bridges` names). A compromised agent can do
on those bridges everything a guest can, above. That is one more reason the
bridges must be isolated development networks.

**Enabling it on a host.** Three things, all by the administrator:

1. Make the bridge (with its uplinks, addresses and VLAN settings, if any).
   VirtRigaud never creates, changes or removes a bridge, an uplink, an
   address, a route or a firewall rule. For an access VLAN, the bridge must
   filter VLANs with the 802.1Q protocol
   (`ip link add vrtgbr0 type bridge vlan_filtering 1 vlan_protocol 802.1Q`),
   and the uplink must carry the VLAN (`bridge vlan add dev <uplink> vid 120`).
   For an MTU, the bridge's MTU must be exactly it and no port of the bridge
   may have a smaller one.
2. Name it in the helper configuration and enable the `net` helper's socket
   (`systemctl enable --now vrtg-helper-net.socket`; the agent's unit does
   not pull it in by itself. Enabling it links it to `sockets.target` and to
   `vrtg-agent.service`, so the agent's start brings it up also where the units
   come from a system extension merged during the boot. If it was enabled with an
   older unit, run `systemctl reenable vrtg-helper-net.socket`):

   ```json
   { "network": { "bridges": ["vrtgbr0"] } }
   ```

   `bridges` holds one to eight interface names (at most 15 characters,
   `^[a-z][a-z0-9_.-]{0,14}$`, never of the agent's TAP name shape). An
   access VLAN must also be allowed on its bridge, by the helper's own
   configuration, whatever the agent asks:

   ```json
   { "network": { "bridges": ["vrtgbr0"], "accessVLANs": { "vrtgbr0": [120] } } }
   ```

   `accessVLANs` maps a bridge of `bridges` to one to 256 distinct VLANs
   (1 to 4094); a bridge it does not name takes no VLAN. The section is part
   of the configuration digest the agent compares at `IDENTIFY`.
   To enforce anti-spoofing (`MACOnly` and `Strict` catalogue entries), add
   `"nft": "/usr/sbin/nft"`: the absolute path of an `nft` binary owned by
   root and writable by root only, in directories owned by root and writable
   by root only, with no symbolic link on the way (on a merged-`/usr` host
   name `/usr/sbin/nft`, not `/sbin/nft`). The helper opens every directory
   and the binary through descriptors at every run and executes the file it
   checked. The net helper then filters the TAPs the agent asks for in its
   own table `netdev vrtg` (see
   [network-catalogue.md](network-catalogue.md#what-the-host-enforces)); it
   checks every filter expression with `nft -c` and reads the table at
   start, and filters nothing (the agent then reports no anti-spoofing
   capability) while that fails (it retries with a growing delay) or when
   `nft` is not set. It says at `IDENTIFY` that it understands TAP filters
   (`tap_filters`); the agent sends a filter to no other helper.
3. Name the physical network and its bridge in the storage configuration's
   `cloudHypervisor` section (one physical network: `network`; several:
   `networks`, below):

   ```json
   { "cloudHypervisor": { "firmware": "...", "network": { "physnet": "dev", "bridge": "vrtgbr0" } } }
   ```

   With an access VLAN and an MTU (both optional):

   ```json
   { "cloudHypervisor": { "firmware": "...", "network": { "physnet": "lab", "bridge": "vrtgbr0", "accessVLAN": 120, "mtu": 9000 } } }
   ```

   `accessVLAN` is 1 to 4094 (absent: none, and the bridge must not filter
   VLANs); `mtu` is 1280 to 9216 (absent: the bridge's MTU, unchecked). The
   agent then identifies the `net` role at start (only then: a host without
   a `network` section never asks it) and refuses to start when the helper
   configuration does not name the bridge too, or does not allow the access
   VLAN on it.

   For catalogue entries with `segmentation.mode: Access`, list the VLANs
   the host carries on the physical network in `accessVLANs` (1 to 4094,
   each once, at most 256; the bridge must filter VLANs with 802.1Q, and the
   helper configuration must allow each on the bridge):

   ```json
   { "cloudHypervisor": { "firmware": "...", "network": { "physnet": "lab", "bridge": "vrtgbr0", "accessVLANs": [120, 121] } } }
   ```

   A NIC whose catalogue authorisation names one of these VLANs (or the
   physical network's own `accessVLAN`) is made exactly an access port of
   it; the physical network is reported with them, so the manager places
   such NICs only on this host's physical network. A physical network with
   `accessVLANs` and no `accessVLAN` realises no NIC without an
   authorisation. See
   [Access VLAN entries on the host](network-catalogue.md#access-vlan-entries-on-the-host).

   **Requiring a network authorisation.** `cloudHypervisor.networkAuthorization`
   chooses what the agent does with a Create, power-on or reboot that asks for
   NICs and carries no network authorisation (a manager bug, or an older
   manager that sends none):

   - `"required"`, the default when the setting is absent: a Create that
     asks for NICs and carries no authorisation is refused before it is
     admitted (a definite refusal, nothing recorded, with the network cause
     the manager already reads, so the VM's Create failure names why it did
     not start). A power-on or reboot that carries none is refused the same
     way at admission when the host holds NICs of the VM's placement. The
     executor refuses all three again independently, and also a power-on,
     reboot or boot step run without its request (resumed after an agent
     restart) of a VM that has a NIC recorded without an authorisation: that
     operation is reported not performed and nothing changes. A Create that
     asks for no network, and a request with a valid authorisation (a present
     zero-NIC authorisation included), are unchanged.
   - `"legacy"`: the earlier behaviour. NICs without an authorisation go on
     the host's only physical network, skipping the catalogue entry and
     tenant checks (still refused when the host has several physical
     networks, or when its only one filters VLANs and has no host access
     VLAN). Choose it only for a manager whose HostPool has no network
     catalogue.

   The setting is for the whole agent, not per physical network: admission
   sees a request before any authorisation names a physical network, so it
   cannot tell which one an unauthorised NIC would use. It needs a `network`
   or `networks` section.

   **Upgrade order and limits.** Only a development-build manager sends
   authorisations: catalogue mode is off in a release build, so a release
   manager never sends one, and an agent that requires one refuses every NIC
   from it. Only for an upgrade from an agent older than API version 8, which
   is older than any published release, upgrade the manager before the agents,
   not after them (a HostPool with a network catalogue
   always sends an authorisation to an agent of API version 8 or later, a
   present zero-NIC one included), then the agents. Hosts of a HostPool with
   no catalogue need `"networkAuthorization": "legacy"` before or with the
   agent upgrade, whatever its version. Turning `required` on does not stop VMs that already run
   with a NIC realised without an authorisation: adoption and the network
   reconcile keep their TAPs up, and the VM's next power-on or reboot is
   refused. The agent logs a warning at start with the number of such VMs;
   stop or recreate them under a catalogue entry.

   A host with several physical networks lists them in `networks` instead
   (never both), one to eight, each named once and each on a bridge of its
   own (two physical networks on one bridge would be one wire with two
   address-uniqueness domains, so the agent refuses it), each with its own
   optional access VLAN and MTU:

   ```json
   { "cloudHypervisor": { "firmware": "...", "networks": [
       { "physnet": "dev", "bridge": "vrtgbr0" },
       { "physnet": "storage", "bridge": "vrtgbr1", "mtu": 9000 } ] } }
   ```

   with the helper configuration naming every bridge:

   ```json
   { "network": { "bridges": ["vrtgbr0", "vrtgbr1"] } }
   ```

   The agent refuses to start when one physical network does not fit the
   helper configuration. Each physical network is reported on its own (see
   [Network state on the Host](#network-state-on-the-host-development-builds)).
   A VM's NICs may be on different physical networks, each chosen by the
   NIC's catalogue authorisation; a host with several physical networks
   realises no NIC without one.

**What a Create asks for.** The Create request's `networks_json` (the
manager's list of `spec.networks`) is decoded strictly: an array of objects
with the members of the manager's network attachment and no other, no member
named twice (in any case), nothing after the array. No entry, `[]` or
`null` makes no NIC. Each entry makes one NIC, in order (at most ten
entries). With a network authorisation, the `i`-th NIC is on the physical
network the authorisation names for it. Without one, every NIC is on the
host's physical network, and its name must be empty or that physical
network's name (`dev` in the example), so a VirtualMachine names it in
`spec.networks[].name`; a host with several physical networks refuses a NIC
without an authorisation. Every field that would choose something on the
host is refused, not ignored: an entry with a MAC, a bridge, a network name,
a portgroup, a VLAN, a PCI slot or a NIC model other than `virtio`, or more
than ten entries, or more than one entry with a `Gateway` (the guest gets one
default route), fails the launch as not performed. So does a network on a host without a `network`
section. The static IP, prefix, gateway and DNS fields are the guest's
business (cloud-init) and are not checked or enforced.

**The NIC.** The `i`-th NIC's name is `net<i>` (`net0` to `net9`), in the
order of the request, so a NIC keeps its name, MAC, TAP and place in the
guest's device order across power cycles, relaunches, agent restarts and
host reboots. Its MAC is derived from the VM UID and the
NIC name (locally administered unicast, `02:` and 40 bits of a SHA-256), so it
stays the same across restarts and relaunches; it is recorded in the VM
record and not reported to the manager yet. Its TAP is named `vr` and 13
base32 characters of `sha256(<vm-uid>/<nic>)` (15 bytes): deterministic, so
the agent finds it again from its record after a restart, and independent of
the placement, so two placements of one VM cannot both hold a TAP on one
host. The TAP is persistent, in TAP mode with a virtio-net header, one queue
(no multi-queue), and stamped in its interface alias with
`vrtg1:<vm-uid>:<binding hex>:<nic>:<vm unix uid>:<op hex>`. Its tun owner
is root and it has no tun group: the kernel then lets only root or a holder
of `CAP_NET_ADMIN` attach a queue to it, never the VM's uid, so a VMM cannot
open a second queue of its own TAP or of any other. The VM's uid is recorded
in the stamp instead, where adoption and reconcile check it. Its host-side MAC is the
guest MAC with the first octet `fe` (so the bridge never takes it as its own
address), its MTU the bridge's, and it has no IPv6 address: `addrgenmode
none` is set before the TAP is enslaved or ever up (a host without IPv6
refuses it; the helper logs that), and every TAP answer reports the mode.

**Access VLAN and MTU.** With an access VLAN, the TAP is made exactly an
access port of it after it is enslaved and while it is down: the VLAN is
added as its PVID, egress untagged, and every other bridge VLAN of the TAP
(the bridge's default PVID, VLAN 1 unless changed, which the kernel gives
every new port) is removed; the TAP's VLANs are read back and must be
exactly that one, and the agent checks the answer again. Only differences
are written, so a running VM's TAP is not disturbed when it is re-asserted.
The helper refuses, before any write: a VLAN its configuration does not
allow on the bridge; a VLAN on a bridge that does not filter VLANs with
802.1Q (the TAP would carry every VLAN); no VLAN on a bridge that does
filter them (the TAP would land on whatever default PVID the bridge has);
an MTU that is not the bridge's, or that a port of the bridge has less of.
A TAP's MTU is always the bridge's: a smaller one would lower the MTU of a
bridge whose MTU follows its ports. When the VLANs cannot be made or read
back exactly, the TAP is left down, or set down when it was up. The VMM is
given no MTU, so the guest's MTU is whatever the guest sets (1500 by
default): with an MTU other than 1500, set the guest's through DHCP or its
cloud-init network configuration, or frames larger than the physical
network's are dropped at the bridge.

The VLAN and the MTU are recorded with the NIC when the Create first makes
it: the physical network's own `accessVLAN` for a NIC without a network
authorisation, the authorisation's VLAN (one of `accessVLANs`, or
`accessVLAN`) for an authorised NIC. A recorded NIC is never moved, and is
failed closed when it cannot stay where it is:

- When the agent's configuration of the physical network changes (another
  VLAN or MTU, an authorised NIC's VLAN withdrawn from `accessVLANs`), the
  network reconcile (at start and every 30 seconds) sets the NIC's TAP down
  at once and never re-asserts it on any VLAN; a power-on or reboot is not
  performed (the backend refuses the recorded segment). A new Create of the
  VM releases the earlier TAP and makes it on the new VLAN and MTU.
- When the bridge of a NIC on an access VLAN stops filtering VLANs with
  802.1Q at runtime (filtering turned off, another VLAN protocol), every port
  and the uplink become one segment whatever VLAN entries the ports keep. The
  network report then shows the physical network `NOT_FILTERING`; the next
  reconcile sets every such NIC's TAP down (and the net helper, asked to
  re-assert one, refuses and sets it down itself); the VM's signed NIC state
  names no VLAN for it from the moment the report shows it. The manager
  shows the NIC `Degraded` while its TAP is still up on a bridge that does
  not enforce its VLAN, and `Inactive` once the TAP is set down (normally
  before its next answer from the host); the status can lag the host by up
  to the manager's refresh interval (2 minutes at most). Once the bridge filters again, the reconcile
  re-asserts each NIC on its recorded VLAN, and a running VM's NIC forwards
  again.
- A VLAN removed from the helper's `network.accessVLANs` is refused at the
  helper's next re-assertion of the TAP, which sets it down, and at
  `TAP_SET_STATE` up (which re-reads the TAP's VLANs and the bridge's
  filtering, and refuses unless the TAP is exactly an access port of a VLAN
  still allowed). At every network report the agent asks the net helper
  which configuration it runs (its `IDENTIFY` digest): when the helper was
  restarted with a shrunk allow-list the agent reads the file again, and the
  report stops listing the VLAN within one report period, so no new NIC is
  placed there. While the helper's configuration is not one the agent can
  read (the file does not match what the helper runs), or the helper does not
  answer, the report lists no access VLAN. Restart the agent as well: at its
  next start it refuses to attach while its own configuration still names the
  VLAN, so remove the VLAN from the agent's configuration first.

A power-on or reboot whose authorisation names another VLAN than the
recorded one is not performed either. See
[Access VLAN entries on the host](network-catalogue.md#access-vlan-entries-on-the-host).

**How the VMM gets it.** Cloud Hypervisor takes a network descriptor only
with `vm.add-net` by `SCM_RIGHTS` (descriptors named in a `vm.create` body are
dropped, and `--net fd=` on the command line needs a command-line VM). So,
after `vm.create` and before `vm.boot`, the agent asks the `net` helper to
make (or find) the TAP and to open one queue of it (`TAP_OPEN`; the helper
checks that the kernel attached the queue to the TAP of that name and reads
the TAP again afterwards, refusing one whose index, stamp or shape changed),
proves that the descriptor is that TAP's attached queue (a character device
10:200 whose `TUNGETIFF` answers the TAP's name and exactly the flags tap, no
packet information, virtio-net header, persistent; a queue attached to
nothing answers `EBADFD` and is refused), and sends it with
`vm.add-net` `{"id":"net0","mac":...,"num_queues":2,"queue_size":256}` on its
API connection, one NIC after the other in order; then `vm.info` must show
exactly the recorded NICs, in order, with their names and MACs, or the VMM is
discarded. A failure at any NIC (its TAP, its queue, its `vm.add-net`, or the
read-back) fails the whole launch: the VMM is discarded and every TAP of the
launch released (not performed), or the launch is in doubt with the TAPs kept
recorded when one cannot be released. The VMM never opens `/dev/net/tun`, makes no socket and holds no
capability: it cannot create a network device or attach to another TAP. The
cloud-hypervisor profile allows the five tun requests it makes on a passed
queue (see [The cloud-hypervisor profile](#the-cloud-hypervisor-profile-development-builds));
its MTU query needs a socket, which is denied, so the VMM advertises no MTU
and the guest uses 1500.

**Lifecycle.** The executor drives a backend-neutral attachment lifecycle
(`internal/agent/netlife`) whose first backend is the Linux bridge
(`internal/agent/netlife/linuxbridge`):

| Step | When | Effect |
|------|------|--------|
| Intent | the Create's launch step, before anything is made | first the NICs an earlier launch recorded and this one does not ask for are released (a failure fails the launch in doubt and keeps them recorded); then the NIC (name, MAC, physical network, access VLAN and MTU, launch op) in the VM record |
| Prepare and Attach | after `vm.create`, at every (re)launch | the stamped TAP on the bridge, an access port of its recorded VLAN with its recorded MTU, down (`TAP_ENSURE`) |
| Endpoint | right after | one queue opened (`TAP_OPEN`) and passed with `vm.add-net` |
| Activate | right before `vm.boot` | the TAP up (`TAP_SET_STATE`) |
| Deactivate | after a power-off, a graceful shutdown, a kill or a discarded launch | the TAP down |
| Release | the Delete's forget step, before the VM record and uid claim | the TAP deleted (`TAP_DELETE`) |

Every call names the TAP by the VM, the NIC and the placement; the helper
acts only on a TAP whose stamp names the same three, and refuses (and never
modifies) any other. A launch that was not performed releases its TAP, or
reports itself in doubt when it cannot; a launch in doubt whose NIC is being
released is never counted done, and no boot starts a VM without a NIC it
asks for (see the `launch` and `boot` steps above). The forget step marks the NIC
releasing in the VM record first and stops, keeping the record and the uid
claim, while a TAP is not released: a uid is never claimed again while a TAP
it owns exists. It then also releases every TAP whose stamp names exactly the VM
and the placement that the record does not list (a TAP made before a crash
stopped the record's write); a TAP of the VM stamped for another binding, or
unstamped, is left. When the TAPs cannot be listed completely (see
[The TAP list](#the-tap-list)), it releases each of the VM's NIC names for the placement
instead, which the helper refuses for a TAP stamped otherwise. Guard: `ch-forget-unlisted-taps`.

#### The TAP list

The net helper's `TAP_LIST` answers every TAP of the agent's shape with its VLANs and its
filter, and whether the helper enforces TAP filters now. The answer is read in pages, so the
host is not limited by what one response holds:

- **Limits.** The helper lists at most 4096 TAPs of the agent's shape (the host maximum). A
  page holds at most 256 TAPs and ends earlier where the response would exceed its 16 KiB size
  bound; the agent asks for pages of 256. A host with more than 4096 TAPs is answered
  `overflow` and no TAP: the list is refused, never cut. A request's page size (1 to 256), cursor
  (a TAP name of the agent's shape) and epoch (exactly 32 bytes) are checked before anything is
  read; a cursor and an epoch always go together, and neither is accepted on an unpaged request.
  `TAP_LIST` is rate limited at 50 requests a second (burst 200), so that a list of the host
  maximum is read in a few dozen pages, and a few restarts.
- **Order and cursor.** A page is cut from the list ordered by TAP name, strictly after the
  cursor (the name of the previous page's last TAP). The helper reads the whole list again for
  every page (links, VLANs, filters), so a page is never cut from a cache.
- **Consistency.** Every page carries the epoch of the list it was cut from: the SHA-256 of
  every TAP as listed (name, stamp, state, MAC, MTU, master, VLANs, filter) and of whether the
  helper filters. A request for a later page carries the first page's epoch; if the list is not
  that list any more (a TAP came, went, was set up or down, or the filtering changed) the helper
  answers `changed` and no TAP. The agent checks too: pages of another epoch, or one that says
  another thing about the helper's filtering, are never mixed. It starts the list again, at most
  four times, and then refuses it as unstable (`netlife.ErrListUnstable`). What the agent
  takes as "the helper filters" is the one value every page of one list agreed on, or nothing.
  A list with a name out of order, a repeated name, a cursor that is not the page's last TAP,
  an empty page that continues, or a count other than the total the first page said is a
  protocol error. Guards: `helper-net-tap-list-bound`, `helper-net-tap-list-epoch`,
  `helper-net-tap-list-request-bounds`, `helper-net-tap-list-page-bytes`,
  `helper-net-tap-list-sorted`, `client-tap-list-epoch`, `client-tap-list-filtering`,
  `client-tap-list-progress`, `client-tap-list-total`.
- **Reads repair, per page.** `TAP_LIST` is not a pure read: each time it reads the filter
  table it also repairs it, as it always did. A filtered TAP whose filter was changed is
  installed again (or set down when that fails), a filtered TAP that lost its filter is set
  down, and the filter of a device that is gone is deleted. Because the helper reads the whole
  list again for every page, these repairs now run once per page rather than once per list;
  they are idempotent, and each is logged by the helper on its own line (`a filtered TAP's
  filter was changed by somebody else: installed again`, `a filtered TAP lost its filter: set
  down`, `the filter of a device that is gone was deleted`), outside the request audit budget.
- **Audit.** A successful `TAP_LIST` page is written to the audit under a budget of its own
  (2 a second, burst 10); reads beyond it are counted in the periodic summary. They never draw
  on the budget shared by the helper's other requests, so a list read cannot reduce the record
  of a refusal, including a state-changing verb's refusal before its handler, to a count. A
  refused `TAP_LIST` is audited like any other refusal. Guard: `helper-audit-list-own-budget`.
- **Refusals.** A list over the host maximum (`netlife.ErrListOverflow`) or one that never
  held still (`netlife.ErrListUnstable`) leaves a TAP missing from it unknown, never absent, and
  whether the helper filters unknown. Every caller treats both the same, fail closed: a filtered
  Create, power-on or restart is refused, the residue scan counts no TAP and the collection
  removes none, the forget step releases each NIC name for the placement, and the network report
  shows the physical networks not ready (and so no capability). The anti-spoofing refusal logs which of the two it was.
- **Older helpers and agents.** The paged request only adds fields. An agent of the first
  protocol sends an empty `TAP_LIST` and is answered as before: the first 256 TAPs and
  `overflow` when there are more (a helper of this version never sends it a paging field, which
  its strict decoder would refuse). An agent of this version whose first paged request is refused as
  undecodable (`BAD_REQUEST`, `decode`: a helper of the first protocol) lists as before, one
  answer, until its next `IDENTIFY`; there a host with more than 256 TAPs is still an overflow.
  Any other refusal is an error, not a reason to list without pages.

**Anti-spoofing is refused before anything runs.** A NIC with an
anti-spoofing mode (`MACOnly`, `Strict`) is realised only while the net
helper filters TAPs. The agent's admission refuses an authorisation whose
mode its network report does not show enforced (`GRANT_MISMATCH`, cause
`network_authorization_not_realisable`), but the report's capabilities are
those of the helper's latest `TAP_LIST` answer, up to one report period
(30 seconds) old, and the manager schedules on labels that lag a further
heartbeat. So the executor checks again, at a Create's prepare-storage step
before the VM's uid is claimed, and at a power-on's or restart's first step
before anything is started: the NIC must be realisable from the report as
the launch will check it, and the net helper is asked, at that moment and
with a bounded wait, whether it filters (`TAP_LIST`). A helper that does not
filter, does not answer, or whose answer lacks a capability the mode needs
(`antispoof-mac` for `MACOnly`; all three for `Strict`, whose filter
governs both address families whatever addresses the NIC has) refuses the
operation as not performed. Where that happens decides the outcome:

- At a Create's prepare step, on its first run (no uid claim of the VM on
  the host), the Create fails clean (`FAILED_CLEAN`, `not_performed`) with no
  uid claim, VM leaf, binding, record, runtime directory, TAP or VMM left,
  and the manager sends a new attempt after its backoff (15 seconds,
  doubling up to 5 minutes).
- A prepare step run again after an earlier run claimed the uid (the agent
  stopped before the step was marked done) does not check the host here: a
  clean failure would leave the claim, leaf and binding behind with no
  Delete to follow. The launch checks instead.
- The launch asks again before it records or spawns anything (the prepare
  step may take long). Its refusal fails the Create dirty (`FAILED_DIRTY`,
  `not_performed`): no record, TAP or VMM, but the prepared binding, uid
  claim and leaf are left, the VM is not held, and a plain Delete removes
  them (see [operation-grants-manager.md](operation-grants-manager.md)).
- A power-on or restart fails clean before it starts anything. A restart
  of a running VM with a filtered NIC is therefore refused while the helper
  does not filter (fail closed: the VM keeps running as it is; its TAP is
  set down by the helper or the next network reconcile anyway).

The helper's own refusal of a filtered TAP (`UNSUPPORTED_HOST` / `filter`)
stays the last check. A NIC without a mode asks nothing. Each refusal is
logged with its cause: `anti-spoofing refused: the net helper does not
filter now`, `... could not be asked whether it filters` (with the error),
or `... the net helper's TAP list overflowed`. The last means the host has
more TAPs with the agent's name shape than one `TAP_LIST` answer holds
(256): whether the helper filters is then unknown, and every filtered
Create, power-on and restart is refused until TAPs are removed.

**Stops.** A stop step (stop, shutdown, power-off, kill) sets a stopped VM's
TAPs down before it counts as done, also when it is resolved by inspection
or a goal check, which then take the VM's lock (waiting for it within their
context, and failing when it ends first). Inspection and goal checks of
these steps are therefore not read-only: an operator's reinspection can set
a stopped VM's TAPs down too, never up. An agent with no network backend (a
configuration without a `network` section after VMs with NICs were made)
cannot set them down: the stop is done all the same once the VM is
confirmed stopped (no guest sends through its TAPs), the NICs stay in the
VM record, their state is unanswered rather than reported not active (so no
address claim is released on it), the Delete's forget step keeps refusing to
drop them, and the next network reconcile with a backend sets them down.

**Recovery.** At start, after the storage recovery and before the operation
store's, the agent reconciles the network from its VM records: a recorded
TAP that exists with its stamp and owner is adopted, has its VLAN and MTU
re-asserted, and is set up or down to match its VM; a missing one (after a
host reboot) is made again on its recorded VLAN and MTU, down, and a
running VM's missing TAP is reported as drift (its VMM holds no queue of the
new one until the VM restarts); a begun release is finished. A TAP with the
agent's name shape that no record names, or that is stamped for another
placement or owned by another uid, is logged as an orphan or a conflict and
never touched. The report is logged (`VM network reconciled`, one `VM
network finding` per finding).

**The `net` helper.** It holds `CAP_NET_ADMIN` only, in the host's network
namespace, with no IP traffic of its own (`IPAddressDeny=any`), only
`AF_UNIX` and `AF_NETLINK` sockets and `/dev/net/tun` as its one device; it
cannot reach PID 1. It reads and changes links over rtnetlink and makes TAPs
with the tun ioctls (`TUNSETIFF` with `IFF_TUN_EXCL`, so it never attaches
to an existing device, `TUNSETOWNER` root, `TUNSETPERSIST`). Its verbs refuse:

| Status / reason | When |
|-----------------|------|
| `NOT_YET` / `network` | the helper configuration has no `network` section |
| `BAD_REQUEST` / `invalid` | a stamp outside its grammar, a name that is not the one derived from the stamp, a stamp naming another VM uid than `TAP_ENSURE`'s, a guest MAC that is not locally administered unicast, an access VLAN above 4094 or an MTU outside 68 to 65535 |
| `OUT_OF_RANGE` / `range` | an owner uid outside the VM uid range |
| `OUT_OF_RANGE` / `vlan` | an access VLAN the configuration does not allow on the bridge (`network.accessVLANs`); an existing TAP of the request's stamp that is up is set down |
| `UNSUPPORTED_HOST` / `bridge` | a bridge the configuration does not name, or that the host does not have as a bridge; at `TAP_SET_STATE` up, a TAP whose master is not a Linux bridge (a bond, a VRF, an Open vSwitch port) |
| `UNSUPPORTED_HOST` / `vlan` | an access VLAN on a bridge that does not filter VLANs with 802.1Q, or no access VLAN on a bridge that filters VLANs or that has access VLANs configured; at `TAP_SET_STATE` up, a TAP that is not exactly an access port of a VLAN the configuration allows on its filtering bridge, or that carries VLANs (other than the bridge's default PVID) on a bridge that does not filter VLANs, or whose bridge has access VLANs configured and does not filter them. At `TAP_ENSURE`, an existing TAP of the request's stamp that is up is set down (its segment cannot be enforced) |
| `TARGET_MISMATCH` / `bridge` | `TAP_ENSURE` of an existing TAP enslaved to another bridge (it is never moved; one on no bridge is set down before it is enslaved) |
| `UNSUPPORTED_HOST` / `mtu` | an MTU that is not the bridge's, or larger than a port of the bridge has |
| `INTERNAL` / `internal` | among others: the TAP's VLANs could not be made or read back exactly (the TAP is then down) |
| `TARGET_MISMATCH` / `stamp` | the TAP exists and is not a TAP of the shape the helper makes (tun owner root, no tun group, persistent, one queue, no packet information, a virtio-net header; every verb checks it), or its stamp names another VM, NIC, binding or VM uid (an unstamped TAP of the helper's shape is accepted only by `TAP_ENSURE`, which stamps it, and by `TAP_DELETE`, so a TAP the helper made but did not stamp can always be released) |
| `LEAF_UNKNOWN` / `tap_missing` | `TAP_OPEN` or `TAP_SET_STATE` of a TAP that does not exist |
| `LEAF_BUSY` / `tap_busy` | `TAP_OPEN` while the TAP's queue is held |
| `UNSUPPORTED_HOST` / `filter` | a TAP filter while the helper filters nothing (no `network.nft`, or its start check failed), or a filter that could not be installed or read back as asked (the TAP is left or set down) |
| `TARGET_MISMATCH` / `filter` | a filtered TAP set up without its filter, a filter for a TAP not made as a filtered one, or a filter whose guest MAC is not the one the TAP was made for |
| `BAD_REQUEST` / `filter` | a filter with no mode, addresses that are not 4 or 16 bytes, not global unicast, repeated, more than 16 of a family, or given in `MACOnly` |

`TAP_LIST` answers every tun device in TAP mode with the agent's name shape
(at most 256; more is an overflow, and a TAP missing from an overflowed list
is unknown), with its MTU and bridge VLANs; it fails when the VLANs cannot
be read. It also answers each TAP's filter as read back and whether the
helper filters now. A filtered `TAP_ENSURE` or `TAP_SET_STATE` answers the
TAP's filter read back after the change; the agent refuses an answer
without the filter it asked for and sets the TAP down. A filtered TAP's
alias is its stamp followed by `|f=strict` or `|f=maconly` (the filter
mark, which tells a restarted helper the TAP is filtered); answers carry
the stamp alone.

**Mutation guards.** `net-mac-local-unicast`, `net-stamp-match`,
`net-orphan-report-only`, `net-owner-checked`, `net-tap-fd-checked`,
`net-activate-empty-allow`, `helper-net-tap-name-derived`,
`helper-net-bridge-configured`, `helper-net-owner-range`,
`helper-net-stamp-required`, `helper-net-tun-only`, `helper-net-tap-shape`, `helper-net-open-rechecked`, `helper-net-no-ipv6-first`,
`ch-net-tenant-fields-refused`, `ch-net-request-strict`, `ch-net-max-nics`,
`ch-net-unauthorized-one-physnet`, `ch-net-physnet-per-nic`, `ch-net-bridge-once-per-physnet`, `ch-net-one-gateway`, `admit-zero-nics-no-networks`, `ch-net-zero-nic-auth-exact`, `admit-require-network-auth`, `admit-require-auth-power`, `ch-net-require-auth-create`, `ch-net-require-auth-power`, `ch-net-require-auth-recorded`, `config-network-auth-default-required`,
`ch-net-add-net-verified`,
`ch-net-launch-releases`, `ch-net-relaunch-releases-earlier`, `ch-net-release-before-uid`,
`ch-net-deactivate-on-stop`, `helper-net-vlan-allowed`, `helper-net-vlan-enforceable`,
`helper-net-access-port-exact`, `helper-net-segment-fail-closed`, `helper-net-mtu-checked`,
`helper-net-no-reenslave`, `helper-net-up-rechecks-vlan`, `net-segment-match`,
`net-segment-read-back`, `ch-net-segment-recorded`, and for anti-spoofing
`helper-net-filter-read-back`, `helper-net-filter-mac-of-tap`,
`helper-net-filter-lost-sets-down`, `helper-net-filter-fail-closed`,
`helper-net-filter-required`, `helper-net-filter-mark`,
`helper-net-filter-digest`, `helper-net-filter-orphan-chain`,
`helper-net-filter-fresh-deny`, `helper-net-filter-echo`,
`net-filter-activated`, `net-filter-drift-reactivates`,
`net-filter-periodic-reconcile`, `ch-net-antispoof-capability`,
`ch-net-nic-state-enforced`, `ch-net-nic-active-unless-denied`,
`ch-net-nic-state-unrecorded`, `ch-net-resumed-power-on-strict`,
`ch-net-filter-asked-now`, `ch-net-admit-fresh-only`, `ch-net-stop-on-inspection` and
`ch-stop-no-network-done`; each makes a test
fail when it is switched off
(`hack/agent-mutation.sh`).

**Not implemented yet.** Trunk segmentation, a VLAN chosen per VM (every NIC
on a physical network is on that physical network's one access VLAN), telling
the guest its MTU through the virtio-net device, a drift monitor that repairs
a TAP's VLANs between operations, multi-queue TAPs, an Open vSwitch backend, named TAPs for live migration, removal of
orphaned TAPs through a fenced operation, and a run on physical hardware
(on one nested host, a VM with one NIC on an untagged `Strict` entry was
created, answered pings and was deleted with its TAP; the checks of
`test/agent-lab/ch-boot/network.sh` were not part of that run).

#### Network hardening (development builds)

Four checks keep the VM network failing closed when the host changes under
it:

- **The helper watches the bridges.** The net helper subscribes to the
  kernel's link notifications and, on a message that concerns a bridge or a
  bridge port, sets down every up, stamped TAP of the agent whose bridge no
  longer enforces what `TAP_SET_STATE` checked when it set the TAP up (the
  bridge filters VLANs with 802.1Q, the TAP is exactly an access port of a
  VLAN the configuration allows; the MTU is not part of it: a running VM is
  not cut for a bridge's MTU). See [Bridge stops filtering](network-catalogue.md#access-vlan-entries-on-the-host)
  for the latency and its bounds. The watch needs no new system call (the
  helper already opens, binds and reads netlink sockets; the groups are joined
  with `bind` and `setsockopt`). The agent's periodic reconcile is the
  backstop and the only thing that sets a TAP up again. A helper restart
  looks once at start.
- **A bridge is its interface index, not its name.** The agent records the
  index of each bridge at attach and compares it at every report and
  `TAP_ENSURE`; a mismatch is `BRIDGE_MISSING` and nothing is enslaved. The
  helper compares the name's primary form and its own record of the index.
  A host or agent restart records the bridge as it is then: a bridge replaced
  before the first look cannot be told from the right one, so replace a
  bridge only with the agent and helper stopped, or restart them after.
- **An unreadable claim state is one host problem.** A uid claim file, or the
  claims directory, that cannot be read makes the executor log one error line
  when it begins and one when it ends (the residue collector polls it every
  ten seconds), and refuses a Create of a VM that has nothing on the host (no
  record, no leaf, no VMM, all known) at its prepare step, clean, before any
  claim, leaf, binding, record, TAP or VMM: the manager sends a new attempt
  after its backoff and the refusals end when the claims can be read. A VM
  with anything on the host is never refused clean (the unreadable claim may
  be its own): its step is in doubt and it is held, as before. No new field
  of the host answer carries this: the residue scan already lists an
  unparsable claim (`Unrecorded`) and goes stale while the directory cannot be
  listed. On the manager side, a VM that needs network address claims is held
  with `ClaimStoreUnavailable` and nothing is sent whenever the claim store
  cannot be read or written, at every place it is read (acquiring the claims
  of a Create, and checking the claims of a request sent again or adopted).
- **The guest's MTU.** The seed's cloud-init network-config gives each NIC the
  guest MTU of its own authorisation, matched by the NIC's MAC. The agent
  cannot read inside the guest, so it verifies what it can: the helper sets a
  TAP up only while its MTU is its bridge's, every activation carries the
  entry's MTU and the Linux bridge backend sets the TAP down again and
  refuses when the TAP reads back with another, and the network reconcile
  flags a running TAP whose MTU is not its entry's, re-asserts it and sets it
  down when that fails. The guest-visible MTU itself is verified in the lab
  by a guest-side check (`ip link` in the guest, or the largest frame that
  passes with the do-not-fragment bit set), not by the agent.

### Per-binding project quotas and labels (development builds)

A VM can write to its own disks, and with write access it can allocate
blocks (`fallocate`, or `ftruncate` and write) until the pool is full for
every other VM on it. A per-binding project quota bounds that. The agent
holds no quota or relabel privilege: with `--dev-host-helper=storage` the
host helper's filesystem role ([below](#filesystem-role)) sets them.

**Project ids.** Each binding on a pool that reports `quota` gets its own
project id from the helper configuration's `projectIDs` range: the lowest
free id, allocated in the transaction that records the create's intent,
before anything exists on the pool, and kept in the store's `stor_projects`
records (keyed by id, naming the pool, the VM, the binding and the creating
operation). A full range refuses the create (`NO_PROJECT_ID`) with nothing
recorded; a binding that still holds the id of another create is refused the
same way.

**Limits.** The hard limit is the sum of the binding's virtual sizes (root
disk, data disks, seed) plus 1 %, at least 64 MiB of slack. The staged
directory gets the id, its inheritance flag and the limit before any file is
created in it, so every file of the binding is charged to the id; `vms/`,
`trash/` and `staging/` themselves never carry the flag (a rename into a
directory with another inherited id fails). An offline grow raises the limit
on the published directory before it extends the disk. An online grow raises
it before the VMM grows the disk (`PrepareOnlineGrow`, the step before the
VMM's resize); when the record of the grow (`RecordOnlineGrow`) still has to
raise it, the disk is already larger, so a failed raise holds the grow
instead of ending it not performed: `quota_unavailable` when the cause may
clear (the helper unavailable, its pause after a pool refusal, the mount not
enforcing quotas), retried by the maintenance loop, a boot or the
resume-grow command, which raise it then; `quota_refused` when no retry can
clear it (a limit above the per-binding maximum, a binding without a project
id under the regulated profile), which is not retried and needs an operator
(a fenced Delete). A raise first records
the limit it is about to set, then asks the helper, then records the limit
as set; a later raise never sets less than any limit recorded either way, so
a limit left on the filesystem by a raise whose grow then reverted is never
lowered. The helper also refuses any limit below what the id already uses
(`below_usage`). A refused or failed set of a create or an offline grow ends
the step not performed (`QUOTA_UNAVAILABLE`): a create removes its staging,
a grow leaves the disk as it was. A binding whose limit would exceed the
helper configuration's `maxBytesPerBinding` is an invalid request
(`INVALID_REQUEST`), not an outage. Under the regulated profile the staged
directory's project id and inheritance flag are read back on the agent's own
descriptor after the set; a mismatch refuses the create.

**Release.** A create that is not performed clears the limit of its staging
(best effort: the next set of the id replaces every limit anyway), removes
the staging and releases the id in the commit that records it not
performed. A delete clears the limit of the trashed directory, removes it
and releases the id in its terminal commit. An id is never released while a
directory holding files of it may exist: a create or delete that holds (an
fsync fault during the removal, a crash after the rename to the trash) keeps
the id until the binding is resolved, so a new binding never inherits
another one's usage.

**Enforcement.** A binding gets a quota only while its pool's mount enforces
project quotas now: the pool's `quota` status reflects the mount at start,
and each create (and grow) reads the mount table again, so a pool remounted
with `pqnoenforce` or without `prjquota` gets no new quota. A binding that
already has a project id is not grown while its mount does not enforce
project quotas (`QUOTA_UNAVAILABLE`, whatever the profile): once enforcement
came back, a disk grown without a raised limit would fail its writes. A grow
the recorded limit already covers raises nothing and is not refused (for
example the record of an online grow whose limit was raised before the
VMM's resize). The bindings check the per-binding maximum themselves only
when `binding.Options.QuotaMaxBytes` is set (the agent sets it from the
helper configuration); with 0 the helper's refusal of a limit over its
maximum comes back as the retryable `QUOTA_UNAVAILABLE`. The
helper checks too: it refuses to set a limit on a mount that does not
enforce project quotas (`UNSUPPORTED_HOST`, `quota_not_enforced`), so a
limit is never reported set where it would bound nothing.

The mount options do not show every way enforcement is switched off: on
ext4, `quotaoff -P` turns project quota enforcement off while the mount
options still say `prjquota` (XFS shows `pqnoenforce`). The agent reads the
mount options only. The helper also asks the filesystem for its live quota
state (`Q_XGETQSTATV`) before every limit it sets and refuses unless
project limits are enforced (an error refuses too), so it never reports a
limit set that would bound nothing. A binding created while enforcement was
on stays unbounded if root switches it off later; switching quotas off
takes host root, which is outside what the agent defends against.

**Profiles.** The regulated profile requires per-binding quotas: a create on
a pool that does not report `quota` or whose mount does not enforce project
quotas now (no helper, a mount without `prjquota`, or remounted with
`pqnoenforce`) is refused before anything is recorded (`QUOTA_UNAVAILABLE`).
A binding without a project id (created before the host required quotas,
for example by a standard agent) is refused grows and boots
(`QUOTA_UNAVAILABLE`) and reported at each recovery (audit event
`binding_without_quota`) until it is deleted. The standard profile creates
and grows without a quota when the pool has none or its mount stopped
enforcing them.

**Labels.** With a label map in the helper configuration, every staged
directory and file is labelled through the helper with the VM's two
categories: a distinct pair per VM uid of the storage configuration's range
(the local storage refuses to start when the range holds more uids than
the categories have pairs). A VM uid outside the range gets a label that fails
its check, so its create is refused rather than left unlabelled. Labels are
verified at boot on the agent's own descriptor.

**Pool identity refusals.** After the helper refuses a pool for its identity
(`pool_identity`, typically a pool mounted outside its mount unit after the
helper started), the agent asks nothing about that pool for twice the
helper's idle exit, so the helper can go idle and restart with the mount in
view. Other pools go on; the helper's maximum lifetime covers the case
where they keep it busy ([Filesystem role](#filesystem-role)).

**Ownership.** The agent owns every binding file and directory; a VM's uid
never owns one (it reaches its disks through ACL entries and descriptors
only). A create refuses a VM uid equal to the agent's (`VM_UID_IS_AGENT`),
verification requires every file and directory to be agent-owned, and with
`--dev-host-helper=storage` the local storage refuses to start when the
agent's own uid is inside the helper configuration's or the storage
configuration's VM uid range (no operation is then recovered or run).

**Threat model.** A project quota bounds what a binding may use; it is not a
boundary against the agent. The owner of an inode may change its project id
(the kernel checks only ownership), so the agent could move its own files
out of any quota; that is why a VM uid must never own a binding file, and
why the helper's project checks are bug guards, not security checks. Host
root can also switch enforcement off (`quotaoff -P` on ext4 leaves the mount
options unchanged); the helper's live check refuses new limits then, but
bindings already created are unbounded until enforcement returns.

**Spawns.** The helper workload runner requires a pool gate: it refuses a
workload onto a pool unless the VM scope watcher verified the scope and
found it ordered after that pool's mount unit (a pool added after the scope
was created is refused until the scope is re-created), and unless every file
of the workload is on that pool's device (the named pool is not taken on
trust). The local storage builds such a gate (`SpawnGate`), and the image
cache's qcow2 converter is built only with it (and the real fence), so
every conversion workload goes through it.

**Not yet shown on a real host.** The quota and label lifecycle runs in unit
tests with fake helpers only. Real project quotas on XFS and ext4 (new files
inheriting the id, a full binding failing its writes with `EDQUOT` while its
neighbours keep writing) and real SELinux labels under enforcing mode (the
EL9 run) need a disposable machine with root. EL9's 5.14 kernel is below the
agent's kernel floor (see [Supported host kernels](#supported-host-kernels)),
so the SELinux run needs an SELinux-enforcing distribution on Linux 6.8 or
newer.

## Host inventory

The agent reports what it observes of the components the host runs virtual
machines with, in the signed `HostAnswer` of `GetHostInfo`
(`HostAnswer.inventory`; the field rules and the closed value sets are in
[`operation-grants-wire-shape.md`](operation-grants-wire-shape.md#host-inventory)).
It is a **detective control**: signed so that the Provider cannot alter,
replay or downgrade it, but a host whose agent is compromised can report
anything. What the manager does with it (verification, the Host conditions,
the component allow-list and scheduling) is in
[`host-inventory-manager.md`](host-inventory-manager.md).

### When it is sent

Only `GetHostInfo`, only when the request carries `answer_nonce` and an
`inventory_version` of at least 1. `agent.v1` answers (`Hello`,
`AgentStatus`) and reads without a nonce never carry it. The answer echoes the
requested version in `requested_version`, states the highest version the agent
implements in `supported_version` (2) and uses the lower of the two as
`inventory_version`; a request for version 0 gets no inventory. An inventory
that breaks a field rule is never signed: the agent answers without it (still a
valid signed answer, for every other decision), or, when only its size is the
problem, with an `OVER_LIMIT` inventory that lists nothing.

### VM limit

From inventory version 2 the inventory carries `max_vms`: the most VMs the
agent runs at once. It is the VM leaf cap of the host helper configuration
(`vmLeaves.maxVMLeaves`, at most 4,096), read when the agent starts, not
collected, so it is present in every state, `PENDING` included. It is 0 when
the agent runs without host helpers (`--dev-host-helper=storage`) or their
configuration has no VM leaves, and always 0 in an inventory of version 1.
The manager mirrors it in `Host.status.agentInventory.maxVMs` and the
scheduler uses it to keep new VMs off a full host (see
[`host-inventory-manager.md`](host-inventory-manager.md#the-vm-limit)); the
vmm helper's refusal stays the backstop.

### Collection

A background collector builds one immutable snapshot at start, every
`--inventory-interval`, and after a change in a manifest or extension
directory once it has been quiet for 5 seconds (at least 30 seconds after the
previous collection began). A collection that takes longer than 120 seconds is
abandoned and the snapshot is `UNREADABLE` with `probe_failed`; no second
collection starts while the abandoned one still holds the file system. Before
the first collection has finished the inventory is `PENDING`. Answering reads
the latest snapshot only: no file access, hashing or probing happens per
request. `snapshot_age_seconds` is the time since the collection finished on
`CLOCK_BOOTTIME`, which does not jump and counts suspended time.

### Component manifests

A component is declared by a JSON manifest, a file whose name ends in `.json`,
in one of two directories:

| Directory | Origin reported | Notes |
|-----------|-----------------|-------|
| `/usr/share/virtrigaud/host-components.d/` | `READ_ONLY` | Provided with the host image. |
| `/etc/virtrigaud/host-components.d/` | `WRITABLE` | Host configuration. |

```json
{
  "schemaVersion": 1,
  "component": "cloud-hypervisor",
  "version": "1.2.3",
  "source": "sysext",
  "artifact": {"name": "cloud-hypervisor.raw", "sha256": "sha256:<64 hex digits>"},
  "files": {"cloud-hypervisor": "sha256:<64 hex digits>"}
}
```

`schemaVersion`, `component` and `version` are required. `source` says how the
component was delivered (a short lower-case word such as `sysext` or
`package`). `artifact` names the system extension (a name in an extension
directory, never a path) and may declare its digest; `files` may declare the
digest of each file the agent hashes. Digests are written `sha256:` and 64
lower-case hex digits; any other form makes the manifest invalid
(`unsupported_digest`). Unknown fields, trailing data, a repeated key, a key whose case differs from
the field's, invalid UTF-8, nesting deeper than a manifest needs, a file larger
than 16 KiB or one that is not a regular file make the manifest invalid. A declared digest
is checked against the digest the agent computed; it is never copied into the
report.

A component declared in both directories, or twice in one, is
`MANIFEST_INVALID` with `duplicate_declaration`, reported with the read-only
origin when the image declares it: a manifest in the writable directory cannot
silently override the image's. It can still **add** a declaration the image
does not make, so the writable directory must be as protected as the
component files; a manager can accept only `READ_ONLY` manifests. A manifest
that names no component of the agent's catalog is reported under the name
`manifest-` and the first 16 hex digits of the SHA-256 of its file name. That
hides the characters of the name, not its content: a short, guessable file
name can be recovered by brute force, so file names must not carry anything
sensitive.

### What is collected

The agent's built-in catalog names the components it knows, the files it
executes or loads from each (hashed on every collection), and the version range
it requires. A component installed at another path than the catalog's is
`MISSING` (or, without a manifest, not seen). The catalog of a release build:

| Component | Required | Files | Version read from |
|-----------|----------|-------|-------------------|
| `cloud-hypervisor` | yes | `cloud-hypervisor`, optional `ch-remote` | the extension's release file, then the executable's packaging note, then the package database |
| `guest-kernel` | no | `vmlinux` | the same sources |
| `hypervisor-firmware` | no | `hypervisor-fw` | the same sources |
| `virtrigaud-agent` | yes | `vrtg-agent` (the running image, read through `/proc/self/exe`) | the agent's own build |

A development build replaces the `cloud-hypervisor` entry and adds three more
components, all under `/usr/lib/virtrigaud`:

| Component | Required | Files | Read by | Version |
|-----------|----------|-------|---------|---------|
| `cloud-hypervisor` | yes | `runtimes/cloud-hypervisor/55.0/cloud-hypervisor` and `runtimes/cloud-hypervisor/firmware/ch-13b4963ec4/CLOUDHV.fd` | the host helper | `55.0`, only when the binary has the digest compiled into the agent |
| `virtrigaud-helper` | yes | `vrtg-helper` | the agent | attested by the manifest |
| `virtrigaud-launcher` | yes | `vrtg-launcher` | the host helper | attested by the manifest |
| `qemu-img` | no | `runtimes/qemu-img/10.1.0/qemu-img` | the host helper | attested by the manifest |

These are the files the launcher runs, so the inventory says whether a VM can
start on the host. `/usr/bin/cloud-hypervisor` is ignored: a copy there is not
an error, and never makes a host ready. The firmware is a file of the
`cloud-hypervisor` component (its name in the report is `CLOUDHV.fd`), because
the launcher needs both or runs neither. Another firmware than the compiled one
is `UNHEALTHY` (`file_digest_mismatch`), whatever the manifest declares.
`hypervisor-firmware` in the table above is another file.

The agent compares both files with the digests compiled into the agent, not with
the launcher's, so install an agent and a launcher of the same build. If they
differ, a host can be ready while its launcher refuses the files: the launcher
checks them against its own digests before every start.

**An attested version.** The version a manifest declares becomes the observed
version only when the manifest also declares the digest of every file reported
for the component, and all of them are equal to the digests found. Without
that the component is `INCOMPATIBLE` (`version_unreadable`). The release file of
a system extension is not used for these components. So after a program is replaced, its manifest must
be replaced too. The version is still what the manifest says it is: the
manager's allow-list compares name, version and digests together.

**The files only root can read.** Cloud Hypervisor and `qemu-img` are mode
`0711`, so the agent asks the `vmm` host helper for their check and digest, and
for the launcher's and the firmware's (see
[Runtime file check](#runtime-file-check-development-builds)). That the helper
finds a file well installed does not make it the right one: the agent always
compares its digest, or reports it for the manager to compare.

| What the helper answers | With a manifest | Without one |
|-------------------------|-----------------|-------------|
| a file does not exist | `MISSING` (`not_installed`) | `MISSING` (`not_declared`) when required and no file of the component exists |
| the launcher would refuse the file (mode, owner, directory), or the helper refuses to start the launcher | `UNHEALTHY` (`self_test_failed`) | `UNMANIFESTED` |
| nothing usable | `UNHEALTHY` (`socket_unanswered`) | `UNMANIFESTED` when the agent sees something at the path, else `MISSING` when required |

Nothing usable means a helper that is stopped, busy, draining for a restart, out of time, older than
the request or not authenticated, and an agent that runs without host helpers
(`--dev-host-helper=off`). It is never read as good, nor as an absent file. The
agent first asks again every 2 seconds for 10 seconds, so that a quick restart
of a helper does not make the host not ready; it does the same for a file that
was being written and for a helper whose own binary was just replaced. A helper
that drains can wait up to 2 minutes for a running image conversion, so such a
restart can make the host not ready for a while. One collection
asks for at most 25 seconds. It runs in the background: heartbeats are
answered from the last snapshot meanwhile, and the agent stops without waiting
for it. The agent's log says what the helper answered whenever that changes.

Each reported component has one state, the first that applies:
`MANIFEST_INVALID`, `MISSING` (declared but not installed, or required and
neither declared nor present: `not_installed`, `not_declared`),
`INCOMPATIBLE` (`version_out_of_range`; `version_unreadable` when no source gave a
version or the version has no numeric part, such as `dev`), `UNHEALTHY`
(`unexpected_extension`, `artifact_digest_mismatch`, `file_digest_mismatch`,
`socket_unanswered`, `self_test_failed`, `digest_limit_exceeded`), `UNMANIFESTED`
(present, no manifest declares it), else `READY`. `socket_unanswered` and `self_test_failed` come before
`INCOMPATIBLE`: without a digest there is no version to judge. A component without a manifest is `UNMANIFESTED` when present and
`MISSING` when required and absent; its version and digests are still reported.
`self_test_failed` on the `virtrigaud-agent` component means that a host shutdown
would not stop the VMs cleanly ("Clean stop of the VMs" below).
The reason `not_content_addressed` is in the closed set but not produced yet,
and a release build produces neither `socket_unanswered` nor
`self_test_failed`.

`artifact_sha256` is the digest of the delivered system extension image, hashed
once per collection however many components name it;
a directory extension has none. A manifest that names an image (a name that ends
in `.raw`) needs that regular file, or a link to one: a directory or a dangling
link of that name leaves the component `MISSING` (`not_installed`). `files` are listed by name with the digest the
agent computed. Hashing reads at most 1 GiB of a file and 4 GiB per
collection; a file above a limit makes its component `UNHEALTHY`
(`digest_limit_exceeded`). The helper reads its files within its own bounds.

**Clean stop of the VMs (development builds).** An agent that systemd runs, with
the `cloudhypervisor` executor, asks the service manager at every collection for
the state of the unit that stops its VMs at a host shutdown (`systemctl show`,
which needs no privilege): `vrtg-vm-shutdown.service` must be loaded and active.
It asks the manager and not the file system, because the
agent's mount namespace can show files the host no longer has. While the answer is
no, or cannot be read, the `virtrigaud-agent` component is `UNHEALTHY`
(`self_test_failed`), so the Host is not Ready and the manager places and starts
no VM there; power-off and delete go on. The agent logs the state of the unit when
the answer changes.

| `vrtg-vm-shutdown.service` | Answer |
|----------------------------|--------|
| loaded and active | yes, even when its stop action has no executor and would stop nothing (below) |
| loaded and not active, or masked | no |
| not found, but still active: its file is gone, as after an unmerge | no, until the agent is restarted |
| not found and inactive | yes, a host that is not set up from the packaged units; no, until the agent is restarted, when `vrtg-agent.service` itself runs without its file |

It reads up to three times, two seconds apart, so that a restart of the unit does
not count. Every no ends by itself once its cause does, a failed `systemctl`
included, except a lost unit file: that also breaks the helper sockets, which the
merge does not repair ([below](#the-system-extension-image)), so the agent keeps
the answer in memory until it is restarted, and its log says what to do. It is not immediate: with the collection every 60 seconds and the
manager's own interval, the Host can stay Ready for about two minutes, and the
agent does not refuse an operation for this reason. It also does not see an unmerge
of which systemd was not told (`--no-reload`).

**A yes does not prove that the VMs would be stopped.** The agent does not look at
the unit's stop action. The packaged one runs `shutdown-vms` with no flags, so with
the executor `none`, which stops nothing. When only `vrtg-agent.service` has the
drop-in for Cloud Hypervisor, the shutdown unit is active, the Host can be Ready,
and a host shutdown kills the VMs. Give both units their drop-in and check it as
[Cloud Hypervisor executor](#cloud-hypervisor-executor-development-builds) says.

**Unexpected extensions.** Every entry of the system extension directories
(`/etc/extensions`, `/run/extensions`, `/var/lib/extensions`,
`/usr/lib/extensions`, `/usr/local/lib/extensions`, in that order; the first
directory that holds a name wins, and `x` and `x.raw` are one name, as for the
system extension tool) that no manifest declares is listed. A `.raw` regular
file (or a link to one) is an undeclared image with its digest. A link to
`/dev/null` masks an extension and is not listed. Everything else is listed as
a directory extension, without a digest, so that nothing unusual in these
directories is hidden: a directory, a dangling link, a device node, a FIFO, a
versioned (`.v`) directory, a file without the `.raw` suffix, and an image
that cannot be hashed (over the limit, unreadable). Two entries of one directory that name the
same extension (`x` and `x.raw`) make the report `UNREADABLE`
(`probe_failed`): which one the tool takes is not defined, and neither may be
dropped. Entries whose name starts with a dot are skipped: the tool's image
discovery ignores them, so they are never merged (stated from the tool's
source, not checked against a local manual). One such entry never makes
the whole report an error; the manager sees an unexpected extension and keeps
the host out of service. Entries are listed whether or not the extension is
merged. A directory extension that holds a catalog file of a component, and
that the component does not declare itself, makes that component `UNHEALTHY`
(`unexpected_extension`); an image that overlays a component's files is not
detected. The search order follows the current system extension manual; the
older manual pages list only the first three directories.

**Feature probes.** `cgroup_v2`, `clone_into_cgroup`, `pidfd`, `pidfs_handle`,
`pidfd_info_exit`, `initial_pid_namespace`, `initial_cgroup_namespace`,
`initial_time_namespace`, `hypervisor_pause_resume`, `secure_boot`,
`measured_boot`, `extension_image_policy_signed`, `kvm` and `tun`, each
`PRESENT`, `ABSENT` or `ERROR` with a reason (`probe_failed`, `probe_timeout`,
`permission_denied`, `not_evaluated`). They are data reads and calls on the
agent's own descriptors: `pidfd_open`; a file handle taken from its own process
descriptor and opened again (`name_to_handle_at`, `open_by_handle_at`), which
must give the same process; `statfs` of the cgroup root; the namespace links;
whether the host exposes `/dev/kvm` and `/dev/net/tun`, read from sysfs
(`/sys/class/misc/kvm/dev` must read `10:232` and `/sys/class/misc/tun/dev`
`10:200`); the agent never opens either device, and the sysfs files stay
readable when the service hides device nodes. A `tun` module that is not loaded
yet (it is often loaded on first use) has registered nothing and reads
`ABSENT`; and the firmware's Secure Boot variable. A missing Secure
Boot variable means `ABSENT` only when the host has no EFI firmware, or
efivarfs is mounted and does not hold it; EFI firmware with efivarfs not
mounted is `ERROR`. `measured_boot` says whether a TPM firmware event log is
present, and is `ERROR` unless securityfs is mounted. `clone_into_cgroup` and
`pidfd_info_exit` are inferred from the kernel release: they cannot see a
feature a distribution backported, so they err towards `ABSENT`. Two probes
cannot be decided without running something and are reported `ERROR` with
`not_evaluated`: `hypervisor_pause_resume` (it needs a self-test of the
hypervisor in a sandbox) and `extension_image_policy_signed` (the policy is not
in a file the agent can read).

**Process identity tier.** The strongest mechanism this host supports for
identifying a process the agent starts, as the probes show: `PIDFS_HANDLE` when
a file handle of a process descriptor opens the same process again,
`PIDFS_INODE` when the agent's own process descriptor lives on the process file
system, else `START_TIME`. The service manager's descriptor store is not used yet, so
`PIDFD_STORE` is not reported.

### Bounds

The report is never truncated. When an observation would exceed a bound, the
inventory is `OVER_LIMIT` and lists nothing, with a reason: more than 32
components or 64 entries in a manifest directory (`too_many_components`), more
than 8 files in a component or 64 in all (`too_many_files`), more than 32
features (`too_many_features`), more than 16 unexpected extensions or 256
entries in an extension directory (`too_many_extensions`), or more than 32 KiB
encoded (`inventory_too_large`). A manifest directory that cannot be read, a
manifest or component file that the agent must read itself and cannot, or a collection that cannot
finish makes it `UNREADABLE` (`manifest_dir_unreadable`, `io_error`,
`probe_failed`). Every reason is a member of a closed set; no error text, path,
file content or environment value is ever copied into the report.

### What the collector never does

It never runs a program found on the host: no component binary with a version
flag, no package tool, no self-test. Versions are read as data: an
`extension-release` file (`SYSEXT_VERSION_ID`, else `SYSEXT_IMAGE_VERSION`;
the unprefixed `VERSION_ID` is the host release the extension fits and is never
used), the packaging metadata note of an ELF file (only the note section, at
most 64 KiB; the ELF header and section table are read to find it), or a Debian
or Alpine package database (a line longer than 64 KiB is skipped; a read error or a database over 32 MiB gives no version, never a half-read answer). A package
database in a binary format is not read. Every parser is Go code with a bounded
input and is fuzzed; the collector links no C code. Files are looked at before
they are opened, and a device node or FIFO is never opened. Logs carry a class
(permission, not found, an errno number), never an error's text, a path or a
file name. A test checks that the collector's sources import
nothing that starts a process.

### Limits

- A static binary, and firmware or a kernel image, usually carry no packaging
  note and no package entry, so their version reads `version_unreadable` (the
  component is `INCOMPATIBLE`). In a development build the components under
  `/usr/lib/virtrigaud` have a compiled or attested version instead; in a
  release build, and for `guest-kernel` and `hypervisor-firmware`, nothing
  attests one.
- The collector runs inside the agent process, which also holds the signer's
  interface. A compromised agent can report any inventory, and a hostile
  manifest or component file reaches the agent's own parsers. Moving the
  collector into a separate unprivileged process is required before the
  regulated profile.
- Digests are computed when the collector runs, not when a component starts:
  a file can change between collection and use. The inventory detects drift at
  the next collection; it does not prevent it.
- The agent trusts manifests delivered by the same provisioning path as the
  components. A manager's policy of accepted origins, and an allow-list of
  digests, are the counters; neither is in the agent.

### Changing the components of a host (development builds)

The manager reads its allow-list at start, and a component's manifest attests
one build only, so change the managers first and the hosts one at a time:

1. Give every manager an allow-list with the new builds beside the old ones, and
   restart it. The allow-list has one entry per component and version, so for
   `cloud-hypervisor` `55.0` add the new files as another alternative of the
   entry it already has. For a host bundle,
   `hack/verify-host-bundle.sh --allow-list` prints the entries (see
   [Host bundle](#host-bundle-development-builds)); a new system extension image
   needs new entries even when its programs did not change. While hosts with an older
   agent remain, leave `virtrigaud-helper` and `virtrigaud-launcher` out of
   `required`, which that output includes: such an agent may not report them
   ready.

   Concatenating two allow-lists does not work: the manager refuses repeated
   entries, so `cloud-hypervisor` `55.0` may appear once. Each input must be
   one allow-list that the verifier printed or that a manager already has in
   force (version 1, one document in the file). To merge the list the managers
   have (`old.json`) with the one printed for the new bundle (`new.json`) with
   `jq` (tested with 1.7), into a new file:

   ```bash
   jq -n --slurpfile a old.json --slurpfile b new.json '
     def one(l): if (l | length) != 1
       then error("each input must be exactly one allow-list") else l[0] end;
     def check:
       if type == "object" and keys == ["components","required","version"] and .version == 1
          and all(.components[]; keys == ["alternatives","name","version"])
          and ((.components | map([.name, .version])) | length)
              == ((.components | map([.name, .version])) | unique | length)
       then . else error("not a version 1 allow-list without repeated entries") end;
     ([one($a), one($b)] | map(check)) as $in
     | { version: 1,
         required: ($in | map(.required) | add | unique),
         components: (
           $in | map(.components[]) | group_by([.name, .version])
           | map({ name: .[0].name, version: .[0].version,
                   alternatives: (map(.alternatives[]) | unique) }) ) }
   ' > allow-list.json.new && mv allow-list.json.new allow-list.json
   ```

   It fails (exit 5, nothing written to `allow-list.json`; delete the empty
   `allow-list.json.new`) when an input is empty, holds two documents (two lists
   pasted into one file), has another `version`, has a field the manager does
   not know at the top level or in a component, or repeats a name and version.
   It does not check digests or the rest of an entry: that is why the inputs
   must be ones the verifier or a manager already accepted.

   Entries with the same name and version become one entry with the
   alternatives of both, identical alternatives once; entries of different
   versions stay separate (the agent, helper and launcher carry the bundle's
   version, so their old and new entries stay apart); `required` is the union.
   To leave the helper and the launcher out of `required` while older agents
   remain, write a second file and use that one from here on:

   ```bash
   jq '.required -= ["virtrigaud-helper","virtrigaud-launcher"]' allow-list.json > allow-list-relaxed.json
   ```

   The files of both commands were accepted by the manager's parser
   ([`hostinventory.Parse`](../internal/hostinventory/allowlist.go)) for the
   allow-lists of two bundles of different versions (other agent and helper,
   same Cloud Hypervisor), and merging a list with itself gave the same list.
   The command was also run with an empty input, an input of version 2, an
   input with an unknown field, one with a repeated entry, and two lists in one
   file: each failed with exit 5 and no output. The manager reads the file once,
   at start, so compute the pin of the file you give it (`sha256sum
   allow-list-relaxed.json`, or `allow-list.json` if you did not relax it),
   restart the manager with both flags and read its log: `Component allow-list
   loaded` with that SHA-256 means it is in force, `The component allow-list is
   not in force` means it was refused (see
   [the manager page](host-inventory-manager.md#the-component-allow-list)).
2. On each host, install the new files **with their manifests**. Remove a
   manifest in `/etc/virtrigaud/host-components.d/` that declares the same
   component as one in the read-only directory: two declarations are
   `MANIFEST_INVALID` (`duplicate_declaration`). A `cloud-hypervisor` manifest
   made for `/usr/bin` must go too: it names the file `ch-remote`, which this
   catalog does not have, so it is `MANIFEST_INVALID` (`parse_error`). On a host
   prepared with an earlier version of `test/agent-lab/ch-boot/components.sh`,
   also remove the directory extensions it made in `/var/lib/extensions`
   (`cloud-hypervisor`, `virtrigaud-helper` and `virtrigaud-launcher`) and run
   `systemd-sysext refresh` **before** you install the new files. An extension
   that no manifest names is an unexpected one, which alone keeps the host not
   ready, and a merged one hides the files installed under it.
3. Restart the agent **and every host helper**
   (`systemctl restart vrtg-helper-{scope,vmm,fs}.service`, and
   `vrtg-helper-net.service` where networking is used), then wait for the Host
   to be Ready.
4. When every host is done, remove the old builds from the allow-list, and add
   the helper and the launcher to `required`.

The restart of the helpers is not optional. A helper whose binary was replaced
keeps running the old one and answers `HELPER_CHANGED` for the launcher until
it is restarted, so the launcher stays `UNHEALTHY` (`self_test_failed`). It
restarts itself only when it is next asked to start a workload, and a host that
is not ready gets few such requests. In the same way a helper older than
`CHECK_RUNTIME` leaves every component it answers for `UNHEALTHY`
(`socket_unanswered`) until the new one runs.

A manager that does not know the new allow-list entries still verifies the
report of a new agent, because the signed format and its values did not change;
it keeps the host not ready. An older agent keeps reporting as before and is
judged by the old entries. While a host is not ready it gets no new VM, and
creates and power-on are held; power-off and delete are not held by the
manager, but the agent needs the `vmm` helper for both (see
[Host bundle](#host-bundle-development-builds)).

## Host helpers (development builds)

The agent holds no privilege and never will: it cannot create a cgroup, start
a process under another user, signal a process it does not own, set a quota or
relabel a file. Work that needs privilege goes to small root helpers that the
agent asks over local sockets. One binary, `vrtg-helper`, serves four roles,
each from its own unit and socket (the `net` role only on hosts with VM
networking):

| Role | Unit and socket | Verbs | Capabilities (bounding = permitted) | Reaches PID 1 |
|------|-----------------|-------|-------------------------------------|---------------|
| `scope` | `vrtg-helper-scope.{service,socket}` | `IDENTIFY`, `ENSURE_SCOPE`, `SCOPE_STATUS` | `CAP_SETUID CAP_SETGID` (not effective) | yes: it keeps the VM scope through systemd |
| `vmm` | `vrtg-helper-vmm.{service,socket}` | `IDENTIFY`, `CREATE_LEAF`, `KILL_LEAF`, `KILL_HELPERS`, `REMOVE_LEAF`, `RESERVE_SLOT`, `SPAWN`, `WAIT`, `SCAN_VMM`, `CHECK_RUNTIME` | `CAP_SETUID CAP_SETGID CAP_SETPCAP` (not effective) | no: `/run` is hidden (`TemporaryFileSystem=/run:ro`) |
| `fs` | `vrtg-helper-fs.{service,socket}` | `IDENTIFY`, `SET_PROJECT_QUOTA`, `CLEAR_PROJECT_QUOTA`, `RELABEL` | `CAP_SYS_ADMIN CAP_FOWNER CAP_DAC_READ_SEARCH` | no: `/run` is hidden |
| `net` | `vrtg-helper-net.{service,socket}` | `IDENTIFY`, `TAP_ENSURE`, `TAP_OPEN`, `TAP_SET_STATE`, `TAP_DELETE`, `TAP_LIST` (see [VM networking](#vm-networking-development-builds)) | `CAP_NET_ADMIN` | no: `/run` is hidden |

**This version serves every verb of the table**: `IDENTIFY`, the `fs` role's
verbs (see [Filesystem role](#filesystem-role)), the `scope` role's
`ENSURE_SCOPE` and `SCOPE_STATUS`, the `vmm` role's `CREATE_LEAF`,
`KILL_LEAF`, `KILL_HELPERS`, `REMOVE_LEAF` and `SCAN_VMM` (see
[The VM scope](#the-vm-scope-development-builds)), its `RESERVE_SLOT`,
`SPAWN` and `WAIT` (see
[Workload slots, SPAWN and WAIT](#workload-slots-spawn-and-wait-development-builds))
and its `CHECK_RUNTIME` (see
[Runtime file check](#runtime-file-check-development-builds)).
A helper and an agent of different versions refuse an unknown verb by its
number; a verb a helper knows but does not serve answers `NOT_IMPLEMENTED`. A verb of another
role answers `VERB_NOT_IN_ROLE`. A release build of `vrtg-helper` refuses every
command and exits 1.

**What the split contains, and what it does not.** Any root process that
reaches systemd (PID 1) can have it start any service, whatever its own
capabilities, so the `scope` role is host root by design; its whole input is
"make sure the scope exists" and "read it back", with no parameters and no
file descriptors. The `vmm` and `fs` roles cannot reach PID 1 or the system bus
by path, and every role is non-dumpable, so no role can go through another's
`/proc/<pid>/root`. On a host without SELinux that is defence in depth only: the roles
run as root, a compromised `vmm` role can start a process in the agent's
cgroup under the agent's uid (and so pass another role's peer checks), and a
root process may reach the `/run` of another root process on the host (not a helper) through `/proc`. The
roles therefore trust one another on such hosts. Only an enforcing SELinux
policy that confines each role (planned, not part of this version) makes the
split a real boundary, and only the peer label check (below) stops the
impersonation.

### Protocol

- `AF_UNIX` `SOCK_SEQPACKET`, one request and one response per connection.
  Each message is one byte of protocol version (1) and one protobuf message
  (`internal/agent/hostsup/hostsuppb/hostsup.proto`, internal, regenerated
  with `make proto-agent-hostsup`). A request is at most 4 KiB, a response at
  most 16 KiB.
- Decoding is strict on both sides: an unknown field at any depth (every
  nested message and list element), an enum value the schema does not
  define, a request without a verb, a string over 256 bytes (512 for a
  target's relative path), a bytes field over 64 bytes or a list over 16
  entries (256 in a scan result) is refused. A truncated message or control
  area, credentials, or any control message but `SCM_RIGHTS` is refused.
- File descriptors travel only with `SPAWN` (at most 8, received
  close-on-exec), and back only with `SPAWN`'s `started` answer (the
  workload's pidfd). Descriptors sent with any other verb are closed and the
  request is refused `BAD_REQUEST` (`unexpected_fds`); a role without `SPAWN`
  refuses any descriptor.
- Statuses and reasons are closed sets (`internal/agent/hostsup/role`).
- Each role serves at most 16 connections at once, of which 4 are kept for
  the control verbs (`IDENTIFY`, `SCOPE_STATUS`, `ENSURE_SCOPE`, `KILL_LEAF`,
  `KILL_HELPERS`, `REMOVE_LEAF`): long waits can never stop a kill. A data verb
  that would take a kept connection gets `BUSY` (`control_lane_reserved`). A
  connection over the 16 is answered `BUSY` (`lanes_full`) without being
  read; a client whose request is already queued may read a connection
  reset instead, which the agent treats the same (`helper_unavailable`).
- A connection must send its request within 1 s; after that the verb's own
  deadline applies: 5 s, or 35 s for `WAIT` (its long-poll is at most
  30 s), 65 s for `KILL_LEAF` and `KILL_HELPERS` (their wait is at most
  60 s), 60 s for `ENSURE_SCOPE`, 20 s for `SPAWN` and 15 s for
  `CHECK_RUNTIME`.
- Rate limits per verb, each verb its own bucket: `IDENTIFY`, `SCOPE_STATUS`
  and `SCAN_VMM` 10/s (burst 20), `WAIT` 20/s (burst 40), `ENSURE_SCOPE`
  1/s (burst 5), `CHECK_RUNTIME` 1/s (burst 4), every other state-changing
  verb 50/s (burst 100). On top of
  that, the state-changing verbs of one role share a cap of 50/s (burst
  200), so the records that are always written stay bounded for the whole
  role. Over a limit, `BUSY` (`rate_limited`); the request changes nothing.
- An answer that cannot be encoded (too large, or not valid UTF-8) is
  replaced by a fixed `INTERNAL` answer, and the audit records `INTERNAL`.

### Authentication

The helper, for every connection, before it answers:

1. reads the peer: its credentials (`SO_PEERCRED`), its unit and its label
   (`SO_PEERSEC`). The unit is read from the peer's pidfd cgroup id
   (`SO_PEERPIDFD` and `PIDFD_GET_INFO`, compared with the inode of
   `/sys/fs/cgroup/system.slice/<unit>`), which needs no `/proc`; on a kernel
   without it, from `/proc/<pid>/cgroup` while the pidfd still names the
   process, or bracketed by two equal reads of the process start time. Any
   read error refuses the peer (`PEER_REFUSED`, `peer_unreadable` or
   `unit`), never passes it;
2. requires the agent's uid (`uid`), and, when the configuration names an
   agent label, that label (`label`); this happens before any byte of the
   request is decoded;
3. after decoding, requires the peer's unit to be one of the verb's expected
   units: `vrtg-agent.service` for every verb (the VM shutdown unit is added
   for the kill and scope status verbs only once VMs run through the helpers;
   the configuration refuses it before then);
4. requires the verb to be in its role, before any validation or action.

The agent, before it sends anything, requires the server end of the
connection to be root (`SO_PEERCRED`) and, when the configuration names a
label for the role, to have it. The sockets live in `/run/virtrigaud-helper`,
made by tmpfiles as `0750 root virtrigaud-agent`, so only root can place a
socket there. Under socket activation the listening socket is systemd's, so
`SO_PEERCRED` names its creator (PID 1): the uid-0 check proves the socket is
systemd's in that directory, not which process serves it. The label check
is the stronger one, because systemd labels the socket from the service
executable's context. At `IDENTIFY` the agent also requires the protocol version, the
role it dialled, and the digest of the helper configuration to equal its own
reading of the file.

With `--dev-host-helper=identify` the agent identifies all three roles at
start and refuses to start with reason `UnsupportedHost` and one of
`helper_unauthenticated`, `helper_version`, `helper_config` or
`helper_unavailable` (no helper answered, or it refused). The default, off,
changes nothing.

With `--dev-host-helper=storage` (and the fakestorage executor) the agent
identifies them the same way, and only then starts the VM scope watcher
(its first pass at storage start, never before every role identified) and
hands the filesystem role to the local storage for quotas and labels. A
development agent opens its store with the VM scope records' schema whatever
the flag says, so a store that holds a scope record (which raises the
store's minimum reader version) keeps opening when the agent is restarted
without the flag.

### Capability self-check

At start each helper first makes itself non-dumpable (`PR_SET_DUMPABLE` 0).
It then reads its own `/proc/self/status`, `securebits` and dumpable flag and
exits 2 (which its unit does not restart) unless it runs as root under
no-new-privileges and a seccomp filter, is not dumpable, its bounding and
permitted sets are exactly its role's, nothing is inheritable or ambient and
no securebits are set. The `scope` and `vmm` roles then clear their effective
set on every thread (`capset` through `syscall.AllThreadsSyscall`) and check
again, reading every thread's `CapEff`: they keep their capabilities
permitted only to hand them to a process they start. The `fs` role keeps them
effective.

Why non-dumpable: every role runs as root. A root process may open another
root process's `/proc/<pid>/root` when its effective set covers the target's
permitted set, and the `vmm` role's permitted set covers the `scope` role's.
Without the flag, a compromised `vmm` role could reach systemd's private
socket through `/proc/<scope pid>/root/run/systemd/private`, past its own
`/run` cut-off. A non-dumpable process's `/proc` entries need
`CAP_SYS_PTRACE`, which no role holds. Other root processes on the host
(outside the helpers) are not covered by this.

The helper must be built without cgo: `make build-helper` builds it with
`CGO_ENABLED=0`. A build with cgo cannot clear the effective set on every
thread, so `vrtg-helper serve` refuses with exit 2 before anything else.

### Audit

Every answered request is one journal record (`"audit": true`, a
`message_id` per verb) with the request and operation ids, the peer's uid,
pid, start time, cgroup and label, how the unit was read, the verb, the
status, the reason and the duration. Every state-changing request that
reaches its verb's handler is always logged. Every other record (requests
that change no state, and every refusal before the handler: peer, decode,
role, connection lane) is kept to 100 a second (burst 200); beyond that it is
counted as suppressed. Refusals of the peer before the verb is known have a
small budget of their own (20 a second, burst 40), so that a flood of other
requests cannot reduce failed impersonation attempts to a count. Requests
refused by their rate limit are counted, not logged: they changed nothing. A summary record every 60 seconds counts per verb
the requests served, refused (by status) and rate-limited, and the suppressed
records. journald's rate limit stays on for the helpers
(`LogRateLimitIntervalSec=30s`, `LogRateLimitBurst=20000`), sized above all of
this, so that a flood of cheap requests cannot rotate the audit out of the
journal.

### Units and configuration

Each helper unit runs `vrtg-helper serve --role=<role>` as root with its
role's bounding set, `NoNewPrivileges=yes`, no ambient capabilities,
`ProtectSystem=strict`, a private network (`AF_UNIX` only), `ProtectProc=default`
(so the `/proc` fallback of the peer check can read the agent; the pidfd path
needs no `/proc`; the `scope` role also has `ProcSubset=all`, for the boot id
under `/proc/sys`), in `vrtg.slice`, and denies by name the calls its
capabilities would make dangerous:
`open_by_handle_at name_to_handle_at @mount @debug ptrace process_vm_readv
process_vm_writev kcmp pidfd_getfd bpf perf_event_open @swap @reboot @module
@raw-io kexec_load kexec_file_load`. Each socket is
`/run/virtrigaud-helper/<role>.sock`, `root:virtrigaud-agent` `0660`. The agent
unit wants the three sockets and starts after them (`Wants=`, never
`Requires=`). A test checks every host path each role opens by default
against that role's sandbox (`ProcSubset`, `ProtectProc`, `ReadWritePaths`,
`ProtectControlGroups`, `TemporaryFileSystem`).

Every role sets `GOMAXPROCS` to 2 at start, whatever the environment says,
which bounds its threads on any CPU count: 2 running Go code, the system
monitor, 2 garbage collector workers and one per connection blocked in a
system call (16), 21 in all. `TasksMax` is sized from that bound with a
margin: 64 for `vmm`, 32 for `fs`, and 40 for `scope`, which also holds the
anchor's threads until the anchor moves into the scope. The anchor runs on
one.

The helpers and the agent read `/etc/virtrigaud/helper.json`, else
`/usr/share/virtrigaud/helper.json` (`packaging/helper/helper.json` is a
development sample). The file and every directory above it must be owned by
root, writable by root only and not symbolic links; unknown keys are refused.
The agent, signer and anchor uids and the slot and VM uid ranges must not
overlap, and none may be 0. Pools may not be under `/run`, `/home`, `/root`, `/tmp`, `/var/tmp`, `/proc`, `/sys` or `/dev`, which the helper units hide or replace, and neither may `vmScope.stateMount`. A pool UUID of only zeros is refused. The `fs` role
uses the pools, the project ids and the label map; the leaf limits are
validated and stored for later verbs. `vmScope.stateMount` names the mount
point of the file system that holds the agent's state directory (`/` when it
is on the root file system), and `vmScope.stateFSUUID` its filesystem UUID.
**If the state directory is not on the root file system, set both to the file system
that holds it** (`/var`, for example, when `/var` is a volume of its own). Nothing
compares the setting with the real state directory. The mount point must be that of the whole file system: when a subdirectory of the volume is
bind mounted on the state directory, name the volume's own mount point, not
`/var/lib/virtrigaud-agent`. The `scope` role refuses a bind mount of a subdirectory
and then creates no scope, so no VM starts. An XFS volume that holds only the state
directory needs this layout, with the volume's own root owned and readable by root,
because the role cannot prove the UUID of an XFS file system whose root only the agent's
user can read. The role checks the mount when it creates the scope, so on a host whose
scope already exists a wrong value shows only after the next boot.
The sample leaves each pool's `fsUUID` empty and ships the placeholder
`00000000-0000-0000-0000-000000000000` for `vmScope.stateFSUUID`: **set each
to the real filesystem UUID** (`blkid` or `findmnt -no UUID <mount point>`).
The `scope` role never creates a scope while the state mount is unset or any
of these UUIDs is empty or still the placeholder.

VM leaves are off unless the file enables them with both `vmLeaves`
(`maxVMLeaves`, at most 4,096 and no more than the VM uid range holds;
`memoryMaxBytes` and `pidsMax`, the largest `memory.max` and `pids.max` of
one VM leaf; `hostMemoryBytes`, the memory budget of every VM together,
which `memoryMaxBytes` × `maxVMLeaves` may not exceed and which the `scope`
role writes as the `memory.max` of `vms/`) and `kvmGID`, the group that owns `/dev/kvm` on the host (`stat
-c %g /dev/kvm`), which may not fall in the slot or VM uid range nor be the
agent's, the signer's or the anchor's group. The sample
enables neither: the kvm group differs per host. With VM leaves enabled the
`scope` role gives `vms/` (and the scope's own bound) room for exactly
`maxVMLeaves` leaves, repairing an existing scope to it at the next
`ENSURE_SCOPE`.

### Filesystem role

The `fs` role sets the project quota of a binding directory and the SELinux
label of a staged VM file or binding directory, so that the agent holds
neither right. Its verbs accept only these paths below the pool root, where
`<vm>` is `[0-9a-z-]{1,128}`, `<binding>` and `<op>` are 32 lower-case hex
digits and `<name>` is a data disk name (`[a-z0-9][a-z0-9-]{0,62}`):

| Verb | Paths | Effect |
|------|-------|--------|
| `SET_PROJECT_QUOTA` | `staging/<vm>.<binding>.<op>` (before any file is created in it), `vms/<vm>/<binding>` (a grow) | the directory gets the project id and inheritance; the id gets a hard block limit |
| `CLEAR_PROJECT_QUOTA` | `trash/<op>`, `trash/<op>/<binding>`, `staging/<vm>.<binding>.<op>` | every limit of the directory's own project id is removed (unlimited) |
| `RELABEL` | `staging/<vm>.<binding>.<op>` (VM directory type); `staging/<vm>.<binding>.<op>/` + `disk.raw`, `seed.iso` or `data-<name>.raw`, each optionally with `.part` (VM image type) | the label is set and read back |

A path outside its verb's grammar, an unknown pool, or a target kind or
label type that does not fit is refused `BAD_REQUEST` (`grammar`). Labels
are set in staging only, so a published binding is never relabelled.

**No descriptor from the agent.** The role takes no file descriptor (the
request is refused, and nothing is done). A descriptor of the agent's
shares the agent's open file description, and with it the agent's locks;
the helper opens every pool and target itself. The agent asks while it
holds the binding's lock; the helper takes no lock of its own.

**Pool identity, before every verb.** The configuration must name the
pool's filesystem UUID (`fsUUID`) and its marker's UUID (`poolUUID`, 32 hex
digits as in the marker, or dashed); otherwise `UNSUPPORTED_HOST`
(`unconfigured`). The mount point is opened without following a symbolic
link anywhere in its path; a missing mount point, or one reached through a
link, is `UNSUPPORTED_HOST` (`mount`). The filesystem under it must have that UUID,
proved by the same chain the `scope` role uses for its mounts
(`internal/agent/hostsup/fsident`): read with `FS_IOC_GETFSUUID`; on kernels
without it, from the XFS geometry (XFS), or as the `statfs` fsid that ext4
derives from the UUID (ext4). The fallbacks need both the `statfs` magic and
the pool mount's type in the mount table to agree, so on a kernel without
the ioctl an ext2 or ext3 filesystem (mounted by the ext4 driver) is
refused, as is any other filesystem: `UNSUPPORTED_HOST` (`probe`). An
all-zero UUID identifies nothing and is never accepted. The fallbacks stay
although the agent needs Linux 6.8 or newer: the ioctl does not answer for
every filesystem on every supported kernel (ext4 on 6.8, for one), and a
path-only descriptor can use only the `statfs` route.
The pool marker `.vrtg-pool` must be a regular file owned by the agent with
one link, at most 4096 bytes, of format version 1 with that `pool_uuid`.
The pool must also be the root of its filesystem: the mount it is reached
through (`statx` mount id) must be rooted at the mount point and show the
filesystem's root (`/` in the root field of `/proc/self/mountinfo`). The
unit's `ReadWritePaths=` makes the mount point a mount root in any case, but
the bind of an unmounted mount point, or of a sub-directory of some
filesystem, shows that directory rather than `/`. A kernel that reports no
mount id is refused `UNSUPPORTED_HOST` (`probe`). A mismatch is
`TARGET_MISMATCH` (`pool_identity`).

**Target.** The path is resolved with `openat2` beneath the pool (no
symbolic or magic links, no mount crossing) to a path-only (`O_PATH`)
descriptor, which never blocks. The helper's unit sets `RestrictSUIDSGID=yes`
too, so its `openat2` calls (this one and the pool's mount point, resolved
from `/` with no link in any component) go through `fsx.NewOpenat2`: the
kernel call while it works, and, after it answers `ENOSYS`, the same
component walk the agent's storage uses (see Path resolution above), with the
same refusals and the same errnos. `statx` on it must show a directory or a
regular file as the request says (a FIFO, a device or a symbolic link is
refused before anything opens it), the request's device, inode and birth
time, the agent as owner and, for a file, one link; otherwise
`TARGET_MISMATCH` (`target`). Only then is it reopened through the helper's
own `/proc/self/fd` entry, non-blocking and without taking a terminal. A
filesystem that reports no birth time is refused `UNSUPPORTED_HOST`
(`probe`).

**Quotas.** The project id must be inside the configured `projectIDs`
range (never 0), and the hard limit above 0 (0 would mean unlimited) and at
most `maxBytesPerBinding` (which the configuration caps at 2^60 bytes); it is set in 512-byte blocks, rounded up, and a
limit that would overflow is refused (`OUT_OF_RANGE`, `range`). Without a
range or a maximum the verbs answer `UNSUPPORTED_HOST` (`unconfigured`).
`SET_PROJECT_QUOTA` acts only on a directory without a project id or with
the same one (it is idempotent); on a published binding (a grow) the
directory must already carry the id, since its existing files would not take
a new one. `CLEAR_PROJECT_QUOTA` acts only on a directory
that carries the id; otherwise `TARGET_MISMATCH` (`project`). The limit is
written with `quotactl_fd` (`Q_XSETQLIM`) on the pool root, with the block
and inode soft and hard limits all written (soft and inode limits 0), so an
earlier user of the id leaves no limit or grace period behind; the limit is
set before the id is given to the directory. A limit that would lower the
id's current limit (an unlimited id counts as the highest) below what the
id already uses (`Q_XGETQUOTA`) is refused `OUT_OF_RANGE` (`below_usage`):
the VM would fail its writes. Clearing makes the id
unlimited and leaves the id on the directory: the agent may reuse an id
only once the trash directory holding its files is fully removed, or a new
binding would inherit their usage. A filesystem without project quotas
answers `UNSUPPORTED_HOST` (`probe`), and `SET_PROJECT_QUOTA` on a pool whose
mount does not enforce them (the mount table's super options lack
`prjquota`, `pquota` or `prjjquota`, or carry `pqnoenforce`) answers
`UNSUPPORTED_HOST` (`quota_not_enforced`) before anything is set; so does a
filesystem whose live quota state (`Q_XGETQSTATV`, which needs no
privilege) does not report project limits enforced, which also catches
ext4 after `quotaoff -P`, whose mount options still say `prjquota`.

**Labels.** The agent sends a label type and two categories, never a
context string (`internal/agent/storage/label`). The helper builds the
context from its configuration's label map:
`<user>:<role>:<type>:<sensitivity>:c<C1>,c<C2>`, written `c<C1>.c<C2>` when
the categories are adjacent. The categories must be increasing and inside
the configured range (`OUT_OF_RANGE`), and the label map complete
(`UNSUPPORTED_HOST`, `unconfigured`). A directory takes the VM directory type
and a file the VM image type, never the other. Without SELinux enabled the
verb is refused (`UNSUPPORTED_HOST`, `probe`): the attribute would mean
nothing. The label is read back and compared by meaning (user, role, type,
sensitivity and category set), so the kernel's spelling of adjacent
categories does not matter; a different label is `INTERNAL`
(`label_readback`). The agent verifies labels at boot the same way.

**Pool mounts in the unit.** `ProtectSystem=strict` leaves every pool
read-only for the helper until a drop-in adds its mount point. systemd makes
that path writable when the helper starts, in the helper's own mount
namespace, so the helper sees a pool only as it was mounted at that start.
The `fs` role therefore exits after a minute without an open connection
(`role.FSIdleExit`; it serves every request it accepted first) and socket
activation starts it again, in a fresh namespace, on the next request: a
pool mounted or mounted again since is then seen. Until then the
filesystem-root check refuses an unmounted pool (`pool_identity`). The
`scope` and `vmm` roles never exit when idle: the scope role holds the VM
scope anchor's lifeline, and the vmm role is the parent of the workloads it
started.

Steady requests (about other pools, say) could keep the `fs` role from ever
being idle for a minute, so it also has a maximum lifetime
(`role.FSMaxLifetime`, ten minutes): once older, it exits the same clean way
at the first moment no connection is open. Like the idle exit it needs such
a moment: a client that kept a connection open would keep the helper up.
The agent's client opens one connection per request and closes it when the
answer arrives or the request's deadline passes. The agent, for its part, asks
nothing about a pool for two minutes after the helper refused it with
`pool_identity`, so its own retries never keep a stale view alive. Exiting
on a refusal would be wrong: a pool that stays unmounted would then spend
the unit's start limit.

One `fs` helper serves every pool, so the drop-in must never make it require
a pool: one pool unmounted would stop the helper for all pools, and a
request would start that pool's mount again against the operator's stop.
Per pool, order the helper after the mount and restart it with the mount,
nothing more. For a pool at `/srv/vrtg/default` (mount unit
`srv-vrtg-default.mount`, see
`systemd-escape -p --suffix=mount /srv/vrtg/default`), for example
`/etc/systemd/system/vrtg-helper-fs.service.d/pools.conf`:

```ini
[Unit]
# Wait for a pool being mounted at boot; never require it.
After=srv-vrtg-default.mount
# Stop or restart with the mount unit, so no stale view outlives it.
PartOf=srv-vrtg-default.mount

[Service]
ReadWritePaths=/srv/vrtg/default
```

Repeat the two `[Unit]` lines and the path for each pool. Without the
`ReadWritePaths=` line the verbs answer `UNSUPPORTED_HOST` (`mount`). A
remount that systemd does not see as a stop and start of the mount unit (for
example a manual `mount --bind` over the pool) is picked up at the next
idle exit; `systemctl restart vrtg-helper-fs.service` picks it up at once.

**Start limit.** The `fs` unit restarts on a failure only (the idle exit is
status 0) and allows 30 starts in 5 minutes, against 10 for the other roles,
because idle exits (at most five in five minutes, plus at most one exit at
the maximum lifetime per ten minutes) and restarts propagated
by `PartOf=` from the pools' mount units count towards it. A pool whose
mount unit restarts more than about twenty times in five minutes can still
put the role in `start-limit-hit`, and then its socket stops activating it
for every pool until `systemctl reset-failed vrtg-helper-fs.service
vrtg-helper-fs.socket`.

**Threat-model notes.**

- Project quotas bound what a binding may use, not what the agent may do.
  The owner of a file or directory may change its project id itself (the
  kernel checks only that the caller owns the inode), so the agent can move
  its own files out of any quota; the helper's project checks catch agent
  bugs, they are not a boundary against the agent. For the same reason a
  VM's uid must never own a file or directory in a binding: it reaches its
  disks through ACL entries and descriptors only. The agent's storage
  enforces both: no path creates a binding file owned by a VM uid (a create
  refuses a VM uid equal to the agent's, verification requires agent
  ownership), and a project id is released only after the directory holding
  its files is fully removed
  ([Per-binding project quotas and labels](#per-binding-project-quotas-and-labels-development-builds)).

**Not yet shown on a real host.** These run only in unit tests with fakes
and need a disposable machine with root and real XFS and ext4 filesystems
with project quotas:

- `quotactl_fd` with `Q_XSETQLIM` and `Q_XGETQUOTA` on the pool root, on XFS
  and ext4, read back with the filesystem's quota tools (limits in 512-byte
  blocks, soft and inode limits cleared, a limit below usage refused);
- the project id and inheritance set on a binding directory, and new files
  inheriting the id;
- the filesystem UUID read by `FS_IOC_GETFSUUID`, by the XFS geometry and by
  the ext4 fsid, each compared with `blkid`;
- a label set and read back under enforcing SELinux, for adjacent and other
  category pairs;
- the unit sandbox: the pool drop-in, `UNSUPPORTED_HOST` (`mount`) without
  it, the `/proc/self/fd` reopen under `ProcSubset=pid`, and the system call
  filter allowing every call the role makes;
- a pool mounted after the helper started (refused with `pool_identity`
  until the next idle exit, then served);
- a pool remounted while the helper runs (the helper is restarted with the
  mount unit; after a manual remount it is served again after the next idle
  exit);
- one pool unmounted while other pools are in use (the other pools are
  still served, and the stopped pool's mount is not started again);
- a pool's mount unit restarted more than ten times in five minutes (the
  role is not wedged below the documented limit, and `reset-failed`
  recovers it above);
- the idle exit under socket activation: a request racing the exit is
  served by the next start, and the scope and vmm roles never exit;
- a FIFO and a hard link in a target's place, on the real pool, as the role.

**Agent side.** `internal/agent/storage/fshelper` has a labeler that asks
the helper to set a label and then checks it on the agent's own descriptor,
and the project quota calls of a binding directory. Each call names the
inode by pool, path and the device, inode and birth time read on the
agent's descriptor. The agent's storage does not use them yet.

The audit record of a filesystem request that reaches its verb names the target as `<pool>:<path>`.

### The VM scope (development builds)

Every VM monitor and every helper workload runs in one transient systemd
scope, `vrtg-vms.scope`, in the static slice `vrtg.slice`:

```
/sys/fs/cgroup/vrtg.slice/
└── vrtg-vms.scope/          delegated; cgroup.max.descendants bounded
    ├── anchor/              the anchor process
    ├── helpers/<op32>/      one leaf per helper operation (memory.max, pids.max)
    └── vms/<vm-uid>/        one leaf per VM (none yet)
```

**`ENSURE_SCOPE`** (role `scope`, one at a time):

1. If the unit is active and its directory present, the scope is read back
   and its layout repaired: a process of the anchor's uid in the scope root
   is moved into `anchor/` (any other process there is a conflict,
   `SCOPE_CONFLICT`, and nothing is moved); an empty `anchor/` gets a new
   anchor started directly into it; the controllers (`cpu memory pids`) are
   enabled; `helpers/` (`memory pids`) and `vms/` (`cpu memory pids`) are
   created, mode `0755` (an existing one of another mode is set to it: the
   helpers run with `UMask=0077`, and the agent reads its leaves'
   `cgroup.events` itself); and the descendant bounds are set: `helpers/`
   slots + 4, `vms/` 0 (no VM leaf can exist yet, whatever asks), the scope
   3 + slots + 4. Every cgroup a helper creates, a leaf included, is set to
   `0755` after it is made.
2. A scope is created only when it is missing on both signals: systemd has no
   such unit (or has it inactive) and the directory is absent. Any other
   combination is `SCOPE_UNKNOWN` (`unreadable`) or `SCOPE_CONFLICT`.
3. The agent's state mount and every configured pool must be mounted: the
   topmost mount at the configured path, a mount of a whole file system (the
   mount table's root field `/`, so not a bind mount of a subdirectory), not
   an automount point; the path is opened once, as a path descriptor
   (`O_PATH|O_DIRECTORY|O_NOFOLLOW`, which needs search permission only: the
   role holds no effective capability, and a registered pool's root is the
   agent's, mode `0711`), that descriptor must be on the mount's device and,
   by `statx`, the root of the mount the table names (its mount id), and the
   same inode carries the configured filesystem UUID, proved on the mounted
   file system itself (`internal/agent/hostsup/fsident`). Where the role may
   read the root (a pool not registered yet, the state mount), a descriptor
   reopened for reading, checked to be the same inode, takes the whole chain:
   `FS_IOC_GETFSUUID`, else on XFS the file system geometry's UUID, else on
   ext4 the `f_fsid` ext4 derives from its UUID (a 64-bit fold of it, see
   below). Where it may not (`EACCES`:
   a registered pool), the path descriptor alone can only take `fstatfs`, so
   an ext4 pool is proved by its `f_fsid` and **an XFS pool is refused**:
   its UUID is readable only by an ioctl, which needs a readable descriptor,
   and XFS derives its `f_fsid` from the device, not the UUID. Any other file
   system, or one these routes cannot read, is refused. The ext4 `f_fsid` is
   not the full UUID: ext4 folds the 128-bit UUID into a 64-bit value (the
   XOR of its two 64-bit halves, as two 32-bit words), and the check compares
   that fold of the configured UUID. Another file system with the same fold
   would pass; making one, and mounting it at the configured path, needs
   mount privilege, which this proof assumes an attacker does not have. A
   descriptor that can be read (the whole chain above) compares the full
   UUID. Never a userspace
   cache such as udev's database. Otherwise `UNSUPPORTED_HOST` (`mount`).
   Guard: `scope-mount-root-pinned`. A btrfs subvolume
   is refused too: its device number differs from the mount's. After a
   failed creation, the `scope` role answers the same failure again, without
   a new attempt, for 5 s, whatever the agent asks.
4. An anchor is started (below), still held by its lifeline.
5. The scope is started with the anchor, by pidfd where systemd takes one
   (`PIDFDs`), else by pid, and its start job awaited (10 s). A unit that
   already exists means another creator won: the scope is read again, never
   created twice.
6. Every mandatory property is read back, and the scope must hold exactly
   the anchor. Any failure closes the anchor's lifeline: the anchor exits,
   the scope empties and systemd collects it. Only an anchor that does not
   exit in time, alone in the scope root, is killed through the scope root's
   `cgroup.kill`; a scope root holding anything else is never killed.
7. The anchor moves to `anchor/`; the layout is completed; the anchor is told
   the scope is complete; the answer is the boot id and the scope's cgroup id
   (the directory's inode, unique within a boot).

`SCOPE_STATUS` does the reading of step 1 and changes nothing; it reports a
missing scope as `SCOPE_UNKNOWN` (`scope_missing`) and the layout's state as
`layout.anchor`, `layout.complete` and `layout.mount_order`.

**A pool added after the scope exists.** systemd cannot add an ordering to
a running scope through the methods the `scope` role may send, so an
existing scope's `After=` is compared with the base set only
(`remote-fs.target`, `systemd-sysext.service`). A configured mount unit the
scope is not ordered after (a pool added later) is reported as
`layout.mount_order` = `uncovered <mount units>` in the answer of both
`ENSURE_SCOPE` and `SCOPE_STATUS`, and logged once per change by the helper
and by the agent's watcher. It is neither a conflict nor an incomplete layout:
the scope keeps running, and at shutdown it may stop after that pool's mount.
Re-creating the scope (which stops every VM) adds the ordering; that stays
an operator action. A new scope is always ordered after every configured
mount.

**Scope properties.** Mandatory, each compared by its own rule when read
back:

| Property | Value | Rule |
|----------|-------|------|
| `Slice` | `vrtg.slice` | equal |
| `Delegate` | `yes` | equal |
| `DelegateControllers` | `cpu memory pids` | the set read back holds these |
| `OOMPolicy` | `continue` | equal |
| `RefuseManualStop` | `yes` | equal |
| `ManagedOOMPreference` | `omit` | equal |
| `CollectMode` | `inactive-or-failed` (a failed scope is collected too) | equal |
| `After` | `remote-fs.target`, `systemd-sysext.service`, the mount units of the state mount and the pools | the set read back holds these (systemd adds implicit ones) |
| `Before` | `vrtg-vm-shutdown.service` | the set read back holds it |
| `ControlGroup` | `/vrtg.slice/vrtg-vms.scope` | equal |
| `DevicePolicy` | `closed` | equal |
| `DeviceAllow` | `/dev/kvm`, `/dev/null`, `/dev/zero`, `/dev/full`, `/dev/random`, `/dev/urandom`, each `rw` | exactly these devices, each with exactly these rights |

The device policy holds for every process in the scope, VM monitors included: they may open the KVM device and the basic pseudo devices, and no other device node (no disk, no tun, no vhost), whatever the file modes say.
The anchor's `PIDs`/`PIDFDs` cannot be read back; the scope's `cgroup.procs`
is checked instead. A mandatory property that systemd refuses, or that does
not read back, is `UNSUPPORTED_HOST` (`scope_property`); an existing scope that
does not read back is `SCOPE_CONFLICT` (`scope_property`). Optional:
`WantsMountsFor` (systemd 256 and later) and `TimeoutStopUSec` (90 s). The
scope is ordered before the VM shutdown unit, so at shutdown it stops only
after that unit's graceful stop of the VMs has ended (up to its own 330 s):
the two waits add up, and what is left by then is a VM monitor that did not
stop gracefully and the anchor, so the scope's wait is kept short on
purpose (a test checks it against the shutdown unit). The
`scope` role probes each once per process in a throwaway
`vrtg-probe-<name>.scope` holding a throwaway anchor, deciding on the D-Bus
error name only (`InvalidArgs`, `PropertyReadOnly`, `UnknownProperty`: not
accepted); any other error leaves the probe undecided, fails the creation
with `UNSUPPORTED_HOST` (`probe`) and is not cached. Dropped optional
properties are listed in the answer.

**Mounts: `After=`, never `RequiresMountsFor=`.** `RequiresMountsFor=` adds
`Requires=` on each mount unit, which carries an explicit stop or restart of
a pool's mount unit to the scope and stops every VM of the host, whatever
pool it uses (`RefuseManualStop` does not cover it). `After=` alone does
nothing for a scope created at runtime, which is why the `scope` role checks
the mounts itself before it creates the scope.

**The anchor.** `vrtg-helper anchor`, started by the `scope` role as user
`virtrigaud-anchor` (sysusers id 566, the configuration's `anchorUID`) with no
capability, no supplementary group, no-new-privileges, an empty environment,
`/dev/null` for its streams and one more descriptor, fd 3, the read end of a
pipe: its lifeline. On the byte that says the scope is complete it closes the
lifeline and sleeps forever; on end of file (the helper gave up on the scope,
or died before finishing) it exits. No failed creation leaves an anchor
behind, and nobody needs the right to kill it. It refuses to run as root.
The `scope` role keeps `CAP_SETUID CAP_SETGID` permitted and raises them to
effective only while it starts an anchor.

**systemd.** Only the `scope` role talks to systemd, peer to peer over
`/run/systemd/private` (no message bus). It can send exactly
`org.freedesktop.systemd1.Manager.StartTransientUnit`, `.GetUnit`,
`.Subscribe` and `.Unsubscribe`, and `org.freedesktop.DBus.Properties.Get` and
`.GetAll`, and reads one signal, `JobRemoved`; there is no generic call, and a
test enumerates what the client can send. The D-Bus library is linked by that
client only: no agent build links it.

### Leaves, kills and the VMM scan (development builds)

The `vmm` role's leaf verbs name a leaf by kind and name only: a helper leaf
is `helpers/<op32>` (32 lower-case hex digits), a VM leaf `vms/<vm-uid>`
(`[0-9a-z-]{1,128}`). The anchor, the scope root and the parents cannot be
named, and each role writes only its own control files: `vmm`
`cgroup.kill`, `memory.max`, `pids.max` and `cpu.weight`; `scope`
`cgroup.procs`, `cgroup.subtree_control`, `cgroup.max.descendants` and
`cgroup.kill` (the scope root's, only when it holds the lone anchor and no
child cgroup). A process moved into `anchor/` during a repair is pinned by
a pidfd and must still be alive after the move. Every leaf verb carries
the scope generation the agent expects (the scope's cgroup id); the scope
directory is opened once per request, its inode compared with it
(`SCOPE_GENERATION` otherwise, and for a request that names none), and every
leaf is reached from that one descriptor.

- `CREATE_LEAF`: a helper leaf with `memory.max` and `pids.max` (the
  configured maxima by default; above them `OUT_OF_RANGE`), idempotent. At
  most `leaves.maxHelperLeaves` helper leaves (`OUT_OF_RANGE`, `leaf_count`,
  as is the kernel's descendant bound). A VM leaf exists only on a host whose
  configuration enables VM leaves (`NOT_YET`, `leaf_kind_vm` otherwise); see
  [VM leaves and VMMs](#vm-leaves-and-vmms-development-builds).
- `KILL_LEAF`, `KILL_HELPERS`: `cgroup.kill`, then a wait (change
  notification on `cgroup.events`, re-read at least every 100 ms) until the
  leaf is unpopulated, at most the requested wait (10 s by default, 60 s at
  most; `TIMEOUT` past it). An absent leaf is already dead. `KILL_HELPERS`
  without an operation id kills all of `helpers/` at once.
- `REMOVE_LEAF`: an empty leaf is removed; a populated one is `LEAF_BUSY`;
  an absent one is already removed.
- `SCAN_VMM`: corroboration only. It reads `stat`, `status` and `cgroup` of
  every process (never `exe` or `fd`), skips kernel threads, and reports a
  process outside its leaf when its uid is in the VM or slot range, or when
  it runs as root under a workload's command name; never another uid by its
  command name alone (any process can set its name). A second list, `vmms`,
  holds every other process inside a VM leaf (its pid, start time, uid and
  cgroup), for an agent to adopt a VMM it lost track of. The two lists have
  bounds of their own: at most 256 entries of processes outside their
  leaves (`overflow` beyond), and at most 128 VMMs within half a response
  (`vmms_overflow` beyond); a full list never stops the walk. 2 s
  (`unknown` beyond, or on any unreadable process), and callers within one
  second share one walk. A VMM start drops the shared walk when its process
  enters the leaf and again once the start's outcome is final (the VMM
  recorded running after its readiness, or killed): until its readiness the
  process in the leaf is the launcher (root, then not yet the VMM), and no
  scan asked after the `SPAWN` answer answers from a walk made before it
  (guard `vmm-vm-scan-fresh-after-start`). A process that exits while it is read (its
  directory gone, or a read answering `ESRCH`) is skipped, in this walk and
  in the helper's other walks of `/proc` (the uids VM processes run as,
  read before a VM leaf's uid is bound, and the slot uids in use). `SCAN_VMM` with `vm` set asks about that VM leaf
  alone: `vmms` holds only the processes in that leaf (at most 8) and its
  start in flight, there are no other entries, and no other VM can make the
  answer overflow, however many VMs the host runs; `vmms_overflow` then
  means that this leaf held more than 8 processes, the walk saw processes
  in more VM leaves than `vmLeaves.maxVMLeaves`, or the walk is incomplete.
  The agent's `Find` uses this form. (A per-VM answer is used rather than
  capping `maxVMLeaves` at the host-wide list's 128 entries: VM names of up
  to 128 characters fit only about 30 entries in the list's half of a
  response, so a cap would not keep a VM's VMM from being crowded out.)

### Workload slots, SPAWN and WAIT (development builds)

The `vmm` role starts a workload (the development-only `selftest` profile
and the `qemu-img-info` and `qemu-img-convert` profiles) through the
[workload launcher](#the-workload-launcher-development-builds), in its
operation's helper leaf, under a uid that no other live workload has. (A
VM's VMM runs in its VM leaf instead, as its VM uid: see
[VM leaves and VMMs](#vm-leaves-and-vmms-development-builds).)

**Slots.** `RESERVE_SLOT` (the operation in the request's `op_id`) reserves a
slot uid from `slotUIDs` for that operation and answers its uid, a
reservation id and when it expires. Asking again for the same operation
returns the same reservation. At most `min(slots, slotUIDs.count)`
reservations live at once (`BUSY`, `slots_full` beyond); none is configured
is `OUT_OF_RANGE`. A uid that a process in a helper leaf still runs as (a
workload left by an earlier helper process) is never handed out; among the
free uids, the one released longest ago is handed out first. A
reservation expires after 10 minutes without a `SPAWN`, and is released by
`KILL_HELPERS` or `REMOVE_LEAF` of its operation (after the kill or removal
succeeded and the workload was reaped). Before a released uid can be
reserved again, the unit's private `/tmp` and `/dev/shm` are swept of every
file it owns (walked from directory descriptors, never following a symbolic
link or crossing into another file system, bounded in depth and entries,
without holding up the other slot requests); a uid whose sweep failed stays
out of use until a later sweep succeeds.

**Releasing a slot does not prove the slot uid's access entries are gone
from the agent's files.** The helper never writes on the agent's files: the
agent must strip every slot-uid ACL entry from a file before it publishes
it or hands it to another workload; the
[helper workload runner](#the-helper-workload-runner-development-builds)
does.

**KILL_HELPERS and REMOVE_LEAF are serialised with SPAWN.** They take the
helper leaf's lock (`KILL_HELPERS` without an operation id blocks every
start for its duration): a start in flight finishes first and is then
killed, and a successful kill or removal marks the operation's reservation
killed, so no `SPAWN` of it starts a workload afterwards (`NO_RESERVATION`),
even one that claimed the reservation before the kill (checked again under
the leaf's lock right before the start, with the request's deadline). An
operation whose helpers were killed needs a new operation id to spawn again:
`RESERVE_SLOT` of the same id returns the killed reservation until its
workload is reaped and the slot released (or, with no workload, until it
expires), and every `SPAWN` of it is refused.

**SPAWN**, in order:

1. The request: a helper leaf named by the operation id (`VM` kind is
   `NOT_YET`), a profile compiled into this build (a later one is `NOT_YET`,
   `profile`), all of its typed parameters (a decimal in its range, an enum
   value by index), no resource limit of its own (the profile fixes them),
   leaf limits within the configured maxima, and exactly the profile's
   descriptors plus standard output and error (`BAD_REQUEST`, `fd_map`).
2. The helper's own binary is still the file on disk it was started from
   (below).
3. The operation's reservation, by id, unused (`NO_RESERVATION`). A SPAWN
   refused before anything started leaves it usable; once a process ran
   under the slot it is used.
4. The descriptors: standard output and error are write-only pipes; each
   profile descriptor has the type and access mode of the profile's map (for
   a converter the source read-only and the output read-write); every
   regular file is on a configured pool's device (`TARGET_MISMATCH`,
   `target`; a pool counts only while its path is the root of a mount
   showing its file system's root, the filesystem role's check) and its
   access ACL holds exactly one named-user entry, for the reserved slot uid,
   no named-group entry, nothing for the owning group or others, and slot
   and mask permissions within the descriptor's access mode (read for the
   source, read and write for the output) (`TARGET_MISMATCH`, `slot_acl`). A
   file of mode `0644` with a slot entry is refused. The helper reads the
   ACL from the descriptor and never writes on the agent's descriptors: the
   agent grants and later removes that entry.
5. The launcher (`/usr/lib/virtrigaud/vrtg-launcher`): opened without
   following a symbolic link, regular, owned by root and not group- or
   other-writable, no set-id bit, every directory above it root's and
   writable by root only, and its SHA-256 equal to the digest the helper's
   build pins (`LAUNCHER_UNVERIFIED`, `launcher_digest`). The child executes
   that same descriptor.
6. Under the leaf's lock: the leaf is created (or re-limited) and must hold
   no process (`LEAF_BUSY`); the launcher starts (no environment, `/` as
   its directory) with `/dev/null`, the pipes, the report pipe, itself, the
   gate and the profile's descriptors, as `--profile --version --uid --gid
   --p-<slot>=` (uid and gid the slot's). **The gate.** The launcher starts
   with a plain clone in the helper's own cgroup: the unit's
   `RestrictNamespaces=yes` makes systemd answer `ENOSYS` to every `clone3`
   (it cannot inspect `clone3`'s flags), so a start straight into the leaf
   (`CLONE_INTO_CGROUP`) is not available. The launcher's first action,
   before anything else, is to read one byte from its gate (fd 5, the read
   end of a pipe); on end of file it exits 126 having done nothing. The
   helper moves the process into the leaf (`cgroup.procs`, which the `vmm`
   role may now write), verifies it there (its `/proc/<pid>/cgroup` is the
   leaf's, read while the unreaped child is pinned by its pidfd, and the
   leaf holds only that pid), and only then writes the gate's byte. A move
   that fails is `SPAWN_FAILED` (`exec`), another cgroup in `/proc` is
   `READINESS_FAILED`, another process in the leaf `LEAF_BUSY`; the launcher
   is then killed (through its pidfd: it still runs as root at its gate)
   and reaped, its gate never opened. So nothing of the launcher runs
   outside its leaf; it is no longer born there. For a VMM the start in
   flight stays listed by `SCAN_VMM` (pid 0) until the admission is done.
   Guards: `spawn-gate-verified-first`, `spawn-refused-killed`, and in the
   launcher the mutation `gate-late`.
7. The launcher's report, until its pipe's end (at most 10 s): exactly one
   ready record, for this profile, slot and descriptor count, from a
   shipped (not test) build, naming the profile's compiled filter and,
   for a profile that requires Landlock, an enforced ABI of at least 3
   (`READINESS_FAILED` otherwise; an error record or no record is
   `SPAWN_FAILED`, `exec`).
8. The report alone means only that the exec was attempted. The helper has
   not reaped the child, so its pid is still its own: an exit with status 127
   (through the pidfd, without reaping) is `SPAWN_FAILED`; a running child is
   sampled from `/proc`: for every thread its uid and gid (all four), no
   supplementary group, all five capability sets empty, `NoNewPrivs` 1,
   `Seccomp` 2 and at least the helper's own filter count plus one; its
   cgroup the leaf; and `/proc/<pid>/limits` equal to the profile's limits
   (soft and hard). Any mismatch kills the child and the leaf
   (`READINESS_FAILED`). A helper workload that already exited with another
   status is started, marked not sampled.
9. The answer: pid, start time, slot uid, the reported filter digest and id,
   the Landlock ABI enforced, whether the running workload was sampled, and
   the pidfd (`SCM_RIGHTS`), for every profile. The helper reaps the
   workload (through its pidfd and the runtime's poller, so a running
   workload holds no helper thread) and keeps its exit status.

**WAIT** (the operation in `op_id`, a timeout of at most 30 s) answers the
workload's exit status (exit code, or the signal that ended it) as soon as
it exited, or "running" at its timeout. The status is kept until
`KILL_HELPERS` or `REMOVE_LEAF` releases the slot: a second `WAIT` answers it
again, so an answer lost on its way to the agent loses nothing.

**Restart on a change of binary.** Before every `SPAWN` the `vmm` role
checks that the file its executable path names is still the one it runs,
and it verifies the launcher against the pinned digest. If either **changed
since it verified** (a new image or system extension), it refuses that
`SPAWN` (`LAUNCHER_UNVERIFIED`, `helper_changed` or `launcher_digest`),
stops handing out slots and starting workloads (`BUSY`, `draining`), keeps
answering `WAIT` and the kills until no workload runs and every exit status
was collected (at most 2 minutes), and exits with status 3. The unit
restarts it on that status (`Restart=always`; only status 2, a
configuration error, is not restarted) and the listening socket, which
systemd holds, queues the agent's requests meanwhile.

Only a change restarts the helper. A launcher that does not verify when the
helper starts (no digest pinned, not installed, another digest) and a
helper that cannot identify its own executable at start refuse every `SPAWN`
(`LAUNCHER_UNVERIFIED`, `launcher_digest` or `helper_identity`) and keep
serving every other verb; a launcher installed later that verifies is used
from then on. This matters because every restart counts towards the unit's
start limit (10 starts in 300 s): a helper that restarted on a condition a
restart cannot fix would hit it, and systemd would then stop starting the
`vmm` role, taking `KILL_LEAF` and `KILL_HELPERS` (the fence) down with it.
If the replaced binary still does not match the launcher, the new process
finds the launcher unverified at its start and stays up, refusing `SPAWN`.

**After the drain's 2 minutes** the helper exits even if a workload still
runs or its status was not collected: that status is lost (after the
restart `WAIT` answers `NO_RESERVATION`), the workload's uid stays out of use
while its process lives in its leaf, and the agent relies on its own copy
of the pidfd and on `KILL_HELPERS` of the operation.

**The launcher digest.** `make build-helper` (`hack/helper-nocgo.sh build`)
embeds the SHA-256 of `bin/vrtg-launcher` (or of `VRTG_LAUNCHER`) in the
helper; build the launcher first (`make build-launcher`). A helper built
without it answers every `SPAWN` `LAUNCHER_UNVERIFIED`. `IDENTIFY` of the
`vmm` role reports the pinned digest. The unit's system call filter also
allows what the launcher needs before it installs its own (`close_range`,
`execveat`, `seccomp` and the Landlock calls).

The agent's client (`internal/agent/hostsup/client`) offers `ReserveSlot`,
`Spawn` (the request's descriptors go with it and the answer's pidfd is the
caller's, after the client checked that it is a pidfd of the process the
answer names) and `Wait`. The
[helper workload runner](#the-helper-workload-runner-development-builds)
calls them; the agent daemon runs the runner, for the image cache's qcow2
conversions, with `--dev-host-helper=storage`.

### Runtime file check (development builds)

`CHECK_RUNTIME` lets the agent learn whether the files its VMs run from are
installed as the launcher wants them, and which files they are. The agent
cannot read them itself: the programs are mode `0711`, so that a process
running one can be neither read nor dumped by its own uid, and only root can
read them. With `--dev-host-helper=identify` or `storage`, a development agent
sends the verb in every collection of its
[host inventory](#what-is-collected), and for nothing else.

The request has no arguments. The helper reads only paths compiled into it (the
launcher's, and those of the launcher's
[profile table](#the-workload-launcher-development-builds)), and answers this
fixed list, in this order:

| File | Mode | Size bound |
|------|------|------------|
| the launcher | no set-id bit, not writable by its group or others (as `SPAWN` requires) | 16 MiB |
| Cloud Hypervisor | exactly `0711` | 64 MiB |
| its firmware | `0644` or `0444` | 64 MiB |
| `qemu-img` | exactly `0711` | 64 MiB |

Each file has one outcome:

- `ABSENT`: the file, or a directory above it, does not exist.
- `REFUSED`, with the first failed check: `DIRECTORY` (a component above the
  file is not a directory, or not root's, or writable by its group or others),
  `SYMLINK` (the file or a component above it), `NOT_REGULAR`, `OWNER` (not
  root), `MODE`, `TOO_LARGE`, `CHANGED` (its size or timestamps changed while
  it was read) or `UNREADABLE`. For the launcher also `LAUNCHER_DIGEST` (not the
  pinned one, or none is pinned), `HELPER_CHANGED` (the helper's own binary
  changed on disk) and `HELPER_IDENTITY` (the helper could not identify its
  binary at start): the helper then refuses `SPAWN` too.
- `OK`, with the file's SHA-256. Only the launcher's digest is compared with a
  pin here. For the other files the answer says what is installed, not that it
  is the right build: whoever asks must compare the digest, and the launcher
  compares it with its own pin before every start.

The answer describes the files at the time of the check, not later. `CHANGED` is
best effort: a write within the same tick of the file system's clock as the
change before it, a write through a mapping that was made writable earlier, and
a directory above the file that is replaced after the file was opened can all be
missed. Only root, or a process with a capability that gives it the same access,
can make such changes, and the launcher's own check before every start does not
depend on this answer.

The answer holds no path and no error text; the helper's journal does, and the
audit record of the request lists every file's outcome. The path is walked one
directory at a time on descriptors, without following a symbolic link. Only a
regular file is ever opened, so a FIFO or a device in its place cannot block
the helper, and the opened descriptor is the one that is checked and hashed. The
launcher goes through the same check of its pin, status and digest as in
`SPAWN`.

The verb changes nothing: it starts no workload and no drain. It takes none of
the locks of `SPAWN`, `WAIT` and the kills. One check runs at a time, and
another is answered `BUSY` (`check_running`) at once, so checks never hold more
than one connection while they read, or more than one of the helper's two
processors. Reading ends when the request's time is over or the agent hangs up
(`TIMEOUT`, `deadline`), and when the helper starts to drain or is stopped
(`BUSY`, `draining`), so that a check does not hold up its restart; there is
never a partial result. A check asked of a draining helper is refused the same
way.

The client's `CheckRuntime` refuses an answer that is not exactly this list. A
helper older than the verb cannot decode the request; the client then returns
`ErrNotSupported`, which says nothing about the files. An older agent never sends
the verb, and the answer to `IDENTIFY` did not change.

### The scope watcher and the real fence (development builds)

The agent watches the scope (`internal/agent/hostsup/scopewatch`): every pass
compares the scope directory (read-only, cgroup v2 checked, its inode) with
the `scope` role's `SCOPE_STATUS`:

| Directory | `SCOPE_STATUS` | Verdict | Action |
|-----------|----------------|---------|--------|
| present, inode X | the same scope X, this boot | verified (replaced when X is a new generation of this boot) | a generation the journal lacks is recorded; an incomplete layout is repaired through `ENSURE_SCOPE` |
| absent (the slice readable) | unit missing | missing | `ENSURE_SCOPE`, retried after 5 s doubling to 60 s |
| present / absent | unit missing / scope present | conflict | nothing; logged |
| present, inode X (the scope last confirmed, this boot) | unreadable, timed out, busy, or no answer | verified, held | nothing; logged once when it starts and once when the scope is read back again |
| unreadable, or any other answer | | unreadable | nothing |

**A slow read-back is held, not unverified.** `SCOPE_STATUS` asks systemd
over its private D-Bus socket, and a busy systemd (a host whose units and
mounts churn, as under a Kubernetes node agent) can answer its first call
on a new connection after the role's 4-second deadline. Such a pass keeps
the scope the helper last confirmed (`State.Held`), but only while the
directory is present with that confirmation's inode, in the same boot, and
the confirmation is at most `ReadbackGrace` old (default 30 s, at most a
minute). A missing or conflicting answer, a refusal that is not transient,
another inode or another boot is decided at once, and a missing or
conflicting verdict also ends what a later slow read-back could hold.

The real fence (`vmmfence.Scope`) answers only while the watcher has
verified the scope within two passes, and only for the directory of that
generation: a VM is absent when its leaf is absent under a readable `vms/`
or unpopulated; a kill is the `vmm` role's, after which the agent reads the
leaf again itself; the scope is quiet (for pool adoption) only while both
`vms/` and `helpers/` are unpopulated. A scope that is not verified when
the fence is asked is waited for, up to 10 seconds (two passes) and within
the caller's deadline, so an operation step that coincides with a slow pass
goes on once the scope is verified again rather than ending unknown. Any
error, or a scope still unverified after the wait, is unknown, never absent. A helper workload
runner (`internal/agent/storage/helper`) can be built only next to the real
fence (`helper.New` takes `*vmmfence.Scope`): the default fence's helper kill
succeeds without doing anything, which is true only while no runner exists.
The fence also gives the runner the verified scope generation its spawn and
leaf verbs take. With `--dev-host-helper=storage` the agent daemon runs the
watcher and builds the real fence for the image cache's converter (and its
recovery kills); the bindings keep the development fence.

**Before the agent runs the scope.** The wiring of the watcher and the
real fence into the agent daemon is a later change. It must:

- identify every helper role (protocol version, role, configuration
  digest) before the watcher's first pass, and refuse to start otherwise;
- ask for the scope even when `vrtg.slice` does not exist yet: the watcher
  alone reads a missing slice as unreadable and never asks the helper that
  would realise it;
- keep opening the store with the scope schema's options for as long as the
  store holds a scope record, even once the helpers are no longer
  configured: otherwise the agent refuses its own store;
- refuse to place a VM disk or start a VM on a pool the scope is not ordered
  after (`layout.mount_order` uncovered), rather than only logging it;
- raise the room for VM leaves (both the scope's and `vms/`'s descendant
  bounds, which are 0 for VM leaves now) in the same change that lets VM
  leaves be created; a test fails if one changes without the other;
- treat a repaired scope whose cgroup id changed as a new generation (the
  watcher already re-reads the directory after a repair).

**Scope generation record and rollback.** The watcher records each
generation it verifies in the agent's store (bucket `hs_scope`, schema 5):
boot id, cgroup id, when, the dropped optional properties and the helper's
version; it keeps the latest and at most 8 of the current boot. Opening a
store with the schema does not raise its `min_reader_version`; the
transaction that writes the first record raises it to 5. So an agent that
never ran with the helpers can still be rolled back. **Once a scope record
exists, rolling the agent back to a build without schema 5 needs a fresh
store**: the older agent refuses the store ("needs a newer agent"), and a
fresh store is used only on a host that runs no VM (see
[Store size](#store-size) for the procedure).

### The workload launcher (development builds)

`vrtg-launcher` (`cmd/vrtg-launcher`) is the small program a host helper
will start, as root, in a fresh leaf of the VM scope, to run a workload such
as an image converter. It is written in C, statically linked against musl,
single-threaded, and takes no input beyond its argv and the descriptors it
inherits; everything about a workload is compiled in. The `vmm` role's
`SPAWN` starts it (see
[Workload slots, SPAWN and WAIT](#workload-slots-spawn-and-wait-development-builds)).

**Incoming descriptors.** 0 `/dev/null`, 1 stdout, 2 stderr, 3 the report
pipe (write end), 4 the launcher's own image, then the profile's `n`
descriptors at 5 to 4+n. Nothing else may be open.

**Arguments.** `--profile=<name> --version=<n> --uid=<n> --gid=<n>` and one
`--p-<slot>=<value>` per typed parameter of the profile. Every token is
`--key=value`; an unknown key, a duplicate, a missing key, more than 32
arguments or an argument of 256 bytes or more is refused. A decimal
parameter is canonical (digits only, no leading zero, no sign) and within the
profile's range; an enum parameter matches one of its values exactly. The
workload's argv is built from the profile's template, never from the input.

**Steps.** In this order; a failing step writes an error record (the step and
its errno) to the report pipe and exits 127:

| # | Step |
|---|------|
| 0 | argv shape; root ids, no securebits, permitted and bounding sets exactly `SETUID`, `SETGID`, `SETPCAP`, no inheritable or ambient capability; the incoming layout above (probed up to the hard `RLIMIT_NOFILE`, at most 1,048,576), each profile descriptor of its declared type and access mode |
| 1 | the profile, by name and version, from the compiled table |
| 2 | the typed parameters, the uid and gid (neither 0 nor -1), the workload's argv |
| 3 | the workload: its compiled path walked one directory at a time without following a symlink, every directory root-owned and not group- or other-writable; the file regular, owned by root, mode exactly `0711`, its SHA-256 in the profile's set; then each asset of the profile the same way, mode `0644` or `0444` |
| 4 | every signal unblocked and at its default disposition, no parent-death signal, a new session |
| 5 | descriptors renumbered: the report pipe to 100 and the workload to 101 (both close-on-exec), 3, 4 and the workload's first number closed, the profile descriptors moved down to 3 to 2+n in ascending order, the assets to 3+n onwards, and every descriptor above them marked close-on-exec |
| 6 | the profile's rlimits, soft = hard |
| 7–10 | no supplementary groups (or the one `--sgid` of a profile that names the kvm group), the gid, the bounding set emptied and the ambient set cleared, the uid |
| 11 | every capability set empty |
| 12 | no new privileges |
| 13 | Landlock (below) |
| 14 | the ready record |
| 15 | the profile's seccomp program |
| 16 | the outgoing layout: 0 to 2+n+a open and inherited (n descriptors, a assets), 100 and 101 open and close-on-exec, everything else close-on-exec |
| 17 | `execveat` of descriptor 101 (the file hashed in step 3); if it fails, an error record for step 17 and exit 127 |

**Report.** Fixed 128-byte little-endian records (`cmd/vrtg-launcher/report.h`,
decoded by `internal/agent/launcher/report`): magic, format, kind (ready or
error), step, errno, launcher version, profile id and version, the filter's
SHA-256, the Landlock ABI enforced (0 for none), the target uid and gid, the
rlimits applied, the host's last capability number, the number of profile
descriptors, the supplementary group (if any) and the number of assets. One ready record and then the pipe's end means only that the
exec was attempted and no error was reported: the pipe is close-on-exec, so
a successful exec closes it, but a launcher that died after the ready record
looks the same. A ready record followed by an error record for step 17 means
the exec failed; an error record alone names the failing step. The filter
digest in the ready record is the filter the launcher was compiled to load,
not one read back from the kernel. When the helper starts the launcher, it
must corroborate the outcome with the process's own state (a pidfd of the
child it has not reaped, the child's exit status, a sample of its
credentials and filter count) before it treats the workload as running,
which `SPAWN` does.

**Seccomp.** Each profile's allow-list is compiled into a classic BPF program
(`internal/agent/launcher/seccomp`, with `golang.org/x/net/bpf` as the
assembler). Every program kills a call from another architecture or with the
x32 bit set; fails `clone3` and `openat2` with `ENOSYS` (so the C library
falls back to `clone` and `openat`, whose flags the filter can read); allows
`clone` only with `CLONE_THREAD` and with no `CLONE_NEW*` flag and no
`CLONE_PIDFD`; fails with `EPERM` sockets, tracing and
cross-process access, `execve`, namespaces and mounts, BPF, keys, io_uring,
further filters, `personality`, `prctl` other than `PR_SET_NAME`, System V
and POSIX IPC objects (`shmget`, `semget`, `msgget`, `mq_open`), every call
that creates, links, renames or removes a file, and `open`/`openat` with
`O_CREAT`, `O_TMPFILE`, `O_TRUNC` or `O_PATH`; allows `write` on the report descriptor (so a
failed exec can still be reported) beyond the profile's own descriptors; and
fails anything unlisted with `ENOSYS`. Arguments the kernel truncates to 32
bits (ioctl requests, clone and open flags) are compared on their low word
only; other arguments on both words. A program uses only what the kernel's
seccomp checker accepts (a validator refuses anything else), and a jump
longer than 255 instructions is chained through an unconditional jump.
`execveat` is allowed only on descriptor 101 with `AT_EMPTY_PATH` (the
launcher's own exec); `execve` fails. The filter cannot read a path, and the
kernel ignores the descriptor when the path is absolute, so this rule
narrows exec but does not control it on its own: what the workload can
execute is bounded by Landlock's execute right (granted on the workload file
only) together with this rule and no-new-privileges.

**Landlock.** When the host has it, the launcher handles every filesystem
right its Landlock ABI knows, adds TCP bind and connect with no rule on ABI 4
and later (no network), and abstract Unix socket and signal scoping on ABI 6
and later. Rules are keyed on the profile's descriptors (for example read on
a source, read, write and truncate on an output) and on the workload file
(execute, plus read: the kernel opens an exec target for reading too).
Every profile requires Landlock, so the launcher refuses at step 13 on a host
without it; only a development or test-only profile may opt out, and it
must say why (the `selftest` profile does, so that it can report the ABI it
got on such a host). The ABI enforced is in the ready record, and the
helper refuses a profile that requires Landlock under an ABI below 3: ABI 3
is the first that governs truncation, so below it a workload could truncate
any file it may open for writing. Landlock does
not mediate executing an anonymous memory file (`memfd_create` and then an
exec of its descriptor), so no profile may allow `memfd_create` without an explicit, reviewed
justification; the generator refuses it without one.

**Profiles.** Profiles are Go values (`internal/agent/launcher/profile`):
name, version, workload path and digest set, uid source, descriptors with
their types, access modes and Landlock rights, typed parameters, argv
template, environment, rlimits, and the allow-list. `make
generate-launcher-profiles` (not part of `make generate`) compiles them into
`cmd/vrtg-launcher/profiles_gen.h`, the selftest program's probe table, and
golden files (`internal/agent/launcher/golden`) holding each program, its
SHA-256, its filter id (`<profile>/<version>/x86_64/<first 16 hex digits>`)
and the golden table of calls. The generator refuses a profile that grants a
capability, has an empty allow-list, lists a syscall twice, allows `execve`,
lists `execveat` or a denied call, allows `memfd_create` without a
justification, does not require Landlock (outside the development opt-out),
or has more argv elements (32), typed parameters (16) or table entries than
the launcher holds, and it refuses a golden call whose expected verdict
disagrees with the policy. `make verify-launcher-profiles` and a unit test
fail when a generated file is not current. The profiles are the
development-only `selftest`, the qemu-img profiles
([below](#the-static-qemu-img-and-its-profiles-development-builds)) and the
`cloud-hypervisor` profile
([below](#the-cloud-hypervisor-profile-development-builds)); the
unprivileged test build adds test-only profiles (descriptor plans for 0, 1
and 3 descriptors, a workload whose exec fails, copies of the qemu-img
profiles for running them as the developer's own uid, and a copy of the
cloud-hypervisor profile that never runs a VMM).

A workload's digest set is either pinned in the profile or supplied by the
build (the selftest program, built with the launcher, and the static
qemu-img). The selftest digest is required; a launcher built without the
static qemu-img compiles the qemu-img profiles with an empty digest set, so
its step 3 refuses every file for them (`EBADMSG`).

**Selftest program.** `vrtg-launcher-selftest` (development artefacts only,
never in a release) reports on stdout its argv, ids, capability sets,
`NoNewPrivs` and `Seccomp_filters`, its own descriptor table, signal
dispositions and mask, session, rlimits, a Landlock-denied open, and (in
mode `all`) the result of every call of the golden table.

**Building.** There is no musl package requirement:

```bash
make launcher-toolchain   # musl 1.2.6 from musl.libc.org or a mirror, SHA-256 pinned, built into bin/musl-1.2.6
make build-launcher       # bin/vrtg-launcher and bin/vrtg-launcher-selftest
make verify-launcher      # both static, no test build or mutation in the launcher, a second build
                          # from a copy of the sources elsewhere is byte-identical
```

Both are static PIEs built with `-fstack-protector-strong -D_FORTIFY_SOURCE=3
-Wl,-z,relro,-z,now`, no build id, no debug information and source paths
mapped, so the output depends only on the sources and the toolchain. (musl
has no fortified headers, so `_FORTIFY_SOURCE` adds nothing there; it is kept
so a fortifying C library would apply it.) No release workflow, Dockerfile or
goreleaser configuration builds or ships either program, and a test enforces
it.

**Testing without root.** `make test-launcher` builds an unprivileged test
build of the launcher, which skips only what needs root (the root credential
check, the ownership checks of step 3, steps 7 to 10 apart from the ambient
clear) and runs workloads from a test directory compiled into it; it refuses
to run as root, and the shipped build cannot produce it (the source refuses
the test macro and every mutation macro in a shipped build, a unit test
fails when a mutation macro has no such refusal, and `make verify-launcher`
compiles the shipped build once with each of them, expecting each compile to
fail, and checks the shipped binary carries no test-build marker). It then runs a C unit test of
the credential and descriptor checks on fixtures and the Go tests in
`internal/agent/launcher/ktest` (a development build): descriptor plans for
0 to 3 descriptors observed by the selftest program, signals and session,
Landlock, credentials and rlimits, every golden call against the real kernel,
step 0 refusals (an extra or missing descriptor, a wrong type or access
mode), workload verification, an exec failure, and the argument grammar,
with a fuzz target (`FuzzLauncherArgv`) over arbitrary argv. The same golden
programs also run in `golang.org/x/net/bpf`'s VM in `make test` (wrong
architecture, the x32 bit, ioctl requests with high-word padding, `clone`
without `CLONE_THREAD`), and on random calls against the policy's reference
meaning. `make launcher-mutation` rebuilds the test build once per launcher
check with that check switched off and expects a test to fail each time; the
signal, descriptor and Landlock steps and the write-only-on-the-report-pipe
rule must be caught by the selftest program's own observation.

### The static qemu-img and its profiles (development builds)

The first workloads are qemu-img's `info` and `convert`, for qcow2 images.
They run a **statically linked** qemu-img, so the launcher's digest pin
covers all the code that runs: a dynamically linked program would have the
kernel map its interpreter by path, and the interpreter open its libraries
by path, outside the pin. A relocatable bundle (a dynamic qemu-img with its
libraries and loader) is never built.

**The artefact.** `hack/qemu-img-static.sh` downloads pinned sources (QEMU
10.1.0, GLib 2.82.5, PCRE2 10.44, libffi 3.4.6, zlib 1.3.1, the musl-ready
kernel headers 4.19.88-2, and the build tools ninja 1.12.1 and meson 1.5.2),
checks each tarball against its SHA-256 before unpacking it, builds the tools
with the host compilers (`python3` and `g++` are needed) and everything else
with the launcher's musl toolchain, fully static (a static PIE, so its
code loads at a random address), and installs
`bin/qemu-img/10.1.0/qemu-img` mode `0711` with its host-components manifest
`bin/qemu-img/10.1.0/qemu-img.json` (component `qemu-img`, source
`virtrigaud-build`, the binary's digest). Nothing is installed on the host and nothing outside the
repository is written. The artefact check
(`internal/agent/launcher/artefact`, run by the script) refuses anything but
a static x86-64 PIE (an interpreter or a `NEEDED` entry is a dynamic ELF; a
static executable that is not position-independent is refused too), a mode
other than `0711`, or a digest unlike the manifest's; the check itself must
refuse a dynamic ELF and a static non-PIE ELF, or the build fails. The script
also refuses a binary that contains the path of the build directory or of the
checkout.

Each build stage is skipped when its stamp is current; a stamp is a digest of
the pins, the toolchain and build paths, the stage's code and the previous
stamp, and does not re-hash the stage's outputs (remove `bin/qemu-img-build`
to rebuild from scratch). The sources are pinned, the host tools are not
(`g++`, `python3`, `make`, `ar`, `pkg-config` and so on), so two hosts with
different tools may produce different binaries; CI builds from scratch. Two
builds from scratch of the same commit on the same host, in directories with
paths of different length, were byte-identical. That was a comparison by
hand: CI checks that no build path is in the binary, but does not build it
twice.

```bash
make build-qemu-img    # bin/qemu-img/10.1.0/qemu-img and qemu-img.json
make verify-qemu-img   # build, artefact check, the check refuses a dynamic and a
                       # non-PIE ELF, the path check refuses a build path, and a
                       # scratch conversion as the current user
```

A host installs it at `/usr/lib/virtrigaud/runtimes/qemu-img/10.1.0/qemu-img`,
root-owned, mode `0711` (the launcher refuses any other mode; `0711` also
makes the kernel mark the workload non-dumpable at exec, which closes its
`/proc/<pid>/fd` and `mem` even to the same uid), with the manifest in the
read-only manifest directory. When the artefact is present, the launcher
builds (`make build-launcher`, `make verify-launcher`, `make test-launcher`)
check it and compile into the qemu-img profiles the digest the check
printed (the manifest's, which the check found equal to the file's), not a
second hash of the file; the test build's copy must be that file. No release
workflow, Dockerfile, goreleaser configuration or release Makefile target
builds or ships it, and a test enforces it. The static build links GLib
(LGPL) into a GPL program: distributing it outside development needs a
licence review first.

**The profiles.** Both run as the operation's slot uid, with no group, no
capability, no environment, Landlock required, and the image format fixed
by the image options (never probed):

| Profile | Descriptors | Arguments |
|---------|-------------|-----------|
| `qemu-img-info` (id 2) | 3 the source, `O_RDONLY`, Landlock read | `info --output=json --image-opts file.driver=file,file.filename=/proc/self/fd/3,file.locking=off,driver=<format>` |
| `qemu-img-convert` (id 3) | 3 the source, `O_RDONLY`, Landlock read; 4 the output, `O_RDWR`, Landlock read and write (no truncate) | `convert -S 4k -n --image-opts file.driver=file,file.filename=/proc/self/fd/3,file.locking=off,backing=,driver=<format> --target-image-opts driver=raw,file.driver=file,file.filename=/proc/self/fd/4,file.locking=off` |

The typed parameters are `format` (`qcow2` only) and, for convert, `size`:
the output's size cap, which is its `RLIMIT_FSIZE` (info's is 0: it writes
no file). The output is pre-sized by the agent (`-n`: qemu-img creates
nothing). Other limits: CPU 3600 s, `RLIMIT_NOFILE` 32, `RLIMIT_NPROC` 64
(the slot uid runs nothing else), address space 2 GiB, no core dump, no
locked memory. qemu-img reopens the passed files through `/proc/self/fd/N`;
the Landlock rules keyed on the descriptors grant that reopen and nothing
else, and the slot uid's ACL entry (below) satisfies its permission check.
Locking is off because the agent owns the files' exclusivity. The convert
source options disable the backing chain (`backing=`, an empty reference:
qemu 10.1 accepts it with a deprecation warning on stderr, and a qemu that
no longer accepts it refuses the option, so it fails closed); `info` opens no
backing file and refuses that option. An external data file cannot be
disabled by an option (qemu refuses the option on an image without one): the
runner refuses such a source, and Landlock refuses the open.

**The allow-list** comes from a syscall trace of the static build running
info and convert on passed descriptors. On top of every filter's rules
(file creation, `O_CREAT`, `O_TMPFILE`, `O_TRUNC` and `O_PATH` denied with `EPERM`, `openat2`
failing with `ENOSYS`, and so on): `mmap` and `mprotect` never with
`PROT_EXEC` (the program is static); `write` on any descriptor below
`RLIMIT_NOFILE` (qemu signals its event notifiers by writing an eventfd whose
number varies), `writev` only on stdout and stderr; `tkill` only with
`SIGUSR2` (the coroutine switch of a musl build); `ioctl` only `TIOCGWINSZ`
and `FS_IOC_FSGETXATTR`; `fcntl` only `F_GETFD`, `F_SETFD`, `F_GETFL` and
`F_SETFL`; `fallocate` only as `FALLOC_FL_PUNCH_HOLE|FALLOC_FL_KEEP_SIZE`
(qemu punches holes for zero runs; every mode that allocates or changes the
size is refused, since `FALLOC_FL_KEEP_SIZE` alone would allocate past the end
of the file, beyond `RLIMIT_FSIZE`); the positional and vectored reads and
writes and the flushes. `prctl` is not listed (qemu's
`PR_SET_TIMERSLACK` fails with `EPERM`, which it ignores), nor are `readlink`
and `epoll_create1` (qemu falls back when they fail; it then prints "Failed
to create epoll instance" on stderr, which is harmless). A call the filter
denies that qemu-img needed shows as a non-zero exit with the filter id in
the spawn's readiness report. The trace was taken on one kernel (6.8) with
small images; heavier conversions or other kernels may need more calls.

**Tests without root.** `make test-launcher` also runs qemu-img under the
profiles when the artefact was built (the test build carries copies of the
profiles whose `RLIMIT_NPROC` is a parameter, because the tests run as the
developer's own uid, whose other processes count against it; the filter is
the profile's own, which the tests check): a qcow2 image converts exactly
through the `/proc/self/fd` reopen, info reports it, an output size below the
image fails on `RLIMIT_FSIZE`, a qcow2 image with an external data file named
by path fails with `EACCES` under the profile while it converts outside it,
and an overlay's backing file is neither opened nor read (its unallocated
clusters convert as zeros). A host without Landlock refuses the qemu-img
profiles at step 13. With `VRTG_QEMU_IMG_REQUIRED=1` (the CI development job)
a missing artefact or a host without Landlock fails these tests instead of
skipping them.

**Inventory.** A development build's catalog adds `virtrigaud-helper`
(`/usr/lib/virtrigaud/vrtg-helper`), `virtrigaud-launcher`
(`/usr/lib/virtrigaud/vrtg-launcher`) and `qemu-img` (the path above,
version 10.1.0 or later). The helper and the launcher are required.
`qemu-img` is not: a host without it omits it from its report rather than
reporting it `MISSING` (and cannot convert qcow2 images). Every component a host
reports must be on the manager's allow-list, or the host's components are not
ready: a lab must list the helper, the launcher and, where it is installed,
`qemu-img` first. The manifest the artefact build writes can be installed as it
is. One written by an older build has an `artifact` member: the inventory takes
its name for a system extension and reports the component `MISSING`, so build
it again. The entry of `qemu-img` in the allow-list goes in `components` and not
in `required`:

```json
{"name": "qemu-img", "version": "10.1.0", "alternatives": [
  {"artifactDigest": "none", "files": [{"name": "qemu-img", "digest": "sha256:<digest in qemu-img.json>"}]}]}
```

A release build's catalog has none of these components.

### VM leaves and VMMs (development builds)

The `vmm` role starts the VMM of a VM in the VM's leaf, through the same
launcher, descriptor checks, report and readiness sample as a helper
workload, with the `cloud-hypervisor` profile
([below](#the-cloud-hypervisor-profile-development-builds)). The agent's
contract, verb by verb, is the GoDoc of `internal/agent/hostsup`.

**VM uids.** The agent claims each VM's uid (its per-host uid claim) and
names it in `CREATE_LEAF` of the VM leaf (`vms/<vm>`, `[0-9a-z-]{1,128}`) or
in the first `SPAWN`. The helper binds it to the leaf only when it lies in
`vmUIDs` (and is never root, the agent's, the signer's, the anchor's or a
slot uid, whatever the configuration says), is bound to no other VM leaf and is run by no process of another
VM leaf; a leaf already bound accepts only the same uid (`OUT_OF_RANGE`
outside the range, `TARGET_MISMATCH` otherwise). The VMM runs as that uid
(also its primary group), and the VM's binding directory and files grant it
access. The binding is written to
`/var/lib/virtrigaud-helper-vmm/vm-uids.json` (the unit's state directory,
root only) and synced before the verb answers; a failed write binds nothing
and starts nothing. It lasts until `REMOVE_LEAF` finds the leaf gone (an
absent leaf releases it too), so neither a helper restart nor a reboot lets
a second VM run as a uid that still owns another VM's files. `CREATE_LEAF`
without a uid leaves the binding as it is and answers it (`vm_uid`, 0 for
none). A record that names a leaf outside the grammar, a uid outside the
range or a uid twice is refused whole: every VM verb then answers `INTERNAL`
until an operator repairs it.

**Host checks.** At its start the `vmm` helper refuses every VM verb
(`UNSUPPORTED_HOST`, `probe`) unless `/dev/kvm` is the KVM character device
(10:232) owned by `kvmGID` with group read and write, no local user (by
uid, `/etc/passwd`) or group (by gid, `/etc/group`) falls in `vmUIDs` (a VM
uid is also its VMM's primary group), and `kvmGID` is not the agent's, the
signer's or the anchor's group. Only the local account files are read:
accounts a directory service adds are not seen, so keep `vmUIDs` out of
every range such a service hands out.

**Leaves.** A VM leaf's `memory.max` and `pids.max` are the request's (the
configured VM maxima by default, `OUT_OF_RANGE` above them), its
`memory.swap.max` 0 (a VM never swaps around its memory limit), and its
`cpu.weight` the request's when it names one (1 to 10,000). Before its VMM
starts, its `cpu.max` is set to the spawn's vCPUs plus half a CPU for the
VMM's own threads, only while the leaf is empty: a `SPAWN` that finds the
leaf populated answers `LEAF_BUSY` without touching it. At most
`vmLeaves.maxVMLeaves` VM leaves and bindings (`OUT_OF_RANGE`,
`leaf_count`). A running VM's limits are never rewritten under it:
`CREATE_LEAF` of a populated VM leaf answers `LEAF_BUSY`.

**SPAWN of a VMM.** `SPAWN` with `kind` `LEAF_KIND_VM` names the leaf and the
VM's uid (`vm_uid`, bound as above under the VM's lock right before the
start), carries no reservation and no limits (the leaf's are set), and
starts the VMM only in a leaf that exists (`LEAF_UNKNOWN` otherwise: it never
creates one). Only a profile whose uid source is the VM's may run there, and
a VM's profile never runs in a helper leaf (`BAD_REQUEST`). The launcher
gets `--uid` and `--gid` set to the VM uid and `--sgid` set to `kvmGID`; the
helper checks that the ready record names that group and the profile's
asset, and that every thread of the running VMM shows exactly that one
supplementary group. A VMM must be sampled running: one that exited before
the sample is `READINESS_FAILED`. The standard output and error are pipes the
agent drains, never files (a VMM could fill a file system through a file, or
clear its `O_APPEND`); the binding directory must be on a configured pool (the
role reads each pool's mount and device through a path descriptor, which needs
search permission only: a registered pool's root is the agent's, mode `0711`)
and carry exactly one
named-user access ACL entry, for the VM uid, granting search only; the API
socket descriptor must be a listening `AF_UNIX` stream socket. The answer
carries the pid, the start time, the VM uid and a pidfd. There is no `WAIT`:
the helper reaps the VMM when it exits and keeps no status; the agent
watches its pidfd.

**A start and the agent's death.** A start whose requester hung up before
its last check (under the VM's lock) is abandoned: nothing runs and nothing
is bound. Past that check, the start is in flight: `SCAN_VMM` lists the VM
with pid 0 until its process is in the leaf, and from then the leaf reads
populated and every later scan lists the process (a VMM start drops the
scan's shared result). So an agent that finds a VM by its leaf and the scan
never reads it as without a VMM while one is being started for it. Until the
start's readiness that process may still be the launcher, running as root;
the start drops the shared result once more when its outcome is final, so
the first scan after the `SPAWN` answer lists the VMM as it runs, with the
VM's uid. (Before that second drop, a walk made for another VM during the
launcher's run was shared for up to a second and answered the agent's first
read after the `SPAWN` answer with uid 0: two concurrent Creates on one host
left one `OutcomeUnknown{probe_error}` with its VMM in `Created`.)

**One VMM per VM.** A `SPAWN` while the VM leaf holds a process, or while the
helper knows the VM's VMM runs (one that left its leaf included), answers
`LEAF_BUSY` and starts nothing. `CREATE_LEAF`, `KILL_LEAF`, `REMOVE_LEAF` and
`SPAWN` of one VM hold that VM's lock, so a kill never answers that the leaf
is empty while a start can still populate it. `REMOVE_LEAF` is refused while
the VMM runs.

**Restarts.** A VMM lives in the VM scope, not in the helper's unit, and
outlives a restart of the helper (including the drain after a binary or
launcher change, which does not wait for VMMs). A restarted `vmm` helper
adopts every VM-range process it finds in a VM leaf, pinned by a pidfd whose
process is checked to be the one it read (start time unchanged), and keeps
refusing a second VMM for that VM until it exits.

**The unit.** The `vmm` unit's state directory holds the uid record
(`StateDirectory=virtrigaud-helper-vmm`, mode `0700`), and `/dev/kvm` is
bound read-only into its private `/dev` (`BindReadOnlyPaths=-/dev/kvm`; a
device node opens read-write all the same), where the VMM opens it as its VM
uid through the kvm group. The VMM inherits the helper's mount namespace
(the read-only file system, the private `/dev`, `/tmp` and network) and its
system call filter, beneath its own.

**The pools in the unit.** `ProtectSystem=strict` leaves every pool
read-only in the `vmm` helper's namespace, which its VMMs and helper
workloads inherit: a VMM could not write its disks, nor `qemu-img` its
output. As for the `fs` role, a drop-in adds each pool's mount point to
`ReadWritePaths=`, orders the helper after the pool's mount and restarts it
with the mount, and never requires a pool. For a pool at `/srv/vrtg/default`,
`/etc/systemd/system/vrtg-helper-vmm.service.d/pools.conf`:

```ini
[Unit]
After=srv-vrtg-default.mount
PartOf=srv-vrtg-default.mount

[Service]
ReadWritePaths=/srv/vrtg/default
```

The writable paths are bound when the helper starts: a pool mounted later is
seen after the helper's next restart (the `PartOf=` restart does it for a
pool's own mount unit). A restart does not touch running VMMs, which keep
the namespace they were started in; a pool remounted under a running VMM is
not seen by it. Restarts count towards the unit's start limit (10 in 5
minutes).

### The cloud-hypervisor profile (development builds)

The `cloud-hypervisor` profile (id 4, `PROFILE_CLOUD_HYPERVISOR`) runs the
static Cloud Hypervisor v55.0 release binary as a VM's VMM: as the VM uid,
with the kvm group as its only supplementary group, no capability and no new
privileges. Its only network device is a TAP queue the agent passes over the
API socket (`vm.add-net`): the filter allows `TUNGETIFF`, `TUNSETIFF` (which
the kernel answers `EEXIST` on an attached queue), `TUNSETVNETHDRSZ`,
`TUNSETOFFLOAD` and `TUNSETQUEUE` (which it answers `EINVAL` on a
single-queue TAP), and denies every other tun request (persist, owner,
group, link type, carrier, filters, steering, send buffer, interface index)
and every interface request (`SIOCSIFHWADDR`, `SIOCSIFFLAGS`, `SIOCSIFMTU`,
the bridge requests); the VMM opens no `/dev/net/tun` (no Landlock rule, and
the VM scope's device policy does not list it) and makes no socket.

**The artefacts.** The binary and its firmware are upstream releases, pinned
by digest rather than built here. `hack/cloud-hypervisor-static.sh install
<dir>` takes an already downloaded `cloud-hypervisor-static` and `CLOUDHV.fd`
from `<dir>` (it fetches nothing), refuses either unless its SHA-256 is the
pin (`ce7133bf…3a59` for the binary, `f46ebc32…2b4e` for the firmware build
`ch-13b4963ec4`), and installs `bin/cloud-hypervisor/55.0/cloud-hypervisor`
mode `0711` and `bin/cloud-hypervisor/firmware/ch-13b4963ec4/CLOUDHV.fd` mode
`0644`, each with a host-components manifest (source `upstream-release`).
The artefact check requires the binary to be a static PIE and the firmware a
regular file of its mode, both with their manifest's digest, which must be
the pin. When both are installed, `hack/launcher.sh` compiles their digests
into the profile; a launcher built without them refuses every file for it. A
host installs them, root-owned, at
`/usr/lib/virtrigaud/runtimes/cloud-hypervisor/55.0/cloud-hypervisor` and
`/usr/lib/virtrigaud/runtimes/cloud-hypervisor/firmware/ch-13b4963ec4/CLOUDHV.fd`.

**Descriptors.** 0 `/dev/null`, 1 the serial console (a pipe the agent
drains, write-only: the serial port in Tty mode writes to standard output),
2 the VMM's log (another drained pipe), 3 the API socket (the
agent's `AF_UNIX` stream socket, already bound in its own directory and
listening; the VMM serves it as is, and the filter denies `bind` and leaves
`listen` unlisted, so no second `listen()` can reset the socket's peer
credentials; the VMM never creates, binds or removes a socket path and
needs no access to its directory; the helper clears `O_NONBLOCK` on the
received descriptor, which shares its open file description with the
agent's copy, only past every check and right before the start, so a
refused SPAWN leaves the agent's listener as it was), 4 the VM's binding directory
(read-only), and 5 the firmware, which the launcher opens itself (an asset,
below). The VMM does not read descriptor 5: it opens the firmware again by
the path `vm.create` names.

**Arguments.** The VM is configured through the API (`vm.create`, then
`vm.boot`): the command line is only

```text
cloud-hypervisor --api-socket fd=3
```

(Cloud Hypervisor v55.0's argument parser accepts `fd=` beside `path=`).
The two decimal parameters, `vcpus` (1 to 64) and `memory-mib` (128 to
1,048,576), size the VMM's limits only; the agent names the same values in
`vm.create`, with the disks by path inside the binding directory (raw), the
firmware at its installed path, serial `Tty`, console `Off` and no network
device (a NIC comes with `vm.add-net`; Cloud Hypervisor v55.0 refuses a
`vm.create` body that names a network descriptor, `400` `MissingFds`). The filter denies io_uring and asynchronous I/O, whose probes fail,
so the disks fall back to synchronous I/O.

**Limits.** `RLIMIT_FSIZE` 16 TiB (the largest disk offset written),
`RLIMIT_CORE` 0, `RLIMIT_NPROC` the vCPUs plus 64 (the uid is the VM's
alone), `RLIMIT_NOFILE` 1,024, `RLIMIT_MEMLOCK` 0 (the VMM never locks
memory, and a lockable budget would let a compromised VMM pin host memory)
and `RLIMIT_AS` the guest memory plus 4 GiB; no CPU limit. The leaf's
`memory.max` bounds what is resident.

**Landlock.** Required. Read and write of existing files beneath the
binding directory (the VMM opens the disks and the seed by path; their ACL
entries for the VM uid decide which may be written), read of the firmware
(the rule is keyed on the file the launcher verified, its inode, so the
VMM's own open of the path `vm.create` names succeeds only while that path
still names the verified file: a file put in its place is refused, and the
file and its parents are root's, so only root can change it in place), and two paths: `/dev/kvm` (read, write and, on ABI 5 and
later, device ioctls) and `/dev/urandom` (read, the entropy device). No rule
lets anything be created, removed, renamed, linked, truncated, listed or
executed beyond the workload, so the VM uid has no writable location at all
(no `/tmp`, no `/dev/shm`); nothing else on the host can be opened.

**Seccomp.** The allow-list is derived from Cloud Hypervisor v55.0's own
per-thread filters (its main, VMM, vCPU, HTTP API, signal and device
threads), narrowed to this configuration: the read, write, positional and
vectored file calls; `open` and `openat` (without `O_CREAT`, `O_TMPFILE`,
`O_TRUNC` or `O_PATH`); `fcntl` only to read and set descriptor and status
flags, duplicate close-on-exec and take or test an open-file-description
lock (the disk lock that keeps a second VMM off a disk); `ioctl` only the
KVM requests a VM of this profile makes (no confidential-computing,
migration, debugger or device-assignment request; guest memory is mapped
with `KVM_SET_USER_MEMORY_REGION2`, which v55.0 uses unconditionally, while
`KVM_CREATE_GUEST_MEMFD` stays denied, and neither the first region form
`KVM_SET_USER_MEMORY_REGION` nor `KVM_GET_XSAVE`, which v55.0 no longer
makes, is allowed), the five tun requests above, and three terminal and
socket flags requests; `fallocate` only to punch holes; memory mapping never
executable; threads only; `accept4`, `recvfrom`, `recvmsg` and `sendto` for
the API connections, and no socket creation, binding or connection
(`socket`, `socketpair`, `bind` and `connect` stay denied); epoll, eventfds,
timers and clocks. The VMM keeps its own filters (`--seccomp true`), which
stack beneath the launcher's and can only narrow it: the profile's
`StackedFilter` lets it call `seccomp(SECCOMP_SET_MODE_FILTER)` with no
flags (no listener, no thread sync) and `prctl` `PR_SET_NO_NEW_PRIVS` (1),
`PR_GET_NO_NEW_PRIVS` and `PR_GET_NAME`; every other profile keeps `seccomp`
denied and `prctl` limited to `PR_SET_NAME`. Its `CoreScheduling` lets the
vCPU threads tag themselves for core scheduling, so that no thread of
another process runs on a core's SMT siblings beside them: `prctl`
`PR_SCHED_CORE` with `PR_SCHED_CORE_CREATE` or `PR_SCHED_CORE_GET` for the
calling thread (pid 0) and `PR_SCHED_CORE_SHARE_FROM`, thread scope only
(never `PR_SCHED_CORE_SHARE_TO`, another task's cookie or a group scope).
Cloud Hypervisor v55.0 creates one cookie per VM by default
(`core_scheduling` `Vm`), and a vCPU thread whose cookie call fails (other
than on a kernel without core scheduling) returns before it runs: without
these calls no vCPU ever runs. Its signal thread needs a socket
pair, which the filter denies, so the VMM ignores `SIGTERM`: it is stopped
through its API or by its leaf's kill. `vmm.shutdown` is idempotent on
v55.0, and a VMM whose vCPU stop or thread join fails during its shutdown
exits with status 1, possibly before it answers: the executor decides
"stopped" from the VM's leaf being empty, never from that answer or the
exit status, so such an exit is a stopped VM, not a failure.

**Time zone.** Cloud Hypervisor v55.0's logger (jiff) probes
`/etc/localtime` at start. No Landlock rule grants it, so the open is
denied and the logger falls back to UTC: the VMM's log timestamps are UTC.
This is benign and intended; the profile grants no path for it.

**CH version policy.** The profile pins one Cloud Hypervisor release and is
re-derived at every bump, never carried over: diff the old and new
releases' `vmm/src/seccomp_filters.rs` and
`virtio-devices/src/seccomp_filters.rs` (the per-thread syscalls and ioctls,
which bound the allow-list), `vmm/src/vm_config.rs` (the configuration the
agent sends), `vmm/src/api/http/http_endpoint.rs` (the API calls, their
answers and descriptor passing), `net_util` (the tun requests on a passed
TAP queue) and `hypervisor/src/kvm` (the KVM requests the VMM actually
makes, which may be fewer than its own filter lists). Allow what the new
release makes unconditionally for a VM of this profile, remove what it no
longer makes, keep every confidential-computing, migration, debugger and
device-assignment request denied, then update `CloudHypervisorVersion`, the
release digest (`hack/cloud-hypervisor-static.sh`, the lab's
`host-runtime.sh` and `components.sh`), the golden probes
(`cloudHypervisorProbes`), and regenerate the launcher's compiled profiles
(`go generate ./internal/agent/launcher/codegen`, then `launchergen
-check`).

**Launcher support.** The profile uses four launcher features the earlier
profiles do not: an **asset** (a file the launcher opens from a compiled
path, verified like the workload: every directory root-owned and not group-
or other-writable, the file root-owned, regular, mode `0644` or `0444`, its
SHA-256 in the digest set; handed to the workload after the profile's
descriptors and reported in the ready record), a **supplementary group**
(`--sgid`, required exactly when the profile names the kvm group, never the
primary group, set with `setgroups` in step 7 and reported in the ready
record), **socket descriptors** (checked as listening `AF_UNIX` stream
sockets in step 0), **directory descriptors** (read-only, with a Landlock
rule beneath them that grants reading and writing existing files only), and
argv suffixes and slot-derived rlimits (`(slot <<
shift) + value`, which the generator refuses when the largest slot value
would overflow).

**Testing without a VMM.** No test runs Cloud Hypervisor or needs `/dev/kvm`
or root. The profile's test-only copy runs the exec-failure file instead,
with a small pinned test firmware and no `/dev/kvm` rule: the real-kernel
tests take every launcher step of the real profile (descriptors, the
asset, the group, the parameters and limits, Landlock, the real filter) up
to the exec, which the kernel refuses with `ENOEXEC`, and check the
refusals (a missing or primary group, a group for a profile without one, a
memory size out of range, a regular file or connected socket as the API
socket, a regular file as the binding directory, a tampered, group-writable
or missing firmware). They skip on a host
without Landlock. Booting a VM is validated separately, under nested KVM.

### The helper workload runner (development builds)

`internal/agent/storage/helper` runs a qemu-img workload through the `vmm`
role on files the agent owns. `helper.New` takes the `vmm` client and the
real fence (`*vmmfence.Scope`, see
[the real fence](#the-scope-watcher-and-the-real-fence-development-builds));
`Run` takes the operation id, the workload (`QemuImgInfo` or
`QemuImgConvert`), the source format, the source (`O_RDONLY`) and, for
convert, the pre-sized output (`O_RDWR`) and its size cap. Both files must
be regular, owned by the agent, single-linked, of a mode with no group or
other permission, and not the same file; anything else, or a parameter
outside the profile, is `ErrBadRequest`. A qcow2 source that is not a qcow2
image of version 2 or 3, whose header names a backing file or an external
data file (qemu-img would open either by path), is encrypted, is marked
dirty or corrupt, or has an incompatible feature bit qemu does not know, is
`ErrSourceRefused`. Both refusals come before the helper is asked anything.

**The slot ACL lifecycle.** qemu-img's reopen of `/proc/self/fd/N` is a
fresh permission check with the slot uid's credentials, and the files are
the agent's `0600`; the parent directories need no search permission (the
magic link skips the path walk), so per-file entries are enough. A run:

1. reserves the operation's slot (`RESERVE_SLOT`);
2. sets on its own descriptors the complete access ACL
   `user::rw-,user:<slot>:r--,group::---,mask::r--,other::---` on the source
   and `user::rw-,user:<slot>:rw-,group::---,mask::rw-,other::---` on the
   output (never a default ACL), reads it back and syncs both files;
3. spawns the profile with the source at descriptor 3 and the output at 4,
   with stdout and stderr pipes (it keeps up to 1 MiB of info's stdout and
   64 KiB of convert's and of stderr; the rest is read and dropped), and
   waits until the workload exited;
4. before it returns, resets both files' mode to `0600` while the ACL is
   still present (which sets the mask to nothing, so the group bits never
   carry the old mask), then removes the access ACL, and verifies on each
   descriptor that no access ACL is left, the mode grants nothing to the
   group or others and the agent owns it; then checks that neither file's
   size changed;
5. kills (a no-op once the workload exited) and releases the operation's
   helper leaf and slot (`KILL_HELPERS` through the fence, then
   `REMOVE_LEAF`), only after step 4, so the slot uid is never handed to
   another operation while an entry for it is on these files.

A run that fails or is cancelled before the workload exited kills the
helper leaf first and then revokes the access. Every run is bounded in
wall-clock time: by the context's deadline, or by `MaxRunTime` (2 hours)
when it has no earlier one. A nil error means the workload exited 0 and its
files are back to agent-only access; a non-zero exit or a signal is
`ErrWorkloadFailed`; any deviation in step 4's access checks, or a kill that
failed, is `ErrACLResidue`, and a size change is `ErrFileChanged`: in both
cases the output must be discarded, never hashed or published (recovery
kills the leaf and removes the operation's files).
The workload's stdout and stderr are returned for the caller to parse into
fixed fields, never logged verbatim.

The guard `runner-acl-removed-before-publish` covers step 4. The tests run
the runner on real files with POSIX ACLs (as the current user) against a
fake helper and fence: the exact ACLs and modes at the spawn, the order of
the verbs, the revocation before the release, the mode reset before the
ACL removal, cancellation, the wall-clock bound, kill, spawn and revocation
failures, a size change, source header refusals and request refusals; and
end to end against a
stand-in helper that spawns the launcher's test build with the static
qemu-img (`make test-launcher`). The `vmm` role's own tests spawn the
qemu-img-convert profile and check that its readiness sample compares the
running workload's status and limits with the profile's.

**The converter.** `helper.NewConverter` builds, like `helper.New`, only with
the `vmm` client, a pool gate and the real fence. `Info` runs the info
workload and parses its JSON (`ParseInfo`; the refusals are listed under
qcow2 images in [the image cache](#image-cache-development-builds)) into the
virtual size; `Convert` runs the convert workload into the pre-sized output; `Kill` kills the operation's
helper leaf through the fence (which reads the leaf again itself) and then
removes it with `REMOVE_LEAF`. An error for which `helper.ImageRefused` is
true refuses the image (a refused header or description, qemu-img's own
non-zero exit as the run's only failure); any other error, a non-zero exit
joined with a residue, size change or leaf failure included, is a failure
of the converter.

## Host key signer

The host private key lives in a separate process, `vrtg-agent signer`, that
runs as its own user (`virtrigaud-signer`) from its own unit. The agent, which
terminates TLS and parses everything a Provider sends, holds a
`crypto.Signer` (`signer.Client`) whose `Public()` is the key the signer
reports, which must be the host certificate's key, and whose `Sign` sends the
digest to the signer. The agent never reads or holds the private key bytes
(the host check `HostKeyReadable` refuses a host where it could), so a
compromise of the agent process cannot copy the key out, and cannot use it
after that process is gone.

**What it does not do.** The signer is a *digest oracle*. Go's `crypto/tls`
hands `Sign` a digest, not the message, so the signer cannot tell a TLS 1.3
handshake transcript from a host answer, or from any other 32 bytes. A
compromised agent process can therefore still obtain a signature over any
digest, online, for as long as it can reach the signer, and so can still make
host answers that verify. The separation prevents exfiltration of the key and
its later, offline use; it does not prevent online forgery by the TLS-facing
process. A host can instead be enrolled with a separate host answer key, held
by a process that never terminates TLS and sees the whole message it signs
(development builds, see [Host answer signer](#host-answer-signer-development-builds));
without one, a signed host answer is no stronger than the agent process that
relays it.

**Protocol** (package `internal/agent/signer`). One request and one response
per connection, each a frame of a 2-byte big-endian length (at most 256 bytes
for a request to a signer that serves no renewal, every release build; 6 KiB
otherwise, which fits a renewal request's names and its certificate request;
a longer announcement closes the connection unread) and that many payload bytes. A
request is the version byte (1), an operation byte and its body:

| Operation | Body | Response body |
|-----------|------|---------------|
| `1` public key | none | the public key, PKIX DER |
| `2` sign | hash byte `1` (SHA-256), purpose byte (`1` handshake, `2` answer), then exactly 32 digest bytes | the signature, ASN.1 DER |
| `3` renewal request (development builds) | URI count byte (1 to 8), then each URI as a 2-byte length (1 to 512) and its bytes: a host URI identity and an enrolment record | the certificate request for the pending key, DER |
| `4` activate renewal (development builds) | the 32-byte SHA-256 of the pending key's DER SubjectPublicKeyInfo | the public key now in use, PKIX DER |
| `5` discard renewal (development builds) | the 32-byte pin of the pending key | none |

A response is the version byte, a status byte (`0` ok, `1` bad request,
`2` rate limited, `3` internal error) and the body. The only hash is SHA-256
and the only digest size 32 bytes, which is what `crypto/tls` signs for an
ECDSA P-256 key in TLS 1.3 and what the host answer signing uses; any other
operation, hash, size or version is refused. The agent also refuses locally
any `Sign` whose options are not `crypto.SHA256` or whose digest is not 32
bytes, and verifies every signature it gets back against the public key before
using it, so a wrong or stale signer yields an error, never a bad signature.

**Authentication.** Both ends read the peer's uid with `SO_PEERCRED` on every
connection: the signer serves only `--agent-user`'s uid and closes any other
connection without a response; the agent talks only to `--signer-user`'s uid.
The socket is in a directory that only the signer's user and the agent's
group can enter, and the signer refuses to start when that directory is
wrong. There is no network socket: the signer's unit has no network namespace
and allows `AF_UNIX` only.

**Bounds.** At most 32 connections are served at once (more are closed at
once); each has a 5-second deadline for the whole exchange; every client call
has a 5-second deadline for connect, request and response. The client opens a
connection per call, pools nothing and starts no goroutine; the signer starts
one goroutine per connection, bounded by the connection limit, plus one for
its log, and all end with the process's context.

**Restart and failure.** Because each call connects afresh, a signer that
restarts is reached again by the next call with no action by the agent. While
the signer is down or refuses, every `Sign` fails: new TLS handshakes fail,
and a read with a nonce is answered without `host_answer` (no answer, which a
manager treats as no evidence). The agent never signs for itself. At start-up
the agent waits for the signer without a time limit (see
[Start-up order](#start-up-order)); a signer of the wrong user or with an
unusable key is refused at once (`SignerUnavailable`). SIGHUP on the agent
fetches the signer's key again (a failed fetch keeps the running
credentials); SIGHUP on the signer loads a replaced key file (a key that does
not load keeps the old one), which is how a renewed certificate with a new
key is brought in: replace the key file, signal the signer, replace the
certificate, signal the agent. Between the signer's SIGHUP and the agent's
there is a brief window in which the signer holds the new key and the agent
still has the old certificate and public key: every signature the agent asks
for fails verification, so TLS handshakes and signed answers fail closed
until the agent's SIGHUP loads the new certificate. Do the two signals one
after the other.

**Memory.** The signer overwrites the buffer the key file was read into and
the decoded key bytes right after parsing, and its unit forbids core dumps and
swap (`MemorySwapMax=0` does not cover hibernation: a host that hibernates
writes all memory, the key included, to disk). Go gives no zeroization
guarantee for the parsed key it keeps, nor for the old key after a reload (it
stays in memory until the garbage collector frees it), nor for copies made
by `crypto/x509`, `encoding/asn1` and the runtime, so none is claimed.

**Installing.** On a development host, create the users and directories before
starting any unit: `systemd-sysusers` and `systemd-tmpfiles --create` with the
fragments in `packaging/systemd/` (the socket directory is
`/run/virtrigaud-signer`, owned by the signer's user, group the agent's,
`2750`, and is not made by the signer unit). Put `host.key` in
`/var/lib/virtrigaud-signer/` (`0600`, owned by the signer's user) and only
`host.crt` in the agent's `pki/`. The `vrtg-agent` binary, which both units
run, must be owned by root and writable by no one else (`root:root`, `0755`),
and so must the directories above it: the agent's user must not be able to
replace the program that holds the key.

**What the separation assumes.** The claim that a compromise of the agent
process cannot copy the key out assumes that the compromise does not also
reach root, or the signer's own uid: a process with either can read the
signer's memory or its key file.

**Rate limits and logging.** The signer limits signatures with two token
buckets, one per purpose: 20 per second (burst 40) for TLS handshakes and
50 per second (burst 100) for signed answers (flags above). The agent's TLS
handshakes use the first and its host answers the second, so a flood of
handshakes, which any peer that reaches the agent's port can start, cannot
starve the answers a Provider asks for. The purpose is declared by the agent
and taken on trust, since the signer cannot see what is signed: a compromised
agent can lie about it, so the split protects against outside floods, not
against that. A limit cannot stop a compromised agent process from asking;
it bounds how fast, keeps a stolen oracle from working as a bulk signing
service, caps the signer's CPU and shows an abuse as a rate in the log. The
agent needs about one signature per TLS handshake and per signed answer, a few
per second at most on a host with a few Providers, so the defaults leave a
wide margin (and the agent's pre-handshake throttle keeps unauthenticated
connections from using the handshake budget up in the first place). The signer logs, at most once per
`--log-interval` and only while something changed, the counts of signatures,
rate-limited requests, malformed requests, refused peers and refused
connections, and its totals when it stops; it never logs a digest, a
signature or key material.

### Host answer signer (development builds)

A host can be enrolled with a **host answer key**: a second ECDSA P-256 key,
held by its own process, `vrtg-agent answer-signer run`
(`vrtg-agent-answer-signer.service`, user `virtrigaud-answer-signer`), that
never terminates TLS. Every message the host signs for the manager (answers,
operation receipts, certificate renewal requests) is then signed with the
answer key, and the host key signs TLS handshakes only.

**Binding.** The answer key is bound in the enrolment record, the same way the
rest of the record is: the certificate request carries one more URI,
`spiffe://<trust domain>/virtrigaud/record/answerkey/<DER SubjectPublicKeyInfo,
unpadded base64url>`, the manager authorises it with the record it drew for the
Host (`hostidentity.Authorise`: the drawn record plus at most one answer key,
never the request's own key), and the sub-CA signs it into the host
certificate. The certificate's key stays the pinned host key. The manager
verifies every host-signed message of an enrolment whose record binds an
answer key under that key **only**, never under the certificate's key
(mutation guard `answer-key-only`), and an enrolment that binds none under the
certificate's key, as before. A renewal must carry the same record, so it
keeps the answer key: a renewed certificate that drops or changes it is
refused (the record differs). A release build, and an agent or manager older
than this change, refuses a record that carries the URI: such a certificate
does not load, and its answers do not verify. Nothing on the wire changed, so
the agent API version is unchanged.

**The signer.** It is handed the whole message, not a digest: a body type
from the closed set of host-signed messages and the body. It refuses a body
type outside that set, a body above 64 KiB, one that does not decode as that
type, carries an unknown field anywhere, or is not in its canonical
(deterministic) encoding, then builds the domain-separated signature input
(`virtrigaud.host-signed.v1`, see [What the agent serves](#what-the-agent-serves)) itself
and signs it. It never signs a digest, so the answer key can sign nothing that
is not a well-formed host answer: not a TLS handshake, not a certificate
request. Both ends check the peer's uid (`SO_PEERCRED`) on every connection;
the protocol is one request and one response per connection, framed with a
4-byte big-endian length, version byte `1`, operation `1` (public key) or `2`
(sign: a 2-byte body type length, the body type, the body). It signs at most
50 per second (burst 100) and logs counts per body type, never a body or a
signature. Its unit has the host key signer's confinement, and writes nothing
but its socket directory: the key is only read.

**Fail closed.** An agent whose certificate binds an answer key and that has
no answer signer configured (`--answer-signer-socket`) refuses to start; one
whose answer signer serves another key refuses the identity; while the
answer signer is down or refuses, every signed answer fails (the answer is
sent without `host_answer`, which a manager treats as no evidence). The agent
never signs an answer with the host key instead: until an answer signer is
bound, the identity's answer signer refuses everything. The agent refuses to
start when it can read the answer key file (`--answer-signer-key-file`).

**Setting it up and the transition.** An agent from before this change holds
no answer key: its host key signs its answers. Upgrading the binary changes
nothing for an existing enrolment, which keeps signing with the host key; a
host moves to an answer key only through a new enrolment (a re-key,
`vrtg-agent enroll install --replace`), never by a renewal:

```console
# as virtrigaud-answer-signer: make the key, write its public half
$ /usr/lib/virtrigaud/vrtg-agent answer-signer keygen --public-key-out /run/virtrigaud-answer-signer/answer.pub
# start vrtg-agent-answer-signer.service, then, as the signer's user, for the new record:
$ /usr/lib/virtrigaud/vrtg-agent enroll csr --uris-file uris --answer-public-key-file /run/virtrigaud-answer-signer/answer.pub --out host.csr
```

The re-key retires the old enrolment through the existing re-key flow (its
keys become previous pins and are never accepted again). Once a Host's current
enrolment binds an answer key, the manager refuses a later certificate
request for it that binds none, so a re-enrolment cannot drop it silently;
`--dev-host-enrolment-require-answer-key` refuses one for every host. The
per-Host rule is kept in the Host's enrolment state only: a replaced Host (a
new uid) starts without it, and a manager from before this change does not
enforce it during a mixed-version rollout. **A deployment that relies on the
answer key sets `--dev-host-enrolment-require-answer-key`.**

`--answer-signer-socket` needs `--answer-signer-key-file` (an empty value is a
configuration error): the agent refuses to start when it can read that file.
`vrtg-agent.service` is ordered after `vrtg-agent-answer-signer.service` but
does not want it; enable the answer signer's unit on the hosts enrolled with an
answer key.

**What it does and does not protect against.** A root compromise of the host,
or of the answer signer's user, still wins: either can read the key or ask
the signer. What it buys: the TLS stack's signing path (the host key, which
unauthenticated peers reach through handshakes and which is a digest oracle)
can no longer produce a host answer signature, and the answer key cannot be
copied out of the agent process or used after it is gone. It does **not**
stop a compromise that runs code as the agent's user: that code can still ask
the answer signer to sign well-formed answers of its choosing while it runs,
because the signer cannot tell a true answer from a false one. Making a TLS
compromise of the agent unable to forge answers needs the answers to be made
by a process that does not terminate TLS (the agent split into a TLS front
end and an answering core); that is not implemented.

### Certificate renewal

Development builds renew the host certificate for a new key before it
expires; release builds make no renewal request, put none in an answer and
answer `InstallRenewedCertificate` with `Unimplemented`, and their signer
serves no renewal operation.

- **Timer.** Every few seconds (the clock floor's period), and at start, the
  agent checks whether its certificate is at least two thirds through its
  lifetime and not expired. If so, and no renewal is pending, it asks the
  signer for a certificate request for its pending key carrying exactly the
  URI names of the current certificate (signer operation `3`). The signer
  creates the pending key on first use (ECDSA P-256, `0600`, as
  `host.key.pending` beside the host key in its own directory; the agent never
  holds it) and signs only a certificate request it builds itself from those
  names, never a digest the agent chose. The agent keeps the request as
  `pki/renewal.csr` (`0600`) and when it made it as `pki/renewal.since`. A
  request that was never staged is discarded with the signer's pending key
  once it has waited half the lifetime the certificate had left when it was
  made (the manager denied it, it failed or it was lost), and a request for a
  new key follows. A staged renewal is never discarded this way: the manager
  may have pinned its key. A failed request is retried after 30 seconds,
  doubling up to 10 minutes. The signer's renewal operations have their own
  budget (1 per second, burst 10).
- **Request.** A `GetHostInfo` whose `renewal_version` is at least 1 gets, in
  the signed answer, `pending_renewal`: a `RenewalRequest` (the current
  enrolment, the digest of the current certificate, the certificate request)
  signed with the current key under the host-signed domain separator with
  body type `provider.v1.RenewalRequest`, and with the current certificate as
  signer certificate. No other answer carries it. The signed request is kept
  in memory and reused while neither the certificate nor the request changes.
- **Stage** (`InstallRenewedCertificate`, `activate` false). The agent stages
  only a certificate that is one DER certificate of at most 8 KiB, chains
  directly to its pinned host identity issuer for server authentication and
  is valid now, meets the certificate profile, lives at least 15 minutes
  (`notAfter` minus `notBefore`; a shorter one could not finish its own
  renewal), carries exactly the URI names
  of the current certificate (same host, same enrolment record, same start
  epoch), and certifies its pending key (not the current one). Anything else
  is `InvalidArgument` and nothing is written; no pending renewal is
  `FailedPrecondition`. A staged certificate is kept as `pki/renewal.crt`
  (`0600`) and named, by its SHA-256, in every host answer. Staging the same
  certificate again changes nothing; staging another valid one replaces it.
- **Activate** (`activate` true). Only the staged certificate, byte for byte,
  is put in use (anything else: `FailedPrecondition`), after the same checks
  again. The signer renames the pending key over the host key file (one
  rename; signer operation `4`, which names the key by its pin) and swaps it
  in; the staged certificate then replaces `host.crt`; the renewal files are
  removed; and the TLS certificate and the answer signer are replaced at
  once. The answer is signed with the new key and names nothing staged. A
  certificate already in use answers success to a stage or an activation,
  so a repeated call is harmless.
- **Interrupted activation.** From the signer's switch on, the activation runs
  on its own 30-second deadline, not the caller's, so a Provider call that
  gives up does not stop it halfway. If anything fails once the signer may
  hold the new key (the signer cannot be reached, the certificate cannot be
  promoted or the identity cannot be loaded), the agent finishes it in
  process: it promotes the staged certificate when it certifies the signer's
  key and loads the identity with a client for that key, at once if it can,
  else at the next tick (every few seconds) or at the Provider's next
  activation, including when `host.crt` already holds the certificate. A tick
  waits for the signer without holding the renewal lock, so answers are not
  delayed. Until it is finished the agent refuses operations with the
  unattested cause `renewal_activation_incomplete` (in the service status and
  in the refusals' `ErrorInfo`), and logs a failed attempt at most once a
  minute. A tick that keeps failing is retried at the next tick three times,
  then after 5 seconds doubling to a minute. A tick acts on its signer
  connection only if no activation was running when it started or began
  before it took the renewal lock.
- **Crash safety.** Every file is written to a temporary file, synced and
  renamed, and the directory synced. A stop between stage and activation
  leaves the current certificate and key in use and the staged certificate
  named; the activation then completes after the restart. A stop between the
  signer's switch and the replacement of `host.crt` leaves a certificate for
  the old key and a signer holding the new one: at the next start (and on
  SIGHUP), before the identity is loaded, the agent promotes the staged
  certificate when it certifies the signer's key, is valid and names the
  same host and enrolment. The host is left with the current pair or the
  renewed pair, never neither.
- **Re-enrolment.** A pending renewal whose request no longer carries the
  current certificate's names (the host was re-enrolled) is discarded, with
  the signer's pending key (signer operation `5`).
- **Audit.** The request, the staging and the activation are logged with the
  enrolment id, the key pins, the certificate's SHA-256 and its expiry; a
  refused certificate is logged with the reason. No key, certificate or
  request bytes are logged.

The manager decides when the staged certificate may be put in use
([details](host-agent-enrolment.md#certificate-renewal)); the Provider
delivers it ([details](clustered-agent-provider-development.md#renewed-certificates)).

## Signals

| Signal | Effect |
|--------|--------|
| SIGTERM, SIGINT | `STOPPING=1`; the server stops accepting calls and waits up to `--drain-timeout`; the clock floor is saved; the store is closed; exit 0. During recovery, recovery is cancelled and resumes at the next start. |
| SIGHUP | `RELOADING=1`; the key material and trust configuration are checked (the `pki/`, host key and trust checks above), the signer is asked for its public key again and the host certificate is loaded again. A reload that fails, or whose certificate names another host, is refused and the running credentials stay. In a development build, a certificate that names a new enrolment of this host re-enrols the store first (with the freeze) and then replaces the credentials (a release build refuses it as `EnrolmentChanged`); a new enrolment id the store has used before is refused (`ReenrolmentRefused`) and the running credentials stay. New handshakes and every later call use the new credentials. `READY=1` follows, with a status that starts with the trust state, then the result: for example `STATUS=AGENT_STATE_QUARANTINED (rolled_back); credentials reloaded` or `STATUS=AGENT_STATE_READY; reload refused: <reason>` (`IdentityInvalid`, `EnrolmentChanged`, `ReenrolmentRefused`, or a host-check reason such as `PKIInsecure`; a signer that cannot be reached is `IdentityInvalid` with the signer named in the log), never a path or a secret. |

## systemd units

`packaging/systemd/` holds reference units, a `multi-user.target` drop-in and
`sysusers.d` / `tmpfiles.d` fragments; nothing installs them on a host. The
[host bundle](#host-bundle-development-builds) carries them at the paths below.
They expect the binary at `/usr/lib/virtrigaud/vrtg-agent` (not under
`/usr/libexec`, which some immutable hosts do not merge from a system
extension) and install as:

| File | Installed as |
|------|--------------|
| `vrtg-agent.service`, `vrtg-agent-signer.service`, `vrtg-vm-shutdown.service`, `vrtg-agent-setup.service`, `vrtg-agent-boot-start.service` | `/usr/lib/systemd/system/` |
| `multi-user.target.d/virtrigaud-agent.conf` | `/usr/lib/systemd/system/multi-user.target.d/virtrigaud-agent.conf` |
| `virtrigaud-agent.sysusers.conf` | `/usr/lib/sysusers.d/virtrigaud-agent.conf` |
| `virtrigaud-agent.tmpfiles.conf` | `/usr/lib/tmpfiles.d/virtrigaud-agent.conf` |
| `vrtg.slice`, `vrtg-helper-{scope,vmm,fs,net}.socket`, `vrtg-helper-{scope,vmm,fs,net}.service` (development builds only; see [Host helpers](#host-helpers-development-builds); the `net` socket is enabled only on hosts with VM networking) | `/usr/lib/systemd/system/` |
| `packaging/helper/helper.json` (development sample, outside this directory) | `/usr/share/virtrigaud/helper.json` or `/etc/virtrigaud/helper.json`, edited for the host. The host bundle ships the sample only as `/usr/share/virtrigaud/examples/helper.json`, which nothing reads |

Every unit that filters system calls sets `SystemCallErrorNumber=EPERM`: a
filtered call fails with `EPERM` instead of killing the process (systemd's
default). The host inventory's persistent process handle probe calls
`open_by_handle_at`, which `~@privileged` filters; on kernels where taking a
file handle of a process file descriptor succeeds (RHEL 9's 5.14, kernels
with pidfs), the default would kill the agent after it became ready. (RHEL 9
and its rebuilds are below the agent's kernel floor and no longer supported:
see [Supported host kernels](#supported-host-kernels). The kernels with pidfs,
6.9 and later, still are, so the setting stays.) The
probe reads the refusal as "not supported" (`pidfs_handle` reported absent).
A test in `internal/agent/inventory` classifies every system call the
collector makes against the agent unit's filter, and a test in
`cmd/vrtg-agent` asserts the `EPERM` setting on every unit. As a
consequence `pidfs_handle` reads absent even on kernels that support
persistent process handles: the agent's filter refuses `open_by_handle_at`.
That is fail-safe while the agent supervises no VM process; when it does and
needs pidfs handles, the agent unit's filter must allow that one call
(`SystemCallFilter=open_by_handle_at` after the `~@privileged` line, which
systemd applies in order). A filtered call returns `EPERM` and leaves no
audit record: seccomp applies the action of highest precedence, so
`SystemCallLog=` would never log a call the filter refuses (the units set
none; a test asserts it). Making refused calls auditable would mean killing
the process or allowing the call, which costs availability or enforcement;
the agent cannot tell a filtered `EPERM` from any other, so it does not log
them either.

`vrtg-agent.service`: `Type=notify`, `Restart=always`, `RestartSec=2`,
`StartLimitIntervalSec=300`, `StartLimitBurst=10`, `KillMode=process`,
`User=virtrigaud-agent`, `StateDirectory=virtrigaud-agent` (`0700`),
`RestartPreventExitStatus=2` (a configuration error is not retried),
`TimeoutStartSec=5min`, `NoNewPrivileges=yes`, an empty capability bounding
set, `ProtectSystem=strict`, `ProtectProc=invisible`, `PrivateIPC=yes`,
`LimitNOFILE=4096`, `TasksMax=128`, `MemoryMax=256M` and further sandboxing.
It sets no `Delegate=` and creates no scope. No other unit upholds it, so it
can be stopped for maintenance.

Start-up opens and recovers the operation store before `READY=1` (steps 1
to 8). The open reads and verifies every record, so its time grows with the
store: about 0.7 s for 10,000 finished operations and 6 s for 100,000
(uncompacted), and 18 s for a store of a million tombstones, cold, on a
virtio disk; slower storage takes longer. The unit's `TimeoutStartSec=5min`
replaces systemd's default of 90 seconds, which a store near the size
threshold on slow storage could exceed (the start would then be killed and
retried until the start limit fails the unit). While it opens and recovers,
the agent's service status says so (`STATUS=opening the operation store`,
then `STATUS=establishing continuity and recovering interrupted
operations`).

Memory: the store is a memory-mapped file, so the agent's resident size
includes the pages of the store it has read, besides its heap: about 30 MB
idle at 10,000 tombstones, 80 MB at 100,000, and about the store's size for a
store opened cold (it reads every page). Mapped file pages count toward the
unit's `MemoryMax=256M` but are reclaimable page cache: under the limit the
kernel drops them before it would kill the process, at the cost of reading
them again. The store refuses new operations above 256 MiB (see
[Store size](#store-size)), which bounds the mapping; the agent has not been
measured running under the unit's memory limit at that size.

`vrtg-agent-signer.service`: the host key signer. `Type=notify` (`READY=1`
once it serves), `Restart=always`, the same start-rate limit and sandboxing as
the agent, and its own user and group (`virtrigaud-signer`) and, beyond the
agent's, a private network namespace with `RestrictAddressFamilies=AF_UNIX`,
a `MemoryMax` of `64M`, `MemorySwapMax=0` and `LimitCORE=0` (the key is
never dumped, and not swapped out either, hibernation aside). It can write
only two directories (`ReadWritePaths=`; `ProtectSystem=strict` keeps
everything else read-only): its state directory
(`/var/lib/virtrigaud-signer`, `0700`, made by `tmpfiles.d`, so the unit has
no `StateDirectory=`), where a [certificate renewal](#certificate-renewal)
writes the pending key and renames it over the host key, and the socket
directory `/run/virtrigaud-signer`. It sets no `PrivateUsers=`, which would
hide the agent's uid from `SO_PEERCRED`. `ExecReload` sends SIGHUP (reload
the key file).

The agent's unit has `Wants=` and `After=vrtg-agent-signer.service`: starting
the agent starts the signer first, and as the signer is `Type=notify`,
`After=` waits until it serves. If the signer is still not up, the agent waits
(serving nothing, with `READY=1` and a status line, so that the boot and
`systemctl start` are not held up) instead of exiting, so it recovers when the signer
does, with no `systemctl reset-failed`. It is `Wants=`, not `Requires=`, on purpose.
With `Requires=`, every restart of the signer (a crash, or a key reload done
as a restart) would restart the agent too and take down its store and its
Provider connections, while the agent already fails closed on its own while the
signer is away (see [Host key signer](#host-key-signer)) and signs again when
the signer returns. A test asserts that the agent's unit does not bind to,
require or part-of the signer.

`vrtg-vm-shutdown.service`: a `oneshot` unit with `RemainAfterExit=yes` whose
stop action is `vrtg-agent shutdown-vms`. That command stops the VMs only
when `/usr/bin/systemctl is-system-running` reports `stopping` or a start job
of `shutdown.target`, `reboot.target`, `soft-reboot.target`, `halt.target`,
`poweroff.target` or `kexec.target` is queued; a maintenance stop of the unit
stops nothing. When it cannot read the host's state it stops nothing either,
and exits 1. When `vrtg-agent-setup.service` failed (the agent's user is
missing or its uid moved), it logs a warning that it is skipping, stops
nothing and exits 0; a setup unit that is merely inactive, or whose state
cannot be read, does not skip. The unit is never start-limited, on
purpose (`StartLimitIntervalSec=0`; leaving the key out would fall back to
the manager's default limit, typically 5 starts in 10 seconds): its stops, starts, restarts and `Upholds=` re-arms all count
towards one, so a tight limit put it in `start-limit-hit` after routine
maintenance, `Upholds=` then waited out the window before starting it
again, and a reboot inside the window ran no stop action and stopped no VM. The unit never wants, requires or binds to `vrtg-agent.service`,
so starting it never starts an agent stopped for maintenance. The ordering
between the two is the other way round: see [Shutdown order](#shutdown-order).

With the `cloudhypervisor` executor, `shutdown-vms` asks no host helper (the
helpers serve the agent's unit only). It reads the VM leaves of the VM scope
itself, presses the power button of every running VM on that VM's API
socket, waits for the guests to stop, and then asks every VMM still running
to exit (`vmm.shutdown`) on the same socket before it waits for any of them
(each VM's wait is bounded by the executor's power-off wait). A VMM still
running after that is ended by the stop of the VM scope, which is ordered
after the shutdown unit. A VM stopped that way is not reported failed for its
NICs' forwarding: `shutdown-vms` has no network backend, and the TAPs go with
the host.

#### Shutdown order

systemd stops units in the reverse of their start order. At a host shutdown or
reboot the units stop in this order, each only after the one before it:

1. `vrtg-agent.service` (it is ordered `After=vrtg-vm-shutdown.service`, which
   only orders the two and never starts either): the agent takes on no new
   operation while the VMs are stopped. `KillMode=process` leaves the VMs
   running when the agent stops. A Provider that sends an operation to a host
   whose agent is stopped gets a refused connection, which is not a definite
   refusal: the operation is asked again once the host is back.
2. `vrtg-vm-shutdown.service`: its stop action stops every VM gracefully
   (the power button, then `vmm.shutdown`, within the executor's power-off
   wait). It is ordered after `local-fs.target`, `remote-fs.target` and
   `network.target`, so the file systems and the network are still there. It is
   also ordered after the mount units of `/var`, `/var/lib` and
   `/var/lib/virtrigaud-agent`: `local-fs.target` orders nothing once it is
   inactive, and stopping any mount it requires (`/boot/efi`, for example) makes it
   so. Without that order the state directory could be unmounted first, the stop
   action would fail, and the guests would be killed with the VM scope. A bind
   mount on the state directory has a mount unit of its own, so it is covered. For
   the state directory, the VM scope waits only for the mount that `vmScope.stateMount`
   names (for none when that is `/`), not for such a bind mount.
3. The host helpers (each is `Before=vrtg-vm-shutdown.service`, so it stops
   after the VMs are stopped; the network helper is also
   `After=network.target`) and the signer.
4. The VM scope, the network and the file systems.

Nothing restarts a VM meanwhile: the agent has `Restart=always`, but systemd
does not restart a unit it was asked to stop; `multi-user.target`, which
upholds the shutdown and boot-start units, is stopped first, so `Upholds=`
starts nothing; the boot-start unit acts once per boot. At boot the order
is the reverse: the helper sockets, the signer, the shutdown unit (armed), then
the agent, started by `vrtg-agent-boot-start.service` (which is ordered after
the helper sockets and the shutdown unit) or by its own `[Install]` section.
`hack/verify-systemd-units.sh` checks every one of these orderings, and
`systemd-analyze verify` finds a cycle.

As a second line, for an agent that systemd has not stopped yet (a lab where
the units were installed after the agent started, a stop job that is late):
once systemd reports the shutdown (`systemctl is-system-running` reads
`stopping`, or a start job of a shutdown target is queued, the same test as
`shutdown-vms`), the agent refuses an op_id its store has no trace of with
`UNATTESTED` and the cause `host_shutting_down` (`CauseHostShuttingDown`).
Nothing is recorded or performed, and the refusal is not definite, so the
manager asks again after the host is back. An op_id the store already holds
is still answered from its record, but an accepted one is not resumed during
the shutdown (it resumes after the next boot). The reading is cached for one
second; a state systemd cannot answer counts as "not shutting down", so a
broken `systemctl` never blocks the agent's operations (the stop action of
the shutdown unit, which fails closed, is unaffected). The agent logs the
first failed reading, and then at most one a minute, as an error ("the agent's
refusal of new operations at a host shutdown is off"); the guard is off while
it cannot read systemd. Lab check: under the agent unit (`ProtectProc=invisible`)
confirm that `systemctl is-system-running` and `systemctl list-jobs` work as
the agent's user (from a shell in the
unit's namespace), or look for the error line in the agent's journal at start
and during a reboot.

The VM scope is also ordered `After=` `network.target` and
`vrtg-helper-net.service`, so a VM that ignored the graceful stop and is killed
with the scope cannot run on after the network is down or the helper that
keeps its TAP filters is gone; `hack/verify-systemd-units.sh` and the scope's
property test check it.

`vrtg-agent-setup.service`: a `oneshot` unit (`RemainAfterExit=yes`, no
default dependencies) that runs `systemd-sysusers virtrigaud-agent.conf`, an
owner check, and `systemd-tmpfiles --create virtrigaud-agent.conf`, ordered
after `systemd-sysext.service`, `systemd-sysusers.service` and
`local-fs.target` and before the agent, the signer and the shutdown unit.
The agent and the signer require it (neither starts when it failed;
restarting it restarts them); the upheld units, the shutdown unit and the
boot-start unit, only want it and start after it (see the start limits
below for why). A package install creates the users and directories when
it is installed, and this unit then changes nothing (both tools are
idempotent). It exists for hosts where the agent arrives as a system
extension merged during the boot: the boot's own `systemd-sysusers.service`
runs before the merge and never sees the extension's fragment, and on hosts
whose `/etc` is rebuilt at every boot the users would be missing at every
boot. The units would then fail with `217/USER`, and the shutdown unit would
look active while its stop action could not run. The fragments are named by
file name, so a fragment of the same name in `/etc/sysusers.d` or
`/etc/tmpfiles.d` takes precedence. `systemd-sysusers` succeeds even when it could not create a
user, so the unit then looks for all four and logs an error for each one that is
missing; it does not fail for that alone. It runs as root with only what the two
tools need: `ProtectSystem=strict` with `/etc` (sysusers rewrites `passwd`,
`group`, `shadow`, `gshadow` through temporary, backup and lock files there),
`/var/lib` and `/run` (tmpfiles creates the state and socket directories)
writable, the capability set `CAP_CHOWN CAP_FOWNER CAP_FSETID
CAP_DAC_OVERRIDE CAP_DAC_READ_SEARCH`, `ProtectProc=invisible`,
`PrivateIPC=yes`, no network and a system call filter.

Users: the `sysusers.d` fragment gives `virtrigaud-agent` the fixed id 564
and `virtrigaud-signer` 565 (user and group), in the system range and away
from both ends of it (`systemd-sysusers` draws dynamic system ids downwards
from 999, some distributions' `adduser` upwards from 100). Fixed ids keep the
owners of the persistent state directories stable where `/etc/passwd` is
rebuilt at every boot. If an id is already taken, `systemd-sysusers`
allocates another one; on such a host it can differ between boots. The setup
unit's owner check decides by content: every regular file, directory and
symbolic link under `/var/lib/virtrigaud-agent` and
`/var/lib/virtrigaud-signer` (`host-id`, `pki/host.crt`, the operation
store, `host.key`, ...) must be owned by its user's current uid (`find -xdev
-mindepth 1 ... ! -uid`; links are not followed, a link's own owner counts).
Only the directories `systemd-tmpfiles` manages are left out: the state
directories themselves and the agent's `pki/`. A file system mounted below a
state directory is not checked (`-xdev`). The directories tmpfiles manages
are not checked: the boot's
`systemd-tmpfiles-setup.service` may already have applied the agent's
`tmpfiles.d` fragment to them (re-owning them, but not the files inside),
and an immutable host's bind mount root, or a dedicated state file system,
starts out owned by root; the setup unit's own `systemd-tmpfiles` run then
sets them. A state directory with no files, or only files of the right uid,
passes. A file of another uid fails the unit, which names the files (the
first ten), so the agent and the signer do not start (and the agent's own
host checks would refuse too). That is fail-closed, not confidential: the files stay
owned by the old uid, and whichever account holds that uid now (another
service, or a user created later) can read the host key and the agent's
state. Reserve the ids: check that both are free (`getent passwd 564 565`,
`getent group 564 565`) before the first start and keep them out of other
allocations in the host image, or choose other free ids in a fragment named
`virtrigaud-agent.conf` in `/etc/sysusers.d` before the first start.

Start at boot: on a host where the units are installed as files, the
`[Install]` sections apply (`systemctl enable`). On a host where they arrive
in a system extension merged during the boot, the extension's `.wants` links
start nothing (the boot transaction was computed before the merge), but a
unit that `multi-user.target` upholds is started even so, once the service
manager has been reloaded after the merge. The extension must ask for that
reload with `EXTENSION_RELOAD_MANAGER=1` in its extension-release file, which
systemd 255 and later honour. The drop-in
`multi-user.target.d/virtrigaud-agent.conf` sets
`Upholds=vrtg-vm-shutdown.service vrtg-agent-boot-start.service`:

- the shutdown unit is upheld, so it is active, and its stop action armed,
  whenever the host is up; `Upholds=` starts it again after a maintenance
  stop, which stops no VM;
- the agent is not upheld (`Upholds=` would start it again at once after a
  maintenance stop). `vrtg-agent-boot-start.service` is upheld instead: a
  `oneshot` with `RemainAfterExit=yes` whose only action is `vrtg-agent
  boot-start` (development builds), with no dependency on the agent's unit.
  That command acts at most once per boot, and a soft reboot (`systemctl
  soft-reboot`) counts as a boot. "This boot" is the userspace that is
  running: the one the boot started, or the one the last soft reboot
  started. The command first reads when that userspace began:
  `soft-reboot.target`'s `ActiveEnterTimestampMonotonic` (`systemctl
  show`), which is 0 until the first soft reboot and is the time of the
  last soft reboot after it. The monotonic clock does not restart at a soft
  reboot, and systemd keeps the timestamps of the units it keeps loaded
  across a soft reboot, a `daemon-reexec` and a `daemon-reload`; the target
  stays loaded (`systemd-journald.service` conflicts with it), so the value
  changes at each soft reboot and only then. If it ever read 0 after a soft
  reboot, the command would treat the userspace as the boot's own and every
  agent started since the boot as already started: it could miss a start,
  never make a second one. A soft reboot that reaches `soft-reboot.target`
  and then fails still counts as a new generation. That is safe: the soft
  reboot's transaction already stopped the agent, so a start in the new
  generation is not a second start. This boot's marker is
  `/run/vrtg-agent-boot-start/started` while the value is 0 and
  `/run/vrtg-agent-boot-start/started.<value>` after a soft reboot. The
  command does nothing when this boot's marker already exists. A marker of
  an earlier userspace has another name, so it does not count (a soft reboot
  keeps `/run` and the boot id, so the earlier markers are still there; one
  empty file per soft reboot, removed with the rest of `/run` at the next
  reboot). The unit's runtime directory is kept when the unit stops
  (`RuntimeDirectoryPreserve=yes`) and goes with the reboot. Any start of
  the agent during this boot is that boot's decision: the command reads the
  agent unit's `InactiveExitTimestampMonotonic`, and the agent counts as
  started this boot when that time is after the time this boot began (a
  non-zero value alone is not enough: the value from before a soft reboot is
  kept while the unit stays loaded; a disabled agent that nothing references
  may be unloaded and read 0, and a disabled agent is never started).
  Then it makes the marker and starts nothing, so an agent started by
  hand after a failed setup and stopped for maintenance is not started again
  by a package's restart of the unit, and neither is an agent its own
  `[Install]` links started after a soft reboot. Otherwise it runs after the
  setup unit (it wants it and is ordered after it) and makes its marker only
  once that unit is active: when setup failed it logs a warning that says to
  fix the cause and start the agent by hand, makes no marker and succeeds,
  so a later start of the unit, after the fix, still acts once in that boot.
  It creates this boot's marker exclusively (when another run made it
  first, it does nothing). Only then, and only while `systemctl is-enabled
  vrtg-agent.service` succeeds (enabled, enabled-runtime, static, ...), it
  runs `systemctl --no-block start vrtg-agent.service`. The marker is made
  before the start, so an interruption can only miss a start (start the
  agent by hand), never start it twice.

  After a soft reboot the agent is therefore started again, exactly as
  after a reboot: the shutdown unit counts `soft-reboot.target` as a host
  shutdown and stopped every VM, and the boot-start unit, upheld again in
  the new userspace, starts the agent once. An agent stopped for maintenance
  before a soft reboot is started by it, as by a reboot; to keep it off
  across either, disable it (`systemctl disable vrtg-agent.service`). This
  needs systemd 254 or later, the first with soft reboot. On systemd 252
  (Rocky Linux 9) there is no soft reboot and no `soft-reboot.target`:
  `systemctl show` reports 0 for it, and the command behaves as once per
  boot. (Rocky Linux 9 runs kernel 5.14, below the agent's kernel floor, so
  the agent no longer starts there; see
  [Supported host kernels](#supported-host-kernels). The behaviour applies to
  any host with systemd older than 254.) A host must also support a soft reboot at all: on an immutable host
  whose persistent mounts are made by its initramfs, a soft reboot unmounts
  them and nothing mounts them again; in our tests one such host stopped in
  emergency mode, without the system extension or the agent's state
  directory. Use a full reboot there.

  The unit runs once per boot and stays active, so `Upholds=` does not run it
  again: an agent stopped for maintenance stays stopped through restarts of
  the shutdown unit, `systemctl daemon-reload`, `systemctl daemon-reexec`
  and `systemd-sysext refresh`. The agent's `Wants=` and `Requires=` bring
  the signer and the setup unit up with it. Stopping, restarting or
  try-restarting `vrtg-agent-boot-start.service` (by hand, or by a package's
  upgrade scripts, which restart every unit the package ships) starts
  nothing either: the marker of this boot is still there. A reboot or a soft
  reboot is what re-arms it.

Enablement: the agent starts at boot only while `vrtg-agent.service` is
enabled, on both kinds of host. On a host with a system extension, enable it
once the extension is merged (`systemctl enable vrtg-agent.service`; the
link it writes under `/etc/systemd/system` must persist across boots, as it
does on hosts that keep `/etc/systemd/system` on persistent storage, or be
provisioned by the host's configuration at each boot); `.wants` links shipped
inside the extension do not count as enabled. `systemctl disable
vrtg-agent.service` keeps the agent off at the next boot; `systemctl mask
vrtg-agent.service` keeps it off entirely, including a manual start. The
check is made in the boot-start unit's action, not as an `ExecCondition=`:
a skipped unit is inactive, and `Upholds=` would start it again and again
for the whole boot.

`Upholds=` needs systemd 249 or later. It starts an upheld unit again
whenever it is found inactive or failed, without end: systemd only paces it
(at most 16 starts in 10 seconds, its auto-start rate limit) and does not
apply the unit's own start limit to a start job that fails on a dependency.
An upheld unit that required a failing setup unit would therefore be retried
forever, with a "Dependency failed" line each time. So no upheld unit can
fail because setup failed: the shutdown and boot-start units only want the
setup unit (and start after it); the shutdown unit's start runs nothing, and
the boot-start unit's action succeeds and makes no marker when setup is not
active. Nothing upholds the setup unit: it runs when the boot pulls in the
units that want or require it, and nothing retries it by itself (it has no
`Restart=`, and a unit whose start fails on it is not restarted
automatically).

None of the three units is start-limited (`StartLimitIntervalSec=0`):
every start counts towards a start limit, successful ones included, and a
package upgrade restarts every unit it ships. With limits, routine
maintenance put them in `start-limit-hit`. For the shutdown unit see above.
For the setup unit, inside that window the host reported itself degraded,
the agent could not be started, and a reboot skipped the graceful VM stop,
leaving every VM running. For the boot-start unit, the host reported itself
degraded although nothing had failed. A start limit cannot bound `Upholds=`
retries anyway. The boot-start unit acts at most once per boot, so its
restarts do nothing. Its action can still fail (`systemctl` unusable, say),
even after this boot's marker exists: it reads the time of the last soft
reboot before it looks for the marker, and that keeps the fail-safe order.
A failure before the decision logs a warning that it could not tell
whether the agent was started this boot, and to check `systemctl status
vrtg-agent`; a failure after the marker was made (the start itself was
refused) says the agent was not started and to start it by hand. Either
way `Upholds=` runs the unit again with a warning each time: on systemd 255
at its own pace (16 runs every 10 seconds) until the cause is fixed. On
systemd 252 the lab saw only a first burst of 16 runs and no further run
within 2 minutes, so check the agent there once the cause is fixed and
start it by hand if it is not running. The agent and the signer
keep a start limit: they restart themselves (`Restart=always`), and the
limit ends a crash loop. Restarting the setup unit restarts them too
(`Requires=`), so restarting it many times in quick succession (about 10
in 5 minutes) puts them in `start-limit-hit`; `systemctl reset-failed`
recovers them. A package upgrade restarts it once or twice.

When setup fails (a moved user id, say), the journal shows, once or a few
times at boot, the setup unit's own error (for the owner check: `N file(s)
under /var/lib/... are not owned by virtrigaud-agent (uid M): its uid
changed; refusing to start the agent. The first:` and the files), the setup
unit `failed`, the agent and the signer `Dependency failed` (only when
something starts them), and one warning of the boot-start unit; it does not
repeat. The shutdown unit is active, and its stop action stays fail-closed:
without the user it does not run (`217/USER`), and with a moved uid it
sees the setup unit failed, logs a warning that it is skipping and stops
nothing. Either way the VMs are not stopped gracefully at the next host
shutdown. Alert on `systemctl --failed` (the setup unit is failed) or the
host monitoring's equivalent, so that this is seen before the host is shut
down. Fix the cause, then `systemctl reset-failed vrtg-agent-setup.service`
and start the agent: `systemctl start vrtg-agent.service` (which starts
the setup unit first) or `systemctl restart vrtg-agent-boot-start.service`
(it left no marker, so it acts once), or reboot. Starting only
`vrtg-agent-setup.service` by hand does not start the agent: nothing that
is already active re-runs when it succeeds.

The shutdown unit's stop action skips whenever the setup unit is failed,
whatever the cause: also when setup was left failed for another reason
than a moved uid (an operator restarted it during maintenance, say, and it
failed on a transient error). A reboot then skips the graceful VM stop.
Before rebooting, fix the cause and run `systemctl reset-failed
vrtg-agent-setup.service` (or start the agent, which starts the setup unit
again), and alert on `systemctl --failed` so that a failed setup unit is
seen before a reboot.

`hack/verify-systemd-units.sh` runs `systemd-analyze verify` on every unit
(with the binary path replaced, since it does not exist on a build machine)
and checks what the analyzer cannot see: `SystemCallErrorNumber=` wherever a
system call filter is set, no binary under `/usr/libexec`, a signer that can
write exactly its key and socket directories, a `multi-user.target`
drop-in that upholds the shutdown and boot-start units and never the agent
or the signer, no `SystemCallLog=`, `Requires=` on the setup unit for the
agent and the signer and none for the upheld units, and a boot-start unit
that runs `vrtg-agent boot-start` with a preserved runtime directory. The CI lint job runs it.

## Host bundle (development builds)

`hack/build-host-bundle.sh` builds one tarball of the agent's host components,
on your own machine, and with `--sysext` also the same files as a
[system extension image](#the-system-extension-image). It is a development
build, not for production use. The script publishes nothing, and CI builds it
only to check it. The workflow `release-dev.yml` can attach it, unsigned inside
and without the upstream files, to a listed prerelease; it has never run, and
no tag is listed. See [Development preview files](dev-preview-artefacts.md)
for how a user verifies, installs and removes such a file.

```bash
# in a clean checkout of the commit
hack/build-host-bundle.sh --upstream include v0.6.0-beta.1 ./dist/host-bundle
hack/verify-host-bundle.sh ./dist/host-bundle/virtrigaud-host-dev-v0.6.0-beta.1-linux-amd64.tar.gz
```

The version is a prerelease; the programs report it with `+dev`. The bundle is
for x86-64 and Linux 6.8 or newer (see
[Supported host kernels](#supported-host-kernels)).

| Path | Mode | Content |
|------|------|---------|
| `/usr/lib/virtrigaud/vrtg-agent`, `vrtg-helper`, `vrtg-launcher` | `0755` | The programs. The agent hashes them for its inventory as its own user, so they are readable. |
| `/usr/lib/virtrigaud/runtimes/cloud-hypervisor/` | `0711` the binary, `0644` the firmware | The upstream Cloud Hypervisor binary and firmware, unmodified (`--upstream include` only). |
| `/usr/lib/systemd/system/`, `/usr/lib/sysusers.d/`, `/usr/lib/tmpfiles.d/` | `0644` | The files of `packaging/systemd/` (see [systemd units](#systemd-units)). |
| `/usr/share/virtrigaud/host-components.d/` | `0644` | [Component manifests](#component-manifests) of the agent, the helper, the launcher and Cloud Hypervisor with its firmware (`"source": "package"`). |
| `/usr/share/virtrigaud/examples/helper.json` | `0644` | The sample helper configuration. |
| `/usr/share/doc/virtrigaud-host-dev/` | `0644` | `README` (with the install steps), `BUILD-INFO.txt`, `SHA256SUMS`, `LICENSE`, `THIRD_PARTY_NOTICES` and `third-party-components.json`. |

**When a host installed from the bundle becomes Ready.** Its four components are
`READY` in the agent's inventory when the installed files are the ones the
manifests declare and the host helpers run. The Host's `ComponentsReady`
condition, and with it `Ready`, is `True` only when the manager's
[allow-list](host-inventory-manager.md#the-component-allow-list) has them too.
Until then the scheduler places no VM on the host, and the manager holds the
create and the power-on of every VM bound to it (`WaitingForHostReady`).
Power-off, delete and orphan-on-delete are not held: the manager sends them
([gate](../internal/controller/virtualmachine_host_ready_gate.go)). The agent
can carry out a power-off or a delete of a running VM only through the `vmm`
host helper: both look for the VM's VMM with `SCAN_VMM` and end it with
`KILL_LEAF` ([`chVMM`](../internal/agent/daemon/chvmm_dev.go)). While that
helper cannot be reached, such a power-off is not carried out and the first
step of such a delete (`stop`) fails. In the
first run on a host installed from a bundle, a delete issued with the helper's
socket stopped ended `OutcomeUnknown` (`probe_error`) and did not complete
while the run waited, and the helper's return did not finish it. That was a
defect: such a delete now waits, and in a later run it completed once the
helper was back (see "A host helper that does not answer" above).

Print the allow-list from the bundle, not from a host. A manager that gets it
trusts whoever built the bundle, because the verifier cannot tell who did: for a
bundle you did not build yourself, rebuild it and compare the two files first.

```bash
hack/verify-host-bundle.sh --allow-list ./dist/host-bundle/virtrigaud-host-dev-v0.6.0-beta.1-linux-amd64.tar.gz >allow-list.json
```

The allow-list goes to standard output only after every check of the bundle has
passed, and everything else goes to standard error. It lists the agent, the
helper, the launcher and Cloud Hypervisor (binary and firmware), and requires
all four; a bundle that does not declare one of them gives no allow-list. It is
the same with and without the upstream files. For hosts that run other builds too, and
for the order of an upgrade, see
[Changing the components of a host](#changing-the-components-of-a-host-development-builds).

- The bundle's manifests are in the read-only directory, so the manager can run
  with `--host-inventory-accepted-origins=read-only`. A manifest in
  `/etc/virtrigaud/host-components.d/` that declares one of the four is a second
  declaration and makes the component `MANIFEST_INVALID`.
- A bundle without the upstream files declares them all the same, with the
  pinned digests. The host reports `cloud-hypervisor` as `MISSING`
  (`not_installed`) until the operator installs both.
- The allow-list has no `qemu-img`, because the bundle has none and its launcher
  runs none. A host that needs it has another launcher and helper, built from
  the source, so neither the bundle's manifests nor its allow-list describe that
  host: write both for the programs you built, and add
  [`qemu-img`](#the-static-qemu-img-and-its-profiles-development-builds).

CI installs the files of a bundle in a directory and runs the agent's collector
and the manager's readiness check on them, with the printed allow-list; a changed
byte in any of the files makes the host not ready. The host helper's answer is
simulated there.

**What was tested on a host.** In a first run, on one nested virtual machine (Ubuntu
24.04, Linux 6.8, systemd 255), with the tarball form that includes upstream, the
printed allow-list and `--host-inventory-accepted-origins=read-only`:

- Readiness: the host became Ready with exactly the bundle's files.
- The lifecycle of a VM: create, power off, power on and delete.
- Changes to components: Cloud Hypervisor removed, one byte changed, its mode
  changed, or the firmware changed each made the host not Ready, and it was
  Ready again after the file was restored. Over six such changes it took 23 to
  81 seconds to turn not Ready and 22 to 79 seconds to be Ready again; the two
  slowest cases (78 and 81 seconds to turn not Ready) were in the run that
  tested power-on, a mode change. While it was not Ready, creates and
  power-ons were held, as above.
- Stopping the `vmm` helper's socket made the host not Ready and held creates.
  A power-off was then not carried out and a delete did not complete (see
  [above](#host-bundle-development-builds)). This failed in that run; for a
  delete, see the later run below.
- An upgrade with a VM running, to a bundle in which only the agent and the
  helper changed: the VM kept running (the same process), and the host was
  Ready after the agent and the helpers were restarted.

In a later run, on nested virtual machines of the same kind with a later
tarball:

- A delete issued while the `vmm` helper was stopped waited, and completed by
  itself once the helper was back.
- VMs with one NIC on an untagged `Strict` catalogue entry were created,
  answered pings from the host and were deleted with their TAPs.

Not tested: the graceful stop of VMs at a host shutdown; physical hardware; more than one host; VM networking
beyond the above; the
without-upstream form; an upgrade that changes the
launcher or Cloud Hypervisor; a reboot of the host. For the image, see
[The system extension image](#the-system-extension-image). The numbers are from one
run and are not limits or promises. This is a development build and makes no
claim of production readiness or of compliance.

**Raw images only.** The bundle holds no qemu-img, and its launcher carries no
qemu-img digest, so it refuses every qemu-img, including one you build later.
For qcow2 images build qemu-img, then the launcher, then the helper from the
source: each carries the digest of the one before it.

**The two forms.** Whether the project redistributes the upstream Cloud
Hypervisor binary and firmware is not decided, so `--upstream` has no default.
With `--upstream omit` the bundle holds neither, its name ends in
`-without-upstream.tar.gz`, and its `BUILD-INFO.txt` names each file's URL,
SHA-256, path and mode for the operator to fetch. The launcher carries both
digests in either form, so it accepts no other hypervisor or firmware.

**What the builder refuses.** A working tree with uncommitted or untracked
files or an ignored Go, C or assembly source, whatever the git settings, exclude
files and index flags say; a tree that git cannot read; a Go version other than
`go.mod`'s; a gcc whose version line it does not know how to record; a stable
version; and a tree with a `bin/qemu-img*`. With `--preview DIR` it takes the
agent from an output of `hack/build-dev-preview.sh`, and refuses one that does
not match its checksums or that records another version or commit or a tree with
changes. The build then runs in a new checkout of the commit in a temporary
directory, so nothing else in the working tree is used.
No option skips a check. The Cloud Hypervisor files are downloaded in both
forms and accepted only with their pinned SHA-256.

**Reproducible.** The same commit gives the same bytes in any directory,
whatever tags the repository has: the
entries are sorted, owned by `0:0` and carry the commit's time. CI builds the
bundle in two clones and compares the files. The build machine's gcc compiles
the launcher. Its version is not pinned, only recorded in `BUILD-INFO.txt`, so
a machine with another gcc or binutils may give another launcher, another helper
(it carries the launcher's digest) and another bundle.

**What the verifier checks.** `hack/verify-host-bundle.sh` runs in a clean
checkout of the bundle's commit and treats the tarball as untrusted. It never
runs anything from it, and it writes the agent and the helper to a temporary
directory, for the module check in step 5, only after everything else passed:

1. The entries, before any content: exactly the paths, types and modes of its
   list, each once, owned by `0:0`. It refuses links, setuid and setgid files,
   absolute and `..` names, and every other path, among them qemu-img, launcher
   test programs, keys, trust configuration, `/etc` content and `.wants` links.
2. The digests: every file matches `SHA256SUMS`, the Cloud Hypervisor files
   match the launcher profile's pins, the manifests declare exactly the three
   programs and those pins, and the launcher is the one whose digest the helper
   carries.
3. The programs: all are static. The agent and the helper are development builds
   stamped with this commit and an unmodified tree. The launcher is not a test
   or mutation build and carries both upstream digests. No file holds qemu-img's
   version banner.
4. Every other file: byte for byte what the checkout holds or generates,
   attribution included.
5. The attribution names every program and upstream file in the bundle, and
   every Go module compiled into the agent and the helper.

For the image it does the same, and the checks
[below](#the-system-extension-image).

It does not prove who built a bundle, and a bundle is not signed. The Go
toolchain's stamp is only what `git status` said where the program was built, so
a program built without these scripts can be stamped unmodified although it was
not, and a commit stamp and a pin can be forged together: to know that a bundle is what the source
builds, build it yourself and compare the two files. Nor can it see that a
launcher carries some qemu-img digest; the builder refuses to make one.

`BUILD-INFO.txt` must name the checkout's commit, the commit's time and
`go.mod`'s Go version. The C compiler it names is the builder's word: the
verifier checks only its form and says that it is not verified. The gzip stream
must be the one the packer writes. Its bytes may differ between Go versions,
so verify with `go.mod`'s version, which the attribution check needs too.

**Users and directories.** The next boot after extraction runs the bundle's
`sysusers.d` and `tmpfiles.d` fragments. It creates the users
`virtrigaud-agent` (564), `virtrigaud-signer` (565), `virtrigaud-anchor` (566)
and `virtrigaud-answer-signer` (567) and their state directories under
`/var/lib`, permanently, even if the agent is never enabled. Check that the ids
are free before you extract it (`getent passwd 564 565 566 567; getent group
564 565 566 567` prints nothing). The bundle's `README` lists the links and
masked units that keep a boot from creating them.

To have them now, without a reboot, run `systemctl daemon-reload` and
`systemctl start vrtg-agent-setup.service`. Without that, the first enrolment
step (`sudo -u virtrigaud-signer ...`) fails with `unknown user`.

Extracting the bundle enables no unit. The `multi-user.target` drop-in still
makes the host start `vrtg-vm-shutdown.service` and
`vrtg-agent-boot-start.service` at the next boot; the second starts the agent
only while `vrtg-agent.service` is enabled.

The bundle's `README` also has the steps of an upgrade and a removal. A removal
leaves the users, their directories and what is in `/etc`.

### The system extension image

`--sysext` also writes `virtrigaud-host-dev-<version>-x86-64.raw` (or
`...-x86-64-without-upstream.raw`), a system extension that `systemd-sysext`
merges over `/usr`, for hosts whose `/usr` is not written to:

```bash
hack/build-host-bundle.sh --upstream include --sysext v0.6.0-beta.1 ./dist/host-bundle
hack/verify-host-bundle.sh --allow-list ./dist/host-bundle/virtrigaud-host-dev-v0.6.0-beta.1-x86-64.raw >allow-list.json
```

**What was tested on a host.** Two runs, always on one nested virtual machine
(Ubuntu 24.04, Linux 6.8, systemd 255.4), with the form that includes upstream.
The first, with an older bundle: install
and Ready; create, power off, power on and delete of a VM; two boots, after which
the units and the agent started by themselves; a clean stop of every VM at the
shutdowns before them; an upgrade with a VM running, in which only the agent and
the helper changed; the refusals in the table below, except a directory or
dangling link; and removal. The second tested the corrections of the faults the
first one found (the `README` lists them), with two builds of that change:

- `732b9ff8` only: the upgrade from the older bundle, a clean install, boots,
  host shutdowns, a VM with one NIC, and an unmerge under a running agent (not
  Ready after 29 and 50 seconds, and a VM created then was not placed).
- `c980870a`, the later one: the upgrade from `732b9ff8`, the change of `/usr`, the
  Host staying not Ready after the merge until the agent was restarted, the
  unmerge recovery with and without VM networking and after the start limit had
  been reached, and removal.

Only text changed after `c980870a`; the result has not run on a host itself. Not
tested: an unmerge and a merge between two collections, an agent restart that
clears the state while the sockets are broken, a host shutdown while the image is
unmerged, the corrections on a host installed from the tarball, the form without
upstream, any other systemd version, several hosts, physical hardware, and an
upgrade that changes the launcher or Cloud Hypervisor.

The image is not signed and has no verity data, and
no host checks where it comes from; a host whose system extension image policy
asks for a signature or verity refuses it.

It is a plain squashfs file system with the tarball's files, modes and owners
(`0:0`), and three differences: the file
`/usr/lib/extension-release.d/extension-release.virtrigaud-host-dev`
(`ID=_any`, `ARCHITECTURE=x86-64`, `EXTENSION_RELOAD_MANAGER=1` and the version
as `SYSEXT_VERSION_ID`), the component manifests, and the `SHA256SUMS` that
follows from both.

**The image needs systemd 255 or newer** (the tarball: 249). At boot the service
manager computes what to start before `systemd-sysext.service` merges the image,
so it does not know the image's units or its `multi-user.target` drop-in until it
is reloaded. From systemd 255 on, `EXTENSION_RELOAD_MANAGER=1` makes
`systemd-sysext` do that after a merge, a refresh and an unmerge
([systemd's NEWS](https://github.com/systemd/systemd/blob/main/NEWS), "CHANGES
WITH 255"). systemd 252 to 254 merge the image too, because they accept
`ID=_any`, but ignore the setting: after every boot `vrtg-vm-shutdown.service`
and the agent stay stopped, and if only the agent is then started by hand, the
next shutdown kills the VMs. Nothing refuses the image there, so these versions
are ruled out rather than documented with a manual step after every boot. Only
255.4 was tested: after a reboot, check that `vrtg-vm-shutdown.service` is loaded
and active (`systemctl show -p LoadState,ActiveState`; `systemctl is-active` says
`active` also for a unit whose file is gone).

**Never unmerge under a running agent.** `systemd-sysext unmerge` removes the
image's files from the host, but the agent and the helpers have mount namespaces
of their own and keep the old `/usr`. They go on working, their inventory hashes
files the host no longer has, and a VM can be created, while
`vrtg-vm-shutdown.service` has lost its file and its program. The `README` has the
steps: no VMs on the host, stop the agent and the `vmm` helper, unmerge, merge,
stop the helpers, restart their sockets, start the agent. Cordoning the Host is not enough, because a VM already placed on
it is still created. As a second line the agent reports itself unhealthy
("Clean stop of the VMs" in [What is collected](#what-is-collected)).

**An unmerge breaks the helper sockets.** The reload after it finds no file for
the `vrtg-helper-*.socket` units, and systemd closes their descriptors ("no open
socket file descriptor left. The socket unit is not functional until restarted"
in the journal). The merge does not open them again, and `systemctl` still shows
the units as active. Helpers that run keep the socket they were given, but the next
start of a helper fails with "no listening socket from systemd" or is never
triggered, and an agent that is restarted cannot reach it. After any unmerge,
restart every helper socket the host uses, with its service stopped (systemd
refuses to start a socket whose service is active), and then the agent, whatever
the Host shows. After many restarts the agent or a helper can be at its start
limit; `systemctl reset-failed` sets the counter back. The `README` has the exact
commands ("Unmerge recovery"). An agent that has seen the units without their files stays
unhealthy until it is restarted, also after the merge. Two limits: an unmerge and
a merge between two collections are missed, and any restart of the agent clears
the state, whether or not the sockets were restarted. An
upgrade with `systemd-sysext refresh` does not cause it: on systemd 255.4 that
reloads once, after the new image is merged. A refresh that finds no usable image
unmerges, and does cause it.

**The installed name is `virtrigaud-host-dev.raw`, exactly.** Rename the
versioned file. systemd compares the name with the extension-release file, and
every manifest declares `"source": "sysext"` and `"artifact": {"name":
"virtrigaud-host-dev.raw"}`. The manifests give no digest of the image, because
they are in it. The agent computes that digest and reports it for each
component, and the manager compares it with its allow-list. So:

| The image on the host | The Host |
|-----------------------|----------|
| changed, or replaced by another one | not Ready: `DigestNotAllowListed` |
| missing, or a directory or dangling link in its place | not Ready: `ComponentMissing` |
| under another name | not Ready: `UnexpectedExtension`, or `ComponentMissing` when the name does not end in `.raw` but is otherwise the same |

The digest is of the file in the extension directory, not of what is merged. A
new file that is not merged yet does not go with the old files under `/usr`,
which the same collection hashes, so the allow-list refuses the pair when the
programs differ.

**The allow-list of an image** has two alternatives for each component: the
tarball's (`"artifactDigest": "none"`) and one with the image's digest. The
tarball's own allow-list has the first only, and does not accept an image.

**One form per host.** A merged image hides the files a tarball installed, and
they come back when it is unmerged. While the image is in an extension directory
and not merged, the tarball's manifests do not name it, so the agent reports an
unexpected extension and the host is not Ready. Once it is merged the agent sees
the image's files only, and cannot tell that there are others under them. The
`README` has the check to run before installing.

**What an image cannot hold** is the same as what the tarball does not:
configuration in `/etc`, state in `/var`, users. `vrtg-agent-setup.service`
applies the fragments from the image after the merge (see
[systemd units](#systemd-units)). While an extension is merged, `/usr` is
read-only by default, so the trust configuration must be in the host's own `/usr`
before the merge or in a directory given with `--dev-trust-dir`, and the two
files a `without-upstream` image lacks must be in the host's own `/usr`. A second
extension for either would be an unexpected one.

**How it is made and checked.** `hack/host-sysext.sh` runs `mksquashfs` on a tree
staged from the verified tarball. The same commit gives the same bytes with
squashfs-tools 4.5, 4.5.1 and 4.6.1, the versions the script accepts, as Ubuntu
22.04, Debian 12 and Ubuntu 24.04 package them (compared on a test tree); another
build of these versions, with another zlib, may differ. CI pins `4.5-3build1`,
builds the image in two clones and compares. The verifier reads the image
itself: it mounts nothing, needs no root, and refuses everything but plain files
and directories of the exact list, all under `/usr`, among them links, devices,
extended attributes, other owners and names that leave their directory. Then it
makes the image again from the checked files and compares the two, so it needs
`mksquashfs` too.

## Enrolment

Enrolment gives the host its certificate and the agent its enrolment record.
**This is for development builds only** (`virtrigaud_dev` build tag): until the
manager's re-enrolment flow lands, a release build has no `enroll` steps (it
exits 1), derives no enrolment from the host certificate, never re-enrols (a
reload with another enrolment is refused as `EnrolmentChanged`), and leaves a
store that was never enrolled unenrolled, so its answers stay unsigned.

Both enrolment steps refuse, before they write anything, on a kernel below
the agent's floor of Linux 6.8 (`KernelTooOld`; see
[Supported host kernels](#supported-host-kernels)): a host the agent would
refuse to start on gets no key, request or certificate.

`vrtg-agent` is not on the `PATH` of a host installed from the bundle. The
commands below use its full path, `/usr/lib/virtrigaud/vrtg-agent`, which is
also where the packaged units run it.

Enrolment needs two users, because the host private key belongs to the signer's user
and the agent's user must never read it, and it needs an administrator of the
manager side (see [`host-agent-enrolment.md`](host-agent-enrolment.md)):

1. **The Host is prepared on the manager.** The Host has `spec.identity`, and
   the manager publishes `status.agent.requestURIs`: the exact URI subject
   alternative names the request must carry (the host's URI identity and the
   enrolment record URIs).
2. **`vrtg-agent enroll csr`, as the signer's user.** It creates the host key
   when there is none and writes the request:

   ```
   sudo -u virtrigaud-signer /usr/lib/virtrigaud/vrtg-agent enroll csr \
       --uri spiffe://<td>/virtrigaud/host/<ns>/<name> \
       --uri spiffe://<td>/virtrigaud/record/enrolment/<hex> \
       --uri spiffe://<td>/virtrigaud/record/provider/<uid> \
       --uri spiffe://<td>/virtrigaud/record/install/<hex> \
       --uri spiffe://<td>/virtrigaud/record/mode/identity --out - > host.csr
   ```

   `--out -` writes the request to standard output, so the shell redirection
   (run as you, not as the signer's user) decides where it lands; a path given
   to `--out` is created by the signer's user, who must be able to write there.

   (`--uris-file` reads the same URIs one per line.) The key is ECDSA P-256,
   written as PKCS #8 PEM with mode `0600` through a private temporary file and
   a no-replace link into `--key-file` (default
   `/var/lib/virtrigaud-signer/host.key`), in a directory that must be owned by
   the signer's user with nothing for group or others. Before it writes
   anything (the key or the request), the step checks, with the same rule as
   the agent's start-up check, that the key file's directory is on persistent
   storage (and the key file's own mount, when the file exists): a tmpfs,
   ramfs, overlay, loop device or network file system refuses the step
   (exit 1), naming the directory, because a key kept in memory is lost at the
   next reboot. The step writes nothing to the agent's state directory, so it
   does not look at it. An existing key is
   never replaced: running the step again re-signs a new request with the same
   key (a lost request file, a new enrolment record). To enrol with a new key,
   remove the key file yourself first and restart the signer. The step refuses
   to run as root, as any user but `--signer-user`, or when `--agent-user` is
   the signer's user; it refuses URIs that are not exactly the host URI and one
   of each record URI, before a key is made; it never overwrites `--out`. The
   request is public (`0644`): subject common name the Host's name, the URIs as
   subject alternative names, no other extension, signed with the host key
   (proof of possession). It is exactly what the manager's authorisation rules
   accept. The log line names the key's pin.
3. **The request goes to an administrator, with files only.** `vrtg host
   enroll --host <name> --csr host.csr` (see the manager page) has it
   approved and signed by the host-agent sub-CA; the issued certificate is
   copied back to the host. Put `host.csr`, the certificate and the list of
   request URIs in a hand-off directory that only root or you can write to,
   created for the purpose and readable by the agent's user: as root, `install
   -d -m 0755 -o root -g root /run/vrtg-enrol`, or as an operator, `mktemp -d`
   and `chmod 0755` on it. Not a shared, world-writable directory such as
   `/var/tmp`. The steps read these files only when each is a regular file
   owned by root or by the user running the step and not writable by group or
   others (not reached through a symbolic link), so a file planted or replaced
   by another user is refused; neither file is secret. `vrtg host enroll
   --certificate-out` writes the certificate with mode `0600`: run `chmod 0644` on it, or
   the agent's user cannot read it.
4. **The signer is (re)started**, so it loads the key (`systemctl restart
   vrtg-agent-signer`); the signer serves only a key that exists.
5. **`vrtg-agent enroll install`, as the agent's user:**

   ```
   sudo -u virtrigaud-agent /usr/lib/virtrigaud/vrtg-agent enroll install --csr /run/vrtg-enrol/host.csr \
       --certificate /run/vrtg-enrol/host-cert.pem --uris-file /run/vrtg-enrol/request-uris
   ```

   The Host's **current** request URIs are required (`--uri`, repeatable, or
   `--uris-file`, one per line): its `status.agent.requestURIs` as the manager
   publishes them now. The request file must carry exactly these, so a request
   made before the manager drew another enrolment record is refused instead of
   being installed for a record the manager no longer expects.

   Before anything is written the step checks that the agent's state
   directory (`--state-dir`) and its `pki/` directory (which may be a mount
   of its own) are on persistent storage, and refuses otherwise
   (`StateNotPersistent`, exit 1), naming the directory: a certificate
   installed into memory would be gone at the next reboot.

   It takes the run flags that name places (`--state-dir`, `--signer-socket`,
   `--signer-user`, `--signer-key-file`, `--dev-trust-dir`). It refuses to run
   as root, runs the host checks on `pki/`, the trust directory and the key
   file (the agent's user must be refused the key), asks the running signer
   for its public key over the socket (it never opens the key file), and
   installs `pki/host.crt` (`0600`, temporary file, sync, rename) only when
   all of these hold:

   - the request file is one PEM request with a valid signature, whose URIs are
     exactly the host URI and one enrolment record and exactly the Host's
     current request URIs, and whose key is the signer's key;
   - the certificate chains directly to a pinned host identity issuer
     (`host-ca.pem` of the trust configuration) for server authentication,
     is valid now, is not a CA, has no certificate or CRL signing usage and the
     digital signature usage, has server authentication as its only usage,
     lives at most 30 days, has an empty subject or the Host's name, carries no
     DNS, address or e-mail name, carries exactly the request's URIs (so the
     enrolment record the manager drew) and certifies the signer's key;
   - the daemon's own loader accepts the installed file (otherwise the
     previous file is put back, or the new one removed).

   Only the host certificate is kept (`host.crt` holds one certificate); anything
   after it in the file is ignored. An installed certificate is replaced only
   with `--replace`, and never with the same enrolment. On a quarantined store
   the step refuses and names `vrtg-agent store set-aside`: a new certificate on
   it would leave the host without signed answers (see
   [Recovering a quarantined host](#recovering-a-quarantined-host)). The store of a
   running agent is judged by its `quarantine` file and its anchor log.
6. **The agent starts, or reloads (SIGHUP).** The state directory's provisioning
   marker (`host-id`) must name the same host; `install` does not check it, the
   agent does at start.

### The enrolment record

(Development builds only; see above for what a release build does.) The agent
loads the host certificate with the same certificate profile the manager
enforces before it pins the key (no CA bit, no certificate or CRL signing
usage, digital signature, server authentication only, at most 30 days, empty
subject or the Host's name, no DNS, address or e-mail name). The 15-minute
minimum lifetime is not part of that load-time profile: `vrtg host enroll`'s
install and a renewal's staging refuse a shorter certificate, but one that is
already installed keeps loading until it expires. The agent keeps no
separate enrolment file. At start (step 6) and on reload it
derives its enrolment record from the host certificate: the enrolment id, the
Provider UID, the install id, the mode and the start epoch (from 2; a record
without it is epoch 1) are in the URI subject alternative names the sub-CA
signed, so they are as authentic as the certificate. A fencing-mode record
(development builds) also carries a fencing floor, at which the enrolment's
activated epoch starts; a floor at or above 2^63 is refused (see
[Host-scoped fencing](#host-scoped-fencing-development-builds)). The
store's active enrolment is then brought to it:

- The store's active enrolment is the certificate's: nothing happens.
- The store was never enrolled: it is enrolled at the certificate's start
  epoch. A `--dev-enrolment-file` (see below) supplies the epoch only for a
  certificate whose record carries none (one the enrolment flow did not
  issue); for a record that carries an epoch, the file's must be equal, or
  the enrolment is refused (the log says so) and answers stay unsigned. A
  manager's first-enrolment record (epoch 1) carries no epoch URI either, so
  the agent cannot tell it from a development certificate: with a
  certificate from the enrolment flow, the file must say 1 (or be left out);
  a file above 1 is honoured with a warning in the log.
- Any other case: a **re-enrolment**. This means the certificate names an
  enrolment id the store does not have as active, whether another is active or
  none is (a freeze cut short, a re-provisioned host). The previous
  enrolment's open operations are frozen in bounded chunks (see
  [Re-enrolment freeze](#re-enrolment-freeze)), then the new enrolment is
  activated at exactly the certificate's start epoch, which must be after the
  highest start epoch the store has used; a certificate whose epoch is not is
  refused before the store is touched (the log names both epochs). An enrolment
  id the store has used before (active, frozen or retired) is refused: the
  store keeps its state, the error is logged and answers stay unsigned. A store
  that belongs to another host is never touched: the active enrolment's host,
  or with none active the store marker's and the newest enrolment record's
  host, must be the certificate's (otherwise the log says `StoreOfOtherHost`
  and answers stay unsigned). A store that names no host at all, whose
  marker names none and whose enrolment records were all discarded, belongs
  to nobody and can be adopted by whichever host presents a certificate: the
  store itself holds nothing that says otherwise, and the provisioning marker
  in the state directory (`host-id`) is what ties a disk to a host.

The daemon records its store's last start epoch in the key material
directory (`pki/start-epoch`, mode 0600). It does so before the store starts the
epoch, and refuses the enrolment when it cannot, so the file is never behind the
store. `vrtg-agent enroll install`
refuses a certificate whose start epoch is not after it, or after the
installed certificate's, with an error that names the epochs and the Host
annotation (`enrolment.virtrigaud.io/start-epoch-floor`) that makes the
manager draw a later one ([details](host-agent-enrolment.md#start-epochs)).

What this changes in a release build of the agent: the record parser, shared
by every build, accepts the epoch URI; and the daemon writes
`pki/start-epoch` after it reads its store's enrolment, which a release
build does only for a store a development build enrolled (a release build
enrols nothing). `vrtg-agent enroll` exists only in development builds, so
the install check never runs in a release build; nothing else changes.

On reload, a certificate of the same host with a new enrolment re-enrols the
store first and only then replaces the running credentials, so no answer names
an enrolment that is not active. The reload handler runs the freeze: calls are refused while it runs (the host
reports `freeze_incomplete`), and a very long freeze delays the next reload and
the housekeeping of the same loop.

### Development enrolment file

`--dev-enrolment-file` (development builds only) keeps its role as a
stand-in for what the certificate does not carry, for a store's *first*
enrolment only:

```json
{"startEpoch": 2, "predecessors": ["<32 hex>"]}
```

`startEpoch` (at least 1) must equal the epoch counter the manager's
development operation signer starts at, so the manager's operation ids are not
refused as minted before the enrolment started. `predecessors` (optional) are
earlier enrolment ids of the host that this store never held. Unknown fields
are refused. Without the file, the first enrolment starts at epoch 1. A store
that is already enrolled is never changed by this file.

## Limits

- A release build executes no operation; every mutating call is refused. A
  development build executes operations only with the fake executor, which
  stands in for VMs with files; no real VM is created.
- The agent's continuity checks are local: a joint restore of the store and
  its anchor log is not detected on the host, and recovery may then run an
  operation again whose effect survived. The fake executor recognises its own
  effect (by the placement) and reports the step done, never a definite
  failure; a manager that tracks the host's chain position narrows the rest.
- A run that recovery resumes, after a restart, has no request payload: the
  store never writes request bytes. The fake executor needs none; a real
  executor must resolve such a step by inspection only, or park it with its
  effect in doubt, and never perform an effect it cannot reconstruct
  (documented on `executor.Operation.Payload`). How a real executor parks a
  step and how the manager re-delivers the request for it is a follow-up.
- The re-enrolment freeze's crash points are tested in the store library
  only. Compaction runs in the agent process (see [Store size](#store-size));
  its crash point between batches is tested in the store library.
  The renewal's crash points (between stage and activation, and between the
  signer's switch to the new key and the promotion of the certificate) are
  tested on the agent process, with the activation stopped by a test hook.
- The host key is held by a separate signer process, but the signer is a
  digest oracle: `crypto/tls` hands it a digest, so it cannot check what it
  signs. A compromised agent process cannot exfiltrate the key or use it later,
  offline, but can still obtain signatures over digests of its choosing, online,
  and so can make host answers that verify. A host enrolled with a host answer
  key (development builds) signs its answers with that key in a separate
  process that never terminates TLS, which closes the TLS stack's signing path,
  but code running as the agent's user can still have well-formed answers
  signed by it (see [Host answer signer](#host-answer-signer-development-builds));
  a signed host answer is no stronger than the agent process that asks for it. The signer's rate limits bound how fast, not
  whether, and the handshake/answer split is declared by the agent, so it
  protects against outside floods only. The key's protection also assumes the
  attacker has not reached root or the signer's uid.
- Only the Provider's pods may reach the agent's port (a NetworkPolicy, and
  the port firewalled to the Provider's node address ranges: other pods on
  those nodes appear with the node's address, and a NetworkPolicy does not
  cover `hostNetwork` pods or the node itself). The pre-handshake throttle
  bounds the cost of a peer that can connect but authenticates nobody, and
  the signer's handshake budget is shared with every peer the throttle lets
  through.
- The agent's checks that it cannot read the key file (`access(2)`) are made
  at start-up and on reload, not continuously; a later change of the file's
  permissions is not noticed until then.
- The trust configuration's provenance is not proved: the agent checks only
  that the trust path is owned by root and that it cannot write it. Positive
  provenance (a verity-protected system extension or a signed bundle) is
  required before the agent leaves development builds.
- The clock floor is as hard to roll back as the store: a joint restore of
  the store and its anchor log is not detected on the host and restores an
  older floor too, and a power loss can lose the last minute or so of the
  floor's advance (see [The clock floor](#the-clock-floor)); repeated unclean
  fast reboots that each commit can leave the floor up to the wall clock plus
  5 minutes ahead.
- The shutdown unit is not ordered against the agent's unit; the order is
  decided when the agent runs real VMs.
- The release-artefact test checks the release workflow, the CI workflow and
  the `Makefile` only.
- A failed or missing clock floor (the latter when the store could not give
  the agent one, which also quarantines it) reads as no floor: the per-call
  check of the Provider's certificate, which uses the later of the host clock
  and a healthy floor, falls back to the host clock for reads, and every
  mutating call is refused (`clock_floor_unavailable`); grants are refused
  too. So while the floor is not OK, a rolled-back clock can re-admit an
  expired Provider certificate for read-only calls (`Hello`, `GetHostInfo`);
  nothing commits, and the answers say UNATTESTED.
- The provisioning marker is checked with `lstat` and then read with
  `O_NOFOLLOW`, not checked on the open descriptor; it holds no secret.
- `GetHostInfo` reports the component inventory but no CPU, memory or storage capacity, and the inventory is a detective control (see [Host inventory](#host-inventory)).
- Certificate renewal is served by development builds only (see
  [Certificate renewal](#certificate-renewal)). Revocation is enforced by the Provider, which stops routing to
  a revoked host (see
  [the Provider's inventory Secret watch](clustered-agent-provider-development.md#following-the-inventory-secret));
  the agent itself refuses an expired certificate at start, without opening
  its store, and a new enrolment restores it. Enrolment needs the manager
  side's flow by hand (copying files).
- The Provider identity CA is a development stand-in.
