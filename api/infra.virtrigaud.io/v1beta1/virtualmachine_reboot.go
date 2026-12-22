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

package v1beta1

import (
	"fmt"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation/field"
)

// RebootRequestMaxFutureSkew is how far in the future spec.rebootRequestedAt
// may be: enough for clock skew between a client and the API server, and no
// more. A later value is refused by the VirtualMachine validating webhook
// (ValidateRebootRequest), where that webhook is installed. The operator,
// webhook or not, records a later value as not applied the first time it sees
// it (reason RebootNotAppliedFuture, status.lastRebootRequestedAt set to the
// value), so it never fires once the clock reaches it; a further request is
// acted on only once it is later than that value.
const RebootRequestMaxFutureSkew = 5 * time.Minute

// RebootRequestInFuture reports whether the reboot request at is more than
// RebootRequestMaxFutureSkew after now. A nil request is not.
func RebootRequestInFuture(at *metav1.Time, now time.Time) bool {
	return at != nil && at.After(now.Add(RebootRequestMaxFutureSkew))
}

// VirtualMachineLastRebootRequestedAtAnnotation is the operator's durable
// record of the latest reboot request it has taken up: the later of
// status.lastRebootRequestedAt and status.rebootInProgress.requestedAt
// (RebootRecordOf), as an RFC 3339 time. The operator writes it before it
// sends a reboot, so no reboot is ever sent for a request the annotation does
// not cover. A manager that does not know those status fields (an older
// release, after a rollback) drops them when it rewrites the status, but keeps
// the VirtualMachine's annotations; while both fields are absent the
// annotation stands in for them (LastRebootRequestHandled), so a request that
// was taken up is never acted on again after the re-upgrade. Written only by
// the operator; the VirtualMachine webhook refuses any other value
// (ValidateRebootRecordAnnotation).
const VirtualMachineLastRebootRequestedAtAnnotation = "virtrigaud.io/last-reboot-requested-at"

// LastRebootRequestedAtAnnotation returns the time vm's
// VirtualMachineLastRebootRequestedAtAnnotation records, or nil when it is
// absent or is not an RFC 3339 time.
func LastRebootRequestedAtAnnotation(vm *VirtualMachine) *metav1.Time {
	v, ok := vm.Annotations[VirtualMachineLastRebootRequestedAtAnnotation]
	if !ok {
		return nil
	}
	t, err := time.Parse(time.RFC3339, v)
	if err != nil {
		return nil
	}
	at := metav1.NewTime(t)
	return &at
}

// FormatLastRebootRequestedAt is the VirtualMachineLastRebootRequestedAtAnnotation
// value that records the request at (whole seconds, UTC, as a metav1.Time is
// stored).
func FormatLastRebootRequestedAt(at metav1.Time) string {
	return at.UTC().Format(time.RFC3339)
}

// RebootRecordOf returns the latest reboot request status records as taken
// up: the later of status.lastRebootRequestedAt and
// status.rebootInProgress.requestedAt; nil when neither is set.
func RebootRecordOf(status *VirtualMachineStatus) *metav1.Time {
	last := status.LastRebootRequestedAt
	if rec := status.RebootInProgress; rec != nil && (last == nil || rec.RequestedAt.After(last.Time)) {
		at := rec.RequestedAt
		return &at
	}
	return last
}

// RebootRecordInStatus reports whether vm's status holds a reboot record
// (status.lastRebootRequestedAt or status.rebootInProgress). While it does,
// the status is authoritative and the annotation is only its copy.
func RebootRecordInStatus(vm *VirtualMachine) bool {
	return vm.Status.LastRebootRequestedAt != nil || vm.Status.RebootInProgress != nil
}

// UsableRebootRecordAnnotation returns the request vm's
// VirtualMachineLastRebootRequestedAtAnnotation records when it may stand in
// for a status without a reboot record: nil when it is absent, not an RFC 3339
// time, or more than RebootRequestMaxFutureSkew after now while it is not
// spec.rebootRequestedAt itself (the operator records a far-future request,
// as RebootNotAppliedFuture, with exactly that value). Any other far-future
// value would suppress every request up to it, bypassing the future-skew
// guard.
func UsableRebootRecordAnnotation(vm *VirtualMachine, now time.Time) *metav1.Time {
	ann := LastRebootRequestedAtAnnotation(vm)
	if ann == nil {
		return nil
	}
	if RebootRequestInFuture(ann, now) && (vm.Spec.RebootRequestedAt == nil || !ann.Equal(vm.Spec.RebootRequestedAt)) {
		return nil
	}
	return ann
}

// LastRebootRequestHandled returns the reboot request the operator last
// recorded as acted on: status.lastRebootRequestedAt while the status holds a
// reboot record (RebootRecordInStatus; a set status always wins, so an
// administrator who moves it back to recover from a far-future request is not
// overridden), otherwise the annotation's request
// (UsableRebootRecordAnnotation: the status lost its record); nil when
// neither applies.
func LastRebootRequestHandled(vm *VirtualMachine, now time.Time) *metav1.Time {
	if RebootRecordInStatus(vm) {
		return vm.Status.LastRebootRequestedAt
	}
	return UsableRebootRecordAnnotation(vm, now)
}

// RebootRequestPending reports whether vm's spec.rebootRequestedAt asks for a
// reboot the operator has not acted on: it is set and later than the request
// last acted on (LastRebootRequestHandled, at now), or nothing was acted on. A
// value equal to the one acted on, or earlier (the time moved backwards),
// asks for nothing.
func RebootRequestPending(vm *VirtualMachine, now time.Time) bool {
	want := vm.Spec.RebootRequestedAt
	if want == nil {
		return false
	}
	done := LastRebootRequestHandled(vm, now)
	return done == nil || want.After(done.Time)
}

// ExpectedRebootRecordAnnotation is the VirtualMachineLastRebootRequestedAtAnnotation
// value the operator keeps for status: FormatLastRebootRequestedAt of
// RebootRecordOf, or absent (ok false) when status holds no reboot record.
func ExpectedRebootRecordAnnotation(status *VirtualMachineStatus) (value string, ok bool) {
	at := RebootRecordOf(status)
	if at == nil {
		return "", false
	}
	return FormatLastRebootRequestedAt(*at), true
}

// ValidateRebootRecordAnnotation returns the field error of a
// VirtualMachineLastRebootRequestedAtAnnotation that vm sets, changes or
// removes from old (nil on create). On create, a value more than
// RebootRequestMaxFutureSkew after now is refused unless it is
// spec.rebootRequestedAt itself. On update the annotation may be kept
// unchanged, whatever it is (an older manager's Update carries it as it read
// it), removed (a replace-style write that does not carry it; the operator
// writes it again from a status that holds a record), or set to the value the
// operator keeps for the stored status (ExpectedRebootRecordAnnotation of
// old's status). Setting any other value is refused, so only the operator's
// copy of the stored record can be written.
func ValidateRebootRecordAnnotation(old, vm *VirtualMachine, now time.Time) *field.Error {
	path := field.NewPath("metadata", "annotations").Key(VirtualMachineLastRebootRequestedAtAnnotation)
	v, set := vm.Annotations[VirtualMachineLastRebootRequestedAtAnnotation]
	if old == nil {
		// The same exception as UsableRebootRecordAnnotation: a far-future
		// value that is the request itself (as the operator records one).
		if ann := LastRebootRequestedAtAnnotation(vm); set && RebootRequestInFuture(ann, now) &&
			(vm.Spec.RebootRequestedAt == nil || !ann.Equal(vm.Spec.RebootRequestedAt)) {
			return field.Invalid(path, v, fmt.Sprintf("is more than %s in the future and is not spec.rebootRequestedAt",
				RebootRequestMaxFutureSkew))
		}
		return nil
	}
	oldV, oldSet := old.Annotations[VirtualMachineLastRebootRequestedAtAnnotation]
	if set == oldSet && v == oldV {
		return nil
	}
	if !set {
		// A removal is always admitted, so a replace-style write (kubectl
		// replace or edit, a GitOps replace) that does not carry the
		// annotation still succeeds. While the status holds a record it
		// stays authoritative and the operator writes the annotation again
		// (on its next reconcile, and always before it sends a reboot).
		return nil
	}
	want, wantSet := ExpectedRebootRecordAnnotation(&old.Status)
	if set == wantSet && v == want {
		return nil
	}
	if !wantSet {
		return field.Forbidden(path, "is written only by the operator; the status records no reboot request, so it may "+
			"only be kept or removed")
	}
	return field.Forbidden(path, fmt.Sprintf("is written only by the operator; it may only be set to %s, "+
		"the reboot request the status records", want))
}

// ValidateRebootRequest returns the field error of a spec.rebootRequestedAt
// that vm sets, or changes from old (nil on create), to a time more than
// RebootRequestMaxFutureSkew after now; nil otherwise. Clearing the field,
// keeping it unchanged and moving it backwards are all admitted (a value
// that is not later than the one acted on is ignored by the operator).
func ValidateRebootRequest(old, vm *VirtualMachine, now time.Time) *field.Error {
	want := vm.Spec.RebootRequestedAt
	if want == nil {
		return nil
	}
	if old != nil && old.Spec.RebootRequestedAt != nil && old.Spec.RebootRequestedAt.Equal(want) {
		return nil
	}
	if !RebootRequestInFuture(want, now) {
		return nil
	}
	return field.Invalid(field.NewPath("spec", "rebootRequestedAt"), want.UTC().Format(time.RFC3339),
		fmt.Sprintf("is more than %s in the future; set it to the current time to request a reboot", RebootRequestMaxFutureSkew))
}
