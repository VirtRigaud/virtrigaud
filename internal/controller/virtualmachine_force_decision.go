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
//   - on evidence that nobody may have refreshed since this process started,
//     or before the Delete had a chance since the force-delete was set
//     (forceWatch);
//   - before the VM's Delete was tried, where the host could take it;
//   - under host-scoped fencing, before the manager's term covers the
//     operation, while the host answers.
//
// A hold is released at once only on definite evidence (holdEvidence). Every
// other hold is transient, whatever its Ready reason says. orphan-on-delete
// never gets here: it is always immediate.

// forceWatch is how long a manager process must have weighed deletions, and
// seen a force-delete that was set later than the deletion, before a
// force-delete that waited is honoured. After an outage of the manager the
// Host's conditions are what they were before it, and the deletion and its
// attempts grew old while nobody tried the Delete: this is the time the
// process has to hear the host again and to send the Delete. Definite
// evidence does not wait for it: it is either signed by the host for a request
// this reconcile made, or a fact that no later answer changes.
const forceWatch = 5 * time.Minute

// holdEvidence names the evidence on which a hold of a VM being deleted is
// definite: a force-delete then releases the VM at once. It is only:
//
//   - a verified answer the host signed for a request this reconcile made,
//     which settles the operation: the host runs nothing of it any more; or
//   - a fact the manager read or verified that no retry, later read, rollout
//     or restart changes.
//
// A timeout, a spent retry counter, a missing report, a failed read (not found
// included), a refusal the Provider did not sign and a missing setting are
// never evidence. The Ready reason of a hold says nothing about it: the same
// reason is used for both. The sites that report evidence are listed, and
// checked, in definite_holds_test.go.
type holdEvidence string

const (
	// evidenceSignedOutcomeUnknown: the host signed OUTCOME_UNKNOWN.
	evidenceSignedOutcomeUnknown holdEvidence = "signed-outcome-unknown"
	// evidenceSignedUnknownToAgent: the host signed that its store does not
	// know the operation's enrolment.
	evidenceSignedUnknownToAgent holdEvidence = "signed-unknown-to-agent"
	// evidenceSignedQuarantine: the host signed that its agent is
	// quarantined, or that it is because of the operation.
	evidenceSignedQuarantine holdEvidence = "signed-quarantine"
	// evidenceSignedRetired: the host signed the operation, sent under an
	// earlier enrolment, retired.
	evidenceSignedRetired holdEvidence = "signed-retired"
	// evidenceDeleteDirty: the VM's Delete ended FAILED_DIRTY, signed by its
	// host, which then takes no other Delete of the VM.
	evidenceDeleteDirty holdEvidence = "delete-failed-dirty"
	// evidenceStoreReplaced: the store that held the operation is archived in
	// the host's ledger: a new store replaced it.
	evidenceStoreReplaced holdEvidence = "store-replaced"
	// evidenceRecordLost: the VM's own status records a VM and no Create that
	// made it, so no Delete may ever be signed for it.
	evidenceRecordLost holdEvidence = "record-lost"
	// evidenceHostRevoked: the host is revoked, which cannot be undone.
	evidenceHostRevoked holdEvidence = "host-revoked"
	// evidenceHostDeleted: the Host is being deleted, which cannot be undone,
	// and its enrolment is gone.
	evidenceHostDeleted holdEvidence = "host-deleted"
)

// holdClass is what a force-delete may conclude from a hold.
type holdClass int

const (
	// holdTransient: the next answer may move the VM on.
	holdTransient holdClass = iota
	// holdSigned: the host signed that it runs nothing of the operation any
	// more. A power operation or a Reconfigure is superseded by the VM's Delete
	// instead, as soon as the manager's term covers it.
	holdSigned
	// holdRecorded: a permanent fact about the operation or the VM's record.
	// The host may still run the operation, so the manager's term must cover
	// it.
	holdRecorded
	// holdHostGone: a permanent fact about the host: nothing can be signed for
	// it any more, and no term can take over its operations.
	holdHostGone
)

// holdEvidenceClasses is the class of each evidence.
var holdEvidenceClasses = map[holdEvidence]holdClass{
	evidenceSignedOutcomeUnknown: holdSigned,
	evidenceSignedUnknownToAgent: holdSigned,
	evidenceSignedQuarantine:     holdSigned,
	evidenceSignedRetired:        holdSigned,
	evidenceDeleteDirty:          holdSigned,
	evidenceStoreReplaced:        holdRecorded,
	evidenceRecordLost:           holdRecorded,
	evidenceHostRevoked:          holdHostGone,
	evidenceHostDeleted:          holdHostGone,
}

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
	// delivered: the attempt in flight was accepted by the Provider.
	delivered bool
	// forceSince is when this process first saw the force-delete, of a VM it
	// had seen being deleted without one; zero when it was there before.
	forceSince time.Time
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
	case f.hold == holdHostGone, create && f.notPerformed:
		return forceVerdict{action: forceRelease, why: vmLeftOperationHeld}
	case !f.inFlight && (power || create):
		// It ended: the VM's Delete is sent, also after a dirty Create, whose
		// host may take it.
		return forceVerdict{action: forceSendDelete}
	case f.hold == holdSigned && !power, f.hold == holdRecorded && (!f.inFlight || f.term == ""):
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
//   - for the VM's Delete: ForceReleaseDeleteAfter after its delivery, or, while
//     it could not be sent, after f.since and after the force-delete was seen;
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
// answers and the manager's term does not cover the attempt, never before this
// process has weighed deletions for forceWatch, and, unless the Delete was
// delivered, never before it has seen the force-delete for as long.
func forceBound(f forceFacts) forceTime {
	watched, sent := f.watchedSince, f.inFlight && f.delivered && f.kind == infravirtrigaudiov1beta1.OperationAttemptKindDelete
	t := forceTime{at: f.since.Add(ForceReleaseDeleteAfter)}
	if !sent && f.forceSince.After(f.since) {
		t.at = f.forceSince.Add(ForceReleaseDeleteAfter)
	}
	if !sent && f.forceSince.After(watched) {
		watched = f.forceSince
	}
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
	if end := watched.Add(forceWatch); end.After(t.at) {
		t.at = end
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
	if t.never != "" {
		return silent + fmt.Sprintf(". Its deletion waits: %s. If that does not change, %s=true releases the VirtualMachine at once "+
			"and leaves the VM on its host", t.never, orphan)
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
