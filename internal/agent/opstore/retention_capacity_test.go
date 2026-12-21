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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal/journaltest"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// Bounds of the capacity test: a store threshold small enough that churn
// fills it in a few thousand lifecycles, an audit window that the trims
// keep bounded, and discard and freeze chunks small enough that the
// maintenance takes many transactions.
const (
	capacityLimit     = 3 << 20
	capacityAudit     = 1000
	capacityChunk     = 256
	capacityMaxCycles = 20000
	compactEveryCycle = 40
)

// evidenceKeys returns the number of op_id tombstones, attempt marks and VM
// tombstones the store holds: the evidence compaction must never drop.
func evidenceKeys(h *harness) map[string]int {
	st := h.s.Journal().BucketStats()
	return map[string]int{"tombstones": st["tombstones"].Keys, "attempts": st["attempts"].Keys,
		"vm_tombstones": st["vm_tombstones"].Keys}
}

// The live size admission compares with the threshold counts bbolt pages, and
// any commit can move it by a page either way as pages split, merge or are
// freed, whatever records it writes. The store is "full" by a page or two
// when the churn stops, so the test asserts Full() only where nothing has
// been committed since admission refused for it, and asserts what must be
// kept (records) everywhere else.

// totalRuns is the number of successful executor runs of every step of every
// operation so far: what the "world" saw happen.
func totalRuns(h *harness) int {
	h.exec.mu.Lock()
	defer h.exec.mu.Unlock()
	n := 0
	for _, c := range h.exec.runs {
		n += c
	}
	return n
}

// compactAll runs one compaction and one audit trim, as the agent's
// compaction loop does.
func compactAll(t *testing.T, h *harness) {
	t.Helper()
	_, err := h.s.Compact(context.Background(), 0)
	require.NoError(t, err)
	_, err = h.s.TrimAudit(context.Background(), 0)
	require.NoError(t, err)
}

// steadyVM is a VM created and powered on before the churn that is never
// deleted: it must come through store pressure, refusal and the re-key
// untouched.
type steadyVM struct {
	vm      string
	binding []byte
	ops     []opstore.Request
}

// TestRetention_PressureRefusalRekeyRecovery drives soak-mix churn through
// the real store against a reduced threshold until admission refuses new
// operations (STORE_FULL), then recovers the store with the re-key
// maintenance procedure, crashing it at each of its steps. It checks:
//
//   - growth per lifecycle is bounded by what the store must keep (op_id
//     tombstones, attempt marks, VM tombstones), with the audit window and
//     the chain bounded;
//   - at the threshold every new operation is refused, a Delete included,
//     definitely not performed, while re-deliveries of finished operations
//     are still answered from their tombstones, nothing runs on the host,
//     and compaction cannot bring the store below the threshold (it never
//     drops that evidence);
//   - Reenrol and ConfirmFreeze run at the threshold, a crash at each of
//     their steps resumes idempotently, and once the predecessor's records
//     are discarded the store is well below the threshold and accepts new
//     operations, on the steady VMs too;
//   - after the discard the predecessor's op_ids and grants are refused
//     UNKNOWN_TO_AGENT (never definitely not performed, never run again),
//     a Create of a deleted placement is still refused (its VM tombstone is
//     kept), and the chain verifies.
func TestRetention_PressureRefusalRekeyRecovery(t *testing.T) {
	if testing.Short() {
		t.Skip("thousands of lifecycles")
	}
	ctx := context.Background()
	h := newHarness(t)
	h.provider = uid()
	h.opts = func(o *opstore.Options) {
		o.MaxStoreBytes = capacityLimit
		o.AuditRetainEvents = capacityAudit
		o.DiscardChunk = capacityChunk
		o.FreezeChunk = 16
	}
	h.fresh()

	var steady []steadyVM
	for i := 0; i < 3; i++ {
		s := steadyVM{vm: uid(), binding: rid()}
		for _, k := range []providerv1.OperationKind{kCreate, kPowerOn} {
			r := h.req(s.vm, s.binding, k, 1)
			h.do(r)
			s.ops = append(s.ops, r)
		}
		steady = append(steady, s)
	}
	// An operation of the predecessor still open when the store fills: a
	// PowerOn accepted and never run (no step intent). The re-enrolment
	// freeze retires it on the full store; an open operation with a step
	// intent becomes OutcomeUnknown instead and keeps its VM
	// (TestReenrol_FreezeRetiresOrHolds).
	held := steadyVM{vm: uid(), binding: rid()}
	heldCreate := h.req(held.vm, held.binding, kCreate, 1)
	h.do(heldCreate)
	held.ops = []opstore.Request{heldCreate}
	openOp := h.req(held.vm, held.binding, kPowerOn, 1)
	h.mustAccept(openOp)

	// Churn until the store refuses: one lifecycle after another, compacted
	// and trimmed every compactEveryCycle lifecycles. A refused operation
	// gets one compaction and one retry; refused again, the store is full.
	type lifecycle struct{ ops []opstore.Request }
	var done []lifecycle
	var stranded *steadyVM // a VM whose lifecycle the refusal cut short
	live0 := h.s.Journal().LiveSize()
	var refusedAt int
	ops := 0
churn:
	for i := 0; i < capacityMaxCycles; i++ {
		vm, b := uid(), rid()
		var lc lifecycle
		for _, k := range churnKinds[i%len(churnKinds)] {
			r := h.req(vm, b, k, 1)
			d := h.admit(r)
			if d.IsRefusal(opstore.RefusalStoreFull) {
				compactAll(t, h)
				d = h.admit(r)
			}
			if d.IsRefusal(opstore.RefusalStoreFull) {
				assert.True(t, d.Refusal.DefiniteNotPerformed(), "STORE_FULL is a definite not-performed refusal")
				refusedAt = i
				if len(lc.ops) > 0 {
					stranded = &steadyVM{vm: vm, binding: b, ops: lc.ops}
				}
				break churn
			}
			require.Equal(t, opstore.OutcomeAccepted, d.Outcome, "lifecycle %d %v: %+v", i, k, d)
			v := h.run(r)
			require.Equal(t, opstore.StateCompleted, v.State)
			lc.ops = append(lc.ops, r)
			ops++
		}
		done = append(done, lc)
		if i%compactEveryCycle == compactEveryCycle-1 {
			compactAll(t, h)
		}
	}
	require.NotZero(t, refusedAt, "the store never reached its threshold in %d lifecycles", capacityMaxCycles)
	// Admission refused right after a compaction and a trim, and nothing has
	// been committed since: the store is above its threshold now.
	full := h.s.Journal().LiveSize()
	perLifecycle := float64(full-live0) / float64(len(done))
	t.Logf("store full after %d lifecycles (%d operations): live size %d B of a %d B threshold, %.0f B per lifecycle kept",
		len(done), ops, full, capacityLimit, perLifecycle)
	require.True(t, h.s.Capacity().Full(), "admission refused STORE_FULL for a store below its threshold")
	stats := h.s.Journal().BucketStats()
	assert.LessOrEqual(t, stats["audit"].Keys, capacityAudit, "the audit window is bounded")
	assert.LessOrEqual(t, stats["journal.chain"].Keys, 2*int(journal.DefaultCheckpointEvery)+1, "the chain is bounded")
	// What is kept per lifecycle is the evidence (about 2 KB of the soak
	// mix's three operations, see TestRetentionMeasure) and, at this small
	// scale, the bounded audit window and chain spread over the lifecycles.
	assert.Less(t, perLifecycle, 3000.0, "growth per lifecycle beyond the evidence the store keeps")

	// At the threshold: nothing new is accepted, on any VM, Delete
	// included, and nothing runs on the host.
	runs := totalRuns(h)
	for _, s := range steady {
		for _, k := range []providerv1.OperationKind{kPowerOff, kDelete, kReconfig} {
			d := h.admit(h.req(s.vm, s.binding, k, 1))
			assert.True(t, d.IsRefusal(opstore.RefusalStoreFull), "%v of a steady VM at the threshold: %+v", k, d)
		}
	}
	wantRefusal(t, h.admit(h.req(uid(), rid(), kCreate, 1)), opstore.RefusalStoreFull)
	// Re-deliveries of finished operations are answered from their
	// tombstones, never refused as not performed and never run again.
	for _, lc := range []lifecycle{done[0], done[len(done)/2], done[len(done)-1]} {
		for _, r := range lc.ops {
			d := h.admit(r)
			require.Equal(t, opstore.OutcomeKnown, d.Outcome, "re-delivery at the threshold: %+v", d)
			assert.Equal(t, opstore.StateCompleted, d.Op.State)
			assert.True(t, d.Op.Tombstoned, "answered from the tombstone after compaction")
			conflict := r
			conflict.IntentDigest = append([]byte(nil), r.IntentDigest...)
			conflict.IntentDigest[0] ^= 1
			wantRefusal(t, h.admit(conflict), opstore.RefusalOpIDConflict)
		}
	}
	assert.Equal(t, runs, totalRuns(h), "nothing ran while the store was full")
	// Compaction never drops the evidence that fills the store.
	evidence := evidenceKeys(h)
	compactAll(t, h)
	assert.Equal(t, evidence, evidenceKeys(h), "compaction dropped op_id tombstones, attempt marks or VM tombstones")

	// Maintenance, at the threshold: re-key. Reenrol crashes between the
	// freeze and the activation, and is called again after the restart.
	prev := h.enrol
	prevBefore, _, _ := rawRecords(t, h, prev)
	next := opstore.Enrolment{HostID: "host-1", ID: rid(), ProviderUID: h.provider, StartEpoch: h.start + 1}
	h.crash = &journaltest.Crasher{Point: opstore.PointMidReenrolment, N: 1}
	require.ErrorIs(t, h.s.Reenrol(ctx, next), journal.ErrCrashed)
	h.crash = nil
	h.restart()
	// The predecessor is frozen and no enrolment is active: the host refuses
	// every new operation until the re-enrolment is finished.
	d0 := h.admit(h.req(uid(), rid(), kCreate, 1))
	require.Equal(t, opstore.OutcomeRefused, d0.Outcome, "a new operation between the freeze and the activation: %+v", d0)
	assert.Equal(t, runs, totalRuns(h), "nothing ran after the interrupted re-enrolment")
	require.NoError(t, h.s.Reenrol(ctx, next), "re-enrolment of a full store")
	h.enrol, h.start = next.ID, next.StartEpoch
	// The predecessor's records are kept until the freeze is confirmed: the
	// freeze removes none of them (it adds the retired operation's
	// tombstone). Its op_ids are still answered from them.
	prevAfter, _, _ := rawRecords(t, h, prev)
	assert.GreaterOrEqual(t, prevAfter, prevBefore, "the re-enrolment removed records of the predecessor before its freeze was confirmed")
	for _, lc := range []lifecycle{done[0], done[len(done)/2], done[len(done)-1]} {
		for _, r := range lc.ops {
			d := h.admit(r)
			require.Equal(t, opstore.OutcomeKnown, d.Outcome, "a frozen predecessor's op_id: %+v", d)
			assert.True(t, d.Op.Tombstoned, "answered from its tombstone")
		}
	}
	v, ok := h.lookup(openOp)
	require.True(t, ok)
	assert.Equal(t, opstore.StateRetired, v.State, "the open operation is retired by the freeze on the full store")
	assert.Equal(t, opstore.ReasonProviderChanged, v.Reason)
	assert.True(t, h.tombstoned(openOp))
	assert.Zero(t, h.exec.effects(openOp.OpID, "power"), "the frozen operation never ran")

	// ConfirmFreeze crashes after its first transaction (before the
	// witnesses go), the compaction that finishes the discard crashes
	// between two chunks, and the next one finishes it.
	h.crash = &journaltest.Crasher{Point: journal.PointAfterStoreCommit, N: 1}
	require.ErrorIs(t, h.s.ConfirmFreeze(ctx, prev), journal.ErrCrashed)
	h.crash = nil
	h.restart()
	require.False(t, h.s.Lost(), "a crash in the discard does not quarantine the store")
	require.True(t, h.s.Discarding(), "the discard is pending after the restart")
	require.NoError(t, h.s.ConfirmFreeze(ctx, prev), "a repeated confirmation is idempotent")
	h.crash = &journaltest.Crasher{Point: opstore.PointMidDiscard, N: 3}
	_, err := h.s.Compact(ctx, 0)
	require.ErrorIs(t, err, journal.ErrCrashed)
	h.crash = nil
	h.restart()
	require.True(t, h.s.Discarding())
	compactAll(t, h)
	require.False(t, h.s.Discarding(), "the discard is finished")
	after := h.s.Journal().LiveSize()
	t.Logf("after the re-key and the discard: live size %d B (%.0f%% of the threshold)", after, 100*float64(after)/capacityLimit)
	// What stays is the VM tombstones (kept across re-keys), the audit
	// window and the chain.
	assert.Less(t, after, int64(capacityLimit)/2, "the discard frees the predecessor's evidence")
	assert.Less(t, after, full/3, "the discard frees the predecessor's evidence")
	assert.False(t, h.s.Capacity().Full())

	// The predecessor is gone: its op_ids and grants are refused
	// UNKNOWN_TO_AGENT, never definitely and never run again, and its
	// witnesses are removed.
	runs = totalRuns(h)
	for _, lc := range []lifecycle{done[0], done[len(done)/2], done[len(done)-1]} {
		wantDiscarded(t, h, lc.ops)
		for _, r := range lc.ops {
			ok, err := h.mem.Exists(witnessPathFor(h, r, 1))
			require.NoError(t, err)
			assert.False(t, ok, "a discarded enrolment's witness is left")
		}
	}
	assert.Equal(t, runs, totalRuns(h), "a replay after the discard ran something")
	// A deleted placement stays deleted across the re-key: a new grant to
	// create it again is refused.
	deleted := done[0].ops[0]
	recreate := h.req(deleted.VMUID, deleted.BindingID, kCreate, 2)
	wantRefusal(t, h.admit(recreate), opstore.RefusalVMBindingStale)
	if _, ok, err := h.s.VMDeleted(ctx, deleted.VMUID, deleted.BindingID); err != nil || !ok {
		t.Fatalf("VM tombstone after the re-key: %v %v", ok, err)
	}

	// The VMs that ran through all this are untouched, and accept new
	// operations of the new enrolment: the steady ones and the one whose
	// lifecycle the refusal cut short.
	if stranded != nil {
		steady = append(steady, *stranded)
	}
	steady = append(steady, held)
	wantDiscarded(t, h, []opstore.Request{openOp})
	assert.Zero(t, h.exec.effects(openOp.OpID, "power"), "the discarded open operation ran")
	for _, s := range steady {
		for _, r := range s.ops {
			for step, n := range h.exec.onceEffects(r.OpID, r.Kind) {
				assert.Equal(t, 1, n, "%v step %s ran %d times", r.Kind, step, n)
			}
		}
		h.do(h.req(s.vm, s.binding, kPowerOff, 1))
		h.do(h.req(s.vm, s.binding, kDelete, 1))
	}
	// And new churn is accepted again.
	for i := 0; i < 50; i++ {
		churn(h, i)
	}
	h.verifyChain()
	require.NoError(t, h.s.Journal().Scrub(ctx))
}
