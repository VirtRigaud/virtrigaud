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
	"context"
	"encoding/hex"
	"errors"
	"strings"
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
)

// TestResidueTombstoned: the store proves a placement's residue
// collectable only when it holds the placement's VM tombstone (any of the
// VM's, for an item keyed by the VM UID alone) and no live record of the
// VM; a new placement of the same VM, admitted later, voids the proof.
func TestResidueTombstoned(t *testing.T) {
	h := newHarness(t)
	h.fresh()
	ctx := context.Background()
	gone := h.ownedCreate("uid-gone", "team-a", "gone")
	h.mustAccept(gone)
	h.run(gone)
	h.do(h.req("uid-gone", gone.BindingID, kDelete, 1))

	if err := h.s.ResidueTombstoned(ctx, "uid-gone", gone.BindingID); err != nil {
		t.Fatalf("the deleted placement: %v", err)
	}
	if err := h.s.ResidueTombstoned(ctx, "uid-gone", nil); err != nil {
		t.Fatalf("an item keyed by the deleted VM's UID: %v", err)
	}
	// No tombstone: another binding of the VM, a VM never deleted, a VM
	// never seen.
	if err := h.s.ResidueTombstoned(ctx, "uid-gone", rid()); !errors.Is(err, opstore.ErrResidueNotTombstoned) {
		t.Errorf("another binding: %v, want ErrResidueNotTombstoned", err)
	}
	live := h.ownedCreate("uid-live", "team-a", "live")
	h.mustAccept(live)
	h.run(live)
	if err := h.s.ResidueTombstoned(ctx, "uid-live", live.BindingID); !errors.Is(err, opstore.ErrResidueNotTombstoned) {
		t.Errorf("a live VM: %v, want ErrResidueNotTombstoned", err)
	}
	if err := h.s.ResidueTombstoned(ctx, "uid-never", nil); !errors.Is(err, opstore.ErrResidueNotTombstoned) {
		t.Errorf("a VM never seen: %v, want ErrResidueNotTombstoned", err)
	}
	if err := h.s.ResidueTombstoned(ctx, "uid-gone", []byte{1}); err == nil {
		t.Error("a malformed binding was proven")
	}

	// A new placement of the same VM: its record is live, so nothing of
	// the old placement is proven any more.
	again := h.req("uid-gone", rid(), kCreate, 3)
	h.mustAccept(again)
	for _, b := range [][]byte{gone.BindingID, nil} {
		if err := h.s.ResidueTombstoned(ctx, "uid-gone", b); !errors.Is(err, opstore.ErrResidueLiveRecord) {
			t.Errorf("binding %x with a live record of a new placement: %v, want ErrResidueLiveRecord", b, err)
		}
	}
}

// TestResidueTombstoned_StoreNotReady: no proof from a store that would not
// admit operations: before its recovery, or quarantined.
func TestResidueTombstoned_StoreNotReady(t *testing.T) {
	h := newHarness(t)
	h.fresh()
	ctx := context.Background()
	gone := h.ownedCreate("uid-gone", "team-a", "gone")
	h.mustAccept(gone)
	h.run(gone)
	h.do(h.req("uid-gone", gone.BindingID, kDelete, 1))
	_ = h.s.Close()
	s := h.open()
	if err := s.EstablishContinuity(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.ResidueTombstoned(ctx, "uid-gone", gone.BindingID); !errors.Is(err, opstore.ErrNotReady) {
		t.Fatalf("before recovery: %v, want ErrNotReady", err)
	}
	if err := s.ResidueReady(); !errors.Is(err, opstore.ErrNotReady) {
		t.Fatalf("ResidueReady before recovery: %v", err)
	}
	if _, err := s.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.ResidueTombstoned(ctx, "uid-gone", gone.BindingID); err != nil {
		t.Fatalf("after recovery: %v", err)
	}
	s.Journal().Quarantine(journal.LostLedgerAhead, "test")
	if err := s.ResidueTombstoned(ctx, "uid-gone", gone.BindingID); !errors.Is(err, opstore.ErrStoreQuarantined) {
		t.Fatalf("quarantined: %v, want ErrStoreQuarantined", err)
	}
}

// TestRecordResidueCollected: a removal is audited, stored and emitted,
// with its kind, VM and binding, by the residue actor.
func TestRecordResidueCollected(t *testing.T) {
	h := newHarness(t)
	h.fresh()
	b := rid()
	if err := h.s.RecordResidueCollected(context.Background(), "uid-gone", b, "RESIDUE_KIND_TAP", 2); err != nil {
		t.Fatal(err)
	}
	h.auditMu.Lock()
	defer h.auditMu.Unlock()
	for _, ev := range h.audit {
		if ev.Event == opstore.EventResidueCollected {
			if ev.VMUID != "uid-gone" || ev.Actor != opstore.ResidueActor || ev.Seq == 0 ||
				!strings.Contains(ev.Reason, "RESIDUE_KIND_TAP removed=2 binding="+hex.EncodeToString(b)) {
				t.Errorf("event = %+v", ev)
			}
			return
		}
	}
	t.Fatalf("no %s event in %+v", opstore.EventResidueCollected, h.audit)
}

// TestResidueTombstoned_AnyRecordRefused: a VM record whose own placement
// is tombstoned is a state the store never writes; the proof refuses it
// like any record (fail closed).
func TestResidueTombstoned_AnyRecordRefused(t *testing.T) {
	h := newHarness(t)
	h.fresh()
	ctx := context.Background()
	gone := h.ownedCreate("uid-gone", "team-a", "gone")
	h.mustAccept(gone)
	h.run(gone)
	h.do(h.req("uid-gone", gone.BindingID, kDelete, 1))
	if err := h.s.PutVMRecordForTest(ctx, "uid-gone", gone.BindingID); err != nil {
		t.Fatal(err)
	}
	for _, b := range [][]byte{gone.BindingID, nil} {
		if err := h.s.ResidueTombstoned(ctx, "uid-gone", b); !errors.Is(err, opstore.ErrResidueLiveRecord) {
			t.Errorf("binding %x, a record of the tombstoned placement: %v, want ErrResidueLiveRecord", b, err)
		}
		if err := h.s.ResidueCollectIntent(ctx, "uid-gone", b, "RESIDUE_KIND_TAP"); !errors.Is(err, opstore.ErrResidueLiveRecord) {
			t.Errorf("intent, binding %x: %v, want ErrResidueLiveRecord", b, err)
		}
	}
}

// intents are the residue collection intent events h's store emitted.
func (h *harness) intents() []opstore.AuditEvent {
	h.auditMu.Lock()
	defer h.auditMu.Unlock()
	var out []opstore.AuditEvent
	for _, ev := range h.audit {
		if ev.Event == opstore.EventResidueCollectIntent {
			out = append(out, ev)
		}
	}
	return out
}

// TestResidueCollectIntent: the proof and its intent record commit
// together: the intent names the kind, the VM, the binding and the VM
// tombstone's Delete (op_id, enrolment, terminal position); a proof that
// fails, and a write that fails, record nothing and answer an error.
func TestResidueCollectIntent(t *testing.T) {
	h := newHarness(t)
	h.fresh()
	ctx := context.Background()
	gone := h.ownedCreate("uid-gone", "team-a", "gone")
	h.mustAccept(gone)
	h.run(gone)
	del := h.req("uid-gone", gone.BindingID, kDelete, 1)
	h.do(del)

	if err := h.s.ResidueCollectIntent(ctx, "uid-gone", nil, "RESIDUE_KIND_VM_LEAF"); err != nil {
		t.Fatal(err)
	}
	evs := h.intents()
	if len(evs) != 1 {
		t.Fatalf("intents = %+v, want one", evs)
	}
	ev := evs[0]
	if ev.VMUID != "uid-gone" || ev.Actor != opstore.ResidueActor || ev.Seq == 0 || !bytes.Equal(ev.Ref.OpID, del.OpID) ||
		!bytes.Equal(ev.Ref.EnrolmentID, del.EnrolmentID) ||
		!strings.HasPrefix(ev.Reason, "RESIDUE_KIND_VM_LEAF binding="+hex.EncodeToString(gone.BindingID)+" delete_op="+
			hex.EncodeToString(del.OpID)+" terminal_seq=") || strings.HasSuffix(ev.Reason, "terminal_seq=0") {
		t.Errorf("intent = %+v", ev)
	}

	// No proof: nothing recorded.
	if err := h.s.ResidueCollectIntent(ctx, "uid-gone", rid(), "RESIDUE_KIND_TAP"); !errors.Is(err, opstore.ErrResidueNotTombstoned) {
		t.Errorf("another binding: %v", err)
	}
	// The write fails (its context ended): an error, nothing recorded.
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if err := h.s.ResidueCollectIntent(cctx, "uid-gone", gone.BindingID, "RESIDUE_KIND_TAP"); err == nil {
		t.Error("an intent whose write failed answered nil")
	}
	if n := len(h.intents()); n != 1 {
		t.Errorf("intents = %d, want still 1", n)
	}
}
