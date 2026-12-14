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

package opstore_test

import (
	"errors"
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// Operation actions of approved recovery requests: reinspection and release
// of one operation held OutcomeUnknown.

// lastStep is the step of kind's test plan an unknown-outcome test fails.
func lastStep(kind providerv1.OperationKind) string {
	p := testPlans[kind]
	return p[len(p)-1].Name
}

// heldOp is an operation of kind on a fencing-mode store, held
// OutcomeUnknown: its last step's run failed in doubt and the inspection
// failed too. A non-Create operation follows a completed Create of the same
// VM and binding.
type heldOp struct {
	h *harness
	r opstore.Request
}

func newHeldOp(t *testing.T, kind providerv1.OperationKind) heldOp {
	t.Helper()
	h, c := fencingHarness(t)
	atGeneration(t, h, c, 1, 1)
	e := opstore.Epoch{Counter: testFloor + 1, Holder: holderOf(1)}
	fenced := func(r opstore.Request) opstore.Request {
		r.FencingEpoch, r.Session, r.FencingGeneration = &e, c, 1
		return r
	}
	b := rid()
	if kind != kCreate {
		h.do(fenced(h.req("vm", b, kCreate, 1)))
	}
	r := fenced(h.req("vm", b, kind, 2))
	h.mustAccept(r)
	h.exec.fail[lastStep(kind)] = errors.New("connection reset")
	h.exec.probe = errors.New("probe failed")
	if v := h.run(r); v.State != opstore.StateOutcomeUnknown {
		t.Fatalf("setup: %v ended %v{%s}, want OutcomeUnknown", kind, v.State, v.Reason)
	}
	h.exec.probe = nil
	return heldOp{h: h, r: r}
}

// req is an operation action of action naming the held operation.
func (o heldOp) req(action, uid string) opstore.OperationAdminRequest {
	return opstore.OperationAdminRequest{Admin: adminReq(o.h, action, uid, testFloor+1), OpID: o.r.OpID, BindingID: o.r.BindingID,
		VMUID: o.r.VMUID, Kind: o.r.Kind, Attempt: o.r.Attempt}
}

func (o heldOp) apply(t *testing.T, r opstore.OperationAdminRequest) (opstore.OperationAdminResult, error) {
	t.Helper()
	return o.h.s.OperationAdmin(t.Context(), r)
}

// effect makes the world hold (or not) the effect of the held operation's
// step.
func (o heldOp) effect(step string, present bool) {
	o.h.exec.mu.Lock()
	defer o.h.exec.mu.Unlock()
	o.h.exec.present[effKey(o.r.OpID, step)] = present
}

// TestOperationAdmin_ReinspectEvidence: per operation kind, a reinspection
// records COMPLETED{reinspected} only when the held step's effect (or goal)
// is proven; an absent effect or an undecided probe keeps the hold with the
// missing evidence named. No step is ever run.
func TestOperationAdmin_ReinspectEvidence(t *testing.T) {
	for _, kind := range []providerv1.OperationKind{kCreate, kDelete, kPowerOn, kPowerOff, kReconfig} {
		for name, tc := range map[string]struct {
			present bool
			probe   error
			want    opstore.OperationAdminOutcome
			state   opstore.OpState
			reason  string
		}{
			"effect proven":   {present: true, want: opstore.OperationAdminApplied, state: opstore.StateCompleted, reason: opstore.ReasonReinspected},
			"effect absent":   {want: opstore.OperationAdminNotApplicable, state: opstore.StateOutcomeUnknown, reason: opstore.ReasonEvidenceAbsent},
			"probe undecided": {present: true, probe: errors.New("probe failed"), want: opstore.OperationAdminNotApplicable, state: opstore.StateOutcomeUnknown, reason: opstore.ReasonEvidenceUndecided},
		} {
			t.Run(kind.String()+"/"+name, func(t *testing.T) {
				o := newHeldOp(t, kind)
				step := lastStep(kind)
				o.effect(step, tc.present)
				o.h.exec.probe = tc.probe
				res, err := o.apply(t, o.req(opstore.AdminActionOperationReinspect, "req-1"))
				if err != nil || res.Outcome != tc.want || res.State != tc.state {
					t.Fatalf("reinspect: %+v %v, want %v %v", res, err, tc.want, tc.state)
				}
				if tc.want == opstore.OperationAdminNotApplicable && res.Reason != tc.reason {
					t.Fatalf("missing evidence %q, want %q", res.Reason, tc.reason)
				}
				v, _ := o.h.lookup(o.r)
				if v.State != tc.state || (tc.state == opstore.StateCompleted && v.Reason != tc.reason) {
					t.Fatalf("record %v{%s}, want %v", v.State, v.Reason, tc.state)
				}
				if n := o.h.exec.effects(o.r.OpID, step); n != 0 {
					t.Fatalf("the held step ran %d times during reinspection", n)
				}
				if got := o.h.tombstoned(o.r); got != (tc.state == opstore.StateCompleted) {
					t.Fatalf("tombstone %v", got)
				}
				o.h.verifyChain()
			})
		}
	}
}

// TestOperationAdmin_ReinspectReleasesVMOnProof: a Create proven completed
// releases its VM: a new operation of the VM is admitted; a VM still held
// refuses it VM_BUSY.
func TestOperationAdmin_ReinspectReleasesVMOnProof(t *testing.T) {
	o := newHeldOp(t, kPowerOn)
	next := o.h.req("vm", o.r.BindingID, kPowerOff, 3)
	next.FencingEpoch, next.Session, next.FencingGeneration = o.r.FencingEpoch, o.r.Session, 1
	if d := o.h.admit(next); !d.IsRefusal(opstore.RefusalVMBusy) {
		t.Fatalf("a held VM admitted %v: %+v", next.Kind, d)
	}
	o.effect(lastStep(kPowerOn), true)
	if res, err := o.apply(t, o.req(opstore.AdminActionOperationReinspect, "req-1")); err != nil || res.Outcome != opstore.OperationAdminApplied {
		t.Fatalf("reinspect: %+v %v", res, err)
	}
	if d := o.h.admit(next); d.Outcome != opstore.OutcomeAccepted {
		t.Fatalf("after the proof %v is refused: %+v", next.Kind, d)
	}
}

// TestOperationAdmin_StepNotStarted: a held step proven done does not make
// the operation completed while a later step never began.
func TestOperationAdmin_StepNotStarted(t *testing.T) {
	h, c := fencingHarness(t)
	atGeneration(t, h, c, 1, 1)
	e := opstore.Epoch{Counter: testFloor + 1, Holder: holderOf(1)}
	r := h.req("vm", rid(), kCreate, 1)
	r.FencingEpoch, r.Session, r.FencingGeneration = &e, c, 1
	h.mustAccept(r)
	h.exec.fail["prepare"] = errors.New("connection reset")
	h.exec.probe = errors.New("probe failed")
	if v := h.run(r); v.State != opstore.StateOutcomeUnknown {
		t.Fatalf("setup: %v{%s}", v.State, v.Reason)
	}
	h.exec.probe = nil
	o := heldOp{h: h, r: r}
	o.effect("prepare", true)
	o.effect("start", true) // a later step's effect does not count without its intent
	res, err := o.apply(t, o.req(opstore.AdminActionOperationReinspect, "req-1"))
	if err != nil || res.Outcome != opstore.OperationAdminNotApplicable || res.Reason != opstore.ReasonStepNotStarted {
		t.Fatalf("reinspect: %+v %v", res, err)
	}
	if len(res.Steps) != 2 || res.Steps[0].Proof != "inspection" || res.Steps[1].Proof != opstore.ReasonStepNotStarted {
		t.Fatalf("steps %+v", res.Steps)
	}
}

// TestOperationAdmin_IdentityChecks: an operation action acts only on the
// operation whose record carries exactly the grant's identity, under the
// grant's enrolment, at this store and an epoch not below the activated
// one; anything else is refused and changes nothing.
func TestOperationAdmin_IdentityChecks(t *testing.T) {
	for name, tc := range map[string]struct {
		edit   func(o heldOp, r *opstore.OperationAdminRequest)
		err    error
		reason string
	}{
		"another op_id":     {edit: func(_ heldOp, r *opstore.OperationAdminRequest) { r.OpID = rid() }, err: opstore.ErrUnknownOperation},
		"another kind":      {edit: func(_ heldOp, r *opstore.OperationAdminRequest) { r.Kind = kPowerOff }, err: opstore.ErrOperationIdentity},
		"another attempt":   {edit: func(_ heldOp, r *opstore.OperationAdminRequest) { r.Attempt++ }, err: opstore.ErrOperationIdentity},
		"another VM":        {edit: func(_ heldOp, r *opstore.OperationAdminRequest) { r.VMUID = "vm-2" }, err: opstore.ErrOperationIdentity},
		"another binding":   {edit: func(_ heldOp, r *opstore.OperationAdminRequest) { r.BindingID = rid() }, err: opstore.ErrOperationIdentity},
		"another enrolment": {edit: func(_ heldOp, r *opstore.OperationAdminRequest) { r.Admin.EnrolmentID = rid() }, err: opstore.ErrEnrolmentNotActive},
		"another store": {edit: func(_ heldOp, r *opstore.OperationAdminRequest) { r.Admin.StoreID = holderOf(9) },
			reason: opstore.ReasonPreconditionFailed},
		"a stale epoch": {edit: func(_ heldOp, r *opstore.OperationAdminRequest) { r.Admin.Epoch.Counter = testFloor - 1 },
			reason: opstore.ReasonStaleEpoch},
		"not an operation action": {edit: func(_ heldOp, r *opstore.OperationAdminRequest) { r.Admin.Action = opstore.AdminActionQuarantine },
			err: opstore.ErrInvalidRequest},
	} {
		t.Run(name, func(t *testing.T) {
			o := newHeldOp(t, kPowerOn)
			o.effect(lastStep(kPowerOn), true)
			for _, action := range []string{opstore.AdminActionOperationReinspect, opstore.AdminActionOperationRelease} {
				r := o.req(action, "req-"+action)
				tc.edit(o, &r)
				_, err := o.apply(t, r)
				switch {
				case tc.reason != "":
					wantFencingRefusal(t, err, tc.reason)
				case !errors.Is(err, tc.err):
					t.Fatalf("%s: err %v, want %v", action, err, tc.err)
				}
			}
			if v, _ := o.h.lookup(o.r); v.State != opstore.StateOutcomeUnknown {
				t.Fatalf("a refused action changed the operation: %v{%s}", v.State, v.Reason)
			}
			if st := fencingState(t, o.h); st.ConsumedRequests != 0 {
				t.Fatalf("a refused action journalled its request: %+v", st)
			}
		})
	}
}

// TestOperationAdmin_ReleaseAdmitsDeleteOnly: a release ends the operation
// FAILED_DIRTY{operation_release}; the VM then refuses every kind but a
// Delete (VM_BUSY), and the Delete runs and removes the VM.
func TestOperationAdmin_ReleaseAdmitsDeleteOnly(t *testing.T) {
	for _, kind := range []providerv1.OperationKind{kCreate, kPowerOn, kDelete} {
		t.Run(kind.String(), func(t *testing.T) {
			o := newHeldOp(t, kind)
			res, err := o.apply(t, o.req(opstore.AdminActionOperationRelease, "req-r"))
			if err != nil || res.Outcome != opstore.OperationAdminApplied || res.State != opstore.StateFailedDirty {
				t.Fatalf("release: %+v %v", res, err)
			}
			v, _ := o.h.lookup(o.r)
			if v.State != opstore.StateFailedDirty || v.Reason != opstore.ReasonOperationRelease || !o.h.tombstoned(o.r) {
				t.Fatalf("record %v{%s}", v.State, v.Reason)
			}
			fenced := func(k providerv1.OperationKind, attempt uint64) opstore.Request {
				r := o.h.req("vm", o.r.BindingID, k, attempt)
				r.FencingEpoch, r.Session, r.FencingGeneration = o.r.FencingEpoch, o.r.Session, 1
				return r
			}
			for _, k := range []providerv1.OperationKind{kCreate, kPowerOn, kPowerOff, kReconfig} {
				if d := o.h.admit(fenced(k, 9)); !d.IsRefusal(opstore.RefusalVMBusy) {
					t.Fatalf("a released VM admitted %v: %+v", k, d)
				}
			}
			del := fenced(kDelete, 9)
			o.h.do(del)
			if n := o.h.exec.effects(o.r.OpID, lastStep(kind)); n != 0 {
				t.Fatalf("the released operation's step ran %d times", n)
			}
			o.h.verifyChain()
		})
	}
}

// TestOperationAdmin_SucceededButRetryRequested is the duplicate-execution
// scenario: the held operation's effect actually happened (the VMM runs)
// and the operator asks for it to go again. There is no retry: a
// reinspection records it COMPLETED without running anything, and after a
// release the same kind is refused VM_BUSY whatever its attempt or op_id, so
// the effect is never produced a second time.
func TestOperationAdmin_SucceededButRetryRequested(t *testing.T) {
	for _, action := range []string{opstore.AdminActionOperationReinspect, opstore.AdminActionOperationRelease} {
		t.Run(action, func(t *testing.T) {
			o := newHeldOp(t, kPowerOn)
			step := lastStep(kPowerOn)
			o.effect(step, true) // the original operation took effect
			if _, err := o.apply(t, o.req(action, "req-1")); err != nil {
				t.Fatalf("%s: %v", action, err)
			}
			retry := o.h.req("vm", o.r.BindingID, kPowerOn, o.r.Attempt+1)
			retry.FencingEpoch, retry.Session, retry.FencingGeneration = o.r.FencingEpoch, o.r.Session, 1
			if action == opstore.AdminActionOperationRelease {
				if d := o.h.admit(retry); !d.IsRefusal(opstore.RefusalVMBusy) {
					t.Fatalf("a retry after a release was admitted: %+v", d)
				}
			}
			// The original op_id delivered again is answered from its record
			// and never runs.
			if d := o.h.admit(o.r); d.Outcome != opstore.OutcomeKnown {
				t.Fatalf("re-delivery of the original op_id: %+v", d)
			}
			if _, err := o.h.s.Execute(t.Context(), ref(o.r), nil); err == nil {
				if v, _ := o.h.lookup(o.r); !opstore.Terminal(v.State) {
					t.Fatalf("the original operation is runnable again: %v", v.State)
				}
			}
			if n := o.h.exec.effects(o.r.OpID, step); n != 0 {
				t.Fatalf("the original operation's effect was produced again (%d runs)", n)
			}
		})
	}
}

// TestOperationAdmin_OncePerRequest: a request applied is answered again as
// applied; another request on a settled operation is not applicable; a
// request journalled by another action is REQUEST_CONSUMED; an operation
// that is not held OutcomeUnknown is not applicable.
func TestOperationAdmin_OncePerRequest(t *testing.T) {
	o := newHeldOp(t, kPowerOn)
	o.effect(lastStep(kPowerOn), true)
	r := o.req(opstore.AdminActionOperationReinspect, "req-1")
	if res, err := o.apply(t, r); err != nil || res.Outcome != opstore.OperationAdminApplied {
		t.Fatalf("first: %+v %v", res, err)
	}
	if res, err := o.apply(t, r); err != nil || res.Outcome != opstore.OperationAdminAlreadyApplied || res.State != opstore.StateCompleted {
		t.Fatalf("again: %+v %v", res, err)
	}
	if st := fencingState(t, o.h); st.ConsumedRequests != 1 {
		t.Fatalf("consumed requests %d", st.ConsumedRequests)
	}
	if res, err := o.apply(t, o.req(opstore.AdminActionOperationRelease, "req-2")); err != nil ||
		res.Outcome != opstore.OperationAdminNotApplicable || res.State != opstore.StateCompleted {
		t.Fatalf("a release of a completed operation: %+v %v", res, err)
	}
	_, err := o.apply(t, o.req(opstore.AdminActionOperationRelease, "req-1"))
	wantFencingRefusal(t, err, opstore.ReasonRequestConsumed)
}

// TestOperationAdmin_VMRecordChecks: an operation whose VM record names
// another busy operation, or another binding, than the operation's record is
// refused for both actions and nothing changes.
func TestOperationAdmin_VMRecordChecks(t *testing.T) {
	for name, edit := range map[string]func(o heldOp) error{
		"another busy operation": func(o heldOp) error { return opstore.EditVMRecord(t.Context(), o.h.s, o.r.VMUID, rid(), nil) },
		"another binding":        func(o heldOp) error { return opstore.EditVMRecord(t.Context(), o.h.s, o.r.VMUID, nil, rid()) },
	} {
		t.Run(name, func(t *testing.T) {
			o := newHeldOp(t, kPowerOn)
			o.effect(lastStep(kPowerOn), true)
			if err := edit(o); err != nil {
				t.Fatal(err)
			}
			for _, action := range []string{opstore.AdminActionOperationReinspect, opstore.AdminActionOperationRelease} {
				if _, err := o.apply(t, o.req(action, "req-"+action)); !errors.Is(err, opstore.ErrOperationIdentity) {
					t.Fatalf("%s: err %v, want ErrOperationIdentity", action, err)
				}
			}
			if v, _ := o.h.lookup(o.r); v.State != opstore.StateOutcomeUnknown {
				t.Fatalf("the operation changed: %v{%s}", v.State, v.Reason)
			}
			if st := fencingState(t, o.h); st.ConsumedRequests != 0 {
				t.Fatalf("a refused action journalled its request")
			}
		})
	}
}
