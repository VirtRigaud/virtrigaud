//go:build virtrigaud_dev && linux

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

package cloudhypervisor

import (
	"context"
	"errors"
)

// The uid claims are the executor's first durable record of a VM: a claim is
// made before anything else of the VM, and removed after everything else.
// When they cannot be read (the directory, or one claim file), a VM whose
// claim is not among the readable ones is in doubt: the unreadable one may be
// its own. That is one problem of the host, not one of each VM, and it is
// reported as one:
//
//   - the executor keeps the host-level state (claimsUnreadable) from every
//     full read of the claims, and logs it once when it begins and once when
//     it ends (an error line naming the cause, never a claim's content);
//   - a Create that has nothing on this host (no record, no leaf, no VMM) is
//     refused at its prepare step, clean (not performed, before any claim,
//     leaf, binding, record, TAP or VMM), with a reason that names the host's
//     claim state; the manager sends a new attempt after its backoff, and
//     the refusals end when the claims can be read again;
//   - a VM with anything on this host is never refused clean: its step is in
//     doubt, which holds it until Inspect decides (as before).
//
// No new field of the host answer reports it (that is a contract change):
// the residue scan lists an unparsable claim as unrecorded residue, and fails
// (its snapshot goes stale) while the directory cannot be listed.

// errClaimsUnreadable is the reason of a Create refused while the host's uid
// claims cannot be read.
var errClaimsUnreadable = errors.New("cloudhypervisor: the host's uid-claim state cannot be read, so no new VM is accepted until it can")

// noteClaimState logs the host-level claim state when it changes. The state
// is that of the latest full read of every claim (records.claimsUnreadable),
// never the outcome of one VM's lookup: a VM whose own claim is readable
// finds it even while another is not, and that is no sign the claims can be
// read.
func (e *Executor) noteClaimState() {
	why := e.rec.claimsUnreadable()
	switch {
	case why != "" && e.claimsReported.CompareAndSwap(false, true):
		e.log.Error(errors.New(why), "the host's uid claims cannot be read: new VMs are refused (and VMs with a claim in doubt are held) until they can")
	case why == "" && e.claimsReported.CompareAndSwap(true, false):
		e.log.Info("the host's uid claims can be read again: new VMs are accepted")
	}
}

// CheckClaimState reads every uid claim and returns why they cannot be read,
// or "" when they can. It is the host-level state the agent polls (the
// residue collector's loop), so the state is logged when it begins and ends
// even while no Create arrives.
func (e *Executor) CheckClaimState() string {
	_, _, _, _ = e.rec.claimOf("")
	e.noteClaimState()
	return e.rec.claimsUnreadable()
}

// noTraceOfVM reports whether the host holds nothing of vm that a claim made
// by an earlier run would have been followed by: it has no VM record and its
// leaf and VMM are known to be absent. Anything unknown is a trace.
func (e *Executor) noTraceOfVM(ctx context.Context, vm string) bool {
	if _, found, err := e.rec.read(vm); err != nil || found {
		return false
	}
	leaf, running := e.residueVMM(ctx, vm)
	return !leaf && !running
}
