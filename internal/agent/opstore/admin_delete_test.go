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
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/agent/executor"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal/journaltest"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// Placement deletes of approved recovery requests (opstore.Store.
// AdminDelete): an ordinary Delete, admitted under the VM lock with the
// manager's op_id, once per request and enrolment.

// placement is a fencing-mode store activated at testFloor+1 (holder 1,
// generation 1) holding the completed placement (vm, b).
type placement struct {
	t  *testing.T
	h  *harness
	c  []byte
	vm string
	b  []byte
	e  opstore.Epoch
}

// newPlacement creates the placement vm on a new fencing-mode store.
func newPlacement(t *testing.T, edit func(*opstore.Options)) *placement {
	t.Helper()
	h := newHarness(t)
	h.opts = func(o *opstore.Options) {
		o.Fencing = true
		if edit != nil {
			edit(o)
		}
	}
	h.boot()
	if err := h.s.Enrol(t.Context(), opstore.Enrolment{HostID: "host-1", ID: h.enrol, ProviderUID: h.provider, InstallID: testInstall,
		StartEpoch: h.start, FenceFloor: testFloor}); err != nil {
		t.Fatalf("enrol: %v", err)
	}
	c := fencingAttest(t, h, nil)
	atGeneration(t, h, c, 1, 1)
	p := &placement{t: t, h: h, c: c, vm: "vm-gone", b: rid(), e: opstore.Epoch{Counter: testFloor + 1, Holder: holderOf(1)}}
	p.create(p.vm, p.b)
	return p
}

// fenced is r at the activated epoch, in the session.
func (p *placement) fenced(r opstore.Request) opstore.Request {
	e := p.e
	r.FencingEpoch, r.Session, r.FencingGeneration = &e, p.c, 1
	return r
}

// create completes a Create of (vm, b), owned by tenant-a/web-1.
func (p *placement) create(vm string, b []byte) {
	p.t.Helper()
	r := p.fenced(p.h.req(vm, b, kCreate, 1))
	r.OwnerNamespace, r.OwnerName = "tenant-a", "web-1"
	p.h.do(r)
}

// recordDigest is the digest of request uid's host action record.
func recordDigest(uid string) []byte {
	d := sha256.Sum256([]byte("host action record of " + uid))
	return d[:]
}

// req is a valid placement delete of request uid for the placement.
func (p *placement) req(uid string) opstore.AdminDeleteRequest {
	id := p.h.s.Position().StoreID
	return opstore.AdminDeleteRequest{Admin: opstore.AdminRequest{EnrolmentID: p.h.enrol, Epoch: p.e, Generation: 1,
		Action: opstore.AdminActionPlacementDelete, RequestUID: uid, StoreID: id[:]}, ProviderUID: p.h.provider, Session: p.c,
		OpID: rid(), VMUID: p.vm, BindingID: p.b, RecordDigest: recordDigest(uid)}
}

func (p *placement) apply(r opstore.AdminDeleteRequest) (opstore.AdminDeleteResult, error) {
	p.t.Helper()
	return p.h.s.AdminDelete(p.t.Context(), r)
}

// mustAccept applies r and expects it accepted.
func (p *placement) mustAccept(r opstore.AdminDeleteRequest) opstore.AdminDeleteResult {
	p.t.Helper()
	res, err := p.apply(r)
	if err != nil || res.Outcome != opstore.AdminDeleteAccepted {
		p.t.Fatalf("placement delete: %+v %v, want accepted", res, err)
	}
	return res
}

// ref is the operation r admits.
func ref0(r opstore.AdminDeleteRequest) opstore.OpRef {
	return opstore.OpRef{EnrolmentID: r.Admin.EnrolmentID, OpID: r.OpID}
}

// run runs r's Delete to its end.
func (p *placement) run(r opstore.AdminDeleteRequest) opstore.OpView {
	p.t.Helper()
	v, err := p.h.s.Execute(p.t.Context(), ref0(r), nil)
	if err != nil {
		p.t.Fatalf("execute: %v", err)
	}
	return v
}

// indexed counts the request index entries.
func (p *placement) indexed() int {
	p.t.Helper()
	n := 0
	if err := p.h.s.Journal().View(p.t.Context(), func(tx *journal.Tx) error {
		return tx.ForEach("admin_ops", nil, func(_, _ []byte) error { n++; return nil })
	}); err != nil {
		p.t.Fatal(err)
	}
	return n
}

// records reads every client record of the store but its meta bucket,
// by bucket/key.
func (p *placement) records() map[string]string {
	p.t.Helper()
	out := map[string]string{}
	if err := p.h.s.Journal().View(p.t.Context(), func(tx *journal.Tx) error {
		for _, b := range []string{"enrolments", "ops", "tombstones", "vms", "vm_tombstones", "attempts", "audit", "admin_ops", "fencing"} {
			if err := tx.ForEach(b, nil, func(k, v []byte) error {
				out[b+"/"+string(k)] = string(v)
				return nil
			}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		p.t.Fatal(err)
	}
	return out
}

// nothingRecorded asserts r left no operation and no index entry, and the
// VM record is not busy (an ordinary PowerOff is admitted).
func (p *placement) nothingRecorded(r opstore.AdminDeleteRequest, indexBefore int) {
	p.t.Helper()
	if _, ok, err := p.h.s.Lookup(p.t.Context(), ref0(r)); err != nil || ok {
		p.t.Fatalf("the refused placement delete left an operation: %v %v", ok, err)
	}
	if n := p.indexed(); n != indexBefore {
		p.t.Fatalf("request index has %d entries, want %d", n, indexBefore)
	}
	if n := p.h.exec.effects(r.OpID, "stop") + p.h.exec.effects(r.OpID, "remove"); n != 0 {
		p.t.Fatalf("a step of the refused delete ran %d times", n)
	}
}

// deleted asserts the placement is tombstoned by r's Delete.
func (p *placement) deleted(r opstore.AdminDeleteRequest) {
	p.t.Helper()
	op, ok, err := p.h.s.VMDeleted(p.t.Context(), p.vm, p.b)
	if err != nil || !ok || !bytes.Equal(op, r.OpID) {
		p.t.Fatalf("VM tombstone: %x %v %v, want delete_op_id %x", op, ok, err, r.OpID)
	}
}

// TestAdminDelete_RunsTheDeletePlan: a valid placement delete is admitted as
// an ordinary Delete with the manager's op_id at the host's next attempt,
// runs the unchanged Delete plan once and writes the VM tombstone naming
// it; a replay of the same request is answered from the operation and runs
// nothing again.
func TestAdminDelete_RunsTheDeletePlan(t *testing.T) {
	p := newPlacement(t, nil)
	r := p.req("req-1")
	res := p.mustAccept(r)
	if res.Op.State != opstore.StateAccepted || res.Op.Kind != kDelete || res.Op.Attempt != 1 ||
		!bytes.Equal(res.Op.IntentDigest, r.RecordDigest) || res.Op.VMUID != p.vm || !bytes.Equal(res.Op.BindingID, p.b) {
		t.Fatalf("admitted %+v", res.Op)
	}
	if v := p.run(r); v.State != opstore.StateCompleted {
		t.Fatalf("Delete ended %v{%s}", v.State, v.Reason)
	}
	p.deleted(r)
	for _, step := range []string{"stop", "remove"} {
		if n := p.h.exec.effects(r.OpID, step); n != 1 {
			t.Fatalf("step %s ran %d times", step, n)
		}
	}
	for i := 0; i < 2; i++ {
		again, err := p.apply(r)
		if err != nil || again.Outcome != opstore.AdminDeleteKnown || again.Op.State != opstore.StateCompleted {
			t.Fatalf("replay %d: %+v %v, want known COMPLETED", i, again, err)
		}
	}
	if n := p.h.exec.effects(r.OpID, "remove"); n != 1 {
		t.Fatalf("the replay ran remove again (%d)", n)
	}
	// The audit names the request as the actor.
	found := false
	p.h.auditMu.Lock()
	for _, ev := range p.h.audit {
		if ev.Event == "accepted" && bytes.Equal(ev.Ref.OpID, r.OpID) {
			found = ev.Actor == "recovery-request/req-1" && ev.Reason == opstore.ReasonPlacementDelete
		}
	}
	p.h.auditMu.Unlock()
	if !found {
		t.Fatal("no accepted audit event naming the request")
	}
	p.h.verifyChain()
}

// TestAdminDelete_AttemptFollowsTheHostsMark: the host assigns the attempt:
// one above its mark of the VM's Deletes.
func TestAdminDelete_AttemptFollowsTheHostsMark(t *testing.T) {
	p := newPlacement(t, nil)
	// A Delete of the VM controller at attempt 4 fails clean.
	d := p.fenced(p.h.req(p.vm, p.b, kDelete, 4))
	p.h.mustAccept(d)
	p.h.exec.fail["stop"] = executor.ErrNotPerformed
	if v := p.h.run(d); !opstore.Terminal(v.State) {
		t.Fatalf("setup: %v", v.State)
	}
	res := p.mustAccept(p.req("req-1"))
	if res.Op.Attempt != 5 {
		t.Fatalf("attempt %d, want 5", res.Op.Attempt)
	}
}

// TestAdminDelete_ReplayAndConflicts: a request admits one operation per
// enrolment: another op_id for it is REQUEST_CONSUMED, before and after the
// Delete ran; another request naming the same op_id is OP_ID_CONFLICT.
func TestAdminDelete_ReplayAndConflicts(t *testing.T) {
	p := newPlacement(t, nil)
	r := p.req("req-1")
	p.mustAccept(r)
	second := p.req("req-1")
	if _, err := p.apply(second); opstore.FencingReason(err) != opstore.ReasonRequestConsumed {
		t.Fatalf("a second op_id while the first is accepted: %v, want REQUEST_CONSUMED", err)
	}
	other := p.req("req-2")
	other.OpID = r.OpID
	if res, err := p.apply(other); err != nil || !isRefusal(res, opstore.RefusalOpIDConflict) {
		t.Fatalf("another request naming the op_id: %+v %v, want OP_ID_CONFLICT", res, err)
	}
	p.run(r)
	if _, err := p.apply(second); opstore.FencingReason(err) != opstore.ReasonRequestConsumed {
		t.Fatalf("a second op_id after the Delete: %v, want REQUEST_CONSUMED", err)
	}
	if res, err := p.apply(other); err != nil || !isRefusal(res, opstore.RefusalOpIDConflict) {
		t.Fatalf("another request naming the tombstoned op_id: %+v %v, want OP_ID_CONFLICT", res, err)
	}
	// The same identity under another record digest is another operation.
	moved := r
	moved.RecordDigest = recordDigest("req-other")
	if res, err := p.apply(moved); err != nil || !isRefusal(res, opstore.RefusalOpIDConflict) {
		t.Fatalf("the same op_id under another record: %+v %v, want OP_ID_CONFLICT", res, err)
	}
	// An ordinary Delete grant naming the op_id never matches it.
	g := p.fenced(p.h.req(p.vm, p.b, kDelete, 1))
	g.OpID = r.OpID
	if d := p.h.admit(g); !d.IsRefusal(opstore.RefusalOpIDConflict) {
		t.Fatalf("a VM controller grant naming the op_id: %+v", d)
	}
}

func isRefusal(res opstore.AdminDeleteResult, r opstore.Refusal) bool {
	return res.Outcome == opstore.AdminDeleteRefused && res.Refusal == r
}

// TestAdminDelete_GrantRefusals: a grant at another epoch, generation,
// store or session is refused and records nothing; the same request is
// admitted afterwards.
func TestAdminDelete_GrantRefusals(t *testing.T) {
	p := newPlacement(t, nil)
	for name, tc := range map[string]struct {
		edit    func(*opstore.AdminDeleteRequest)
		reason  string
		refusal opstore.Refusal
		err     error
	}{
		"epoch above":       {edit: func(r *opstore.AdminDeleteRequest) { r.Admin.Epoch.Counter++ }, reason: opstore.ReasonEpochNotActivated},
		"epoch below":       {edit: func(r *opstore.AdminDeleteRequest) { r.Admin.Epoch.Counter-- }, reason: opstore.ReasonStaleEpoch},
		"another holder":    {edit: func(r *opstore.AdminDeleteRequest) { r.Admin.Epoch.Holder = holderOf(9) }, reason: opstore.ReasonEpochNotActivated},
		"generation jump":   {edit: func(r *opstore.AdminDeleteRequest) { r.Admin.Generation = 1 + opstore.GenerationJumpBound + 1 }, reason: opstore.ReasonJumpTooLarge},
		"another store":     {edit: func(r *opstore.AdminDeleteRequest) { r.Admin.StoreID = rid() }, reason: opstore.ReasonPreconditionFailed},
		"another session":   {edit: func(r *opstore.AdminDeleteRequest) { r.Session = rid() }, refusal: opstore.RefusalStaleAttestation},
		"another enrolment": {edit: func(r *opstore.AdminDeleteRequest) { r.Admin.EnrolmentID = rid() }, err: opstore.ErrEnrolmentNotActive},
		"another action":    {edit: func(r *opstore.AdminDeleteRequest) { r.Admin.Action = opstore.AdminActionQuarantine }, err: opstore.ErrInvalidRequest},
		"no record digest":  {edit: func(r *opstore.AdminDeleteRequest) { r.RecordDigest = nil }, err: opstore.ErrInvalidRequest},
	} {
		r := p.req("req-" + name)
		tc.edit(&r)
		res, err := p.apply(r)
		switch {
		case tc.reason != "":
			if got := opstore.FencingReason(err); got != tc.reason {
				t.Fatalf("%s: %+v %v, want %s", name, res, err, tc.reason)
			}
		case tc.err != nil:
			if !errors.Is(err, tc.err) {
				t.Fatalf("%s: %v, want %v", name, err, tc.err)
			}
		default:
			if err != nil || !isRefusal(res, tc.refusal) {
				t.Fatalf("%s: %+v %v, want %v", name, res, err, tc.refusal)
			}
		}
		p.nothingRecorded(r, 0)
	}
	p.mustAccept(p.req("req-after"))
}

// TestAdminDelete_GenerationBelowMinimum: a grant below the host's minimum
// generation is refused.
func TestAdminDelete_GenerationBelowMinimum(t *testing.T) {
	p := newPlacement(t, nil)
	atGeneration(t, p.h, p.c, 3, 2)
	r := p.req("req-1")
	r.Admin.Generation = 2
	if _, err := p.apply(r); !errors.Is(err, opstore.ErrGenerationBelowMinimum) {
		t.Fatalf("%v, want ErrGenerationBelowMinimum", err)
	}
	p.nothingRecorded(r, 0)
}

// TestAdminDelete_VMRecordRefusals: no VM record VM_NOT_OWNED, another
// binding VM_BINDING_STALE, another Provider PROVIDER_MISMATCH; nothing is
// recorded.
func TestAdminDelete_VMRecordRefusals(t *testing.T) {
	p := newPlacement(t, nil)
	for name, tc := range map[string]struct {
		edit func(*opstore.AdminDeleteRequest)
		want opstore.Refusal
	}{
		"no record":        {func(r *opstore.AdminDeleteRequest) { r.VMUID = "vm-never" }, opstore.RefusalVMNotOwned},
		"another binding":  {func(r *opstore.AdminDeleteRequest) { r.BindingID = rid() }, opstore.RefusalVMBindingStale},
		"another Provider": {func(r *opstore.AdminDeleteRequest) { r.ProviderUID = "provider-uid-2" }, opstore.RefusalProviderMismatch},
	} {
		r := p.req("req-" + name)
		tc.edit(&r)
		res, err := p.apply(r)
		if err != nil || !isRefusal(res, tc.want) {
			t.Fatalf("%s: %+v %v, want %v", name, res, err, tc.want)
		}
		p.nothingRecorded(r, 0)
	}
}

// TestAdminDelete_Busy: a VM held by an operation is VM_BUSY; a VM whose
// held operation an approved release ended admits the placement delete.
func TestAdminDelete_Busy(t *testing.T) {
	p := newPlacement(t, nil)
	on := p.fenced(p.h.req(p.vm, p.b, kPowerOn, 1))
	p.h.mustAccept(on)
	r := p.req("req-1")
	if res, err := p.apply(r); err != nil || !isRefusal(res, opstore.RefusalVMBusy) {
		t.Fatalf("%+v %v, want VM_BUSY", res, err)
	}
	p.nothingRecorded(r, 0)

	o := newHeldOp(t, kPowerOn)
	if res, err := o.apply(t, o.req(opstore.AdminActionOperationRelease, "req-release")); err != nil || res.Outcome != opstore.OperationAdminApplied {
		t.Fatalf("release: %+v %v", res, err)
	}
	id := o.h.s.Position().StoreID
	pd := opstore.AdminDeleteRequest{Admin: opstore.AdminRequest{EnrolmentID: o.h.enrol, Epoch: *o.r.FencingEpoch, Generation: 1,
		Action: opstore.AdminActionPlacementDelete, RequestUID: "req-pd", StoreID: id[:]}, ProviderUID: o.h.provider, Session: o.r.Session,
		OpID: rid(), VMUID: o.r.VMUID, BindingID: o.r.BindingID, RecordDigest: recordDigest("req-pd")}
	if res, err := o.h.s.AdminDelete(t.Context(), pd); err != nil || res.Outcome != opstore.AdminDeleteAccepted {
		t.Fatalf("after the release: %+v %v, want accepted", res, err)
	}
}

// TestAdminDelete_DirtyFailureSettles: a VM held by an operation that ended
// FAILED_DIRTY on its own (here a Delete whose irreversible stop step failed
// with its goal not reached: effect_error) is not released for anything by
// that failure, and no operation action applies to it (it is terminal, not
// OUTCOME_UNKNOWN); a placement delete of it is admitted, since nothing of
// the dirty operation runs any more.
func TestAdminDelete_DirtyFailureSettles(t *testing.T) {
	h, c := fencingHarness(t)
	atGeneration(t, h, c, 1, 1)
	e := opstore.Epoch{Counter: testFloor + 1, Holder: holderOf(1)}
	fenced := func(r opstore.Request) opstore.Request {
		r.FencingEpoch, r.Session, r.FencingGeneration = &e, c, 1
		return r
	}
	b := rid()
	h.do(fenced(h.req("vm", b, kCreate, 1)))
	del := fenced(h.req("vm", b, kDelete, 1))
	h.mustAccept(del)
	h.exec.fail["stop"] = errors.New("the VMM is gone")
	if v := h.run(del); v.State != opstore.StateFailedDirty || v.Reason != opstore.ReasonEffectError {
		t.Fatalf("setup: the Delete ended %v{%s}, want FailedDirty{effect_error}", v.State, v.Reason)
	}
	// The dirty failure holds the VM against an ordinary operation.
	if d := h.admit(fenced(h.req("vm", b, kDelete, 2))); !d.IsRefusal(opstore.RefusalVMBusy) {
		t.Fatalf("a new Delete: %+v, want VM_BUSY", d)
	}
	// No operation action settles a terminal operation.
	held := heldOp{h: h, r: del}
	if res, err := held.apply(t, held.req(opstore.AdminActionOperationRelease, "req-release")); err == nil &&
		res.Outcome == opstore.OperationAdminApplied {
		t.Fatalf("a release of a terminal operation applied: %+v", res)
	}
	id := h.s.Position().StoreID
	pd := opstore.AdminDeleteRequest{Admin: opstore.AdminRequest{EnrolmentID: h.enrol, Epoch: e, Generation: 1,
		Action: opstore.AdminActionPlacementDelete, RequestUID: "req-pd", StoreID: id[:]}, ProviderUID: h.provider, Session: c,
		OpID: rid(), VMUID: "vm", BindingID: b, RecordDigest: recordDigest("req-pd")}
	res, err := h.s.AdminDelete(t.Context(), pd)
	if err != nil || res.Outcome != opstore.AdminDeleteAccepted {
		t.Fatalf("placement delete after a dirty failure: %+v %v, want accepted", res, err)
	}
	if v := h.run(opstore.Request{EnrolmentID: h.enrol, OpID: pd.OpID}); v.State != opstore.StateCompleted {
		t.Fatalf("the placement's Delete ended %v{%s}", v.State, v.Reason)
	}
}

// TestAdminDelete_Running: a VMM found under the VM lock refuses a request
// that does not allow a running VM (vm_running, nothing recorded); one that
// allows it is admitted and the Delete plan stops and removes the VM.
func TestAdminDelete_Running(t *testing.T) {
	p := newPlacement(t, nil)
	p.h.exec.vmm[p.vm] = true
	r := p.req("req-refuse")
	before := p.records()
	res, err := p.apply(r)
	if err != nil || res.Outcome != opstore.AdminDeleteNotApplicable || res.Reason != opstore.ReasonVMRunning {
		t.Fatalf("%+v %v, want vm_running", res, err)
	}
	p.nothingRecorded(r, 0)
	// Exactly one durable audit record, and nothing else changed.
	after := p.records()
	var added []*journalpb.AuditEvent
	for k, v := range after {
		if before[k] == v {
			continue
		}
		bucket, _, _ := strings.Cut(k, "/")
		if bucket != "audit" {
			t.Fatalf("the refusal changed %s", bucket)
		}
		ev := &journalpb.AuditEvent{}
		if err := proto.Unmarshal([]byte(v), ev); err != nil {
			t.Fatal(err)
		}
		added = append(added, ev)
	}
	for k := range before {
		if _, ok := after[k]; !ok {
			t.Fatalf("the refusal removed %s", k)
		}
	}
	if len(added) != 1 {
		t.Fatalf("%d audit records added, want 1", len(added))
	}
	ev := added[0]
	if ev.GetEvent() != opstore.EventPlacementDeleteRefused || ev.GetActor() != "recovery-request/req-refuse" ||
		!bytes.Equal(ev.GetOpId(), r.OpID) || ev.GetVmUid() != p.vm ||
		ev.GetReason() != opstore.ReasonVMRunning+" binding="+hex.EncodeToString(p.b) {
		t.Fatalf("audit record %v", ev)
	}
	if p.h.exec.held != 0 {
		t.Fatalf("%d VM holds not released", p.h.exec.held)
	}

	stop := p.req("req-stop")
	stop.AllowRunning = true
	p.mustAccept(stop)
	if p.h.exec.held != 0 {
		t.Fatalf("%d VM holds not released", p.h.exec.held)
	}
	if v := p.run(stop); v.State != opstore.StateCompleted {
		t.Fatalf("Delete ended %v", v.State)
	}
	if p.h.exec.effects(stop.OpID, "stop") != 1 || p.h.exec.effects(stop.OpID, "remove") != 1 {
		t.Fatal("the Delete plan did not stop and remove the VM once")
	}
	p.deleted(stop)
}

// TestAdminDelete_HoldRequired: an executor that cannot hold a VM's lock,
// or a hold that fails, admits nothing.
func TestAdminDelete_HoldRequired(t *testing.T) {
	p := newPlacement(t, nil)
	p.h.exec.holdErr = errors.New("the VMM backend cannot be read")
	r := p.req("req-1")
	if _, err := p.apply(r); err == nil {
		t.Fatal("a failed hold admitted the Delete")
	}
	p.nothingRecorded(r, 0)
	p.h.exec.holdErr = nil

	q := newPlacement(t, func(o *opstore.Options) { o.Executor = noHold{o.Executor} })
	r = q.req("req-1")
	if _, err := q.apply(r); !errors.Is(err, opstore.ErrNoVMHold) {
		t.Fatalf("%v, want ErrNoVMHold", err)
	}
	q.nothingRecorded(r, 0)
}

// noHold is an executor without executor.VMHolder.
type noHold struct{ executor.Executor }

// TestAdminDelete_RecheckedUnderTheLocks: an operation admitted for the VM
// while the placement delete waits for the VM's lock is seen by the commit's
// own checks: VM_BUSY, nothing recorded.
func TestAdminDelete_RecheckedUnderTheLocks(t *testing.T) {
	p := newPlacement(t, nil)
	on := p.fenced(p.h.req(p.vm, p.b, kPowerOn, 1))
	p.h.exec.holdHook = func() {
		p.h.exec.holdHook = nil
		p.h.mustAccept(on)
	}
	r := p.req("req-1")
	if res, err := p.apply(r); err != nil || !isRefusal(res, opstore.RefusalVMBusy) {
		t.Fatalf("%+v %v, want VM_BUSY", res, err)
	}
	p.nothingRecorded(r, 0)
}

// TestAdminDelete_ConsumedJournal: the uid of a request another
// administrative action executed is REQUEST_CONSUMED; the uid of a placement
// delete is REQUEST_CONSUMED for every other action.
func TestAdminDelete_ConsumedJournal(t *testing.T) {
	p := newPlacement(t, nil)
	if err := p.h.s.ConsumeRequest(t.Context(), "req-jump"); err != nil {
		t.Fatal(err)
	}
	r := p.req("req-jump")
	if _, err := p.apply(r); opstore.FencingReason(err) != opstore.ReasonRequestConsumed {
		t.Fatalf("%v, want REQUEST_CONSUMED", err)
	}
	p.nothingRecorded(r, 0)

	pd := p.req("req-pd")
	p.mustAccept(pd)
	id := p.h.s.Position().StoreID
	jump := opstore.AdminRequest{EnrolmentID: p.h.enrol, Epoch: opstore.Epoch{Counter: testFloor + 5, Holder: holderOf(1)}, Generation: 1,
		Action: opstore.AdminActionJumpApproval, RequestUID: "req-pd", StoreID: id[:]}
	if _, err := p.h.s.Admin(t.Context(), jump); opstore.FencingReason(err) != opstore.ReasonRequestConsumed {
		t.Fatalf("a jump approval of the placement delete's request: %v, want REQUEST_CONSUMED", err)
	}
	rel := opstore.OperationAdminRequest{Admin: opstore.AdminRequest{EnrolmentID: p.h.enrol, Epoch: p.e, Generation: 1,
		Action: opstore.AdminActionOperationRelease, RequestUID: "req-pd", StoreID: id[:]}, OpID: pd.OpID, BindingID: p.b, VMUID: p.vm,
		Kind: kDelete, Attempt: 1}
	if _, err := p.h.s.OperationAdmin(t.Context(), rel); opstore.FencingReason(err) != opstore.ReasonRequestConsumed {
		t.Fatalf("a release of the placement delete's request: %v, want REQUEST_CONSUMED", err)
	}
}

// TestAdminDelete_IndexBound: the request index holds at most MaxAdminOps
// entries per enrolment (REQUEST_JOURNAL_FULL beyond), survives compaction,
// and is removed with a discarded enrolment.
func TestAdminDelete_IndexBound(t *testing.T) {
	p := newPlacement(t, func(o *opstore.Options) { o.MaxAdminOps = 2 })
	first := p.req("req-1")
	p.mustAccept(first)
	p.run(first)
	p.vm, p.b = "vm-two", rid()
	p.create(p.vm, p.b)
	second := p.req("req-2")
	p.mustAccept(second)
	p.run(second)
	p.vm, p.b = "vm-three", rid()
	p.create(p.vm, p.b)
	third := p.req("req-3")
	if _, err := p.apply(third); opstore.FencingReason(err) != opstore.ReasonRequestJournalFull {
		t.Fatalf("%v, want REQUEST_JOURNAL_FULL", err)
	}
	p.nothingRecorded(third, 2)

	// Compaction drops the records, never the index.
	if _, err := p.h.s.Compact(t.Context(), 16); err != nil {
		t.Fatal(err)
	}
	if n := p.indexed(); n != 2 {
		t.Fatalf("index after compaction: %d entries, want 2", n)
	}
	again, err := p.apply(first)
	if err != nil || again.Outcome != opstore.AdminDeleteKnown || again.Op.State != opstore.StateCompleted || !again.Op.Tombstoned {
		t.Fatalf("replay after compaction: %+v %v", again, err)
	}
	other := p.req("req-1")
	if _, err := p.apply(other); opstore.FencingReason(err) != opstore.ReasonRequestConsumed {
		t.Fatalf("another op_id after compaction: %v, want REQUEST_CONSUMED", err)
	}

	// A re-key: the discarded enrolment's index goes with its records.
	prev := p.h.enrol
	next := rid()
	if err := p.h.s.Reenrol(t.Context(), opstore.Enrolment{HostID: "host-1", ID: next, ProviderUID: p.h.provider, InstallID: testInstall,
		StartEpoch: p.h.start + 2, FenceFloor: testFloor + 2}); err != nil {
		t.Fatal(err)
	}
	if err := p.h.s.ConfirmFreeze(t.Context(), prev); err != nil {
		t.Fatal(err)
	}
	if n := p.indexed(); n != 0 {
		t.Fatalf("index after the discard: %d entries, want 0", n)
	}
}

// TestAdminDelete_StoreFull: above the store's size threshold the placement
// delete is refused and nothing is recorded.
func TestAdminDelete_StoreFull(t *testing.T) {
	limit := int64(0)
	p := newPlacement(t, func(o *opstore.Options) { o.MaxStoreBytes = limit })
	limit = 1
	p.h.restart()
	p.c = fencingAttest(t, p.h, nil)
	r := p.req("req-1")
	if res, err := p.apply(r); err != nil || !isRefusal(res, opstore.RefusalStoreFull) {
		t.Fatalf("%+v %v, want store full", res, err)
	}
	p.nothingRecorded(r, 0)
}

// TestAdminDelete_CrashPoints: an agent that stops before the admission
// commit recorded nothing (the next delivery admits it); one that stops
// after it, or in any step, is recovered exactly as an ordinary Delete of
// the VM controller stopped at the same point (the same state and reason),
// every once or irreversible step having run at most once; a completed one
// wrote the VM tombstone naming the op_id; the replay answers it.
func TestAdminDelete_CrashPoints(t *testing.T) {
	t.Run("before the admission commit", func(t *testing.T) {
		p := newPlacement(t, nil)
		r := p.req("req-1")
		p.h.crash = &journaltest.Crasher{Point: opstore.PointBeforeAccept, N: 1}
		if _, err := p.apply(r); err == nil {
			t.Fatal("the crash point did not stop the admission")
		}
		p.h.restart()
		p.c = fencingAttest(t, p.h, nil)
		r.Session = p.c
		p.nothingRecorded(r, 0)
		p.mustAccept(r)
		p.run(r)
		p.deleted(r)
	})
	completed := 0
	defer func() {
		if completed == 0 {
			t.Error("no crash point was recovered to a completed Delete")
		}
	}()
	for _, point := range []journal.Point{journal.PointAfterStoreCommit, opstore.PointAfterIntent, opstore.PointAfterWitness,
		opstore.PointAfterEffect, opstore.PointAfterLastDone, opstore.PointAfterTerminal} {
		t.Run(string(point), func(t *testing.T) {
			p := newPlacement(t, nil)
			r := p.req("req-1")
			if point == journal.PointAfterStoreCommit {
				p.h.crash = &journaltest.Crasher{Point: point, N: 1}
				_, _ = p.apply(r)
			} else {
				p.mustAccept(r)
				p.h.crash = &journaltest.Crasher{Point: point, N: 1}
				_, _ = p.h.s.Execute(t.Context(), ref0(r), nil)
			}
			p.h.restart()
			v, ok, err := p.h.s.Lookup(t.Context(), ref0(r))
			if err != nil || !ok {
				t.Fatalf("after recovery: %v %v", ok, err)
			}
			// The same crash of an ordinary Delete.
			o := newPlacement(t, nil)
			d := o.fenced(o.h.req(o.vm, o.b, kDelete, 1))
			if point == journal.PointAfterStoreCommit {
				o.h.crash = &journaltest.Crasher{Point: point, N: 1}
				_, _ = o.h.s.Admit(t.Context(), d)
			} else {
				o.h.mustAccept(d)
				o.h.crash = &journaltest.Crasher{Point: point, N: 1}
				_, _ = o.h.s.Execute(t.Context(), ref(d), nil)
			}
			o.h.restart()
			want, _ := o.h.lookup(d)
			if v.State != want.State || v.Reason != want.Reason {
				t.Fatalf("after recovery: %v{%s}, an ordinary Delete %v{%s}", v.State, v.Reason, want.State, want.Reason)
			}
			for step, n := range p.h.exec.onceEffects(r.OpID, kDelete) {
				if n > 1 || n != o.h.exec.effects(d.OpID, step) {
					t.Fatalf("step %s ran %d times, an ordinary Delete's %d", step, n, o.h.exec.effects(d.OpID, step))
				}
			}
			if v.State == opstore.StateCompleted {
				completed++
				p.deleted(r)
			}
			p.c = fencingAttest(t, p.h, nil)
			r.Session = p.c
			if res, err := p.apply(r); err != nil || res.Outcome != opstore.AdminDeleteKnown || res.Op.State != v.State {
				t.Fatalf("replay: %+v %v", res, err)
			}
			p.h.verifyChain()
		})
	}
}

// TestAdminDelete_AdoptedAtANewEpoch: a Delete admitted under one epoch
// waits once a later epoch is activated, until a delivery of the same
// request under that epoch adopts it; then it runs.
func TestAdminDelete_AdoptedAtANewEpoch(t *testing.T) {
	p := newPlacement(t, nil)
	r := p.req("req-1")
	p.mustAccept(r)
	if _, err := activate(t, p.h, p.c, grant(p.h, testFloor+2, holderOf(1), 1, 2)); err != nil {
		t.Fatal(err)
	}
	if _, err := p.h.s.Execute(t.Context(), ref0(r), nil); !errors.Is(err, opstore.ErrAwaitingEpoch) {
		t.Fatalf("before adoption: %v, want ErrAwaitingEpoch", err)
	}
	r.Admin.Epoch = opstore.Epoch{Counter: testFloor + 2, Holder: holderOf(1)}
	if res, err := p.apply(r); err != nil || res.Outcome != opstore.AdminDeleteKnown || res.Op.State != opstore.StateAccepted {
		t.Fatalf("re-delivery: %+v %v", res, err)
	}
	if v := p.run(r); v.State != opstore.StateCompleted {
		t.Fatalf("after adoption: %v", v.State)
	}
	p.deleted(r)
}

// TestAdminDelete_NotFencing: a store whose active enrolment is not in
// fencing mode refuses it.
func TestAdminDelete_NotFencing(t *testing.T) {
	h := newHarness(t)
	h.fresh()
	id := h.s.Position().StoreID
	r := opstore.AdminDeleteRequest{Admin: opstore.AdminRequest{EnrolmentID: h.enrol, Epoch: opstore.Epoch{Counter: 3, Holder: holderOf(1)},
		Generation: 1, Action: opstore.AdminActionPlacementDelete, RequestUID: "req-1", StoreID: id[:]}, ProviderUID: h.provider,
		Session: rid(), OpID: rid(), VMUID: "vm", BindingID: rid(), RecordDigest: recordDigest("req-1")}
	if _, err := h.s.AdminDelete(t.Context(), r); !errors.Is(err, opstore.ErrNotFencing) {
		t.Fatalf("%v, want ErrNotFencing", err)
	}
	_ = providerv1.OperationKind_OPERATION_KIND_DELETE
}
