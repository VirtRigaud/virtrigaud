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
	"fmt"
	"path/filepath"
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal/journaltest"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
)

// loseStore makes the store's next commit fail after its database part, at
// the anchor append.
func (h *harness) loseStore() {
	h.t.Helper()
	h.mem.Fail(journaltest.OpWrite, journaltest.HasSuffix(journal.AnchorFile), 0)
	if d, err := h.s.Admit(h.t.Context(), h.req("vm-lost", rid(), kCreate, 1)); err == nil {
		h.t.Fatalf("the commit did not fail: %+v", d)
	}
	if st, r := h.s.Journal().State(); st != journal.StateLost || r != journal.LostIOError {
		h.t.Fatalf("state %v (%s)", st, r)
	}
}

// TestAnswerHostView_Lost: while the store can be read the view is read from
// it; once a failed write closed it, the view is the one of its last
// acknowledged commit, with the reason it was lost, and nothing about the
// operation whose admission failed. Every other read still fails.
func TestAnswerHostView_Lost(t *testing.T) {
	h := newHarness(t)
	h.fresh()
	h.do(h.req("vm-1", rid(), kCreate, 1))
	want, err := h.s.AnswerHostView(t.Context(), 1)
	if err != nil || want.Lost != "" || len(want.ContinuityHead) != 32 {
		t.Fatalf("a healthy store: %+v, %v", want, err)
	}
	h.loseStore()
	got, err := h.s.AnswerHostView(t.Context(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if got.Lost != journal.LostIOError {
		t.Fatalf("lost = %q", got.Lost)
	}
	if got.Position != want.Position || got.CheckpointSeq != want.CheckpointSeq || got.CheckpointHead != want.CheckpointHead ||
		string(got.ContinuityHead) != string(want.ContinuityHead) || string(got.Enrolment.ID) != string(want.Enrolment.ID) ||
		got.LastStartEpoch != want.LastStartEpoch || string(got.OriginEnrolmentID) != string(want.OriginEnrolmentID) ||
		got.EnrolmentActivations != want.EnrolmentActivations {
		t.Fatalf("view after the loss %+v, before %+v", got, want)
	}
	if v, err := h.s.AnswerHostView(t.Context(), 0); err != nil || v.ContinuityHead != nil {
		t.Fatalf("a head nobody asked for: %x, %v", v.ContinuityHead, err)
	}
	if _, err := h.s.HostView(t.Context(), 0); !errors.Is(err, journal.ErrLost) {
		t.Errorf("HostView after the loss: %v", err)
	}
	if _, err := h.s.AnswerOp(t.Context(), opstore.OpRef{EnrolmentID: h.enrol, OpID: rid()}, 0); !errors.Is(err, journal.ErrLost) {
		t.Errorf("AnswerOp after the loss: %v", err)
	}
	if _, err := h.s.AnswerVM(t.Context(), "vm-1", nil, 0); !errors.Is(err, journal.ErrLost) {
		t.Errorf("AnswerVM after the loss: %v", err)
	}
}

// TestAnswerHostView_LostHeadUnknown: a lost store that does not remember the
// head asked for gives no view. Without the head, the answer would say that
// the store holds none, which the manager may read as a fork.
func TestAnswerHostView_LostHeadUnknown(t *testing.T) {
	h := newHarness(t)
	// Frequent checkpoints prune the chain, so that a new open finds only the
	// newest heads.
	h.opts = func(o *opstore.Options) { o.Journal.CheckpointEvery = 4 }
	h.fresh()
	for _, vm := range []string{"vm-1", "vm-2", "vm-3", "vm-4"} {
		h.do(h.req(vm, rid(), kCreate, 1))
	}
	h.restart()
	h.loseStore()
	v, err := h.s.AnswerHostView(t.Context(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.s.AnswerHostView(t.Context(), v.Position.Seq); err != nil {
		t.Errorf("the head at the last position: %v", err)
	}
	if v, err := h.s.AnswerHostView(t.Context(), 1); !errors.Is(err, opstore.ErrHeadNotRemembered) {
		t.Errorf("an unknown head: %+v, %v", v, err)
	}
}

// TestAnswerHostView_LostAtOpen: a store that open finds lost remembers
// nothing; its view is read from the store, as it always was.
func TestAnswerHostView_LostAtOpen(t *testing.T) {
	h := newHarness(t)
	h.fresh()
	h.loseStore()
	lost, err := h.s.AnswerHostView(t.Context(), 0)
	if err != nil {
		t.Fatal(err)
	}
	_ = h.s.Close()
	h.s = h.open()
	v, err := h.s.AnswerHostView(t.Context(), lost.Position.Seq)
	if err != nil || v.Lost != "" {
		t.Fatalf("%+v, %v", v, err)
	}
	if v.Position.Seq < lost.Position.Seq || string(v.ContinuityHead) != string(lost.Position.Head[:]) {
		t.Fatalf("reopened at %+v, answered before %+v", v.Position, lost.Position)
	}
}

// TestAnswerHostView_DamagedAtOpen: a store with one damaged page is
// quarantined at open and still answers about the host.
func TestAnswerHostView_DamagedAtOpen(t *testing.T) {
	h := newHarness(t)
	h.fresh()
	for i := 0; i < 40; i++ {
		h.do(h.req(fmt.Sprintf("vm-%02d", i), rid(), kCreate, 1))
	}
	want, err := h.s.HostView(t.Context(), 0)
	if err != nil {
		t.Fatal(err)
	}
	_ = h.s.Close()
	journaltest.ZeroLeafPage(t, filepath.Join(h.dir, journal.StoreFile), "vms")
	h.s = h.open()
	if st, r := h.s.Journal().State(); st != journal.StateLost || r != journal.LostJournalCorrupt {
		t.Fatalf("state %v (%s)", st, r)
	}
	for name, read := range map[string]func() (opstore.HostView, error){
		"HostView":       func() (opstore.HostView, error) { return h.s.HostView(t.Context(), 1) },
		"AnswerHostView": func() (opstore.HostView, error) { return h.s.AnswerHostView(t.Context(), 1) },
	} {
		v, err := read()
		if err != nil || v.Position != want.Position || v.Lost != "" || len(v.ContinuityHead) != 32 {
			t.Errorf("%s of a store damaged on one page: %+v, %v", name, v, err)
		}
	}
}
