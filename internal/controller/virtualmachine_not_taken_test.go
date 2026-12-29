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
	"google.golang.org/grpc/codes"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/k8s"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// notTakenAttempt is a delivered Delete without a receipt.
func notTakenAttempt() *infravirtrigaudiov1beta1.OperationAttempt {
	return &infravirtrigaudiov1beta1.OperationAttempt{OpID: "op", Kind: infravirtrigaudiov1beta1.OperationAttemptKindDelete, Attempt: 1,
		HostID: "host-alpha", Phase: infravirtrigaudiov1beta1.OperationAttemptPhaseSent}
}

// The manager says that a host has not taken an operation only on what the
// host signed: a NO_RECORD, and with it a verified Host condition that it
// refuses new operations, or its signed store_busy. A condition alone, a
// NO_RECORD alone, a receipt, a silent host and a Create say nothing.
func TestUnended_NotTaken(t *testing.T) {
	now := time.Now()
	withCond := func(typ, reason string) *infravirtrigaudiov1beta1.Host {
		h := &infravirtrigaudiov1beta1.Host{}
		hostCond(h, typ, metav1.ConditionTrue, reason)
		return h
	}
	failed := &infravirtrigaudiov1beta1.Host{}
	setHostCondition(failed, HostConditionAgentStateDiskPressure, metav1.ConditionUnknown, reasonStateDiskNotMeasured, stateDiskFailedMessage)
	low := withCond(HostConditionAgentStateDiskPressure, reasonStateDiskLow)
	noRecord := func(r *VirtualMachineReconciler) {
		r.attemptAnswers.answered("op", now, true)
		r.attemptAnswers.holdsRecord("op", false)
	}
	busy := func(r *VirtualMachineReconciler) {
		noRecord(r)
		r.attemptAnswers.refusedBusy("op")
	}
	for name, tc := range map[string]struct {
		host   *infravirtrigaudiov1beta1.Host
		signed func(r *VirtualMachineReconciler)
		edit   func(a *infravirtrigaudiov1beta1.OperationAttempt, in *forceFacts)
		want   string // empty: nothing is said
	}{
		"low filesystem": {host: low, signed: noRecord, want: "it refuses new operations because the filesystem of its agent's state " +
			"directory is low on free space (Host condition AgentStateDiskPressure). Free or add space on that filesystem (" +
			"docs/per-host-agent-development.md#free-space-on-the-state-filesystem)"},
		"the measurement fails": {host: failed, signed: noRecord, want: "it refuses new operations because it cannot measure the free " +
			"space of its agent's state directory (Host condition AgentStateDiskPressure). Repair what the agent's log on the host names (" +
			"docs/per-host-agent-development.md#free-space-on-the-state-filesystem)"},
		"full store": {host: withCond(HostConditionAgentStorePressure, reasonStoreFull), signed: noRecord,
			want: "it refuses new operations because its operation store is above its size threshold (Host condition " +
				"AgentStorePressure). Resolve the operations that are open on the host, then re-key the Host (" +
				"docs/per-host-agent-development.md#store-pressure-procedure)"},
		"store_busy, no condition": {host: &infravirtrigaudiov1beta1.Host{}, signed: busy, want: "its operation store takes nothing now " +
			"(store_busy). Look at the Host's conditions AgentStorePressure and AgentStateDiskPressure, and at the agent's log on the " +
			"host, for the cause"},
		"not measured for a quarantine":     {host: withCond(HostConditionAgentStateDiskPressure, reasonStateDiskNotMeasured), signed: busy},
		"the store is not measured":         {host: withCond(HostConditionAgentStorePressure, reasonStoreCapacityNotMeasured), signed: busy},
		"the filesystem is only nearly low": {host: withCond(HostConditionAgentStateDiskPressure, reasonStateDiskNearlyLow), signed: noRecord},
		"NO_RECORD alone":                   {host: &infravirtrigaudiov1beta1.Host{}, signed: noRecord},
		"the condition alone":               {host: low, signed: func(*VirtualMachineReconciler) {}},
		"the host shows a record later": {host: low, signed: func(r *VirtualMachineReconciler) {
			noRecord(r)
			r.attemptAnswers.refusedBusy("op")
			r.attemptAnswers.answered("op", now, false)
			r.attemptAnswers.holdsRecord("op", true)
		}},
		"delivered again since": {host: low, signed: func(r *VirtualMachineReconciler) {
			noRecord(r)
			r.attemptAnswers.delivered("op")
		}},
		"accepted": {host: low, signed: noRecord, edit: func(a *infravirtrigaudiov1beta1.OperationAttempt, _ *forceFacts) {
			a.Phase = infravirtrigaudiov1beta1.OperationAttemptPhaseAccepted
		}},
		"a receipt": {host: low, signed: noRecord, edit: func(a *infravirtrigaudiov1beta1.OperationAttempt, _ *forceFacts) {
			a.Receipt = &infravirtrigaudiov1beta1.OperationAttemptReceipt{}
		}},
		"a Create": {host: low, signed: noRecord, edit: func(a *infravirtrigaudiov1beta1.OperationAttempt, _ *forceFacts) {
			a.Kind = infravirtrigaudiov1beta1.OperationAttemptKindCreate
		}},
		"a silent host": {host: low, signed: noRecord, edit: func(_ *infravirtrigaudiov1beta1.OperationAttempt, in *forceFacts) { in.silentSince = now }},
		"no Host":       {signed: noRecord},
	} {
		t.Run(name, func(t *testing.T) {
			r, a, in := &VirtualMachineReconciler{}, notTakenAttempt(), forceFacts{}
			tc.signed(r)
			if tc.edit != nil {
				tc.edit(a, &in)
			}
			got := r.notTaken(a, in, tc.host)
			if tc.want == "" {
				assert.Empty(t, got)
				return
			}
			assert.Equal(t, tc.want, got.why+". "+got.cure)
		})
	}
}

// The whole message about an operation the host has not taken: it speaks of
// the host's last answer, gives the cure of the cause, warns of both
// annotations instead of offering them, and still says when one that is set is
// honoured.
func TestUnended_NotTakenMessage(t *testing.T) {
	bound := forceTime{at: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
	c := refusalCause{why: "CAUSE", cure: "CURE"}
	const common = ". Its host had not taken it when it last answered: it signed that it holds no record of it, and CAUSE. CURE; the " +
		"deletion goes on by itself once the host takes operations again"
	assert.Equal(t, common+". Do not set virtrigaud.io/force-delete=true or virtrigaud.io/orphan-on-delete=true: either releases the "+
		"VirtualMachine and leaves the VM on its host, running if it runs now and managed by nobody", notTakenMessage(c, bound, false))
	assert.Equal(t, common+". virtrigaud.io/force-delete=true is set; it is honoured at 2026-01-02T03:04:05Z, unless this ends before. "+
		"virtrigaud.io/orphan-on-delete=true releases the VirtualMachine at once. Either release leaves the VM on its host, running if "+
		"it runs now and managed by nobody; to keep it managed, remove virtrigaud.io/force-delete", notTakenMessage(c, bound, true))
}

// refusedDelete is a VM being deleted whose host refused the Delete, signed
// that it holds no record of it, and shows a low state filesystem: the message
// says that the host has not taken it.
func refusedDelete(t *testing.T) (*VirtualMachineReconciler, ctrl.Request, *identityStub) {
	t.Helper()
	stub := newIdentityStub()
	r, req := createdIdentityVM(t, stub)
	stub.onSend = func(contracts.PreparedOperation) (contracts.OperationAnswer, error) {
		return contracts.OperationAnswer{}, grpcReason(codes.ResourceExhausted, "STATE_DISK_LOW")
	}
	setHostConditions(t, r, func(h *infravirtrigaudiov1beta1.Host) {
		hostCond(h, HostConditionAgentStateDiskPressure, metav1.ConditionTrue, reasonStateDiskLow)
	})
	markDeleted(t, r, nil)
	reconcileN(t, r, req, 2)
	setClock(r, stillExecutingAfter+time.Second)
	reconcileN(t, r, req, 1)
	require.Contains(t, readyMsg(idVM(t, r)), "holds no record of it")
	return r, req, stub
}

// What the host signed about an operation is forgotten once it signs that its
// store is quarantined: a poll missed after that does not promise that the
// deletion goes on once there is space.
func TestUnended_NotTakenForgottenOnQuarantine(t *testing.T) {
	r, req, stub := refusedDelete(t)
	stub.signed.host.state = providerv1.AgentState_AGENT_STATE_QUARANTINED
	reconcileN(t, r, req, 1)
	require.Equal(t, k8s.ReasonOperationOutcomeUnknown, readyReason(idVM(t, r)))
	stub.signed.unsigned = true
	reconcileN(t, r, req, 1)
	vm := idVM(t, r)
	require.Equal(t, k8s.ReasonOperationStillExecuting, readyReason(vm))
	assert.NotContains(t, readyMsg(vm), "holds no record of it")
	assert.NotContains(t, readyMsg(vm), "goes on by itself")
}

// Nor does it rest on an answer about an earlier enrolment, whose NO_RECORD is
// not definite, or outlive the host's store.
func TestUnended_NotTakenForgottenOnPredecessorOrRegression(t *testing.T) {
	ctx := context.Background()
	t.Run("predecessor enrolment", func(t *testing.T) {
		r, _, stub := refusedDelete(t)
		vm := idVM(t, r)
		a := findAttempt(vm, contracts.OperationKindDelete)
		require.NotNil(t, a)
		prov := &infravirtrigaudiov1beta1.Provider{}
		require.NoError(t, r.Get(ctx, client.ObjectKey{Namespace: clusteredNS, Name: "prov-cluster"}, prov))
		p, found, err := r.loadIntent(ctx, vm, a.OpID, prov.Namespace)
		require.NoError(t, err)
		require.True(t, found)
		_, _, err = r.driveSigned(ctx, vm, identityAttempt{providerCR: prov, reader: stub}, a, p, true, false)
		require.NoError(t, err)
		assert.False(t, r.attemptAnswers.of(a.OpID).noRecord)
	})
	t.Run("store regressed", func(t *testing.T) {
		r, req, stub := refusedDelete(t)
		a := findAttempt(idVM(t, r), contracts.OperationKindDelete)
		require.NotNil(t, a)
		require.True(t, r.attemptAnswers.of(a.OpID).noRecord)
		stub.signed.host.rollBack(3)
		reconcileN(t, r, req, 1)
		require.Equal(t, k8s.ReasonOperationHostStoreRegressed, readyReason(idVM(t, r)))
		assert.False(t, r.attemptAnswers.of(a.OpID).noRecord)
	})
}
