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

package fencing

import (
	"context"
	"encoding/hex"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infrav1alpha1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1alpha1"
	infrav1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
)

// The release of an operation that was accepted or executing when its
// VirtualMachine went away and that a new manager term then stopped, against
// the agent's real operation store.

// releaseStopped files a release that names the placement's Create.
func (g *goneOpFixture) releaseStopped(name string) *infrav1alpha1.FencingRecoveryRequest {
	g.t.Helper()
	return g.fileOp(name, infrav1alpha1.ActionOperationRelease, hex.EncodeToString(g.host.createOp), nil)
}

// executing requires req Executing with its record written.
func (g *goneOpFixture) executing(req *infrav1alpha1.FencingRecoveryRequest) {
	g.t.Helper()
	requirePD(g.t, req, infrav1alpha1.PhaseExecuting, ReasonHostActionsPending)
	_, recorded := g.pdRecord(req)
	require.True(g.t, recorded)
}

// vmAnswers makes the executor's uncached read of the gone VirtualMachine
// answer an object with its uid, edited by edit, or edit's error.
func (g *goneOpFixture) vmAnswers(edit func(*infrav1beta1.VirtualMachine) error) {
	g.x.GoneVM.Reader = &vmReader{Reader: g.cl, key: client.ObjectKey{Namespace: g.ns, Name: g.vmName}, uid: g.owner, edit: edit}
}

// vmReader reads through Reader, except for one VirtualMachine.
type vmReader struct {
	client.Reader
	key  client.ObjectKey
	uid  types.UID
	edit func(*infrav1beta1.VirtualMachine) error
}

// Get implements client.Reader.
func (r *vmReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	vm, ok := obj.(*infrav1beta1.VirtualMachine)
	if !ok || key != r.key {
		return r.Reader.Get(ctx, key, obj, opts...)
	}
	vm.Namespace, vm.Name, vm.UID = key.Namespace, key.Name, r.uid
	return r.edit(vm)
}

// waitOut lets the host's back-off pass.
func (g *goneOpFixture) waitOut() { g.mono = g.mono.Add(2 * hostActionRetryMax) }

// The whole flow, for an operation that never started and for one that had:
// the VirtualMachine is gone, a new term stops the operation, placement_delete
// waits and names the way out, a release that names the op_id is consumed and
// recorded, survives a restart, carries its record and ends the operation
// without any step of it; the placement is then deleted and its address
// claims are free.
func TestStoppedOperation_EndToEnd(t *testing.T) {
	for name, tc := range map[string]struct {
		end   createEnd
		state opstore.OpState
	}{"accepted": {createAccepted, opstore.StateAccepted}, "executing": {createExecuting, opstore.StateExecuting}} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			g := newGoneOpFixtureEnd(t, tc.end)
			op := hex.EncodeToString(g.host.createOp)
			claims, _ := g.claimsOf("h1", true)
			pd := g.run(g.filePD("pd", false))
			c := requirePD(t, pd, infrav1alpha1.PhaseApproved, ReasonPlacementBusy)
			assert.Contains(t, c.Message, "operation_release that names opID "+op)

			// While this term's host may still run it, the release waits.
			rel := g.run(g.releaseStopped("rel"))
			g.requireWaiting(rel, "may still run")

			g.host.raiseTerm()
			_, err := g.host.s.Execute(ctx, opstore.OpRef{EnrolmentID: g.host.enrol, OpID: g.host.createOp}, []byte("create"))
			require.ErrorIs(t, err, opstore.ErrAwaitingEpoch, "the new term stopped the operation")
			rel = g.run(rel)
			g.executing(rel)

			g.goneRestart()
			rel = g.reconcile(rel)
			taken, res := g.deliverOp()
			require.True(t, taken)
			require.NotNil(t, g.taken[0].Record, "the grant carries the record")
			require.Equal(t, opstore.OperationAdminApplied, res.Outcome, "%v %s", res.State, res.Reason)
			rel = g.reconcile(rel)
			requirePD(t, rel, infrav1alpha1.PhaseCompleted, ReasonCompleted)
			st, why := g.opState(g.host.createOp)
			assert.Equal(t, opstore.StateFailedDirty, st)
			assert.Equal(t, OperationReasonReleased, why)

			pd = g.run(pd)
			requirePD(t, pd, infrav1alpha1.PhaseExecuting, ReasonHostActionsPending)
			g.host.runAll()
			pd = g.reconcile(pd)
			requirePD(t, pd, infrav1alpha1.PhaseCompleted, ReasonPlacementDeleted)
			g.requireReleasedIn(pd, g.host.createOp)
			assert.Zero(t, g.host.exec.effects[op], "no step of the released operation ran")

			cr := g.run(g.file("cr", "h1", claims))
			requirePhase(t, cr.Status, infrav1alpha1.PhaseCompleted, ReasonApproved)
			for _, cl := range claims {
				assert.True(t, g.claimGone(cl), "claim %s is released", cl.Name)
			}
		})
	}
}

// Before anything is consumed: the op_id must be named (final: another
// request is needed), and the host's agent must end such an operation (a
// wait: an upgrade is enough). A reinspection never settles one.
func TestStoppedOperation_BeforeConsumption(t *testing.T) {
	g := newGoneOpFixtureEnd(t, createExecuting)
	g.host.raiseTerm()
	op := hex.EncodeToString(g.host.createOp)
	// guard fencing-stopped-op-named
	g.requireRejected(g.run(g.fileOp("unnamed", infrav1alpha1.ActionOperationRelease, "", nil)), op)
	g.requireRejected(g.run(g.fileOp("reinspect", infrav1alpha1.ActionOperationReinspect, op, nil)), "operation_release that names opID "+op)

	// guard fencing-stopped-agent-api
	g.host.set(func() { g.host.apiVersion = hostidentity.StoppedReleaseAgentAPIVersion - 1 })
	rel := g.run(g.releaseStopped("rel"))
	g.requireWaiting(rel, "upgrade the agent")
	g.host.set(func() { g.host.apiVersion = 0 })
	// guard fencing-stopped-inherited
	g.host.set(func() { g.host.resent = true })
	g.requireWaiting(g.run(rel), "sent to the host again")
	g.host.set(func() { g.host.resent = false })
	g.executing(g.run(rel))
}

// Every condition is checked again before every delivery: nothing is sent
// while one does not hold, and a request that can no longer pass ends.
func TestStoppedOperation_BeforeEveryDelivery(t *testing.T) {
	setup := func(t *testing.T) (*goneOpFixture, *infrav1alpha1.FencingRecoveryRequest) {
		g := newGoneOpFixtureEnd(t, createExecuting)
		g.host.raiseTerm()
		rel := g.run(g.releaseStopped("rel"))
		g.executing(rel)
		return g, rel
	}
	unchanged := func(t *testing.T, g *goneOpFixture) {
		t.Helper()
		taken, _ := g.deliverOp()
		require.False(t, taken, "nothing is sent")
		st, _ := g.opState(g.host.createOp)
		assert.Equal(t, opstore.StateExecuting, st)
	}
	for name, tc := range map[string]struct {
		off, on func(g *goneOpFixture)
		msg     string
	}{
		"old agent": {func(g *goneOpFixture) { g.host.set(func() { g.host.apiVersion = 11 }) },
			func(g *goneOpFixture) { g.host.set(func() { g.host.apiVersion = 0 }) }, "upgrade the agent"},
		"sent again": {func(g *goneOpFixture) { g.host.set(func() { g.host.resent = true }) },
			func(g *goneOpFixture) { g.host.set(func() { g.host.resent = false }) }, "sent to the host again"},
	} {
		t.Run(name, func(t *testing.T) {
			g, rel := setup(t)
			tc.off(g)
			unchanged(t, g)
			rel = g.reconcile(rel)
			requirePD(t, rel, infrav1alpha1.PhaseExecuting, ReasonHostActionsPending)
			assert.Contains(t, rel.Status.Hosts[0].Reason, tc.msg)
			tc.on(g)
			g.waitOut()
			taken, res := g.deliverOp()
			require.True(t, taken, "sent once the condition holds")
			assert.Equal(t, opstore.OperationAdminApplied, res.Outcome)
		})
	}
	t.Run("the VirtualMachine is back", func(t *testing.T) { // guard fencing-stopped-vm-gone-at-send
		g, rel := setup(t)
		g.restoreVM()
		g.x.GoneVM.Reader = g.px.Reader
		unchanged(t, g)
		rel = g.reconcile(rel)
		requirePD(t, rel, infrav1alpha1.PhaseFailed, ReasonHostActionFailed)
		assert.Contains(t, rel.Status.Hosts[0].Reason, "exists again")
	})
	t.Run("the VirtualMachine is being deleted", func(t *testing.T) {
		g, rel := setup(t)
		g.vmAnswers(func(vm *infrav1beta1.VirtualMachine) error {
			at := metav1.NewTime(g.now)
			vm.DeletionTimestamp = &at
			return nil
		})
		unchanged(t, g)
		rel = g.reconcile(rel)
		requirePD(t, rel, infrav1alpha1.PhaseExecuting, ReasonHostActionsPending)
		assert.Contains(t, rel.Status.Hosts[0].Reason, "is being deleted")
	})
	t.Run("the VirtualMachine cannot be read", func(t *testing.T) {
		g, rel := setup(t)
		g.vmAnswers(func(*infrav1beta1.VirtualMachine) error { return errors.New("the API server is unavailable") })
		unchanged(t, g)
		rel = g.reconcile(rel)
		requirePD(t, rel, infrav1alpha1.PhaseExecuting, ReasonHostActionsPending)
		assert.Contains(t, rel.Status.Hosts[0].Reason, "the API server is unavailable")
	})
	t.Run("after notAfter", func(t *testing.T) { // guard fencing-stopped-not-after-at-send
		g, rel := setup(t)
		g.now = rel.Spec.NotAfter.Add(time.Second)
		unchanged(t, g)
		rel = g.reconcile(rel)
		requirePD(t, rel, infrav1alpha1.PhaseFailed, ReasonHostActionFailed)
	})
	t.Run("the signer changed", func(t *testing.T) {
		// The client sends nothing (contracts.ErrRecordSignerChanged), which
		// the driver reports as final.
		g, rel := setup(t)
		a, ok := g.x.Take(context.Background(), string(g.provider.UID), "h1", g.view())
		require.True(t, ok)
		require.NotNil(t, a.Record)
		g.x.Delivered(string(g.provider.UID), "h1", a, false, true, ReasonRecordSignerChanged)
		rel = g.reconcile(rel)
		requirePD(t, rel, infrav1alpha1.PhaseFailed, ReasonHostActionFailed)
		assert.Contains(t, rel.Status.Hosts[0].Reason, "file a new operation_release")
		// A new request settles it.
		g.executing(g.run(g.releaseStopped("rel2")))
		taken, res := g.deliverOp()
		require.True(t, taken)
		assert.Equal(t, opstore.OperationAdminApplied, res.Outcome)
	})
}

// two consumes a quarantine while the release rel is out, and returns both
// grants.
func (g *goneOpFixture) two(rel *infrav1alpha1.FencingRecoveryRequest) (release, quarantine HostActionAttempt,
	q *infrav1alpha1.FencingRecoveryRequest) {
	g.t.Helper()
	ctx, uid := context.Background(), string(g.provider.UID)
	release, ok := g.x.Take(ctx, uid, "h1", g.view())
	require.True(g.t, ok)
	require.Equal(g.t, string(rel.UID), release.RequestUID)
	_, ok = g.x.Take(ctx, uid, "h1", g.view())
	require.False(g.t, ok, "a request is never taken twice")
	q = g.run(g.fileApproved("q", infrav1alpha1.ActionQuarantine, []string{"h1"}, nil))
	quarantine, ok = g.x.Take(ctx, uid, "h1", g.view())
	require.True(g.t, ok, "a quarantine never waits for another request")
	require.Equal(g.t, string(q.UID), quarantine.RequestUID)
	return release, quarantine, q
}

// Two grants are out at one host: each answer counts for exactly the
// request and the delivery it answers, in either order; an answer reported
// again, or of a request or delivery that is not out, does nothing.
func TestHostAction_AnswerCountsForItsRequest(t *testing.T) {
	const applied = true
	for name, quarantineFirst := range map[string]bool{"release first": false, "quarantine first": true} {
		t.Run(name, func(t *testing.T) {
			g := newGoneOpFixtureEnd(t, createExecuting)
			g.host.raiseTerm()
			rel := g.run(g.releaseStopped("rel"))
			g.executing(rel)
			uid := string(g.provider.UID)
			a, b, q := g.two(rel)
			first, second, firstReq, secondReq := a, b, rel, q
			if quarantineFirst {
				first, second, firstReq, secondReq = b, a, q, rel
			}
			wrong := first
			wrong.Attempt += 100
			g.x.Delivered(uid, "h1", wrong, applied, false, "another delivery")
			g.x.Delivered(uid, "h1", HostActionAttempt{RequestUID: "unknown", Attempt: first.Attempt}, applied, false, "another request")
			g.x.Delivered(uid, "h1", HostActionAttempt{RequestUID: first.RequestUID}, applied, false, "no delivery")
			requirePD(t, g.reconcile(firstReq), infrav1alpha1.PhaseExecuting, ReasonHostActionsPending)

			g.x.Delivered(uid, "h1", first, applied, false, "first")
			requirePD(t, g.reconcile(firstReq), infrav1alpha1.PhaseCompleted, ReasonCompleted)
			requirePD(t, g.reconcile(secondReq), infrav1alpha1.PhaseExecuting, ReasonHostActionsPending)
			g.x.Delivered(uid, "h1", first, applied, false, "first again")
			requirePD(t, g.reconcile(secondReq), infrav1alpha1.PhaseExecuting, ReasonHostActionsPending)
			g.x.Delivered(uid, "h1", second, applied, false, "second")
			requirePD(t, g.reconcile(secondReq), infrav1alpha1.PhaseCompleted, ReasonCompleted)
		})
	}
	t.Run("an earlier delivery of the same request", func(t *testing.T) {
		g := newGoneOpFixtureEnd(t, createExecuting)
		g.host.raiseTerm()
		rel := g.run(g.releaseStopped("rel"))
		ctx, uid := context.Background(), string(g.provider.UID)
		a, ok := g.x.Take(ctx, uid, "h1", g.view())
		require.True(t, ok)
		g.x.Delivered(uid, "h1", a, false, false, "no signed answer")
		g.waitOut()
		b, ok := g.x.Take(ctx, uid, "h1", g.view())
		require.True(t, ok)
		require.NotEqual(t, a.Attempt, b.Attempt)
		g.x.Delivered(uid, "h1", a, applied, false, "late")
		requirePD(t, g.reconcile(rel), infrav1alpha1.PhaseExecuting, ReasonHostActionsPending)
		g.x.Delivered(uid, "h1", b, applied, false, "in time")
		requirePD(t, g.reconcile(rel), infrav1alpha1.PhaseCompleted, ReasonCompleted)
	})
}

// A request that waits never holds up another one of the same host, whatever
// their uids: a release waits (its operation is not known stopped) while a
// jump approval, a re-enrolment, a fence and a second release go on.
func TestHostAction_WaitingRequestIsPassedOver(t *testing.T) {
	ctx := context.Background()
	take := func(g *goneOpFixture, want *infrav1alpha1.FencingRecoveryRequest) {
		g.t.Helper()
		requirePD(g.t, want, infrav1alpha1.PhaseExecuting, ReasonHostActionsPending)
		g.waitOut()
		a, ok := g.x.Take(ctx, string(g.provider.UID), "h1", g.view())
		require.True(g.t, ok)
		require.Equal(g.t, string(want.UID), a.RequestUID)
		g.x.Delivered(string(g.provider.UID), "h1", a, true, false, "applied")
		requirePD(g.t, g.reconcile(want), infrav1alpha1.PhaseCompleted, ReasonCompleted)
	}
	// Several rounds: a request's uid is random, and none may decide.
	for range 4 {
		g := newGoneOpFixtureEnd(t, createExecuting)
		g.host.raiseTerm()
		waits := g.run(g.releaseStopped("waits"))
		g.executing(waits)
		g.host.set(func() { g.host.resent = true })
		te, _, ok := g.auth.TermEpoch(string(g.provider.UID))
		require.True(t, ok)
		take(g, g.run(g.fileApproved("jump", infrav1alpha1.ActionJumpApproval, nil, func(r *infrav1alpha1.FencingRecoveryRequest) {
			r.Spec.Parameters = &infrav1alpha1.RecoveryParameters{JumpApproval: &infrav1alpha1.JumpApprovalParameters{Host: "h1",
				TargetCounter: int64(te.Counter)}}
		})))
		for _, act := range []infrav1alpha1.FencingRecoveryAction{infrav1alpha1.ActionReenrol, infrav1alpha1.ActionFence} {
			req := g.run(g.fileApproved(string(act), act, []string{"h1"}, nil))
			requirePD(t, req, infrav1alpha1.PhaseExecuting, ReasonHostActionsPending)
			g.x.Observe(ctx, string(g.provider.UID), "h1", g.view())
			_, recorded := g.pdRecord(req)
			assert.True(t, recorded, "%s goes on", act)
		}
		requirePD(t, g.reconcile(waits), infrav1alpha1.PhaseExecuting, ReasonHostActionsPending)
	}
	// Two releases, the one that is tried first cannot go: it backs off, or
	// it is not known which grant settles it. One grant is out at a time.
	for name, blocks := range map[string]func(*goneOpFixture, *hostActionHost){
		"backing off": func(g *goneOpFixture, h *hostActionHost) { h.retryAt = g.mono.Add(1000 * time.Hour) },
		"not known":   func(_ *goneOpFixture, h *hostActionHost) { h.settle = settleUnknown },
	} {
		g := newGoneOpFixture(t, true)
		uid := string(g.provider.UID)
		first := g.run(g.fileOp("a", infrav1alpha1.ActionOperationRelease, "", nil))
		second := g.run(g.fileOp("b", infrav1alpha1.ActionOperationRelease, hex.EncodeToString(g.host.createOp), nil))
		if first.UID > second.UID {
			first, second = second, first
		}
		g.executing(first)
		g.executing(second)
		a, ok := g.x.Take(ctx, uid, "h1", g.view())
		require.True(t, ok, name)
		require.Equal(t, string(first.UID), a.RequestUID, "%s: by uid", name)
		_, ok = g.x.Take(ctx, uid, "h1", g.view())
		require.False(t, ok, "%s: one grant is out at a time", name)
		g.x.Delivered(uid, "h1", a, false, false, "no signed answer")
		g.waitOut()
		g.x.mu.Lock()
		blocks(g, g.x.runs[string(first.UID)].hosts["h1"])
		g.x.mu.Unlock()
		take(g, second)
	}
}

// recordReads runs onRead, once, before a record is read.
type recordReads struct {
	HostActionRecordReader
	onRead func()
}

func (r *recordReads) RecordBlob(ctx context.Context, providerUID string, p LogPosition) ([]byte, error) {
	if f := r.onRead; f != nil {
		r.onRead = nil
		f()
	}
	return r.HostActionRecordReader.RecordBlob(ctx, providerUID, p)
}

// A panic while a grant is prepared goes on to the caller, and the request
// can be taken again.
func TestHostAction_PanicWhilePreparing(t *testing.T) {
	g := newGoneOpFixtureEnd(t, createExecuting)
	g.host.raiseTerm()
	rel := g.run(g.releaseStopped("rel"))
	g.executing(rel)
	take := func() bool {
		_, ok := g.x.Take(context.Background(), string(g.provider.UID), "h1", g.view())
		return ok
	}
	g.x.Records = &recordReads{HostActionRecordReader: g.x.Records, onRead: func() { panic("record read") }}
	assert.PanicsWithValue(t, "record read", func() { take() })
	assert.True(t, take())
}

// No grant goes out for a request that ended while it was prepared.
func TestHostAction_EndedWhilePreparing(t *testing.T) {
	g := newGoneOpFixtureEnd(t, createExecuting)
	te, _, ok := g.auth.TermEpoch(string(g.provider.UID))
	require.True(t, ok)
	jump := g.run(g.fileApproved("jump", infrav1alpha1.ActionJumpApproval, nil, func(r *infrav1alpha1.FencingRecoveryRequest) {
		r.Spec.Parameters = &infrav1alpha1.RecoveryParameters{JumpApproval: &infrav1alpha1.JumpApprovalParameters{Host: "h1",
			TargetCounter: int64(te.Counter)}}
	}))
	requirePD(t, jump, infrav1alpha1.PhaseExecuting, ReasonHostActionsPending)
	g.x.Records = &recordReads{HostActionRecordReader: g.x.Records, onRead: func() {
		g.now = jump.Spec.NotAfter.Add(time.Second)
		requirePD(t, g.reconcile(jump), infrav1alpha1.PhaseFailed, ReasonHostActionFailed)
	}}
	_, ok = g.x.Take(context.Background(), string(g.provider.UID), "h1", g.view())
	assert.False(t, ok)

	// Each of the ends, at the last step.
	for name, end := range map[string]func(*HostActionExecutor, *hostActionHost){
		"none":      func(*HostActionExecutor, *hostActionHost) {},
		"final":     func(_ *HostActionExecutor, h *hostActionHost) { h.final = true },
		"applied":   func(_ *HostActionExecutor, h *hostActionHost) { h.step = infrav1alpha1.HostStepApplied },
		"forgotten": func(x *HostActionExecutor, _ *hostActionHost) { delete(x.runs, "r") },
	} {
		h := &hostActionHost{step: infrav1alpha1.HostStepPending, busy: true}
		run := &hostActionRun{uid: "r", action: HostActionQuarantine, provider: ProviderRef{UID: "p"}, hosts: map[string]*hostActionHost{"h1": h}}
		x := &HostActionExecutor{runs: map[string]*hostActionRun{"r": run}}
		end(x, h)
		a := HostActionAttempt{}
		assert.Equal(t, name == "none", x.issue(pendingHost{run, h}, "p", "h1", &a), name)
		assert.Equal(t, name == "none", h.attempt != 0, name)
	}
}

// The order in which waiting requests are tried.
func TestHostAction_Rank(t *testing.T) {
	pending := func(a string) *hostActionRun {
		return &hostActionRun{uid: a, action: a, provider: ProviderRef{UID: "p"},
			hosts: map[string]*hostActionHost{"h1": {step: infrav1alpha1.HostStepPending}}}
	}
	x := &HostActionExecutor{runs: map[string]*hostActionRun{}}
	for _, a := range []string{HostActionOperationRelease, HostActionFence, HostActionReenrol, HostActionJumpApproval, HostActionQuarantine} {
		x.runs[a] = pending(a)
	}
	var got []string
	for _, p := range x.waitingOn("p", "h1") {
		got = append(got, p.run.action)
	}
	assert.Equal(t, []string{HostActionQuarantine, HostActionJumpApproval, HostActionReenrol, HostActionFence, HostActionOperationRelease}, got)
}

// After a restart the manager does not know whether the operation is held or
// stopped, and so not which grant to send: it sends none before a verified,
// fresh answer of the request's host about that operation says so.
func TestStoppedOperation_RestartAsksFirst(t *testing.T) {
	for name, edit := range map[string]func(g *goneOpFixture, a *PlacementOperationAnswer){
		"not verified":      func(_ *goneOpFixture, a *PlacementOperationAnswer) { a.Verified = false },
		"another host":      func(_ *goneOpFixture, a *PlacementOperationAnswer) { a.HostID = "h2" },
		"stale":             func(g *goneOpFixture, a *PlacementOperationAnswer) { a.VerifiedAt = g.now.Add(-time.Hour) },
		"another operation": func(_ *goneOpFixture, a *PlacementOperationAnswer) { a.OpID = make([]byte, 16) },
	} {
		t.Run(name, func(t *testing.T) {
			g := newGoneOpFixtureEnd(t, createExecuting)
			g.host.raiseTerm()
			rel := g.run(g.releaseStopped("rel"))
			g.executing(rel)
			g.goneRestart()
			g.host.set(func() { g.host.editOp = func(a *PlacementOperationAnswer) { edit(g, a) } })
			rel = g.reconcile(rel)
			require.True(t, g.x.Pending(string(g.provider.UID), "h1"), "the request is followed again")
			taken, _ := g.deliverOp()
			require.False(t, taken, "nothing is sent")
			assert.Contains(t, g.reconcile(rel).Status.Hosts[0].Reason, "waiting for the host's signed answer")
			g.host.set(func() { g.host.editOp = nil })
			g.reconcile(rel)
			taken, res := g.deliverOp()
			require.True(t, taken)
			require.NotNil(t, g.taken[0].Record)
			assert.Equal(t, opstore.OperationAdminApplied, res.Outcome)
		})
	}
}

// A release the host applied, whose answer was lost before the manager
// changed: the operation is no longer listed as stopped, and the request
// still completes on the host's ALREADY_APPLIED.
func TestStoppedOperation_LostAnswer(t *testing.T) {
	g := newGoneOpFixtureEnd(t, createExecuting)
	g.host.raiseTerm()
	rel := g.run(g.releaseStopped("rel"))
	g.executing(rel)
	g.loseAnswer = true
	taken, res := g.deliverOp()
	require.True(t, taken)
	require.Equal(t, opstore.OperationAdminApplied, res.Outcome)
	g.host.raiseTerm()
	g.goneRestart()
	g.waitOut()
	rel = g.reconcile(rel)
	taken, res = g.deliverOp()
	require.True(t, taken)
	assert.Equal(t, opstore.OperationAdminAlreadyApplied, res.Outcome)
	requirePD(t, g.reconcile(rel), infrav1alpha1.PhaseCompleted, ReasonCompleted)
}

// An operation held OUTCOME_UNKNOWN is released as before: no op_id needed,
// no agent version asked for, and the grant carries no record.
func TestStoppedOperation_HeldUnchanged(t *testing.T) {
	g := newGoneOpFixture(t, true)
	g.host.set(func() { g.host.apiVersion, g.host.resent = 11, true })
	rel := g.run(g.fileOp("rel", infrav1alpha1.ActionOperationRelease, "", nil))
	g.executing(rel)
	taken, res := g.deliverOp()
	require.True(t, taken)
	assert.Nil(t, g.taken[0].Record)
	assert.Equal(t, opstore.OperationAdminApplied, res.Outcome)
}

// A placement_delete whose own Delete is not finished by its notAfter: while
// the Delete may run the request follows it; once a new term stopped it the
// request ends Failed, naming the release, instead of staying Executing. The
// release then settles the Delete, and a new placement_delete deletes the
// placement.
func TestStoppedOperation_StrandedPlacementDelete(t *testing.T) {
	g := newGoneOpFixture(t, false)
	g.host.set(func() { g.host.exec.vmm = false })
	pd := g.run(g.filePD("pd", false))
	requirePD(t, pd, infrav1alpha1.PhaseExecuting, ReasonHostActionsPending)
	require.Len(t, g.host.admitted, 1)
	del := g.host.admitted[0]
	filed := g.now
	g.now = pd.Spec.NotAfter.Add(time.Second)
	pd = g.reconcile(pd)
	c := requirePD(t, pd, infrav1alpha1.PhaseExecuting, ReasonHostActionsPending)
	assert.Contains(t, c.Message, "nothing more is sent")

	g.host.raiseTerm()
	pd = g.reconcile(pd) // guard fencing-placement-stranded-waits
	c = requirePD(t, pd, infrav1alpha1.PhaseExecuting, ReasonHostActionsPending)
	assert.Contains(t, c.Message, "The request ends 20m0s after this was found")
	g.now = g.now.Add(placementDeleteStranded - time.Second)
	requirePD(t, g.reconcile(pd), infrav1alpha1.PhaseExecuting, ReasonHostActionsPending)
	g.now = g.now.Add(time.Second)
	pd = g.reconcile(pd) // guard fencing-placement-stranded-ends
	c = requirePD(t, pd, infrav1alpha1.PhaseFailed, ReasonHostActionFailed)
	assert.Contains(t, c.Message, "operation_release that names opID "+hex.EncodeToString(del))
	assert.Equal(t, 1, g.host.delivered())

	g.now = filed // the fixture's requests all expire at the same time
	rel := g.run(g.fileOp("rel", infrav1alpha1.ActionOperationRelease, hex.EncodeToString(del), nil))
	g.executing(rel)
	taken, res := g.deliverOp()
	require.True(t, taken)
	require.Equal(t, opstore.OperationAdminApplied, res.Outcome)
	requirePD(t, g.reconcile(rel), infrav1alpha1.PhaseCompleted, ReasonCompleted)
	pd2 := g.run(g.filePD("pd2", false))
	requirePD(t, pd2, infrav1alpha1.PhaseExecuting, ReasonHostActionsPending)
	require.Len(t, g.host.admitted, 2)
	_, err := g.host.s.Execute(context.Background(), opstore.OpRef{EnrolmentID: g.host.enrol, OpID: g.host.admitted[1]}, nil)
	require.NoError(t, err)
	requirePD(t, g.reconcile(pd2), infrav1alpha1.PhaseCompleted, ReasonPlacementDeleted)
	assert.Zero(t, g.host.exec.effects[hex.EncodeToString(del)], "the stopped Delete never ran")
}

// A step of the Delete that still runs when the new term stops it ends the
// Delete: the request follows it to its end and is never Failed meanwhile.
func TestStoppedOperation_StrandedStillRunning(t *testing.T) {
	g := newGoneOpFixture(t, false)
	g.host.set(func() { g.host.exec.vmm = false })
	pd := g.run(g.filePD("pd", false))
	requirePD(t, pd, infrav1alpha1.PhaseExecuting, ReasonHostActionsPending)
	require.Len(t, g.host.admitted, 1)
	del := g.host.admitted[0]
	in, out, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	g.host.exec.mu.Lock()
	g.host.exec.onDelete = func() { close(in); <-out }
	g.host.exec.mu.Unlock()
	go func() {
		_, err := g.host.s.Execute(context.Background(), opstore.OpRef{EnrolmentID: g.host.enrol, OpID: del}, nil)
		done <- err
	}()
	<-in
	g.now = pd.Spec.NotAfter.Add(time.Second)
	g.host.raiseTerm()
	requirePD(t, g.reconcile(pd), infrav1alpha1.PhaseExecuting, ReasonHostActionsPending)
	close(out)
	require.NoError(t, <-done)
	pd = g.reconcile(pd)
	requirePD(t, pd, infrav1alpha1.PhaseCompleted, ReasonPlacementDeleted)
}

// Before notAfter the request never ends as stranded, however long its Delete
// was found stopped: it may still be delivered again. After notAfter the wait
// starts again whenever the Delete is not known to be stopped.
func TestStoppedOperation_StrandedWait(t *testing.T) {
	g := newGoneOpFixture(t, false)
	g.host.set(func() { g.host.exec.vmm = false })
	pd := g.run(g.filePD("pd", false))
	requirePD(t, pd, infrav1alpha1.PhaseExecuting, ReasonHostActionsPending)
	g.host.raiseTerm()
	g.host.set(func() { g.host.notReady = true }) // no delivery arrives
	pending := func() string {
		t.Helper()
		return requirePD(t, g.reconcile(pd), infrav1alpha1.PhaseExecuting, ReasonHostActionsPending).Message
	}
	pending()
	g.now = g.now.Add(placementDeleteStranded + time.Second)
	require.True(t, g.now.Before(pd.Spec.NotAfter.Time))
	pending()

	g.now = pd.Spec.NotAfter.Add(time.Second)
	require.Contains(t, pending(), "The request ends")
	g.now = g.now.Add(placementDeleteStranded - time.Second)
	g.host.set(func() { g.host.resent = true })
	require.NotContains(t, pending(), "The request ends")
	g.host.set(func() { g.host.resent = false })
	g.now = g.now.Add(time.Second)
	require.Contains(t, pending(), "The request ends")
	g.now = g.now.Add(placementDeleteStranded - time.Second)
	pending()
	g.now = g.now.Add(time.Second)
	requirePD(t, g.reconcile(pd), infrav1alpha1.PhaseFailed, ReasonHostActionFailed)
}

// Before its notAfter a placement_delete delivers its stopped Delete again,
// which takes it over: it never ends as stranded, and the Delete does not
// count as left over meanwhile.
func TestStoppedOperation_LivePlacementDelete(t *testing.T) {
	g := newGoneOpFixture(t, false)
	g.host.set(func() { g.host.exec.vmm = false })
	pd := g.run(g.filePD("pd", false))
	requirePD(t, pd, infrav1alpha1.PhaseExecuting, ReasonHostActionsPending)
	del := g.host.admitted[0]
	requirePD(t, g.reconcile(pd), infrav1alpha1.PhaseExecuting, ReasonHostActionsPending)
	g.host.raiseTerm()
	assert.True(t, g.pdx.Delivers(del))
	assert.False(t, g.pdx.Delivers(g.host.createOp))
	for range 20 {
		g.now = g.now.Add(placementDeleteRedeliver)
		if !g.now.Before(pd.Spec.NotAfter.Time) {
			break
		}
		requirePD(t, g.reconcile(pd), infrav1alpha1.PhaseExecuting, ReasonHostActionsPending)
	}
	inherited, _ := g.host.OperationInherited(ProviderRef{}, "h1", g.host.enrol, del)
	assert.False(t, inherited, "delivered again: taken over")
	g.now = pd.Spec.NotAfter.Add(time.Second)
	assert.False(t, g.pdx.Delivers(del), "nothing more is delivered")
	g.host.runAll()
	requirePD(t, g.reconcile(pd), infrav1alpha1.PhaseCompleted, ReasonPlacementDeleted)
	g.now = pd.Spec.NotAfter.Add(-time.Second)
	assert.False(t, g.pdx.Delivers(del), "the request has ended")
}
