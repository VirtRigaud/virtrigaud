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
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/fencing"
	"github.com/projectbeskar/virtrigaud/internal/operation"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// leftoverOp is the operation that holds the test placements.
var leftoverOp = bytes.Repeat([]byte{0x0c}, 16)

// TestHostResidue_Leftover: HostResidue names an operation of a gone
// VirtualMachine that nothing settles by itself, with the recovery request
// that does, and clears once its placement is gone. An operation of a
// VirtualMachine that exists, one that may still run (guard
// leftover-stopped-only), and one of a snapshot older than the finding that
// the VirtualMachine is gone (guard leftover-settled-snapshot: an ordinary
// Delete that just finished) are not reported. The owner is never named.
func TestHostResidue_Leftover(t *testing.T) {
	ctx := context.Background()
	const typ = infravirtrigaudiov1beta1.HostConditionResidue
	executing := providerv1.OperationRecordState_OPERATION_RECORD_STATE_EXECUTING
	state := executing
	var report func() *providerv1.ResidueReport
	f := newResidueFixture(t, &report)
	report = func() *providerv1.ResidueReport {
		r := residueTestReport()
		p := r.Placements[0]
		p.BusyOpId, p.BusyState = leftoverOp, state
		return r
	}
	uid := types.UID(residueTestReport().Placements[0].GetVmUid())
	vm := &infravirtrigaudiov1beta1.VirtualMachine{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-b", Name: residueOwner, UID: uid}}
	require.NoError(t, f.r.Create(ctx, vm))
	term := operation.Epoch{Counter: 9, Holder: fid(0xE9)}
	trust, ok := f.r.HostAnswers.Trust.(*staticTrust)
	require.True(t, ok)
	enrol := trust.hosts["host-alpha"].trust.Enrolment.EnrolmentID
	stop := func(orphans map[string][]string) {
		f.r.HostAnswers.Fencing = &fakeFencingAuthority{epochs: map[string]operation.Epoch{string(f.provider.UID): term}}
		f.r.HostAnswers.updateFencing(f.provider, "host-alpha", func(st *hostFencingState) {
			st.enrolment, st.activated, st.complete, st.orphans = enrol, term, true, orphans
		})
	}
	next := func() *infravirtrigaudiov1beta1.Host {
		f.clock.advance(time.Minute)
		retakeResidue(f)
		return f.reconcile(t)
	}

	stop(map[string][]string{string(uid): {hex.EncodeToString(leftoverOp)}})
	requireCond(t, next(), typ, metav1.ConditionFalse, infravirtrigaudiov1beta1.HostReasonResidueNone)

	require.NoError(t, f.r.Delete(ctx, vm))
	f.clock.advance(time.Minute)
	requireCond(t, f.reconcile(t), typ, metav1.ConditionFalse, infravirtrigaudiov1beta1.HostReasonResidueNone)
	c := requireCond(t, next(), typ, metav1.ConditionTrue, infravirtrigaudiov1beta1.HostReasonResidueLeftoverOperation)
	op := hex.EncodeToString(leftoverOp)
	assert.Contains(t, c.Message, "operation "+op+" (EXECUTING)")
	assert.Contains(t, c.Message, "operation_release that names opID "+op)
	assert.Contains(t, c.Message, string(uid))
	assert.NotContains(t, c.Message, residueOwner)
	assert.NotContains(t, c.Message, "tenant-b")
	at := c.LastTransitionTime
	c = requireCond(t, next(), typ, metav1.ConditionTrue, infravirtrigaudiov1beta1.HostReasonResidueLeftoverOperation)
	assert.Equal(t, at, c.LastTransitionTime, "an unchanged finding changes nothing")

	// A restarted manager that has not activated the host yet keeps it.
	f.r.leftoverGone.Delete(clusteredNS + "/host-alpha")
	f.r.HostAnswers.updateFencing(f.provider, "host-alpha", func(st *hostFencingState) { *st = hostFencingState{} })
	c = requireCond(t, next(), typ, metav1.ConditionTrue, infravirtrigaudiov1beta1.HostReasonResidueLeftoverOperation)
	assert.Equal(t, at, c.LastTransitionTime)

	// Not stopped: it may still run.
	stop(nil)
	requireCond(t, next(), typ, metav1.ConditionFalse, infravirtrigaudiov1beta1.HostReasonResidueNone)

	// A placement_delete that delivers its own Delete again is not left over.
	stop(map[string][]string{string(uid): {hex.EncodeToString(leftoverOp)}})
	f.r.HostAnswers.PlacementDeletes = delivers{hex.EncodeToString(leftoverOp): true}
	requireCond(t, next(), typ, metav1.ConditionFalse, infravirtrigaudiov1beta1.HostReasonResidueNone)
	f.r.HostAnswers.PlacementDeletes = delivers{}
	requireCond(t, next(), typ, metav1.ConditionTrue, infravirtrigaudiov1beta1.HostReasonResidueLeftoverOperation)

	// Held, then released: the next step of the way out.
	state = providerv1.OperationRecordState_OPERATION_RECORD_STATE_OUTCOME_UNKNOWN
	c = requireCond(t, next(), typ, metav1.ConditionTrue, infravirtrigaudiov1beta1.HostReasonResidueLeftoverOperation)
	assert.Contains(t, c.Message, "operation_reinspect or operation_release")
	state = providerv1.OperationRecordState_OPERATION_RECORD_STATE_FAILED_DIRTY
	c = requireCond(t, next(), typ, metav1.ConditionTrue, infravirtrigaudiov1beta1.HostReasonResidueLeftoverOperation)
	assert.Contains(t, c.Message, "file a placement_delete")

	// The placement is gone.
	report = func() *providerv1.ResidueReport {
		return &providerv1.ResidueReport{State: providerv1.ResidueReportState_RESIDUE_REPORT_STATE_MEASURED}
	}
	requireCond(t, next(), typ, metav1.ConditionFalse, infravirtrigaudiov1beta1.HostReasonResidueNone)
	_, kept := f.r.leftoverGone.Load(clusteredNS + "/host-alpha")
	assert.False(t, kept)
}

// delivers are the operations (hex) a placement_delete delivers again.
type delivers map[string]bool

func (d delivers) Delivers(op []byte) bool { return d[hex.EncodeToString(op)] }

// TestHostResidue_LeftoverVMGone: only a VirtualMachine that is positively
// gone counts: one of the same name with another uid does not stand for it,
// and a VirtualMachine that cannot be read, or a placement without a recorded
// owner, is not reported.
func TestHostResidue_LeftoverVMGone(t *testing.T) {
	f := newPDDeliveryFixture(t)
	now := time.Now()
	p := &providerv1.ResiduePlacement{VmUid: "vm-uid", BindingId: bytes.Repeat([]byte{1}, 16), OwnerNamespace: "ns", OwnerName: "vm",
		BusyOpId: leftoverOp, BusyState: providerv1.OperationRecordState_OPERATION_RECORD_STATE_FAILED_DIRTY}
	host := &infravirtrigaudiov1beta1.Host{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "h1"}}
	leftovers := func(p *providerv1.ResiduePlacement, getErr error, vms ...client.Object) int {
		t.Helper()
		b := fake.NewClientBuilder().WithScheme(cloudInitScheme(t)).WithObjects(vms...)
		b.WithInterceptorFuncs(interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object,
			opts ...client.GetOption) error {
			if getErr != nil {
				return getErr
			}
			return c.Get(ctx, key, obj, opts...)
		}})
		clock := now
		f.h.Now = func() time.Time { return clock }
		r := &HostReconciler{Client: b.Build(), HostAnswers: f.h}
		rep := &providerv1.ResidueReport{Placements: []*providerv1.ResiduePlacement{p}}
		require.Empty(t, r.hostLeftovers(context.Background(), f.prov, host, f.enrol, rep), "first seen now")
		clock = clock.Add(time.Minute)
		return len(r.hostLeftovers(context.Background(), f.prov, host, f.enrol, rep))
	}
	vm := func(uid string) client.Object {
		return &infravirtrigaudiov1beta1.VirtualMachine{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "vm", UID: types.UID(uid)}}
	}
	assert.Equal(t, 1, leftovers(p, nil), "gone")
	assert.Equal(t, 1, leftovers(p, nil, vm("a-new-vm")), "another VirtualMachine of the same name")
	assert.Zero(t, leftovers(p, nil, vm("vm-uid")), "it exists")
	assert.Zero(t, leftovers(p, errors.New("the API server is unavailable")), "not known")
	noOwner := proto.CloneOf(p)
	noOwner.OwnerNamespace, noOwner.OwnerName = "", ""
	assert.Zero(t, leftovers(noOwner, nil), "no recorded owner")
}

// TestHostResidue_LeftoverMessage: a more serious finding keeps its reason
// and the message names the operation too; the names are bounded.
func TestHostResidue_LeftoverMessage(t *testing.T) {
	m := &infravirtrigaudiov1beta1.HostAgentResidueStatus{Measured: true, Counts: []infravirtrigaudiov1beta1.HostAgentResidueCount{
		{Class: infravirtrigaudiov1beta1.HostResidueUnrecorded, Kind: infravirtrigaudiov1beta1.HostResidueTAP, Count: 1}}}
	st, reason, msg := residueCondition(m, "op-1", "op-2", "op-3", "op-4", "op-5")
	assert.Equal(t, metav1.ConditionTrue, st)
	assert.Equal(t, infravirtrigaudiov1beta1.HostReasonResidueUnrecorded, reason)
	assert.True(t, strings.HasPrefix(msg, "op-1; op-2; op-3; and 2 more"), msg)
	assert.Contains(t, msg, "does not record as a live VM's")
}

// TestFencingManager_InheritedAt: an operation counts as stopped only from a
// complete activation run at the term's epoch, under the host's enrolment,
// that listed it, and while nothing re-sent it.
func TestFencingManager_InheritedAt(t *testing.T) {
	f := newPDDeliveryFixture(t)
	op := hex.EncodeToString(leftoverOp)
	ref := fencing.ProviderRef{Namespace: f.prov.Namespace, Name: f.prov.Name, UID: string(f.prov.UID)}
	stopped := func(enrol []byte) bool {
		ok, why := f.p.OperationInherited(ref, "h1", enrol, leftoverOp)
		assert.Equal(t, ok, why == "", why)
		return ok
	}
	set := func(e func(*hostFencingState)) { f.h.updateFencing(f.prov, "h1", e) }
	assert.False(t, stopped(f.enrol), "not listed")
	set(func(st *hostFencingState) { st.orphans = map[string][]string{"vm-uid": {"other", op}} })
	assert.True(t, stopped(f.enrol))
	assert.False(t, stopped(fid(0x32)), "another enrolment")
	set(func(st *hostFencingState) { st.complete = false })
	assert.False(t, stopped(f.enrol), "an incomplete run")
	set(func(st *hostFencingState) {
		st.complete, st.activated = true, operation.Epoch{Counter: 8, Holder: fid(0xE8)}
	})
	assert.False(t, stopped(f.enrol), "an earlier term")
	set(func(st *hostFencingState) {
		st.activated, st.orphans, st.adopt = f.term, nil, map[string]bool{op: true}
	})
	assert.True(t, stopped(f.enrol), "listed while its VirtualMachine still existed")
	f.h.adoptionSent(f.prov, "h1", op)
	assert.False(t, stopped(f.enrol), "sent again, not checked yet")
	_, why := f.p.OperationInherited(ref, "h1", f.enrol, leftoverOp)
	assert.Contains(t, why, "was sent to the host again")

	assert.Equal(t, f.h.hosts[hostAnswerKey(f.prov, "h1")].hostAPIVersion, f.p.AgentAPIVersion(ref, "h1"))
	assert.Zero(t, f.p.AgentAPIVersion(ref, "h2"))
}

// TestFencingManager_PlacementResent: a placement delete's own Delete that
// is delivered again is adopted by its host, whether or not the answer
// arrives: from then on it no longer counts as stopped (guard
// placement-resent-adopts); a delivery that sends nothing changes nothing.
func TestFencingManager_PlacementResent(t *testing.T) {
	ctx := context.Background()
	f := newPDDeliveryFixture(t)
	o := f.order()
	op := hex.EncodeToString(o.OpID)
	f.h.updateFencing(f.prov, "h1", func(st *hostFencingState) { st.orphans = map[string][]string{"vm-uid": {op}, "other": {"x"}} })
	before := f.h.fencingOf(f.prov, "h1").orphans
	old := f.order()
	old.Epoch = operation.Epoch{Counter: 8, Holder: fid(0xE8)}
	_, err := f.p.DeliverPlacementDelete(ctx, old)
	require.ErrorIs(t, err, fencing.ErrPlacementDeleteNotReady)
	ok, _ := f.p.OperationInherited(o.Provider, "h1", f.enrol, o.OpID)
	assert.True(t, ok)
	_, err = f.p.DeliverPlacementDelete(ctx, o)
	require.Error(t, err, "no signed answer")
	require.Len(t, f.client.orders, 1)
	ok, _ = f.p.OperationInherited(o.Provider, "h1", f.enrol, o.OpID)
	assert.False(t, ok)
	st := f.h.fencingOf(f.prov, "h1")
	assert.True(t, st.sent[op], "the next adoption check decides")
	assert.EqualValues(t, 2, st.sentMark[op], "marked before and after the send")
	assert.Equal(t, map[string][]string{"other": {"x"}}, st.orphans)
	assert.Equal(t, []string{op}, before["vm-uid"], "an earlier copy is untouched")

	// One a check still found listed (the adopt set) is taken out of it too.
	f.h.updateFencing(f.prov, "h1", func(st *hostFencingState) { st.adopt, st.sent = map[string]bool{op: true}, nil })
	f.h.inheritedResent(f.prov, "h1", op)
	st = f.h.fencingOf(f.prov, "h1")
	assert.False(t, st.adopt[op])
	assert.True(t, st.sent[op])
}
