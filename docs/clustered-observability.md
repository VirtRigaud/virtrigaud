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

### Limits

- `virtrigaud_fencing_hosts_enrolled` is rebuilt from heartbeats after a manager
  restart; until a host's first heartbeat it is not counted.
- `virtrigaud_operation_outcome_unknown_vms` counts only the OperationOutcomeUnknown
  hold of signed operations. The unknown-outcome states of clones, snapshots and
  migrations have their own conditions and are not included.
- The per-host agent has no metrics endpoint (it would be an extra network
  surface on the host), so it exports no counters. Its operation outcomes are in
  its log (below) and in the signed host answers the manager reads.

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
