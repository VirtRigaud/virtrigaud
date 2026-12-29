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
	"time"

	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal/journaltest"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
)

// TestDamagedPagesAtOpen: a store whose pages are damaged says nothing of an
// operation or a VM that it reads from a bucket that is not whole, found or
// not. It still answers about the host while the buckets that answer needs
// are whole, and says nothing at all when one of them is not.
func TestDamagedPagesAtOpen(t *testing.T) {
	if !journaltest.InChild(t, 3*time.Minute) {
		return
	}
	zero := func(t *testing.T, path, bucket string) { t.Helper(); journaltest.ZeroLeafPage(t, path, bucket) }
	loop := func(t *testing.T, path, bucket string) { t.Helper(); journaltest.SelfReference(t, path, bucket) }
	for _, tc := range []struct {
		name, bucket string
		damage       func(t *testing.T, path, bucket string)
		op, vm, host bool // what is still answered
	}{
		{"a missing page of the operations", "ops", zero, false, true, true},
		{"a loop in the operations", "ops", loop, false, true, true},
		{"a missing page of the VMs", "vms", zero, true, false, true},
		{"a loop in the VMs", "vms", loop, true, false, true},
		{"a loop in the root", "", loop, false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.fresh()
			var last opstore.Request
			for i := range 60 {
				last = h.req(fmt.Sprintf("vm-%02d", i), rid(), kCreate, 1)
				h.do(last)
			}
			_ = h.s.Close()
			tc.damage(t, filepath.Join(h.dir, journal.StoreFile), tc.bucket)
			h.s = h.open()
			if st, why := h.s.Journal().State(); st != journal.StateLost || why != journal.LostJournalCorrupt {
				t.Fatalf("state %v (%s)", st, why)
			}
			want := func(what string, err error, served bool) {
				t.Helper()
				if served && err != nil {
					t.Errorf("%s: %v", what, err)
				}
				if !served && !errors.Is(err, journal.ErrCorruptRecord) && !errors.Is(err, journal.ErrLost) {
					t.Errorf("%s: %v, want no answer", what, err)
				}
			}
			for what, r := range map[string]opstore.OpRef{"held": ref(last), "unknown": {EnrolmentID: h.enrol, OpID: rid()}} {
				_, _, err := h.s.Lookup(t.Context(), r)
				want("Lookup of the "+what+" operation", err, tc.op)
				_, err = h.s.AnswerOp(t.Context(), r, 0)
				want("AnswerOp of the "+what+" operation", err, tc.op)
			}
			_, err := h.s.AnswerVM(t.Context(), last.VMUID, last.BindingID, 0)
			want("AnswerVM", err, tc.vm)
			_, err = h.s.AnswerHostView(t.Context(), 1)
			want("AnswerHostView", err, tc.host)
		})
	}
}

// TestStaleTreeAtOpen: a store file that names a whole but older tree, for the
// operations or for everything, does not answer "no such operation", nor for
// an earlier position of the host.
func TestStaleTreeAtOpen(t *testing.T) {
	if !journaltest.InChild(t, 2*time.Minute) {
		return
	}
	for _, bucket := range []string{"ops", ""} {
		t.Run("bucket "+bucket, func(t *testing.T) {
			h := newHarness(t)
			h.fresh()
			for i := range 60 {
				h.do(h.req(fmt.Sprintf("vm-%02d", i), rid(), kCreate, 1))
			}
			_ = h.s.Close()
			path := filepath.Join(h.dir, journal.StoreFile)
			old := journaltest.RootPage(t, path, bucket)
			h.s = h.open()
			if err := errors.Join(h.s.EstablishContinuity(t.Context()), func() error { _, err := h.s.Recover(t.Context()); return err }()); err != nil {
				t.Fatal(err)
			}
			last := h.req("vm-new", rid(), kCreate, 1)
			h.mustAccept(last)
			_ = h.s.Close()
			journaltest.StaleRoot(t, path, bucket, old)
			h.s = h.open()
			if v, err := h.s.AnswerOp(t.Context(), ref(last), 0); err == nil {
				t.Errorf("AnswerOp of an accepted operation: %+v", v)
			}
			if v, err := h.s.AnswerHostView(t.Context(), 0); (err == nil) != (bucket != "") {
				t.Errorf("AnswerHostView: %+v, %v", v.Position, err)
			}
		})
	}
}
