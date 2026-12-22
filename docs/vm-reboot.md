# Rebooting a VirtualMachine

`spec.rebootRequestedAt` asks the operator to reboot a VirtualMachine once. It
works like `kubectl rollout restart`: you set the field to the current time,
and the operator reboots the VM once for that value. To reboot again, set a
later time.

```sh
vrtg vm reboot web-1 -n default
```

or, without `vrtg`:

```sh
kubectl patch vm web-1 -n default --type merge \
  -p "{\"spec\":{\"rebootRequestedAt\":\"$(date -u +%Y-%m-%dT%H:%M:%SZ)\"}}"
```

## Fields

| Field | Written by | Meaning |
|---|---|---|
| `spec.rebootRequestedAt` | you | The time of the reboot request (RFC 3339). A value later than `status.lastRebootRequestedAt` asks for one reboot. |
| `status.lastRebootRequestedAt` | the operator | The request the operator has acted on: it rebooted the VM, or it recorded why it did not. |
| `status.rebootInProgress` | the operator | A reboot the operator has recorded and sent, or is about to send, and whose outcome it has not recorded yet. It is cleared when `status.lastRebootRequestedAt` is set. |
| `metadata.annotations["virtrigaud.io/last-reboot-requested-at"]` | the operator | The latest request the operator has taken up (RFC 3339): the later of `status.lastRebootRequestedAt` and `status.rebootInProgress.requestedAt`, written before a reboot is sent. A manager unaware of those fields does not erase it. It stands in for them only while both are absent ([status lost to an older manager](#status-lost-to-an-older-manager)). |

The `RebootRequested` condition and the VM's events say what happened to each
request. The condition never changes `Ready` or `status.phase`.

## What the operator does

The operator decides a pending request after it has described the VM, and
before it reconciles the VM's power state and size:

| The VM | What happens | `RebootRequested` |
|---|---|---|
| Observed `On`, and `spec.powerState` is `On` (or unset) | One reboot through the Provider's power operation. | `True/RebootInProgress`, then `False/RebootCompleted` |
| `spec.powerState` is `Off` or `OffGraceful` | The power change wins. The request is recorded as not applied, and the VM is powered off as usual. | `False/RebootNotAppliedPowerOff` |
| Observed `Off` (and `spec.powerState` asks for `On`) | The request is recorded as not applied. The VM is powered on as usual. | `False/RebootNotAppliedVMOff` |
| Observed `Suspended` or `Unknown`, or no power state reported yet | The request waits until the VM is `On` or `Off`. | `True/RebootWaiting` |
| The source of a `VMMigration` in progress (any phase but `Ready`, or `Failed` with retries left) | The request waits until the migration is over: a reboot could break its snapshot or disk export. | `True/RebootWaiting` (the message names the migration) |
| A task or a signed operation is already in flight | The request waits until that is over, and is then decided as above. | (unchanged) |

A request that waits is still subject to the maximum age: once it is older
than `--reboot-request-max-age` it is recorded as `RebootExpired`.

Other outcomes:

| Reason | Meaning |
|---|---|
| `RebootUnsupported` | The Provider answered that it does not support a reboot (gRPC `Unimplemented` or a `NotSupported` error). The request is recorded and the VM is not failed. |
| `RebootRefused` | The Provider proved it did not perform the reboot. For a Provider that requires operation identity: the signed Reboot attempt ended `Rejected`, `Retired`, `Cancelled` or `FailedClean`. For any other Provider: it refused the reboot because the VM at `status.id` is not this VirtualMachine's (`VM_NOT_OWNED`), its owner stamp cannot be read, or it is a template or image artifact; `Ready` then carries the same hold as for a refused power operation. |
| `RebootFailed` | The Provider answered the reboot with an error, or its task failed. Whether the guest rebooted is not known. |
| `RebootOutcomeUnknown` | The operator cannot tell whether a reboot it recorded was performed. This happens when it restarted after recording the reboot and before it stored the Provider's answer, or when a signed Reboot attempt ended `FailedDirty` or `Superseded`. The reboot is not sent again for that request. |
| `RebootExpired` | The request was older than the manager's `--reboot-request-max-age` (Helm `manager.rebootRequestMaxAge`, default `15m`; `0` sets no limit) when it would have been acted on: the VM had been waiting (Suspended, Unknown, the source of a migration in progress), or a reboot the Provider did not perform was still being sent again. It is recorded and nothing is rebooted, so a reboot never happens long after it was asked for. The age is measured with the operator's clock against the client's value, so a client clock that runs behind shortens the time a request may wait, by the amount of the skew. |
| `RebootNotAppliedPredatesVM` | The request is not later than the VirtualMachine's `metadata.creationTimestamp` (at whole seconds), so it was made before this VM existed (a manifest applied again with an old value, for example). It is recorded and nothing is rebooted. |
| `RebootNotAppliedFuture` | The value was more than five minutes ahead of the operator's clock when the operator first saw it. It is recorded as not applied: `status.lastRebootRequestedAt` is set to it, so it never fires when the clock reaches it. A further request is acted on only once it is later than that value. |

A reboot that the Provider proves it did not perform (the request never
reached the Provider, or the Provider says it did nothing, for example because
the host could not be reached) is not recorded. It is sent again after a
backoff (5 seconds, doubling to 2 minutes, `RebootWaiting` meanwhile), until it
is performed, refused or expired (`RebootExpired`).

To ask again after `RebootRefused`, `RebootFailed`, `RebootOutcomeUnknown` or a
not-applied reason, set `spec.rebootRequestedAt` to the current time.

## Changing or clearing the value

- **A later value** asks for a new reboot, including while an earlier reboot
  is still in progress. That reboot finishes and is recorded first, then the
  new value is decided.
- **The same value** asks for nothing.
- **An earlier value** (the time moved backwards) is accepted and ignored. It
  is not later than `status.lastRebootRequestedAt`, so it asks for nothing.
- **Clearing the field** is always allowed and does nothing. A reboot already
  sent is still finished and recorded.

**Precision.** Kubernetes stores these times at whole seconds, and the operator
compares them at whole seconds: with each other, and with the VM's
`metadata.creationTimestamp`. A request made in the same second as the one
before it asks for nothing, and a request made in the same second the
VirtualMachine was created is recorded as `RebootNotAppliedPredatesVM`. Wait a
second and ask again (`vrtg vm reboot` warns in both cases).

## Never twice for one value

The operator never sends two reboots for one value, also across a manager
restart. Before it sends a reboot, it writes `status.rebootInProgress`. A
reconcile that finds that record does not send the reboot again. Instead it
learns the outcome:

- **Providers that do not require operation identity** (vSphere, libvirt,
  Proxmox, mock). When the Provider runs the reboot as a task, the task is
  stored in `status.rebootInProgress.taskRef` and `status.lastTaskRef` and
  polled like any power task. The request is recorded when the task ends. When
  there is no task to poll, the operator could not store the Provider's answer
  before it restarted, so it cannot tell whether the reboot was sent. The
  request is recorded as `RebootOutcomeUnknown` and not sent again. A reboot
  is therefore sent at most once per value.
- **Providers that require operation identity** (the per-host-agent Cloud
  Hypervisor Provider, development builds only). The reboot is a signed
  `Reboot` operation attempt with the same identity, intent Secret, re-send
  and outcome machinery as `PowerOn` and `PowerOff`
  ([operation grants](operation-grants-manager.md)). `status.rebootInProgress.previousAttempt`
  holds the number of the VM's latest `Reboot` attempt before this one, so the
  next attempt belongs to this request. A re-sent attempt keeps its `op_id`,
  and the host de-duplicates it. If no such attempt was written yet, nothing
  was sent, and the attempt is started.

The record is also protected against a stale view of the VirtualMachine (an
informer cache that lags the API server, or a second manager):

- The record is written with the VM's `resourceVersion` as a precondition, so
  nothing is sent from a stale copy.
- A record without a task is recorded as `RebootOutcomeUnknown` only after the
  API server confirms it: the stored VM still has that record, with no task,
  and a `status.lastRebootRequestedAt` earlier than its request.
- When the write that records an outcome meets a conflict, the operator reads
  the VM again and writes the reboot fields only if they are still the ones it
  decided from. Otherwise it writes nothing and reconciles the VM again.
  `status.lastRebootRequestedAt` never moves backwards.

### Status lost to an older manager

A manager that does not know `status.lastRebootRequestedAt` and
`status.rebootInProgress` (for example v0.4.3, after a rollback) replaces the
whole status when it writes it, so both fields are lost while
`spec.rebootRequestedAt` stays. An older manager keeps a VirtualMachine's
annotations, so the operator also keeps its reboot record in the annotation
`virtrigaud.io/last-reboot-requested-at`: the later of
`status.lastRebootRequestedAt` and `status.rebootInProgress.requestedAt`.

The annotation is written before a reboot is sent. The status subresource
ignores metadata, so the two are separate writes. First the operator writes
`status.rebootInProgress`. Then it writes the annotation with the VM's
`resourceVersion` as a precondition. Only then does it send the reboot. If the
annotation write fails, nothing is sent. The record is cleared in the same
reconcile and the request is decided again later. If that clear cannot be
written either, the request is later recorded as `RebootOutcomeUnknown`, and
still nothing is sent. So the annotation covers every reboot the operator has
sent.

At the start of every reconcile, before any reboot request is decided:

- **The status holds a reboot record** (either field set). The status wins.
  The annotation is rewritten from it whenever it holds another value. This
  gives an annotation to a VM whose request was recorded by a release that
  wrote none, and follows an administrator who moves the status record back.
- **The status holds no reboot record and the annotation names a request.**
  `status.lastRebootRequestedAt` is restored from the annotation, so the
  request is never acted on again. A `RebootRecordRestored` Warning event
  names the value. The `RebootRequested` condition survives an older manager.
  If it shows the request recorded with a final reason (`RebootCompleted`, a
  not-applied reason, `RebootFailed`, ...), that reason stays. Otherwise
  (`RebootInProgress`, `RebootWaiting`, or no condition), the reboot may have
  been sent and its outcome is not known. The request is recorded as
  `RebootOutcomeUnknown`, with its Warning event. If the restore cannot be
  written, the reconcile stops there and nothing is sent.
- **The annotation is not an RFC 3339 time, or is more than five minutes in
  the future and not `spec.rebootRequestedAt` itself.** It is not used, so a
  far-future value cannot hold back requests up to it. It is removed, with a
  `RebootRecordIgnored` Warning event that names the value. A far-future
  request that the operator recorded as `RebootNotAppliedFuture` is the
  request itself, so it is still honoured.

A request later than the recorded value still asks for one reboot.

When the operator clears a record without sending, for example when the
Provider proved it did not perform the reboot (`RebootWaiting`, retried after
a backoff), it lowers the annotation to the status again. If that lowering
cannot be written, and an older manager drops the status before the next
reconcile, the request errs on the side of not rebooting. After the re-upgrade
it is recorded as `RebootOutcomeUnknown` and not retried. To ask again, set
`spec.rebootRequestedAt` to the current time.

Two cases can still run a request again, and both need several steps to line
up:

- **A far-future record, then a rollback, then an older request.** The
  recorded value is a far-future request (`RebootNotAppliedFuture`, so the
  annotation holds that same value). An older manager drops the status, and
  `spec.rebootRequestedAt` is then moved back to an older request whose reboot
  was already sent. The far-future annotation no longer matches the request,
  so it is ignored. The older request runs again if it is still within
  `--reboot-request-max-age`.
- **A removed annotation, then a rollback.** A replace-style write removes the
  annotation, and an older manager drops the status before the operator's
  next reconcile writes the annotation back.

## Admission

When the VirtualMachine validating webhook (`vvirtualmachine.kb.io`) is
installed, it refuses a `spec.rebootRequestedAt` that is set, or changed, to a
time more than five minutes in the future. Clearing the field, keeping it
unchanged and moving it backwards are admitted, and so is every update of a
VirtualMachine that is being deleted. The Helm chart installs this webhook's
configuration whenever `webhooks.enabled=true`, whether or not
`manager.maxDiskSize` is set. Without `manager.maxDiskSize` its
`failurePolicy` is `Ignore`: if the manager cannot be reached, the request is
admitted and the operator's own check below applies. With
`manager.maxDiskSize` set it uses `webhooks.validating.failurePolicy`. The
check cannot be a CRD validation rule, because CRD rules cannot read the
current time. The operator does not depend on it: the first time it sees a value more
than five minutes ahead of its clock, it records the value as not applied
(`RebootNotAppliedFuture`) and sets `status.lastRebootRequestedAt` to it. Such a
value therefore never fires later, and any request up to it is ignored, so do
not set a future value: use the current time.

The same webhook guards the annotation `virtrigaud.io/last-reboot-requested-at`.
On create, a value more than five minutes in the future is refused unless it
is `spec.rebootRequestedAt` itself. On update, the webhook admits three things:

- The annotation kept unchanged, whatever it holds, so an older manager's
  update that carries it as read is admitted.
- The annotation removed, so a replace-style write that does not carry it
  succeeds (`kubectl replace`, `kubectl edit` that drops the line, a GitOps
  replace). While the status holds a reboot record, the operator writes the
  annotation again. That happens on the VM's next reconcile, periodic (at
  most a few minutes) or for any other reason, and always before it sends a
  reboot.
- The annotation set to the value the operator keeps for the stored status:
  the later of `status.lastRebootRequestedAt` and
  `status.rebootInProgress.requestedAt`.

Setting any other value is refused. The operator's own writes always match:
each is made with the `resourceVersion` of the status it is derived from. That
includes the write before a reboot is sent, when the stored status already
holds `status.rebootInProgress`.

To recover from a far-future value before the clock reaches it, first set
`spec.rebootRequestedAt` to the current time. It asks for nothing yet, because
it is not later than the recorded value. Then an administrator moves the
recorded value back to a time earlier than that request, such as the VM's
creation time, through the status subresource. That needs `patch` on
`virtualmachines/status`, which VM owners normally do not have:

```sh
created=$(kubectl get vm X -o jsonpath='{.metadata.creationTimestamp}')
kubectl patch vm X --subresource=status --type=merge \
  -p "{\"status\":{\"lastRebootRequestedAt\":\"${created}\"}}"
```

The operator acts on the request, because it is now later than the recorded
value, and rewrites the annotation from the status field. Do not clear the
field (`null`) instead: the operator restores a missing field from the
annotation ([status lost to an older manager](#status-lost-to-an-older-manager)),
so the far-future value would come back.

## What a reboot does on each Provider

| Provider | Reboot | Answer |
|---|---|---|
| vSphere | `RebootGuest` through VMware Tools. Tools must run in the guest, or the call fails (`RebootFailed`). | Synchronous |
| libvirt | A hard reset: the domain is destroyed (`virsh destroy`) and started again. | Synchronous |
| Proxmox | The PVE `reboot` power operation. | A PVE task (UPID), polled |
| mock | The VM stays `On`. | A task, polled |
| Cloud Hypervisor (per-host agent, development builds only) | The agent reboots the running VMM and waits until it runs. | A signed `Reboot` attempt |

## Permissions

`vrtg vm reboot` needs `patch` on `virtualmachines` in the VM's namespace.
`status.lastRebootRequestedAt` and `status.rebootInProgress` are written only
by the operator, through the status subresource. The annotation
`virtrigaud.io/last-reboot-requested-at` is written by the operator too, on the
VirtualMachine itself. With the webhook installed and reachable, a user can
only keep it, remove it (the operator writes it again while the status holds
a reboot record), or set it to the operator's value ([admission](#admission)). Without the webhook,
or when it cannot be reached (its `failurePolicy` is `Ignore` unless
`manager.maxDiskSize` is set), anyone with `patch` on `virtualmachines` can
write any value. The operator rewrites it from the status while the status
holds a reboot record, and ignores a far-future value that is not the request.

The annotation counts only while the status holds no reboot record, for
example after an older manager dropped it. In that window, a user with
`patch` on `virtualmachines` can remove the annotation, with or without the
webhook, and so have a request that was already handled performed once more.
Without the webhook, they can also set a value that makes a pending request
count as handled, so no reboot happens. Both affect only that VM's reboots,
which the same user can already request or withhold through
`spec.rebootRequestedAt`.
