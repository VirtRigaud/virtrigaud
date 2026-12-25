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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	infrav1alpha1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1alpha1"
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
			taken, _ := g.deliverOp()
			require.False(t, taken, "a restarted manager sends nothing before it asked the host")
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
		g.x.Delivered(string(g.provider.UID), "h1", false, true, ReasonRecordSignerChanged)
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

// A release that waits never holds up a quarantine of its host, and an answer
// is counted for the request whose grant is out, also while the host is
// asked about another request's operation.
func TestStoppedOperation_QuarantineFirst(t *testing.T) {
	uid := "provider"
	rel := &hostActionRun{uid: "a", action: HostActionOperationRelease, provider: ProviderRef{UID: uid},
		hosts: map[string]*hostActionHost{"h1": {step: infrav1alpha1.HostStepPending, busy: true}}}
	q := &hostActionRun{uid: "b", action: HostActionQuarantine, provider: ProviderRef{UID: uid},
		hosts: map[string]*hostActionHost{"h1": {step: infrav1alpha1.HostStepPending, busy: true, taken: true}}}
	x := &HostActionExecutor{runs: map[string]*hostActionRun{"a": rel, "b": q}}
	run, _ := x.hostOf(uid, "h1")
	assert.Equal(t, q, run)
	x.Delivered(uid, "h1", true, false, "quarantined")
	assert.Equal(t, infrav1alpha1.HostStepApplied, q.hosts["h1"].step)
	assert.Equal(t, infrav1alpha1.HostStepPending, rel.hosts["h1"].step)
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
