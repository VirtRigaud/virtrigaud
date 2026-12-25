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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/k8s"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
)

// runningStub is an identity stub whose host runs every operation of a kind
// in waits for ever.
func runningStub(waits ...contracts.OperationKind) *identityStub {
	stub := newIdentityStub()
	on := map[contracts.OperationKind]bool{}
	for _, k := range waits {
		on[k] = true
	}
	stub.onSend = func(p contracts.PreparedOperation) (contracts.OperationAnswer, error) {
		a := contracts.OperationAnswer{}
		if p.Kind == contracts.OperationKindCreate {
			a.ID = "vm-1"
		}
		if on[p.Kind] {
			a.TaskRef = "task-" + string(p.Kind)
		}
		return a, nil
	}
	stub.onTask = func(string) (contracts.TaskStatus, error) {
		return contracts.TaskStatus{Outcome: contracts.TaskOutcomeRunning}, nil
	}
	return stub
}

// setClock makes r's clock read d after now.
func setClock(r *VirtualMachineReconciler, d time.Duration) {
	r.clock = func() time.Time { return time.Now().Add(d) }
}

func readyMsg(vm *infravirtrigaudiov1beta1.VirtualMachine) string {
	c := k8s.GetCondition(vm.Status.Conditions, k8s.ConditionReady)
	if c == nil {
		return ""
	}
	return c.Message
}

func setForce(t *testing.T, r *VirtualMachineReconciler) {
	t.Helper()
	vm := idVM(t, r)
	if vm.Annotations == nil {
		vm.Annotations = map[string]string{}
	}
	vm.Annotations[forceDeleteAnnotation] = "true"
	require.NoError(t, r.Update(context.Background(), vm))
}

// The bound of each kind, and the Host condition that shortens the wait for an
// operation the Delete comes after. The bounds themselves are checked against
// the agent's deadlines in internal/agent/daemon.
func TestForceReleaseAt(t *testing.T) {
	sent := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	componentsNot := func(at time.Duration, reason string) *infravirtrigaudiov1beta1.Host {
		return &infravirtrigaudiov1beta1.Host{Status: infravirtrigaudiov1beta1.HostStatus{Conditions: []metav1.Condition{{
			Type: infravirtrigaudiov1beta1.HostConditionComponentsReady, Status: metav1.ConditionFalse, Reason: reason,
			LastTransitionTime: metav1.NewTime(sent.Add(at))}}}}
	}
	unhealthy := infravirtrigaudiov1beta1.HostReasonComponentsUnhealthy
	kDelete, kCreate := infravirtrigaudiov1beta1.OperationAttemptKindDelete, infravirtrigaudiov1beta1.OperationAttemptKindCreate
	kOff := infravirtrigaudiov1beta1.OperationAttemptKindPowerOff
	healthy := &infravirtrigaudiov1beta1.Host{}
	for _, tc := range []struct {
		name string
		kind infravirtrigaudiov1beta1.OperationAttemptKind
		host *infravirtrigaudiov1beta1.Host
		want time.Duration
		down bool
	}{
		{"delete", kDelete, nil, ForceReleaseDeleteAfter, false},
		{"delete, host down", kDelete, componentsNot(0, unhealthy), ForceReleaseDeleteAfter, false},
		{"create, host unknown", kCreate, nil, ForceReleaseCap, false},
		{"create, healthy host", kCreate, healthy, ForceReleaseCap, false},
		{"create, another component reason", kCreate,
			componentsNot(0, infravirtrigaudiov1beta1.HostReasonComponentsDigestNotAllowListed), ForceReleaseCap, false},
		{"create, down before the delivery", kCreate, componentsNot(-time.Hour, unhealthy), ForceReleaseHostDownAfter, true},
		{"create, down later", kCreate, componentsNot(time.Hour, unhealthy), time.Hour + ForceReleaseHostDownAfter, true},
		{"create, down just before the cap", kCreate, componentsNot(ForceReleaseCap-time.Minute, unhealthy), ForceReleaseCap, true},
		{"power-off, healthy host", kOff, healthy, sentAttemptDeadline, false},
		{"power-off, down", kOff, componentsNot(0, unhealthy), ForceReleaseHostDownAfter, true},
	} {
		at, down := forceReleaseAt(&infravirtrigaudiov1beta1.OperationAttempt{Kind: tc.kind, LastTransitionTime: metav1.NewTime(sent)}, tc.host)
		assert.Equal(t, sent.Add(tc.want), at.UTC(), tc.name)
		assert.Equal(t, tc.down, down, tc.name)
	}
}

// A Delete its host keeps signing EXECUTING (it waits for a helper that never
// returns): the VM says since when and why its host is not Ready, without a
// status write per reconcile; force-delete says when it is honoured, is not
// honoured before, and then releases the VM as any force-delete does: the
// intent Secret is kept, an event names the VM, and nothing more is sent.
func TestIdentityDelete_ForceReleasesAStillExecutingDelete(t *testing.T) {
	stub := runningStub(contracts.OperationKindDelete)
	r, req := createdIdentityVM(t, stub)
	rec := record.NewFakeRecorder(20)
	r.Recorder = rec
	markDeleted(t, r, nil)
	reconcileN(t, r, req, 2)
	require.Equal(t, k8s.ReasonOperationInProgress, readyReason(idVM(t, r)), "a usual delete")
	sent := len(stub.sent())
	d := findAttempt(idVM(t, r), contracts.OperationKindDelete)
	require.NotNil(t, d)
	honoured := d.LastTransitionTime.Add(ForceReleaseDeleteAfter).UTC().Format(time.RFC3339)

	h := &infravirtrigaudiov1beta1.Host{}
	require.NoError(t, r.Get(context.Background(), types.NamespacedName{Namespace: clusteredNS, Name: "host-alpha"}, h))
	meta.SetStatusCondition(&h.Status.Conditions, metav1.Condition{Type: k8s.ConditionReady, Status: metav1.ConditionFalse,
		Reason: "AgentInventoryNotReady", Message: "not shown", ObservedGeneration: h.Generation})
	require.NoError(t, r.Update(context.Background(), h))

	setClock(r, stillExecutingAfter+time.Second)
	reconcileN(t, r, req, 1)
	vm := idVM(t, r)
	assert.Equal(t, k8s.ReasonOperationStillExecuting, readyReason(vm))
	msg := readyMsg(vm)
	assert.Contains(t, msg, d.LastTransitionTime.UTC().Format(time.RFC3339))
	assert.Contains(t, msg, "AgentInventoryNotReady")
	assert.NotContains(t, msg, "not shown")
	assert.Contains(t, msg, forceDeleteAnnotation+"=true (honoured at "+honoured+")")
	assert.Contains(t, msg, infravirtrigaudiov1beta1.VirtualMachineOrphanOnDeleteAnnotation)
	reconcileN(t, r, req, 2)
	assert.Equal(t, vm.ResourceVersion, idVM(t, r).ResourceVersion, "an unchanged wait writes nothing")

	setForce(t, r)
	setClock(r, ForceReleaseDeleteAfter-time.Minute)
	reconcileN(t, r, req, 1)
	require.False(t, vmGone(t, r), "not before the bound")
	assert.Contains(t, readyMsg(idVM(t, r)), "is set; it is honoured at "+honoured)

	setClock(r, ForceReleaseDeleteAfter+time.Second)
	reconcileN(t, r, req, 1)
	require.True(t, vmGone(t, r))
	assert.Len(t, stub.sent(), sent, "nothing more is sent")
	assert.Zero(t, stub.deletes)
	secrets := intentSecrets(t, r)
	require.Len(t, secrets, 1, "the running Delete's intent is kept")
	assert.Equal(t, intentSecretName(d.OpID), secrets[0].Name)
	assert.Equal(t, 1, countPrefixed(eventsOf(rec.Events), "Warning "+eventReasonVMLeftOnHypervisor))
}

// A force-delete set before the delete is reported at once, not after the
// usual time of a delete.
func TestIdentityDelete_EarlyForceIsVisible(t *testing.T) {
	r, req := createdIdentityVM(t, runningStub(contracts.OperationKindDelete))
	markDeleted(t, r, map[string]string{forceDeleteAnnotation: "true"})
	reconcileN(t, r, req, 2)
	require.False(t, vmGone(t, r))
	vm := idVM(t, r)
	assert.Equal(t, k8s.ReasonOperationStillExecuting, readyReason(vm))
	assert.Contains(t, readyMsg(vm), "it is honoured at ")
}

// A healthy Create that takes 50 minutes (a large image) is not taken for a
// stuck one: a force-delete set meanwhile does not release the VM, whose
// guest nobody would then manage. Once the Create ends, the signed Delete is
// sent and the VM goes with it.
func TestIdentityDelete_ForceWaitsForAHealthyLongCreate(t *testing.T) {
	stub := runningStub(contracts.OperationKindCreate)
	r, req := identityFixture(t, stub)
	reconcileN(t, r, req, 1)
	markDeleted(t, r, map[string]string{forceDeleteAnnotation: "true"})
	c := findAttempt(idVM(t, r), contracts.OperationKindCreate)
	for _, at := range []time.Duration{11 * time.Minute, 30 * time.Minute, 50 * time.Minute} {
		setClock(r, at)
		reconcileN(t, r, req, 1)
		require.False(t, vmGone(t, r), "at %s", at)
	}
	msg := readyMsg(idVM(t, r))
	assert.Contains(t, msg, "the VM's Delete is sent once it ends")
	assert.Contains(t, msg, "it is honoured at "+c.LastTransitionTime.Add(ForceReleaseCap).UTC().Format(time.RFC3339)+", or sooner")
	assert.Contains(t, msg, infravirtrigaudiov1beta1.VirtualMachineOrphanOnDeleteAnnotation+"=true releases the VirtualMachine at once")
	require.Zero(t, countKind(stub, contracts.OperationKindDelete))

	stub.onTask = func(string) (contracts.TaskStatus, error) {
		return contracts.TaskStatus{Outcome: contracts.TaskOutcomeSucceeded, IsCompleted: true}, nil
	}
	reconcileN(t, r, req, 2)
	assert.Equal(t, 1, countKind(stub, contracts.OperationKindDelete), "the signed Delete is sent")
	assert.True(t, vmGone(t, r))
}

// A Create or a power-off that cannot go on because a component of its host
// does not answer is released by force-delete once that has lasted
// ForceReleaseHostDownAfter, and not before.
func TestIdentityDelete_ForceReleasesBehindAStuckOperation(t *testing.T) {
	const downAfter = 15 * time.Minute
	check := func(t *testing.T, r *VirtualMachineReconciler, req ctrl.Request, stub *identityStub) {
		since := time.Now().Add(downAfter).Truncate(time.Second)
		setHostConditions(t, r, func(h *infravirtrigaudiov1beta1.Host) {
			hostCond(h, k8s.ConditionReady, metav1.ConditionFalse, reasonAgentInventoryNotReady)
			h.Status.Conditions = append(h.Status.Conditions, metav1.Condition{Type: infravirtrigaudiov1beta1.HostConditionComponentsReady,
				Status: metav1.ConditionFalse, Reason: infravirtrigaudiov1beta1.HostReasonComponentsUnhealthy,
				LastTransitionTime: metav1.NewTime(since)})
		})
		setClock(r, downAfter+ForceReleaseHostDownAfter-time.Minute)
		reconcileN(t, r, req, 2)
		require.False(t, vmGone(t, r), "not before the bound")
		assert.Contains(t, readyMsg(idVM(t, r)),
			"it is honoured at "+since.Add(ForceReleaseHostDownAfter).UTC().Format(time.RFC3339)+", unless")
		setClock(r, downAfter+ForceReleaseHostDownAfter+time.Second)
		reconcileN(t, r, req, 1)
		assert.True(t, vmGone(t, r))
		assert.Zero(t, countKind(stub, contracts.OperationKindDelete))
	}
	t.Run("create", func(t *testing.T) {
		stub := runningStub(contracts.OperationKindCreate)
		r, req := identityFixture(t, stub)
		reconcileN(t, r, req, 1)
		markDeleted(t, r, map[string]string{forceDeleteAnnotation: "true"})
		check(t, r, req, stub)
	})
	t.Run("power-off", func(t *testing.T) {
		stub := runningStub(contracts.OperationKindPowerOff)
		r, req := createdIdentityVM(t, stub)
		stub.describeResp.PowerState = "On"
		reconcileN(t, r, req, 2)
		require.NotNil(t, findAttempt(idVM(t, r), contracts.OperationKindPowerOff))
		markDeleted(t, r, map[string]string{forceDeleteAnnotation: "true"})
		check(t, r, req, stub)
	})
}

// A Create its healthy host never ends is released at the cap.
func TestIdentityDelete_ForceReleasesACreateAtTheCap(t *testing.T) {
	r, req := identityFixture(t, runningStub(contracts.OperationKindCreate))
	reconcileN(t, r, req, 1)
	markDeleted(t, r, map[string]string{forceDeleteAnnotation: "true"})
	setClock(r, ForceReleaseCap-time.Minute)
	reconcileN(t, r, req, 1)
	require.False(t, vmGone(t, r))
	setClock(r, ForceReleaseCap+time.Second)
	reconcileN(t, r, req, 1)
	assert.True(t, vmGone(t, r))
}

// Orphan-on-delete never waits for a running operation.
func TestIdentityDelete_OrphanReleasesAStillExecutingDelete(t *testing.T) {
	r, req := createdIdentityVM(t, runningStub(contracts.OperationKindDelete))
	markDeleted(t, r, nil)
	reconcileN(t, r, req, 2)
	vm := idVM(t, r)
	vm.Annotations = map[string]string{infravirtrigaudiov1beta1.VirtualMachineOrphanOnDeleteAnnotation: "true"}
	require.NoError(t, r.Update(context.Background(), vm))
	reconcileN(t, r, req, 1)
	assert.True(t, vmGone(t, r))
}

// A new VirtualMachine of the same name, made while the host still runs the
// released one's Delete, is another VM on the wire: another VM UID, binding
// and op_id. The old Delete is never delivered again.
func TestIdentityDelete_SameNameAfterForceRelease(t *testing.T) {
	stub := runningStub(contracts.OperationKindDelete)
	r, req := createdIdentityVM(t, stub)
	markDeleted(t, r, map[string]string{forceDeleteAnnotation: "true"})
	reconcileN(t, r, req, 1)
	old := idVM(t, r)
	setClock(r, ForceReleaseDeleteAfter+time.Second)
	reconcileN(t, r, req, 1)
	require.True(t, vmGone(t, r))
	before := stub.sent()
	r.clock = nil

	vm := clusterVM("vm-id", clusteredNS, "prov-cluster")
	vm.UID = "uid-vm-new"
	vm.Finalizers = []string{infravirtrigaudiov1beta1.VirtualMachineFinalizer}
	vm.Spec.PowerState = infravirtrigaudiov1beta1.PowerStateOff
	require.NoError(t, r.Create(context.Background(), vm))
	reconcileN(t, r, req, 2)
	after := stub.sent()[len(before):]
	require.Len(t, after, 1)
	assert.Equal(t, contracts.OperationKindCreate, after[0].Kind)
	assert.Equal(t, "uid-vm-new", after[0].Identity.VMUID)
	assert.NotEqual(t, bindingIDOf(old), hex.EncodeToString(after[0].Identity.BindingID))
	assert.Equal(t, "vm-1", idVM(t, r).Status.ID)
}
