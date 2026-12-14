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
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/k8s"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
)

// freshnessVM is a VirtualMachine placed on the fixture's host.
func freshnessVM(f *invFixture) *infravirtrigaudiov1beta1.VirtualMachine {
	return &infravirtrigaudiov1beta1.VirtualMachine{
		ObjectMeta: metav1.ObjectMeta{Name: "vm-on-alpha", Namespace: clusteredNS},
		Spec: infravirtrigaudiov1beta1.VirtualMachineSpec{
			ProviderRef: infravirtrigaudiov1beta1.ObjectRef{Name: f.provider.Name},
		},
		Status: infravirtrigaudiov1beta1.VirtualMachineStatus{
			Placement: &infravirtrigaudiov1beta1.PlacementStatus{Host: "host-alpha"},
		},
	}
}

// fixtureEnrolment is the fixture host's current enrolment id.
func fixtureEnrolment(t *testing.T, h *infravirtrigaudiov1beta1.Host) []byte {
	t.Helper()
	require.NotNil(t, h.Status.Agent)
	enrol, err := hex.DecodeString(h.Status.Agent.EnrolmentID)
	require.NoError(t, err)
	return enrol
}

// A host that stops answering keeps AgentAnswerVerified=True only while its
// last verified answer is younger than hostAnswerTTL; then the condition is
// Unknown (AnswerStale) with the last verification's time and outcome in
// its message, written once however many heartbeats fail after; the
// operation gate refuses the host; its VMs are untouched; a verified answer
// makes it True again.
func TestHostAnswerFreshness_StaleIsUnknownThenFreshAgain(t *testing.T) {
	f := newInvFixture(t, testPolicy(t))
	ctx := context.Background()
	vm := freshnessVM(f)
	require.NoError(t, f.r.Create(ctx, vm))
	vmBefore := &infravirtrigaudiov1beta1.VirtualMachine{}
	require.NoError(t, f.r.Get(ctx, types.NamespacedName{Namespace: clusteredNS, Name: vm.Name}, vmBefore))

	// Fresh: True.
	h := f.reconcile(t)
	verified := requireCond(t, h, HostConditionAgentAnswer, metav1.ConditionTrue, reasonHostAnswerVerified)
	require.NotNil(t, h.Status.LastHeartbeatTime)
	lastVerified := h.Status.LastHeartbeatTime.UTC().Format(time.RFC3339)
	enrol := fixtureEnrolment(t, h)
	_, err := f.r.HostAnswers.grantReady(f.provider, "host-alpha", enrol)
	assert.False(t, errors.Is(err, errNoHostAnswer), "a fresh answer is recent enough for the gate: %v", err)

	// The host goes dark. Inside the window the condition stays True (the
	// gate still accepts the answer), and the requeue comes no later than
	// a second after the expiry.
	f.signed.hostErr = contracts.NewRetryableError("getHostInfo: connection refused", nil)
	f.clock.advance(hostAnswerTTL - 10*time.Second)
	res, err := f.r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: clusteredNS, Name: "host-alpha"}})
	require.NoError(t, err)
	assert.LessOrEqual(t, res.RequeueAfter, 11*time.Second, "the next check comes just after the expiry")
	h = f.reconcile(t)
	requireCond(t, h, HostConditionAgentAnswer, metav1.ConditionTrue, reasonHostAnswerVerified)
	requireCond(t, h, k8s.ConditionReady, metav1.ConditionFalse, reasonProviderUnavailable)

	// Past the window: Unknown/AnswerStale, the last verification kept.
	f.clock.advance(11 * time.Second)
	h = f.reconcile(t)
	stale := requireCond(t, h, HostConditionAgentAnswer, metav1.ConditionUnknown, reasonHostAnswerStale)
	assert.Contains(t, stale.Message, "at "+lastVerified, "the time of the last verification is kept")
	assert.Contains(t, stale.Message, verified.Message, "the outcome of the last verification is kept")
	assert.Contains(t, stale.Message, hostAnswerTTL.String())
	assert.Equal(t, verified.ObservedGeneration, stale.ObservedGeneration)
	requireCond(t, h, k8s.ConditionReady, metav1.ConditionFalse, reasonProviderUnavailable)
	_, err = f.r.HostAnswers.grantReady(f.provider, "host-alpha", enrol)
	require.ErrorIs(t, err, errNoHostAnswer, "the operation gate refuses a stale host")

	// Churn: more failing heartbeats, minutes apart, write nothing.
	rv := h.ResourceVersion
	for i := 0; i < 5; i++ {
		f.clock.advance(time.Minute)
		h = f.reconcile(t)
	}
	assert.Equal(t, rv, h.ResourceVersion, "no status write while nothing changes")
	again := requireCond(t, h, HostConditionAgentAnswer, metav1.ConditionUnknown, reasonHostAnswerStale)
	assert.Equal(t, stale.Message, again.Message, "no ticking age in the message")
	assert.True(t, stale.LastTransitionTime.Equal(&again.LastTransitionTime))

	// Nothing touched the host's VM.
	vmAfter := &infravirtrigaudiov1beta1.VirtualMachine{}
	require.NoError(t, f.r.Get(ctx, types.NamespacedName{Namespace: clusteredNS, Name: vm.Name}, vmAfter))
	assert.Equal(t, vmBefore.ResourceVersion, vmAfter.ResourceVersion, "a stale answer never changes a VM")
	assert.True(t, vmAfter.DeletionTimestamp.IsZero())

	// Fresh again: True, and the gate accepts the host's answer again.
	f.signed.hostErr = nil
	f.clock.advance(time.Second)
	h = f.reconcile(t)
	back := requireCond(t, h, HostConditionAgentAnswer, metav1.ConditionTrue, reasonHostAnswerVerified)
	assert.False(t, strings.Contains(back.Message, "last answer verified"))
	_, err = f.r.HostAnswers.grantReady(f.provider, "host-alpha", enrol)
	assert.False(t, errors.Is(err, errNoHostAnswer), "a fresh answer is recent enough for the gate again: %v", err)
}

// A stale condition left by an earlier manager (restart, nothing in memory)
// is expired from status.lastHeartbeatTime alone; a missing heartbeat time
// counts as expired.
func TestExpireAgentAnswer_FromStatusAlone(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	trueCond := metav1.Condition{Type: HostConditionAgentAnswer, Status: metav1.ConditionTrue, Reason: reasonHostAnswerVerified,
		Message: "signed host answer verified (agent state AGENT_STATE_READY, store position 9)"}
	mk := func(hb *time.Time) *infravirtrigaudiov1beta1.Host {
		h := &infravirtrigaudiov1beta1.Host{Status: infravirtrigaudiov1beta1.HostStatus{Conditions: []metav1.Condition{trueCond}}}
		if hb != nil {
			t := metav1.NewTime(*hb)
			h.Status.LastHeartbeatTime = &t
		}
		return h
	}
	fresh := now.Add(-hostAnswerTTL + time.Second)
	h := mk(&fresh)
	expireAgentAnswer(h, now)
	assert.Equal(t, metav1.ConditionTrue, h.Status.Conditions[0].Status, "inside the window")
	assert.Equal(t, 2*time.Second, untilAgentAnswerExpiry(h, now, hostHeartbeatInterval))
	assert.Equal(t, time.Second, untilAgentAnswerExpiry(h, now, time.Second), "a shorter requeue is kept")

	old := now.Add(-hostAnswerTTL - time.Second)
	h = mk(&old)
	expireAgentAnswer(h, now)
	c := h.Status.Conditions[0]
	assert.Equal(t, metav1.ConditionUnknown, c.Status)
	assert.Equal(t, reasonHostAnswerStale, c.Reason)
	assert.Contains(t, c.Message, old.Format(time.RFC3339))
	assert.Contains(t, c.Message, trueCond.Message)
	assert.Equal(t, hostHeartbeatInterval, untilAgentAnswerExpiry(h, now, hostHeartbeatInterval), "no cap once not True")

	h = mk(nil)
	expireAgentAnswer(h, now)
	assert.Equal(t, metav1.ConditionUnknown, h.Status.Conditions[0].Status)
	assert.Contains(t, h.Status.Conditions[0].Message, "at an unknown time")

	// False and Unknown are left as they are.
	for _, st := range []metav1.ConditionStatus{metav1.ConditionFalse, metav1.ConditionUnknown} {
		h = mk(&old)
		h.Status.Conditions[0].Status, h.Status.Conditions[0].Message = st, "kept"
		expireAgentAnswer(h, now)
		assert.Equal(t, st, h.Status.Conditions[0].Status)
		assert.Equal(t, "kept", h.Status.Conditions[0].Message)
	}
}

// A manager without per-host agent enrolment does not keep a True left by
// one that had it: its heartbeat stays fresh, so the condition would never
// expire.
func TestHostAnswerFreshness_NoEnrolmentLeavesNoTrue(t *testing.T) {
	f := newInvFixture(t, testPolicy(t))
	h := f.reconcile(t)
	requireCond(t, h, HostConditionAgentAnswer, metav1.ConditionTrue, reasonHostAnswerVerified)
	f.r.HostAnswers = nil
	h = f.reconcile(t)
	requireCond(t, h, HostConditionAgentAnswer, metav1.ConditionFalse, reasonHostAnswerMissing)
}

// A Host whose Provider no longer requires operation identity (its
// providerRef repointed, or the Provider recreated as another type) does not
// keep a True: its plain heartbeat stays fresh, so it would never expire.
// The condition is set False rather than removed, as for a manager without
// enrolment and a Host that is not polled.
func TestHostAnswerFreshness_ProviderWithoutIdentityLeavesNoTrue(t *testing.T) {
	f := newInvFixture(t, testPolicy(t))
	ctx := context.Background()
	h := f.reconcile(t)
	requireCond(t, h, HostConditionAgentAnswer, metav1.ConditionTrue, reasonHostAnswerVerified)

	p := &infravirtrigaudiov1beta1.Provider{}
	require.NoError(t, f.r.Get(ctx, types.NamespacedName{Namespace: f.provider.Namespace, Name: f.provider.Name}, p))
	p.Spec.Type = infravirtrigaudiov1beta1.ProviderTypeLibvirt
	require.NoError(t, f.r.Update(ctx, p))
	require.False(t, identityRequired(p))

	f.clock.advance(time.Second)
	h = f.reconcile(t)
	c := requireCond(t, h, HostConditionAgentAnswer, metav1.ConditionFalse, reasonHostAnswerMissing)
	assert.Contains(t, c.Message, "does not require operation identity")
	rv := h.ResourceVersion
	f.clock.advance(hostAnswerTTL)
	h = f.reconcile(t)
	requireCond(t, h, HostConditionAgentAnswer, metav1.ConditionFalse, reasonHostAnswerMissing)
	assert.NotEqual(t, rv, h.ResourceVersion, "the heartbeat itself still writes (lastHeartbeatTime)")
}
