# Clustered Provider observability: minimal metrics and log attribution

Development builds only. This is the minimal set the manager exposes so that every
action taken against a clustered Provider with per-host agents can be traced by
`op_id` and fencing epoch, and so that the number of hosts not yet activated, of
VMs held with an unknown outcome and of VMs woken by a Host change can be read
without grepping logs.

All metrics are on the manager's metrics endpoint. The label `provider` is the
Provider's `namespace/name`. No metric is labelled with an `op_id`, a VM name or
a uid.

## Metrics

| Metric | Type | Labels | Meaning |
|--------|------|--------|---------|
| `virtrigaud_fencing_hosts_enrolled` | gauge | `provider` | Hosts whose enrolment the manager read in fencing mode at a heartbeat since it started, whether or not it ever drove them. |
| `virtrigaud_fencing_hosts_not_activated` | gauge | `provider` | Enrolled hosts that have not completed their activation of the manager term's epoch: hosts never driven, hosts still activating (or at an older epoch), and every host while the manager holds no epoch for the Provider. `0` means all enrolled hosts are activated. Computed at scrape time. |
| `virtrigaud_vm_wake_events_total` | counter | `provider`, `reason` | Events that woke waiting VirtualMachines. An event that woke no VM is counted. |
| `virtrigaud_vm_wake_vms` | histogram | `provider`, `reason` | VMs woken by one event. `_sum` is the total of VMs woken; `_count` equals the events. |
| `virtrigaud_operation_attempts_total` | counter | `provider`, `kind` | Signed operation attempts the manager recorded (marker `Prepared`). `kind` is `Create`, `Delete`, `PowerOn`, `PowerOff`, `Reboot`, `ShutdownGraceful` or `Reconfigure`. |
| `virtrigaud_operation_outcomes_total` | counter | `provider`, `kind`, `outcome` | Terminal outcomes of attempts: `Succeeded`, `FailedClean`, `FailedDirty`, `Retired`, `Cancelled`, `Rejected`, `Superseded`; plus `OutcomeUnknown`, counted once each time a VM enters the OutcomeUnknown hold (not at every re-check). |
| `virtrigaud_operation_outcome_unknown_vms` | gauge | `provider` | VirtualMachines currently held with `Ready=False`, reason `OperationOutcomeUnknown`. Updated when a VM is reconciled or deleted. |
| `virtrigaud_host_residue_items` | gauge | `provider`, `class` | Items the Provider's hosts hold for VM placements, summed over its hosts, by residue class (`Owned`, `Tombstoned`, `Unrecorded`, `Inconsistent`), from each host's last verified residue report ([Host residue](#host-residue)). A host without a current measured report (none, not measured, or stale) is not counted. |
| `virtrigaud_host_agent_store_live_bytes` | gauge | `namespace`, `host` | Live size in bytes of the Host's per-host agent operation store, from the agent's last verified answer: the size admission compares with the threshold ([Store size](per-host-agent-development.md#store-size)). |
| `virtrigaud_host_agent_store_threshold_bytes` | gauge | `namespace`, `host` | The store's size threshold from the same answer: above it the agent refuses new operations (`STORE_FULL`). Both series exist only while the Host's last verified answer measured the store ([Host store capacity](#host-store-capacity)). |
| `virtrigaud_host_agent_state_disk_free_bytes` | gauge | `namespace`, `host` | Free space of the filesystem that holds the state directory of the Host's per-host agent, from the agent's last verified answer ([Host state filesystem](#host-state-filesystem)). |
| `virtrigaud_host_agent_state_disk_reserve_bytes` | gauge | `namespace`, `host` | The free space below which the agent refuses new operations (`STATE_DISK_LOW`), until twice as much is free, from the same answer. |
| `virtrigaud_host_agent_state_disk_free_inodes` | gauge | `namespace`, `host` | Free inodes of that filesystem, from the same answer. No series for a filesystem without a fixed number of inodes. |
| `virtrigaud_host_agent_state_disk_reserve_inodes` | gauge | `namespace`, `host` | The number of free inodes below which the agent refuses new operations. Exists with the series above. |
| `virtrigaud_host_agent_state_disk_refusing` | gauge | `namespace`, `host` | `1` while the agent refuses new operations for that filesystem, because it is low or because a ready agent cannot measure it; otherwise `0`. The agent refuses until twice its reserve is free again, so the numbers alone do not tell. |
| `virtrigaud_host_agent_state_disk_not_measured` | gauge | `namespace`, `host` | `1` while a ready agent cannot measure that filesystem, and refuses new operations for it; `0` while it measures it. While it is `1`, `refusing` is `1` too, and the four series with numbers do not exist. |
| `virtrigaud_fencing_recovery_action_outcomes_total` | counter | `provider`, `action`, `outcome` | [FencingRecoveryRequests](per-host-agent-development.md) that reached a final phase, once per request when the phase becomes final: `outcome` is `Completed`, `Failed`, `Expired` or `Rejected`; `action` is the request's action (`operation_reinspect`, `operation_release`, `claim_release`, `placement_delete`, and so on). |
| `virtrigaud_fencing_placement_delete_total` | counter | `provider`, `outcome` | The `placement_delete` requests of the metric above, on their own, by final phase. |
| `virtrigaud_fencing_recovery_requests` | gauge | `provider`, `action`, `phase` | FencingRecoveryRequests that exist, by phase (`None` while a request has none yet). Requests in a final phase are kept by design, so the final-phase series only grow until an operator deletes requests. Computed at scrape time from the manager's cache. |

Existing related metrics: `virtrigaud_fencing_activation_incomplete_hosts` and
`virtrigaud_fencing_activation_incomplete_oldest_seconds` count only hosts whose
activation the manager has tried; `virtrigaud_fencing_hosts_not_activated` also
counts the hosts it never drove.

### Wake reasons

The `reason` label of the wake metrics names the set of waiters consulted:

| Reason | Event |
|--------|-------|
| `capacity_released` | Another VM released capacity on the Provider (waiters for capacity). |
| `host_capacity` | A Host of the Provider changed in a way that may free capacity, or became Ready (waiters for capacity). |
| `host_ready` | A Host became Ready for a power-on (VMs held until it is). |
| `epoch_committed` | An epoch was committed for the Provider (VMs held for a host answer). |
| `host_send_ready` | A host became ready to be sent operations (VMs held for it). |
| `host_network_report` | A Host's verified network report (`reportedLabels`) or its `AgentAnswerVerified` status changed (VMs held `HostCannotEnforce` on it, including after its agent refused their network authorisation). |

The wake is not rate-bounded. A flapping Host shows as a rate of
`virtrigaud_vm_wake_events_total` with a large `virtrigaud_vm_wake_vms` sum.

### Host residue

Each heartbeat asks the host's agent for its read-only residue report: what the host
holds for VM placements (store and executor VM records, uid claims, VM leaves, runtime
directories, storage bindings, TAPs and their filter chains, executor temporary files),
each item classified against the host's operation store. Only a report in a verified
signed answer is used. The manager mirrors it into `Host.status.agentResidue` (counts by
class and kind, and up to 16 placements that are not `Owned`, named by VM UID and
binding only: never the VirtualMachine's namespace or name) and sets the Host condition
`HostResidue`:

| Status | Reason | Meaning |
|--------|--------|---------|
| `False` | `None` | Every item belongs to a VM the host's store records. |
| `True` | `Inconsistent` | An item the store does not explain: an executor record or uid claim without a store record, an item of another placement of a recorded VM, a leaf or runtime directory of a VM with no record, a TAP of the agent's name shape whose stamp does not parse. |
| `True` | `Unrecorded` | An item of a placement of which the store holds neither a record nor a tombstone (a lost or replaced store). |
| `True` | `TapListOverflow` | The host has more TAPs than one list answer of its net helper holds, so its TAPs are not counted. |
| `True` | `Tombstoned` | Only items of placements whose Delete completed on the host (a crash after the Delete's last step). The agent collects these itself within a few minutes; one that stays was left for a reason (a storage binding, or a condition of the collection rule that does not hold), see [Tombstoned residue collection](per-host-agent-development.md#tombstoned-residue-collection-development-builds). |
| `True` | `LeftoverOperation` | An operation of a VirtualMachine that is gone still holds its placement, and nothing settles it by itself. The message names the operation and the recovery request to file ([Left-over operations](fencing-recovery-requests.md#left-over-operations)). A more serious reason goes first; the message then names the operation too. Placements without a recorded owner (made by an older agent) are skipped. |
| `Unknown` | `NotMeasured` | The agent has no snapshot yet. |
| `Unknown` | `NotReported` | The verified answer carries no report although an earlier one did. |
| `Unknown` | `Stale` | The last heartbeat got no verified answer, or the agent's snapshot is older than three minutes (its collection keeps failing). |

A Warning event `HostResidue` is recorded when the condition becomes `True`, and a
Normal one when it returns to `False`. The condition is detective only: it never gates
scheduling, and the manager removes nothing because of it (only the agent collects its
own tombstoned residue). The event and condition message say so by reason: `Tombstoned`
items are collected by the agent automatically once it proves them unowned; `Unrecorded`,
`Inconsistent` and `TapListOverflow` are reported only and never removed automatically (for a
VM that is gone, the operator action `placement_delete`). An agent that does not report residue
leaves the condition and `agentResidue` absent. `agentResidue` changes only when the
report's content changes (`observedAt` is when that content was first verified;
`snapshotAt` is when the agent took the snapshot, rounded down to five minutes). A
heartbeat that gets no verified answer (including a host held because its store
regressed, and one whose enrolment the manager no longer holds) keeps the mirror and
makes the condition `Unknown`/`Stale`; so does a verified report whose snapshot is older
than three minutes. A revoked host loses both. A host whose condition is `Stale` is not counted in
`virtrigaud_host_residue_items`. Both are removed when the host is no longer polled for
signed answers.

```sh
kubectl -n <provider-namespace> get host <host> -o jsonpath='{.status.agentResidue}'
kubectl -n <provider-namespace> get host <host> \
  -o jsonpath='{.status.conditions[?(@.type=="HostResidue")]}'
```

### Host store capacity

The two `virtrigaud_host_agent_store_*` gauges carry the store capacity of each
verified host answer, the same report the Host condition `AgentStorePressure` is
set from. A Host's series are removed when its answer does not measure the store
(`NOT_MEASURED`, or an agent too old to report it), when a heartbeat gets no
verified answer, when the Host is no longer polled for, or cannot be checked
with, signed answers, and when the Host is deleted: a value is never older than
the last verified answer, and alerts on them go quiet rather than fire on a
stale size. So a `VirtRigaudHostAgentStoreFull` alert resolves when the host's
heartbeats stop getting verified answers, although its store may still be
full: the Host condition `AgentStorePressure` keeps a `True` until a verified
answer lifts it, and is the record to check then (alongside
`AgentAnswerVerified`). Each side of the alert expressions is reduced with
`max by (namespace, host)`, so that two manager pods exposing the series during
a rollout do not break the match.

The chart's `PrometheusRule` (`observability.prometheus.prometheusRule.enabled`)
has three alerts on them, in the group `virtrigaud.agent-store.rules`:

| Alert | Fires when | Severity |
|-------|------------|----------|
| `VirtRigaudHostAgentStoreFull` | the live size is above the threshold for 1 minute: the agent refuses every new operation on the host, a Delete included | critical |
| `VirtRigaudHostAgentStoreNearlyFull` | the live size is at or above three quarters of the threshold for 15 minutes | warning |
| `VirtRigaudHostAgentStoreFillsWithin14Days` | at the last day's growth rate (`predict_linear` over one day), the store reaches the threshold within 14 days, for one hour | warning |

Each points at the procedure in
[Store pressure](per-host-agent-development.md#store-pressure-procedure).

### Host state filesystem

The `virtrigaud_host_agent_state_disk_*` gauges carry the free space of the
filesystem that holds each agent's state directory, the same report the Host
condition `AgentStateDiskPressure` is set from. They exist only while the Host's
last verified answer measured the filesystem, and go in the cases the store
gauges above go in, so their alerts resolve too when the heartbeats stop getting
verified answers: check the condition then. While a ready agent cannot measure the
filesystem, it refuses new operations too: `virtrigaud_host_agent_state_disk_refusing`
and `virtrigaud_host_agent_state_disk_not_measured` are then `1`, and the series with
numbers are gone. An agent that takes no operation anyway
(quarantined, not ready yet, or a release build) has no series at all.

The same `PrometheusRule` has two alerts on them, in the group
`virtrigaud.agent-state-disk.rules`:

| Alert | Fires when | Severity |
|-------|------------|----------|
| `VirtRigaudHostAgentStateDiskRefusing` | the agent has refused new operations, a Delete included, for 1 minute, because the filesystem is low on free space or inodes or cannot be measured. It keeps firing when one cause follows the other; the Host condition says which it is | critical |
| `VirtRigaudHostAgentStateDiskNearlyLow` | less than four times the reserve has been free, in bytes or in inodes, for 15 minutes | warning |

What to do is in
[Free space on the state filesystem](per-host-agent-development.md#free-space-on-the-state-filesystem).
A re-key does not give disk space back.

### Limits

- `virtrigaud_fencing_hosts_enrolled` is rebuilt from heartbeats after a manager
  restart; until a host's first heartbeat it is not counted.
- `virtrigaud_operation_outcome_unknown_vms` counts only the OperationOutcomeUnknown
  hold of signed operations. The unknown-outcome states of clones, snapshots and
  migrations have their own conditions and are not included.
- The per-host agent has no metrics endpoint (it would be an extra network
  surface on the host), so it exports no counters. Its operation outcomes are in
  its log (below) and in the signed host answers the manager reads; its residue
  counts are in its signed residue report, which
  `virtrigaud_host_residue_items` sums.
- `virtrigaud_host_residue_items` is rebuilt from heartbeats after a manager
  restart; a host is counted from its first verified measured report.

## Log attribution

Every line that sends, receives or concludes a mutation carries the same
structured fields in the manager, the Provider and the agent:

| Field | Meaning |
|-------|---------|
| `op_id` | The operation id, lower-case hex (16 bytes). |
| `epoch` | The counter of the fencing epoch: the manager's term epoch (manager lines), or the epoch in the operation's grant (Provider and agent lines). `0` when none is held or the grant carries none. |

Where each is logged:

- Manager: attempt recorded, sent, accepted, not accepted, answered, closed
  (`Operation attempt is over`, with `outcome`), superseded, acknowledged, held on
  an intent or host check, retired, and the lines of its poll of the host
  (`internal/controller/virtualmachine_operation_*.go`, `host_ledger_retire.go`,
  `host_fencing.go`). The generic hold line (`Operation-identity hold`) carries
  `op_id` only.
- Provider: each relayed mutation (`mutation relayed`, `mutation not answered by
  the host's agent`, `mutation not relayed`) with `method`, `host`, `op_id` and
  `epoch` read from the grant's body. Nothing else of the grant is logged.
- Agent: the `operation decision` lines carry `op_id` and `epoch` (the grant's).
  The step, operation-event and runner lines carry `op_id` only: they do not
  hold the grant. Find the epoch of an operation on its decision line.

Filter one operation across the three logs with `op_id=<hex>`; filter by term
with `epoch=<n>`. Secrets, grants and request bytes are not logged.
