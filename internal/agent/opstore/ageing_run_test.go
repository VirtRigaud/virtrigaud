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
	"fmt"
	"sort"
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal/journaltest"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// The days, the re-keys and the end of an ageing run (see ageing_test.go).

const (
	ageingFencingFloor = 100
	// the re-key styles, in the order a run takes them
	styleOnce    = "once"    // confirmed at once
	styleLate    = "late"    // confirmed a day or two later
	styleTwice   = "twice"   // confirmed, then confirmed again
	styleOverlap = "overlap" // confirmed after the next re-key
)

var ageingStyles = []string{styleOnce, styleLate, styleTwice, styleOverlap}

// start enrols the store.
func (a *ageing) start() {
	h := a.h
	a.boot()
	e := opstore.Enrolment{HostID: ageingHost, ID: h.enrol, ProviderUID: h.provider, InstallID: rid(), StartEpoch: h.start}
	if a.cfg.fenced {
		e.InstallID, e.FenceFloor = testInstall, ageingFencingFloor
		a.hw = ageingFencingFloor
	}
	if err := h.s.Enrol(context.Background(), e); err != nil {
		a.fatalf("enrol: %v", err)
	}
	a.cur = &ageEnrol{id: h.enrol, start: h.start, floor: e.FenceFloor}
	a.enrols = append(a.enrols, a.cur)
	if a.cfg.gate || a.cfg.fenced {
		a.attest()
	}
	if a.cfg.fenced {
		a.activate()
	}
}

// inNoMarkWindow reports whether the manager's ledger mark stays where it is
// today: a stretch of days at the end of a cycle.
func (a *ageing) inNoMarkWindow() bool {
	if a.long {
		return a.day%60 >= 50
	}
	return a.day%12 >= 9
}

// pendingAbove is the number of accepted operations whose acceptance is above
// the ledger mark the manager last gave.
func (a *ageing) pendingAbove() int {
	n := 0
	for _, o := range a.cur.ops {
		if o.state == ageAccepted && o.accSeq > a.ledger.Seq {
			n++
		}
	}
	return n
}

// runDay is one simulated day.
func (a *ageing) runDay() {
	was := a.noMark
	a.noMark = a.cfg.gate && a.inNoMarkWindow()
	if was && !a.noMark {
		a.markAt(a.h.s.Position()) // the manager catches up
		a.count("no-mark-window-ended")
	}
	if a.noMark {
		a.count("no-mark-day")
	}
	if a.day == a.nextRekey && a.rekeys == 1 {
		a.full, a.maxStore = true, 1
		a.restart()
		a.count("full-store")
	}
	a.startLives()
	a.advanceLives()
	a.maintain()
	if a.cfg.gate && (a.day%3 == 0 || a.full) {
		a.retireProbe()
	}
	for _, e := range a.enrols {
		if e.confirmDay != 0 && e.confirmDay <= a.day && !e.discarded {
			a.confirm(e, e.confirmDay%2 == 0)
		}
	}
	if a.day == a.nextRekey {
		a.rekey()
	}
	if a.day%5 == 0 {
		a.sample(40)
		a.checkFloor()
		if err := a.h.s.Journal().Scrub(context.Background()); err != nil {
			a.fatalf("scrub: %v", err)
		}
	}
	a.full, a.maxStore = false, 0
	a.restart()
}

// rekey replaces the active enrolment.
func (a *ageing) rekey() {
	ctx := context.Background()
	h := a.h
	style := ageingStyles[a.rekeys%len(ageingStyles)]
	prev := a.cur
	// Operations left open, so that the freeze takes more than one chunk.
	if !a.full {
		for i := 0; i < ageingParkedPerRekey; i++ {
			l := &ageLife{vm: uid(), binding: rid(), plan: ageingPlans[0]}
			a.lives = append(a.lives, l)
			if a.step(l, kCreate, scPark) {
				a.fatalf("a parked operation went on")
			}
		}
	}
	next := opstore.Enrolment{HostID: ageingHost, ID: rid(), ProviderUID: h.provider, InstallID: rid(), StartEpoch: prev.start + 1}
	if a.cfg.fenced {
		next.InstallID, next.FenceFloor = testInstall, prev.floor+10
	}
	crashed := false
	if a.rekeys%3 != 2 {
		h.crash = &journaltest.Crasher{Point: a.crashPlan([]journal.Point{opstore.PointMidFreeze, opstore.PointMidReenrolment}), N: 1}
	}
	a.cur = nil
	err := h.s.Reenrol(ctx, next)
	if a.crashed(err) {
		crashed = true
		a.restart()
		err = h.s.Reenrol(ctx, next)
	}
	h.crash = nil
	if err != nil {
		a.fatalf("re-enrol: %v", err)
	}
	// The freeze: an operation with no step intent is retired, the others
	// stay what they are.
	prev.frozen = true
	for _, o := range prev.ops {
		if o.state == ageAccepted {
			o.state, o.reason = ageRetired, opstore.ReasonProviderChanged
			a.fresh++
			if vm := a.vms[o.r.VMUID]; vm != nil && vm.held == o {
				vm.held = nil
				if !vm.present {
					delete(a.vms, o.r.VMUID)
				}
			}
		}
	}
	h.enrol, h.start = next.ID, next.StartEpoch
	a.cur = &ageEnrol{id: next.ID, start: next.StartEpoch, floor: next.FenceFloor}
	a.enrols = append(a.enrols, a.cur)
	if a.cfg.fenced {
		a.hw = next.FenceFloor
	}
	if crashed && (a.cfg.gate || a.cfg.fenced) {
		a.attest() // the restart lost the session
	}
	if a.cfg.fenced {
		if st, ok, err := h.s.Fencing(ctx); err != nil || !ok {
			a.fatalf("fencing state after the re-key: %v %v", ok, err)
		} else {
			a.checkFencing(st)
		}
		a.activate()
	}
	a.rekeys++
	a.nextRekey = a.day + a.gap()
	a.count("rekey")
	a.verify("after the freeze")
	switch style {
	case styleOnce:
		a.confirm(prev, true)
	case styleTwice:
		a.confirm(prev, false)
		a.again(prev)
	case styleLate:
		prev.confirmDay = a.day + 1 + a.rnd.IntN(2)
	case styleOverlap:
		prev.confirmDay = a.nextRekey + 1
	}
	a.count("rekey:" + style)
}

// confirm confirms the freeze of e and lets the discard run to its end. With
// midDiscard a crash is armed in the middle of the discard.
func (a *ageing) confirm(e *ageEnrol, midDiscard bool) {
	ctx := context.Background()
	h := a.h
	a.checkFloor()
	if midDiscard {
		h.crash = &journaltest.Crasher{Point: opstore.PointMidDiscard, N: 1}
	}
	err := h.s.ConfirmFreeze(ctx, e.id)
	if a.crashed(err) {
		a.restart()
	} else if err != nil {
		a.fatalf("confirm freeze: %v", err)
	}
	e.discarded = true
	a.retired++
	for _, o := range e.ops {
		if vm := a.vms[o.r.VMUID]; vm != nil && vm.held == o {
			delete(a.vms, o.r.VMUID) // the manager holds that operation now
		}
	}
	if h.s.Discarding() {
		a.count("discard:chunked")
		if midDiscard && h.crash != nil && !h.crash.Fired() {
			// The first transaction left records: crash while removing the rest.
			h.crash = &journaltest.Crasher{Point: opstore.PointMidDiscard, N: 1}
			_, err := h.s.Compact(ctx, ageingCompactBatch)
			if a.crashed(err) {
				a.restart()
			} else if err != nil {
				a.fatalf("compact: %v", err)
			}
		}
	}
	h.crash = nil
	a.drain()
	a.count("discard")
	a.verify("after the discard")
}

// again confirms e a second time: the store changes nothing.
func (a *ageing) again(e *ageEnrol) {
	s := a.h.s
	before := s.Position()
	err := s.ConfirmFreeze(context.Background(), e.id)
	if err != nil && !errors.Is(err, opstore.ErrEnrolment) {
		a.fatalf("a second confirmation: %v", err)
	}
	if s.Position() != before {
		a.fatalf("a second confirmation of a discarded enrolment wrote")
	}
	a.count("confirm:again")
}

// ---------------------------------------------------------------- the oracle's questions

// sample checks n operations at random.
func (a *ageing) sample(n int) {
	var all []*ageOp
	for _, e := range a.enrols {
		if !e.discarded {
			all = append(all, e.ops...)
		}
	}
	if len(all) == 0 {
		return
	}
	for i := 0; i < n; i++ {
		a.verifyOp(all[a.rnd.IntN(len(all))], false)
	}
}

// effectsWanted is what the executor's own records must say about op: how
// many times each step of its plan ran. The scenario fixes it, whatever the
// store says.
func effectsWanted(o *ageOp) map[string]int {
	want := map[string]int{}
	for i, st := range testPlans[o.r.Kind] {
		n := 0
		switch o.state {
		case ageCompleted:
			n = 1
		case ageFailedDirty, ageUnknown: // the first step ran, the once step did not
			n = 1 - i
		}
		want[st.Name] = max(n, 0)
	}
	return want
}

// witnessStep is the index of the once step of a kind's plan, or -1.
func witnessStep(kind providerv1.OperationKind) int {
	for i, st := range testPlans[kind] {
		if st.Once {
			return i
		}
	}
	return -1
}

// verifyOp asks the store about one operation and compares it with the
// oracle.
func (a *ageing) verifyOp(o *ageOp, flip bool) {
	h := a.h
	r := o.r
	a.dress(&r)
	d := a.admit(r)
	if o.enrol.discarded {
		if !d.IsRefusal(opstore.RefusalUnknownToAgent) || d.Refusal.DefiniteNotPerformed() {
			a.fatalf("discarded op %x (%v): %+v, want UNKNOWN_TO_AGENT and never definitely not performed", r.OpID, r.Kind, d)
		}
		if ok, _ := h.mem.Exists(fmt.Sprintf("%s/witness/%x", h.dir, r.EnrolmentID)); ok {
			a.fatalf("the witnesses of the discarded enrolment %x are still there", r.EnrolmentID)
		}
		return
	}
	if d.Outcome != opstore.OutcomeKnown || d.Op.State != o.state.store() || (o.reason != "" && d.Op.Reason != o.reason) {
		a.fatalf("op %x (%v, attempt %d): the store answers %v %v{%s}, the oracle holds %v{%s}", r.OpID, r.Kind, r.Attempt,
			d.Outcome, d.Op.State, d.Op.Reason, o.state.store(), o.reason)
	}
	for step, want := range effectsWanted(o) {
		if got := h.exec.effects(r.OpID, step); got != want {
			a.fatalf("op %x (%v) %v: step %s ran %d times, the scenario allows %d", r.OpID, r.Kind, o.state.store(), step, got, want)
		}
	}
	if i := witnessStep(r.Kind); i >= 0 && o.state == ageCompleted {
		if ok, _ := h.mem.Exists(witnessPathFor(h, r, i)); !ok {
			a.fatalf("the witness of op %x (%v) is gone", r.OpID, r.Kind)
		}
	}
	if flip {
		c := r
		c.IntentDigest = append([]byte{^r.IntentDigest[0]}, r.IntentDigest[1:]...)
		if d := a.admit(c); !d.IsRefusal(opstore.RefusalOpIDConflict) {
			a.fatalf("op %x with another identity: %+v, want OP_ID_CONFLICT", r.OpID, d)
		}
	}
}

// verify asks the store everything the oracle knows: every operation of every
// enrolment, the placements deleted, the attempts, the floor, the epoch, the
// chain.
func (a *ageing) verify(tag string) {
	ctx := context.Background()
	h := a.h
	s := h.s
	if a.full {
		return // admission answers nothing about known operations the same way
	}
	n := 0
	for _, e := range a.enrols {
		for _, o := range e.ops {
			a.verifyOp(o, n%11 == 0)
			n++
		}
	}
	// Deleted placements are remembered and never created again.
	for i, p := range a.deleted {
		if _, ok, err := s.VMDeleted(ctx, p.vm, p.binding); err != nil || !ok {
			a.fatalf("placement %s/%x deleted, the store says %v (%v)", p.vm, p.binding, ok, err)
		}
		if i%7 == 0 {
			r := h.req(p.vm, p.binding, kCreate, 1)
			a.dress(&r)
			if d := a.admit(r); !d.IsRefusal(opstore.RefusalVMBindingStale) {
				a.fatalf("create of the deleted placement %s: %+v, want VM_BINDING_STALE", p.vm, d)
			}
		}
	}
	// A VM an operation holds takes no other operation.
	for vm, v := range a.vms {
		if v.held == nil || v.held.enrol != a.cur {
			continue
		}
		r := a.request(vm, v.binding, kDelete)
		if d := a.admit(r); !d.IsRefusal(opstore.RefusalVMBusy) {
			a.fatalf("a delete of %s, held by %v of op %x: %+v, want VM_BUSY", vm, v.held.r.Kind, v.held.r.OpID, d)
		}
		a.count("refused:VM_BUSY")
	}
	// An attempt that does not rise is refused.
	for vm, v := range a.vms {
		if v.held != nil || !v.present || v.enrol != a.cur {
			continue
		}
		for _, kind := range []providerv1.OperationKind{kPowerOff, kPowerOn} {
			if max := a.attempts[a.attemptKey(a.cur, vm, kind)]; max > 0 {
				r := h.req(vm, v.binding, kind, max)
				a.dress(&r)
				if d := a.admit(r); !d.IsRefusal(opstore.RefusalOpIDConflict) {
					a.fatalf("attempt %d of %v on %s again: %+v, want OP_ID_CONFLICT", max, kind, vm, d)
				}
				a.count("attempt-refused")
			}
		}
	}
	a.checkFloor()
	if a.cfg.fenced {
		st, ok, err := s.Fencing(ctx)
		if err != nil || !ok {
			a.fatalf("fencing state: %v %v", ok, err)
		}
		a.checkFencing(st)
	}
	if err := s.Journal().Scrub(ctx); err != nil {
		a.fatalf("scrub %s: %v", tag, err)
	}
	h.verifyChain()
	a.bounds(tag)
}

// The linear bound of the live size: bytes of page per record of each kind (a
// record's key and value, rounded up generously), and a base for the buckets
// that hold a few records for good.
const (
	ageingBaseBytes      = 64 << 10
	ageingBytesAudit     = 220
	ageingBytesChain     = 160
	ageingBytesCheckpt   = 120
	ageingBytesVMTomb    = 200
	ageingBytesVM        = 200
	ageingBytesTombstone = 350
	ageingBytesAttempt   = 150
	ageingBytesOp        = 1600
	ageingBytesRetired   = 40
	ageingSlack          = 2 // page overhead and a day's records since the last trim
)

// bounds checks what must stay constant however long the store ages: the
// audit window, the chain (two checkpoint intervals, and above the ledger
// mark whatever the manager has not seen), the enrolments and the discard
// marker; what may grow, grows with the oracle's own counts only (VM
// tombstones, checkpoints, retired ids, and the tombstones and attempt marks
// of enrolments not discarded); and the live size stays within a linear bound
// of those counts.
func (a *ageing) bounds(tag string) {
	ctx := context.Background()
	s := a.h.s
	if s.Discarding() {
		return
	}
	st := s.Journal().BucketStats()
	keys := func(b string) int { return st[b].Keys }
	seq := s.Position().Seq
	tombs, open, attempts, kept := 0, 0, 0, 0
	discarded := map[string]bool{}
	for _, e := range a.enrols {
		if e.discarded {
			discarded[fmt.Sprintf("%x", e.id)] = true
			continue
		}
		kept++
		for _, o := range e.ops {
			if o.state == ageAccepted || o.state == ageUnknown {
				open++
			}
			if o.state != ageAccepted && o.state != ageUnknown { // those two are open: no tombstone yet
				tombs++
			}
		}
	}
	for k := range a.attempts {
		if !discarded[k[:32]] {
			attempts++
		}
	}
	chainBound := 2*ageingCheckpointEach + ageingCheckpointEach
	if a.cfg.gate && a.haveMark && seq > a.ledger.Seq {
		chainBound += int(seq - a.ledger.Seq)
	}
	check := func(what string, got, lo, hi int) {
		if got < lo || got > hi {
			a.fatalf("%s: %s has %d records, want %d to %d (%v)", tag, what, got, lo, hi, a.dump(st))
		}
	}
	check("audit", keys("audit"), 0, ageingAuditWindow+200)
	check("chain", keys("journal.chain"), 0, chainBound)
	check("enrolments", keys("enrolments"), kept, kept)
	check("vm tombstones", keys("vm_tombstones"), len(a.deleted), len(a.deleted))
	check("tombstones", keys("tombstones"), tombs, tombs)
	check("attempt marks", keys("attempts"), attempts, attempts)
	check("operation records", keys("ops"), 0, open+a.fresh+ageingCompactBatch)
	check("checkpoints", keys("journal.checkpoints"), int(seq/ageingCheckpointEach)-3, int(seq/ageingCheckpointEach)+1)
	check("meta", keys("meta"), 0, 4)
	if err := s.Journal().View(ctx, func(tx *journal.Tx) error {
		b, err := tx.Get("meta", []byte("discard"))
		if err == nil && b != nil {
			err = errors.New("the discard marker is still there")
		}
		return err
	}); err != nil {
		a.fatalf("%s: %v", tag, err)
	}
	est := ageingBaseBytes + ageingSlack*(ageingAuditWindow*ageingBytesAudit+chainBound*ageingBytesChain+
		int(seq/ageingCheckpointEach)*ageingBytesCheckpt+len(a.deleted)*ageingBytesVMTomb+len(a.vms)*ageingBytesVM+
		tombs*ageingBytesTombstone+attempts*ageingBytesAttempt+open*ageingBytesOp+a.retired*ageingBytesRetired)
	if live := s.Journal().LiveSize(); live > int64(est) {
		a.fatalf("%s: live size %d above its linear bound %d (%v)", tag, live, est, a.dump(st))
	}
	if testing.Verbose() {
		a.t.Logf("day %d %s: live %d (bound %d), size %d, retired %d:%s", a.day, tag, s.Journal().LiveSize(), est, s.Journal().Size(), a.retired, a.dump(st))
	}
}

// dump lists the buckets and their record counts.
func (a *ageing) dump(st map[string]journal.BucketStat) string {
	names := make([]string, 0, len(st))
	for k := range st {
		names = append(names, k)
	}
	sort.Strings(names)
	out := ""
	for _, k := range names {
		out += fmt.Sprintf(" %s=%d", k, st[k].Keys)
	}
	return out
}

// finish confirms what is left, asks the store everything once more, proves
// that every kind of event happened, and shows that damage to the discard
// marker is refused.
func (a *ageing) finish() {
	for _, e := range a.enrols {
		if e.frozen && !e.discarded {
			a.confirm(e, false)
		}
	}
	a.drain()
	a.verify("final")
	a.restart()
	a.verify("final, after a restart")
	a.coverage()
	a.damageProbe()
}

// coverage fails the run when an event it meant to produce did not happen.
func (a *ageing) coverage() {
	want := []string{
		"crash:" + string(journal.PointAfterStoreCommit), "crash:" + string(journal.PointAfterAnchor),
		"crash:" + string(journal.PointMidAnchorRotation), "crash:" + string(opstore.PointMidCompaction),
		"crash:" + string(opstore.PointMidDiscard), "crash:" + string(opstore.PointMidFreeze),
		"crash:" + string(opstore.PointMidReenrolment), "crash:" + string(opstore.PointAfterWitness),
		"rekey:" + styleOnce, "rekey:" + styleLate, "rekey:" + styleTwice, "rekey:" + styleOverlap, "confirm:again",
		"discard:chunked", "discard", "parked", "unknown", "failed-dirty", "failed-clean", "completed",
		"compacted", "trimmed", "floor-commits", "restart", "attempt-refused", "full-store", "refused:STORE_FULL",
		"refused:VM_BUSY",
	}
	if a.cfg.gate {
		want = append(want, "no-mark-day", "no-mark-window-ended", "awaiting-ledger", "mark", "refused:LEDGER_BEHIND",
			"retire:applied", "retire:already", "retire:not-applicable", "retire:full")
	}
	for _, w := range want {
		if a.cov[w] == 0 {
			a.fatalf("the run never produced the event %q (events: %v)", w, a.cov)
		}
	}
}

// damageProbe writes a discard marker that names the active enrolment, which
// no confirmation does, and expects compaction to refuse it by quarantining
// the store, not by discarding the records of an enrolment in use.
func (a *ageing) damageProbe() {
	ctx := context.Background()
	s := a.h.s
	if _, err := s.Journal().Update(ctx, func(tx *journal.Tx) error {
		return tx.Put("meta", []byte("discard"), a.cur.id)
	}); err != nil {
		a.fatalf("write the damaged marker: %v", err)
	}
	_, err := s.Compact(ctx, 0)
	var lost *journal.LostError
	if !errors.As(err, &lost) || lost.Reason != journal.LostInconsistentStore {
		a.fatalf("a discard marker naming the active enrolment: compaction returned %v, want the store quarantined (inconsistent_store)", err)
	}
	if st, reason := s.Journal().State(); st != journal.StateLost || reason != journal.LostInconsistentStore {
		a.fatalf("store state %v{%s} after the damaged marker, want lost{inconsistent_store}", st, reason)
	}
	a.count("damage:refused")
}
