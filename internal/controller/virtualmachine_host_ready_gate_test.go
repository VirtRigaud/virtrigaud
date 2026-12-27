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
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
)

// The power-on (and first Create) of a VM of a Provider whose type runs a
// per-host agent waits until its Host is Ready (virtualmachine_host_ready_gate.go).

const gateHost = "host-alpha"

// getGateHost reads the fixture's Host.
func getGateHost(t *testing.T, r *VirtualMachineReconciler) *infravirtrigaudiov1beta1.Host {
	t.Helper()
	h := &infravirtrigaudiov1beta1.Host{}
	require.NoError(t, r.Get(context.Background(), types.NamespacedName{Namespace: clusteredNS, Name: gateHost}, h))
	return h
}

// setHostConditions edits the fixture Host's status as the Host controller
// would write it.
func setHostConditions(t *testing.T, r *VirtualMachineReconciler, edit func(h *infravirtrigaudiov1beta1.Host)) {
	t.Helper()
	h := getGateHost(t, r)
	edit(h)
	require.NoError(t, r.Update(context.Background(), h))
}

// hostCond sets condition typ of h, for h's current generation.
func hostCond(h *infravirtrigaudiov1beta1.Host, typ string, status metav1.ConditionStatus, reason string) {
	meta.SetStatusCondition(&h.Status.Conditions, metav1.Condition{Type: typ, Status: status, Reason: reason,
		Message: "test", ObservedGeneration: h.Generation})
}

// recovering is the Host after a power loss as the incident showed it: Ready
// False, storage recovering, components not verified yet.
func recovering(h *infravirtrigaudiov1beta1.Host) {
	h.Status.Health = infravirtrigaudiov1beta1.HostHealthNotReady
	hostCond(h, k8s.ConditionReady, metav1.ConditionFalse, reasonAgentInventoryNotReady)
	hostCond(h, infravirtrigaudiov1beta1.HostConditionStorageReady, metav1.ConditionFalse, "RECOVERING")
	hostCond(h, infravirtrigaudiov1beta1.HostConditionComponentsReady, metav1.ConditionFalse, "ComponentsNotVerified")
}

// recovered is the same Host once the manager verified it again.
func recovered(h *infravirtrigaudiov1beta1.Host) {
	h.Status.Health = infravirtrigaudiov1beta1.HostHealthReady
	hostCond(h, k8s.ConditionReady, metav1.ConditionTrue, reasonHostReady)
	hostCond(h, infravirtrigaudiov1beta1.HostConditionStorageReady, metav1.ConditionTrue, infravirtrigaudiov1beta1.HostReasonStoragePoolsReady)
	hostCond(h, infravirtrigaudiov1beta1.HostConditionComponentsReady, metav1.ConditionTrue, "ComponentsReady")
}

// countKind counts the stub's sends of kind.
func countKind(stub *identityStub, kind contracts.OperationKind) int {
	n := 0
	for _, k := range sentKinds(stub) {
		if k == kind {
			n++
		}
	}
	return n
}

// The recovery power-on of the incident: the VM is observed Off, its spec
// asks for On, and its Host is back but not Ready. Nothing is sent, the VM
// says why on a constant condition, and the status is not rewritten while
// the Host's state holds. Once the Host is Ready the woken reconcile sends
// the PowerOn.
func TestHostReadyGate_PowerOnHeldUntilHostReady(t *testing.T) {
	stub := newIdentityStub()
	r, req := createdIdentityVM(t, stub)
	stub.describeResp.PowerState = "Off"
	setHostConditions(t, r, recovering)
	setVMSpec(t, r, func(vm *infravirtrigaudiov1beta1.VirtualMachine) {
		vm.Spec.PowerState = infravirtrigaudiov1beta1.PowerStateOn
	})

	res := reconcileN(t, r, req, 1)
	assert.Equal(t, hostReadyRecheckInterval, res.RequeueAfter, "a bounded requeue, not a hot loop")
	assert.Zero(t, countKind(stub, contracts.OperationKindPowerOn), "nothing is sent to a host that is not Ready")
	assert.Empty(t, stub.powerRefs, "no unsigned Power either")
	vm := idVM(t, r)
	c := meta.FindStatusCondition(vm.Status.Conditions, k8s.ConditionReady)
	require.NotNil(t, c)
	assert.Equal(t, metav1.ConditionFalse, c.Status)
	assert.Equal(t, k8s.ReasonWaitingForHostReady, c.Reason)
	assert.Contains(t, c.Message, gateHost)
	assert.Contains(t, c.Message, "power-on")
	assert.Equal(t, vm.Generation, c.ObservedGeneration)
	assert.Nil(t, findAttempt(vm, contracts.OperationKindPowerOn), "no attempt is recorded")
	assert.Equal(t, []string{clusteredNS + "/" + gateHost}, hostReadyWaiterIndexValue(vm), "indexed for the Host wake")

	// The hold is idempotent: the same message, so the same status.
	rv := vm.ResourceVersion
	reconcileN(t, r, req, 1)
	assert.Equal(t, rv, idVM(t, r).ResourceVersion, "a repeated hold writes nothing")

	// The Host becomes Ready: the watch maps it to this VM, and its
	// reconcile sends the PowerOn.
	old := getGateHost(t, r)
	setHostConditions(t, r, recovered)
	now := getGateHost(t, r)
	assert.True(t, hostWakes().Update(event.UpdateEvent{ObjectOld: old, ObjectNew: now}))
	reconcileN(t, r, req, 1)
	assert.Equal(t, 1, countKind(stub, contracts.OperationKindPowerOn), "sent once the Host is Ready")
	assert.NotEqual(t, k8s.ReasonWaitingForHostReady, readyReason(idVM(t, r)))
	assert.Nil(t, hostReadyWaiterIndexValue(idVM(t, r)), "no longer indexed as a waiter")
}

// Each part of "Ready" holds a power-on on its own: Ready not True, Ready
// True for an older generation, StorageReady not True (which Ready does not
// fold in), ComponentsReady not True. An absent StorageReady or
// ComponentsReady (an older agent, no local storage) does not hold.
func TestHostReadyGate_ReadinessParts(t *testing.T) {
	cases := map[string]struct {
		edit func(h *infravirtrigaudiov1beta1.Host)
		held bool
	}{
		"Ready True, nothing else reported": {func(h *infravirtrigaudiov1beta1.Host) {}, false},
		"all True":                          {recovered, false},
		"Ready False": {func(h *infravirtrigaudiov1beta1.Host) {
			hostCond(h, k8s.ConditionReady, metav1.ConditionFalse, reasonHostNotReady)
		}, true},
		"Ready Unknown": {func(h *infravirtrigaudiov1beta1.Host) {
			hostCond(h, k8s.ConditionReady, metav1.ConditionUnknown, reasonHostHealthUnknown)
		}, true},
		"Ready absent": {func(h *infravirtrigaudiov1beta1.Host) {
			meta.RemoveStatusCondition(&h.Status.Conditions, k8s.ConditionReady)
		}, true},
		"Ready True for an older generation": {func(h *infravirtrigaudiov1beta1.Host) {
			h.Status.Conditions[0].ObservedGeneration = h.Generation - 1
		}, true},
		"StorageReady False (recovering)": {func(h *infravirtrigaudiov1beta1.Host) {
			hostCond(h, infravirtrigaudiov1beta1.HostConditionStorageReady, metav1.ConditionFalse, "RECOVERING")
		}, true},
		"StorageReady Unknown (stale)": {func(h *infravirtrigaudiov1beta1.Host) {
			hostCond(h, infravirtrigaudiov1beta1.HostConditionStorageReady, metav1.ConditionUnknown, infravirtrigaudiov1beta1.HostReasonStorageStale)
		}, true},
		"ComponentsReady False": {func(h *infravirtrigaudiov1beta1.Host) {
			hostCond(h, infravirtrigaudiov1beta1.HostConditionComponentsReady, metav1.ConditionFalse, "ComponentsNotVerified")
		}, true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			h := readyHost(gateHost, clusteredNS, "pool-a", "prov-cluster")
			h.Generation = 3
			h.Status.Conditions[0].ObservedGeneration = 3
			tc.edit(h)
			assert.Equal(t, !tc.held, hostReadyForPowerOn(h), hostNotReadyCause(h))
		})
	}
	assert.False(t, hostReadyForPowerOn(nil))
	assert.NotEmpty(t, hostNotReadyCause(nil), "a missing Host is not Ready")
}

// Power-off, graceful shutdown and delete are never held by the gate:
// operators must always be able to stop or remove a VM on a degraded host.
func TestHostReadyGate_StopAndDeleteNotHeld(t *testing.T) {
	for _, tc := range []struct {
		desired infravirtrigaudiov1beta1.PowerState
		kind    contracts.OperationKind
	}{
		{infravirtrigaudiov1beta1.PowerStateOff, contracts.OperationKindPowerOff},
		{infravirtrigaudiov1beta1.PowerStateOffGraceful, contracts.OperationKindShutdownGraceful},
	} {
		t.Run(string(tc.kind), func(t *testing.T) {
			stub := newIdentityStub()
			r, req := createdIdentityVM(t, stub)
			stub.describeResp.PowerState = "On"
			setHostConditions(t, r, recovering)
			setVMSpec(t, r, func(vm *infravirtrigaudiov1beta1.VirtualMachine) { vm.Spec.PowerState = tc.desired })
			reconcileN(t, r, req, 1)
			assert.Equal(t, 1, countKind(stub, tc.kind), "sent to a host that is not Ready")
			assert.NotEqual(t, k8s.ReasonWaitingForHostReady, readyReason(idVM(t, r)))
		})
	}
	t.Run("Delete", func(t *testing.T) {
		stub := newIdentityStub()
		r, req := createdIdentityVM(t, stub)
		setHostConditions(t, r, recovering)
		markDeleted(t, r, nil)
		reconcileN(t, r, req, 2)
		assert.Equal(t, 1, countKind(stub, contracts.OperationKindDelete), "sent to a host that is not Ready")
		assert.True(t, vmGone(t, r), "released once the Delete Succeeded")
	})
}

// A Provider whose type runs no per-host agent is unchanged: its power-on is
// sent whatever its Host's conditions say.
func TestHostReadyGate_NonAgentProvidersUnaffected(t *testing.T) {
	for _, tc := range []struct {
		name     string
		typ      infravirtrigaudiov1beta1.ProviderType
		topology string
	}{
		{"libvirt cluster", infravirtrigaudiov1beta1.ProviderTypeLibvirt, infravirtrigaudiov1beta1.ProviderTopologyCluster},
		{"vsphere", infravirtrigaudiov1beta1.ProviderTypeVSphere, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := newIdentityStub()
			stub.caps = contracts.Capabilities{SupportsListOwnerFilter: true}
			r, req := identityFixture(t, stub)
			p := &infravirtrigaudiov1beta1.Provider{}
			require.NoError(t, r.Get(context.Background(), types.NamespacedName{Namespace: clusteredNS, Name: "prov-cluster"}, p))
			p.Spec.Type, p.Spec.Topology = tc.typ, tc.topology
			require.NoError(t, r.Update(context.Background(), p))
			reconcileN(t, r, req, 2)

			setHostConditions(t, r, recovering)
			stub.describeResp.PowerState = "Off"
			setVMSpec(t, r, func(vm *infravirtrigaudiov1beta1.VirtualMachine) {
				vm.Spec.PowerState = infravirtrigaudiov1beta1.PowerStateOn
			})
			reconcileN(t, r, req, 1)
			assert.NotEmpty(t, stub.powerRefs, "the power-on is sent, as before")
			assert.NotEqual(t, k8s.ReasonWaitingForHostReady, readyReason(idVM(t, r)))
		})
	}
	assert.False(t, agentHostGateApplies(nil))
}

// A Create retried on its pending host (chosen while the host was Ready, the
// host lost power since) is held there until the host is Ready again; it is
// neither sent nor re-scheduled.
func TestHostReadyGate_PendingCreateHeldUntilHostReady(t *testing.T) {
	stub := newIdentityStub()
	r, req := identityFixture(t, stub)
	// The first reconcile records the pending host; the Create send fails
	// as unreachable, so the VM stays pending on host-alpha.
	stub.onSend = func(contracts.PreparedOperation) (contracts.OperationAnswer, error) {
		return contracts.OperationAnswer{}, &contracts.ProviderError{Type: contracts.ErrorTypeUnavailable, Message: "host down"}
	}
	reconcileN(t, r, req, 1)
	vm := idVM(t, r)
	require.Equal(t, gateHost, pendingHost(vm), "the pending host is recorded")
	require.Empty(t, vm.Status.ID)
	before := countKind(stub, contracts.OperationKindCreate)

	setHostConditions(t, r, recovering)
	stub.onSend = nil
	res := reconcileN(t, r, req, 3)
	vm = idVM(t, r)
	assert.Equal(t, hostReadyRecheckInterval, res.RequeueAfter)
	assert.Equal(t, before, countKind(stub, contracts.OperationKindCreate), "no Create is sent to a host that is not Ready")
	assert.Equal(t, k8s.ReasonWaitingForHostReady, readyReason(vm))
	assert.Equal(t, gateHost, pendingHost(vm), "the pending host is kept: the VM is not re-scheduled")
	assert.Equal(t, []string{clusteredNS + "/" + gateHost}, hostReadyWaiterIndexValue(vm))

	a := findAttempt(vm, contracts.OperationKindCreate)
	require.NotNil(t, a)
	assert.Equal(t, int64(1), a.Attempt, "the in-flight attempt is kept: its redelivery is what waits")

	setHostConditions(t, r, recovered)
	reconcileN(t, r, req, 3)
	assert.Equal(t, "vm-1", idVM(t, r).Status.ID, "created once the host is Ready")
	assert.Equal(t, int64(1), findAttempt(idVM(t, r), contracts.OperationKindCreate).Attempt, "by the same attempt")
}

// The Host watch wakes only the VMs held for that Host, and only once it is
// Ready; a Ready condition catching up with a new generation is a wake too.
func TestHostReadyGate_WakeMapsHeldVMsOfTheHost(t *testing.T) {
	held := func(name, ns, host string) *infravirtrigaudiov1beta1.VirtualMachine {
		vm := clusterVM(name, ns, "prov-cluster")
		vm.Status.Placement = &infravirtrigaudiov1beta1.PlacementStatus{Host: host}
		vm.Status.Conditions = []metav1.Condition{{Type: k8s.ConditionReady, Status: metav1.ConditionFalse,
			Reason: k8s.ReasonWaitingForHostReady, Message: "m", LastTransitionTime: metav1.Now()}}
		return vm
	}
	notHeld := clusterVM("running", clusteredNS, "prov-cluster")
	notHeld.Status.Placement = &infravirtrigaudiov1beta1.PlacementStatus{Host: gateHost}
	pending := held("pending", clusteredNS, "")
	pending.Status.Placement = &infravirtrigaudiov1beta1.PlacementStatus{PendingHost: gateHost}
	fc := fake.NewClientBuilder().WithScheme(coverageTestScheme(t)).
		WithObjects(held("a", clusteredNS, gateHost), held("b", clusteredNS, "host-beta"), held("c", "other-ns", gateHost),
			notHeld, pending).
		WithIndex(&infravirtrigaudiov1beta1.VirtualMachine{}, placementWaiterIndex, placementWaiterIndexValue).
		WithIndex(&infravirtrigaudiov1beta1.VirtualMachine{}, hostReadyWaiterIndex, hostReadyWaiterIndexValue).
		Build()
	r := &VirtualMachineReconciler{Client: fc, Scheme: fc.Scheme()}

	h := readyHost(gateHost, clusteredNS, "pool-a", "prov-cluster")
	got := r.vmsToWakeForHost(context.Background(), h)
	assert.ElementsMatch(t, []reconcile.Request{
		{NamespacedName: types.NamespacedName{Namespace: clusteredNS, Name: "a"}},
		{NamespacedName: types.NamespacedName{Namespace: clusteredNS, Name: "pending"}},
	}, got, "only this Host's held VMs (VM c's Provider is in another namespace)")

	notReady := h.DeepCopy()
	recovering(notReady)
	assert.Empty(t, r.vmsToWakeForHost(context.Background(), notReady), "a Host that is not Ready wakes none")

	// The predicate: Ready catching up with a new generation.
	oldH := h.DeepCopy()
	oldH.Generation = 2
	oldH.Status.Conditions[0].ObservedGeneration = 1
	newH := oldH.DeepCopy()
	newH.Status.Conditions[0].ObservedGeneration = 2
	assert.True(t, hostWakes().Update(event.UpdateEvent{ObjectOld: oldH, ObjectNew: newH}))
	assert.False(t, hostWakes().Update(event.UpdateEvent{ObjectOld: newH, ObjectNew: newH.DeepCopy()}), "a heartbeat wakes nothing")
	assert.False(t, hostBecameReady(newH, notReady))
}

// A pending Create that no attempt carries yet (recorded by an earlier
// manager instance, say) reaches createVMOn's pending-host branch: it is held
// there, nothing is built or sent, and it is created once the host is Ready.
func TestHostReadyGate_PendingCreateWithoutAttemptHeld(t *testing.T) {
	stub := newIdentityStub()
	r, req := identityFixture(t, stub)
	vm := idVM(t, r)
	vm.Status.Placement = &infravirtrigaudiov1beta1.PlacementStatus{PendingHost: gateHost}
	require.NoError(t, r.Status().Update(context.Background(), vm))
	setHostConditions(t, r, recovering)

	reconcileN(t, r, req, 2)
	vm = idVM(t, r)
	assert.Empty(t, stub.builds, "no attempt is built")
	assert.Empty(t, stub.sent(), "nothing is sent")
	assert.Equal(t, k8s.ReasonWaitingForHostReady, readyReason(vm))
	assert.Contains(t, meta.FindStatusCondition(vm.Status.Conditions, k8s.ConditionReady).Message, "create")
	assert.Equal(t, gateHost, pendingHost(vm))

	setHostConditions(t, r, recovered)
	reconcileN(t, r, req, 2)
	assert.Equal(t, "vm-1", idVM(t, r).Status.ID, "created once the host is Ready")
}

// A PowerOn attempt whose delivery was lost (the host signs NO_RECORD) is
// delivered again only once the host is Ready: the same op_id, no new attempt.
func TestHostReadyGate_PowerOnRedeliveryHeld(t *testing.T) {
	stub := newIdentityStub()
	r, req := createdIdentityVM(t, stub)
	stub.describeResp.PowerState = "Off"
	stub.onSend = func(p contracts.PreparedOperation) (contracts.OperationAnswer, error) {
		if p.Kind == contracts.OperationKindPowerOn {
			return contracts.OperationAnswer{}, &contracts.ProviderError{Type: contracts.ErrorTypeUnavailable, Message: "host down"}
		}
		return contracts.OperationAnswer{ID: "vm-1"}, nil
	}
	setVMSpec(t, r, func(vm *infravirtrigaudiov1beta1.VirtualMachine) {
		vm.Spec.PowerState = infravirtrigaudiov1beta1.PowerStateOn
	})
	reconcileN(t, r, req, 1)
	require.Equal(t, 1, countKind(stub, contracts.OperationKindPowerOn), "the first delivery, host Ready")
	a := findAttempt(idVM(t, r), contracts.OperationKindPowerOn)
	require.NotNil(t, a)
	require.NotEqual(t, infravirtrigaudiov1beta1.OperationAttemptPhaseTerminal, a.Phase, "in flight")

	setHostConditions(t, r, recovering)
	stub.onSend = nil
	reconcileN(t, r, req, 2)
	assert.Equal(t, 1, countKind(stub, contracts.OperationKindPowerOn), "not delivered again while the host is not Ready")
	assert.Equal(t, k8s.ReasonWaitingForHostReady, readyReason(idVM(t, r)))

	setHostConditions(t, r, recovered)
	reconcileN(t, r, req, 1)
	require.Equal(t, 2, countKind(stub, contracts.OperationKindPowerOn), "delivered again once the host is Ready")
	sends := stub.sent()
	assert.Equal(t, sends[1].Identity.OpID, sends[len(sends)-1].Identity.OpID, "the same op_id")
	assert.Equal(t, int64(1), findAttempt(idVM(t, r), contracts.OperationKindPowerOn).Attempt, "no new attempt")
}

// heldPowerOnRedelivery leaves the fixture VM with a PowerOn attempt in
// flight whose delivery was lost (the host signs NO_RECORD) and whose
// redelivery is held because the host is not Ready.
func heldPowerOnRedelivery(t *testing.T) (*VirtualMachineReconciler, *identityStub, reconcile.Request) {
	t.Helper()
	stub := newIdentityStub()
	r, req := createdIdentityVM(t, stub)
	stub.describeResp.PowerState = "Off"
	stub.onSend = func(p contracts.PreparedOperation) (contracts.OperationAnswer, error) {
		if p.Kind == contracts.OperationKindPowerOn {
			return contracts.OperationAnswer{}, &contracts.ProviderError{Type: contracts.ErrorTypeUnavailable, Message: "host down"}
		}
		return contracts.OperationAnswer{ID: "vm-1"}, nil
	}
	setVMSpec(t, r, func(vm *infravirtrigaudiov1beta1.VirtualMachine) {
		vm.Spec.PowerState = infravirtrigaudiov1beta1.PowerStateOn
	})
	reconcileN(t, r, req, 1)
	setHostConditions(t, r, recovering)
	stub.onSend = nil
	reconcileN(t, r, req, 2)
	require.Equal(t, 1, countKind(stub, contracts.OperationKindPowerOn))
	require.Equal(t, k8s.ReasonWaitingForHostReady, readyReason(idVM(t, r)))
	a := findAttempt(idVM(t, r), contracts.OperationKindPowerOn)
	require.NotNil(t, a)
	require.NotEqual(t, infravirtrigaudiov1beta1.OperationAttemptPhaseTerminal, a.Phase, "in flight, held")
	return r, stub, req
}

// A Delete is not held behind a PowerOn whose redelivery waits for the
// host: it supersedes it (never delivered again) and the signed Delete is
// sent to the host that is not Ready.
func TestHostReadyGate_DeleteSupersedesHeldPowerOn(t *testing.T) {
	r, stub, req := heldPowerOnRedelivery(t)
	markDeleted(t, r, nil)
	reconcileN(t, r, req, 4)
	assert.Equal(t, 1, countKind(stub, contracts.OperationKindDelete), "the Delete is sent")
	assert.True(t, vmGone(t, r), "released once the Delete Succeeded")
	assert.Equal(t, 1, countKind(stub, contracts.OperationKindPowerOn), "the held PowerOn is never delivered again")
}

// Force-delete sends the Delete of a VM whose PowerOn redelivery is held, and
// releases one whose Create redelivery is once its host signed for a while that
// it holds nothing of it.
func TestHostReadyGate_ForceDeleteReleasesHeldRedelivery(t *testing.T) {
	t.Run("PowerOn", func(t *testing.T) {
		r, stub, req := heldPowerOnRedelivery(t)
		markDeleted(t, r, map[string]string{forceDeleteAnnotation: "true"})
		reconcileN(t, r, req, 2)
		assert.True(t, vmGone(t, r), "force-delete releases it")
		assert.Equal(t, 1, countKind(stub, contracts.OperationKindPowerOn), "the held PowerOn is never delivered again")
	})
	t.Run("Create", func(t *testing.T) {
		stub := newIdentityStub()
		r, req := identityFixture(t, stub)
		stub.onSend = func(contracts.PreparedOperation) (contracts.OperationAnswer, error) {
			return contracts.OperationAnswer{}, &contracts.ProviderError{Type: contracts.ErrorTypeUnavailable, Message: "host down"}
		}
		reconcileN(t, r, req, 1)
		require.Equal(t, gateHost, pendingHost(idVM(t, r)))
		setHostConditions(t, r, recovering)
		stub.onSend = nil
		reconcileN(t, r, req, 1)
		require.Equal(t, k8s.ReasonWaitingForHostReady, readyReason(idVM(t, r)))
		creates := countKind(stub, contracts.OperationKindCreate)

		markDeleted(t, r, nil)
		reconcileN(t, r, req, 2)
		assert.False(t, vmGone(t, r), "a plain Delete waits for a Create in flight, as before")
		assert.Equal(t, creates, countKind(stub, contracts.OperationKindCreate), "and the Create is not delivered to the host")

		setVMSpec(t, r, func(vm *infravirtrigaudiov1beta1.VirtualMachine) {
			vm.Annotations[forceDeleteAnnotation] = "true"
		})
		waits(t, r, req)
		waitsUntil(t, r, req, ForceReleaseDeleteAfter)
		assert.Equal(t, creates, countKind(stub, contracts.OperationKindCreate))
	})
}

// A spec that no longer asks the VM to run while its PowerOn redelivery is
// held supersedes that PowerOn: it is never delivered, not even once the
// host is Ready, the power-off the spec asks for is sent at once, and a later
// power-on is a new attempt.
func TestHostReadyGate_SpecOffSupersedesHeldPowerOn(t *testing.T) {
	t.Run("observed off", func(t *testing.T) {
		r, stub, req := heldPowerOnRedelivery(t)
		setVMSpec(t, r, func(vm *infravirtrigaudiov1beta1.VirtualMachine) {
			vm.Spec.PowerState = infravirtrigaudiov1beta1.PowerStateOff
		})
		reconcileN(t, r, req, 3)
		a := findAttempt(idVM(t, r), contracts.OperationKindPowerOn)
		require.NotNil(t, a)
		assert.Equal(t, infravirtrigaudiov1beta1.OperationAttemptOutcomeSuperseded, a.Outcome)
		assert.NotEqual(t, k8s.ReasonWaitingForHostReady, readyReason(idVM(t, r)), "nothing waits any more")

		setHostConditions(t, r, recovered)
		reconcileN(t, r, req, 3)
		assert.Equal(t, 1, countKind(stub, contracts.OperationKindPowerOn), "the superseded PowerOn is never delivered")

		// A later power-on is a new attempt.
		setVMSpec(t, r, func(vm *infravirtrigaudiov1beta1.VirtualMachine) {
			vm.Spec.PowerState = infravirtrigaudiov1beta1.PowerStateOn
		})
		reconcileN(t, r, req, 1)
		assert.Equal(t, 2, countKind(stub, contracts.OperationKindPowerOn))
		sends := stub.sent()
		assert.NotEqual(t, sends[1].Identity.OpID, sends[len(sends)-1].Identity.OpID, "a new op_id")
		assert.Equal(t, int64(2), findAttempt(idVM(t, r), contracts.OperationKindPowerOn).Attempt)
	})
	t.Run("observed on", func(t *testing.T) {
		r, stub, req := heldPowerOnRedelivery(t)
		stub.describeResp.PowerState = "On"
		setVMSpec(t, r, func(vm *infravirtrigaudiov1beta1.VirtualMachine) {
			vm.Spec.PowerState = infravirtrigaudiov1beta1.PowerStateOff
		})
		reconcileN(t, r, req, 3)
		assert.Equal(t, 1, countKind(stub, contracts.OperationKindPowerOff), "the power-off is sent to the host that is not Ready")
		setHostConditions(t, r, recovered)
		reconcileN(t, r, req, 2)
		assert.Equal(t, 1, countKind(stub, contracts.OperationKindPowerOn), "the superseded PowerOn is never delivered")
	})
}

// A missing Host names the way out in the hold message.
func TestHostReadyGate_MissingHostMessage(t *testing.T) {
	assert.Contains(t, hostNotReadyCause(nil), "status.placement.pendingHost")
}
