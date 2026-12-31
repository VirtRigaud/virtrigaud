# Clustered Provider for per-host agents (development builds only)

`provider-cloudhypervisor` is the clustered Provider that fronts hosts which
each run a [per-host agent](per-host-agent-development.md) (`vrtg-agent`).
It routes every per-VM call to the agent of the host the call names and
forwards the call's request unchanged, so that the agent, which holds the
pinned grant anchors, is the only party that judges an operation grant. The
Provider holds no grant key and verifies no grant.

Nothing here is part of a release. A build without the `virtrigaud_dev` build
tag links none of the Provider (`internal/providers/cloudhypervisor`): the
binary prints that it is available in development builds only and exits 1.
No release workflow, release image or make target builds it; a test in
`cmd/provider-cloudhypervisor` checks the release workflow, the CI workflow
and the `Makefile`, and that neither build of the binary links the `testing`
package. To try it from a prerelease, build it from the tag with
`hack/build-dev-preview.sh` (see [Releasing: prereleases](../RELEASING.md#prereleases)),
which publishes nothing. `hack/build-dev-images.sh` puts it in a local
development image, also unpublished (see
[Development images](licensing.md#development-images)).

## Flags

| Flag | Default | Meaning |
|------|---------|---------|
| `--port` | `9443` | gRPC port the manager connects to. |
| `--health-port` | `8080` | HTTP health port. |
| `--hosts-file` | `/etc/virtrigaud/hosts/hosts.json` | The mounted host inventory. |
| `--hosts-secret` | (none) | Name of the host inventory Secret to follow through the Kubernetes API instead of the file (see [Following the inventory Secret](#following-the-inventory-secret)). Excludes `--hosts-file`. Needs `get` and `watch` on that Secret; without them the Provider stops at start with a 403 (`Forbidden`) error. A Provider Deployment the manager renders sets it to `<provider>-hosts` only for a Provider listed in the manager's `--dev-agent-provider-inventory-watch`. |
| `--hosts-secret-namespace` | `$PROVIDER_NAMESPACE`, then the pod's namespace | Namespace of `--hosts-secret`. |
| `--inventory-fail-closed-after` | `5m` (minimum `1m`) | With `--hosts-secret`: once no valid inventory was applied for this long, every host is refused (see [Fail-closed](#fail-closed)). |
| `--agent-client-cert`, `--agent-client-key` | (required) | PEM certificate and key the Provider presents to every agent: its Provider identity certificate, issued by the agents' Provider identity issuer, with exactly one URI subject alternative name `spiffe://<trust domain>/virtrigaud/provider/<namespace>/<name>/<Provider UID>` (the trailing UID is required; see [Connections to agents](#connections-to-agents)). A Provider Deployment the manager renders sets them to `tls.crt` and `tls.key` of the Provider's credentials Secret (see [Provider identity certificate](#provider-identity-certificate)). |
| `--provider-uid` | (none) | UID of the Provider resource. When set, an agent whose certificate records an enrolment with another Provider is refused. Optional for now, with a warning in the log when unset; a Provider Deployment the manager renders sets it. |

The manager-facing TLS is the one of the other Providers (the mounted
provider TLS material and its environment contract). It is required: the
manager sends this Provider's mutating calls as signed operations and its
client for a Provider that requires operation identity refuses plaintext
and unverified TLS (`an operation-identity client needs TLS with a verified
server certificate`), so set `spec.runtime.service.tls.enabled: true` with a
`secretRef` (see [ADR-0003](adr/0003-mtls-and-provider-grpc-auth.md)); with
TLS off, the manager cannot reach the Provider at all.

## Provider identity certificate

A Provider Deployment the manager renders (development builds) passes
`--agent-client-cert=/etc/virtrigaud/credentials/tls.crt` and
`--agent-client-key=/etc/virtrigaud/credentials/tls.key`: the Provider
identity certificate and key come from the `tls.crt` and `tls.key` keys of
the Provider's credentials Secret (`spec.credentialSecretRef`), which the
pod mounts read-only at `/etc/virtrigaud/credentials` with mode `0440`; the
pod gets `fsGroup: 65532`, so the files belong to that group, which the
provider process holds whatever user a custom security context runs it as,
and no other user can read the key. A Secret volume's files belong to root
unless the pod has an fsGroup, and Kubernetes has no per-volume fsGroup, so
it is pod-wide. The pod mounts no migration storage (this Provider serves no
disk export or import), so no shared volume is re-grouped; and
`fsGroupChangePolicy: OnRootMismatch` keeps the kubelet from re-owning the
pod's own volumes recursively at every mount. The Provider stops at start when it
cannot load them. The Secret must be in the Provider's
namespace and hold:

- `tls.crt`: the certificate, issued by the Provider identity issuer whose
  CA the agents pin in `provider-ca.pem`, with the client authentication
  usage and exactly one URI subject alternative name,
  `spiffe://<trust domain>/virtrigaud/provider/<namespace>/<name>/<Provider UID>`;
- `tls.key`: its private key.

The URI carries the Provider resource's UID, which exists only once the
Provider is created: create the Provider, read its `metadata.uid`, then issue
the certificate into the Secret its `credentialSecretRef` names (the pod
waits for the Secret to exist). With cert-manager, for example:

```yaml
apiVersion: cert-manager.io/v1
kind: Certificate
metadata:
  name: ch-provider-identity
  namespace: infra                     # the Provider's namespace
spec:
  secretName: ch-provider-credentials  # the Provider's spec.credentialSecretRef.name
  duration: 720h
  privateKey:
    algorithm: ECDSA
    size: 256
  usages: ["digital signature", "client auth"]
  uris:
  - spiffe://example.test/virtrigaud/provider/infra/ch/<Provider UID>
  issuerRef:
    kind: ClusterIssuer
    name: provider-identity-ca         # the issuer of the agents' provider-ca.pem
```

The Certificate's request needs an approver: per-host agent enrolment
requires cert-manager's default approver to be disabled (see
[`host-agent-enrolment.md`](host-agent-enrolment.md#authorisation-rules)), so
nothing approves it otherwise and no Secret is written.
`config/rbac/host-enrolment/admission/provider-identity-approver-policy.yaml`
is a cert-manager approver-policy `CertificateRequestPolicy` for the Provider
identity issuer, bound (`use`) to cert-manager's ServiceAccount in the
Provider's namespace, that approves exactly this shape: that Provider's URI
(any UID), the usages `digital signature` and `client auth`, ECDSA P-256, at
most 30 days, no other name. Whoever can create Certificates in that
namespace can then obtain the Provider's identity, which its agents accept:
grant that to no one but the Provider's administrators. Approving the
request by hand (`cmctl approve`) works too.

The Provider reads the certificate at start only: after the Secret is
renewed, restart the Provider's pod (`kubectl rollout restart`) before the
old certificate expires. A certificate whose URI lacks the Provider UID is
refused by every agent (cause `ProviderCertificateRefused`, see
[Connections to agents](#connections-to-agents)).

## Host inventory

The hosts come from the host inventory document
(`internal/clustered/hostsecret`), read either from `--hosts-file` and
followed as the file changes (`internal/clustered/inventoryfile`, shared with
clustered libvirt), or, with `--hosts-secret`, from the inventory Secret
through the Kubernetes API (next section). Every entry
must carry agent TLS material and nothing else
(`hostsecret.ValidateAgentHost`):

- `id`: a host name (a DNS-1123 subdomain of at most 253 characters);
- `endpoint`: `grpc://host:port`;
- `credentials.agentTLS.caBundle`: PEM CA certificates the agent's
  certificate must chain to;
- `credentials.agentTLS.expectedSAN`: the host's URI identity,
  `spiffe://<trust domain>/virtrigaud/host/<namespace>/<host id>`, whose last
  segment must be the entry's own id;
- `credentials.agentTLS.keyPins`: the SHA-256 of each pinned key's DER
  SubjectPublicKeyInfo, as 64 lowercase hexadecimal characters.

An entry may also carry `freezeConfirmation` (see
[Freeze confirmations](#freeze-confirmations)) and `renewedCertificate` (see
[Renewed certificates](#renewed-certificates)); a malformed one is dropped and
the entry stays routed.

An entry that fails these rules, or shares its id with another entry, is not
routed. It is logged when it is first refused, or refused for another
reason, not at every reload; a malformed id is logged only as a short digest.
A reload that removes a host, or changes its
endpoint or TLS material, closes its connection before the reload returns
(calls in flight on it fail); a change of labels alone keeps the connection.
A file that turns unreadable or invalid keeps the last good host set. The
file is re-read every 30 seconds on its own, besides the watch on its
directory; when the watch cannot be set up, the Provider logs it at error
level and says it in its `Validate` answer, and the periodic re-read still
follows the file.

## Following the inventory Secret

With `--hosts-secret`, the Provider reads its inventory Secret by name and
watches it with a `metadata.name` field selector, using its pod's
ServiceAccount token. Each change is applied as soon as the watch delivers
it: a host the manager removed from the inventory (a revoked Host, a deleted
Host, or one whose pins were removed) has its connection closed and every
call for it refused (`HOST_UNAVAILABLE`, cause `HostNotFronted`) before the next
call can reach it, without waiting for the kubelet to refresh a mounted
Secret (which takes up to about a minute or more). The tests measure the
time from the write that removes a host to its connection closed and its
calls refused against a real API server, as the Provider's ServiceAccount
with only the RBAC below: a few milliseconds (p50 about 6 ms, max under
10 ms over 20 rounds on a development workstation), held to a bound of
2 seconds. In a cluster, add the manager's re-render of the Secret after the
Host change (one reconcile) and the API server's watch delivery.

A watch cycle lasts at most 30 seconds and every cycle starts from a fresh
read of the Secret, so a watch that goes silent without failing delays a
change by at most about 31 seconds. A failed read or watch is retried with a
backoff from 250 ms up to 30 seconds. A Secret that cannot be read or parsed
at start stops the Provider. A deleted Secret fronts no host. Secret content
is never logged: log lines name the Secret and give a host count or a coarse
reason.

The inventory's age is the time since the Provider last **applied** a valid
inventory. Only that refreshes it: a watch bookmark, or an update whose
document is invalid (a schema version this Provider does not understand, a
corrupt write), proves that the API answers and nothing more, and never
clears the failure. Within the fail-closed bound, while no valid inventory
can be applied, the last good host set is kept; once the age passes three
reload intervals (90 seconds) the `Validate` answer says so, with the cause.

### Fail-closed

Once no valid inventory was applied for `--inventory-fail-closed-after`
(default 5 minutes, at least 1 minute; whether the API server is
unreachable or the Secret's document is invalid), the Provider can no longer
tell which hosts are still authorised, and it refuses every host: their
connections are closed, and every call is refused at once, without dialing,
with `HOST_UNAVAILABLE` and cause `InventoryStale` (no host is named).
`Validate` answers not Ok and says why. The next valid inventory applied
restores routing on its own; the hosts are verified again on new
connections.

Running VMs are not affected: the agents keep them running, and only the
manager's calls (creating, deleting, power and reconfiguration operations,
reads) wait until the inventory is applied again. The manager treats
`HOST_UNAVAILABLE` as host-scoped and outside its circuit breaker, as for an
unreachable host: a VM waiting on its pending host stays there (it is never
re-placed and the host is not excluded) and its operation is sent again,
with the same identity, once the host is routed.

A call already in flight to an agent when the Provider fails closed is cut
by the closed connection and ends with a transport error, not with
`InventoryStale`. That is safe for the same reason as a revocation: the agent
journals every operation and performs it at most once, and the manager asks
about the operation by its identity before it decides anything, so a cut
call is never taken as "not performed".

### Metrics

On the health port's `/metrics`, labelled `provider_type="cloudhypervisor"`:

| Metric | Meaning |
|--------|---------|
| `virtrigaud_provider_host_inventory_seconds_since_apply` | Seconds since a valid inventory was last applied. |
| `virtrigaud_provider_host_inventory_stale` | 1 once that age passes three reload intervals, else 0. |
| `virtrigaud_provider_host_inventory_failed_closed` | 1 while every host is refused (fail-closed), else 0. |

Alert on these gauges (`virtrigaud_provider_host_inventory_stale == 1`, and
`virtrigaud_provider_host_inventory_failed_closed == 1`), not on the
Provider's readiness: `Validate` stays Ok while the inventory is stale and
only turns not Ok once the Provider fails closed. A revocation made while
the inventory is stale is not applied until a valid inventory is (or until
the Provider fails closed).

### RBAC

The Provider needs exactly `get` and `watch` on that one Secret and nothing
else: no `list` (the watch names the Secret, which a `resourceNames` rule
authorises), no other Secret and no write. The chart grants it, for the
Providers you list, to each Provider's own ServiceAccount
(`virtrigaud-provider-<namespace>-<name>`, created by the manager), with a
Role and RoleBinding in the Provider's namespace:

```yaml
experimental:
  agentProviderInventoryWatch:
    enabled: true
    developmentBuild: true   # explicit: the Provider image is a development build
    providers:
      - namespace: infra
        name: ch
```

which renders, per Provider:

```yaml
rules:
- apiGroups: [""]
  resources: ["secrets"]
  verbs: ["get", "watch"]
  resourceNames: ["ch-hosts"]
```

Rendering fails without `developmentBuild: true`, without a Provider, or with
an entry that is not a valid namespace and name. The manager grants no RBAC
itself (it holds no `roles` or `rolebindings` write).

The same list also starts the manager with
`--dev-agent-provider-inventory-watch=<namespace>/<name>,...` (honoured
only by a development build; a release manager refuses to start with it).
Only for a clustered `cloudhypervisor` Provider in that list does the
Deployment the manager renders mount the pod's ServiceAccount token (every
other Provider pod still runs without one), pass `--hosts-secret` and
`--provider-uid`, and no longer mount the inventory Secret as a volume, so
the material is not held twice. Every other Provider, listed nowhere, keeps
the mounted file and no token. If you set the manager flag by hand, list
only Providers granted the RBAC above: a listed Provider without it is
refused its first read (403, `secrets "<provider>-hosts" is forbidden`) and
stops at start, so its pod restarts until the grant exists.

What the token can reach is that Secret: the agent TLS material of the
Provider's hosts (CA bundle, expected host URIs and key pins). It holds no
private key; the inventory a per-host agent Provider reads carries no SSH
material (`hostsecret.ValidateAgentHost`).

## Connections to agents

One client connection per host, created lazily on the first call. The
connection is TLS 1.3 with the Provider's identity certificate. The agent's
certificate is accepted only when all of these hold, checked on every
handshake:

- it chains to the entry's CA bundle for server authentication, at the
  current time;
- it has the host certificate profile (not a CA, digital signature,
  server authentication only, a lifetime of at most the profile's maximum,
  no DNS, IP or e-mail name);
- its URI subject alternative names are exactly the entry's expected host URI
  and one enrolment record (and, with `--provider-uid`, the record names this
  Provider);
- its key is one of the entry's pins.

A host whose agent fails any of these is unavailable (`HOST_UNAVAILABLE`,
cause `AgentCertificateRefused`), and the agent receives no call.

The agent, in turn, accepts the Provider's certificate only when it chains to
its Provider identity issuer (`provider-ca.pem`) and carries exactly one URI,
`spiffe://<trust domain>/virtrigaud/provider/<namespace>/<name>/<Provider
UID>`, naming a Provider in its `provider-sans`; the trailing Provider UID is
required. In TLS 1.3 the agent checks the client certificate after the
client has finished its handshake, so a refusal reaches the Provider as a
certificate alert (bad certificate, certificate required, unknown
certificate authority, certificate unknown or access denied) instead of the
agent's first frame: the host is unavailable with cause
`ProviderCertificateRefused` (not `AgentUnreachable`), the agent never read a
request (a mutating call is definitely not performed), and the agent logs `refused a Provider client certificate after the TLS handshake`
with the rule that failed, at most once per interval with the number held
back. Repeated refusals count toward the host's circuit breaker, so once it
opens the cause reads `BreakerOpen` until a probe is let through. Only such
an alert read before any data from the agent on an established transport
counts: an alert during the handshake itself (an agent whose host key signer
is away, or that is over its handshake limit, answers `internal error`) or
after the agent's first frame is reported as before (`AgentUnreachable`, or
an unknown outcome for a mutating call that was sent). The agent keeps a refused
connection open until the Provider has read the alert (it shuts its own side
and discards what the Provider writes, within bounds; see the agent's
pre-handshake throttle), so the alert is not lost to a reset. An agent that
closes such a connection outright (one built before this change) can make
the Provider's writes fail with a reset before it reads the alert; the
Provider then reports `AgentUnreachable`, never a refusal without the
alert, and the agent's log line is the authoritative record.

On every new connection the Provider first calls `agent.v1.AgentService/Hello`
with a fresh nonce and its API version, and verifies the host-signed answer:
a `HostAnswer` signed with the key of the certificate the handshake just
verified (the signer certificate must be that certificate), echoing the nonce
and naming the host. The Provider speaks API version 13 and routes to an agent
of version 11, 12 or 13. The oldest version is a constant
(`MinimumAgentAPIVersion` in `internal/providers/cloudhypervisor/hello.go`): the
version of the agent in the last published release, v0.5.0-beta.1, so that its
hosts stay managed while they are upgraded. A newer agent is refused, so upgrade
the Providers before their agents
([upgrade order](upgrading.md#upgrading-the-cloud-hypervisor-preview-from-v050-beta1-development-builds)).

An agent outside that window, or one that does not serve `Hello`, is not routed
until its connection is replaced: `HOST_UNAVAILABLE`, cause `AgentIncompatible`.
The message, which the Ready conditions of the Host and of its VMs show, names the
agent's version, the versions accepted and the side to upgrade. The same numbers are
in the metadata, under `agentApiVersion` (absent for an agent without `Hello`),
`oldestAgentApiVersion` and `newestAgentApiVersion`.

The Provider never adapts a request to an older agent; it relays it unchanged.
What versions 12 and 13 added is safe with an agent of version 11:

| Added in | What | With an agent of version 11 |
|---|---|---|
| 12 | An `operation_release` that carries the record of a gone VirtualMachine | The manager does not send it to an agent before version 12, by the version in the agent's signed answer. Such an agent would refuse the grant (`grant_invalid`) and change nothing. |
| 13 | Version 2 of the store capacity: the free space of the state filesystem | The agent answers version 1 without it. The manager shows it as not reported, never as enough space. |

An answer that is missing or does not verify leaves the host unavailable
(cause `AgentUnverified`), and the next call tries again. The agent signs at
most 1 `Hello` answer per second (burst 5) for one Provider identity, apart
from its other answers; several Provider replicas that share one identity
may therefore briefly get `AgentUnverified` after an agent restart, which
clears on its own as the budget refills.

A client connection carries one transport only: once a transport began, its
dialer refuses to dial again, so that no call, not even one gRPC retries
transparently, reaches a new transport (a restarted agent, possibly of
another version) without a new `Hello`. A `Hello` is bound to the connection
it was made on, and so to that one transport, whatever its addresses; it is
dropped when the transport ends or the connection is replaced. Before a call
is sent, the Provider checks that the connection it holds is still the
host's connection and that its transport had the `Hello`; otherwise it makes
a new `Hello` first. A caller that waits for another caller's `Hello` of the
same host gives up when its own context ends.

A connection is replaced before the next call when its transport ended, is
older than 30 minutes, or carries an agent certificate that has expired, so
that the agent is verified again by a new handshake (the agent also closes
its connections after 30 minutes). Connections send keepalive pings every 20
seconds, with or without calls in flight, and are closed when a ping is not
answered within 10 seconds.

A call waits at most 2 seconds for a connection. A connection that failed is
retried at once by the next call, rather than after its backoff, so that a
host that came back is reached by that call. Every forwarded call has its own
deadline: 20 seconds, or the caller's deadline less half a second when that
is sooner, so that the Provider answers before the caller gives up.

## Freeze confirmations

An entry may carry the manager's `freezeConfirmation`: the host's current
enrolment id and up to 16 predecessor enrolment ids whose freeze the manager
confirmed. Before the next call to that host, the Provider relays it
unchanged with `agent.v1 AgentStatus` on the host's verified connection,
once per connection and again when it changes; a relay never fails the call
itself. The relay counts as delivered only when the answer's
`freeze_results` has exactly one result per confirmed id, in order, echoing
it, and each is `ACCEPTED`, `ALREADY_APPLIED` or `NOT_APPLICABLE`
([outcomes](per-host-agent-development.md#freeze-confirmation)). A failed
relay, and one the agent did not report applied (`REFUSED_OVER_CAPACITY`,
`DEFERRED`, an outcome the Provider does not know, a missing or mismatched
list, or no results at all, as from an agent that predates them), is
tried again with a later call, waiting 10 seconds after the first failure
and doubling up to 10 minutes per host; a changed confirmation does not
wait for the previous one's backoff. The first such relay of a
confirmation is logged at Info, the repeats at Debug. Only one relay per
host is in flight: calls that arrive together send one `AgentStatus`
between them. A relay that finds the connection just replaced, before its
new Hello, sends nothing and is not counted as a failure. A redelivery is
safe: the agent applies a confirmation idempotently.

An agent that can never report the confirmation applied is sent it again
every 10 minutes for as long as the confirmation stays in the inventory:
an agent that predates `freeze_results` (it answers without them), a
release-build agent (it applies no confirmation), and a confirmation made
for an enrolment that is not the agent's active one (`DEFERRED` until the
manager renders a new confirmation). Each re-send is one `AgentStatus`
before a call the Provider forwards anyway, so the cost stays bounded. An
agent that answers `Unimplemented` (it predates confirmations) is not asked
again on that connection. A malformed confirmation (a bad id, more than 16,
or the current enrolment among them) is dropped with a log line; the entry
stays routable and nothing is relayed. The Provider does
not judge the confirmation: the agent applies it only to its own frozen
predecessors of the named current enrolment
([details](host-agent-enrolment.md#confirming-a-predecessors-freeze)).

## Renewed certificates

An entry may carry `renewedCertificate`: the DER certificate the manager had
issued for the host's certificate renewal. Before the next call to that host,
the Provider delivers it with `agent.v1 InstallRenewedCertificate` on the
host's verified connection: with `activate` false while the certificate's key
is not among the entry's key pins (the agent stages it), and with the same
bytes and `activate` true once the inventory lists its key among the pins
(the manager pins it only after the host showed, signed, that it staged
exactly that certificate). Each phase is delivered once per connection; a
relay never fails the call itself. An activation the agent refuses with
`FailedPrecondition` (it has nothing staged, for example after losing its
copy) is followed at once by a stage of the same bytes and the activation
again. A failed relay is logged and tried again
after 10 seconds, doubling up to 10 minutes per host; an agent that answers
`Unimplemented` is not asked again on that connection. A malformed
certificate (not one DER certificate, or larger than 8 KiB) is dropped with a
log line and the entry stays routable. The Provider does not judge the
certificate and does not need to verify the answer: the agent accepts only a
certificate for its own pending key and its unchanged identities, and the
connection is authenticated by a pinned key. During the overlap both keys are
pinned, so connections to the agent succeed before and after it switches;
a pin change recycles the host's connection
([details](host-agent-enrolment.md#certificate-renewal)).

## Routing

| Method | How it is routed | What is forwarded |
|--------|------------------|-------------------|
| `Create`, `Delete`, `Power`, `Reconfigure` | By the `target_host_id` of a decoded copy of the request inside `operation_envelope`. | The outer request, byte for byte as it arrived. |
| `Describe` | By `target_host_id`. | The request, byte for byte. |
| `GetHostInfo` | By `host_id`. | The request, byte for byte. |
| `TaskStatus` with `answer_nonce` | By `target_host_id` (a request that also names a task is `InvalidArgument`). | The request, byte for byte. |
| `TaskStatus` naming a task | By the host encoded in the task reference (`host-task/v1/<host>/<task>`). | A request naming the agent's own task reference. |
| `ListHosts` | Answered by the Provider from its inventory. | Nothing; the hosts without a Hello on their current transport get one first, all at once, within 5 seconds in all. |
| `GetCapabilities`, `Validate` | Answered by the Provider. | Nothing. |
| `HostAuthority`: `Challenge`, `Attest`, `LedgerMark`, `RetireIfUnknown` | By `target_host_id`, to an agent of API version 5 or later (see [Host authority service](#host-authority-service)). | The request, byte for byte. |
| `HostAuthority`: `Activate` (host-scoped fencing) | By `target_host_id`, to an agent of API version 5 or later; the agent serves it only for an enrolment in fencing mode ([Fencing activation](fencing-activation.md)). | The request, byte for byte. |
| `HostAuthority`: `Admin`, `TimeSync` (host-scoped fencing) | By `target_host_id`, to an agent of API version 5 or later; the agent serves them only for an enrolment in fencing mode. | The request, byte for byte. |
| `ListVMs` with `owner_namespace` and `owner_name` | To **every** fronted host, and the answers merged (see [Owner-filtered ListVMs](#owner-filtered-listvms)). | A new request carrying the two filter fields only. |
| Every other method (an unfiltered `ListVMs`, snapshots, clones, disk export and import, image preparation, ...) | Not served: `Unimplemented`. | Nothing. |

A mutating call without `operation_envelope` is refused `FailedPrecondition`
with the `IDENTITY_REQUIRED` reason, and one that sets any other field (or an
unknown field) beside it `InvalidArgument`, before any host is dialed. An
envelope without a grant, or whose grant has no body, signature or signer
chain, is refused `FailedPrecondition` with `GRANT_UNAUTHENTICATED`, as the
agent would refuse it. An envelope whose request does not decode, or names no
host, is `InvalidArgument`. Everything inside the envelope, the grant included, is
judged by the agent. A read without a host is `InvalidArgument`; a host the
Provider does not front is `HOST_UNAVAILABLE` (cause `HostNotFronted`, and the
id is not echoed); a task of a host it does not front is `NotFound`.

The forwarded methods read the request as raw bytes: the Provider's service
description (`cloudhypervisor.ServiceDesc`) decodes each request into a
message without fields, which keeps all of its bytes, and sends those bytes
on. The Provider must be registered with that description
(`Provider.Register`), not with the generated `RegisterProviderServer`, which
would decode and re-encode the request. An agent's answer to a read is
relayed byte for byte too. The answer to a mutating call is decoded only to
host-encode its task reference; every other field, signed answers included,
is kept.

The agent's own answers, refusals included, are relayed unchanged. A call the
agent never received is `HOST_UNAVAILABLE` (not performed). A mutating call
that was sent and got no answer (the connection dropped, or the Provider's
call deadline expired) is `Unavailable` with `OUTCOME_UNKNOWN_RETRY`: it may
have been performed, and repeating it with the same grant is safe because the
agent performs an operation at most once. A read the agent did not answer
within the call deadline is `HOST_UNAVAILABLE` (cause `AgentTimeout`). All of
these are host-scoped, so the manager keeps them out of its Provider-wide
breaker; only the caller's own cancellation or deadline is answered as such.
An answer to a mutating call whose host-encoded task reference would exceed
the reference length limit is replaced by `OUTCOME_UNKNOWN_RETRY` (the
operation is then asked about by `op_id`).

`GetCapabilities` reports `supports_operation_identity`,
`requires_operation_identity`, `supports_clustering` and
`supports_list_owner_filter`, and nothing else.

### Host authority service

`Provider.Register` also registers the `provider.v1.HostAuthority` service
(`cloudhypervisor.AuthorityServiceDesc`), reserved for the host ledger
protocol. The protocol is not implemented yet: the manager never calls the
service. The Provider only routes it:

- Each request is routed by its `target_host_id` and forwarded byte for byte,
  and the agent's answer, a host-signed `ChallengeResponse` or
  `AuthorityResponse`, is returned byte for byte. The Provider never decodes,
  checks or re-encodes the grant or the signed answer; the agent judges the
  request and the manager judges the answer.
- A request without a host, or that does not decode, is `InvalidArgument`; a
  host the Provider does not front is `HOST_UNAVAILABLE` (cause
  `HostNotFronted`, the id is not echoed). Neither dials an agent.
- An agent whose `Hello` reported API version 4 (no Provider since API version 6
  routes one) is not called: the Provider
  answers `Unimplemented` with the `HOST_AUTHORITY_UNSUPPORTED` reason, the
  host under the `host` metadata key and the agent's version under
  `agentApiVersion`. A plain `Unimplemented` without that reason comes from an
  agent, or a Provider, that does not serve the service.
- A call the agent never received is `HOST_UNAVAILABLE` (not performed). A call
  that was sent and got no answer is `OUTCOME_UNKNOWN_RETRY`, never
  `HOST_UNAVAILABLE`, whatever the method: a challenge, an attestation, a
  ledger mark and a retirement may each have changed the agent's state, and
  repeating them is safe.
- The agent's answers are relayed unchanged, except an answer the manager would
  count toward its Provider-wide breaker (`Unavailable` or `DeadlineExceeded`
  without a reason that scopes it to a host, a VM or an operation, such as a
  reason of the agent contract, or `Unknown` without a message): it
  is replaced by `OUTCOME_UNKNOWN_RETRY` naming the host and the code. So no
  failure of one host's host authority calls counts toward the manager's
  breaker for the other hosts.
- `Activate`, `TimeSync` and `Admin` (host-scoped fencing) are routed to the
  addressed host's agent, which serves them only for an enrolment in fencing mode.
  The fencing fields
  of the routed requests
  (`ChallengeRequest.fencing_version`, `AttestRequest.authority_record`) are
  forwarded byte for byte like every other field; the agent judges them: a host in
  identity mode refuses them, and a host in fencing mode verifies an attestation's
  ceremony record with its grant (see
  [Host-scoped fencing (reserved)](operation-grants-wire-shape.md#host-scoped-fencing-reserved)).

## Owner-filtered ListVMs

Before a clustered VirtualMachine is scheduled for the first time, the manager
asks its Provider whether any host already holds a VM for that
VirtualMachine's namespace and name: one `ListVMs` with `owner_namespace` and
`owner_name` (the [pre-schedule uniqueness
check](clustered-restore.md#the-pre-schedule-uniqueness-check-r4)). The
manager runs the check only through a Provider that reports
`supports_list_owner_filter` and marks its answer `owner_filter_applied`;
otherwise it holds the VM with `Placed=False/ProviderLacksListOwnerFilter`.

**On each host.** A per-host agent names a VM by its owner's UID, so it
answers from its own operation store, read-only:

- An accepted `Create` records, on the VM's record, the Provider (from the
  verified grant) and the owner's namespace and name (from the verified
  request). A record's owner never changes.
- The agent reports every record of that namespace and name under the
  Provider its host certificate names, with `host_id`, `owner_namespace`,
  `owner_name` and `provider_raw` `owner_uid` (the VM's UID, which is also its
  `id`). A record of another Provider is never reported.
- A record that names no owner is reported to **every** listing with
  `provider_raw` `owner_stamp_state: unreadable`. That covers a record written
  before owners were recorded, and one whose owner namespace or name
  Kubernetes would not admit. Whose VM it is cannot be told, so the manager
  holds the VirtualMachine (`RestorePending`) rather than create a second VM.
- An answer carries at most 16 VMs. Two candidates already hold the
  VirtualMachine, so a longer list cut to 16 gives the same result.
- The agent answers only while it is `READY` and from a store that would
  admit operations. Otherwise it refuses the listing, and never answers it
  empty:
  - `QUARANTINED` while its store is quarantined;
  - `UNATTESTED` while it is not ready, with the cause the readiness gate
    names (`awaiting_attestation` until the manager attests it,
    `freeze_incomplete`, a clock floor cause), or `store_not_ready` while its
    store has not established continuity or recovered;
  - `UNATTESTED` with cause `enrolment_mismatch` while its active enrolment is
    of another Provider than its certificate names;
  - `Unavailable` when its store cannot be read.

  The store checks its own state before and after it reads, so a
  quarantine that lands while the listing runs voids the answer.
- A filter with one field, or with a namespace or name Kubernetes would not
  admit, is `InvalidArgument`. An unfiltered listing is `Unimplemented`.

**Across hosts.** The Provider asks every fronted host, at most 8 at once.
Each host gets 10 seconds, inside the caller's deadline less a 2-second
margin for the answer. The Provider merges the answers:

| A host | Becomes |
|--------|---------|
| answered with `owner_filter_applied` | its VMs, each tagged with the host the Provider asked (whatever `host_id` the agent's answer names), at most 16 |
| could not be reached for a transient transport reason: no connection within the connect timeout, no answer within its deadline (`AgentTimeout`), or its breaker is open | named in `unreachable_host_ids`: unknown, never empty, never left out |
| answered a refusal (`QUARANTINED`, `UNATTESTED` with any cause, `enrolment_mismatch` included, a store it cannot read, any other error), could not be asked for a lasting reason (its `Hello` failed, its API version is outside the window, a certificate was refused, it left the inventory), or was not reached before the listing's budget ran out | the **whole** listing fails: `Unavailable` with `HOST_UNAVAILABLE`, cause `HostCannotList`, the first such host under the `host` key and every such host (up to 8) with its cause in the message |
| answered `Unimplemented`, or without `owner_filter_applied` (its agent predates the filter) | the **whole** answer is returned without `owner_filter_applied` and with no VMs, so the manager holds the VM with `ProviderLacksListOwnerFilter` until that agent is upgraded; this takes precedence over a failed host |

A failed listing holds the VM with `UniquenessCheckFailed`, retried with the
manager's backoff, until every host can answer: a host that answers but
cannot vouch for its records never lets the VM proceed. An agent's answer to
a listing never counts toward the host's breaker, so these refusals do not
make the host unroutable for the calls that clear them (an attestation, for
one).

A host in `unreachable_host_ids` is treated as the contract says: the VM
proceeds on what the hosts that answered report, and a VM whose restore
marker names another UID is held anyway. **Every host of this Provider is
host-local** (each agent keeps its VMs on its own storage), so the residual
applies to every host: a VM that exists only on a host that is transiently
unreachable at the moment of the check is not seen, and a second VM for the
same VirtualMachine can be created on another host. See the
[clustered restore](clustered-restore.md#the-pre-schedule-uniqueness-check-r4)
page.

At most 4 owner-filtered listings run at once in one Provider. A listing that
gets no slot within 5 seconds fails closed with `ResourceExhausted`; the
manager holds the VM with `UniquenessCheckFailed` and retries with its
backoff. While the Provider is failed closed on a stale inventory, the
listing is `HOST_UNAVAILABLE` (cause `InventoryStale`) as a whole.

**Rollout.** The agents and the Provider need this change together. Roll the
agents first: until every host's agent serves the filter, the Provider
answers without `owner_filter_applied` and new clustered VMs wait with
`ProviderLacksListOwnerFilter`. Records an agent wrote before it recorded
owners are reported unreadable, so a host that holds such records holds every
new VirtualMachine of the Provider with `RestorePending`. A record goes away
when its VM's `Delete` completes, so delete those VMs through their
VirtualMachines to release the hold.

## Per-host circuit breaker

Each host has its own breaker (5 counted failures open it for 30 seconds). A
failure counts only when the agent could not be reached: no answer
(connection refused or reset, a certificate refused in the handshake, the
connection dropped, the Provider's own call deadline, an agent that went
silent on an open connection), unless the caller gave up;
or an answer of `Unavailable` without a reason of the agent contract. An
answer with such a reason (`UNATTESTED`, `VM_BUSY`, `UNKNOWN_TO_AGENT`,
`QUARANTINED` from a host whose operation store is lost, the grant refusals
and the other reasons in `contracts.PartAReasons`) and every
other answer never count. An agent's answer to an owner-filtered `ListVMs`
never counts, whatever it is (see [Owner-filtered ListVMs](#owner-filtered-listvms)).
An open breaker answers `HOST_UNAVAILABLE` (cause
`BreakerOpen`) for its host only, without dialing; `ListHosts` reports the
host `NOT_READY`.

## Conformance

The clustered conformance suite runs against the Provider in front of real
agent processes with the fake executor
(`go test -tags virtrigaud_dev ./internal/providers/cloudhypervisor/`), and the
`identity.*` cases run end to end through it in
`test/conformance/clustered/agenttarget`. The deviations are listed in
`chExpectedFailures` and in
[the suite's README](../test/conformance/README.md#findings-recorded-against-the-clustered-provider-for-per-host-agents).

## Retention and garbage collection

This section lists everything the clustered path (the manager, this
Provider and the [per-host agent](per-host-agent-development.md)) creates
per operation, per VM lifecycle, per agent restart, per leader change or per
host power cycle, and what bounds it. Nothing that is evidence for safety is
ever collected: an address claim not provably released, a record needed for
exactly-once execution or fencing (op_id tombstones, attempt marks, witness
files, VM tombstones, host ledgers, authority log records, retired markers),
or an audit record that has no durable copy. Such an item is listed as a
**residual**, with its growth rate.

There are no retention flags or chart values for the clustered path: every
rule below is either a fixed bound in code or a safety record that is kept.
The only tunable bounds are on the agent and are described where they are
defined: the operation store's size threshold and audit window
([Store size](per-host-agent-development.md#store-size)), the serial output
bound and the image cache quota.

### Kubernetes objects and status fields

| Item | Grows per | Rule or residual |
|---|---|---|
| `NetworkAddressClaim` in phase `Released` | released address | Deleted by the manager in the same pass that records `Released`, then finalized ([Release table](network-address-claims.md#release-table)). A `Released` claim never stays. |
| `NetworkAddressClaim` in phase `Orphaned` | VM removed with `virtrigaud.io/force-delete` or `virtrigaud.io/orphan-on-delete` after a request carrying its claims was sent | **Residual.** Kept, with its address taken, because the old VM may still run on an unreachable host. Only an approved recovery request may release it, and that action is not implemented yet. One claim per MAC and configured address of each such VM. A long run that uses these annotations on claimed NICs exhausts the addresses it orphans. |
| `NetworkAddressClaim` deleted without the manager's release mark | delete by anyone but the manager | **Residual.** Kept with its finalizer (Warning event `NetworkClaimUnreleasedDelete`). Never happens through the admission policy. |
| `VirtualMachine.status.operationAttempts` | operation | Bounded: one entry per operation kind, the latest attempt (`MaxItems` 18). |
| Other `VirtualMachine` status lists (`networks`, `placement.excludedHosts`, conditions) | VM | Bounded by `MaxItems` (10, 16) or by condition type. |
| Operation intent Secrets `vrtg-op-<opID>` | operation in flight | Deleted when the attempt is `Terminal`. The sweeper of each clustered Provider's reconcile removes one that no attempt needs any more, 10 minutes after it was written. Owned by the Provider. A Secret that does not authenticate, or whose VM annotations disagree with its VM, is kept as evidence (event `OperationIntentKept`). See [Intent Secrets](operation-grants-manager.md#intent-secrets). |
| Redacted intents `vrtg-opr-<opID>` | Create its host signed as not performed | Removed by the sweeper once a later Create replaces that attempt or the VM is gone. At most one per VM. |
| Events | operation, hold, refusal | Bounded by the API server's event TTL (`--event-ttl`, default one hour). Many messages name the operation's op_id, so events of different operations are not aggregated: the count held at any time is about the event rate times the TTL. Events are never the durable record of anything. |
| `Host.status` (agent, inventory, ledger mirror, store capacity, residue, conditions) | Host | Bounded: every list has `MaxItems` (the residue mirror: 36 counts, 16 placements), the ledger mirror is a fixed set of fields, and conditions are keyed by type. Nothing is appended per operation. |
| Pins Secret (`store.json`) | re-key, store change | Bounded: retired enrolment ids 256, predecessors 8, previous key pins 128, discarded enrolment ids 32, previous stores 8, time proofs 4. |
| Host ledger Secrets `virtrigaud-ledger-<store id>` | agent store ever seen (a fresh store, a re-key with a new store) | **Residual.** About 1.5 KB each. The ledger itself is capped (16 KiB, 4 pending sessions, 8 sessions of history) and updated in place, at most once per 30 seconds from heartbeats. An archived ledger is kept for good: no tool removes it yet. Nothing grows per operation. |
| Renewal `CertificateRequest`s | agent certificate renewal | Bounded: the newest 3 per Host are kept, older ones are deleted. |
| `FencingRecoveryRequest`, `FencingRecoveryApproval` (`v1alpha1`) | recovery an operator files | **Residual.** The manager never deletes them (it has no `delete` verb on them): they are the audit trail of who asked and who approved, and the authority log keeps only the request uid, spec digest and approver identity digests of a consumed one. Non-final requests are capped per namespace (`--dev-fencing-recovery-max-pending-per-namespace`, default 16); final ones (`Completed`, `Rejected`, `Expired`, `Failed`) accumulate, one per recovery. |
| Authority ConfigMaps (`floor-`, `init-`, `retired-<provider uid>`), the election Lease's `epoch.<provider uid>` annotation | fencing Provider ever created | **Residual.** Kept for good by design, a few hundred bytes per retired Provider ([fencing-authority.md](fencing-authority.md)). One Lease in all; nothing per operation or leader change. |
| Issuer ConfigMaps `virtrigaud-authority-issuer-g<g>` | authority generation (a restore ceremony) | **Residual.** Kept; generations advance only by an approved ceremony. |
| Authority log records (external store) | leader term, revocation, ceremony | Bounded by the store's COMPLIANCE retention (`--dev-authority-log-retention`, default two years): records before the newest checkpoint expire. Each checkpoint carries every consumed request uid, revoked enrolment id and finished host action forward for good (bytes per recovery or re-key). See [Writes and retention](fencing-authority-log.md#writes-and-retention). |
| Manager memory (per-VM and per-host bookkeeping) | VM, host | Dropped when the VM is deleted (create-refusal back-off, capacity waiters, the unconfirmed-power grace record) or when the host's enrolment changes; everything restarts empty at a leader change. |

### On each host (agent state and host resources)

| Item | Grows per | Rule or residual |
|---|---|---|
| Operation store: op_id tombstones, attempt marks | operation | **Residual** (exactly-once evidence), kept for the enrolment's life: about 600 B per operation (420 B of tombstone, 180 B of attempt marks). Fail-closed bound: the store refuses new operations (`STORE_FULL`) above its threshold (256 MiB); a re-key starts a new enrolment and, once its freeze is confirmed, discards the predecessor's. Signalled ahead by `AgentStorePressure` and the store alerts. See [Store pressure procedure](per-host-agent-development.md#store-pressure-procedure). |
| Operation store: VM tombstones | deleted VM | **Residual**, kept for the store's life: about 215 B per deleted VM, inside the same threshold (about 1.2 million deleted VMs). Only a fresh store, on a host with no VM left, drops them. |
| Operation store: operation records, step journals, storage sub-journals | operation | Compacted hourly (and early near the threshold) once the operation is finished. |
| Operation store: audit events | operation (about 2 events) | Bounded by the audit window (100,000 events or 32 MiB of records; about 18 MiB of pages once full), trimmed only once emitted to the system journal. |
| Anchor log | commit | Rotated at 1 MiB. |
| Witness files `witness/<enrolment>/<op>.<step>` | once-only step of an operation | **Residual** (exactly-once evidence): one empty file (an inode and a directory entry) per once-only step, kept for the enrolment's life, removed with the predecessor's records after a confirmed re-key. They are not counted against the store's threshold: at about one per VM lifecycle, watch the state filesystem's free inodes (`df -i`) on a host that is not re-keyed for years. |
| Executor VM records `vms/<vm>.json`, uid claims `uids/<uid>` | VM on the host | Removed by the VM's Delete (`forget`). A VM whose Delete never ran (an operation with an unknown outcome, a force-deleted VM) keeps them: it may still run. The uid range is the hard cap. |
| Executor temporary files `vms/<vm>.json.tmp`, `uids/.claim-<vm>` | agent crash during a record or claim write | Removed at the next start, with the state directory locked and before any step runs; nothing ever reads them, and nothing else is removed. Those of a tombstoned placement are also collected while the agent runs ([Tombstoned residue collection](per-host-agent-development.md#tombstoned-residue-collection-development-builds)). |
| Runtime directory `<runtime dir>/<vm>/` (API socket, serial and VMM logs) | VM on the host | Removed by the VM's Delete; a host reboot clears it (tmpfs); one a crash left after a completed Delete (tombstoned) is collected by the agent. Each log is capped (serial bound, 1 MiB by default). |
| VM leaf of a deleted VM | crash after a completed Delete | Tombstoned: collected by the agent, re-checked under the VM's lock (leaf empty, no VMM, the store's tombstone, no store record of the VM). |
| Storage: bindings, trash, image cache | VM, image | Trash collected hourly; the image cache evicted least recently used first, hourly, above its quota; storage tombstones go once their VM tombstone exists. See [Storage pools](per-host-agent-development.md#storage-pools-development-builds). |
| TAPs and bridge ports of deleted VMs | VM NIC | Deleted by the VM's Delete, including a TAP stamped for the placement that its VM record does not list (a crash between the TAP's creation and the record's write). A TAP of a placement whose Delete completed (tombstoned) is collected by the agent. **Residual:** a TAP no VM record or tombstone explains (a force-deleted VM whose Delete never ran, a lost store, an unstamped TAP) is reported and never removed; removal through a fenced operation is not implemented. More than 256 TAPs of the agent's name shape make `TAP_LIST` overflow, after which every filtered Create, power-on and restart is refused and no TAP is collected. |
| nftables chains and sets of deleted TAPs | VM NIC | Removed by the TAP's delete; those of TAPs that are gone are removed at the net helper's next `TAP_LIST` (about every 30 seconds). |
| Scope watcher records | helper start | The newest 8 generations are kept. |
| System journal | operation (audit lines), VM output is not sent to it | **Residual**: rotation is left to journald. The agent's unit sets `LogRateLimitIntervalSec=0`; no `SystemMaxUse=` is shipped. Size the journal to hold at least the audit window, or forward it ([Store size](per-host-agent-development.md#store-size)). |

### Measuring what is left on a host

The residuals above are measured by the agent's read-only residue report
([Residue report](per-host-agent-development.md#residue-report-development-builds)),
which the manager mirrors into `Host.status.agentResidue` and the `HostResidue`
condition ([Host residue](clustered-observability.md#host-residue)). Every executor
record, uid claim, VM leaf, runtime directory, storage binding, TAP, filter chain and
executor temporary file is counted in one class:

- `Owned`: its VM's store record is live. A force-deleted or orphaned VM whose Delete
  never ran is counted here: the host cannot tell that its VirtualMachine is gone.
- `Tombstoned`: its placement's Delete completed on the host and nothing of the VM is
  live (a crash after the Delete's last step). The agent collects these itself (TAPs,
  VM leaves, runtime directories, executor temporary files), each re-checked under the
  VM's lock, at most 16 a minute, and audits the intent (with the tombstone's Delete) before each removal and the removal after it
  ([Tombstoned residue collection](per-host-agent-development.md#tombstoned-residue-collection-development-builds)).
  A storage binding stays with the storage layer's own retention.
- `Unrecorded` and `Inconsistent`: items the store cannot explain (a lost or replaced
  store, an unstamped TAP, a record or claim left without its store record).

Nothing else is removed because of the report. The counts of a Provider's hosts are summed
in `virtrigaud_host_residue_items{provider,class}`.

### For a long run of mixed lifecycle loops

Within one enrolment, per operation the host keeps about 600 B in the
operation store and one empty file per once-only step, and per deleted VM
about 215 B; the Kubernetes side keeps nothing per operation once the
operation is terminal, except events until their TTL. With the audit window
and the chain (both bounded, about 18 MiB together once the window is
full), a run of lifecycles of about three operations each needs about 2 KB
per lifecycle of the store's 256 MiB: roughly 120,000 lifecycles (about four
months at 1,000 a day) before the store refuses new operations, and one
witness inode per once-only step on the state filesystem. While the audit
window fills (its first 16,000 lifecycles or so) the store grows faster,
about 3.4 KB per lifecycle: a growth rate measured in that phase and
extrapolated puts the threshold closer than it is (about 80 days instead of
120 at 1,000 lifecycles a day). Re-key such a host
before the store reaches its threshold
([Store pressure procedure](per-host-agent-development.md#store-pressure-procedure)).
A run that force-deletes VMs, or orphans them on delete, leaves their claims
`Orphaned`, and their TAPs, uid claims and VM records on the host, for good.

## Limits

- With `--hosts-file`, a removed or revoked host stops being routed when the
  file changes on the Provider's disk, which for a mounted Secret is bounded
  by the kubelet's sync period; use `--hosts-secret` for a bound in seconds.
- With `--hosts-secret`, the bound holds while the API server is reachable.
  During an outage shorter than the fail-closed bound the last good host set
  is kept (reported by `Validate` and the metrics), so a revocation made
  meanwhile takes effect when the Provider reads the Secret again, or when it
  fails closed at the bound, whichever comes first.
- The chart's optional NetworkPolicies give provider pods no egress to the
  Kubernetes API server; with them enabled, a Provider started with
  `--hosts-secret` needs an additional egress rule to the API server.
- The Provider identity certificate comes from the Provider's credentials
  Secret (see [Provider identity certificate](#provider-identity-certificate));
  the Provider identity issuer is a development stand-in that the
  administrator provides, and the Provider reads a renewed certificate only
  when its pod restarts.
- `ListVMs` is served only with the owner filter. A per-host agent does not
  serve an unfiltered listing, so adoption from a per-host agent is not
  possible.
- The owner filter finds a VM by the owner its `Create` recorded. A VM made on
  a host outside VirtRigaud is not seen.
- The Provider verifies only the answer to its own `Hello`. It relays every
  other signed answer unchanged; verifying them is the manager's job.
- The breaker thresholds, the connection and call timeouts, the keepalive
  and the maximum connection age are fixed (not flags).
