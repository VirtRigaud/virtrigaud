# Operation grants: manager side (development builds only)

[`operation-grants-wire-shape.md`](operation-grants-wire-shape.md) describes the operation
grant messages in the provider contract. This page describes the manager-side code that
mints, sends and verifies them, following the operation-identity design of ADR-0016
(status: Proposed).

**It is development-only.** A release build has no grant signer, refuses the development
signer and enrolment flags, and refuses to send a signed operation. Only a Provider whose
`spec.type` requires operation identity (the development-only `cloudhypervisor` type, which
only a development build admits) gets signed operations; no bundled Provider type does, so
for every other Provider a manager, release or development, sends exactly the calls it sent
before, and writes none of the status fields or Secrets described below.

## How release builds are kept unchanged

| Lock | Where | Release build (no `virtrigaud_dev` tag) |
|---|---|---|
| No signer | `internal/operation/signer_release.go` | `operation.SignerCompiled` is `false`; the only signer, `DevSigner`, is not compiled in. `operation.LoadSigner` refuses any key file with `operation.ErrNoSigner` and never reads it. |
| Startup refusal | `cmd/manager/main.go` | `--dev-operation-signer-key-file` set: the manager logs `invalid --dev-operation-signer-key-file` and exits 1 before it connects to the cluster, like `--enable-dev-provider-types`. |
| No sending | `internal/transport/grpc/client_operation.go` | `NewOperationIdentityClient` and `Client.SendOperation` return `operation.ErrNoSigner` and send nothing. |
| Startup refusal | `cmd/manager/main.go` | `--dev-operation-enrolment-file` set: the manager logs `invalid --dev-operation-enrolment-file` and exits 1. |
| No host answers | `cmd/manager/main.go`, `internal/controller/host_answers.go` | Signed host answers are verified only against per-host agent enrolment (`--dev-host-enrolment-*`), which a release build refuses: the VirtualMachine controller has no host-answer state, so nothing is sent to a Provider that requires operation identity. |
| Startup refusal | `cmd/manager/main.go`, `internal/controller/dev_crash.go` | `--dev-crash-at` set: the manager logs `invalid --dev-crash-at` and exits 1; the crash hook is never armed. |
| Startup refusal | `cmd/manager/main.go`, `internal/transport/grpc/grantcapture_release.go` | `--dev-grant-capture-dir` set: the manager logs `invalid --dev-grant-capture-dir` and exits 1; nothing is captured. |
| Type-gated path | `internal/runtime/remote/resolver.go`, `internal/controller/virtualmachine_operation_identity.go` | Only a Provider whose `spec.type` requires operation identity gets an operation-identity client and the attempt-marker code path. Without a signer (every release build) such a Provider is not resolved at all: its VMs report `Ready=False/OperationSignerUnavailable` and nothing is sent. Every other Provider keeps its behaviour: no `operation_envelope`, no marker, no intent Secret. |

The tagged and untagged builds are both tested: `go test ./internal/operation/
./internal/transport/grpc/ ./internal/runtime/remote/ ./internal/controller/ ./cmd/manager/`
and the same with `-tags virtrigaud_dev` (the end-to-end controller specs against the
instrumented fake run only in the tagged build).

## Operation kinds

`internal/operation/kinds.go` holds the `OperationKind` table: each kind names one RPC,
its request message type and, for the four Power kinds, the fixed `PowerRequest.op`. A
test pins it to the proto descriptors and to the table in
[`operation-grants-wire-shape.md`](operation-grants-wire-shape.md#messages-and-enums).

The manager can send seven of the eighteen kinds as signed operations:
`Create`, `Delete`, `PowerOn`, `PowerOff`, `Reboot`, `ShutdownGraceful` and `Reconfigure`
(`contracts.OperationKind`). The other kinds (snapshots, clone, image prepare, export,
import, staged and landed disk deletes, owner transfer, hardware upgrade) have no signed
path: on a client in operation-identity mode they are refused with
`contracts.ErrOperationIdentityNotImplemented` and nothing is sent, signed or unsigned.

## Minting a grant

`operation.MintOperationGrant` builds a version 1 `GRANT_KIND_OPERATION` `GrantBody`:

- fields 1–8 and 10–17 from the attempt identity, the signer's `install_id` and
  `authority_generation`, and `intent_digest = SHA-256(digest_salt || request bytes)`;
- `expect_known` (18) false; fields 20–29 unset;
- `issued_at` (31) the manager's clock and `not_after` (30) five minutes later by default,
  at most one hour (defence in depth only).

Every counter (`authority_generation`, `Epoch.counter`, `attempt`) counts from 1;
`install_id`, `enrolment_id`, `binding_id`, `op_id` and `Epoch.holder` are 16 random
bytes; the digest salt is 32 random bytes. The minter refuses, before signing, anything the
verifier would refuse on its own, including request bytes that do not decode as the kind's
request type. The body is serialised once and the signature covers those exact bytes:
ECDSA P-256 over SHA-256, ASN.1 DER, with `signer_cert_chain` holding the leaf and its
path length 0 issuer. The trust anchor is never sent.

### Administrative grants of a placement delete

`operation.MintAdminGrant` builds a version 3 `GRANT_KIND_ADMIN` body for one host's part
of an approved recovery request (development builds only; a release build refuses it).
For a `placement_delete` the request (`AdminMintRequest`) carries:

- `Operation`: the placement and the operation the manager minted for it: `OpID` (16
  bytes, minted once and written in the request's `host_action` authority log record
  before any grant), `VMUID`, `BindingID`, `Kind` `DELETE` and `Attempt` 1 (a
  placeholder: the host assigns the attempt);
- `AttestationID`: the host's current attestation session (16 bytes; every other
  administrative action leaves it unset);
- `RecordDigest`: the SHA-256 of the body of the `host_action` record the `AdminRequest`
  carries in `authority_record`, whose `HostAction.placement_delete` names the same
  `op_id`, VM UID and binding, the `evidence_digest` of the host-signed evidence the
  manager acted on (with each answer's digest and signing enrolment:
  `placement_answer_digest`, `placement_enrolment_id`, `residue_answer_digest`,
  `residue_enrolment_id`), and `allow_running` (the approved request's
  `whenRunning: Stop`);
- `StoreID`: the host's operation store, as for every administrative grant; the grant's
  epoch must be the host's activated epoch.

The minter runs `grantverify.CheckAdminBody` before signing, so a placement delete
without its session or record digest, or naming another kind or attempt, is never
signed. The host verifies the record itself and refuses the grant without it (see
[Placement deletes](per-host-agent-development.md#placement-deletes)). The operation the
host admits records the record's digest as its `intent_digest`: its `OperationAnswer`s
carry it, so a manager compares an admin-origin operation's identity with the
`host_action` record that names its `op_id`, never with a request digest.

The placement delete executor (`internal/fencing/placementdelete_exec.go`) sends them, and
`controller.PlacementDeleteHost` delivers them:

- the record is written first, with the op_id drawn once for the request; every delivery
  of the request names that op_id and carries that stored record, with a fresh single-use
  nonce;
- a grant goes only to a host the manager holds in fencing mode, whose last verified host
  answer advertises agent API version 11 (`hostidentity.PlacementDeleteAgentAPIVersion`)
  or later, that completed its activation of the manager term's epoch under the record's
  enrolment (with every inherited page read), and whose host ledger adopted an attestation
  session: the grant's epoch is the term's (the host's activated epoch) and its
  `attestation_id` that session. Otherwise nothing is sent and the delivery is retried.
  The version is never trusted alone: an agent that answers `Admin` Unimplemented (a
  release build reports the same version) fails the request;
- the host's answer is verified as every administrative answer is (signature, enrolment,
  nonce and grant digest), and the executor asks the host about the op_id with a signed
  `TaskStatus` before every delivery. The request completes only when the host signs the
  operation `COMPLETED` with the record's identity (a `DELETE` of the VM UID and binding,
  under the record's enrolment, whose `intent_digest` is the record's body digest) and
  then signs the placement `DELETED` with `delete_op_id` equal to the op_id; the finished
  record then carries that answer's digest and signing enrolment
  (`deleted_answer_digest`, `deleted_enrolment_id`). The `notAfter` is read again
  immediately before every send. See
  [Placements of a gone VirtualMachine](fencing-recovery-requests.md#placements-of-a-gone-virtualmachine).

In the regulated recovery profile the record also carries the request's consumed
approver list (`HostActionPlacementDelete.approvals`), and a host whose trust directory
names the regulated profile (file `recovery-profile`) refuses the grant unless that list
proves two distinct approvers with valid approver signatures
([The regulated profile's approvals](fencing-recovery-requests.md#the-regulated-profiles-approvals)).

### Operation actions on a gone VirtualMachine

An `operation_reinspect` or `operation_release` grant names one operation's identity
(`op_id`, binding, VM UID, kind, attempt), which the host matches against its own record.
For a VirtualMachine that exists the manager reads it from the VM's attempt marker. For one
that is gone (the request's `parameters.operation.bindingID` set) there is no marker, and
the host action executor (`internal/fencing/hostaction_operation_gone.go`) reads it only
from the host's signed answers, through `controller.PlacementDeleteHost`:

- the VirtualMachine is read gone first (uncached, by name and in a paged cluster-wide list
  by uid);
- then, asked after that reading, the host's verified residue report must list the
  placement for the request's Provider (and owner, when recorded) held by an operation (the
  request's `opID`, or the one it reports), and the host's verified signed `TaskStatus`
  answer about that operation, asked under the host's **active** enrolment
  (`PlacementDeleteHost.HeldOperationAnswer`) and signed under the same enrolment and
  store, must record it `OUTCOME_UNKNOWN` for the request's VM UID and binding, with its
  kind and attempt number. Both answers are at most 2 minutes old;
- a release also passes for an operation the host records `ACCEPTED` or `EXECUTING` when this
  manager's term knows it stopped (`HostAnswers.inheritedAt`), the request names it, and the
  host's agent is of API version 12 or later
  (`internal/fencing/hostaction_release_stopped.go`). Its grant carries the record, and the
  conditions are checked again before every delivery. See
  [Left-over operations](fencing-recovery-requests.md#left-over-operations);
- the identity so read is written in the request's `host_action` record under that
  enrolment and store before any grant, with the SHA-256 of both signed answers and the
  times they verified (`HostActionOperation` fields 6 to 9, set only on such a record); every grant then names the record, never a
  status, exactly as for an existing VM. Except for a stopped operation, the grant's shape, its
  verification at the host and the agent's admission are unchanged.

A `placement_delete` judges a placement busy unless its busy operation is the request's
own Delete or one the host signs released: the executor asks the host about the busy
operation (same `HeldOperationAnswer`) and needs `FAILED_DIRTY` with the reason
`operation_release`, fresh, under the residue report's enrolment and store, for the
placement's VM UID and binding; the `placement_delete` record then names that op_id and the
answer's digest (`HostActionPlacementDelete.released_op_id`, `released_answer_digest`). That
is what the host's own admission requires (a released
operation admits a Delete of its VM and nothing else). See
[When the VirtualMachine is gone](fencing-recovery-requests.md#when-the-virtualmachine-is-gone).

## Sending: two phases

A client in operation-identity mode (`grpc.NewOperationIdentityClient`, development builds
only) implements `contracts.OperationSender`. It requires TLS with a verified server
certificate: a missing TLS configuration (plaintext), `Insecure`, or a prebuilt
configuration with `InsecureSkipVerify` is refused, because request bytes can carry secrets
and a grant seen on the wire stays valid until its `not_after`.

1. `BuildOperation` builds the request message of the kind (the same fields the unsigned
   method sends, with `operation_envelope` unset), serialises it once, draws the digest
   salt and checks that a grant could be minted. It sends nothing. A caller can persist the
   returned `PreparedOperation` before the first send. A routed request whose host is not
   the grant's host is refused.
2. `SendOperation` mints a fresh grant over the prepared bytes and sends the envelope on
   the kind's RPC, with **no other field of the outer request set**. Before signing it
   checks again that the bytes decode as the kind's request and that a routed request
   targets the grant's host, because a prepared operation may have been stored and
   reloaded since step 1. Whoever can write a stored prepared operation can therefore have
   the manager sign that kind of request, so such a store is part of the signing boundary. A re-send of the same
   `PreparedOperation` sends the same bytes and `op_id` under a new grant.

In that mode the unsigned mutating methods of `contracts.Provider` (`Create`, `Delete`,
`Power`, `Reconfigure`) refuse with `contracts.ErrOperationIdentityRequired` and send
nothing. Request bytes can carry cloud-init user data: they are never logged, and
`PreparedOperation` renders without the bytes or the salt through `fmt` (`String`,
`GoString`), `encoding/json` (`MarshalJSON`) and `log/slog` (`LogValue`).

## Verifying a grant

`operation.Verifier` is the verifier that a test fake and a later per-host agent share. It
pins trust anchors and the installation, Provider, host and enrolment it verifies for, and
refuses a call (the call is not performed) with a `*operation.Refusal` naming the reason and
the rule:

| Refused | Reason |
|---|---|
| No `operation_envelope` on the call | `IDENTITY_REQUIRED` |
| Another field of the outer request set beside the envelope, or unknown fields on it | `GRANT_MISMATCH`, answered as `INVALID_ARGUMENT` |
| A grant body over 64 KiB, a signature over 160 bytes or a certificate over 8 KiB (checked before anything is parsed) | `GRANT_UNAUTHENTICATED` |
| A request over 4 MiB | `GRANT_MISMATCH` |
| No grant; a chain that is not exactly a leaf and a path length 0 issuer chaining to a pinned anchor; a leaf without the grant-signing profile (below); an issuer without `keyCertSign`; a certificate that is not valid now; a key that is not ECDSA P-256; a signature that does not verify | `GRANT_UNAUTHENTICATED` |
| A leaf valid for longer than one hour and five minutes (rule `leaf_lifetime`); an issuer that names no authority generation, or a leaf that does not name the issuer's authority with the grant role (rule `generation_binding`; see [Generation binding](#generation-binding)) | `GRANT_UNAUTHENTICATED` |
| `authority_generation` below the verifier's minimum; an expired grant, one issued in the future, or one valid for more than one hour | `GRANT_UNAUTHENTICATED` |
| Unknown fields in the envelope, the grant, the body, any message nested in it, or the decoded request | `GRANT_MISMATCH` |
| An `UNSPECIFIED` or unknown `grant_kind` or `kind`; an unknown enum value anywhere in the body or the request; a grant kind other than `OPERATION` | `GRANT_MISMATCH` |
| `grant_version` 0 or not 1; field 26, 28 or 29 set; an administrative field (20–25) set | `GRANT_MISMATCH` |
| A counter that is 0; an identifier of the wrong length; an empty Provider, host or VM uid; a missing timestamp | `GRANT_MISMATCH` |
| Another installation, Provider, host or enrolment | `GRANT_MISMATCH` |
| An `authority_generation` or `install_id` other than the ones the issuer names (checked after the binding above, rule `generation_binding`) | `GRANT_UNAUTHENTICATED` |
| A kind that names another RPC or request type than the call; a request that does not decode as that type, carries an envelope of its own, or disagrees with the kind's fixed `op`; an `intent_digest` that does not match the request bytes | `GRANT_MISMATCH` |

The signature is checked before the body is decoded, and the body is never re-encoded.

**Replay and single execution.** The verifier is stateless: a verified envelope verifies
again until its `not_after`. Whoever executes operations must enforce single execution
itself, keyed on the grant's (`op_id`, `attempt`), never on the signature or the grant
bytes (a re-send of the same attempt carries a new grant). Signatures are accepted in
low-S form only (`s` at most half the curve order), so a signature has one encoding; the
development signer always emits that form. The caller acts only on the decoded request the
verifier returns.

**Grant-signing leaf profile.** The leaf must not be a CA, its key usage must be exactly
`digitalSignature` (no `keyEncipherment`, no `keyCertSign`), and it must carry **no
extended key usage at all**: a leaf with `serverAuth`, `clientAuth`, `anyExtendedKeyUsage`
or any other EKU OID is refused. The issuer must be a CA with path length 0 and
`keyCertSign`. A dedicated grant-signing EKU OID may replace the "no EKU" rule later.

### Generation binding

The authority generation is bound to the certificate chain. The path length 0 issuer
carries exactly one subject alternative name, a URI naming one generation of one
installation, and the grant-signing leaf names the same authority with the role `grant`:

```text
issuer: spiffe://<trust domain>/virtrigaud/authority/<install>/g<generation>
leaf:   spiffe://<trust domain>/virtrigaud/authority/<install>/g<generation>/grant
```

`<install>` is the 32 lowercase hexadecimal characters of the 16-byte `install_id`, and
`<generation>` a decimal number from 1 to 8388607 (2^23 − 1) without leading zeros. Any
other form (another scheme, a port, a query, upper-case hexadecimal, a DNS name or
e-mail address beside the URI, two URIs) is refused. A grant's `authority_generation` and
`install_id` must equal the ones the issuer names. A leaf certified by an older
generation's issuer therefore cannot claim a newer generation, so a verifier's minimum
generation (`VerifierConfig.MinAuthorityGeneration`, up to 2^23 − 1) retires every older
issuer's keys. The trust domain is checked for form and for agreement between the leaf
and its issuer only; agents do not compare it with their own yet.

The leaf is also refused when it is valid (`notAfter − notBefore`) for longer than one hour
and five minutes, whatever its issuer signed: the custody sets the grant-key lifetime to
one hour (see [Authority custody](authority-custody.md)), and the cap stops whoever holds
an issuer key from minting a long-lived grant key. Changing the cap needs a new agent
release.

**The grant anchor and the host-agent CA share nothing.** Leaf profiles alone do not keep
the two hierarchies apart: whoever holds the host-agent sub-CA key could otherwise issue a
leaf with no EKU that verifies as a grant signer. A development manager with per-host agent
enrolment therefore refuses to start when any certificate of its host-agent CA bundle
equals, shares a key with, or chains to its grant anchor, or the converse
(`hostidentity.CheckHierarchySeparation`). Use a grant anchor that is not, and does not
chain to, the host-agent sub-CA or any of its issuers.

## The development signer

`operation.DevSigner` (compiled only with `-tags virtrigaud_dev`) is a stand-in for real
custody of the grant-signing key. It loads an ECDSA P-256 anchor key and a 16-byte
installation id from the file named by `--dev-operation-signer-key-file`, makes a
self-signed anchor certificate from the key (stable for a key, so a verifier that pinned it
keeps verifying after a manager restart), and mints in-process ECDSA P-256 keys for a path
length 0 issuer and a one-hour grant-signing leaf, which it re-mints before they expire.
`authority_generation` is always 1, and the issuer and the leaf name it under the trust
domain `virtrigaud-dev.invalid` ([Generation binding](#generation-binding)). The key is
exportable by construction: never use it outside development. The custody signer
([Authority custody](authority-custody.md)) replaces it: the manager then holds no
long-lived key of the authority.

The key file is PEM with exactly two blocks, a PKCS#8 `PRIVATE KEY` (P-256) and a
`VIRTRIGAUD DEV INSTALL ID` holding 16 bytes:

```bash
umask 077
openssl genpkey -algorithm EC -pkeyopt ec_paramgen_curve:P-256 > signer.pem
{ echo '-----BEGIN VIRTRIGAUD DEV INSTALL ID-----'
  head -c 16 /dev/urandom | base64
  echo '-----END VIRTRIGAUD DEV INSTALL ID-----'; } >> signer.pem
```

The file must not be accessible to group or others (mode `0600` or `0400`); a Kubernetes
Secret holding it is mounted with `defaultMode: 0400`. A development manager started with
the flag loads the file, refuses a malformed one at
startup (without quoting it), and logs a warning that it is not for production use. The
signer signs the operations sent to Providers whose type requires operation identity.

## Capability gates

The transport client reads `GetCapabilitiesResponse` fields 31–34 into
`contracts.Capabilities` (`SupportsOperationIdentity`, `RequiresOperationIdentity`,
`SupportsFencing`, `RequiresFencing`). They are a Provider's unauthenticated claims: hints
that must match the protection the Provider's type requires, never a way to lower it.

- The required protection comes only from the Provider's immutable `spec.type`
  (`operation.RequiredProtection`): `cloudhypervisor` requires operation identity, every
  other type requires none. The client mode is chosen from it, never from the capabilities,
  and is part of the resolver's client cache key.
- A Provider whose type requires operation identity must advertise both
  `supports_operation_identity` and `requires_operation_identity`, and no fencing gate.
  Otherwise the Provider reports `Ready=False/OperationIdentityMismatch`, its VMs report the
  same, and nothing is sent to it (signed or unsigned) until it advertises a match. With a
  match and a signer loaded the Provider reports `Ready=True/OperationIdentityMatched`.
- Any other Provider that advertises any of the four gates reports
  `Ready=False/OperationIdentityMismatch` on the Provider only; its VMs are unchanged (they
  are never sent signed operations). Every bundled provider advertises none, so no other
  Provider gets a `Ready` condition from this.
- Fencing is not implemented: advertising either fencing gate is always a mismatch.

## Operation identity on VirtualMachines

For a Provider whose type requires operation identity, the VirtualMachine controller sends
a VM's `Create`, `Delete`, power operations (`PowerOn`, `PowerOff`, `Reboot`,
`ShutdownGraceful`) and `Reconfigure` as signed operations, and records each attempt before
it is first sent. Every other mutating operation on such a VM or Provider (snapshots,
clones, image prepares, migrations, adoption) has no signed path and is refused locally
before any RPC (see
[Operations with no signed path](#operations-with-no-signed-path)). The
operation-identity client also refuses every unsigned mutating call
(`contracts.ErrOperationIdentityRequired` or `ErrOperationIdentityNotImplemented`), so
nothing is ever sent unsigned.

### Kinds and their requests

| Kind | Asked for by | Request | Recorded once `Succeeded` |
|---|---|---|---|
| `Create` | a VM with no id, once placed | `CreateRequest` for the pending host, owner = the VM's UID | `status.id`, the confirmed placement, `Bound` |
| `Delete` | the VM's deletion | `DeleteRequest` for the VM's id, host and owner | the finalizer is released |
| `PowerOn` | `spec.powerState: On` while the VM is reported off | `PowerRequest`, `op` = `POWER_OP_ON` | nothing: the next Describe reports the state |
| `PowerOff` | `spec.powerState: Off` while the VM is reported on (or suspended) | `PowerRequest`, `op` = `POWER_OP_OFF` | as above |
| `ShutdownGraceful` | `spec.powerState: OffGraceful` while the VM is reported on | `PowerRequest`, `op` = `POWER_OP_SHUTDOWN_GRACEFUL` | as above |
| `Reboot` | no VirtualMachine field asks for it yet; the controller can send it | `PowerRequest`, `op` = `POWER_OP_REBOOT` | as above |
| `Reconfigure` | a CPU or memory change (class or `spec.resources`), after the same capacity and honest-result checks as for every clustered Provider | `ReconfigureRequest` for the VM's id, host and owner, with the desired configuration without cloud-init user data or metadata | `status.currentResources` = the CPU and memory the stored request asked for, written with `Terminal` |

Each power kind fixes its `PowerRequest.op` (the `OperationKind` table), and the grant names
the kind, so a host refuses a request whose `op` does not match its grant with
`GRANT_MISMATCH` (for example a `REBOOT` grant over a `SHUTDOWN_GRACEFUL` request; the
conformance case `identity.wrong-kind-refused`). When the controller loads a stored
intent, it also checks the request against the attempt: a power request must carry its
kind's `op` and name the VM's recorded id, its host and the VM's UID as owner; a
Reconfigure request must name the same and a CPU and memory size, and carry no user data
or metadata. A request that fails these checks is held as `OperationIntentTampered` and
not sent.

A signed `Reconfigure` leaves the VM's cloud-init user data and metadata out of its
desired configuration: no Provider's Reconfigure reads them (each reads the class's CPU,
memory and disk defaults, and the disks), so they are not copied into the intent Secret or
covered by the grant. The unsigned Reconfigure of every other Provider is unchanged.

A `Reconfigure` is bound to the exact resources it asks for: the grant covers the exact
request bytes, and once the attempt `Succeeded` the controller records the size from the
stored request, not from the spec as it is then. A synchronous answer is recorded as for
every clustered Provider: applied, applied to the persistent definition only
(`Reconfiguring=True/RestartRequired`, counted at the larger of the old and new size), or,
without the honest-result marker, not trusted (counted at the larger size). An answer with
a task records its honest-result and restart-required flags on the `Sent` marker
(`honest`, `restartRequired`, covered by the task tag), and they are applied the same way
when the task `Succeeded`. The size is written in the same status write as `Terminal`, so a
restart in between cannot lose it. A spec that changes while the attempt is in flight is a
new attempt once this one is over.

A power operation or `Reconfigure` can be asked for again after one `Succeeded` (the VM's
state or spec changed since); the next attempt of the same kind gets a new `op_id` and the
next attempt number, after a wait measured from the end of the previous one. The wait is
15 seconds, and doubles (at most 5 minutes) with each consecutive success of the kind that a
new attempt follows within 10 minutes; a request more than 10 minutes after the last success
waits not at all and starts the doubling again. The kinds are counted apart, so asking for
another power state starts its own count. So a guest that powers itself off again, or a
Provider whose Describe lags its task, cannot drive a fast loop of attempts. The count is
kept in the manager's memory, like its other pacing records: a manager restart only
shortens a wait. A `lastTransitionTime` in the future counts as now. While a repeat waits,
the VM reports `Ready=False/OperationRepeatSpaced`, whose message gives the time the next
attempt is sent, and the manager logs it at verbosity 1. A `Create` or a `Delete` that
`Succeeded` is never sent again.

A power or Reconfigure send that meets an unavailable host, a VM missing on its host or not
this VM's, or an owner that cannot be told is held as for every clustered Provider
(`HostUnavailable`, `VMMissingOnHost`, the owner-refusal holds), at their pace; the attempt
stays and is re-sent with the same `op_id`.

### One attempt at a time

At most one attempt of any kind is in flight (`Prepared` or `Sent`) per VM. Each reconcile
of a VM whose Provider requires operation identity first drives the attempt in flight, if
there is one, to its end (asking its host about its `op_id`, and re-sending it with the
same `op_id` and bytes only after the host signed that it has no record of it), and decides
nothing else until it is `Terminal`. Then:

1. a VM being deleted gets its `Delete` first; nothing else is started for it (a power
   operation or Reconfigure in flight when the deletion began is finished first, or
   superseded if it is held, below);
2. otherwise the reconcile decides as it does for every Provider: `Create` for a VM with no
   id, then the power state, then the size.

So a resize requested while a power-off runs waits until the power-off is over and is then
decided from the VM's state at that time; a deletion requested while a Reconfigure runs
waits for it and is then the next attempt. Not-performed outcomes and their backoff apply
per kind: while a power attempt waits out its backoff, the reconcile does not move on to
the size.

**A deadline on running power and Reconfigure attempts.** A `Sent` power or Reconfigure
attempt that its host keeps reporting running for more than one hour, measured from its
`Sent` transition (a `lastTransitionTime` in the future counts as now), is held as
`OperationOutcomeUnknown`: it is still asked about, and a Delete of the VM supersedes it
(below), except on a host in fencing mode. A `Create` or `Delete` attempt has no such deadline; see "An operation that keeps
running on its host" for what an operator can do.

**A Delete supersedes a held power or Reconfigure attempt.** An attempt in flight whose
outcome the controller cannot learn would otherwise block the VM's Delete for ever, and the
only ways out (orphan-on-delete, force-delete) leave the VM on its host. So, for a VM being
deleted, a power or Reconfigure attempt in flight that is held as `OperationUnknownToAgent`,
`OperationOutcomeUnknown`, `OperationIntentLost`, `OperationIntentTampered` or
`OperationStateLost` is written `Terminal` with outcome `Superseded`, a Warning event
`OperationSuperseded` names its kind, number and op_id, its intent Secret is kept in the
Provider's namespace as evidence while the VM exists (the sweeper removes it only once the
VM is gone), and the signed Delete follows. The VM is released only once that Delete is
confirmed. Whatever the superseded attempt did or still does, a confirmed Delete removes the
VM. A missed or unusable answer supersedes nothing: the host may still run the attempt, and
it refuses the VM's Delete meanwhile. On a host in fencing mode the attempt is superseded
only once this manager's term has taken it over, and never while the host signs that it still
holds it. If the manager restarted between superseding it and its end, no term would take it
over, and the host would refuse every Delete of the VM. The Delete follows by itself once the
host reports how the attempt ended. Nothing else supersedes a held attempt:

- a held or in-flight `Create` is never superseded: the Delete needs the VM's id, and a
  Create that may still run could create the VM after the Delete;
- a `Delete` is never superseded;
- a `PowerOff` or `ShutdownGraceful` never supersedes a held `PowerOn` or `Reboot`: the
  held operation could still run on the host after the power-off and leave the VM on while
  the operator reports it off. The held attempt keeps blocking power changes; deleting the
  VM, or the acknowledgement below for a `FailedDirty` outcome, are the ways forward.

**A withdrawn power operation is not delivered again.** When the host signs, under its
current enrolment, that it has no record of a power attempt in flight (`NO_RECORD`, so the
attempt is not running there and would be delivered again under the same op_id), and the
VM's `spec.powerState` (defaulted to `On`) no longer asks for it, the attempt is written
`Terminal`/`Superseded` instead, with the `OperationSuperseded` Warning event, its intent
Secret kept as evidence while the VM exists. That is a `PowerOn` of a VM now asked to be
`Off` or `OffGraceful`, or a `PowerOff` or `ShutdownGraceful` of a VM now asked to be `On`.
A `Reboot` recorded as requested is carried out, and the power state the spec asks for
follows it. A change between `Off` and `OffGraceful` does not withdraw a power-off, and a
power-off the VM's refused network attachments ask for is never withdrawn. Should a delivery
already in transit still run, the next Describe reports the VM's power state and the one
the spec asks for follows as a new attempt.

**Holds that clear within seconds are rechecked within seconds.** A VM held as
`OperationHostAnswerUnavailable` because the manager holds no epoch for its fencing Provider,
or because its host's agent is not attested in its host ledger, is woken when the Provider's
`FencingAuthorityHeld` condition turns `False` (or its epoch changes) and when the host
becomes ready to be sent operations again. Without a wake it is rechecked after 5 seconds,
then after about the age of the hold, at most every 5 minutes. Every other hold is rechecked
every 5 minutes.

### Signed host answers

For a Provider that requires operation identity the manager acts on what a host did only
through an answer the host's agent signed, for a request the manager made, and that
verifies against the manager's own state. The Provider relays answers; it cannot make one
mean something else. Every other Provider is unchanged: no request carries a nonce, and a
`host_answer` field is ignored.

**Where the trust comes from.** Per-host agent enrolment (`--dev-host-enrolment-*`,
[`host-agent-enrolment.md`](host-agent-enrolment.md)) is required. For each Host the
manager reads, from the Host's pins Secret in the enrolment namespace, its current
enrolment (the enrolment id, which grants name, and the Provider and installation it was
issued for) and its key pins; the host-agent sub-CA is the enrolment CA bundle. Grants are
issued under an identity-only epoch (counter 1, the install id as holder). The development
enrolment file (`--dev-operation-enrolment-file`) cannot be combined with enrolment (two
sources of trust for one host): a manager given both refuses to start. Without enrolment,
the VMs of such a Provider report `Ready=False/OperationHostAnswerUnavailable` and nothing
is sent; the enrolment file alone no longer lets anything be sent.

**How a read asks.** The transport client draws a fresh 16-byte nonce from `crypto/rand`
for each `TaskStatus`, `Describe` or `GetHostInfo` that asks for a signed answer (a failure
to draw one sends nothing). The nonce lives only on the stack of that call: it is compared
with the answer and dropped, never stored or re-used. A `TaskStatus` names the operation by
`op_id`, `op_enrolment_id` and `target_host_id` from the attempt's verified intent and
never carries a task reference. The client extracts the relayed `SignedBlob` from the
response field, or from the one `SignedBlob` detail of an error status; none, two or more,
an oversized one or one with unknown fields is no answer.

**What is checked** (`hostidentity.VerifyAnswer`, a pure function with no Kubernetes
import), in order, each failure being "no answer": sizes; no unknown field; the body type
is the one the RPC answers with; the signer certificate is one DER ECDSA P-256 certificate
with the agent certificate profile whose URI names are exactly the Host's URI identity
(`spiffe://<trust domain>/virtrigaud/host/<namespace>/<host>`) and one enrolment record; it
chains to the host-agent sub-CA for server authentication at the manager's clock; its key
is one of the Host's pins; the signature over the domain-separated body is a low-S, exactly
DER encoded ECDSA signature that verifies; the body decodes with no unknown field and no
undefined enum value in it or any nested message, is exactly the canonical (deterministic)
encoding of what it decodes to, and meets every field rule; the nonce is
the one drawn for this request; the Provider UID, host, installation and enrolment are the
manager's and the certificate's. The signature input is built by the same function the
agent signs with.

**Store continuity.** Per host, the manager keeps the last verified position of the host's
operation store and its last verified checkpoint, under the data key `store.json` of the
Host's pins Secret, written with the read `resourceVersion` (a concurrent write fails; it
never overwrites). A request names the position it holds; an answer whose store changed
under the same enrolment, whose sequence number went down, or whose chain head or
checkpoint differs from one the manager verified, holds the host: its VMs report
`Ready=False/OperationHostStoreRegressed`, nothing it answers is acted on, nothing new is
signed for it, and the Host reports `AgentStoreRegressed=True`. The hold is persisted with
the enrolment it happened under and ends only with a new enrolment. Positions are raised
after each verified answer and persisted at least every 30 s or 1024 commits, before an
attempt is first sent, on the first answer of each attempt that shows its record, on the
first verified host answer after the manager started, and always before a definite answer, or a `NO_RECORD` that
authorises a re-send, above the persisted position is acted on (a failed write is then no
answer). The store state is read uncached and a write conflict is retried. Writes are serialised
per host, a write another reconcile already made is not repeated, and after a failure a
host's writes are paced (1 s doubling to 1 min), so a failing API server sees about one
write per host per interval whatever the number of VMs. A hold whose
write fails is kept in memory and written again on every later read of the host, so a
manager restart never lifts it.

**Starting a manager with enrolment.** The `--dev-host-enrolment-*` flags exist only in
development builds: a release build refuses to start when any is set. A development build
with enrolment needs the development operation signer (`--dev-operation-signer-key-file`):
without it the enrolment configuration is refused (it needs the signer's install id), and
the start-up separation check refuses a signer that names no grant anchor. Each refusal
exits the manager with a log line naming the cause, so a crash loop on these flags means
one of them is missing or wrong.

**The host answer gate.** The Host controller's heartbeat (every 60 s) asks each Host of
such a Provider for a signed host answer and records whether it verified
(`AgentAnswerVerified`). The VirtualMachine controller signs nothing new for a host without
a verified host answer under its current enrolment younger than two heartbeats, from an
agent in state `READY` that implements grant version 1: such a VM reports
`Ready=False/OperationHostAnswerUnavailable`. The gate concerns new operations only;
attempts in flight are still asked about. `AgentAnswerVerified` follows the same lifetime:
it is `True` (reason `Verified`) only while the last verified host answer is younger than
two heartbeats (120 s), counted from the Host's `status.lastHeartbeatTime`, which a
heartbeat stamps in the same status write that records the verified answer. When a host
stops answering (it lost power, say), the condition stays `True` until that lifetime runs
out and then turns `Unknown` with reason `AnswerStale`; its message keeps when the last
answer verified and what it showed (agent state, store position). It is written once on
that transition, not on every failed heartbeat, and turns `True` again with the next
verified answer. A stale answer changes no VM: the host's VMs are neither stopped nor
deleted, and only new operations wait for a fresh answer. `False` keeps its meaning: the
host answered, but the answer was missing, failed verification or cannot be checked.
`Ready` is not derived from `AgentAnswerVerified` (a host that cannot be reached is
already `Ready=False`, reason `ProviderUnavailable`). The same heartbeat asks for the host inventory;
the Host is ready for placement only while the verified inventory is complete, recent and
allow-listed (`AgentInventoryVerified`, `ComponentsReady`; see
[`host-inventory-manager.md`](host-inventory-manager.md)). An answer without the
inventory is still used for this gate.

**Store capacity.** The same heartbeat asks the agent how full its operation store is
(`GetHostInfoRequest.store_capacity_version`). Each verified answer that reports it sets
the Host condition `AgentStorePressure`: `False/StoreCapacityOK` below three quarters of
the store's size threshold, `True/StoreNearlyFull` from there, `True/StoreFull` above the
threshold (the agent then refuses new operations `STORE_FULL`), with the sizes and the
recovery in the message. Once `True`, it is `False` again only below 70% of the threshold; an
`Unknown` or absent condition resets this.
A `Warning` event is emitted only when the severity rises. `NOT_MEASURED` gives
`Unknown/StoreCapacityNotMeasured`. An answer without the report from an agent older than
API version 4 leaves the condition absent, or `Unknown/StoreCapacityNotReported` once a
report was seen; a current agent's answer without it, or with an echo that differs from the
request, fails verification. A heartbeat without a verified answer keeps a `True` and turns
a `False` into `Unknown/StoreCapacityStale`. The condition is removed when the Host is no
longer polled for, or cannot be checked with, signed answers (its Provider no longer requires operation identity, is gone, is not clustered or does not implement `GetHostInfo`; the manager has no host answer verification configured, or the Provider's client cannot ask for signed answers; the manager holds no trust state for the Host (no Host or no current enrolment; a trust state that cannot be read for a moment counts as a failed heartbeat); the Host's store regressed; or the Host is revoked or its agent certificate expired). The condition does not gate anything: the agent's own
admission refuses work when the store is full. See
[`per-host-agent-development.md`](per-host-agent-development.md#store-size) for the levels,
the recovery and an alert recipe.

**State filesystem.** From agent API version 13 the same report also carries the free space
of the filesystem that holds the agent's state directory, and sets a condition of its own,
`AgentStateDiskPressure`: `False/StateDiskOK`, `True/StateDiskNearlyLow` below four times the
agent's reserve, `True/StateDiskLow` while the agent refuses new operations for it
(`STATE_DISK_LOW`), and `Unknown/StateDiskNotMeasured` when it is not known and the agent
accepts no new operation. When a ready agent cannot measure it, a `Warning` event tells that
too. The other event, stale and removal rules are those above, with
`StateDiskNotReported` and `StateDiskStale`, and it gates nothing either. See
[Free space on the state filesystem](per-host-agent-development.md#free-space-on-the-state-filesystem).

**What an answer about an attempt decides.** Only a verified answer from a `READY` agent
that binds to the attempt's verified intent (its `op_id` and enrolment, and for an answer
from a record its kind, attempt number, VM UID, binding and the digest of its exact request
bytes) is read:

| The host signs | Result |
|---|---|
| `ACCEPTED`, `EXECUTING` | in flight; the one-hour deadline of power and Reconfigure attempts applies |
| `COMPLETED` | `Succeeded` |
| `FAILED_CLEAN` | `FailedClean` (not performed; a new attempt after the backoff) |
| `RETIRED` under the host's current enrolment | `Retired` (not performed) |
| `RETIRED` or `NO_RECORD` under an earlier enrolment | held as `OperationOutcomeUnknown`; never re-sent (a development-build manager with a host ledger closes a `NO_RECORD` under a frozen enrolment `Retired`, see below) |
| `FAILED_DIRTY` | `FailedDirty`, held |
| `OUTCOME_UNKNOWN` | held as `OperationOutcomeUnknown` (on a host in fencing mode, an approved `operation_reinspect` or `operation_release` recovery request can settle it: [Operations held with their outcome unknown](fencing-recovery-requests.md#operations-held-with-their-outcome-unknown)) |
| `NO_RECORD` under the current enrolment | the same `op_id` is re-sent under a fresh grant, then asked about again (a development-build manager with a host ledger retires it instead when the attempt is one its ledger retires, see below) |
| `UNKNOWN_TO_AGENT` | held as `OperationUnknownToAgent` |
| an agent state other than `READY` | nothing is concluded (`QUARANTINED` holds) |
| no verified answer (stripped, replayed, foreign, about another operation) | `Ready=False/OperationAnswerUnverified`; asked again |

**Host ledger (development builds).** For a host whose ledger a development-build
manager with host ledger keys drives, only answers from the ledger's adopted session
count, and a `NO_RECORD` can close an attempt `Retired` (see
[Manager driver](operation-grants-wire-shape.md#manager-driver-development-builds)):

| The host signs, in the ledger's adopted session | Result |
|---|---|
| `NO_RECORD` under the current enrolment, no ledgered receipt, the attempt continuous with the ledger | a retire-if-unknown grant; on `APPLIED` the attempt closes `Retired` (`never_received`) and a new attempt follows after the backoff |
| `NO_RECORD` under the current enrolment, the receipt counts as ledgered | re-sent with `expect_known`; never retired |
| `NO_RECORD` under the current enrolment, the attempt not continuous with the ledger | never retired; re-sent as above |
| `NO_RECORD` under a frozen earlier enrolment, no ledgered receipt, the attempt continuous with the ledger (the earlier enrolment among the generation's) | `Retired` (`unknown_to_frozen_enrolment`), without a grant |
| `NO_RECORD` with a recorded receipt whose tag does not verify | held as `OperationStateLost` |
| a store quarantined on a retirement (a trace or witness of an unknown operation) | the host and the VM held as `OperationOutcomeUnknown` |
| any answer about an attempt prepared under a store a new store replaced | held as `OperationOutcomeUnknown` (`store_lost`) |

"Continuous with the ledger" reads the host ledger (store and generation) that the
attempt's authenticated intent records. The manager records it for every attempt it
prepares for a host it signs at grant version 2 or, for a host in fencing mode, at grant
version 3: both are sent only while the host is attested in the ledger's adopted session.
An attempt whose intent records no ledger (one prepared by an earlier manager, or for a host
the ledger does not drive) is never continuous: it is never retired, never closed by the
frozen-enrolment rule and never held as `store_lost`; it keeps the rules of the table
above. A host in fencing mode records no receipt (see
[Fencing activation](fencing-activation.md#not-implemented-yet)), so its attempts never
count as ledgered, and its retirements are signed at grant version 3 under the term's
epoch, once the host has activated it.

The answer to a send, success or refusal, never decides an attempt, whatever its reason:
a refusal of a mutating call carries no signed answer, and a grant or Provider refusal is
definite for that delivery only. The send only records, on the `Sent` marker, the task
reference, the provider's VM id of a Create and the flags of a Reconfigure (bound to the
attempt by its task tag). A Create the host signed `COMPLETED` whose id the manager never
received is delivered once more with the same `op_id` (the host answers a known `op_id`
from its record) to learn it. Every grant is minted by the send that carries it: the
manager never stores, caches or re-sends a grant. Each closure on a signed answer writes a
log line with the whole signed answer and an event `OperationSignedOutcome` with its
SHA-256, the signer's key pin, the chain position, the enrolment and the op_ids.

### Attempt markers: `status.operationAttempts`

`VirtualMachine.status.operationAttempts` holds at most one entry per operation kind (a
list keyed by `kind`, at most 18 entries): the latest attempt of that kind. Each entry has
the attempt number (counting from 1), its random `opID` (32 hexadecimal characters), the
`bindingID` and `hostID` it was issued for, its `phase`, and, once Terminal, its `outcome`
and the Provider's `outcomeReason` and `taskRef`; a Create answered with a task also
records the VM `id` the Provider answered, with `Sent`. `status.placement.bindingID` identifies
the VM's placement; it is drawn with the VM's first Create attempt on its host, written in
the same status write, and unchanged by re-sends. Neither field is ever written for any
other Provider, and neither carries request bytes, a salt or a digest.

| Phase | Meaning |
|---|---|
| `Prepared` | The attempt's identity and exact request are stored. It may or may not have been delivered. |
| `Sent` | The attempt was delivered at least once (whatever the Provider answered); its outcome is not known yet. |
| `Accepted` | `Sent`, plus the host agent's verified receipt for the attempt (see below). Written only by a development-build manager with a host ledger; a manager drives it exactly as `Sent`. |
| `Terminal` | The host signed the outcome: `Succeeded`, `FailedClean`, `FailedDirty` or `Retired`; or, for a held power or Reconfigure attempt of a VM being deleted, `Superseded` (its outcome is unknown; see "One attempt at a time"). `Cancelled` and `Rejected` are no longer written for these Providers (there is no signed answer for them). |

Two more fields of an entry belong to the host ledger protocol (see
[Manager driver](operation-grants-wire-shape.md#manager-driver-development-builds));
only a development-build manager with a host ledger writes them, and nothing in them
can let an operation through (a receipt can only make a re-send more cautious):

- `receipt`: where the host's agent accepted the attempt: `storeID` (32 hexadecimal
  characters), `seq` (at least 1), `head` (64 hexadecimal characters), `attestationID`
  (32 hexadecimal characters) and `receiptTag`, an HMAC-SHA256 tag (64 hexadecimal
  characters) under a manager key over a message that starts with the
  domain-separation prefix `virtrigaud.io/operation-receipt/v1` and a zero byte. Every
  field is required once a receipt is written.
- `ledgerGeneration`: for display only, the generation of the host's ledger the attempt
  was prepared under (at least 1). The value the manager acts on is the one covered by
  the attempt's authenticated intent, never this field.

Every marker write is a JSON Patch on the status subresource whose `test` operations
require the markers (and, where written, `status.placement` and `status.id`) to be exactly
as the reconcile read them. A write that fails sends nothing. The order of one attempt is:

1. Decide: a new attempt only when no attempt of any kind is in flight for the VM, and the
   latest attempt of the kind ended not performed (`Retired`, `FailedClean`, `Cancelled`,
   `Rejected`) and its backoff (15 s doubling per attempt, at most 5 min) is over, or, for
   a power kind or `Reconfigure`, `Succeeded` and the same wait is over, or there is none. The
   `op_id` and digest salt are drawn once.
2. Persist: the intent Secret (below), then the `Prepared` marker.
3. Transmit: the stored bytes under a freshly minted grant, then `Sent`. A re-send sends
   the same bytes with the same `op_id`, only after the host signed that it has no record
   of it; a host answers a known `op_id` from its record and never executes it twice.
4. Close: `Terminal` with the outcome the host signed, then the intent Secret is deleted (a
   Delete's is kept until the finalizer is released, and the latest Create's, when it was
   not performed, is replaced by a redacted intent kept while that Create is the latest;
   see "Intent Secrets"). A successful Create writes `Terminal`,
   `status.id`, the confirmed placement and the size it asked for
   (`status.currentResources`) in one status write.

A VM's finalizer is released once a Delete attempt is `Terminal/Succeeded`, or when no
Create of the VM was ever performed: it has no Create attempt and no binding, or its latest
Create is recorded not performed, no id is recorded, and the host signs that again, now,
for that Create's `op_id` from its redacted intent (`FAILED_CLEAN`, or `RETIRED` under its
current enrolment); otherwise the VM is held as `OperationStateLost`. A Delete recorded
`Succeeded` that the reconcile which recorded it did not release (a restart in between, or
an edited status) releases the finalizer only when its intent Secret authenticates and
matches it and the host confirms it again with a fresh signed answer (below). A Delete
waits for any attempt in flight. Orphan-on-delete works as for every Provider. So does
force-delete, except that it waits, with a bound, while the next answer of the host may still
settle the VM (next).

**An operation that keeps running on its host.** A per-host agent does not end an operation
that waits for something only the host can restore, such as a vmm helper that does not
answer ([details](per-host-agent-development.md)): the host keeps signing it `EXECUTING`.
Two minutes after the delivery, a VM being deleted reports
`Ready=False/OperationStillExecuting`. The message says when the attempt was sent and whether
its host's receipt is recorded (`Accepted`; a `Sent` attempt may never have reached the host),
why the VM's Host is not
Ready if it is not (condition reasons only), and when a force-delete is honoured. The same
reason is used for an operation the host refused and never took. When the host has signed
that it holds no record of it, and either its last verified report shows a full store or a
state filesystem that is low or not measured, or it signed that it does not retire the
operation (`store_busy`), the message says that the host had not taken it when it last
answered, why, and what to do, and warns against a release instead of offering one. It
stops saying so once the host signs a record of the operation or a quarantine of its store. The message never rests on the refusal
itself, which is not signed, and it changes nothing about when a VM is released. The ways
out:

- **Repair the host.** The operation goes on by itself; nothing needs to be sent again.
- **`virtrigaud.io/orphan-on-delete=true`** releases it at once, as always.
- **`virtrigaud.io/force-delete=true`** releases it later, depending on what the host runs.
  The message says when:

  | The host still runs | Force-delete is honoured |
  |---|---|
  | the VM's Delete | 20 minutes after its delivery: the agent's deadline for one step of a Delete (15 minutes) and a margin of 5. A Delete has four steps, so a healthy one can take longer |
  | a Create | once the Host's `ComponentsReady` condition has been `False/ComponentUnhealthy` for 20 minutes and the Create was delivered 20 minutes ago; otherwise 24 hours after its delivery |
  | a power operation or a Reconfigure | as for a Create, but one hour after its delivery at the latest. On a host that is not in fencing mode, it is then held as `OperationOutcomeUnknown`, the VM's Delete supersedes it and is sent, and the first row applies to that Delete |

  A Create or power operation is waited for because the signed Delete can follow only when it
  has ended. A release before that sends no Delete, and the host leaves a running guest
  nobody manages. A healthy Create may take long (an agent allows about an hour for the
  default image size cap, and more for a larger one), so the manager does not take a long
  Create for a stuck one. The 24 hours are a last resort, longer than an agent's Create
  deadline for images of up to about 2 TB.

  Neither short wait proves that the operation is stuck:

  - `ComponentUnhealthy` covers more than a host helper that does not answer: also a digest
    mismatch, an unexpected system extension, a failed self-test or a digest limit. A long
    image download goes on meanwhile. A force-delete after 20 minutes of it can release a VM
    whose Create still finishes, as a running guest nobody manages. Look at the Host's
    `ComponentsReady` message first.
  - A Delete released early is at the host already, which finishes it. The VM's address
    claims stay `Orphaned` until a `claim_release`. This does not hold for a Delete the
    host refused because its store is full or its state filesystem is low on space
    (`STORE_FULL`, `STATE_DISK_LOW`): it counts as delivered too, but the host never took
    it, so a force-delete leaves the guest running. Free space instead
    ([Free space on the state filesystem](per-host-agent-development.md#free-space-on-the-state-filesystem)).

  After the manager restarts or another replica leads (host-scoped fencing), a force-delete
  is not honoured until the new term has taken the operation over, as long as the host
  answers. A release before that would leave the operation stopped at the host (below). For
  the same reason no Delete, plain or forced, supersedes a power operation before the
  takeover: the host would then refuse every Delete of the VM. The message says so, with and
  without a force-delete. This wait has no time limit, and only `orphan-on-delete` ends it when
  the takeover cannot happen. That is so for a Create or Delete whose stored request (its
  intent Secret) is lost or does not verify when the new term begins, and for a Create or
  power-on whose networks are no longer authorised.

**A missed answer releases nothing.** An answer the manager cannot use says nothing about the
operation: a dropped connection, an agent that restarted and is not attested again yet, a
poll that overlaps the host's heartbeat, an answer that does not verify, a Provider being
rolled out. A force-delete then waits as if the host had answered that the operation still
runs. The condition and the time it announces stay the same. The times are read from the
delivery of the operation, the VM's deletion and the Host's conditions, so a restart of the
manager moves a time only if it would come within the 5 minutes below. Two times
are not stored. A restart starts again the time since when the host holds no record of a
Create. It also forgets when a force-delete was set after the deletion, so the release that was
announced can come earlier; a Delete that was not delivered still gets at least 5 minutes in
the new process.

- **A host that is gone** ends the wait sooner. The evidence is its Host's
  `AgentAnswerVerified` condition: once it has not been `True` for 20 minutes, a force-delete
  releases the VM. The 20 minutes count from the delivery of the operation, or from the
  deletion when only the Delete is left, at the earliest, and from the host's last signed
  answer about the operation. The condition leaves `True` about two minutes after the last
  verified answer, so a host that died is given up about 22 minutes after it last answered.
  A change between `False` and `Unknown` starts the 20 minutes again. The message says since
  when no answer verifies.
- <a id="a-host-whose-operation-store-was-lost"></a>**A host whose operation store was lost
  while its agent ran** (a failed write, `io_error`) is not gone. It signs that it is
  `QUARANTINED`, so its `AgentAnswerVerified` stays `True`, but until the agent is restarted it
  gives no signed answer about an operation
  ([details](per-host-agent-development.md#start-up-order)). A force-delete then waits longer
  than on a host that is silent. For an operation in flight, counted from its delivery:

  | In flight | The store was lost, the agent still runs | For comparison: the host is silent |
  |---|---|---|
  | a Create | 24 hours | about 20 minutes |
  | a Delete | 20 minutes | 20 minutes |
  | a power operation or a Reconfigure | 1 hour | about 20 minutes |
  | any of these, in fencing mode, while the manager's term does not cover it | no time limit | about 20 minutes |

  Such a Host's `ComponentsReady` is `False/AgentNotReady`, so the shorter wait for an unhealthy
  component, above, does not apply. The term does not cover an operation when the manager restarted, or another replica
  leads, after the operation was sent: the quarantined host activates no new term.

  The times for a silent host also count from when it became silent, if that is later.

  **Restarting the agent** ends the wait for a Create or a Delete at once, if the quarantined
  store can be read: the agent then signs `QUARANTINED` about the operation too. A power
  operation or a Reconfigure is then superseded by the VM's Delete, which cannot be sent to a
  quarantined host, so a force-delete is honoured 20 minutes later. In the last row nothing
  supersedes a power operation or a Reconfigure, before or after a restart of the agent: only
  `virtrigaud.io/orphan-on-delete=true` ends that wait.
- **A Host that is being deleted** loses its enrolment first. No answer of it ever verifies
  again and no Delete can be signed for it, so a force-delete then releases the VM at once.
  Delete its VMs before the Host. A host that has no Host object any more counts as silent
  from the last signed answer about the operation.
- **A Delete that could not be sent yet** (the host is not attested, its last verified
  answer is too old, or the manager or the Provider is not set up for signed operations) is
  waited for until 20 minutes after the VM's deletion, after the last other operation the
  Delete had to wait for, or after the force-delete was set, whichever is last. The same holds
  for a Delete the host did not perform, which is tried again until then, and for a Create or a
  Delete that is recorded as over but that the host does not confirm now. When the host has been
  silent for long, 5 minutes after the force-delete was set are enough.
- **A Create the host holds no record of** is delivered again, and counts as delivered to a
  host that may run it. While something keeps the manager from delivering it (its Host is not
  Ready, its address claims cannot be read, its networks are not authorised now), a
  force-delete releases the VM 20 minutes after the host first signed that it holds nothing of
  it.
- **A power operation or Reconfigure in the way** lets the signed Delete go when it ended, and
  is superseded when its outcome cannot be learned (above). A force-delete releases the VM
  without its Delete only at the bounds of the table above.
- **A Create that ended dirty** is followed by the signed Delete. The host decides whether it
  takes it; if it refuses, the VM is released at the bound of a Delete.
- **After a manager restart** every wait above lasts at least until the new process has
  handled deletions for 5 minutes. While the manager was down, nobody updated the Host's
  conditions and nobody tried the Delete, however old both are. A manager that keeps
  restarting within 5 minutes never ends a wait: use `orphan-on-delete`.

**What releases at once.** Only a hold with one of these causes. The Ready reason alone does
not tell: `OperationOutcomeUnknown`, for example, is also reported after a timeout.

| Evidence | Why nothing can change it |
|---|---|
| The host signs now that the outcome is unknown, that it does not know the operation, or, in an answer about the operation, that its agent is quarantined (a Create or a Delete; a power operation is superseded instead). A signed `QUARANTINED` about the host alone is not such an answer ([a host whose operation store was lost](#a-host-whose-operation-store-was-lost)) | it runs nothing of the operation any more |
| The host signs now that a Create or Delete sent under an earlier enrolment is retired | it never runs again. The host may have lost the record of a step it had begun, so a guest may be left there: check the host |
| The host signs now that the Create was not performed | nothing of it runs or will run |
| The VM's Delete ended `FAILED_DIRTY` | the host takes no other Delete of the VM |
| The store that held the operation was replaced | what it did cannot be learned |
| The VM's status records a VM but no Create that made it | no Delete may be signed for it |
| The host is revoked, or its Host is being deleted and its enrolment is gone | neither can be undone, and nothing can be signed for it |
| The VM's status names no host, or another Provider than the VM | there is nowhere to send a Delete |

A timeout, a spent number of deliveries, a missing report, a failed read (an object that is
not found included), an unsigned refusal and a missing setting never release at once: they
may pass. A replaced store, and a status without the Create, also wait for the manager's term
when an operation is in flight (above).

The price is that a force-delete on a dead host is not immediate. A partitioned host may
still run the VM and finish its Create, so the manager gives it time to come back. If you
know that the host is gone, or do not want to wait, use `orphan-on-delete`.

A release this way keeps what every force-delete or orphan keeps: the
`VMLeftOnHypervisor` event (force-delete), the intent Secret until the sweeper removes it,
and the VM's sent address claims, `Orphaned`. It changes nothing at the host, which still
holds the operation:

- **The host finishes it later.** That is safe. Everything the operation touches (VMM,
  cgroup leaf, uid, disks, TAPs, records) is keyed by the VM's UID and binding, so a new VM
  of the same name, on the same host or another, is another VM. The old VM's addresses stay
  taken meanwhile. A finished Delete lets the host sign the placement `DELETED`, on which a
  `claim_release` releases the claims.
  A finished Create leaves a running VM that nobody manages: remove it with a
  `placement_delete` recovery request (a host in fencing mode), or by hand.
- **A new manager term begins first** (host-scoped fencing: the manager restarts or another
  replica leads). The host runs the operation's next step only after the manager adopts it,
  and the manager adopts only operations of a VM that still exists. So the operation stops
  where it is, the guest may keep running, and the placement stays busy. The Host's
  `HostResidue` condition then names the operation. End it with an approved
  `operation_release` that names its `opID`, then remove the placement with a
  `placement_delete`: see
  [Left-over operations](fencing-recovery-requests.md#left-over-operations). It is less work
  to repair the host before releasing such a VM, and not to restart the manager before the
  host has finished the operation.

### Delete: an absent VM never releases the finalizer

For every other Provider, a Delete answered "not found", or an owner-checked Describe that
reports the VM absent after a Delete task's outcome is unknown, releases the finalizer
([`task-status-outcomes.md`](task-status-outcomes.md)). For a Provider that requires
operation identity it never does: "no such VM" is an unsigned claim that a misrouted,
restored or misbehaving host can make about a VM that still runs. The finalizer is
released only by:

- a confirmed Delete: the host signs, for a request the manager made, that the Delete's
  `op_id` is `COMPLETED`, or that the VM's placement is `DELETED` (a tombstone written by
  the Delete that completed on that host, bound to the VM's UID and binding);
- no Create of the VM ever performed, its not-performed outcome signed again (above);
- orphan-on-delete or force-delete.

A Delete attempt its host released on an approved `operation_release` recovery request
(signed `FAILED_DIRTY` with the reason `operation_release`) is followed by a new Delete
attempt; every other dirty Delete stays held.

A `DELETED` answer that names another Delete of the same placement on that host releases
the finalizer too (only a Delete the manager signed for that placement can have written
it); the current attempt is closed `Succeeded` only when it names the current attempt's
`op_id`. A task status, a re-send, a `Describe` that finds no VM, a signed `NO_RECORD` of
the Delete or of the placement, and any answer from an agent that is not `READY` never
release the finalizer.

So:

| The host or Provider answers | Result |
|---|---|
| the Delete with "not found" or "not this VM's owner" (`NotFound`, `VM_NOT_OWNED`) | nothing is concluded; the host is asked about the Delete's `op_id` and the VM's placement |
| a signed `UNKNOWN_TO_AGENT` or `OUTCOME_UNKNOWN` of the Delete, and no signed `DELETED` placement | held; no new Delete attempt |
| a signed `FAILED_CLEAN` or current-enrolment `RETIRED` of the Delete | a new Delete attempt after the backoff (never a release) |
| nothing, because the VM's Provider is gone, and a Create of the VM was or may have been performed | held as `OperationDeleteUnconfirmed` |

No unsigned Describe is used to decide a release; the signed one asks about the placement
of the verified Delete intent (its VM UID, binding and host), never about
`status.placement`.

### Operations with no signed path

For a Provider that requires operation identity, these are refused locally, before any RPC:
nothing is sent, signed or unsigned. The VMSnapshot, VMClone, VMMigration and VMAdoption
controllers refuse before they resolve a Provider client at all; the VirtualMachine
controller (image prepare, snapshot revert) has already resolved the VM's
operation-identity client, which it needs for the signed lifecycle, and sends nothing on
it for these.

| Operation | Refused by | Where the refusal shows |
|---|---|---|
| VM snapshot create, delete | VMSnapshot controller | the VMSnapshot's `Ready=False/OperationIdentityUnsupported` |
| Snapshot revert (`spec.snapshot.revertToRef`) | VirtualMachine controller | the VM's `SnapshotReverted=False/OperationIdentityUnsupported` (and `Ready=False`); power and size are still reconciled |
| Image prepare (a VM with `spec.imageRef` on a Provider that advertises image import) | VirtualMachine controller | the VM's `Ready=False/OperationIdentityUnsupported`; the VM is not created |
| Clone | VMClone controller | the VMClone's `Ready=False/OperationIdentityUnsupported`, phase `Pending`; no target is created |
| Migration (snapshot, disk export and import, staged and landed disk deletion), when its source or target Provider requires operation identity | VMMigration controller | the VMMigration's `Ready=False/OperationIdentityUnsupported`; its phase does not advance |
| Adoption (owner transfer) | VMAdoption controller | the Provider's `status.adoption.message` |

Each refusal has a fixed message and records one Warning event with reason
`OperationIdentityUnsupported` when it begins. The hardware upgrade kind has no manager
call at all. The Provider client refuses the same calls again
(`contracts.ErrOperationIdentityNotImplemented`) as a second lock.

**Task binding.** When an attempt is recorded `Sent`, the controller also records
`taskTag`: an HMAC-SHA256 under the intent key, with its own domain-separation prefix
(`virtrigaud.io/operation-task/v2` and a NUL byte), over the attempt's op_id, kind and
number, the VM's UID, the task reference and a Reconfigure answer's honest-result and
restart-required flags. (Version 1 covered the first five fields; a version 1 tag does not
verify.) A task reference is polled, or used to
confirm a Delete, only when its tag verifies and no other marker of the VM names the same
reference; otherwise the VM is held as `OperationStateLost` and nothing is polled or
sent. So copying the Create's task reference into the Delete marker, editing a task
reference, stripping its tag or reusing another attempt's tag cannot release a VM.

The markers are not signed or authenticated: anyone allowed to write
`virtualmachines/status` can edit them (the bundled editor and admin roles grant only
`get` on it). The controller holds the VM on the edits it can detect: a removed Create
marker; an id, a confirmed host or a `Bound` placement without a successful Create
marker; a Delete recorded `Succeeded` that its intent and the Provider do not confirm
(`OperationStateLost`). It cannot detect every edit: a principal with status write access
that also rewrites the placement and conditions consistently can still cause a duplicate
Create, or, by removing the Create marker and the binding, id and confirmed host, a
release without a Delete. The task reference itself is bound (above), but `TaskStatus`
is not yet bound to an op_id on the wire: the host answers for whatever task reference it
is asked about. The host's own de-duplication of a VM's operations, and a host-side
binding of tasks to operations (a follow-up for the agent contract), are the backstop.

### Intent Secrets

The exact request bytes of each attempt in flight (they can carry cloud-init user data)
and its digest salt are kept in a Secret, never in the VM's status:

- name `vrtg-op-<opID>`, type `virtrigaud.io/operation-intent`, in the Provider's
  namespace, owned by the Provider (garbage-collected with it);
- labels `virtrigaud.io/operation-intent: "true"`, `virtrigaud.io/vm-uid`,
  `virtrigaud.io/operation-kind` and `app.kubernetes.io/managed-by: virtrigaud`;
  annotations naming the VM's namespace and name;
- data `request` (the exact serialised request), `salt`, `identity` (the attempt's grant
  identity) and `tag`;
- immutable (written once).

It is written before the marker leaves `Prepared` and deleted once the marker is
`Terminal`.

**Redacted intents.** The intent of a Create that its host signed not performed is still
needed: before the VM is released without a Delete, the host is asked about that Create's
`op_id` again, which needs its identity and intent digest, never its request. So when such
a Create goes `Terminal`, the manager writes a redacted intent and deletes the full one:

- name `vrtg-opr-<opID>`, same type, labels, annotations and owner (the Provider) as the
  full intent, all taken from the authenticated intent, the VM and the Provider, never
  copied from another read of the Secret;
- data `identity`, `salt`, `digest` (SHA-256 of the salt and the exact request bytes) and
  `tag`, and no `request`: the request bytes, cloud-init user data included, are gone;
- `tag` covers the same metadata and the identity, salt and digest under its own domain
  (`virtrigaud.io/operation-intent-redacted/v1` and a NUL byte), so a redacted intent never
  verifies as a full one, nor the converse; an edited field is refused as tampered.

The redacted Secret is written first, then the full one is deleted with the UID and
`resourceVersion` of the read that authenticated as preconditions. On a conflict the full
Secret is read and authenticated again; a Secret that does not authenticate is never
deleted (it is kept as evidence) and never redacted. An intent
Secret is immutable, so this is the only safe order: a crash in between leaves both, and the
next reconcile of the VM finishes the redaction; nothing is lost. A manager checks each
such redaction once per process (so a settled VM costs no Secret reads), which also
finishes a redaction interrupted at any time before. A redacted intent is
read only to ask the host about the attempt (its digest binds the answer); it can never be
sent: a re-send needs the full request, and an attempt in flight whose full intent is gone
is held as `OperationIntentLost` without sending anything. The sweeper removes a redacted
intent once a later Create replaces that marker or the VM is gone.

**A blocked redaction.** If a Secret already at the redacted name is not this attempt's
(it does not authenticate, or names another digest), the full intent itself does not
authenticate, or the full intent is not gone after its delete (a finalizer holds it under
a deletion timestamp, with its request bytes), the redaction is not done, the full intent
is kept and tried again on the next reconcile, and a Warning event
`OperationIntentRedactionBlocked` on the VM names both Secrets (never their content), once
per attempt. To recover, inspect both Secrets in the Provider's namespace, delete the wrong
`vrtg-opr-<opID>` Secret, or remove the finalizer that holds the full intent (or, for a
full intent that does not authenticate, treat it as a tampering incident), and the next
reconcile redacts. The manager keeps one in-memory redaction entry per VM, dropped with
the VM.

**Deleted bytes.** Deleting a Secret, full intents included, does not erase its bytes at
once: they stay in etcd until compaction and in any etcd backup taken meanwhile. In
regulated deployments, enable encryption at rest for Secrets and control the retention of
etcd backups. The bytes are never logged or put in an event or condition. A request larger
than 768 KiB is not stored: the VM is held as `OperationRequestTooLarge` and nothing is
sent.

**Authentication.** `tag` is an HMAC-SHA256 over a domain-separated encoding (prefix
`virtrigaud.io/operation-intent/v1` and a NUL byte, then each field length-prefixed) of
the Secret's namespace and name, the VM's namespace, name and UID, the operation kind,
and the exact identity, salt and request bytes. The key never leaves the manager: the
development signer derives it with HKDF-SHA256 from its anchor key under that label, so
it survives a manager restart and is independent of every grant-signing key. This is a
development arrangement only: the MAC key and the anchor signing key then come from one
secret (one key material, two purposes). A production key custody must supply its own,
separate MAC key. Rotating the anchor key changes the MAC key, so every attempt in flight
then fails authentication and is held as `OperationIntentTampered` (it fails safe; finish
or release in-flight attempts before rotating). The grant
signer itself is not used, because grants are signed over the `GrantBody` bytes with no
domain-separation prefix, by a short-lived leaf key that a restart replaces: an intent
signature with it would be neither separated from grant signatures nor verifiable after
the restart it must survive. An intent tag (32 bytes) is never a DER ECDSA grant
signature, and a grant signature never opens as an intent tag; a test pins both. Before
an attempt is re-sent or a Delete's release is confirmed, the Secret must authenticate,
and its identity must name the VM's UID, the Provider's UID, the marker's op_id, kind,
attempt, host and binding, and the host's current enrolment; a Delete's request must name
the VM the Delete is routed to now, and a Create's request the marker's host and the VM as
owner. On any failure nothing is sent, the Secret is kept as evidence, the VM is held as
`OperationIntentTampered`, and a Warning event (with no Secret content) is recorded when
the hold begins. Without the key (a release build, or no signer) nothing is stored or
sent. A principal that can write Secrets in the Provider's namespace can therefore delete
an intent (the VM is held as `OperationIntentLost`) or replace it (held as
`OperationIntentTampered`), but cannot make the manager sign other bytes.

**Confidentiality.** For a VM in another namespace than its Provider (a consumer
VirtualMachine), the request, including cloud-init user data that came from a Secret in
the VM's own namespace, is copied into the Provider's namespace for as long as the attempt
is in flight (and, for an abandoned attempt, until the sweeper removes it). Anyone allowed
to read Secrets in the Provider's namespace can read it. Restrict Secret `get`, `list` and
`watch` in Provider namespaces to the manager and the administrators who already may see
every consumer's user data, and enable encryption at rest for Secrets in etcd.

The Provider controller sweeps, at each reconcile of a Provider whose type requires
operation identity, the intent Secrets it owns that are older than 10 minutes and that its
VM no longer needs (no non-terminal marker names it, and it is not a Delete awaiting its
finalizer's release). It finds the VM by the Secret's VM-UID label and reads it from the
API server; a Secret whose VM annotations disagree with that VM is skipped and logged,
never deleted. A manager that stopped between writing a Secret and its marker, or between
a `Terminal` marker and the Secret delete, leaves one behind.

### RBAC

The manager's role gains `delete` on Secrets, granted in a rule of its own (no `patch`, no
`deletecollection`). RBAC cannot scope a verb by name prefix, label or Secret type, so the
rule covers every Secret the role covers. With the chart's cluster scope
(`rbac.scope=cluster`, a ClusterRole) that is every Secret in the cluster; with the
namespace scope it is every Secret in the namespaces the Role is bound in. RBAC rules are
additive: together with the existing `create`, `get`, `list`, `update` and `watch`, the
manager's effective permission on Secrets is their union, which is now every verb but
`patch` and `deletecollection`. The restriction to intent Secrets is in the code only: the
manager deletes only Secrets of type `virtrigaud.io/operation-intent` with the intent
label, the `vrtg-op-` name prefix and the expected VM's UID label, with the UID it read as
a delete precondition. Provider pods have no Secrets access.

### Holds and how to clear them

A held VM reports `Ready=False` with one of these reasons (phase `Failed`) and sends no new
attempt:

| Reason | Cause | What clears it |
|---|---|---|
| `OperationSignerUnavailable` | No operation signer (every release build). | Start a development manager with `--dev-operation-signer-key-file`. |
| `OperationIdentityMismatch` | The Provider's advertised gates do not match its type. | Fix the Provider so it advertises `supports_` and `requires_operation_identity` and no fencing. |
| `OperationEnrolmentUnavailable` | No current enrolment for the VM's host (its pins Secret has none, or it is another Provider's). | Enrol the host ([`host-agent-enrolment.md`](host-agent-enrolment.md)). |
| `OperationHostAnswerUnavailable` | The manager cannot verify signed host answers (no per-host agent enrolment), or the host has no recent verified host answer from a `READY` agent. | Enable enrolment; make the host's agent answer (see its `AgentAnswerVerified` condition). |
| `OperationHostStoreRegressed` | The host's operation store was replaced, rolled back or forked since the manager last verified it. | Re-enrol the host after checking it. |
| `OperationStateLost` | The VM records a binding, an id, a confirmed host or a `Bound` placement without a successful Create marker, or a Delete recorded `Succeeded` that its intent and the Provider do not confirm (its status was edited or restored). | Operator. |
| `OperationIntentLost` | A marker in flight names an intent Secret that does not exist (for example after an etcd restore that did not restore it). | Operator, or restore the Secret. |
| `OperationIntentTampered` | An intent Secret does not authenticate, or names another VM, Provider, host, binding, attempt or target than its marker (also after the anchor key was rotated). The Secret is kept. | Operator: investigate who wrote Secrets in the Provider's namespace (the Secret is the evidence), check the host by hand, release the VM as below, then delete the Secret by hand: `kubectl -n <provider namespace> delete secret vrtg-op-<opID>`. The sweeper also keeps, and announces once with an `OperationIntentKept` Warning event on the Provider, an intent Secret whose VM annotations disagree with its VM-UID label; delete it by hand the same way once investigated. |
| `OperationHostRevoked` | The host of an attempt in flight is revoked (its Host's `spec.revoked` is `true`, or its `AgentEnrolled` condition is `False/Revoked`), so the enrolment the attempt's intent names is retired. Nothing is sent; the intent Secret is kept as evidence. Reported instead of `OperationIntentTampered` for this cause only. The VM's `status.powerState` is the last one known before the revoke (the message says so): a revoked host is never asked again, so nothing confirms it. | Operator: check the VM on the host by hand, then release it as below (or re-enrol the host). |
| `OperationRequestTooLarge` | The request (with its user data) is over 768 KiB. | Make the user data smaller. |
| `OperationFailedDirty` | The Provider reported the operation failed after an irreversible step began. | For a power or Reconfigure attempt: check the VM on its host, then acknowledge that exact attempt with `kubectl annotate vm <name> virtrigaud.io/acknowledge-operation=<its opID>` (from `status.operationAttempts`). The manager removes the annotation, records an `OperationAcknowledged` event, and, after the next Describe, a new attempt of that kind may follow. The annotation does nothing for another op_id or for a Create or Delete. For a Create or Delete: operator. A Create on a per-host agent whose failing step the agent recorded definitely not performed (its `not_performed` reason, such as a VMM helper killed during the launch, or a net helper that refused the VM's TAP) does not hold the VM on its host, and the condition message says so: delete the VirtualMachine **without** `orphan-on-delete` or `force-delete`. The signed Delete removes what the Create left (the prepared disks and seed, the VM's uid binding and cgroup leaf, its records and runtime directory), the host signs the placement `DELETED`, and the VM's network address claims are released with that proof. So does a Create its host ended on an approved `operation_release` recovery request (reason `operation_release`). See "A Create that failed dirty on a step not performed" and "A Create released by `operation_release`" below. |
| `OperationOutcomeUnknown` | The Provider cannot tell what the attempt did (an `Unknown` outcome, or a refusal of a re-delivery that proves nothing about an earlier one). The same attempt is asked about, or re-sent, every 5 minutes. | Resolves itself if the Provider later reports a terminal outcome. Otherwise, on a host in fencing mode, an approved [`operation_reinspect` or `operation_release`](fencing-recovery-requests.md) recovery request settles it on the host's own record (the condition message names these first): `operation_reinspect` records it completed only on the host's proof; `operation_release` lets a Delete of the VM in, after which a plain delete removes the VM from its host. Use `orphan-on-delete` or `force-delete` only when neither is possible, after checking the host by hand: either can remove the VirtualMachine object without its host being cleaned up, so what the attempt made may stay on the host unmanaged, and, unless the host completes a Delete of the VM first, its network address claims are left `Orphaned` (see [network-address-claims.md](network-address-claims.md#known-limitations)). A held operation of a VM already removed that way is still settled by the same requests in their [gone-VM form](fencing-recovery-requests.md#when-the-virtualmachine-is-gone), after which a `placement_delete` removes the placement. |
| `OperationUnknownToAgent` | The host has no record of the attempt's task. | Operator. |
| `OperationProviderMismatch` | The host refused the operation as coming from another Provider. The same attempt is re-sent every 5 minutes. | Fix the host's enrolment, or operator. |
| `OperationDeleteUnconfirmed` | The VM is being deleted and its host answers that there is no such VM, or its Provider is gone (see above). The same attempt is re-sent every 5 minutes. | Operator. |
| `OperationIdentityUnsupported` | An operation with no signed path was asked of the VM (an image prepare; a snapshot revert shows on `SnapshotReverted`). Nothing is sent. | Remove the request (for example use an imported disk instead of an image), or use another Provider. |

**Who can acknowledge.** The `virtrigaud.io/acknowledge-operation` annotation is part of
the VirtualMachine's metadata: anyone allowed to update the VirtualMachine can set it,
including a tenant whose VM runs on a Provider in another namespace (a consumer of a shared
Provider). It names one attempt's exact op_id and only ends a `FailedDirty` hold of a power
or Reconfigure attempt, but it is an operator decision, so restrict it. A
ValidatingAdmissionPolicy can allow only a group of operators to set or change it (removing
it, as the manager does, stays allowed):

```yaml
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicy
metadata:
  name: virtrigaud-acknowledge-operation
spec:
  failurePolicy: Fail
  matchConstraints:
    resourceRules:
      - apiGroups: ["infra.virtrigaud.io"]
        apiVersions: ["v1beta1"]
        operations: ["CREATE", "UPDATE"]
        resources: ["virtualmachines"]
  variables:
    - name: key
      expression: "'virtrigaud.io/acknowledge-operation'"
    - name: newValue
      expression: >-
        has(object.metadata.annotations) && variables.key in object.metadata.annotations
        ? object.metadata.annotations[variables.key] : ''
    - name: oldValue
      expression: >-
        oldObject != null && has(oldObject.metadata.annotations) && variables.key in oldObject.metadata.annotations
        ? oldObject.metadata.annotations[variables.key] : ''
  validations:
    - expression: >-
        variables.newValue == '' || variables.newValue == variables.oldValue ||
        'virtrigaud:operation-acknowledgers' in request.userInfo.groups
      message: "only members of virtrigaud:operation-acknowledgers may set virtrigaud.io/acknowledge-operation"
      reason: Forbidden
---
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicyBinding
metadata:
  name: virtrigaud-acknowledge-operation
spec:
  policyName: virtrigaud-acknowledge-operation
  validationActions: ["Deny"]
```

Adapt the group to your operators and bind the policy to the namespaces that run VMs of
Providers that require operation identity. The policy was checked with
`kubectl apply --dry-run=client` and `--dry-run=server` against an ephemeral local test API
server, which also denied the annotation to a user outside the group and allowed it to one
inside it and its removal.

"Operator" means: there is no cancel or resolve path yet (and retire-if-unknown exists
only in development builds with a host ledger, for an operation the host never received),
so the controller cannot learn what happened on the host. Check the host by hand, then release the VirtualMachine
with `virtrigaud.io/orphan-on-delete=true` (leave whatever is on the host) or
`virtrigaud.io/force-delete=true` (the controller stops waiting; for an attempt its host
still runs, see "An operation that keeps running on its host"; remove anything left by hand) and delete it. Do not remove or edit `status.operationAttempts` to retry: that is
itself held as `OperationStateLost`.

**A Create that failed dirty on a step not performed.** A per-host agent records a Create
`FAILED_DIRTY` with reason `not_performed` when its failing step did nothing (for the
Cloud Hypervisor executor, a `launch` refused before or after the VMM was spawned, whose
VMM was then killed and its leaf read empty) after earlier steps succeeded. It stays dirty,
because those steps' effects are on the host: the prepared disks and seed (cloud-init
user-data included), the VM's uid binding and cgroup leaf (a uid binding counts against
the host's VM cap), its records and its runtime directory. It does not hold the VM on its
host: the host admits its Delete. The VM is held `OperationFailedDirty` (no new Create is
sent) and its message says to delete it without `orphan-on-delete` or `force-delete`:

- a plain delete sends the signed Delete, which removes all of the above; the host then
  signs the placement `DELETED` and the VM's address claims are released with that proof;
- `orphan-on-delete` keeps its meaning, "leave whatever is on the host": it sends nothing,
  so all of the above stays on the host and the sent claims become `Orphaned`. It is not
  turned into a cleanup, for two reasons. The signed answer says only that the failing step
  did nothing, not which step it was or that no VMM ever ran (a `not_performed` boot
  follows a spawned, killed VMM). And `orphan-on-delete` must release a VM whose host is
  unreachable, which a host Delete could not do;
- `force-delete` sends the signed Delete too, as a plain delete does, and stops waiting for
  it at the bounds of "An operation that keeps running on its host" above (the claims are then
  orphaned by the claim controller).

An `Orphaned` claim is released only by an approved `claim_release` recovery request, on
the claims' host's fresh signed answer that the VM's placement of the claims' binding is
`DELETED` (the proof a plain delete gets): see
[Orphaned network address claims](fencing-recovery-requests.md#orphaned-network-address-claims).
A VM left on its host by `orphan-on-delete` or `force-delete` keeps its addresses taken
until it is removed on the host and the host signs its placement deleted: an approved
`placement_delete` recovery request has the host delete it by its own Delete plan, after
which a `claim_release` completes on the host's `DELETED` (see
[Placements of a gone VirtualMachine](fencing-recovery-requests.md#placements-of-a-gone-virtualmachine)).

**A Create released by `operation_release`.** A Create its host ended on an approved
`operation_release` recovery request (signed `FAILED_DIRTY` with the reason
`operation_release`, for example a Create held `OUTCOME_UNKNOWN` because its launch could
not be proven, such as a NIC whose TAP could not be made and then not released) admits the
VM's Delete and nothing else on its host. The VM is held `OperationFailedDirty` with the
same plain-delete guidance: delete it without `orphan-on-delete` or `force-delete`, and the
signed Delete removes what the Create left. `orphan-on-delete` leaves it on the host and the
claims `Orphaned`. `force-delete` sends the signed Delete too, with its bounds, as above.

**Any other dirty Create or Delete.** An operation the host ended `FAILED_DIRTY` for any
other reason (for example `effect_error`: a step failed after an irreversible one began and
its effect is absent) holds the VM on its host: a plain delete is refused `VM_BUSY` and is
retired, and neither `operation_release` nor `operation_reinspect` applies (neither acts on
an operation that ended). Nothing of it runs any more,
so the way out is: check the host by hand, delete the VirtualMachine with
`orphan-on-delete` (or `force-delete`), then file a `placement_delete` for its placement.
The host admits that Delete for a placement whose busy operation is a terminal
`FAILED_DIRTY` of any reason, under the same requester verb, approvals and checks as for any
placement; the Delete removes what the operation began, and a `claim_release` then releases
the VM's `Orphaned` claims (see
[Placements of a gone VirtualMachine](fencing-recovery-requests.md#placements-of-a-gone-virtualmachine)).
A Create a host power cut interrupted at `wait-running` no longer ends this way: the
resumed wait boots the VM again when its VMM is positively gone (see
[per-host-agent-development.md](per-host-agent-development.md)).

A deletion is not delayed by the `OperationFailedDirty` hold's 5-minute re-check: when the
deletion's reconcile is the one that learns the Create ended `FAILED_DIRTY` with
`not_performed` or `operation_release` (the Create was still in flight when the VM was
deleted), it requeues at once and the next reconcile sends the Delete. Any other dirty
Create keeps the hold's re-check interval.

The Create is not recorded `FAILED_CLEAN` instead, with its storage undone inside the
step: the storage layer's delete writes a storage tombstone for the binding, so a later
Create attempt under the same binding id would be refused; and a launch refused after
the spawn did start a VMM.

A not-performed outcome is not a hold: the VM reports `Ready=False/OperationRetryBackoff`
until the next attempt is sent, and `OperationInProgress` while an attempt is in flight
(`OperationStillExecuting`, for a VM being deleted, once its host has run it for more than
two minutes). A
Create the host failed clean for capacity (outcome reason `host_capacity`, for example the
per-host agent's VM leaf cap) reports `Ready=False/OperationHostAtCapacity` instead, with the
host and the time of the next attempt, and is retried the same way; the reason is also on
the attempt's `status.operationAttempts[].outcomeReason`.

On a clustered Provider, a VM whose latest Create attempt failed clean for capacity on its
pending host is re-placed when another schedulable Host of the Provider (in the same pool) is
left: the manager releases `status.placement.pendingHost` (`Placed=False/OperationHostAtCapacity`)
and the scheduler leaves that host out of the VM's placement for 10 minutes from the refusal.
The next attempt (after the same backoff, with the same binding id) goes to the host the
scheduler picks. The exclusion is not recorded in `status.placement.excludedHosts`: after the
10 minutes, or when no other schedulable Host is left, the VM is placed on, or keeps, the
host that refused it and retries there. The pending host is kept, as before, for a VM with
a provider id, a re-attach of its own domain, a migration target whose disk was imported to
that host, and a VM whose NICs hold network address claims (they are bound to the host).

### Crash points for lab tests

A development manager can be made to exit at an exact point of an attempt's lifecycle, so
a lab can check what the next leader does with the attempt the dead one left there. Killing
the process from outside cannot aim this precisely: the gap between writing an attempt's
marker and sending it is tens of milliseconds.

```sh
manager --leader-elect ... --dev-crash-at=<point>[:<n>]
```

The manager exits with code `86` the `n`-th time (1 when omitted) any reconcile reaches
`<point>`, once, after an `Info` log line `DEVELOPMENT: exiting at an armed crash point`
naming the point. It logs `DEVELOPMENT: the manager exits at an operation crash point` at
start when the flag is set. The count is per process, so a restarted manager is armed again
only if it is started with the flag again: start the replacement leader without it.

| Point | Where the manager stops |
|---|---|
| `after-prepared` | The attempt's marker is `Prepared` and its intent Secret stored; nothing is sent. |
| `after-claims-acquired` | A Create's network address claims are acquired (`Reserved`), not yet `InUse`; no marker is written and nothing is sent. |
| `after-claims-in-use` | A Create's network address claims are `InUse`; no marker is written and nothing is sent. |
| `after-send` | The operation was delivered to the Provider; its answer is not recorded on the marker. |
| `after-reply` | A signed outcome of the attempt was read and verified; the marker is not `Terminal` yet. |
| `before-retire-cover` | An applied retirement answer was verified; the host ledger is not yet raised over it. |
| `after-terminal` | The marker is `Terminal`; the attempt's intent Secret is not deleted yet. |

Two more points stop the fencing leader's term start. For each fencing Provider, a new
leader reserves a counter in the authority log, raises the Provider's floor record to it
(F), commits the epoch on the leader Lease (L, the leader record) and only then returns the
epoch to the code that activates hosts. Armed with one of these, the manager exits at the
`n`-th acquisition (of any Provider) that reaches it, with the same exit code and the same
log line. They need fencing to be enabled: without it the manager refuses to start, because
the point could never be reached.

| Point | Where the manager stops |
|---|---|
| `term-after-floor` | F is written: the floor record holds the new counter and its applied position. The Lease still carries the old epoch (L is not committed) and no host was told of the new one. |
| `term-after-leader-record` | L is committed: the Lease carries the new epoch. The epoch was not yet returned, so no host was activated at it. |

`term-after-floor` proves that a term which died before its Lease commit leaves a floor the
next leader reserves above (the new term takes a counter above the abandoned one, and no
host ever sees the abandoned one). `term-after-leader-record` proves that a term which died
with its epoch on the Lease but before any host activation is superseded the same way, and
that hosts are activated only at an epoch some leader returned.

An unknown point or a count that is not a whole number from 1 to 1000000 stops the manager
at start (exit 1). A release build refuses the flag at start, whatever its value (see "How
release builds are kept unchanged"). Use it on disposable lab clusters only: the exit is
real, and every VM whose reconcile reaches the point in the meantime is affected.

### Capturing delivered grants for a replay test

A development manager can keep what it sent, so a lab can deliver the same signed envelope
again later (for example after the operation completed, or after a host fence):

```sh
manager ... --dev-grant-capture-dir=/path/to/dir    # directory mode 0700
```

Every signed operation the manager sends (Create, Delete, Power, Reconfigure) is also
written, as sent, to `<dir>/<time>-<method>-<digest>.grant.json` (mode 0600, never
overwritten). A capture holds a signed grant, which authorises its operation until the grant
expires: use it on disposable lab clusters only, and delete the files afterwards. The
manager logs `DEVELOPMENT: captured an operation delivery` for each. A capture that cannot
be written is logged and the delivery goes on. A release build refuses the flag at start.

`agent-labpki replay` (a lab tool under `test/agent-lab/cmd/agent-labpki`, never part of a
release) delivers a capture to an agent as the lab Provider and prints one JSON line:

```sh
agent-labpki replay send -dir DIR -addr HOST:PORT -in FILE [-wait 30s]
agent-labpki replay mint -dir DIR -out FILE -kind create|delete|power-off [-vm NAME]
```

`send` re-delivers the envelope unchanged with the RPC it was sent with. The line holds
`accepted`, and for a refusal the gRPC `code`, the `reason` (for example `STALE_EPOCH`) and
the `message`; for an accepted operation the `task` and its final `outcome`. `mint` writes a
capture of a freshly minted envelope without sending it. Two cases a lab can run with it:

- Replay a grant after its operation completed, with the host's epoch unchanged: the host
  answers from the operation's record (`accepted`, the same `task`, outcome `SUCCEEDED`). No
  second effect runs and nothing is recorded.
- Replay a grant minted before a host `fence` (a new epoch activated on the host): the host
  refuses it `FAILED_PRECONDITION` with reason `STALE_EPOCH`, whether its operation completed
  or was never delivered, and records nothing. A grant carries a validity period: replay
  within it, or the host refuses the grant as expired before it looks at the epoch.

`internal/agent/server/fencing_replay_dev_test.go` proves both cases against the agent's
server.

## Known limits

- No release or cancel grants. Attestation, ledger mark and retire-if-unknown grants,
  receipts and the `Accepted` phase exist only in development builds with host ledger
  keys (see
  [Manager driver](operation-grants-wire-shape.md#manager-driver-development-builds)).
- For a Provider that requires operation identity, only signed host answers decide; a
  Create the host refused and never recorded stays in flight (its host keeps answering
  `NO_RECORD` and refusing the re-send), so its VM is released only by orphan-on-delete or
  force-delete; only a development-build manager with a host ledger retires an operation
  the host never recorded.
- Attempt markers carry no record of whether their outcome was signed: a `Terminal`
  outcome written before signed answers existed (development clusters only) is read as it
  is where no fresh signed answer is asked for (an unbound VM, or a VM whose Provider is
  gone).
- The manager asks no inventory in the signed host answer. After a re-key it lists the
  host's earlier enrolments as predecessors (up to 8): an attempt sent under one is asked
  about by its identity and held, never sent again, and an attempt minted just before a
  re-key is never first sent (`OperationHostRekeyed`). Once no attempt minted under a
  predecessor is open on the host, the manager confirms that predecessor's freeze; the host discards its records and the
  manager removes it on a signed answer that shows it gone
  ([details](host-agent-enrolment.md#confirming-a-predecessors-freeze)). An attempt still
  open under a predecessor whose records the host discarded early (an unsigned relay
  cannot be trusted) is answered `UNKNOWN_TO_AGENT` and held.
- An attempt under a predecessor enrolment is never concluded by the manager: the host's
  `NO_RECORD` or `RETIRED` about it is not taken as never performed (except the frozen
  enrolment closure of a development-build manager with a host ledger, above). Such an attempt
  (including one held as `OperationHostRekeyed`) keeps its VM held and its predecessor
  unconfirmed, and so counts towards the bound of 8 re-keys, until an operator settles the
  VM with `virtrigaud.io/orphan-on-delete` and a delete, or with `virtrigaud.io/force-delete`
  ([details](host-agent-enrolment.md#confirming-a-predecessors-freeze)).
- Store positions are mirrored nowhere in the Host's status; they live only in the pins
  Secret.
- A Reconfigure's `RestartRequired` and honest-result flags come from the unsigned answer to
  its send (bound to the attempt by its task tag, not signed by the host): a lying Provider
  can make a signed-successful Reconfigure be recorded as pending a restart, or as applied
  to the persistent definition only, but never as succeeded when the host did not sign
  `COMPLETED`.
- The manager refuses a signed answer whose body is not exactly its own deterministic
  re-encoding. Build the agent and the manager with the same protobuf-go minor version: a
  change in either side's encoder output would make every answer refused (fail closed: VMs
  held, never acted on wrongly). `internal/hostidentity/testdata/operation_answer_body.hex`
  is a golden vector of the agent's encoding that the tests check on both sides.
- A store regression detected in memory is lost if the manager stops before the hold is
  written to the pins Secret (it is retried on every read until then). This is bounded:
  the manager acts only on positions it persisted first (before an attempt's first send,
  on its first answer showing a record, on a definite answer or a `NO_RECORD` that
  authorises a re-send), so a store rolled back below any position acted on is detected
  again by the next manager; and a manager that just started or took over signs nothing
  new for a host until it has a verified position of the host persisted.
- The start-up separation check sees only the configured certificates: a grant anchor and a
  host-agent CA that both chain to an external issuer configured on neither side are not
  detected. Keep them under unrelated roots.
- No fencing: the epoch fields carry identity only, with no ordering.
- The generation is bound to the chain, but the per-host agent still verifies with the
  minimum generation 1: it keeps no durable per-enrolment minimum yet, so moving to a new
  generation does not yet retire the older generations' keys at the agents.
- Only the seven VM lifecycle kinds are sent as signed operations; snapshots, clones,
  image prepares, migrations and adoption are refused locally for a Provider that
  requires operation identity. No VirtualMachine field asks for a `Reboot` yet.
- A held power attempt blocks later power changes of the VM (only a Delete supersedes it).
  A task that the host keeps reporting as running blocks the VM, the Delete included, for
  up to one hour for a power or Reconfigure attempt; a Create's has no deadline.
- The acknowledgement annotation is restricted by RBAC on VirtualMachines only; restrict it
  further with an admission policy (above).
- A superseded attempt's outcome stays unknown: if it still runs on the host after the
  Delete, only the host's own de-duplication by VM and binding stops it.
- Attempt markers are not signed or authenticated: detected edits hold the VM, but a
  principal with `virtualmachines/status` write access can still cause a duplicate or a
  skipped operation (see above).
- Intent Secrets of consumer VMs copy their user data into the Provider's namespace.
- The `delete` verb on Secrets is not scoped to intent Secrets by RBAC.
- In development builds the intent MAC key is derived from the anchor signing key.
- A Delete releases the finalizer only when the host signs it: a host that answers that the
  VM is not there without signing it, or a Provider that is gone, holds the delete until an
  operator releases it.
- A VM whose Create attempts were not performed stays on its pending host; it is never
  re-scheduled automatically.
- A restore of the VM's status to before its first Create attempt, together with the loss
  of its placement, is indistinguishable from a new VM: a new attempt is minted, and only
  the host's own state of the VM protects against a second create.
- The outer-request rule is about decoded presence: an outer field encoded on the wire with
  its default value (for example an empty string) is not seen. This is harmless because a
  verifier's caller acts only on the decoded request the verifier returns.
- The development signer's anchor certificate gets a fresh validity on each load and always
  serial 1. Pinning still works (the subject and key are stable), but the certificate
  bytes are not.
