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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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
