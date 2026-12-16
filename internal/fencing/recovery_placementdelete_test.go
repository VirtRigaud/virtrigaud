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
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	krand "k8s.io/apimachinery/pkg/util/rand"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	infrav1alpha1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1alpha1"
	infrav1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// fakePlacementProver answers as a host whose answers verified: the queried
// placement PRESENT, and a measured residue report listing it as a record of
// providerUID for the queried VM, its VMM not running; editVM and editRes
// change them.
type fakePlacementProver struct {
	mu          sync.Mutex
	now         func() time.Time
	providerUID string
	vmErr       error
	editVM      func(*ClaimPlacementAnswer)
	editRes     func(*PlacementResidueAnswer)
	vmCalls     int
	resCalls    int
	last        ClaimPlacementQuery
}

// PlacementAnswer implements PlacementProver.
func (p *fakePlacementProver) PlacementAnswer(_ context.Context, q ClaimPlacementQuery) (ClaimPlacementAnswer, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.vmCalls++
	p.last = q
	if p.vmErr != nil {
		return ClaimPlacementAnswer{}, p.vmErr
	}
	a := ClaimPlacementAnswer{Verified: true, HostID: q.HostID, EnrolmentID: bytes.Clone(haEnrolment), VMUID: q.VMUID,
		BindingID: bytes.Clone(q.BindingID), Presence: providerv1.VMPresence_VM_PRESENCE_PRESENT,
		AnswerDigest: bytes.Repeat([]byte{0x5a}, 32), StoreID: bytes.Clone(haStore), VerifiedAt: p.now()}
	if p.editVM != nil {
		p.editVM(&a)
	}
	return a, nil
}

// ResidueAnswer implements PlacementProver.
func (p *fakePlacementProver) ResidueAnswer(_ context.Context, q PlacementResidueQuery) (PlacementResidueAnswer, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.resCalls++
	r := PlacementResidueAnswer{Verified: true, HostID: q.HostID, EnrolmentID: bytes.Clone(haEnrolment), VerifiedAt: p.now(),
		AnswerDigest: bytes.Repeat([]byte{0x6b}, 32), StoreID: bytes.Clone(haStore),
		Report: &providerv1.ResidueReport{State: providerv1.ResidueReportState_RESIDUE_REPORT_STATE_MEASURED, SnapshotAgeSeconds: 20,
			Placements: []*providerv1.ResiduePlacement{{VmUid: p.last.VMUID, BindingId: bytes.Clone(p.last.BindingID),
				ProviderUid: p.providerUID, OwnerNamespace: p.last.VMNamespace, OwnerName: p.last.VMName,
				Presence: providerv1.VMPresence_VM_PRESENCE_PRESENT}}}}
	if p.editRes != nil {
		p.editRes(&r)
	}
	return r, nil
}

// hideFromList reads through Reader but leaves the VirtualMachine of uid
// out of every list (a list that missed it): only the read by name can find
// it.
type hideFromList struct {
	client.Reader
	uid types.UID
}

// List implements client.Reader.
func (h hideFromList) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if err := h.Reader.List(ctx, list, opts...); err != nil {
		return err
	}
	if l, ok := list.(*infrav1beta1.VirtualMachineList); ok {
		out := l.Items[:0]
		for _, vm := range l.Items {
			if vm.UID != h.uid {
				out = append(out, vm)
			}
		}
		l.Items = out
	}
	return nil
}

// placementFixture is a host action fixture with the VirtualMachine CRD,
// the placement delete evaluator and a fake prover, for a gone VM
// (namespace and name in the fixture's namespace, a fresh uid) on h1.
type placementFixture struct {
	*hostActionFixture
	px      *PlacementDeleteEvaluator
	prover  *fakePlacementProver
	vmName  string
	vmUID   string
	binding string
}

// newPlacementFixture builds the fixture.
func newPlacementFixture(t *testing.T) *placementFixture {
	t.Helper()
	f := &placementFixture{hostActionFixture: newHostActionFixture(t), vmName: "gone-vm", vmUID: newUID()}
	var err error
	vmCRDOnce.Do(func() {
		_, err = envtest.InstallCRDs(f.cfg, envtest.CRDInstallOptions{
			Paths:              []string{filepath.Join("..", "..", "config", "crd", "bases", "infra.virtrigaud.io_virtualmachines.yaml")},
			ErrorIfPathMissing: true,
		})
	})
	require.NoError(t, err)
	b := make([]byte, 16)
	_, err = rand.Read(b)
	require.NoError(t, err)
	f.binding = hex.EncodeToString(b)
	f.prover = &fakePlacementProver{now: func() time.Time { return f.now }, providerUID: string(f.provider.UID)}
	f.px = &PlacementDeleteEvaluator{Authority: f.auth, Reader: f.cl, Prover: f.prover, Now: func() time.Time { return f.now }}
	f.r.PlacementDeletes = f.px
	return f
}

// params sets req's placement_delete parameters to the fixture's gone VM
// (edit adjusts them).
func (f *placementFixture) params(edit func(*infrav1alpha1.PlacementDeleteParameters)) func(*infrav1alpha1.FencingRecoveryRequest) {
	return func(r *infrav1alpha1.FencingRecoveryRequest) {
		pd := &infrav1alpha1.PlacementDeleteParameters{VM: infrav1alpha1.RecoveryVMRef{Namespace: f.ns, Name: f.vmName, UID: f.vmUID},
			BindingID: f.binding}
		if edit != nil {
			edit(pd)
		}
		r.Spec.Parameters = &infrav1alpha1.RecoveryParameters{PlacementDelete: pd}
	}
}

// file files a placement_delete on host by alice, approved by bob.
func (f *placementFixture) file(name, host string, edit func(*infrav1alpha1.PlacementDeleteParameters)) *infrav1alpha1.FencingRecoveryRequest {
	f.t.Helper()
	return f.fileApproved(name, infrav1alpha1.ActionPlacementDelete, []string{host}, f.params(edit))
}

// run reconciles req, lets the APIService settle, and reconciles it again
// (a request that would be consumed is consumed by then).
func (f *placementFixture) run(req *infrav1alpha1.FencingRecoveryRequest) *infrav1alpha1.FencingRecoveryRequest {
	f.t.Helper()
	req = f.reconcile(req)
	f.settle()
	return f.reconcile(req)
}

// requireOutcome requires req in phase with reason on its Execution
// condition (and on its Approved condition when rejected), and never
// consumed.
func (f *placementFixture) requireOutcome(req *infrav1alpha1.FencingRecoveryRequest, phase infrav1alpha1.FencingRecoveryPhase,
	reason string) metav1.Condition {
	f.t.Helper()
	c := execCond(f.t, req)
	require.Equal(f.t, phase, req.Status.Phase, "%s: %s", c.Reason, c.Message)
	assert.Equal(f.t, reason, c.Reason, c.Message)
	if phase == infrav1alpha1.PhaseRejected {
		a := meta.FindStatusCondition(req.Status.Conditions, RecoveryConditionApproved)
		require.NotNil(f.t, a)
		assert.Equal(f.t, metav1.ConditionFalse, a.Status)
		assert.Equal(f.t, reason, a.Reason)
	}
	assert.False(f.t, f.consumed(req), "a placement_delete is never consumed by this release")
	return c
}

// createVM creates VirtualMachine ns/name of the fixture's Provider
// (finalizers, when given, keep it while it is deleted).
func (f *placementFixture) createVM(ns, name string, finalizers ...string) *infrav1beta1.VirtualMachine {
	f.t.Helper()
	vm := &infrav1beta1.VirtualMachine{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, Finalizers: finalizers},
		Spec: infrav1beta1.VirtualMachineSpec{ProviderRef: infrav1beta1.ObjectRef{Name: f.provider.Name},
			ClassRef: infrav1beta1.ObjectRef{Name: "small"}, ImageRef: &infrav1beta1.ObjectRef{Name: "image"}}}
	require.NoError(f.t, f.cl.Create(context.Background(), vm))
	return vm
}

// otherNamespace creates a namespace of its own.
func (f *placementFixture) otherNamespace() string {
	f.t.Helper()
	ns := "pd-" + krand.String(8)
	_, err := f.admin.CoreV1().Namespaces().Create(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}},
		metav1.CreateOptions{})
	require.NoError(f.t, err)
	return ns
}

// An approved placement_delete whose VM is gone and whose host's fresh,
// verified evidence holds (PRESENT; a measured residue report listing the
// placement as the request's Provider's record of the request's VM) stays
// Approved with PlacementDeletePending: nothing is consumed and nothing is
// sent, even after the APIService settled and after a restart. The host is
// asked about exactly the request's placement. Without the evaluator the
// request stays Approved, unjudged.
func TestPlacementDelete_ApprovedWithEvidence(t *testing.T) {
	f := newPlacementFixture(t)
	req := f.file("pd", "h1", nil)
	req = f.run(req)
	c := f.requireOutcome(req, infrav1alpha1.PhaseApproved, ReasonPlacementDeletePending)
	assert.Contains(t, c.Message, "not carried out by this manager")
	assert.Contains(t, c.Message, "PRESENT")
	requirePhase(t, req.Status, infrav1alpha1.PhaseApproved, ReasonApproved)
	assert.Equal(t, "h1", f.prover.last.HostID)
	assert.Equal(t, f.vmUID, f.prover.last.VMUID)
	assert.Equal(t, f.ns, f.prover.last.VMNamespace)
	assert.Equal(t, f.vmName, f.prover.last.VMName)
	assert.Equal(t, f.binding, hex.EncodeToString(f.prover.last.BindingID))
	assert.Equal(t, string(f.provider.UID), f.prover.last.Provider.UID)
	require.Len(t, req.Status.Hosts, 1)
	assert.Equal(t, infrav1alpha1.HostStepPending, req.Status.Hosts[0].Step)
	assert.False(t, f.x.Pending(string(f.provider.UID), "h1"), "nothing is sent to the host")

	f.restart()
	f.r.PlacementDeletes = f.px
	req = f.run(req)
	f.requireOutcome(req, infrav1alpha1.PhaseApproved, ReasonPlacementDeletePending)

	// Without the evaluator: Approved, unjudged, never consumed.
	f.r.PlacementDeletes = nil
	plain := f.file("pd-unjudged", "h1", nil)
	plain = f.run(plain)
	requirePhase(t, plain.Status, infrav1alpha1.PhaseApproved, ReasonApproved)
	assert.False(t, f.consumed(plain))
}

// vmPresentMessage is the one message of a VirtualMachine found with the
// placement's uid, by name or by uid alike (no existence oracle).
const vmPresentMessage = "a VirtualMachine with the placement's uid exists; a live VirtualMachine's placement is removed by " +
	"deleting the VirtualMachine"

// The VirtualMachine must be gone. Its object found by namespace and name
// (even when a list misses it), or found anywhere by its uid (the request
// naming another namespace; on any page of the list), rejects the request
// without naming another namespace's object, and asks the host nothing. One
// being deleted is waited for. Another uid at the request's namespace and
// name is another VM: it passes.
func TestPlacementDelete_VMMustBeGone(t *testing.T) {
	t.Run("by-name", func(t *testing.T) { // guard fencing-placement-delete-vm-gone-by-name
		f := newPlacementFixture(t)
		vm := f.createVM(f.ns, "live-vm")
		f.vmName, f.vmUID = vm.Name, string(vm.UID)
		f.px.Reader = hideFromList{Reader: f.cl, uid: vm.UID}
		req := f.run(f.file("pd", "h1", nil))
		c := f.requireOutcome(req, infrav1alpha1.PhaseRejected, ReasonPlacementOwnerPresent)
		assert.Equal(t, vmPresentMessage, c.Message, "found by name: the same message as found by uid")
		assert.Zero(t, f.prover.vmCalls, "the host is not asked")
	})
	t.Run("by-uid-elsewhere", func(t *testing.T) { // guard fencing-placement-delete-vm-gone-by-uid
		f := newPlacementFixture(t)
		other := f.otherNamespace()
		vm := f.createVM(other, "live-vm")
		f.vmUID = string(vm.UID)
		req := f.run(f.file("pd", "h1", nil))
		c := f.requireOutcome(req, infrav1alpha1.PhaseRejected, ReasonPlacementOwnerPresent)
		assert.Equal(t, vmPresentMessage, c.Message, "found by uid: the same message as found by name")
		assert.NotContains(t, c.Message, other, "another namespace's object is never named")
		assert.NotContains(t, c.Message, "live-vm")
		assert.Zero(t, f.prover.vmCalls)
	})
	t.Run("on-a-later-page", func(t *testing.T) { // guard fencing-placement-delete-vm-list-paged
		f := newPlacementFixture(t)
		other := f.otherNamespace()
		f.createVM(other, "aa-decoy")
		vm := f.createVM(other, "zz-live")
		f.vmUID = string(vm.UID)
		f.px.ListPageSize = 1
		req := f.run(f.file("pd", "h1", nil))
		f.requireOutcome(req, infrav1alpha1.PhaseRejected, ReasonPlacementOwnerPresent)
	})
	t.Run("being-deleted", func(t *testing.T) {
		f := newPlacementFixture(t)
		vm := f.createVM(f.ns, "going-vm", "test.virtrigaud.io/hold")
		require.NoError(t, f.cl.Delete(context.Background(), vm))
		f.vmName, f.vmUID = vm.Name, string(vm.UID)
		req := f.run(f.file("pd", "h1", nil))
		f.requireOutcome(req, infrav1alpha1.PhaseApproved, ReasonPlacementOwnerPresent)
		cur := &infrav1beta1.VirtualMachine{}
		require.NoError(t, f.cl.Get(context.Background(), client.ObjectKeyFromObject(vm), cur))
		cur.Finalizers = nil
		require.NoError(t, f.cl.Update(context.Background(), cur))
		req = f.reconcile(req)
		f.requireOutcome(req, infrav1alpha1.PhaseApproved, ReasonPlacementDeletePending)
	})
	t.Run("other-uid-at-the-name", func(t *testing.T) {
		f := newPlacementFixture(t)
		f.createVM(f.ns, f.vmName)
		req := f.run(f.file("pd", "h1", nil))
		f.requireOutcome(req, infrav1alpha1.PhaseApproved, ReasonPlacementDeletePending)
	})
}

// The request's host must be a Host of the target Provider (another
// Provider's Host, or none, rejects the request), and a Provider its
// fencing authority holds is waited for.
func TestPlacementDelete_HostOfProvider(t *testing.T) {
	f := newPlacementFixture(t)
	other := f.run(f.file("pd-other", "h-other", nil)) // guard fencing-placement-delete-host-of-provider
	c := f.requireOutcome(other, infrav1alpha1.PhaseRejected, ReasonPreconditionFailed)
	assert.Contains(t, c.Message, "not a Host of the request's Provider")
	assert.Zero(t, f.prover.vmCalls)
	missing := f.run(f.file("pd-missing", "h-none", nil))
	f.requireOutcome(missing, infrav1alpha1.PhaseRejected, ReasonPreconditionFailed)

	// An authority that does not lead holds every Provider (guard
	// fencing-placement-delete-provider-held).
	f.px.Authority = logAuthority(t, f.admin, newTestLock(t, f.admin, f.ns, "deposed-"+newUID()[:8]), f.log.log, nil, nil)
	held := f.run(f.file("pd-held", "h1", nil))
	c = f.requireOutcome(held, infrav1alpha1.PhaseApproved, ReasonPreconditionFailed)
	assert.Contains(t, c.Message, "held")
	assert.Zero(t, f.prover.vmCalls)
}

// The host's evidence, end to end: what it signs about the placement and
// its residue report decide; a refusal is final only when the evidence is
// verified and says the placement is not this request's to delete. Nothing
// is consumed either way.
func TestPlacementDelete_HostEvidence(t *testing.T) {
	for _, tc := range []struct {
		name   string
		stop   bool
		vm     func(*ClaimPlacementAnswer)
		res    func(*PlacementResidueAnswer)
		phase  infrav1alpha1.FencingRecoveryPhase
		reason string
	}{
		{name: "deleted", vm: func(a *ClaimPlacementAnswer) { a.Presence = providerv1.VMPresence_VM_PRESENCE_DELETED },
			phase: infrav1alpha1.PhaseRejected, reason: ReasonPlacementAlreadyDeleted},
		{name: "no-record", vm: func(a *ClaimPlacementAnswer) { a.Presence = providerv1.VMPresence_VM_PRESENCE_NO_RECORD },
			phase: infrav1alpha1.PhaseRejected, reason: ReasonPlacementNotHeld},
		{name: "other-binding", vm: func(a *ClaimPlacementAnswer) { a.Presence = providerv1.VMPresence_VM_PRESENCE_OTHER_BINDING },
			phase: infrav1alpha1.PhaseRejected, reason: ReasonPlacementNotHeld},
		{name: "creating", vm: func(a *ClaimPlacementAnswer) { a.Presence = providerv1.VMPresence_VM_PRESENCE_CREATING },
			phase: infrav1alpha1.PhaseApproved, reason: ReasonPlacementBusy},
		{name: "busy", stop: true, res: func(r *PlacementResidueAnswer) { r.Report.Placements[0].BusyOpId = bytes.Repeat([]byte{9}, 16) },
			phase: infrav1alpha1.PhaseApproved, reason: ReasonPlacementBusy},
		{name: "unverified", vm: func(a *ClaimPlacementAnswer) { a.Verified = false },
			phase: infrav1alpha1.PhaseApproved, reason: ReasonPlacementEvidenceMissing},
		{name: "stale", vm: func(a *ClaimPlacementAnswer) { a.VerifiedAt = a.VerifiedAt.Add(-PlacementEvidenceMaxAge - time.Second) },
			phase: infrav1alpha1.PhaseApproved, reason: ReasonPlacementEvidenceMissing},
		{name: "no-residue-report", res: func(r *PlacementResidueAnswer) { r.Report = nil },
			phase: infrav1alpha1.PhaseApproved, reason: ReasonPlacementResidueUnreported},
		{name: "owner-mismatch", res: func(r *PlacementResidueAnswer) { r.Report.Placements[0].OwnerName = "someone-else" },
			phase: infrav1alpha1.PhaseRejected, reason: ReasonPlacementOwnerMismatch},
		{name: "provider-mismatch", res: func(r *PlacementResidueAnswer) { r.Report.Placements[0].ProviderUid = newUID() },
			phase: infrav1alpha1.PhaseRejected, reason: ReasonProviderMismatch},
		{name: "running-refuse", res: func(r *PlacementResidueAnswer) { r.Report.Placements[0].VmmRunning = true },
			phase: infrav1alpha1.PhaseApproved, reason: ReasonPlacementVMRunning},
		{name: "running-stop", stop: true, res: func(r *PlacementResidueAnswer) { r.Report.Placements[0].VmmRunning = true },
			phase: infrav1alpha1.PhaseApproved, reason: ReasonPlacementDeletePending},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPlacementFixture(t)
			f.prover.editVM, f.prover.editRes = tc.vm, tc.res
			req := f.run(f.file("pd", "h1", func(p *infrav1alpha1.PlacementDeleteParameters) {
				if tc.stop {
					p.WhenRunning = infrav1alpha1.PlacementWhenRunningStop
				}
			}))
			c := f.requireOutcome(req, tc.phase, tc.reason)
			assert.NotContains(t, c.Message, "someone-else", "a recorded owner is never named")
			if tc.name == "running-stop" {
				assert.Contains(t, c.Message, "whenRunning: Stop")
			}
		})
	}
}

// Who may file and approve: the operation requester's verbs do not include
// placement_delete (rejected, RequesterNotAuthorized); the placement
// requester's verb alone does. A self-approval never counts; the regulated
// profile counts no approval (two would be needed). Nothing is consumed.
func TestPlacementDelete_ApprovalRules(t *testing.T) {
	ctx := context.Background()
	f := newPlacementFixture(t)
	roles := map[string][]string{
		"operation-requester": {string(infrav1alpha1.ActionOperationReinspect), string(infrav1alpha1.ActionOperationRelease),
			string(infrav1alpha1.ActionClaimRelease)},
		"placement-requester": {string(infrav1alpha1.ActionPlacementDelete)},
	}
	users := map[string]string{"operation-requester": "erin", "placement-requester": "frank"}
	for role, verbs := range roles {
		_, err := f.admin.RbacV1().Roles(f.ns).Create(ctx, &rbacv1.Role{
			ObjectMeta: metav1.ObjectMeta{Name: role},
			Rules: []rbacv1.PolicyRule{
				{APIGroups: []string{infrav1alpha1.GroupVersion.Group}, Resources: []string{RecoveryRequestResource},
					Verbs: []string{"create", "get", "list", "watch"}},
				{APIGroups: []string{infrav1alpha1.GroupVersion.Group}, Resources: []string{"providers/fencing"}, Verbs: verbs},
			},
		}, metav1.CreateOptions{})
		require.NoError(t, err)
		_, err = f.admin.RbacV1().RoleBindings(f.ns).Create(ctx, roleBindingFor(role, role, users[role]), metav1.CreateOptions{})
		require.NoError(t, err)
	}
	byRole := func(name string, u testUser) *infrav1alpha1.FencingRecoveryRequest {
		req := f.hostActionFixture.file(u, name, func(r *infrav1alpha1.FencingRecoveryRequest) {
			r.Spec.Action, r.Spec.Hosts = infrav1alpha1.ActionPlacementDelete, []string{"h1"}
			f.params(nil)(r)
		})
		f.approve(bob, req, infrav1alpha1.DecisionApprove, nil)
		return f.run(req)
	}
	denied := byRole("pd-erin", testUser{name: "erin"})
	requirePhase(t, denied.Status, infrav1alpha1.PhaseRejected, ReasonRequesterNotAuthorized)
	assert.False(t, f.consumed(denied))
	assert.Zero(t, f.prover.vmCalls, "the host is not asked for a request its requester may not file")

	allowed := byRole("pd-frank", testUser{name: "frank"})
	f.requireOutcome(allowed, infrav1alpha1.PhaseApproved, ReasonPlacementDeletePending)

	self := f.hostActionFixture.file(alice, "pd-self", func(r *infrav1alpha1.FencingRecoveryRequest) {
		r.Spec.Action, r.Spec.Hosts = infrav1alpha1.ActionPlacementDelete, []string{"h1"}
		f.params(nil)(r)
	})
	f.approve(alice, self, infrav1alpha1.DecisionApprove, nil)
	self = f.run(self)
	requirePhase(t, self.Status, infrav1alpha1.PhasePending, ReasonAwaitingApprovals)
	assert.False(t, f.consumed(self))

	f.r.Profile = RecoveryProfileRegulated
	reg := f.file("pd-regulated", "h1", nil)
	f.approve(carol, reg, infrav1alpha1.DecisionApprove, nil)
	reg = f.run(reg)
	requirePhase(t, reg.Status, infrav1alpha1.PhasePending, ReasonAwaitingApprovals)
	assert.Contains(t, meta.FindStatusCondition(reg.Status.Conditions, RecoveryConditionApproved).Message, "0 of 2 approvals")
	assert.False(t, f.consumed(reg))
}

// The CRD: placementDelete is required for placement_delete and only for
// it, the request names exactly one host, the binding is 32 lower-case hex
// characters, whenRunning is Refuse or Stop and defaults to Refuse.
func TestPlacementDelete_CRDValidation(t *testing.T) {
	f := newPlacementFixture(t)
	cl, cs := as(t, f.cfg, alice)
	id := identityOf(t, cs)
	create := func(name string, edit func(*infrav1alpha1.FencingRecoveryRequest)) error {
		r := newRequest(f.ns, name, id, f.provider.Name, string(f.provider.UID))
		r.Spec.Action, r.Spec.Hosts = infrav1alpha1.ActionPlacementDelete, []string{"h1"}
		f.params(nil)(r)
		edit(r)
		return cl.Create(context.Background(), r)
	}
	for name, edit := range map[string]func(*infrav1alpha1.FencingRecoveryRequest){
		"no-params":   func(r *infrav1alpha1.FencingRecoveryRequest) { r.Spec.Parameters = nil },
		"other-param": func(r *infrav1alpha1.FencingRecoveryRequest) { r.Spec.Action = infrav1alpha1.ActionQuarantine },
		"no-host":     func(r *infrav1alpha1.FencingRecoveryRequest) { r.Spec.Hosts = nil },
		"two-hosts":   func(r *infrav1alpha1.FencingRecoveryRequest) { r.Spec.Hosts = []string{"h1", "h2"} },
		"binding":     func(r *infrav1alpha1.FencingRecoveryRequest) { r.Spec.Parameters.PlacementDelete.BindingID = "CD" },
		"when":        func(r *infrav1alpha1.FencingRecoveryRequest) { r.Spec.Parameters.PlacementDelete.WhenRunning = "Kill" },
		"no-vm-uid":   func(r *infrav1alpha1.FencingRecoveryRequest) { r.Spec.Parameters.PlacementDelete.VM.UID = "" },
	} {
		assert.Error(t, create("bad-"+name, edit), name)
	}
	require.NoError(t, create("defaulted", func(*infrav1alpha1.FencingRecoveryRequest) {}))
	got := &infrav1alpha1.FencingRecoveryRequest{}
	require.NoError(t, f.cl.Get(context.Background(), types.NamespacedName{Namespace: f.ns, Name: "defaulted"}, got))
	assert.Equal(t, infrav1alpha1.PlacementWhenRunningRefuse, got.Spec.Parameters.PlacementDelete.WhenRunning)
}
