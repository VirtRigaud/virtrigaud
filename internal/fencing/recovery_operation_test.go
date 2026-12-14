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
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	infrav1alpha1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1alpha1"
	infrav1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// Operation actions (operation_reinspect, operation_release) of the host
// action executor: one VM attempt held with its outcome unknown.

// vmCRDOnce installs the VirtualMachine CRD once.
var vmCRDOnce sync.Once

// The held attempt of the operation action tests.
var (
	opHeldID      = strings.Repeat("ab", 16)
	opHeldBinding = strings.Repeat("cd", 16)
)

// setAttemptPhase sets the held attempt of VirtualMachine vm to phase with
// outcome (a status write, as the VM controller makes it).
func setAttemptPhase(t *testing.T, f *hostActionFixture, vm *infrav1beta1.VirtualMachine, phase infrav1beta1.OperationAttemptPhase,
	outcome infrav1beta1.OperationAttemptOutcome) {
	t.Helper()
	cur := &infrav1beta1.VirtualMachine{}
	require.NoError(t, f.cl.Get(context.Background(), client.ObjectKeyFromObject(vm), cur))
	cur.Status.OperationAttempts[0].Phase, cur.Status.OperationAttempts[0].Outcome = phase, outcome
	require.NoError(t, f.cl.Status().Update(context.Background(), cur))
}

// heldVM creates VirtualMachine name of the fixture's Provider whose
// PowerOn attempt 2 (op_id opHeldID) is in flight on h1, and returns it.
func heldVM(t *testing.T, f *hostActionFixture, name string, phase infrav1beta1.OperationAttemptPhase) *infrav1beta1.VirtualMachine {
	t.Helper()
	ctx := context.Background()
	var err error
	vmCRDOnce.Do(func() {
		_, err = envtest.InstallCRDs(f.cfg, envtest.CRDInstallOptions{
			Paths:              []string{filepath.Join("..", "..", "config", "crd", "bases", "infra.virtrigaud.io_virtualmachines.yaml")},
			ErrorIfPathMissing: true,
		})
	})
	require.NoError(t, err)
	vm := &infrav1beta1.VirtualMachine{ObjectMeta: metav1.ObjectMeta{Namespace: f.ns, Name: name},
		Spec: infrav1beta1.VirtualMachineSpec{ProviderRef: infrav1beta1.ObjectRef{Name: f.provider.Name},
			ClassRef: infrav1beta1.ObjectRef{Name: "small"}, ImageRef: &infrav1beta1.ObjectRef{Name: "image"}}}
	require.NoError(t, f.cl.Create(ctx, vm))
	vm.Status.OperationAttempts = []infrav1beta1.OperationAttempt{{Kind: infrav1beta1.OperationAttemptKindPowerOn, Attempt: 2,
		OpID: opHeldID, BindingID: opHeldBinding, HostID: "h1", Phase: phase, LastTransitionTime: metav1.Now()}}
	require.NoError(t, f.cl.Status().Update(ctx, vm))
	return vm
}

// operationParams sets req's operation parameters to vm's held attempt.
func operationParams(vm *infrav1beta1.VirtualMachine) func(*infrav1alpha1.FencingRecoveryRequest) {
	return func(r *infrav1alpha1.FencingRecoveryRequest) {
		r.Spec.Parameters = &infrav1alpha1.RecoveryParameters{Operation: &infrav1alpha1.OperationParameters{
			VM: infrav1alpha1.RecoveryVMRef{Namespace: vm.Namespace, Name: vm.Name, UID: string(vm.UID)}, OpID: opHeldID}}
	}
}

// TestHostAction_OperationRelease: an approved release is consumed, the
// host's record is written from its answer, and the grant names the held
// attempt (op_id, binding, VM, kind, attempt) and the record's enrolment and
// store; the request completes when the host signs the release.
func TestHostAction_OperationRelease(t *testing.T) {
	ctx := context.Background()
	f := newHostActionFixture(t)
	vm := heldVM(t, f, "vm-release", infrav1beta1.OperationAttemptPhaseSent)
	req := f.fileApproved("release", infrav1alpha1.ActionOperationRelease, []string{"h1"}, operationParams(vm))
	req = f.reconcile(req)
	f.settle()
	req = f.reconcile(req)
	require.Equal(t, infrav1alpha1.PhaseExecuting, req.Status.Phase, execCond(t, req).Message)
	uid := string(f.provider.UID)
	a, ok := f.x.Take(ctx, uid, "h1", haView(haEnrolment, haStore))
	require.True(t, ok)
	require.NotNil(t, a.Operation)
	assert.Equal(t, HostActionOperationRelease, a.Action)
	assert.Equal(t, opHeldID, hex.EncodeToString(a.Operation.OpID))
	assert.Equal(t, opHeldBinding, hex.EncodeToString(a.Operation.BindingID))
	assert.Equal(t, string(vm.UID), a.Operation.VMUID)
	assert.Equal(t, providerv1.OperationKind_OPERATION_KIND_POWER_ON, a.Operation.Kind)
	assert.Equal(t, uint64(2), a.Operation.Attempt)
	assert.Equal(t, haStore, a.StoreID)
	recs, err := f.auth.HostActionRecords(ctx, uid, string(req.UID))
	require.NoError(t, err)
	require.Contains(t, recs, "h1")
	assert.Equal(t, HostActionOperationRelease, recs["h1"].HostAction.Action)
	f.x.Delivered(uid, "h1", true, false, "the host recorded the operation OPERATION_RECORD_STATE_FAILED_DIRTY")
	req = f.reconcile(req)
	require.Equal(t, infrav1alpha1.PhaseCompleted, req.Status.Phase, execCond(t, req).Message)
}

// TestHostAction_OperationReinspectKeepsHold: a reinspection the host
// answers without proof fails the request with the missing evidence in the
// host's reason; nothing else is done (the VM stays held).
func TestHostAction_OperationReinspectKeepsHold(t *testing.T) {
	ctx := context.Background()
	f := newHostActionFixture(t)
	vm := heldVM(t, f, "vm-reinspect", infrav1beta1.OperationAttemptPhaseAccepted)
	req := f.fileApproved("reinspect", infrav1alpha1.ActionOperationReinspect, []string{"h1"}, operationParams(vm))
	req = f.reconcile(req)
	f.settle()
	req = f.reconcile(req)
	require.Equal(t, infrav1alpha1.PhaseExecuting, req.Status.Phase, execCond(t, req).Message)
	uid := string(f.provider.UID)
	a, ok := f.x.Take(ctx, uid, "h1", haView(haEnrolment, haStore))
	require.True(t, ok)
	require.NotNil(t, a.Operation)
	f.x.Delivered(uid, "h1", false, true, "the host kept the hold (evidence_absent): a step's effect is positively absent")
	req = f.reconcile(req)
	require.Equal(t, infrav1alpha1.PhaseFailed, req.Status.Phase)
	assert.Equal(t, ReasonHostActionFailed, execCond(t, req).Reason)
	require.Len(t, req.Status.Hosts, 1)
	assert.Contains(t, req.Status.Hosts[0].Reason, "evidence_absent")
}

// TestHostAction_OperationPreconditions: before anything is consumed, the
// VM must exist with the request's uid and use its Provider, and hold the
// named attempt in flight on the request's one host; otherwise the request
// is Rejected (PreconditionFailed) and the log records nothing.
func TestHostAction_OperationPreconditions(t *testing.T) {
	f := newHostActionFixture(t)
	vm := heldVM(t, f, "vm-pre", infrav1beta1.OperationAttemptPhaseSent)
	done := heldVM(t, f, "vm-done", infrav1beta1.OperationAttemptPhaseTerminal)
	for name, tc := range map[string]struct {
		hosts []string
		edit  func(*infrav1alpha1.FencingRecoveryRequest)
	}{
		"another uid": {hosts: []string{"h1"}, edit: func(r *infrav1alpha1.FencingRecoveryRequest) {
			operationParams(vm)(r)
			r.Spec.Parameters.Operation.VM.UID = "another"
		}},
		"no such VM": {hosts: []string{"h1"}, edit: func(r *infrav1alpha1.FencingRecoveryRequest) {
			operationParams(vm)(r)
			r.Spec.Parameters.Operation.VM.Name = "nope"
		}},
		"no such attempt": {hosts: []string{"h1"}, edit: func(r *infrav1alpha1.FencingRecoveryRequest) {
			operationParams(vm)(r)
			r.Spec.Parameters.Operation.OpID = strings.Repeat("0", 32)
		}},
		"another host":          {hosts: []string{"h2"}, edit: operationParams(vm)},
		"an attempt that ended": {hosts: []string{"h1"}, edit: operationParams(done)},
	} {
		t.Run(name, func(t *testing.T) {
			req := f.fileApproved("pre-"+strings.ToLower(strings.ReplaceAll(name, " ", "-")), infrav1alpha1.ActionOperationReinspect, tc.hosts, tc.edit)
			req = f.reconcile(req)
			f.settle()
			req = f.reconcile(req)
			require.Equal(t, infrav1alpha1.PhaseRejected, req.Status.Phase, execCond(t, req).Message)
			assert.Equal(t, ReasonPreconditionFailed, execCond(t, req).Reason)
			assert.False(t, f.consumed(req))
		})
	}
}

// TestHostAction_OperationApprovalRules: an operation action needs the
// requester's own verb on providers/fencing (a grant for another action does
// not do), and an approver other than the requester: a self-approval never
// counts, and nothing is consumed until a distinct, authorised approver
// approves.
func TestHostAction_OperationApprovalRules(t *testing.T) {
	ctx := context.Background()
	f := newHostActionFixture(t)
	vm := heldVM(t, f, "vm-rbac", infrav1beta1.OperationAttemptPhaseSent)

	// erin may file requests and quarantine, but not release operations.
	_, err := f.admin.RbacV1().Roles(f.ns).Create(ctx, &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{Name: "quarantine-only"},
		Rules: []rbacv1.PolicyRule{
			{APIGroups: []string{infrav1alpha1.GroupVersion.Group}, Resources: []string{RecoveryRequestResource, RecoveryApprovalResource},
				Verbs: []string{"create", "get", "list", "watch"}},
			{APIGroups: []string{infrav1alpha1.GroupVersion.Group}, Resources: []string{"providers/fencing"}, Verbs: []string{"quarantine"}},
		},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = f.admin.RbacV1().RoleBindings(f.ns).Create(ctx, roleBindingFor("quarantine-only", "quarantine-only", "erin"),
		metav1.CreateOptions{})
	require.NoError(t, err)
	erin := testUser{name: "erin"}
	denied := f.file(erin, "erin-release", func(r *infrav1alpha1.FencingRecoveryRequest) {
		r.Spec.Action, r.Spec.Hosts = infrav1alpha1.ActionOperationRelease, []string{"h1"}
		operationParams(vm)(r)
	})
	f.approve(bob, denied, infrav1alpha1.DecisionApprove, nil)
	denied = f.reconcile(denied)
	f.settle()
	denied = f.reconcile(denied)
	assert.Equal(t, infrav1alpha1.PhaseRejected, denied.Status.Phase)
	assert.False(t, f.consumed(denied))

	// alice approves her own release: it does not count.
	self := f.file(alice, "self-release", func(r *infrav1alpha1.FencingRecoveryRequest) {
		r.Spec.Action, r.Spec.Hosts = infrav1alpha1.ActionOperationRelease, []string{"h1"}
		operationParams(vm)(r)
	})
	f.approve(alice, self, infrav1alpha1.DecisionApprove, nil)
	self = f.reconcile(self)
	requirePhase(t, self.Status, infrav1alpha1.PhasePending, ReasonAwaitingApprovals)
	assert.False(t, f.consumed(self))
	uid := string(f.provider.UID)
	assert.False(t, f.x.Pending(uid, "h1"), "nothing is sent for an unapproved request")

	// bob's approval counts.
	f.approve(bob, self, infrav1alpha1.DecisionApprove, nil)
	self = f.reconcile(self)
	f.settle()
	self = f.reconcile(self)
	require.Equal(t, infrav1alpha1.PhaseExecuting, self.Status.Phase, execCond(t, self).Message)
	assert.True(t, f.consumed(self))
}

// TestHostAction_OperationReleaseAfterSupersede: the VM was deleted before
// the request, so its controller superseded the held attempt
// (Terminal/Superseded) while the host, still holding the operation
// OutcomeUnknown, refuses the Delete VM_BUSY. A release of the superseded
// attempt is accepted (the host acts only on an operation it holds
// OutcomeUnknown); an attempt that ended any other way is not.
func TestHostAction_OperationReleaseAfterSupersede(t *testing.T) {
	ctx := context.Background()
	f := newHostActionFixture(t)
	vm := heldVM(t, f, "vm-superseded", infrav1beta1.OperationAttemptPhaseSent)
	setAttemptPhase(t, f, vm, infrav1beta1.OperationAttemptPhaseTerminal, infrav1beta1.OperationAttemptOutcomeSuperseded)
	req := f.fileApproved("release-superseded", infrav1alpha1.ActionOperationRelease, []string{"h1"}, operationParams(vm))
	req = f.reconcile(req)
	f.settle()
	req = f.reconcile(req)
	require.Equal(t, infrav1alpha1.PhaseExecuting, req.Status.Phase, execCond(t, req).Message)
	a, ok := f.x.Take(ctx, string(f.provider.UID), "h1", haView(haEnrolment, haStore))
	require.True(t, ok)
	require.NotNil(t, a.Operation)
	assert.Equal(t, opHeldID, hex.EncodeToString(a.Operation.OpID))

	failed := heldVM(t, f, "vm-failedclean", infrav1beta1.OperationAttemptPhaseSent)
	setAttemptPhase(t, f, failed, infrav1beta1.OperationAttemptPhaseTerminal, infrav1beta1.OperationAttemptOutcomeFailedClean)
	other := f.fileApproved("release-failedclean", infrav1alpha1.ActionOperationRelease, []string{"h1"}, operationParams(failed))
	other = f.reconcile(other)
	f.settle()
	other = f.reconcile(other)
	require.Equal(t, infrav1alpha1.PhaseRejected, other.Status.Phase)
	assert.False(t, f.consumed(other))
}

// TestHostAction_OperationRestartAfterApply: the host applied the release,
// but the manager restarted before it recorded the answer, and meanwhile the
// VM's attempt marker was replaced (a new Delete attempt) and the VM itself
// deleted. The restarted executor names the operation from the host's
// record in the authority log, never from the VM, sends the grant again,
// and completes on the host's ALREADY_APPLIED; the record carries the
// operation through a checkpoint.
func TestHostAction_OperationRestartAfterApply(t *testing.T) {
	ctx := context.Background()
	f := newHostActionFixture(t)
	vm := heldVM(t, f, "vm-restart", infrav1beta1.OperationAttemptPhaseSent)
	req := f.fileApproved("release-restart", infrav1alpha1.ActionOperationRelease, []string{"h1"}, operationParams(vm))
	req = f.reconcile(req)
	f.settle()
	req = f.reconcile(req)
	require.Equal(t, infrav1alpha1.PhaseExecuting, req.Status.Phase, execCond(t, req).Message)
	uid := string(f.provider.UID)
	first, ok := f.x.Take(ctx, uid, "h1", haView(haEnrolment, haStore))
	require.True(t, ok)
	recs, err := f.auth.HostActionRecords(ctx, uid, string(req.UID))
	require.NoError(t, err)
	require.NotNil(t, recs["h1"].HostAction.Operation, "the record names the operation")
	assert.Equal(t, *first.Operation, *recs["h1"].HostAction.Operation)
	// The host applied it; the manager stops before recording the answer.

	cur := &infrav1beta1.VirtualMachine{}
	require.NoError(t, f.cl.Get(ctx, client.ObjectKeyFromObject(vm), cur))
	cur.Status.OperationAttempts = []infrav1beta1.OperationAttempt{{Kind: infrav1beta1.OperationAttemptKindDelete, Attempt: 1,
		OpID: strings.Repeat("ef", 16), BindingID: opHeldBinding, HostID: "h1", Phase: infrav1beta1.OperationAttemptPhaseSent,
		LastTransitionTime: metav1.Now()}}
	require.NoError(t, f.cl.Status().Update(ctx, cur))
	require.NoError(t, f.cl.Delete(ctx, cur))
	checkpointNow(t, f)

	f.restart()
	req = f.reconcile(req)
	require.Equal(t, infrav1alpha1.PhaseExecuting, req.Status.Phase, execCond(t, req).Message)
	again, ok := f.x.Take(ctx, uid, "h1", haView(haEnrolment2, haStore2))
	require.True(t, ok, "the operation is named from the record")
	assert.Equal(t, *first.Operation, *again.Operation)
	assert.Equal(t, haStore, again.StoreID, "the grant names the record's store")
	f.x.Delivered(uid, "h1", true, false, "the host recorded the operation OPERATION_RECORD_STATE_FAILED_DIRTY")
	req = f.reconcile(req)
	require.Equal(t, infrav1alpha1.PhaseCompleted, req.Status.Phase, execCond(t, req).Message)
}

// TestHostActionRecord_OperationShape: an operation action's per-host
// record names its operation (and round-trips with it); one without, an
// operation on another action, a malformed operation, or an operation on a
// Provider-level record is refused.
func TestHostActionRecord_OperationShape(t *testing.T) {
	digest := hex.EncodeToString(make([]byte, 32))
	op := &HostActionOperation{OpID: haStore, BindingID: haEnrolment, VMUID: "vm-uid", Kind: providerv1.OperationKind_OPERATION_KIND_POWER_ON,
		Attempt: 2}
	store := hex.EncodeToString(haStore)
	base := func(h HostActionRecord) LogRecord {
		h.RequestUID, h.SpecDigest = "req-1", digest
		return LogRecord{Kind: LogRecordHostAction, InstallID: testInstallHex, ProviderUID: "p-uid", Position: LogPosition{Incarnation: 1,
			Seq: 5}, Generation: 1, TermNonce: testNonce, HostID: "h1", EnrolmentID: hex.EncodeToString(haEnrolment), HostAction: &h}
	}
	prev := make([]byte, 32)
	at := time.Unix(1_800_000_000, 0)
	for _, action := range []string{HostActionOperationReinspect, HostActionOperationRelease} {
		rec := base(HostActionRecord{Action: action, StoreID: store, Operation: op})
		body, err := encodeRecord(rec, testInstallID, prev, at)
		require.NoError(t, err, action)
		m := &providerv1.EALRecord{}
		require.NoError(t, proto.Unmarshal(body, m))
		got, err := logRecordOf(m, testInstallHex)
		require.NoError(t, err, action)
		assert.Equal(t, rec.HostAction, got.HostAction, action)
	}
	short := *op
	short.OpID = haStore[:15]
	noAttempt := *op
	noAttempt.Attempt = 0
	bad := map[string]LogRecord{
		"no operation":                 base(HostActionRecord{Action: HostActionOperationRelease, StoreID: store}),
		"an operation on a quarantine": base(HostActionRecord{Action: HostActionQuarantine, StoreID: store, Operation: op}),
		"a short op_id":                base(HostActionRecord{Action: HostActionOperationRelease, StoreID: store, Operation: &short}),
		"no attempt":                   base(HostActionRecord{Action: HostActionOperationReinspect, StoreID: store, Operation: &noAttempt}),
		"no store":                     base(HostActionRecord{Action: HostActionOperationReinspect, Operation: op}),
	}
	finished := base(HostActionRecord{Action: HostActionOperationRelease, Finished: true, Completed: true, Operation: op})
	finished.HostID, finished.EnrolmentID = "", ""
	bad["an operation on a finished record"] = finished
	for name, rec := range bad {
		_, err := encodeRecord(rec, testInstallID, prev, at)
		require.Error(t, err, name)
	}

	// A checkpoint carries the record with its operation.
	sum := HostActionSummary{Position: LogPosition{Incarnation: 1, Seq: 5}, HostID: "h1", EnrolmentID: hex.EncodeToString(haEnrolment),
		HostAction: HostActionRecord{Action: HostActionOperationRelease, RequestUID: "req-1", SpecDigest: digest, StoreID: store, Operation: op}}
	cpRec := LogRecord{Kind: LogRecordCheckpoint, InstallID: testInstallHex, ProviderUID: "p-uid", Position: LogPosition{Incarnation: 1,
		Seq: 6}, Generation: 1, TermNonce: testNonce, Checkpoint: &LogCheckpoint{Head: LogPosition{Incarnation: 1, Seq: 5},
		HeadDigest: hex.EncodeToString(prev), HighestGeneration: 1, HostActions: []HostActionSummary{sum}}}
	body, err := encodeRecord(cpRec, testInstallID, prev, at)
	require.NoError(t, err)
	cm := &providerv1.EALRecord{}
	require.NoError(t, proto.Unmarshal(body, cm))
	gotCP, err := logRecordOf(cm, testInstallHex)
	require.NoError(t, err)
	require.Len(t, gotCP.Checkpoint.HostActions, 1)
	assert.Equal(t, op, gotCP.Checkpoint.HostActions[0].HostAction.Operation)
}
