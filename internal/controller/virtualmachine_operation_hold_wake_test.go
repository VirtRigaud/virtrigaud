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

package controller

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/k8s"
	"github.com/projectbeskar/virtrigaud/internal/operation"
	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
)

// TestTransientHolds_Recheck: a transient hold is rechecked after
// transientHoldRecheckMin at first, then after about its age, never later
// than operationHoldRecheckInterval; a hold that ended starts over.
func TestTransientHolds_Recheck(t *testing.T) {
	var th transientHolds
	t0 := time.Unix(1_000_000, 0)
	assert.Equal(t, transientHoldRecheckMin, th.recheck("a", t0))
	assert.Equal(t, transientHoldRecheckMin, th.recheck("a", t0.Add(2*time.Second)))
	assert.Equal(t, 40*time.Second, th.recheck("a", t0.Add(40*time.Second)))
	assert.Equal(t, 4*time.Minute, th.recheck("a", t0.Add(4*time.Minute)))
	assert.Equal(t, operationHoldRecheckInterval, th.recheck("a", t0.Add(9*time.Minute)), "capped")
	assert.Equal(t, transientHoldRecheckMin, th.recheck("b", t0.Add(9*time.Minute)), "per VM")
	assert.Equal(t, transientHoldRecheckMin, th.recheck("a", t0.Add(9*time.Minute+transientHoldContinuity+time.Second)),
		"a gap longer than the continuity starts a new hold")
	th.clear("a")
	assert.Equal(t, transientHoldRecheckMin, th.recheck("a", t0.Add(40*time.Minute)), "cleared")
}

// TestFencingManager_NoEpochHoldIsShort: the hold of a VM while the manager
// holds no epoch for its Provider is rechecked within seconds, not at
// operationHoldRecheckInterval: a new leadership term commits its epoch
// almost at once.
func TestFencingManager_NoEpochHoldIsShort(t *testing.T) {
	ctx := context.Background()
	vm := &infravirtrigaudiov1beta1.VirtualMachine{ObjectMeta: metav1.ObjectMeta{Name: "vm", Namespace: "ns", UID: "vm-uid"}}
	c := fake.NewClientBuilder().WithScheme(cloudInitScheme(t)).WithObjects(vm).WithStatusSubresource(vm).Build()
	provider := &infravirtrigaudiov1beta1.Provider{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "ns", UID: "p-uid"}}
	trust := &staticTrust{trusts: map[string]HostTrust{"h1": {FencingMode: true, Enrolment: operation.Enrolment{EnrolmentID: fid(1)}}}}
	r := &VirtualMachineReconciler{Client: c, HostAnswers: &HostAnswers{Trust: trust}}
	got := &infravirtrigaudiov1beta1.VirtualMachine{}
	require.NoError(t, c.Get(ctx, types.NamespacedName{Namespace: "ns", Name: "vm"}, got))
	_, step, res, ok := r.grantEnrolment(ctx, got, identityAttempt{providerCR: provider}, "h1")
	require.False(t, ok)
	assert.Equal(t, stepHeld, step)
	assert.Positive(t, res.RequeueAfter)
	assert.LessOrEqual(t, res.RequeueAfter, transientHoldRecheckMin, "held VM is rechecked within seconds")
	cond := meta.FindStatusCondition(got.Status.Conditions, k8s.ConditionReady)
	require.NotNil(t, cond)
	assert.Equal(t, k8s.ReasonOperationHostAnswerUnavailable, cond.Reason)
}

// TestFencingEpochCommitted: the Provider watch wakes held VMs when
// FencingAuthorityHeld turns False or stays False with a new epoch, and on
// nothing else.
func TestFencingEpochCommitted(t *testing.T) {
	prov := func(status metav1.ConditionStatus, epoch int64) *infravirtrigaudiov1beta1.Provider {
		p := &infravirtrigaudiov1beta1.Provider{}
		if status != "" {
			meta.SetStatusCondition(&p.Status.Conditions, metav1.Condition{Type: ProviderConditionFencingAuthorityHeld,
				Status: status, Reason: "R"})
		}
		if epoch > 0 {
			p.Status.Fencing = &infravirtrigaudiov1beta1.ProviderFencingStatus{Epoch: epoch}
		}
		return p
	}
	assert.True(t, fencingEpochCommitted(prov(metav1.ConditionTrue, 0), prov(metav1.ConditionFalse, 4)), "held to committed")
	assert.True(t, fencingEpochCommitted(prov("", 0), prov(metav1.ConditionFalse, 4)), "first evaluation")
	assert.True(t, fencingEpochCommitted(prov(metav1.ConditionFalse, 3), prov(metav1.ConditionFalse, 4)), "new term")
	assert.False(t, fencingEpochCommitted(prov(metav1.ConditionFalse, 4), prov(metav1.ConditionFalse, 4)), "unchanged")
	assert.False(t, fencingEpochCommitted(prov(metav1.ConditionFalse, 4), prov(metav1.ConditionTrue, 0)), "held")
	assert.False(t, fencingEpochCommitted(prov("", 0), prov("", 0)), "not a fencing Provider")
	pred := epochCommits()
	assert.True(t, pred.Update(event.UpdateEvent{ObjectOld: prov(metav1.ConditionTrue, 0), ObjectNew: prov(metav1.ConditionFalse, 4)}))
	assert.False(t, pred.Create(event.CreateEvent{Object: prov(metav1.ConditionFalse, 4)}))
}

// heldVM is a VM on Provider ns/p bound to host, held with reason.
func heldVM(name, host, reason string) *infravirtrigaudiov1beta1.VirtualMachine {
	vm := &infravirtrigaudiov1beta1.VirtualMachine{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns", UID: types.UID(name)}}
	vm.Spec.ProviderRef.Name = "p"
	vm.Status.Placement = &infravirtrigaudiov1beta1.PlacementStatus{Host: host}
	k8s.SetReadyCondition(&vm.Status.Conditions, metav1.ConditionFalse, reason, "m", 0)
	return vm
}

// TestOperationHoldWakes: a VM held for a host answer is woken when an
// epoch is committed for its Provider and when its host becomes ready to be
// sent operations; a VM held on another host, or for another reason, is not.
func TestOperationHoldWakes(t *testing.T) {
	ctx := context.Background()
	held := heldVM("held", "h1", k8s.ReasonOperationHostAnswerUnavailable)
	other := heldVM("other-host", "h2", k8s.ReasonOperationHostAnswerUnavailable)
	unrelated := heldVM("unrelated", "h1", k8s.ReasonOperationIntentTampered)
	c := fake.NewClientBuilder().WithScheme(cloudInitScheme(t)).WithObjects(held, other, unrelated).
		WithIndex(&infravirtrigaudiov1beta1.VirtualMachine{}, operationHostHoldIndex, operationHostHoldIndexValues).Build()
	r := &VirtualMachineReconciler{Client: c,
		placementWake: make(chan event.TypedGenericEvent[*infravirtrigaudiov1beta1.VirtualMachine], 4)}
	provider := &infravirtrigaudiov1beta1.Provider{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "ns", UID: "p-uid"}}

	reqs := r.vmsHeldOnProvider(ctx, provider)
	assert.ElementsMatch(t, []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: "ns", Name: "held"}},
		{NamespacedName: types.NamespacedName{Namespace: "ns", Name: "other-host"}}}, reqs)

	r.wakeHostHolds(ctx, provider, "h1")
	require.Len(t, r.placementWake, 1)
	ev := <-r.placementWake
	assert.Equal(t, "held", ev.Object.GetName())
}

// TestHostAnswers_SendReadyHook: the OnSendReady function is called once
// when a host becomes ready to be sent operations (its agent attested in
// the host ledger's session), not while it stays ready, and again after it
// was not.
func TestHostAnswers_SendReadyHook(t *testing.T) {
	ctx := context.Background()
	provider := &infravirtrigaudiov1beta1.Provider{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "ns", UID: "p-uid"}}
	session, store := [16]byte{1}, [16]byte{2}
	h := &HostAnswers{Ledger: &HostLedger{}}
	h.hosts = map[string]*hostAnswerState{hostAnswerKey(provider, "h1"): {hostGrantVersions: []uint32{grantverify.LedgerGrantVersion},
		hostAPIVersion: ledgerAgentAPIVersion, hostSession: session, hostAnswerStore: store}}
	var calls []string
	h.OnSendReady(func(_ context.Context, p *infravirtrigaudiov1beta1.Provider, hostID string) {
		calls = append(calls, p.Name+"/"+hostID)
	})
	h.noteSendReady(ctx, provider, "h1")
	assert.Empty(t, calls, "not attested")
	h.updateLedger(provider, "h1", func(st *hostLedgerState) { st.ready, st.session, st.store = true, session, store })
	h.noteSendReady(ctx, provider, "h1")
	h.noteSendReady(ctx, provider, "h1")
	assert.Equal(t, []string{"p/h1"}, calls, "once on the transition")
	h.updateLedger(provider, "h1", func(st *hostLedgerState) { st.ready = false })
	h.noteSendReady(ctx, provider, "h1")
	h.updateLedger(provider, "h1", func(st *hostLedgerState) { st.ready = true })
	h.noteSendReady(ctx, provider, "h1")
	assert.Equal(t, []string{"p/h1", "p/h1"}, calls, "again after a restart")
}
