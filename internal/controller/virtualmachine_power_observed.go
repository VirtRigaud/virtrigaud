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

package controller

import (
	"fmt"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/types"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
)

// A provider reports a VM's power state as On or Off, and one that can tell
// the difference (libvirt, review R1) as Suspended — paused or suspended to
// RAM: still active on its host, resuming at the size it has — or Unknown.
// "Off" therefore always means powered off, which the clustered shrink
// deferral relies on (poweredOff): a suspended guest with a wake timer must
// never have a shrink recorded as applied while it still holds its old size.

// observedPowerState is what status.powerState records for a power state a
// provider reported: the reported value when the API knows it, Unknown
// otherwise (so an unexpected value never makes the whole status write fail
// validation), and nothing for an empty report.
func observedPowerState(reported string) infravirtrigaudiov1beta1.ObservedPowerState {
	switch s := infravirtrigaudiov1beta1.ObservedPowerState(reported); s {
	case "", infravirtrigaudiov1beta1.ObservedPowerStateOn, infravirtrigaudiov1beta1.ObservedPowerStateOff,
		infravirtrigaudiov1beta1.ObservedPowerState(infravirtrigaudiov1beta1.PowerStateOffGraceful),
		infravirtrigaudiov1beta1.ObservedPowerStateSuspended,
		infravirtrigaudiov1beta1.ObservedPowerStateUnknown:
		return s
	}
	return infravirtrigaudiov1beta1.ObservedPowerStateUnknown
}

// powerStateUnmanaged reports whether reported is a power state the manager
// does not act on: Suspended or Unknown. Its On/Off operations cannot bring
// such a VM to its desired state safely — starting an active domain fails,
// and powering off a VM in an unknown state is a guess — and a reconfigure of
// an active domain that is not running is refused by the provider anyway. The
// VM is left as it is until it runs or is powered off — except a Suspended VM
// whose spec asks for Off, which reconcileVM powers off (review H4); OffGraceful
// is held, never turned into a hard power-off (review L3).
func powerStateUnmanaged(reported string) bool {
	switch observedPowerState(reported) {
	case infravirtrigaudiov1beta1.ObservedPowerStateSuspended, infravirtrigaudiov1beta1.ObservedPowerStateUnknown:
		return true
	}
	return false
}

// adoptedDesiredPowerState is the spec.powerState an adopted VM starts with:
// Off for a VM that is powered off, On otherwise. A suspended (or unknown) VM
// is adopted as On — never Off, which would power it off — and is left alone
// while it stays suspended (powerStateUnmanaged).
func adoptedDesiredPowerState(reported string) infravirtrigaudiov1beta1.PowerState {
	if reported == string(infravirtrigaudiov1beta1.PowerStateOff) {
		return infravirtrigaudiov1beta1.PowerStateOff
	}
	return infravirtrigaudiov1beta1.PowerStateOn
}

// powerStateSatisfied reports whether a VM a provider reports in power state
// reported is already in the desired spec.powerState, so no Power call is
// sent. Every provider reports a powered-off VM as Off (vSphere poweredOff,
// libvirt shut off, Proxmox stopped, mock), never as OffGraceful: OffGraceful
// names how to power a running VM off, and a VM observed Off satisfies it.
// Without that, a VM whose spec asks for OffGraceful was sent a graceful
// shutdown on every reconcile once it was off (on vSphere an InvalidPowerState
// fault, and Ready=False/ProviderError, every few seconds). A Suspended or
// Unknown VM never satisfies Off or OffGraceful here; reconcileVM handles it
// before (powerStateUnmanaged).
func powerStateSatisfied(desired infravirtrigaudiov1beta1.PowerState, reported string) bool {
	if reported == string(desired) {
		return true
	}
	return desired == infravirtrigaudiov1beta1.PowerStateOffGraceful &&
		reported == string(infravirtrigaudiov1beta1.PowerStateOff)
}

// Unconfirmed power states of VMs of a Provider whose type runs a per-host
// agent. Such an agent reports Unknown when its executor cannot describe the
// VM just now, which is what it answers for a few seconds while it restarts.
// Recording Unknown at once would flip the VM's phase to Failed and back on
// every agent restart; instead the last known On or Off is kept, with
// Ready=False/PowerStateUnconfirmed, for up to powerUnconfirmedGrace.
const (
	// powerUnconfirmedGrace is how long an Unknown power state reported by
	// a per-host agent keeps the VM's last known power state.
	powerUnconfirmedGrace = 2 * time.Minute
	// powerUnconfirmedRecheck is the requeue of a VM whose power state is
	// unconfirmed.
	powerUnconfirmedRecheck = 10 * time.Second
)

// msgPowerStateUnconfirmed is the Ready message of a VM whose power state is
// unconfirmed: its kept power state and the grace.
const msgPowerStateUnconfirmed = "the host's agent cannot report the VM's power state just now (for example while it restarts); " +
	"the last known power state %s is kept for up to %s, and nothing is changed on the VM meanwhile"

// Messages of a VM whose power state its host's agent reports Unknown while
// the host's operation store is quarantined (HostAnswers.agentQuarantined).
// That does not end by itself, so they name the quarantine and not a restart.
const (
	hostQuarantinedPowerCause = "the operation store of the VM's host is quarantined, so its agent cannot report the VM's power state " +
		"(the Host's conditions show the quarantine, the agent's log and status on the host the reason)"
	// msgPowerStateUnconfirmedQuarantined is msgPowerStateUnconfirmed for such
	// a VM: its kept power state and the grace.
	msgPowerStateUnconfirmedQuarantined = hostQuarantinedPowerCause +
		"; the last known power state %s is kept for up to %s, and nothing is changed on the VM meanwhile"
	// msgPowerStateUnknownQuarantined is its message after the grace.
	msgPowerStateUnknownQuarantined = hostQuarantinedPowerCause +
		"; the guest may still run, and nothing is changed on the VM"
)

// unconfirmedPower records, per VM UID, when its agent started reporting its
// power state Unknown. The zero value is ready and it is safe for concurrent
// use. In-process state is correct: a new leader starts the grace over, at
// most once per term.
type unconfirmedPower struct {
	mu    sync.Mutex
	since map[types.UID]time.Time
}

// keep reports whether vm keeps its last known power state at now although
// its provider reported reported: vm's Provider runs a per-host agent
// (agentHost), reported is Unknown, the last known state is On or Off, and
// the first Unknown in a row is less than powerUnconfirmedGrace ago. Any
// other report ends the record.
func (u *unconfirmedPower) keep(vm *infravirtrigaudiov1beta1.VirtualMachine, agentHost bool, reported string, now time.Time) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	last := vm.Status.PowerState
	if !agentHost || observedPowerState(reported) != infravirtrigaudiov1beta1.ObservedPowerStateUnknown ||
		(last != infravirtrigaudiov1beta1.ObservedPowerStateOn && last != infravirtrigaudiov1beta1.ObservedPowerStateOff) {
		delete(u.since, vm.UID)
		return false
	}
	if u.since == nil {
		u.since = map[types.UID]time.Time{}
	}
	first, ok := u.since[vm.UID]
	if !ok || now.Before(first) {
		first = now
		u.since[vm.UID] = first
	}
	return now.Sub(first) < powerUnconfirmedGrace
}

// forget drops the record of the VM uid, so a VM deleted while its power
// state was unconfirmed leaves no entry behind for the rest of the term.
func (u *unconfirmedPower) forget(uid types.UID) {
	u.mu.Lock()
	defer u.mu.Unlock()
	delete(u.since, uid)
}

// size returns how many VMs have a record.
func (u *unconfirmedPower) size() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.since)
}

// powerUnconfirmedMessage is the Ready message of vm, whose power state is
// unconfirmed (msgPowerStateUnconfirmed), and whose host's operation store is
// quarantined or not.
func powerUnconfirmedMessage(vm *infravirtrigaudiov1beta1.VirtualMachine, quarantined bool) string {
	msg := msgPowerStateUnconfirmed
	if quarantined {
		msg = msgPowerStateUnconfirmedQuarantined
	}
	return fmt.Sprintf(msg, vm.Status.PowerState, powerUnconfirmedGrace)
}
