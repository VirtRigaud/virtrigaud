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
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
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

// The force bound is the agent's step deadline: no healthy step runs longer.
func TestForceReleaseBoundIsTheStepDeadline(t *testing.T) {
	assert.Equal(t, opstore.DefaultStepDeadline, forceReleaseExecutingAfter)
	assert.Less(t, stillExecutingAfter, forceReleaseExecutingAfter)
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
	honoured := d.LastTransitionTime.Add(forceReleaseExecutingAfter).UTC().Format(time.RFC3339)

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
	assert.Contains(t, msg, forceDeleteAnnotation+"=true (honoured from "+honoured+")")
	assert.Contains(t, msg, infravirtrigaudiov1beta1.VirtualMachineOrphanOnDeleteAnnotation)
	reconcileN(t, r, req, 2)
	assert.Equal(t, vm.ResourceVersion, idVM(t, r).ResourceVersion, "an unchanged wait writes nothing")

	setForce(t, r)
	setClock(r, forceReleaseExecutingAfter-time.Minute)
	reconcileN(t, r, req, 1)
	require.False(t, vmGone(t, r), "not before the bound")
	assert.Contains(t, readyMsg(idVM(t, r)), "is set; it is honoured at "+honoured)

	setClock(r, forceReleaseExecutingAfter+time.Second)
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

// A Delete waits for another operation in flight. One its host never ends
// (a Create, or a power-off) is released by force-delete under the same bound.
func TestIdentityDelete_ForceReleasesBehindAnotherOperation(t *testing.T) {
	t.Run("create", func(t *testing.T) {
		stub := runningStub(contracts.OperationKindCreate)
		r, req := identityFixture(t, stub)
		reconcileN(t, r, req, 1)
		markDeleted(t, r, map[string]string{forceDeleteAnnotation: "true"})
		assertForceBound(t, r, req)
		assert.Zero(t, countKind(stub, contracts.OperationKindDelete))
	})
	t.Run("power-off", func(t *testing.T) {
		stub := runningStub(contracts.OperationKindPowerOff)
		r, req := createdIdentityVM(t, stub)
		stub.describeResp.PowerState = "On"
		reconcileN(t, r, req, 2)
		require.NotNil(t, findAttempt(idVM(t, r), contracts.OperationKindPowerOff))
		markDeleted(t, r, map[string]string{forceDeleteAnnotation: "true"})
		assertForceBound(t, r, req)
	})
}

// assertForceBound checks that the VM being force-deleted is released at the
// bound and not before.
func assertForceBound(t *testing.T, r *VirtualMachineReconciler, req ctrl.Request) {
	t.Helper()
	setClock(r, forceReleaseExecutingAfter-time.Minute)
	reconcileN(t, r, req, 2)
	require.False(t, vmGone(t, r), "not before the bound")
	require.NotNil(t, inFlightAttempt(idVM(t, r)))
	setClock(r, forceReleaseExecutingAfter+time.Second)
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
	setClock(r, forceReleaseExecutingAfter+time.Second)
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
