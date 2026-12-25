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
	"time"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
)

// decideForceDelete is the one place that decides what an honoured
// force-delete does with a VM whose deletion cannot go on in a reconcile. The
// places that meet a hold only report what they learned (forceFacts). It
// never releases a VM:
//
//   - on evidence that nobody may have refreshed since this process started
//     (forceWatch);
//   - before the VM's Delete had its chance, where the host could take it;
//   - under host-scoped fencing, before the manager's term covers the
//     operation, while the host answers.
//
// Only a definite hold is released at once. orphan-on-delete never gets here:
// it is always immediate.

// forceWatch is how long a manager process must have weighed deletions before
// a force-delete that waited is honoured. After an outage of the manager the
// Host's conditions are what they were before it, and the deletion and its
// attempts grew old while nobody tried the Delete: this is the time the
// process has to hear the host again and to send the Delete.
const forceWatch = 5 * time.Minute

// holdClass says what waiting can change about a hold.
type holdClass int

const (
	// holdTransient: the next answer may move the VM on.
	holdTransient holdClass = iota
	// holdUnknown: the host signed that it cannot tell how the operation
	// stands, or that it does not know it. It is definite, except for a power
	// operation or a Reconfigure, which the VM's Delete supersedes as soon as
	// it can.
	holdUnknown
	// holdDefinite: only an operator can change it.
	holdDefinite
)

// forceFacts are the inputs of decideForceDelete.
type forceFacts struct {
	now time.Time
	// watchedSince is since when this process weighs deletions.
	watchedSince time.Time
	// kind is the operation the deletion waits for: the attempt in flight, the
	// one this reconcile saw end, or the Delete that could not be sent.
	kind infravirtrigaudiov1beta1.OperationAttemptKind
	// inFlight: an attempt of kind is in flight.
	inFlight bool
	// notPerformed: the attempt of kind ended and was not performed.
	notPerformed bool
	// since is when the attempt in flight was delivered (or recorded, when it
	// was not), or since when only the Delete is left (deleteDueSince).
	since time.Time
	// running: the host signed, in this reconcile, that the attempt runs.
	running bool
	// noRecordSince is since when the host signs that it holds no record of
	// the attempt while nothing is delivered to it, as this process saw it.
	noRecordSince time.Time
	// hold is the class of this reconcile's hold.
	hold holdClass
	// term is why the manager's fencing term does not cover the attempt in
	// flight (forceTermWait); empty when it does, or without fencing.
	term string
	// silentSince is since when no answer of the host verifies.
	silentSince time.Time
	// hostMissing: the host has no Host object, so no answer of it can verify;
	// silentSince is then the last answer about the attempt.
	hostMissing bool
	// unhealthySince is since when the Host reports an unhealthy component.
	unhealthySince time.Time
}

// forceAction is what decideForceDelete says to do.
type forceAction int

const (
	// forceWait: ask again, until forceVerdict.at.
	forceWait forceAction = iota
	// forceSendDelete: nothing is in the way of the VM's Delete any more.
	forceSendDelete
	// forceRelease: release the VM, leaving what is on the host.
	forceRelease
)

// forceVerdict is the answer of decideForceDelete.
type forceVerdict struct {
	action forceAction
	// why is why the VM is released (the VMLeftOnHypervisor event).
	why string
	forceTime
}

// forceTime is when an honoured force-delete no longer waits.
type forceTime struct {
	at time.Time
	// sooner: the host's condition may bring at forward.
	sooner bool
	// never is why the force-delete is not honoured as things stand, whatever
	// the time (forceTermWait); empty when at holds.
	never string
	// silentSince is since when no answer of the host verifies, when that is
	// so.
	silentSince time.Time
	// hostMissing: the host has no Host object.
	hostMissing bool
}

// decideForceDelete decides what an honoured force-delete does.
func decideForceDelete(f forceFacts) forceVerdict {
	power := repeatableKind(contracts.OperationKind(f.kind))
	create := f.kind == infravirtrigaudiov1beta1.OperationAttemptKindCreate
	switch {
	case power && !f.inFlight:
		return forceVerdict{action: forceSendDelete}
	case f.hold == holdDefinite, f.hold == holdUnknown && !power, create && f.notPerformed:
		return forceVerdict{action: forceRelease, why: vmLeftOperationHeld}
	}
	v := forceVerdict{forceTime: forceBound(f)}
	if v.due(f.now) {
		v.action, v.why = forceRelease, vmLeftNoAnswer
		if f.running {
			v.why = vmLeftOperationExecuting
		}
	}
	return v
}

// forceBound is when an honoured force-delete no longer waits in a transient
// hold, or behind an operation its host still runs:
//
//   - for the VM's Delete, in flight or not sent yet: ForceReleaseDeleteAfter
//     after f.since;
//   - for a power operation or a Reconfigure in flight: sentAttemptDeadline
//     after it (the Delete supersedes one whose outcome is not known);
//   - for a Create in flight: ForceReleaseCap after it, or
//     ForceReleaseDeleteAfter after its host first signed that it holds no
//     record of it;
//   - for a Create, a power operation or a Reconfigure in flight, sooner once
//     the Host reported an unhealthy component for ForceReleaseHostDownAfter;
//   - in every case sooner once no answer of the host verified for
//     ForceReleaseHostGoneAfter, unless the host just answered.
//
// The last two count from f.since at the earliest. It is never while the host
// answers and the manager's term does not cover the attempt, and never before
// this process has weighed deletions for forceWatch.
func forceBound(f forceFacts) forceTime {
	t := forceTime{at: f.since.Add(ForceReleaseDeleteAfter)}
	sooner := func(from time.Time, after time.Duration) {
		if f.since.After(from) {
			from = f.since
		}
		if end := from.Add(after); end.Before(t.at) {
			t.at = end
		}
	}
	if f.inFlight && f.kind != infravirtrigaudiov1beta1.OperationAttemptKindDelete {
		t.at, t.sooner = f.since.Add(ForceReleaseCap), f.unhealthySince.IsZero()
		if repeatableKind(contracts.OperationKind(f.kind)) {
			t.at = f.since.Add(sentAttemptDeadline)
		} else if !f.noRecordSince.IsZero() {
			sooner(f.noRecordSince, ForceReleaseDeleteAfter)
		}
		if !f.unhealthySince.IsZero() {
			sooner(f.unhealthySince, ForceReleaseHostDownAfter)
		}
	}
	if f.inFlight {
		t.never = f.term
	}
	if !f.running && !f.silentSince.IsZero() {
		if t.never != "" {
			// A host that does not answer never lets the term take over: its
			// silence alone counts, however old the operation is.
			from := f.since
			if f.silentSince.After(from) {
				from = f.silentSince
			}
			t.never, t.at = "", from.Add(ForceReleaseHostGoneAfter)
		}
		t.sooner = false
		t.silentSince, t.hostMissing = f.silentSince, f.hostMissing
		sooner(f.silentSince, ForceReleaseHostGoneAfter)
	}
	if watched := f.watchedSince.Add(forceWatch); watched.After(t.at) {
		t.at = watched
	}
	return t
}

// due reports whether the wait is over at now.
func (t forceTime) due(now time.Time) bool { return t.never == "" && !now.Before(t.at) }

// message is the end of a Ready message that says when a force-delete is
// honoured: the one that is set (force), or one the operator may set.
func (t forceTime) message(force bool) string {
	orphan := infravirtrigaudiov1beta1.VirtualMachineOrphanOnDeleteAnnotation
	silent := ""
	switch {
	case t.hostMissing:
		silent = ". Its host has no Host object, so no answer of it verifies"
	case !t.silentSince.IsZero():
		silent = ". No answer of its host verifies since " + t.silentSince.UTC().Format(time.RFC3339)
	}
	if t.never != "" && force {
		return silent + fmt.Sprintf(". %s=true is set and is not honoured yet: %s. If that does not change, %s=true releases the "+
			"VirtualMachine at once", forceDeleteAnnotation, t.never, orphan)
	}
	when := "at " + t.at.UTC().Format(time.RFC3339)
	if t.sooner {
		when += fmt.Sprintf(", or sooner if its host reports an unhealthy component for %s or no answer of it verifies for %s",
			ForceReleaseHostDownAfter, ForceReleaseHostGoneAfter)
	}
	if force {
		return silent + fmt.Sprintf(". %s=true is set; it is honoured %s, unless this ends before. %s=true releases the VirtualMachine at once",
			forceDeleteAnnotation, when, orphan)
	}
	return silent + fmt.Sprintf(". To release the VirtualMachine without waiting: %s=true (at once), or %s=true (honoured %s); either can "+
		"leave the VM on its host (docs/operation-grants-manager.md)", orphan, forceDeleteAnnotation, when)
}
