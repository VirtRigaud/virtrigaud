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

// VirtualMachineLastRebootRequestedAtAnnotation is the durable copy of
// status.lastRebootRequestedAt, written by the operator (as an RFC 3339 time)
// whenever that field is set to a value the annotation does not hold. A
// manager that does not know status.lastRebootRequestedAt (an older release,
// after a rollback) drops that field when it rewrites the status, but keeps
// the VirtualMachine's annotations; while the field is absent the annotation
// stands in for it (LastRebootRequestHandled), so a request that was already
// acted on is not acted on again after the re-upgrade. Written only by the
// operator.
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

// LastRebootRequestHandled returns the reboot request the operator last
// recorded as acted on: status.lastRebootRequestedAt when it is set,
// otherwise its durable copy in VirtualMachineLastRebootRequestedAtAnnotation
// (the status lost the field); nil when neither is set. A set status field
// always wins, so an administrator who moves it back (to recover from a
// far-future request) is not overridden by the annotation.
func LastRebootRequestHandled(vm *VirtualMachine) *metav1.Time {
	if done := vm.Status.LastRebootRequestedAt; done != nil {
		return done
	}
	return LastRebootRequestedAtAnnotation(vm)
}

// RebootRequestPending reports whether vm's spec.rebootRequestedAt asks for a
// reboot the operator has not acted on: it is set and later than the request
// last acted on (LastRebootRequestHandled: status.lastRebootRequestedAt or its
// durable copy in VirtualMachineLastRebootRequestedAtAnnotation), or nothing
// was acted on. A value equal to the one acted on, or earlier (the time moved
// backwards), asks for nothing.
func RebootRequestPending(vm *VirtualMachine) bool {
	want := vm.Spec.RebootRequestedAt
	if want == nil {
		return false
	}
	done := LastRebootRequestHandled(vm)
	return done == nil || want.After(done.Time)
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
