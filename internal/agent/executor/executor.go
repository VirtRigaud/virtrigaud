/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Package executor defines how the per-host agent's operation store drives
// the component that performs an operation's effects on the host.
//
// This package holds the interface only. The store calls an Executor for each
// step of an operation, in order, after the step's intent is durable; it
// never calls one before the store's continuity is established and its
// recovery has run.
//
// Every step has a class:
//
//   - idempotent (neither Once nor Irreversible): re-running it is safe;
//   - Once: its effect must happen at most once. The store creates the
//     step's witness file, durably, before calling Run, and after a crash it
//     asks Inspect, by the operation's launch identity, whether the effect
//     exists; it never runs the step again;
//   - Irreversible: its effect cannot be undone (data loss, a guest-visible
//     effect). After a crash the store asks Goal whether the step's goal
//     state holds; it never runs the step again.
//
// A step may be both Once and Irreversible.
package executor

import (
	"context"
	"errors"
	"fmt"

	"github.com/projectbeskar/virtrigaud/internal/agent/residue"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// Step is one step of an operation's plan.
type Step struct {
	// Name identifies the step within its plan. Names are unique in a plan.
	Name string
	// Once marks a step whose effect must happen at most once.
	Once bool
	// Irreversible marks a step whose effect cannot be undone.
	Irreversible bool
	// Resumed is set by the operation store on the step it runs when an
	// earlier agent process (before an agent restart or a host power loss)
	// recorded the step's intent and the store's recovery found it: the step
	// may have begun before. It is set on the first run of the step in the
	// restarted process only: a retry of it in the same process (a run that
	// stopped or ended on a store error) is not resumed. A plan never sets
	// it.
	Resumed bool
}

// Operation identifies the operation a step belongs to. It carries no
// request bytes except Payload, which the store never writes anywhere.
type Operation struct {
	// OpID is the operation's 16-byte identifier. It is the launch identity
	// an executor stamps on everything it creates for the operation, so that
	// Inspect can find the operation's effects.
	OpID []byte
	// VMUID is the VirtualMachine metadata.uid.
	VMUID string
	// BindingID is the VM's placement identifier on this host.
	BindingID []byte
	// Kind is the operation kind.
	Kind providerv1.OperationKind
	// Attempt is the attempt number.
	Attempt uint64
	// Payload is the verified request, held in memory only for the duration
	// of the call. It is nil when the store resumes an operation after a
	// restart (its recovery runs, and the runners that recovery starts): the
	// store never writes request bytes, so nothing can give them back. An
	// executor whose step needs the request must then resolve that step by
	// inspection only (Inspect or Goal, reporting the effect present or
	// absent), or park it by failing without ErrNotPerformed, which leaves
	// the effect in doubt; it must never perform an effect it cannot
	// reconstruct, nor report a nil-payload step not performed unless that
	// is true. The development fake executor needs no payload.
	Payload []byte
}

// Evidence is what an inspection found.
type Evidence int

const (
	// EvidenceUnknown: the inspection could not decide. The store never
	// guesses from it.
	EvidenceUnknown Evidence = iota
	// EvidencePresent: the step's effect for this operation exists.
	EvidencePresent
	// EvidenceAbsent: the step's effect for this operation positively does
	// not exist.
	EvidenceAbsent
)

// ErrNotPerformed is returned (wrapped) by Run when the step definitely did
// not perform its effect. Any other error leaves the effect in doubt.
var ErrNotPerformed = errors.New("step not performed")

// ErrNoCapacity is returned (wrapped) by Run, together with ErrNotPerformed,
// when the step was refused because the host has no room for its effect now
// (for example, the host's VM leaf cap is reached). It is a clean, retryable
// failure: a step of an operation that has not begun a Once or Irreversible
// step fails the operation clean with the store's capacity reason, so the
// manager sends a new attempt after its backoff. Without ErrNotPerformed it
// means nothing: the effect is then in doubt as for any other error.
var ErrNoCapacity = errors.New("the host has no capacity for the step now")

// ErrHostNotReady is returned (wrapped) by Run, together with
// ErrNotPerformed, when the step was refused before it changed or recorded
// anything because something it depends on, on the host, is not ready yet
// (for example, a storage pool whose start-up recovery has not finished
// after a power loss). It may succeed later. A step of an operation that
// already began an earlier Once or Irreversible step is then run again by
// the operation store, bounded, instead of failing the operation dirty.
// Without ErrNotPerformed it means nothing: the effect is then in doubt as
// for any other error.
var ErrHostNotReady = errors.New("something the step depends on is not ready on the host yet")

// ErrHelperUnavailable is returned (wrapped) by Run, Inspect or Goal when a
// host helper it needs gave no answer (its socket refuses, it stopped, it
// timed out). It says nothing about the step's effect: only ErrNotPerformed
// does. The operation store then waits for the helper, however long that
// takes, instead of recording the outcome unknown:
//
//   - an idempotent step runs again, which its class allows, except
//     StepPrepareStorage, which is inspected. An executor must therefore not
//     return it from a run that had an effect it would not repeat;
//   - with ErrNotPerformed, a step of a Delete that began an earlier Once or
//     Irreversible step starts afresh, as for ErrHostNotReady;
//   - an inspection or a goal check is made again.
var ErrHelperUnavailable = errors.New("a host helper does not answer")

// ErrUnsupportedKind is returned (wrapped) by Plan for a kind the executor
// does not implement.
var ErrUnsupportedKind = errors.New("operation kind not supported by this executor")

// Executor performs operation steps on the host.
//
// Implementations must be safe for concurrent use for different operations.
// The store never calls Run twice concurrently for the same operation.
type Executor interface {
	// Plan returns the steps of an operation of kind, in order. It returns
	// the same plan for the same kind for the life of an enrolment.
	Plan(kind providerv1.OperationKind) ([]Step, error)
	// Run performs step of op. It returns nil only when the effect is done.
	Run(ctx context.Context, op Operation, step Step) error
	// Inspect reports, by op's launch identity, whether step's effect for op
	// exists. It is asked about Once steps whose witness exists, and about
	// steps whose Run did not finish cleanly.
	Inspect(ctx context.Context, op Operation, step Step) (Evidence, error)
	// Goal reports whether the goal state of an Irreversible step holds for
	// op (for example: the file is absent, the process positively absent).
	Goal(ctx context.Context, op Operation, step Step) (bool, error)
}

// VMState is what an executor can read about one VM on the host.
type VMState struct {
	// Exists reports whether the VM is on the host.
	Exists bool
	// Running reports whether it is powered on.
	Running bool
}

// Describer is implemented by an executor that can read a VM's state, for the
// agent's Describe answers.
type Describer interface {
	// Describe reads the state of the VM vmUID. A VM that is not on the
	// host is the zero VMState and no error.
	Describe(ctx context.Context, vmUID string) (VMState, error)
}

// VMHolder is implemented by an executor whose steps each run under a
// per-VM lock. The operation store admits a placement delete under it
// (opstore.Store.AdminDelete): while the lock is held no step of the VM
// runs, so the VMM state read under it stays true until the Delete the
// store commits under it runs its first step. An executor that does not
// implement it gives no placement delete: the store refuses it.
type VMHolder interface {
	// HoldVM takes vmUID's lock, waiting for it until ctx ends, and reads
	// under it whether a VMM of the VM is found (running or not). It
	// returns the lock's release; on an error it holds nothing (a VMM that
	// cannot be read is never "not found").
	HoldVM(ctx context.Context, vmUID string) (release func(), vmm bool, err error)
}

// RequestOptional is implemented by an executor that runs some kinds of
// operation without their request bytes (Operation.Payload). A store with
// the ledger gate starts an accepted operation without its request bytes
// (lost by a restart) only for such a kind; for any other kind, or an
// executor that does not implement it, the operation waits for a delivery of
// the same op_id to bring them again.
type RequestOptional interface {
	// RunsWithoutRequest reports whether every step of kind can be run
	// without the request bytes.
	RunsWithoutRequest(kind providerv1.OperationKind) bool
}

// StepRequestOptional is implemented by an executor that runs some steps of
// a kind that needs its request bytes (RequestOptional) without them. A
// store with the ledger gate resumes an operation that a restart left with a
// step intent and without its request bytes only when its next step runs
// without them; otherwise the operation waits, for a bounded time, for a
// delivery of the same op_id to bring them again. An executor that does not
// implement it needs the request bytes for every step of such a kind.
type StepRequestOptional interface {
	// StepRunsWithoutRequest reports whether the step named step of kind
	// can be run without the request bytes.
	StepRunsWithoutRequest(kind providerv1.OperationKind, step string) bool
}

// Trace is what a trace scan found among the objects an executor owns on
// the host.
type Trace struct {
	// Op reports an object stamped with the operation's launch identity
	// (its op_id): an effect, or the record of an effect begun.
	Op bool
	// Placement reports, for a Create, a VM with the operation's VM UID and
	// binding: the placement the Create would have made.
	Placement bool
}

// Found reports whether the scan found anything.
func (t Trace) Found() bool { return t.Op || t.Placement }

// TraceScanner is implemented by an executor that can scan the objects it
// owns on the host for a trace of one operation. The operation store asks
// it before it retires an operation it has no record of: a trace means the
// store lost a record whose operation left an effect. An executor that does
// not implement it, or whose scan fails, gives no retirement: the store
// never retires what it cannot scan for.
//
// Hard rules for an implementation:
//
//   - every object it stamps with an op_id (an effect, a log of an effect
//     begun) is created only after the operation's record is committed:
//     the store reads its records after the scan and treats a trace no
//     record explains as a lost record, so an object created before its
//     record would quarantine a healthy store;
//   - a scan must not block the operations it runs for long: it reads
//     without holding the locks its steps take (or holds them only for
//     bounded, short reads), because a Provider may ask for retirements as
//     often as the agent's per-Provider retirement limit allows.
type TraceScanner interface {
	// Traces scans every object the executor owns for op (its OpID, and for
	// a Create its VMUID and BindingID). It reads only; it never changes an
	// object. op carries no Payload.
	Traces(ctx context.Context, op Operation) (Trace, error)
}

// Stopper stops every VM an executor runs. The agent's shutdown command calls
// it only while the host itself is shutting down, rebooting, halting or
// powering off.
type Stopper interface {
	// StopAll stops every VM. It returns nil when nothing runs.
	StopAll(ctx context.Context) error
}

// StepPrepareStorage is the name of the step that prepares a VM's disks on
// the host (the Create plan's storage step).
const StepPrepareStorage = "prepare-storage"

// ErrPlanOrder reports a plan that breaks the storage ordering rule.
var ErrPlanOrder = errors.New("plan breaks the storage ordering rule")

// CheckPlanOrder enforces the storage ordering rule on a plan: the step that
// prepares storage is the last reversible step before the first step that
// is Once or Irreversible. That step's intent marks the operation
// irreversible before it runs, so no clean (definite) failure can be
// recorded after the disks were published while nothing marks the
// operation as having effects. A plan without the storage step passes.
func CheckPlanOrder(steps []Step) error {
	for i, st := range steps {
		if st.Name != StepPrepareStorage {
			continue
		}
		if st.Once || st.Irreversible {
			return fmt.Errorf("%w: %s must be a reversible step", ErrPlanOrder, StepPrepareStorage)
		}
		if i+1 >= len(steps) {
			return fmt.Errorf("%w: %s is the last step", ErrPlanOrder, StepPrepareStorage)
		}
		if next := steps[i+1]; !next.Once && !next.Irreversible {
			return fmt.Errorf("%w: the reversible step %q follows %s", ErrPlanOrder, next.Name, StepPrepareStorage)
		}
	}
	return nil
}

// ResidueScan is what an executor holds for VM placements on the host, for
// the agent's read-only residue report (package residue).
type ResidueScan struct {
	// Items are the executor's items: its VM records, uid claims, VM
	// leaves, runtime directories, TAPs and their filter chains, and its
	// temporary files.
	Items []residue.Item
	// Populated are the VM UIDs whose leaf is populated (a VMM runs).
	Populated map[string]bool
	// TapListOverflow reports that the TAPs could not be listed in one
	// answer: Items then holds no TAP and no filter chain.
	TapListOverflow bool
}

// ResidueScanner is implemented by an executor that can list what it holds
// for VM placements. A scan reads only: it never changes an object, and it
// takes no VM's lock (a step may run during it, which MutationSeq shows).
type ResidueScanner interface {
	// ResidueScan lists the executor's items. An error means the scan is
	// incomplete: no snapshot is taken from it.
	ResidueScan(ctx context.Context) (ResidueScan, error)
	// MutationSeq counts the executor's actions that may change what a scan
	// lists (a step that starts or ends, a network reconcile that made or
	// released a TAP, a stop of every VM), and nothing else (not a lock
	// taken only to read): a scan whose MutationSeq changed while it was
	// taken may have seen a VM mid-change, and is taken again.
	MutationSeq() uint64
}

// ResidueProof proves, from the operation store, that the placement (vm,
// binding) was deleted on this host and nothing of it is recorded in the
// store (binding nil: of the VM, for an item keyed by the VM UID alone), and
// records the intent to remove the item; any error leaves the residue in
// place. The agent's is *opstore.Store's ResidueCollectIntent (proof and
// intent audit record in one transaction).
type ResidueProof func(ctx context.Context, vm string, binding []byte) error

// ResidueOutcome is what one CollectResidue did.
type ResidueOutcome struct {
	// Removed is the number of objects removed (several TAPs of one
	// placement may be one item); 0 when the item was already gone or left.
	Removed int
	// Skipped names why the item was left in place ("" when it was not): a
	// condition of the collection rule that did not hold, or that could not
	// be read.
	Skipped string
}

// ResidueCollector is implemented by an executor that removes tombstoned
// residue: an item of a placement whose Delete this host completed. It
// removes an item only under its VM's lock, taken only when it is free,
// after it read again, under that lock, every condition of the rule: the
// executor holds no record or uid claim of the placement, the VM's leaf is
// absent or empty and no VMM of the VM is found, a TAP's stamp names
// exactly the placement, and then proof (the store's tombstone, and no
// live record). An item it cannot prove so is left; a missing item is
// already collected. Each removal is idempotent and independent of the
// others.
type ResidueCollector interface {
	// CollectResidue collects one item of a residue snapshot classified
	// TOMBSTONED. An error is a removal that failed after every condition
	// held: the item stays for the next pass.
	CollectResidue(ctx context.Context, it residue.Item, proof ResidueProof) (ResidueOutcome, error)
}
