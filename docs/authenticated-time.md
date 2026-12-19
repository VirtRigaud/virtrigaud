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
Google-Roughtime correctly. A source never falls back from one protocol to the other:
its protocol is configured.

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
