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
	"context"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// rebootTestNow is the webhook clock of these tests.
var rebootTestNow = time.Date(2026, 12, 14, 17, 0, 0, 0, time.UTC)

func vmRebootAt(at *time.Time) *VirtualMachine {
	vm := &VirtualMachine{ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "team-a"}}
	if at != nil {
		t := metav1.NewTime(*at)
		vm.Spec.RebootRequestedAt = &t
	}
	return vm
}

func ptrTime(t time.Time) *time.Time { return &t }

func TestValidateRebootRequest_Webhook(t *testing.T) {
	ctx := context.Background()
	limit := resource.MustParse("100Gi")
	for _, v := range []*VirtualMachineValidator{
		{Now: func() time.Time { return rebootTestNow }},
		{MaxDiskSize: &limit, Now: func() time.Time { return rebootTestNow }},
	} {
		for _, tc := range []struct {
			name    string
			old     *VirtualMachine // nil = create
			new     *VirtualMachine
			refused bool
		}{
			{name: "create without a request", new: vmRebootAt(nil)},
			{name: "create with now", new: vmRebootAt(ptrTime(rebootTestNow))},
			{name: "create within the skew", new: vmRebootAt(ptrTime(rebootTestNow.Add(RebootRequestMaxFutureSkew)))},
			{name: "create beyond the skew", new: vmRebootAt(ptrTime(rebootTestNow.Add(RebootRequestMaxFutureSkew + time.Second))),
				refused: true},
			{name: "set to now", old: vmRebootAt(nil), new: vmRebootAt(ptrTime(rebootTestNow))},
			{name: "set to a year ahead", old: vmRebootAt(nil), new: vmRebootAt(ptrTime(rebootTestNow.AddDate(1, 0, 0))), refused: true},
			{name: "move forward to now", old: vmRebootAt(ptrTime(rebootTestNow.Add(-time.Hour))), new: vmRebootAt(ptrTime(rebootTestNow))},
			{name: "move backwards (accepted, ignored by the operator)", old: vmRebootAt(ptrTime(rebootTestNow)),
				new: vmRebootAt(ptrTime(rebootTestNow.Add(-24 * time.Hour)))},
			{name: "clear", old: vmRebootAt(ptrTime(rebootTestNow)), new: vmRebootAt(nil)},
			// A value stored before the webhook (or with a clock that moved)
			// stays editable: only a set or changed value is checked.
			{name: "unchanged future value", old: vmRebootAt(ptrTime(rebootTestNow.Add(time.Hour))),
				new: vmRebootAt(ptrTime(rebootTestNow.Add(time.Hour)))},
			{name: "change to another future value", old: vmRebootAt(ptrTime(rebootTestNow.Add(time.Hour))),
				new: vmRebootAt(ptrTime(rebootTestNow.Add(2 * time.Hour))), refused: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var err error
				if tc.old == nil {
					_, err = v.ValidateCreate(ctx, tc.new)
				} else {
					_, err = v.ValidateUpdate(ctx, tc.old, tc.new)
				}
				if !tc.refused {
					if err != nil {
						t.Fatalf("want admitted, got %v", err)
					}
					return
				}
				if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "spec.rebootRequestedAt") ||
					!strings.Contains(err.Error(), "in the future") {
					t.Fatalf("want an Invalid error naming spec.rebootRequestedAt, got %v", err)
				}
			})
		}
	}
}

// TestValidateRebootRequest_WithDiskErrors: a refused reboot request and a
// refused disk size are reported together.
func TestValidateRebootRequest_WithDiskErrors(t *testing.T) {
	limit := resource.MustParse("100Gi")
	v := &VirtualMachineValidator{MaxDiskSize: &limit, Now: func() time.Time { return rebootTestNow }}
	vm := vmWithDisks(map[string]int32{"a": 200}, "a")
	at := metav1.NewTime(rebootTestNow.Add(time.Hour))
	vm.Spec.RebootRequestedAt = &at
	_, err := v.ValidateCreate(context.Background(), vm)
	if err == nil || !strings.Contains(err.Error(), "spec.rebootRequestedAt") || !strings.Contains(err.Error(), "spec.disks[0].sizeGiB") {
		t.Fatalf("want both field errors, got %v", err)
	}
}

func TestRebootRequestPending(t *testing.T) {
	at := func(d time.Duration) *metav1.Time { v := metav1.NewTime(rebootTestNow.Add(d)); return &v }
	for _, tc := range []struct {
		name       string
		want       *metav1.Time
		done       *metav1.Time
		ann        string // the durable record (annotation); "" = absent
		inProgress *metav1.Time
		isPending  bool
	}{
		{name: "no request"},
		{name: "no request, one acted on", done: at(0)},
		{name: "first request", want: at(0), isPending: true},
		{name: "same value", want: at(0), done: at(0)},
		{name: "a later value", want: at(time.Minute), done: at(0), isPending: true},
		{name: "an earlier value (time moved backwards)", want: at(-time.Minute), done: at(0)},
		// The status record was dropped (an older manager rewrote the
		// status): the annotation still records the request as acted on.
		{name: "status lost, annotation records the request", want: at(0), ann: FormatLastRebootRequestedAt(*at(0))},
		{name: "status lost, a later request", want: at(time.Minute), ann: FormatLastRebootRequestedAt(*at(0)), isPending: true},
		{name: "a set status wins over a later annotation", want: at(time.Minute), done: at(0),
			ann: FormatLastRebootRequestedAt(*at(time.Minute)), isPending: true},
		{name: "a set status wins over an earlier annotation", want: at(time.Minute), done: at(time.Minute),
			ann: FormatLastRebootRequestedAt(*at(0))},
		{name: "an invalid annotation is ignored", want: at(0), ann: "yesterday", isPending: true},
		// The future-skew guard: a far-future annotation suppresses nothing,
		// unless it is the request itself (recorded RebootNotAppliedFuture).
		{name: "status lost, a far-future annotation is ignored", want: at(0),
			ann: FormatLastRebootRequestedAt(*at(time.Hour)), isPending: true},
		{name: "status lost, a far-future annotation that is the request", want: at(time.Hour),
			ann: FormatLastRebootRequestedAt(*at(time.Hour))},
		{name: "status lost, an annotation within the skew counts", want: at(0),
			ann: FormatLastRebootRequestedAt(*at(RebootRequestMaxFutureSkew))},
		// A reboot in progress is a status record: the annotation is not
		// consulted, and the controller resolves the record.
		{name: "a reboot in progress keeps the status authoritative", want: at(0), inProgress: at(0),
			ann: FormatLastRebootRequestedAt(*at(0)), isPending: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vm := &VirtualMachine{}
			vm.Spec.RebootRequestedAt, vm.Status.LastRebootRequestedAt = tc.want, tc.done
			if tc.inProgress != nil {
				vm.Status.RebootInProgress = &RebootInProgress{RequestedAt: *tc.inProgress}
			}
			if tc.ann != "" {
				vm.Annotations = map[string]string{VirtualMachineLastRebootRequestedAtAnnotation: tc.ann}
			}
			if got := RebootRequestPending(vm, rebootTestNow); got != tc.isPending {
				t.Fatalf("RebootRequestPending = %t, want %t", got, tc.isPending)
			}
		})
	}
	if RebootRequestInFuture(nil, rebootTestNow) {
		t.Fatal("a nil request is not in the future")
	}
	if !RebootRequestInFuture(at(RebootRequestMaxFutureSkew+time.Second), rebootTestNow) {
		t.Fatal("beyond the skew is in the future")
	}
}

// TestValidateRebootRecordAnnotation_Webhook pins the webhook rule on the
// reboot record annotation: refused on create when far in the future; on
// update kept unchanged, or set to (or removed for) the operator's copy of
// the stored status record, and nothing else. Every write the operator
// makes passes: the pre-send write (stored status holding
// status.rebootInProgress), the write after the request is recorded, the
// backfill, the lowering after an administrator or an unperformed reboot
// cleared the newer record, and the removal of an ignored value.
func TestValidateRebootRecordAnnotation_Webhook(t *testing.T) {
	ctx := context.Background()
	v := &VirtualMachineValidator{Now: func() time.Time { return rebootTestNow }}
	at := func(d time.Duration) metav1.Time { return metav1.NewTime(rebootTestNow.Add(d)) }
	withAnn := func(vm *VirtualMachine, val string) *VirtualMachine {
		vm = vm.DeepCopy()
		vm.Annotations = map[string]string{VirtualMachineLastRebootRequestedAtAnnotation: val}
		return vm
	}
	withRequest := func(vm *VirtualMachine, req metav1.Time) *VirtualMachine {
		vm = vm.DeepCopy()
		vm.Spec.RebootRequestedAt = &req
		return vm
	}
	base := vmRebootAt(nil)
	last, inFlight := at(-time.Hour), at(-time.Minute)

	stored := func(last, inProgress *metav1.Time) *VirtualMachine {
		vm := base.DeepCopy()
		vm.Status.LastRebootRequestedAt = last
		if inProgress != nil {
			vm.Status.RebootInProgress = &RebootInProgress{RequestedAt: *inProgress}
		}
		return vm
	}
	for _, tc := range []struct {
		name    string
		old     *VirtualMachine // nil = create
		new     *VirtualMachine
		refused bool
	}{
		{name: "create without it", new: base},
		{name: "create with a past value", new: withAnn(base, FormatLastRebootRequestedAt(at(-time.Hour)))},
		{name: "create with a far-future value", new: withAnn(base, FormatLastRebootRequestedAt(at(time.Hour))), refused: true},
		{name: "create with a far-future value other than the request",
			new: withAnn(withRequest(base, at(time.Minute)), FormatLastRebootRequestedAt(at(time.Hour))), refused: true},
		{name: "pre-send write: stored status holds the reboot in progress",
			old: stored(&last, &inFlight), new: withAnn(stored(&last, &inFlight), FormatLastRebootRequestedAt(inFlight))},
		{name: "after the request is recorded", old: withAnn(stored(&inFlight, nil), FormatLastRebootRequestedAt(inFlight)),
			new: withAnn(stored(&inFlight, nil), FormatLastRebootRequestedAt(inFlight))},
		{name: "backfill from the status", old: stored(&last, nil), new: withAnn(stored(&last, nil), FormatLastRebootRequestedAt(last))},
		{name: "lowered to the stored status", old: withAnn(stored(&last, nil), FormatLastRebootRequestedAt(inFlight)),
			new: withAnn(stored(&last, nil), FormatLastRebootRequestedAt(last))},
		{name: "removed when the status records nothing", old: withAnn(stored(nil, nil), "garbage"), new: stored(nil, nil)},
		{name: "unchanged, whatever it is (an older manager's Update)", old: withAnn(stored(nil, nil), FormatLastRebootRequestedAt(at(time.Hour))),
			new: withAnn(stored(nil, nil), FormatLastRebootRequestedAt(at(time.Hour)))},
		{name: "an owner setting another value", old: stored(&last, nil),
			new: withAnn(stored(&last, nil), FormatLastRebootRequestedAt(at(time.Hour))), refused: true},
		{name: "an owner setting it while the status records nothing", old: stored(nil, nil),
			new: withAnn(stored(nil, nil), FormatLastRebootRequestedAt(last)), refused: true},
		{name: "a replace-style write without it while the status records a request (backfilled later)",
			old: withAnn(stored(&last, nil), FormatLastRebootRequestedAt(last)), new: stored(&last, nil)},
		{name: "a replace-style write without it while a reboot is in progress",
			old: withAnn(stored(&last, &inFlight), FormatLastRebootRequestedAt(inFlight)), new: stored(&last, &inFlight)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var err error
			if tc.old == nil {
				_, err = v.ValidateCreate(ctx, tc.new)
			} else {
				_, err = v.ValidateUpdate(ctx, tc.old, tc.new)
			}
			if tc.refused {
				if err == nil || !apierrors.IsInvalid(err) ||
					!strings.Contains(err.Error(), VirtualMachineLastRebootRequestedAtAnnotation) {
					t.Fatalf("want a refusal naming the annotation, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("want admitted, got %v", err)
			}
		})
	}

	// On create, a far-future annotation that is the request itself is the
	// same exception UsableRebootRecordAnnotation makes (the spec field has
	// its own skew check, ValidateRebootRequest, through the webhook).
	self := withAnn(withRequest(base, at(time.Hour)), FormatLastRebootRequestedAt(at(time.Hour)))
	if ferr := ValidateRebootRecordAnnotation(nil, self, rebootTestNow); ferr != nil {
		t.Fatalf("a far-future annotation that is the request is admitted on create, got %v", ferr)
	}
	other := withAnn(withRequest(base, at(time.Hour)), FormatLastRebootRequestedAt(at(2*time.Hour)))
	if ValidateRebootRecordAnnotation(nil, other, rebootTestNow) == nil {
		t.Fatal("a far-future annotation other than the request is refused on create")
	}

	// An update of a VM being deleted is always admitted.
	deleting := withAnn(stored(&last, nil), FormatLastRebootRequestedAt(last))
	now := metav1.NewTime(rebootTestNow)
	deleting.DeletionTimestamp = &now
	if _, err := v.ValidateUpdate(ctx, deleting, stored(&last, nil)); err != nil {
		t.Fatalf("an update of a VM being deleted is admitted, got %v", err)
	}
}
