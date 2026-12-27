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
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	"github.com/projectbeskar/virtrigaud/internal/k8s"
	"github.com/projectbeskar/virtrigaud/internal/netcatalog"
	"github.com/projectbeskar/virtrigaud/internal/operation"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// The adoption of an operation the host accepted under an earlier manager
// term is the go-ahead of its next steps: a PowerOn whose stored network
// authorisation the gate no longer gives is held, never adopted.

const adoptionEntry = "infra"

// adoptionEntryDef is an Untagged, antiSpoof None catalogue entry of the
// fixture's HostPool at MTU mtu (no grant: the VM is in the pool's
// namespace).
func adoptionEntryDef(mtu int32) infravirtrigaudiov1beta1.PoolNetworkRef {
	return infravirtrigaudiov1beta1.PoolNetworkRef{Name: adoptionEntry, PhysicalNetwork: "datacenter",
		Segmentation: &infravirtrigaudiov1beta1.NetworkSegmentation{Mode: infravirtrigaudiov1beta1.NetworkSegmentationUntagged},
		MTU:          ptr.To(mtu), AntiSpoof: infravirtrigaudiov1beta1.NetworkAntiSpoofNone}
}

// setAdoptionCatalogue replaces the fixture HostPool's networks.
func setAdoptionCatalogue(t *testing.T, r *VirtualMachineReconciler, entries ...infravirtrigaudiov1beta1.PoolNetworkRef) {
	t.Helper()
	pool := &infravirtrigaudiov1beta1.HostPool{}
	require.NoError(t, r.Get(context.Background(), types.NamespacedName{Namespace: clusteredNS, Name: "pool-a"}, pool))
	pool.Spec.Networks = entries
	require.NoError(t, r.Update(context.Background(), pool))
}

// adoptionWorld is the identity fixture with a VM on one catalogue NIC, a
// host whose verified report carries the entry and whose agent takes
// network authorisations, created and then asked to power on; the PowerOn is
// accepted by the host and left running there.
func adoptionWorld(t *testing.T) (*VirtualMachineReconciler, *identityStub, ctrl.Request) {
	t.Helper()
	r, stub, req := adoptionCatalogueWorld(t)
	reconcileN(t, r, req, 1)
	vm := idVM(t, r)
	require.Equal(t, "vm-1", vm.Status.ID, "created")
	require.Len(t, vm.Status.Networks, 1, "the NIC's entry is recorded")

	// The PowerOn is accepted and keeps running on the host.
	stub.onSend = func(p contracts.PreparedOperation) (contracts.OperationAnswer, error) {
		return contracts.OperationAnswer{TaskRef: "task-" + string(p.Kind)}, nil
	}
	stub.onTask = func(string) (contracts.TaskStatus, error) { return contracts.TaskStatus{}, nil }
	stub.describeResp.PowerState = "Off"
	setVMSpec(t, r, func(vm *infravirtrigaudiov1beta1.VirtualMachine) {
		vm.Spec.PowerState = infravirtrigaudiov1beta1.PowerStateOn
	})
	reconcileN(t, r, req, 2)
	require.Equal(t, 1, countKind(stub, contracts.OperationKindPowerOn))
	a := findAttempt(idVM(t, r), contracts.OperationKindPowerOn)
	require.NotNil(t, a)
	require.NotEqual(t, infravirtrigaudiov1beta1.OperationAttemptPhaseTerminal, a.Phase, "in flight")
	pendAdoption(t, r, stub, a.OpID)
	return r, stub, req
}

// createAdoptionWorld is adoptionWorld for a Create: the VM's Create is
// accepted by the host and left running there (no id yet), then a new
// manager term holds it unadopted.
func createAdoptionWorld(t *testing.T) (*VirtualMachineReconciler, *identityStub, ctrl.Request) {
	t.Helper()
	r, stub, req := adoptionCatalogueWorld(t)
	stub.onSend = func(p contracts.PreparedOperation) (contracts.OperationAnswer, error) {
		return contracts.OperationAnswer{TaskRef: "task-" + string(p.Kind)}, nil
	}
	stub.onTask = func(string) (contracts.TaskStatus, error) { return contracts.TaskStatus{}, nil }
	reconcileN(t, r, req, 2)
	require.Equal(t, 1, countKind(stub, contracts.OperationKindCreate))
	vm := idVM(t, r)
	a := findAttempt(vm, contracts.OperationKindCreate)
	require.NotNil(t, a)
	require.NotEqual(t, infravirtrigaudiov1beta1.OperationAttemptPhaseTerminal, a.Phase, "in flight")
	require.Empty(t, vm.Status.ID, "not created yet")
	pendAdoption(t, r, stub, a.OpID)
	return r, stub, req
}

// pendAdoption opens a new manager term in which the host holds the
// attempt opID unadopted.
func pendAdoption(t *testing.T, r *VirtualMachineReconciler, stub *identityStub, opID string) {
	t.Helper()
	providerCR := providerOf(t, r)
	r.HostAnswers.Fencing = &fakeFencingAuthority{epochs: map[string]operation.Epoch{}}
	r.HostAnswers.updateFencing(providerCR, gateHost, func(st *hostFencingState) {
		if st.adopt == nil {
			st.adopt = map[string]bool{}
		}
		st.adopt[opID] = true
	})
	require.True(t, r.HostAnswers.adoptionPending(providerCR, gateHost, opID))
	// What a re-send at grant version 3 records (the fixture's grants are
	// not at that version): the adoption is not sent again before the
	// host's signed listing confirms it.
	stub.onSend = func(p contracts.PreparedOperation) (contracts.OperationAnswer, error) {
		r.HostAnswers.adoptionSent(providerCR, gateHost, hex.EncodeToString(p.Identity.OpID))
		return contracts.OperationAnswer{TaskRef: "task-" + string(p.Kind)}, nil
	}
}

// adoptionCatalogueWorld is the identity fixture with a VM on one catalogue
// NIC and a host whose verified report carries the entry and whose agent
// takes network authorisations; nothing is reconciled yet.
func adoptionCatalogueWorld(t *testing.T) (*VirtualMachineReconciler, *identityStub, ctrl.Request) {
	t.Helper()
	if !netcatalog.ActsOnCatalogue {
		t.Skip("a release build does not act on the catalogue")
	}
	ctx := context.Background()
	stub := newIdentityStub()
	r, req := identityFixture(t, stub)
	setAdoptionCatalogue(t, r, adoptionEntryDef(1500))
	require.NoError(t, r.Create(ctx, &infravirtrigaudiov1beta1.VMNetworkAttachment{
		ObjectMeta: metav1.ObjectMeta{Name: "infra-net", Namespace: clusteredNS},
		Spec: infravirtrigaudiov1beta1.VMNetworkAttachmentSpec{Network: infravirtrigaudiov1beta1.NetworkConfig{
			CloudHypervisor: &infravirtrigaudiov1beta1.CloudHypervisorNetworkConfig{CatalogEntry: adoptionEntry}}}}))
	setVMSpec(t, r, func(vm *infravirtrigaudiov1beta1.VirtualMachine) {
		vm.Spec.Networks = []infravirtrigaudiov1beta1.VMNetworkRef{{Name: "eth0",
			NetworkRef: &infravirtrigaudiov1beta1.ObjectRef{Name: "infra-net"}}}
	})
	setHostConditions(t, r, func(h *infravirtrigaudiov1beta1.Host) {
		h.Status.ReportedLabels = map[string]string{netcatalog.EntryLabel(adoptionEntry): netcatalog.LabelValueTrue}
		meta.SetStatusCondition(&h.Status.Conditions, metav1.Condition{Type: HostConditionAgentAnswer,
			Status: metav1.ConditionTrue, Reason: "Verified", Message: "verified"})
	})
	providerCR := &infravirtrigaudiov1beta1.Provider{}
	require.NoError(t, r.Get(ctx, types.NamespacedName{Namespace: clusteredNS, Name: "prov-cluster"}, providerCR))
	r.HostAnswers.mu.Lock()
	r.HostAnswers.hosts[hostAnswerKey(providerCR, gateHost)].hostAPIVersion = hostidentity.NetworkAgentAPIVersion
	r.HostAnswers.mu.Unlock()
	return r, stub, req
}

// TestAdoptionNetworkGate_EntryChangedHeld: the entry was removed and
// re-added with another MTU while the PowerOn waited for adoption: it is not
// adopted (nothing is delivered), not closed, and held as
// OperationOutcomeUnknown naming EntryChanged.
func TestAdoptionNetworkGate_EntryChangedHeld(t *testing.T) {
	r, stub, req := adoptionWorld(t)
	a := findAttempt(idVM(t, r), contracts.OperationKindPowerOn)
	setAdoptionCatalogue(t, r)
	setAdoptionCatalogue(t, r, adoptionEntryDef(9000))

	reconcileN(t, r, req, 2)
	assert.Equal(t, 1, countKind(stub, contracts.OperationKindPowerOn), "not adopted: nothing is delivered")
	vm := idVM(t, r)
	got := findAttempt(vm, contracts.OperationKindPowerOn)
	assert.Equal(t, a.OpID, got.OpID)
	assert.NotEqual(t, infravirtrigaudiov1beta1.OperationAttemptPhaseTerminal, got.Phase, "not closed")
	c := meta.FindStatusCondition(vm.Status.Conditions, k8s.ConditionReady)
	require.NotNil(t, c)
	assert.Equal(t, k8s.ReasonOperationOutcomeUnknown, c.Reason)
	assert.Contains(t, c.Message, k8s.ReasonNetworkEntryChanged)
	assert.Contains(t, c.Message, "not adopted")
	assert.True(t, supersedableByDelete(vm, got), "a Delete supersedes the held PowerOn")
}

// TestAdoptionNetworkGate_UnchangedAdopted: with the entry unchanged the
// operation is adopted (delivered again, same op_id).
func TestAdoptionNetworkGate_UnchangedAdopted(t *testing.T) {
	r, stub, req := adoptionWorld(t)
	a := findAttempt(idVM(t, r), contracts.OperationKindPowerOn)
	reconcileN(t, r, req, 1)
	require.Equal(t, 2, countKind(stub, contracts.OperationKindPowerOn), "adopted: delivered again")
	sends := stub.sent()
	assert.Equal(t, a.OpID, hex.EncodeToString(sends[len(sends)-1].Identity.OpID), "the same op_id")
	assert.NotNil(t, sends[len(sends)-1].RequestBytes)
}

// TestAwaitingRedelivery_NetworkGateHeld: a delivery for a host that awaits
// the request again is the go-ahead of the operation's next steps: with the
// stored network authorisation no longer given (the entry was re-added with
// another MTU) nothing is delivered and the attempt is held.
func TestAwaitingRedelivery_NetworkGateHeld(t *testing.T) {
	r, stub, _ := adoptionWorld(t)
	vm := idVM(t, r)
	a := findAttempt(vm, contracts.OperationKindPowerOn)
	setAdoptionCatalogue(t, r)
	setAdoptionCatalogue(t, r, adoptionEntryDef(9000))
	prov := providerOf(t, r)
	prepared, found, err := r.loadIntent(context.Background(), vm, a.OpID, prov.Namespace)
	require.NoError(t, err)
	require.True(t, found)
	sends := len(stub.sent())
	ia := identityAttempt{providerCR: prov, sender: stub, reader: stub, result: &attemptResult{}}
	step, _, done, err := r.redeliverAwaiting(context.Background(), vm, ia, a, prepared,
		awaitingPoll(providerv1.OperationRecordState_OPERATION_RECORD_STATE_EXECUTING, true), false, false)
	require.NoError(t, err)
	assert.True(t, done)
	assert.Equal(t, stepHeld, step)
	assert.Len(t, stub.sent(), sends, "nothing is delivered")
	assert.Equal(t, k8s.ReasonOperationOutcomeUnknown, readyReason(vm))
}

// setHostAgentAPI sets the agent API version this manager last verified for
// the fixture host, and when (zero: no verified host answer yet).
func setHostAgentAPI(t *testing.T, r *VirtualMachineReconciler, version uint32, at time.Time) {
	t.Helper()
	prov := providerOf(t, r)
	r.HostAnswers.mu.Lock()
	defer r.HostAnswers.mu.Unlock()
	s := r.HostAnswers.hosts[hostAnswerKey(prov, gateHost)]
	require.NotNil(t, s)
	s.hostAPIVersion, s.hostAnswerAt = version, at
}

// assertWaitingForHostReport checks that vm's in-flight PowerOn waits for its
// host's network report (assertKindWaitingForHostReport).
func assertWaitingForHostReport(t *testing.T, vm *infravirtrigaudiov1beta1.VirtualMachine, opID string) {
	t.Helper()
	assertKindWaitingForHostReport(t, vm, contracts.OperationKindPowerOn, opID)
}

// assertKindWaitingForHostReport checks that vm's in-flight attempt of kind
// waits for its host's network report: not closed, Ready
// WaitingForHostReport naming the wait, NetworkAuthorized HostCannotEnforce,
// and the VM not Failed.
func assertKindWaitingForHostReport(t *testing.T, vm *infravirtrigaudiov1beta1.VirtualMachine, kind contracts.OperationKind,
	opID string) {
	t.Helper()
	got := findAttempt(vm, kind)
	require.NotNil(t, got)
	assert.Equal(t, opID, got.OpID)
	assert.NotEqual(t, infravirtrigaudiov1beta1.OperationAttemptPhaseTerminal, got.Phase, "not closed")
	c := meta.FindStatusCondition(vm.Status.Conditions, k8s.ConditionReady)
	require.NotNil(t, c)
	assert.Equal(t, k8s.ReasonWaitingForHostReport, c.Reason)
	assert.Contains(t, c.Message, "waits for its host "+gateHost+" to report its network capability again")
	assert.NotContains(t, c.Message, "earlier manager term")
	assert.Equal(t, k8s.ReasonNetworkHostCannotEnforce, networkConditionReason(vm.Status.Conditions))
	assert.NotEqual(t, infravirtrigaudiov1beta1.VirtualMachinePhaseFailed, derivePhase(vm), "waiting, not Failed")
	assert.NotEqual(t, infravirtrigaudiov1beta1.VirtualMachinePhaseFailed, vm.Status.Phase, "waiting, not Failed")
}

// TestAdoptionNetworkGate_HostAgentVersionUnknownWaits: right after a restart
// this manager holds no verified host answer of the host yet, so whether its
// agent takes network authorisations is not known: the operation is neither
// adopted nor held, it waits (nothing is delivered, the VM is not Failed);
// once the host's verified answer shows the agent takes them, it is adopted.
func TestAdoptionNetworkGate_HostAgentVersionUnknownWaits(t *testing.T) {
	r, stub, req := adoptionWorld(t)
	a := findAttempt(idVM(t, r), contracts.OperationKindPowerOn)
	setHostAgentAPI(t, r, 0, time.Time{})

	reconcileN(t, r, req, 2)
	assert.Equal(t, 1, countKind(stub, contracts.OperationKindPowerOn), "not adopted: nothing is delivered")
	assertWaitingForHostReport(t, idVM(t, r), a.OpID)

	setHostAgentAPI(t, r, hostidentity.NetworkAgentAPIVersion, time.Now())
	reconcileN(t, r, req, 1)
	require.Equal(t, 2, countKind(stub, contracts.OperationKindPowerOn), "adopted once the host reports")
	sends := stub.sent()
	assert.Equal(t, a.OpID, hex.EncodeToString(sends[len(sends)-1].Identity.OpID), "the same op_id")
}

// TestAdoptionNetworkGate_HostReportUnverifiedWaits: the host's network
// report is not from a currently verified answer (AgentAnswerVerified not
// True, as after its agent restarted): the operation waits, nothing is
// delivered; once the report is verified again it is adopted.
func TestAdoptionNetworkGate_HostReportUnverifiedWaits(t *testing.T) {
	r, stub, req := adoptionWorld(t)
	a := findAttempt(idVM(t, r), contracts.OperationKindPowerOn)
	setHostConditions(t, r, func(h *infravirtrigaudiov1beta1.Host) {
		meta.SetStatusCondition(&h.Status.Conditions, metav1.Condition{Type: HostConditionAgentAnswer,
			Status: metav1.ConditionFalse, Reason: "NoVerifiedAnswer", Message: "no answer"})
	})

	reconcileN(t, r, req, 2)
	assert.Equal(t, 1, countKind(stub, contracts.OperationKindPowerOn), "not adopted: nothing is delivered")
	assertWaitingForHostReport(t, idVM(t, r), a.OpID)

	setHostConditions(t, r, func(h *infravirtrigaudiov1beta1.Host) {
		meta.SetStatusCondition(&h.Status.Conditions, metav1.Condition{Type: HostConditionAgentAnswer,
			Status: metav1.ConditionTrue, Reason: "Verified", Message: "verified"})
	})
	reconcileN(t, r, req, 1)
	assert.Equal(t, 2, countKind(stub, contracts.OperationKindPowerOn), "adopted once the report is verified")
}

// TestAdoptionNetworkGate_OlderAgentHeld: a current verified host answer
// shows an agent that does not take network authorisations: a definite
// refusal, held as OperationOutcomeUnknown as before (the VM is Failed),
// nothing delivered.
func TestAdoptionNetworkGate_OlderAgentHeld(t *testing.T) {
	r, stub, req := adoptionWorld(t)
	setHostAgentAPI(t, r, hostidentity.NetworkAgentAPIVersion-1, time.Now())

	reconcileN(t, r, req, 2)
	assert.Equal(t, 1, countKind(stub, contracts.OperationKindPowerOn), "not adopted: nothing is delivered")
	vm := idVM(t, r)
	c := meta.FindStatusCondition(vm.Status.Conditions, k8s.ConditionReady)
	require.NotNil(t, c)
	assert.Equal(t, k8s.ReasonOperationOutcomeUnknown, c.Reason)
	assert.Contains(t, c.Message, k8s.ReasonNetworkHostCannotEnforce)
	assert.NotContains(t, c.Message, "earlier manager term")
	assert.Equal(t, infravirtrigaudiov1beta1.VirtualMachinePhaseFailed, derivePhase(vm))
}

// TestAwaitingRedelivery_HostReportUnknownWaits: a host that awaits the
// request again (its agent restarted) while this manager has no current
// verified answer of it: nothing is delivered and the attempt is held
// WaitingForHostReport, not OperationOutcomeUnknown.
func TestAwaitingRedelivery_HostReportUnknownWaits(t *testing.T) {
	r, stub, _ := adoptionWorld(t)
	vm := idVM(t, r)
	a := findAttempt(vm, contracts.OperationKindPowerOn)
	setHostAgentAPI(t, r, 0, time.Time{})
	prov := providerOf(t, r)
	prepared, found, err := r.loadIntent(context.Background(), vm, a.OpID, prov.Namespace)
	require.NoError(t, err)
	require.True(t, found)
	sends := len(stub.sent())
	ia := identityAttempt{providerCR: prov, sender: stub, reader: stub, result: &attemptResult{}}
	step, res, done, err := r.redeliverAwaiting(context.Background(), vm, ia, a, prepared,
		awaitingPoll(providerv1.OperationRecordState_OPERATION_RECORD_STATE_EXECUTING, true), false, false)
	require.NoError(t, err)
	assert.True(t, done)
	assert.Equal(t, stepHeld, step)
	assert.Equal(t, networkHostRetryInterval, res.RequeueAfter)
	assert.Len(t, stub.sent(), sends, "nothing is delivered")
	assertWaitingForHostReport(t, idVM(t, r), a.OpID)
}

// TestRedeliveryNetworkGate_HostReportUnknownWaits: the redelivery of a
// PowerOn its host signed it holds no record of, while this manager has no
// current verified answer of the host: it is not superseded, nothing is
// delivered, it waits.
func TestRedeliveryNetworkGate_HostReportUnknownWaits(t *testing.T) {
	r, stub, _ := adoptionWorld(t)
	vm := idVM(t, r)
	a := findAttempt(vm, contracts.OperationKindPowerOn)
	setHostAgentAPI(t, r, 0, time.Time{})
	prov := providerOf(t, r)
	prepared, found, err := r.loadIntent(context.Background(), vm, a.OpID, prov.Namespace)
	require.NoError(t, err)
	require.True(t, found)
	sends := len(stub.sent())
	ia := identityAttempt{providerCR: prov, sender: stub, reader: stub, result: &attemptResult{}}
	step, _, done, err := r.redeliveryNetworkGate(context.Background(), vm, ia, a, prepared, false)
	require.NoError(t, err)
	assert.True(t, done)
	assert.Equal(t, stepHeld, step)
	assert.Len(t, stub.sent(), sends, "nothing is delivered")
	assertWaitingForHostReport(t, idVM(t, r), a.OpID)
}

// TestAdoptionNetworkGate_DeleteSupersedesWaitingPowerOn: a Delete of a VM
// whose PowerOn waits for its host's network report supersedes the PowerOn
// (it is not delivered or adopted) and the Delete follows.
func TestAdoptionNetworkGate_DeleteSupersedesWaitingPowerOn(t *testing.T) {
	r, stub, req := adoptionWorld(t)
	a := findAttempt(idVM(t, r), contracts.OperationKindPowerOn)
	setHostAgentAPI(t, r, 0, time.Time{})
	reconcileN(t, r, req, 1)
	assertWaitingForHostReport(t, idVM(t, r), a.OpID)

	markDeleted(t, r, nil)
	reconcileN(t, r, req, 1)
	got := findAttempt(idVM(t, r), contracts.OperationKindPowerOn)
	require.NotNil(t, got)
	assert.Equal(t, a.OpID, got.OpID)
	assert.Equal(t, infravirtrigaudiov1beta1.OperationAttemptPhaseTerminal, got.Phase)
	assert.Equal(t, infravirtrigaudiov1beta1.OperationAttemptOutcomeSuperseded, got.Outcome, "the Delete supersedes it")
	assert.Equal(t, 1, countKind(stub, contracts.OperationKindPowerOn), "never adopted or delivered again")
}

// TestAdoptionNetworkGate_CreateWaitsThenAdopted: an in-flight Create whose
// host has no current verified answer waits (Provisioning, not Failed,
// nothing delivered) and is adopted once the host reports again.
func TestAdoptionNetworkGate_CreateWaitsThenAdopted(t *testing.T) {
	r, stub, req := createAdoptionWorld(t)
	a := findAttempt(idVM(t, r), contracts.OperationKindCreate)
	setHostAgentAPI(t, r, 0, time.Time{})

	reconcileN(t, r, req, 2)
	assert.Equal(t, 1, countKind(stub, contracts.OperationKindCreate), "not adopted: nothing is delivered")
	vm := idVM(t, r)
	assertKindWaitingForHostReport(t, vm, contracts.OperationKindCreate, a.OpID)
	assert.Equal(t, infravirtrigaudiov1beta1.VirtualMachinePhaseProvisioning, derivePhase(vm))

	setHostAgentAPI(t, r, hostidentity.NetworkAgentAPIVersion, time.Now())
	reconcileN(t, r, req, 1)
	require.Equal(t, 2, countKind(stub, contracts.OperationKindCreate), "adopted once the host reports")
	sends := stub.sent()
	assert.Equal(t, a.OpID, hex.EncodeToString(sends[len(sends)-1].Identity.OpID), "the same op_id")
}

// TestAdoptionNetworkGate_ForceDeleteWaitsWithCreate: a force-delete waits
// with a VM whose Create waits for its host's network report (the Create goes
// on once the host reports, and would leave a guest nobody manages), says
// until when, and releases it at the bound of a Create, without adopting or
// delivering the Create.
func TestAdoptionNetworkGate_ForceDeleteWaitsWithCreate(t *testing.T) {
	r, stub, req := createAdoptionWorld(t)
	a := findAttempt(idVM(t, r), contracts.OperationKindCreate)
	setHostAgentAPI(t, r, 0, time.Time{})
	reconcileN(t, r, req, 1)
	assertKindWaitingForHostReport(t, idVM(t, r), contracts.OperationKindCreate, a.OpID)

	markDeleted(t, r, map[string]string{forceDeleteAnnotation: "true"})
	reconcileN(t, r, req, 2)
	require.False(t, vmGone(t, r))
	vm := idVM(t, r)
	assert.Contains(t, readyMsg(vm), forceDeleteAnnotation+"=true is set")
	reconcileN(t, r, req, 1)
	assert.Equal(t, vm.ResourceVersion, idVM(t, r).ResourceVersion, "an unchanged wait writes nothing")
	setClock(r, hostReportWaitBound+time.Minute)
	reconcileN(t, r, req, 1)
	require.False(t, vmGone(t, r), "a report that is missing for long says nothing about the Create")
	waitsUntil(t, r, req, ForceReleaseCap)
	assert.Equal(t, 1, countKind(stub, contracts.OperationKindCreate), "never adopted or delivered again")
}

// TestAdoptionNetworkGate_ExpiredHostAnswer: a verified host answer older
// than hostAnswerTTL is not current. From an agent that takes network
// authorisations it still shows the agent's version (the Host's verified
// report decides the rest): adopted. From an older agent it is not a
// definite refusal any more: the attempt waits.
func TestAdoptionNetworkGate_ExpiredHostAnswer(t *testing.T) {
	old := time.Now().Add(-3 * hostAnswerTTL)
	t.Run("agent API 8 or later", func(t *testing.T) {
		r, stub, req := adoptionWorld(t)
		setHostAgentAPI(t, r, hostidentity.NetworkAgentAPIVersion, old)
		reconcileN(t, r, req, 1)
		assert.Equal(t, 2, countKind(stub, contracts.OperationKindPowerOn), "adopted")
	})
	t.Run("older agent", func(t *testing.T) {
		r, stub, req := adoptionWorld(t)
		a := findAttempt(idVM(t, r), contracts.OperationKindPowerOn)
		setHostAgentAPI(t, r, hostidentity.NetworkAgentAPIVersion-1, old)
		reconcileN(t, r, req, 2)
		assert.Equal(t, 1, countKind(stub, contracts.OperationKindPowerOn), "nothing is delivered")
		assertWaitingForHostReport(t, idVM(t, r), a.OpID)
	})
}

// TestAdoptionNetworkGate_EntryChangedWhileWaiting: the catalogue entry is
// re-defined while the PowerOn waits for its host's report: a definite
// refusal, so once the host reports again (and at once, since the catalogue
// refusal is decided before the host) the PowerOn is held EntryChanged as
// OperationOutcomeUnknown, never adopted.
func TestAdoptionNetworkGate_EntryChangedWhileWaiting(t *testing.T) {
	r, stub, req := adoptionWorld(t)
	a := findAttempt(idVM(t, r), contracts.OperationKindPowerOn)
	setHostAgentAPI(t, r, 0, time.Time{})
	reconcileN(t, r, req, 1)
	assertWaitingForHostReport(t, idVM(t, r), a.OpID)

	setAdoptionCatalogue(t, r)
	setAdoptionCatalogue(t, r, adoptionEntryDef(9000))
	setHostAgentAPI(t, r, hostidentity.NetworkAgentAPIVersion, time.Now())
	reconcileN(t, r, req, 2)
	assert.Equal(t, 1, countKind(stub, contracts.OperationKindPowerOn), "not adopted: nothing is delivered")
	vm := idVM(t, r)
	c := meta.FindStatusCondition(vm.Status.Conditions, k8s.ConditionReady)
	require.NotNil(t, c)
	assert.Equal(t, k8s.ReasonOperationOutcomeUnknown, c.Reason)
	assert.Contains(t, c.Message, k8s.ReasonNetworkEntryChanged)
	assert.Equal(t, infravirtrigaudiov1beta1.VirtualMachinePhaseFailed, derivePhase(vm))
}

// TestAdoptionNetworkGate_WaitBound: a wait for the host's report longer
// than hostReportWaitBound (from the NetworkAuthorized transition to
// HostCannotEnforce) is held as OperationOutcomeUnknown (Failed), still with
// nothing delivered; a host that reports again ends it and the operation is
// adopted.
func TestAdoptionNetworkGate_WaitBound(t *testing.T) {
	r, stub, req := adoptionWorld(t)
	a := findAttempt(idVM(t, r), contracts.OperationKindPowerOn)
	setHostAgentAPI(t, r, 0, time.Time{})
	reconcileN(t, r, req, 1)
	assertWaitingForHostReport(t, idVM(t, r), a.OpID)

	vm := idVM(t, r)
	for i := range vm.Status.Conditions {
		if vm.Status.Conditions[i].Type == k8s.ConditionNetworkAuthorized {
			vm.Status.Conditions[i].LastTransitionTime = metav1.NewTime(time.Now().Add(-hostReportWaitBound - time.Minute))
		}
	}
	require.NoError(t, r.Status().Update(context.Background(), vm))
	reconcileN(t, r, req, 2)
	assert.Equal(t, 1, countKind(stub, contracts.OperationKindPowerOn), "nothing is delivered")
	vm = idVM(t, r)
	c := meta.FindStatusCondition(vm.Status.Conditions, k8s.ConditionReady)
	require.NotNil(t, c)
	assert.Equal(t, k8s.ReasonOperationOutcomeUnknown, c.Reason)
	assert.Contains(t, c.Message, "has waited for its host "+gateHost)
	assert.Equal(t, infravirtrigaudiov1beta1.VirtualMachinePhaseFailed, derivePhase(vm))
	assert.True(t, supersedableByDelete(vm, findAttempt(vm, contracts.OperationKindPowerOn)))

	setHostAgentAPI(t, r, hostidentity.NetworkAgentAPIVersion, time.Now())
	reconcileN(t, r, req, 1)
	assert.Equal(t, 2, countKind(stub, contracts.OperationKindPowerOn), "adopted once the host reports")
}

// TestRedeliveryNetworkGate_HostReportUnknownPowerWithdrawn: a PowerOn its
// host signed it holds no record of, waiting for the host's report, is
// superseded once the spec no longer asks the VM to run (as after the
// gate), never delivered again.
func TestRedeliveryNetworkGate_HostReportUnknownPowerWithdrawn(t *testing.T) {
	r, stub, _ := adoptionWorld(t)
	setHostAgentAPI(t, r, 0, time.Time{})
	setVMSpec(t, r, func(vm *infravirtrigaudiov1beta1.VirtualMachine) {
		vm.Spec.PowerState = infravirtrigaudiov1beta1.PowerStateOff
	})
	vm := idVM(t, r)
	a := findAttempt(vm, contracts.OperationKindPowerOn)
	prov := providerOf(t, r)
	prepared, found, err := r.loadIntent(context.Background(), vm, a.OpID, prov.Namespace)
	require.NoError(t, err)
	require.True(t, found)
	sends := len(stub.sent())
	ia := identityAttempt{providerCR: prov, sender: stub, reader: stub, result: &attemptResult{}}
	_, _, done, err := r.redeliveryNetworkGate(context.Background(), vm, ia, a, prepared, false)
	require.NoError(t, err)
	assert.True(t, done)
	assert.Len(t, stub.sent(), sends, "nothing is delivered")
	got := findAttempt(idVM(t, r), contracts.OperationKindPowerOn)
	assert.Equal(t, infravirtrigaudiov1beta1.OperationAttemptOutcomeSuperseded, got.Outcome)
}

// TestAdoptionNetworkGate_WaitBoundFutureTransition: a NetworkAuthorized
// transition time in the future never restarts the wait: it counts as past
// the bound, so the attempt is held as OperationOutcomeUnknown, nothing
// delivered.
func TestAdoptionNetworkGate_WaitBoundFutureTransition(t *testing.T) {
	r, stub, req := adoptionWorld(t)
	a := findAttempt(idVM(t, r), contracts.OperationKindPowerOn)
	setHostAgentAPI(t, r, 0, time.Time{})
	reconcileN(t, r, req, 1)
	assertWaitingForHostReport(t, idVM(t, r), a.OpID)

	vm := idVM(t, r)
	for i := range vm.Status.Conditions {
		if vm.Status.Conditions[i].Type == k8s.ConditionNetworkAuthorized {
			vm.Status.Conditions[i].LastTransitionTime = metav1.NewTime(time.Now().Add(time.Hour))
		}
	}
	require.NoError(t, r.Status().Update(context.Background(), vm))
	reconcileN(t, r, req, 2)
	assert.Equal(t, 1, countKind(stub, contracts.OperationKindPowerOn), "nothing is delivered")
	vm = idVM(t, r)
	c := meta.FindStatusCondition(vm.Status.Conditions, k8s.ConditionReady)
	require.NotNil(t, c)
	assert.Equal(t, k8s.ReasonOperationOutcomeUnknown, c.Reason)
	assert.Contains(t, c.Message, "has waited for its host "+gateHost)
	assert.Equal(t, infravirtrigaudiov1beta1.VirtualMachinePhaseFailed, derivePhase(vm))
}

// TestRedeliveryNetworkGate_SentPowerWithdrawnWaits: for an attempt this
// reconcile delivered (sent), the gate never supersedes a PowerOn whose
// power intent is withdrawn (that is decided only after the host ledger's
// retirement is asked about): it waits for the host's report.
func TestRedeliveryNetworkGate_SentPowerWithdrawnWaits(t *testing.T) {
	r, stub, _ := adoptionWorld(t)
	setHostAgentAPI(t, r, 0, time.Time{})
	setVMSpec(t, r, func(vm *infravirtrigaudiov1beta1.VirtualMachine) {
		vm.Spec.PowerState = infravirtrigaudiov1beta1.PowerStateOff
	})
	vm := idVM(t, r)
	a := findAttempt(vm, contracts.OperationKindPowerOn)
	prov := providerOf(t, r)
	prepared, found, err := r.loadIntent(context.Background(), vm, a.OpID, prov.Namespace)
	require.NoError(t, err)
	require.True(t, found)
	sends := len(stub.sent())
	ia := identityAttempt{providerCR: prov, sender: stub, reader: stub, result: &attemptResult{}}
	step, _, done, err := r.redeliveryNetworkGate(context.Background(), vm, ia, a, prepared, true)
	require.NoError(t, err)
	assert.True(t, done)
	assert.Equal(t, stepHeld, step)
	assert.Len(t, stub.sent(), sends, "nothing is delivered")
	assertWaitingForHostReport(t, idVM(t, r), a.OpID)
}
