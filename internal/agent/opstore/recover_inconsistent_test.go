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
	"context"
	"errors"
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal/journaltest"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
)

// A probe error on one step does not hide a witness without its intent on a
// later step: the store is quarantined, not returned as runnable.
func TestRecover_ProbeErrorDoesNotHideInconsistentWitness(t *testing.T) {
	h := newHarness(t)
	h.fresh()
	b := rid()
	h.do(h.req("vm", b, kCreate, 1))
	r := h.req("vm", b, kDelete, 1)
	h.mustAccept(r)
	// Crash after the first step's effect: its intent is durable and it is
	// not done, so recovery probes its goal.
	h.crash = &journaltest.Crasher{Point: opstore.PointAfterEffect, N: 1}
	_, _ = h.s.Execute(context.Background(), ref(r), nil)
	// The second step has no intent: give it a stray witness.
	h.mem.Put(witnessPathFor(h, r, 1), nil)
	h.exec.probe = errors.New("VM scope not verified")
	_ = h.s.Close()
	h.mem.Crash()
	h.crash = nil
	s := h.open()
	if err := s.EstablishContinuity(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Recover(context.Background()); !errors.Is(err, journal.ErrLost) {
		t.Fatalf("recover: %v, want the store lost", err)
	}
	if st, reason := s.Journal().State(); st != journal.StateLost || reason != journal.LostInconsistentStore {
		t.Fatalf("state %v{%s}", st, reason)
	}
}
