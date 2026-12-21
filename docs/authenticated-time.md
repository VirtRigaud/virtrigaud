# Authenticated time (fencing authority, development builds only)

> **Development builds only.** The clock-floor reset and clock probation this page
> serves exist only in a manager built with the `virtrigaud_dev` build tag and started
> with `--dev-fencing-authority`. See
> [fencing-recovery-requests.md](fencing-recovery-requests.md#clock-floor-reset-batches).

Two parts of host-scoped fencing depend on knowing the time from somewhere other than
the fleet's own clocks:

- the **reset floor** of a clock-floor reset, which the reset custody reads from at
  least two authenticated time sources that must agree; and
- the **time proof** that ends a host's **clock probation**: a statement of the time,
  bound to the host's time challenge nonce and signed by a time source the host pins,
  which the manager only relays.

The requirement on the qualification configuration is three independently operated,
authenticated time sources (two for the reset floor and one that ends probation), with
the authority log outside the cluster's and the hosts' recovery domains. Development
stand-ins are never evidence. This page records the choice of protocol and describes
the implementation.

## Protocol evaluation

What the two uses need:

1. **Third-party verifiability.** A time proof is checked by the host, not by the
   manager that fetched it. The host must be able to verify the source's statement
   itself, with only the source's pinned public key, so that a compromised manager
   cannot make one up. A reset floor should likewise be backed by statements an auditor
   can verify later from an archive.
2. **Binding to a fresh challenge.** A statement must be bound to a nonce the verifier
   chose (the host's time challenge nonce), so that it cannot be replayed.
3. **Bounded uncertainty.** Every statement must carry its uncertainty, so that the
   verifier can refuse imprecise ones and compare sources.
4. **Established, reviewed protocol and a maintained Go library**, with no custom
   cryptography.

**NTS (RFC 8915).** NTS-KE runs TLS 1.3 to agree on AEAD keys; NTP packets then carry
cookies and are authenticated with those keys. This protects the client against an
on-path attacker and is the right protection for the fleet's own time distribution
(chrony on every host). It does not meet need 1: the authentication is a symmetric MAC
under a key the client and the server share, so a client can forge any "authenticated"
response it shows to a third party. A manager relaying NTS results to a host proves
nothing to the host, and an archive of NTS packets proves nothing to an auditor. NTS is
an RFC with several independent public operators and maintained Go clients, but it
cannot provide evidence.

**Roughtime (IETF draft, ntp working group).** The client sends a nonce; the server
answers with its midpoint and radius, signed by an online key that the server's
long-term Ed25519 key delegates to for a bounded time window. Many requests are batched
into one signature through a Merkle tree of nonces, so each reply carries the path from
its nonce to the signed root. Every reply is a **signed, verifiable, archivable
statement**: anyone holding the server's long-term public key can check, later, that
the server said "the time was T plus or minus R" after seeing that nonce. Requests can
be **chained**: the next nonce is derived from the previous reply and a blinding value,
so a sequence of replies from different servers proves their order, and two replies
whose times contradict that order are evidence of a misbehaving server. This meets
needs 1 to 3 directly: the host's challenge nonce is bound into the request nonce, the
host verifies the reply with its pinned key, and the radius is signed.

Roughtime is still an Internet-Draft, and servers implement different versions of it.
The implementation speaks the IETF framing of draft-08 and draft-11 (the versions the
chosen library verifies) and, for a source configured with `"protocol": "google"`, the
original Google-Roughtime format. Google-Roughtime replies are signed the same way (a
root-signed delegation with a validity window, an online key's signature over the
midpoint, radius and Merkle root, the client's nonce as a Merkle leaf) with 64-byte
nonces and microsecond times; it lacks version negotiation, which matters for
interoperability, not for verification. It is accepted because, when this was tested,
most public servers either spoke a later draft that no maintained Go library verifies
or omitted a tag the library requires in the IETF framing, while answering
Google-Roughtime correctly. A source never falls back from one protocol to the other.
Its protocol is configured on the manager, and a time proof names it
(`TimeProof.roughtime_protocol`). The host verifies the reply in that protocol only,
under the key it pins. The protocol is not pinned on the host: the relaying manager
could name the other one, but a reply verifies only in the protocol it was signed in,
and both are signed by the same pinned key.

**Selection.** Roughtime for both uses. NTS remains the recommended protection for the
fleet's ordinary NTP (an operating-system configuration, outside VirtRigaud), and an
HSM clock remains a possible later source behind the same interface; neither is
implemented here.

**Library.** `github.com/cloudflare/roughtime`, pseudo-version
`v0.0.0-20260428204837-75645289794c` (Apache-2.0; no dependencies of its own). Only its
`protocol` package is used: request construction, chained nonces, reply parsing and
verification (delegation signature, delegation window, response signature, Merkle path)
and, in tests, the server side for in-process test servers. Its `client` package is not
used: VirtRigaud does its own UDP exchange so that it can honour contexts, bound reply
sizes and measure the round trip on the monotonic clock. The library ships test vectors
for draft-08 and draft-11, which the tests replay.

## Where it is enforced

- **Manager, reset custody** (`internal/authtime`, `internal/fencing`): the reset floor
  is read from a fresh agreement of the reset sources. The manager verifies every
  reply, checks the agreement and keeps the evidence.
- **Host, clock probation** (`internal/operation/grantverify`, agent): the host
  verifies a Roughtime time proof itself, under the key it pins for the source, for
  the nonce derived from its own time challenge. The manager only relays the reply;
  it cannot forge a proof or replay an older one.
- **Not on the VM path.** Ordinary VM operations never consult authenticated time.
  Only approved clock-floor resets and leaving clock probation need it. A manager
  with no route to the time sources keeps running VMs; only those two stop.

## Configuration

The manager reads the authenticated time configuration from
`--dev-fencing-authenticated-time-config=<file>` (development builds, with
`--dev-fencing-authority` and `--dev-fencing-reset-issuer-file`). It replaces
`--dev-fencing-reset-time-source` and `--dev-fencing-time-proof-source`; the two forms
cannot be combined. `--dev-fencing-authenticated-time-floor-file=<file>` is required
with it and should sit on a persistent volume. The configuration file is JSON, at most
64 KiB, and group or others must not be able to write it (it holds the trust anchors).
Unknown fields are refused.

```json
{
  "sources": [
    {"name": "rt-reset-a", "address": "time-a.example.org:2002", "publicKey": "<base64 Ed25519>",
     "operator": "Operator A", "role": "reset"},
    {"name": "rt-reset-b", "address": "time-b.example.net:2002", "publicKey": "<base64 Ed25519>",
     "operator": "Operator B", "role": "reset", "protocol": "google"},
    {"name": "rt-reset-c", "address": "time-c.example.com:2002", "publicKey": "<base64 Ed25519>",
     "operator": "Operator C", "role": "reset"},
    {"name": "rt-proof-d", "address": "time-d.example.edu:2002", "publicKey": "<base64 Ed25519>",
     "operator": "Operator D", "role": "proof"}
  ],
  "resetQuorum": 2,
  "maxRadius": "10s",
  "maxRoundTrip": "2s",
  "tolerance": "2s",
  "maxEvidenceAge": "30s",
  "maxOffline": "1h",
  "maxDriftPPM": 200
}
```

| Field | Meaning | Default and bounds |
|-------|---------|--------------------|
| `sources[].name` | The name hosts pin the source under (`time-pins`) and reset records carry | 1 to 64 of `a-z 0-9 - .` |
| `sources[].address` | UDP `host:port` | required |
| `sources[].publicKey` | The server's long-term Ed25519 public key, standard base64: the trust anchor | required; the key the host pins |
| `sources[].operator` | Who operates the server and its clock: the source's independence domain | required, distinct across all sources |
| `sources[].role` | `reset` (the reset floor) or `proof` (ends clock probation) | at least 2 reset and 1 proof source; at most 16 sources |
| `sources[].protocol` | `ietf` (draft-11 or draft-08) or `google` (Google-Roughtime) | `ietf` |
| `resetQuorum` | Reset sources that must answer and agree | every reset source; at least 2 |
| `maxRadius` | Largest signed radius accepted | 10 s (also the limit) |
| `maxRoundTrip` | Largest round trip accepted | 2 s, at most 10 s |
| `tolerance` | How far two readings may miss each other | 2 s, at most 30 s |
| `maxEvidenceAge` | How long one agreement is reused | 30 s, at most 5 min |
| `maxOffline` | How long the last agreement is extrapolated | 1 h, at most 7 days |
| `maxDriftPPM` | Bound on the manager's oscillator error while extrapolating | 200, at most 1000 |

The host side is unchanged: each source's name and key go into the host's `time-pins`
file (see [Per-host agent (development)](per-host-agent-development.md)). A host pins
the reset sources and the proof sources. Probation ends only on a proof from a pinned
source that is not one of the reset's custody sources.

**Mixed fleets.** The agent API version is not raised for authenticated time. An agent
built before it refuses a Roughtime time proof and a reset record that carries time
evidence as unknown fields: it stays in clock probation, and cannot be reset, until it
is upgraded. That is fail closed. Upgrade the agents before configuring Roughtime
sources (see
[operation-grants-wire-shape.md](operation-grants-wire-shape.md#compatibility)).

## Trust model

- **Trust anchors.** A source is trusted only through its pinned long-term key. The
  address only says where to ask.
- **Verification.** Every reply is verified for the nonce of its own request: the
  delegation signature by the long-term key, the delegation's validity window around
  the midpoint, the online key's signature over the midpoint, the radius and the
  Merkle root, and the Merkle path from the nonce to that root. A reply signed by
  another key, altered, built for another nonce (a replay), above 2048 bytes, with a
  radius above `maxRadius` or a round trip above `maxRoundTrip` is refused for that
  source.
- **Uncertainty.** A reply proves that true time, when the reply arrived, lies in
  [midpoint - radius, midpoint + radius + round trip]. Readings are compared on the
  manager's monotonic clock, widened by the drift bound for the time elapsed.
- **Quorum and agreement.** A sample asks every reset source, chaining each request's
  nonce to the previous reply. A source that does not answer, or answers outside the
  bounds, is left out. At least `resetQuorum` must answer, and every two answering
  sources must overlap within `tolerance`. A source that answers and disagrees **fails
  the sample**; it is not outvoted, because a disagreement is evidence of a fault an
  operator has to see. The chain also proves the replies' order: a later reply that
  claims a time wholly before an earlier one is reported as misbehaviour, with the
  two signed replies as evidence. A reset record names only the sources that answered.
- **Persisted floor.** The lower bound of every agreement raises a floor, persisted
  (atomically, with a checksum, mode 0600) before the agreement is used. An agreement
  whose upper bound lies before the floor (sources turned back, or impersonated with
  their keys) is refused. A manager whose floor file fails its checksum does not start;
  removing the file is an operator decision. The floor bounds safety, not
  availability: a compromised (or faulty) reset source that still agrees with the
  others can raise the floor past true time by up to the width of an honest interval
  plus `tolerance`. Every later agreement is then refused with a rollback until true
  time catches up or an operator acts. That is a denial of service, not a lowered
  floor.
- **Manager clock rollback.** The manager's wall clock is never authenticated time; it
  is only reported (`virtrigaud_authtime_local_clock_offset_seconds`). Stepping it back
  changes nothing.
- **Restart and restored state.** The monotonic anchor of an agreement does not survive
  a restart: a restarted manager has no authenticated time until the sources agree
  again, and then not before the persisted floor. A floor restored from an older
  backup only lowers the bar to the time already proven then. A floor from a faulty
  future makes every agreement fail closed until an operator acts.
- **Lost floor file.** A missing floor file loads as no floor. Before every reset floor
  is read, the manager therefore raises the clock's floor, persisted first, to the
  latest reset floor recorded with time evidence in the fencing Providers' authority
  logs. It reads each log from its newest checkpoint on. So a floor file lost (or
  restored from an older backup) after a reset never lets the sources turn back past
  that reset. The manager does not refuse to start on a missing file: a first start
  has none, and the logs it would consult are read per reset, not at startup.
- **Disconnected operation.** Between agreements, the last one is extrapolated on the
  monotonic clock, widened by `maxDriftPPM`, for at most `maxOffline`; after that,
  authenticated time is unavailable. A reset always needs an agreement at most
  `maxEvidenceAge` old, and a proof always needs a live reply bound to the host's
  challenge. Without the sources, resets stay `Approved` with the reason, and hosts
  stay in probation (their mutating grants refused) until a proof arrives.
- **Certificate validity.** The reset issuer's certificate must be valid at every time
  of the authenticated interval (from the earliest lower bound to the latest upper
  bound of the readings). A window that holds for only part of the interval is
  refused, since true time may lie on the other side of it.
- **Evidence in the authority log.** A reset read from Roughtime sources archives its
  evidence in the clock-floor reset record itself (`ClockFloorReset.time_evidence`),
  which the authority log keeps with object-lock retention. There is one entry per
  custody source, in query order, at most 16. Each entry holds the source and its
  declared operator, the protocol, the public key and its digest (which must be the
  record's custody key digest for that source), the blind, the nonce (chained to the
  previous entry's reply), the signed reply (at most 2048 bytes), the measured round
  trip and its bound. The record also keeps the quorum, tolerance and maximum evidence
  age it was accepted under (`time_quorum`, `time_tolerance_ms`,
  `max_evidence_age_ms`). The manager refuses to record a reset read through the
  authenticated time clock without the evidence of every custody source. Every record
  with evidence is verified when it is built and whenever it is read back; a record
  whose evidence does not verify is refused.
- **Offline re-verification.** `fencing.VerifyResetTimeEvidence(reset, keys)` verifies
  a reset record's evidence from the record alone. It checks one entry per custody
  source, the key digests, the Roughtime chain and every reply's signatures and Merkle
  path (`authtime.VerifyChain`), and each round trip within its bound. It checks the
  archived settings: a quorum of at least two that the entries meet, and a tolerance
  and evidence age within their limits. It checks that the entries are independent
  (distinct keys and operators) and agree: every two signed intervals overlap within
  the archived tolerance, each widened by the longest the queries can have taken. It
  checks that the reset floor is supported by the signed times: not below the
  earliest signed lower bound by more than one second, nor above the earliest upper
  bound by more than the archived evidence age. An auditor passes `keys`, their own copy of the sources' public keys, so
  that the keys embedded in the record are also checked against an independent copy.
  For a single exchange, `authtime.VerifyEvidence` and `authtime.ReplyTime` do the
  same.

## Independence

Independence cannot be measured from the client; it is configured and asserted.

- Each source names its `operator`. The configuration is refused when two sources
  share an operator (compared without case or surrounding spaces), a public key, an
  address or a name, whatever their roles. The reset executor separately refuses two
  reset sources that declare one operator.
- A sample in which two sources answer from one network address fails as not
  independent, even when their names, keys and operators differ.
- **Several services on one virtual or physical host are one authority**: they share a
  clock, a hypervisor and an administrator. Configure only one of them. Two different
  addresses can still lead to the same machine; the software cannot detect that, and
  the operator field is the administrator's statement that they do not.

## Observability

| Metric | Labels | Meaning |
|--------|--------|---------|
| `virtrigaud_authtime_queries_total` | `source` (configured names), `result` (`ok`, `unreachable`, `invalid`, `radius`, `round_trip`, `below_floor`) | Every query |
| `virtrigaud_authtime_samples_total` | `result` (`ok`, `no_quorum`, `disagreement`, `not_independent`, `rollback`, `persist_failed`, `failed`) | Every sample of the reset sources |
| `virtrigaud_authtime_uncertainty_seconds` | none | Half the width of the last agreement |
| `virtrigaud_authtime_floor_timestamp_seconds` | none | The persisted floor |
| `virtrigaud_authtime_last_agreement_timestamp_seconds` | none | The last agreement's midpoint |
| `virtrigaud_authtime_local_clock_offset_seconds` | none | The manager's wall clock minus that midpoint |

Errors name the source, the result and the cause (for example both disagreeing
intervals). They never carry keys or replies.

## Tests

The unit tests replay the library's recorded draft-08 and draft-11 vectors and run
in-process Roughtime servers (the library's own server side) over a fake transport and
over loopback UDP. They cover invalid signatures, wrong keys, replayed replies,
oversized replies, excessive radius and round trip, skew between sources, quorum
failure, two sources at one address, rollback below the floor, a floor that cannot be
persisted, a corrupt floor file, a restart with restored state, a manager clock
rollback, prolonged offline operation, and proofs in both protocols verified by the
host's verifier. Malformed and oversized replies (empty, lying lengths or tag counts,
truncated, extended, noise) are refused without a panic by the client, by evidence
verification and by the host's proof check, and a fuzz target (`FuzzQueryReply`) checks
that no reply is accepted that the pinned key did not sign for the request's nonce. Every safety check has a mutation guard (`hack/agent-mutation.sh`)
that a test kills.

`TestPublicRoughtimeSources` queries the public servers of the library's ecosystem
list. It is skipped unless `VIRTRIGAUD_AUTHTIME_PUBLIC=1`:

```bash
VIRTRIGAUD_AUTHTIME_PUBLIC=1 go test -run TestPublicRoughtimeSources -v ./internal/authtime/
```

## What is and is not qualified

The Roughtime client, the verification and the host's proof check implement the
protocol, not a stand-in. A **configuration** is qualification evidence only when its
three or more sources are actually operated independently: separate custodians,
clocks, keys and infrastructure. The software checks what it can (distinct keys,
addresses and declared operators, agreement and order); it cannot check custody.

Not qualified, and not provided:

- the independence of the operators (an administrator's assertion);
- the custody and protection of the servers' long-term keys;
- an HSM clock or any hardware time source;
- Roughtime drafts later than draft-11, which the chosen library does not verify;
- NTS for the fleet's own NTP, which is operating-system configuration;
- the development key-file time sources (`--dev-fencing-reset-time-source`,
  `--dev-fencing-time-proof-source`), which remain stand-ins and are never evidence;
- the reset custody itself, which is still a development key file on the manager;
- the time proofs that end probation: the host verifies them, but they are not
  archived in the authority log.
