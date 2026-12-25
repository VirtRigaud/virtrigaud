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
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	krecord "k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infrav1alpha1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1alpha1"
	infrav1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/agent/answer"
	"github.com/projectbeskar/virtrigaud/internal/agent/executor"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal/journaltest"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	"github.com/projectbeskar/virtrigaud/internal/operation"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// The placement delete executor end to end, against the agent's real
// operation store in fencing mode (opstore.Store: enrolment, attestation,
// activation, a completed Create of the placement, AdminDelete admission,
// the Delete run and its VM tombstone), the real authority log and the
// envtest API server. The host side (fencing.PlacementDeleteHost) answers
// from that store; what the wire and the signatures add is tested in the
// controller package.

// pdExec is the host's in-process executor: one Once step per operation,
// and the VMM state the store reads under the VM's lock.
type pdExec struct {
	mu      sync.Mutex
	vmm     bool
	effects map[string]int
	// failCreate and failDelete fail a Create's or a Delete's step in doubt
	// (its effect unknown); probe fails every inspection.
	failCreate error
	failDelete error
	probe      error
	// dirtyCreate gives a Create a second step, settle, that fails and
	// whose effect is absent: the Create, irreversible after its Once
	// step, ends FAILED_DIRTY{effect_error} on its own.
	dirtyCreate bool
	// onDelete, when set, runs at the start of a Delete's step, outside the
	// lock.
	onDelete func()
}

// stepSettle is the dirty Create's second step (pdExec.dirtyCreate).
const stepSettle = "settle"

func (e *pdExec) Plan(kind providerv1.OperationKind) ([]executor.Step, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if kind == providerv1.OperationKind_OPERATION_KIND_CREATE && e.dirtyCreate {
		return []executor.Step{{Name: "effect", Once: true}, {Name: stepSettle}}, nil
	}
	return []executor.Step{{Name: "effect", Once: true}}, nil
}

func (e *pdExec) Run(_ context.Context, op executor.Operation, st executor.Step) error {
	e.mu.Lock()
	hook := e.onDelete
	e.mu.Unlock()
	if hook != nil && op.Kind == providerv1.OperationKind_OPERATION_KIND_DELETE {
		hook()
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if st.Name == stepSettle {
		return errors.New("the VMM is gone")
	}
	if op.Kind == providerv1.OperationKind_OPERATION_KIND_CREATE && e.failCreate != nil {
		return e.failCreate
	}
	if op.Kind == providerv1.OperationKind_OPERATION_KIND_DELETE && e.failDelete != nil {
		return e.failDelete
	}
	e.effects[hex.EncodeToString(op.OpID)]++
	if op.Kind == providerv1.OperationKind_OPERATION_KIND_DELETE {
		e.vmm = false
	}
	return nil
}

func (e *pdExec) Inspect(_ context.Context, op executor.Operation, st executor.Step) (executor.Evidence, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.probe != nil {
		return executor.EvidenceUnknown, e.probe
	}
	if st.Name == stepSettle {
		return executor.EvidenceAbsent, nil
	}
	if e.effects[hex.EncodeToString(op.OpID)] > 0 {
		return executor.EvidencePresent, nil
	}
	return executor.EvidenceAbsent, nil
}

func (e *pdExec) Goal(_ context.Context, op executor.Operation, _ executor.Step) (bool, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.effects[hex.EncodeToString(op.OpID)] > 0, nil
}

// HoldVM implements executor.VMHolder.
func (e *pdExec) HoldVM(context.Context, string) (func(), bool, error) {
	e.mu.Lock()
	vmm := e.vmm
	e.mu.Unlock()
	return func() {}, vmm, nil
}

// deletes counts the Delete runs.
func (e *pdExec) deletes(ops [][]byte) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	n := 0
	for _, op := range ops {
		n += e.effects[hex.EncodeToString(op)]
	}
	return n
}

// storeHost is a host of the request's Provider in fencing mode, answering
// from the agent's operation store (see the top of this file).
type storeHost struct {
	t           *testing.T
	name        string
	providerUID string
	exec        *pdExec
	s           *opstore.Store
	enrol       []byte
	session     []byte
	epoch       opstore.Epoch
	vmUID       string
	binding     []byte
	ownerNS     string
	ownerName   string
	now         func() time.Time

	mu sync.Mutex
	// residueRunning is the VMM state the residue report shows (the
	// snapshot may be older than the VMM state the store reads).
	residueRunning bool
	// unreachable fails every answer and delivery.
	unreachable bool
	// notReady makes a delivery send nothing (ErrPlacementDeleteNotReady).
	notReady bool
	// unsupported answers a delivery as an agent that does not serve it.
	unsupported bool
	// deliverOverride, when set, answers a delivery instead of the store
	// (true) after it was counted.
	deliverOverride func(o PlacementDeleteOrder) (PlacementDeleteDelivery, bool)
	// verifyRecord, when set, judges every delivered record as a host
	// running the regulated profile does: a non-empty refusal reason is
	// answered REFUSED and nothing is admitted.
	verifyRecord func(*providerv1.EALRecord) string
	// opOverride, when set, edits one operation answer and is cleared.
	opOverride func(*PlacementOperationAnswer)
	// editOp, editVM and editRes edit every answer.
	editOp  func(*PlacementOperationAnswer)
	editVM  func(*ClaimPlacementAnswer)
	editRes func(*PlacementResidueAnswer)
	// onEvidence runs before each answer about the placement (n from 1).
	onEvidence func(n int)
	evidence   int
	answers    int
	// orders are the deliveries that reached the host; admissions the
	// store's results.
	orders     []PlacementDeleteOrder
	admissions []opstore.AdminDeleteResult
	// admitted are the op_ids the store admitted.
	admitted [][]byte
	// createOp is the op_id of the placement's Create; heldAsked counts the
	// answers about an operation of the active enrolment.
	createOp  []byte
	heldAsked int
	// apiVersion is the agent API version the manager holds for the host
	// (0: the current one). resent makes an operation count as sent again
	// and not checked yet.
	apiVersion uint32
	resent     bool
	// issued maps every answer digest the host gave (hex) to what it was
	// about ("vm", "residue", "op").
	issued map[string]string
}

// newStoreHost enrols a fencing-mode store for providerUID as host name,
// attests and activates it, and completes a Create of the placement (vmUID,
// binding) owned by ownerNS/ownerName.
func newStoreHost(t *testing.T, providerUID, name, vmUID, ownerNS, ownerName string, binding []byte, now func() time.Time) *storeHost {
	t.Helper()
	return newStoreHostWith(t, providerUID, name, vmUID, ownerNS, ownerName, binding, now, createCompletes)
}

// createEnd is how the placement's Create of a storeHost ends.
type createEnd int

const (
	// createCompletes: the Create completes.
	createCompletes createEnd = iota
	// createHeldUnknown: the Create's step fails in doubt and its
	// inspection fails too, so the store holds the Create OUTCOME_UNKNOWN
	// and the placement CREATING and busy.
	createHeldUnknown
	// createFailsDirty: the Create's Once step runs, its next step fails
	// with its effect absent, so the store ends the Create
	// FAILED_DIRTY{effect_error} on its own and the placement stays busy
	// with it.
	createFailsDirty
	// createAccepted: the Create is accepted and never run.
	createAccepted
	// createExecuting: no host helper answers the Create's step or its
	// inspection, so the store keeps the Create EXECUTING.
	createExecuting
)

// newStoreHostWith is newStoreHost, the Create ending as end says.
func newStoreHostWith(t *testing.T, providerUID, name, vmUID, ownerNS, ownerName string, binding []byte, now func() time.Time,
	end createEnd) *storeHost {
	t.Helper()
	ctx := context.Background()
	held := end == createHeldUnknown
	h := &storeHost{t: t, name: name, providerUID: providerUID, exec: &pdExec{effects: map[string]int{}, dirtyCreate: end == createFailsDirty}, enrol: rid16(),
		session: rid16(), epoch: opstore.Epoch{Counter: 101, Holder: bytes.Repeat([]byte{1}, 16)}, vmUID: vmUID,
		binding: bytes.Clone(binding), ownerNS: ownerNS, ownerName: ownerName, now: now}
	s, err := opstore.Open(ctx, opstore.Options{Journal: journal.Options{Dir: journaltest.FastTempDir(t), FS: journaltest.NewMemFS(),
		OpenTimeout: time.Second}, Executor: h.exec, Fencing: true,
		InspectAttempts: 2, InspectBackoff: 10 * time.Millisecond, InspectBudget: 5 * time.Second})
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	require.NoError(t, s.EstablishContinuity(ctx))
	_, err = s.Recover(ctx)
	require.NoError(t, err)
	require.NoError(t, s.Enrol(ctx, opstore.Enrolment{HostID: name, ID: h.enrol, ProviderUID: providerUID, InstallID: rid16(),
		StartEpoch: 2, FenceFloor: 100}))
	st, ok, err := s.Fencing(ctx)
	require.NoError(t, err)
	require.True(t, ok)
	res, err := s.Attest(ctx, opstore.AttestRequest{Session: h.session, Ledger: s.Position(), Fencing: &opstore.AttestFencing{
		Grant: opstore.AuthorityGrant{EnrolmentID: h.enrol, Epoch: st.HW, Generation: max(st.MinGeneration, 1), EALSeq: 1,
			Grant: []byte("attest")}, IssuedFloor: st.HW.Counter, HWAcked: st.HW}})
	require.NoError(t, err)
	require.Empty(t, res.Quarantined)
	_, err = s.Activate(ctx, opstore.ActivateRequest{Session: h.session, Grant: opstore.AuthorityGrant{EnrolmentID: h.enrol,
		Epoch: h.epoch, Generation: 1, EALSeq: 1, Grant: []byte("activate")}})
	require.NoError(t, err)
	h.s = s
	digest := sha256.Sum256(rid16())
	e := h.epoch
	create := opstore.Request{ProviderUID: providerUID, EnrolmentID: h.enrol, OpID: rid16(), VMUID: vmUID, BindingID: h.binding,
		Kind: providerv1.OperationKind_OPERATION_KIND_CREATE, Attempt: 1, IntentDigest: digest[:],
		MintEpoch: opstore.Epoch{Counter: 2, Holder: h.enrol}, Actor: "provider/test", FencingEpoch: &e, Session: h.session,
		FencingGeneration: 1, OwnerNamespace: ownerNS, OwnerName: ownerName}
	d, err := s.Admit(ctx, create)
	require.NoError(t, err)
	require.Equal(t, opstore.OutcomeAccepted, d.Outcome, "%v", d.Refusal)
	h.createOp = bytes.Clone(create.OpID)
	switch end {
	case createAccepted:
		return h
	case createExecuting:
		gone := fmt.Errorf("vmm helper: %w", executor.ErrHelperUnavailable)
		h.exec.failCreate, h.exec.probe = gone, gone
		v, err := s.Execute(ctx, opstore.OpRef{EnrolmentID: h.enrol, OpID: create.OpID}, []byte("create"))
		require.ErrorIs(t, err, opstore.ErrAwaitingHost)
		require.Equal(t, opstore.StateExecuting, v.State)
		h.exec.failCreate, h.exec.probe = nil, nil // the helper is back
		return h
	}
	if held {
		h.exec.failCreate, h.exec.probe = errors.New("connection reset"), errors.New("probe failed")
	}
	v, err := s.Execute(ctx, opstore.OpRef{EnrolmentID: h.enrol, OpID: create.OpID}, []byte("create"))
	if held {
		require.Equal(t, opstore.StateOutcomeUnknown, v.State, "%v %s", err, v.Reason)
		return h
	}
	if end == createFailsDirty {
		require.Equal(t, opstore.StateFailedDirty, v.State, "%v %s", err, v.Reason)
		require.Equal(t, opstore.ReasonEffectError, v.Reason)
		return h
	}
	require.NoError(t, err)
	require.Equal(t, opstore.StateCompleted, v.State)
	h.exec.vmm = true
	return h
}

// raiseTerm activates the next epoch at the host (a new manager term).
func (h *storeHost) raiseTerm() {
	h.t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	h.epoch = opstore.Epoch{Counter: h.epoch.Counter + 1, Holder: bytes.Repeat([]byte{byte(h.epoch.Counter)}, 16)}
	res, err := h.s.Activate(context.Background(), opstore.ActivateRequest{Session: h.session, Grant: opstore.AuthorityGrant{
		EnrolmentID: h.enrol, Epoch: h.epoch, Generation: 1, EALSeq: h.epoch.Counter, Grant: []byte("activate")}})
	require.NoError(h.t, err)
	require.Equal(h.t, opstore.ActivateApplied, res.Outcome)
}

// OperationInherited implements StoppedOperationProver from the store's own
// list of the operations its activated epoch has not adopted.
func (h *storeHost) OperationInherited(_ ProviderRef, _ string, enrolment, op []byte) (bool, string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.resent {
		return false, "the operation was sent to the host again"
	}
	ops, _, err := h.s.Inherited(context.Background(), nil)
	require.NoError(h.t, err)
	for _, o := range ops {
		if bytes.Equal(o.View.Ref.OpID, op) && bytes.Equal(o.View.Ref.EnrolmentID, enrolment) {
			return true, ""
		}
	}
	return false, "it is not stopped: it may still run"
}

// AgentAPIVersion implements StoppedOperationProver.
func (h *storeHost) AgentAPIVersion(ProviderRef, string) uint32 {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.apiVersion != 0 {
		return h.apiVersion
	}
	return answer.AgentAPIVersion
}

// rid16 is a random 16-byte id.
func rid16() []byte {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return b
}

// presenceOf maps the store's presence to the wire's.
func presenceOf(p opstore.VMPresence) providerv1.VMPresence {
	switch p {
	case opstore.VMPresent:
		return providerv1.VMPresence_VM_PRESENCE_PRESENT
	case opstore.VMCreating:
		return providerv1.VMPresence_VM_PRESENCE_CREATING
	case opstore.VMDeletedPresence:
		return providerv1.VMPresence_VM_PRESENCE_DELETED
	case opstore.VMOtherBinding:
		return providerv1.VMPresence_VM_PRESENCE_OTHER_BINDING
	}
	return providerv1.VMPresence_VM_PRESENCE_NO_RECORD
}

// digestOf is a distinct answer digest.
func (h *storeHost) digestOf(what string) []byte {
	h.answers++
	d := sha256.Sum256([]byte(fmt.Sprintf("%s %s %d", h.name, what, h.answers)))
	if h.issued == nil {
		h.issued = map[string]string{}
	}
	h.issued[hex.EncodeToString(d[:])] = what
	return d[:]
}

// storeID is the store's identifier.
func (h *storeHost) storeID() []byte {
	id := h.s.Position().StoreID
	return id[:]
}

// PlacementAnswer implements PlacementProver (and ClaimProver).
func (h *storeHost) PlacementAnswer(ctx context.Context, q ClaimPlacementQuery) (ClaimPlacementAnswer, error) {
	h.mu.Lock()
	h.evidence++
	n, hook := h.evidence, h.onEvidence
	h.mu.Unlock()
	if hook != nil {
		hook(n)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.unreachable {
		return ClaimPlacementAnswer{}, errors.New("the host cannot be reached")
	}
	v, err := h.s.AnswerVM(ctx, q.VMUID, q.BindingID, 0)
	if err != nil {
		return ClaimPlacementAnswer{}, err
	}
	a := ClaimPlacementAnswer{Verified: true, HostID: h.name, EnrolmentID: bytes.Clone(h.enrol), VMUID: q.VMUID,
		BindingID: bytes.Clone(q.BindingID), Presence: presenceOf(v.Presence), AnswerDigest: h.digestOf("vm"), StoreID: h.storeID(),
		DeleteOpID: bytes.Clone(v.DeleteOpID), VerifiedAt: h.now()}
	if h.editVM != nil {
		h.editVM(&a)
	}
	return a, nil
}

// busyOp is the operation that marks the placement's VM record busy, and its
// state, as the store's residue view reads them (the agent's residue
// snapshot reports them so): nil when none does, or when its state does not
// hold the VM.
func (h *storeHost) busyOp(ctx context.Context) ([]byte, providerv1.OperationRecordState) {
	v, err := h.s.ResidueView(ctx, []string{h.vmUID}, nil)
	require.NoError(h.t, err)
	for _, vm := range v.VMs {
		if vm.VMUID != h.vmUID || !bytes.Equal(vm.Binding, h.binding) || len(vm.BusyOpID) == 0 {
			continue
		}
		st := answer.OpRecordState(vm.BusyState)
		if !hostidentity.ResidueBusyState(st) {
			return nil, providerv1.OperationRecordState_OPERATION_RECORD_STATE_UNSPECIFIED
		}
		return bytes.Clone(vm.BusyOpID), st
	}
	return nil, providerv1.OperationRecordState_OPERATION_RECORD_STATE_UNSPECIFIED
}

// ResidueAnswer implements PlacementProver.
func (h *storeHost) ResidueAnswer(ctx context.Context, _ PlacementResidueQuery) (PlacementResidueAnswer, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.unreachable {
		return PlacementResidueAnswer{}, errors.New("the host cannot be reached")
	}
	v, err := h.s.AnswerVM(ctx, h.vmUID, h.binding, 0)
	if err != nil {
		return PlacementResidueAnswer{}, err
	}
	r := &providerv1.ResidueReport{State: providerv1.ResidueReportState_RESIDUE_REPORT_STATE_MEASURED, SnapshotAgeSeconds: 5}
	if p := presenceOf(v.Presence); p == providerv1.VMPresence_VM_PRESENCE_PRESENT || p == providerv1.VMPresence_VM_PRESENCE_CREATING {
		busy, state := h.busyOp(ctx)
		r.Placements = []*providerv1.ResiduePlacement{{VmUid: h.vmUID, BindingId: bytes.Clone(h.binding), ProviderUid: h.providerUID,
			OwnerNamespace: h.ownerNS, OwnerName: h.ownerName, Presence: p, VmmRunning: h.residueRunning, BusyOpId: busy,
			BusyState: state}}
	}
	a := PlacementResidueAnswer{Verified: true, HostID: h.name, EnrolmentID: bytes.Clone(h.enrol), Report: r,
		AnswerDigest: h.digestOf("residue"), StoreID: h.storeID(), VerifiedAt: h.now()}
	if h.editRes != nil {
		h.editRes(&a)
	}
	return a, nil
}

// OperationAnswer implements PlacementDeleteHost.
func (h *storeHost) OperationAnswer(ctx context.Context, q PlacementOperationQuery) (PlacementOperationAnswer, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.opAnswer(ctx, q.OpID, q.EnrolmentID)
}

// HeldOperationAnswer implements HeldOperationProver: an operation of the
// host's active enrolment.
func (h *storeHost) HeldOperationAnswer(ctx context.Context, q HeldOperationQuery) (PlacementOperationAnswer, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.heldAsked++
	return h.opAnswer(ctx, q.OpID, h.enrol)
}

// opAnswer is the host's answer about the operation op of enrolment; the
// caller holds h.mu.
func (h *storeHost) opAnswer(ctx context.Context, op, enrolment []byte) (PlacementOperationAnswer, error) {
	if h.unreachable {
		return PlacementOperationAnswer{}, errors.New("the host cannot be reached")
	}
	v, err := h.s.AnswerOp(ctx, opstore.OpRef{EnrolmentID: enrolment, OpID: op}, 0)
	if err != nil {
		return PlacementOperationAnswer{}, err
	}
	a := PlacementOperationAnswer{Verified: true, HostID: h.name, EnrolmentID: bytes.Clone(h.enrol), OpID: bytes.Clone(op),
		OpEnrolmentID: bytes.Clone(enrolment), State: answer.RecordState(v), StoreID: h.storeID(), AnswerDigest: h.digestOf("op"),
		VerifiedAt: h.now()}
	if v.Found {
		a.Kind, a.VMUID, a.BindingID, a.IntentDigest, a.OutcomeReason, a.Attempt = v.Op.Kind, v.Op.VMUID, bytes.Clone(v.Op.BindingID),
			bytes.Clone(v.Op.IntentDigest), v.Op.Reason, v.Op.Attempt
	}
	if h.editOp != nil {
		h.editOp(&a)
	}
	if h.opOverride != nil {
		h.opOverride(&a)
		h.opOverride = nil
	}
	return a, nil
}

// DeliverPlacementDelete implements PlacementDeleteHost: the record the
// order carries must name the order's placement and op_id; the store
// admits the Delete with the digest of the record's body as the host's
// verifier hands it.
func (h *storeHost) DeliverPlacementDelete(ctx context.Context, o PlacementDeleteOrder) (PlacementDeleteDelivery, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	switch {
	case h.unreachable:
		return PlacementDeleteDelivery{}, errors.New("the host cannot be reached")
	case h.notReady:
		return PlacementDeleteDelivery{}, fmt.Errorf("%w: the host has not completed its activation", ErrPlacementDeleteNotReady)
	case h.unsupported:
		return PlacementDeleteDelivery{}, fmt.Errorf("%w: unknown method Admin", ErrPlacementDeleteUnsupported)
	}
	h.orders = append(h.orders, o)
	if h.deliverOverride != nil {
		if d, ok := h.deliverOverride(o); ok {
			return d, nil
		}
	}
	sb, digest, err := operation.CeremonyRecordOf(o.Record)
	require.NoError(h.t, err)
	m := &providerv1.EALRecord{}
	require.NoError(h.t, proto.Unmarshal(sb.GetBody(), m))
	pd := m.GetHostAction().GetPlacementDelete()
	require.NotNil(h.t, pd)
	if h.verifyRecord != nil {
		if r := h.verifyRecord(m); r != "" {
			return PlacementDeleteDelivery{Outcome: providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED, Reason: r}, nil
		}
	}
	require.Equal(h.t, o.OpID, pd.GetOpId(), "the order names the record's op_id")
	require.Equal(h.t, o.VMUID, pd.GetVmUid())
	require.Equal(h.t, o.BindingID, pd.GetBindingId())
	require.Equal(h.t, o.RequestUID, m.GetRequestUid())
	require.Equal(h.t, h.storeID(), o.StoreID)
	require.NotZero(h.t, o.Epoch.Counter)
	res, err := h.s.AdminDelete(ctx, opstore.AdminDeleteRequest{Admin: opstore.AdminRequest{EnrolmentID: bytes.Clone(o.EnrolmentID),
		Epoch: h.epoch, Generation: 1, Action: opstore.AdminActionPlacementDelete, RequestUID: o.RequestUID,
		StoreID: bytes.Clone(o.StoreID)}, ProviderUID: o.Provider.UID, Session: bytes.Clone(h.session), OpID: bytes.Clone(o.OpID),
		VMUID: o.VMUID, BindingID: bytes.Clone(o.BindingID), RecordDigest: digest, AllowRunning: pd.GetAllowRunning()})
	if r := opstore.FencingReason(err); r != "" {
		return PlacementDeleteDelivery{Outcome: providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED, Reason: r}, nil
	}
	if err != nil {
		return PlacementDeleteDelivery{}, err
	}
	h.admissions = append(h.admissions, res)
	switch res.Outcome {
	case opstore.AdminDeleteAccepted:
		h.admitted = append(h.admitted, bytes.Clone(o.OpID))
		return PlacementDeleteDelivery{Outcome: providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_APPLIED, OpID: bytes.Clone(o.OpID),
			OpState: answer.OpRecordState(res.Op.State)}, nil
	case opstore.AdminDeleteKnown:
		return PlacementDeleteDelivery{Outcome: providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_ALREADY_APPLIED, OpID: bytes.Clone(o.OpID),
			OpState: answer.OpRecordState(res.Op.State)}, nil
	case opstore.AdminDeleteNotApplicable:
		return PlacementDeleteDelivery{Outcome: providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_NOT_APPLICABLE, Reason: res.Reason,
			OpID: bytes.Clone(o.OpID), OpState: providerv1.OperationRecordState_OPERATION_RECORD_STATE_NO_RECORD}, nil
	}
	reason := res.Refusal.Reason()
	if reason == "" {
		reason = res.Refusal.String()
	}
	return PlacementDeleteDelivery{Outcome: providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED, Reason: reason}, nil
}

// runAll runs every admitted Delete to its end.
func (h *storeHost) runAll() {
	h.t.Helper()
	h.mu.Lock()
	ops := append([][]byte(nil), h.admitted...)
	h.mu.Unlock()
	for _, op := range ops {
		_, err := h.s.Execute(context.Background(), opstore.OpRef{EnrolmentID: h.enrol, OpID: op}, nil)
		require.NoError(h.t, err)
	}
}

// set runs f under the host's lock.
func (h *storeHost) set(f func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	f()
}

// delivered is the number of deliveries that reached the host.
func (h *storeHost) delivered() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.orders)
}

// audited reports whether the store's audit holds an event naming what.
func (h *storeHost) audited(what string) bool {
	h.t.Helper()
	found := false
	require.NoError(h.t, h.s.Journal().View(context.Background(), func(tx *journal.Tx) error {
		return tx.ForEach("audit", nil, func(_, v []byte) error {
			if bytes.Contains(v, []byte(what)) {
				found = true
			}
			return nil
		})
	}))
	return found
}

// pdExecFixture is a claim fixture whose gone VM's placement is held by an
// operation store host, with the placement delete evaluator and executor.
type pdExecFixture struct {
	*claimFixture
	host   *storeHost
	px     *PlacementDeleteEvaluator
	pdx    *PlacementDeleteExecutor
	events *krecord.FakeRecorder
	vmName string
}

// newPDExecFixture builds the fixture: the gone VM (the claim fixture's
// owner, gone-vm in the fixture's namespace) has its placement on h1.
func newPDExecFixture(t *testing.T) *pdExecFixture {
	t.Helper()
	f := &pdExecFixture{claimFixture: newClaimFixture(t), vmName: "gone-vm"}
	b, err := hex.DecodeString(f.binding)
	require.NoError(t, err)
	f.host = newStoreHost(t, string(f.provider.UID), "h1", string(f.owner), f.ns, f.vmName, b, func() time.Time { return f.now })
	f.px = &PlacementDeleteEvaluator{Authority: f.auth, Reader: f.cl, Prover: f.host, Now: func() time.Time { return f.now }}
	f.events = krecord.NewFakeRecorder(100)
	f.r.Recorder = f.events
	f.pdRestart()
	return f
}

// pdRestart replaces every executor (a manager restart).
func (f *pdExecFixture) pdRestart() {
	f.claimRestart()
	f.cx.Prover = f.host
	f.pdx = &PlacementDeleteExecutor{HostActions: f.x, Evaluator: f.px, Host: f.host, Now: func() time.Time { return f.now }}
	f.r.PlacementDeleteExec = f.pdx
}

// filePD files an approved placement_delete of the gone VM's placement on
// h1 (stop: whenRunning Stop).
func (f *pdExecFixture) filePD(name string, stop bool) *infrav1alpha1.FencingRecoveryRequest {
	f.t.Helper()
	return f.fileApproved(name, infrav1alpha1.ActionPlacementDelete, []string{"h1"}, func(r *infrav1alpha1.FencingRecoveryRequest) {
		pd := &infrav1alpha1.PlacementDeleteParameters{VM: infrav1alpha1.RecoveryVMRef{Namespace: f.ns, Name: f.vmName,
			UID: string(f.owner)}, BindingID: f.binding}
		if stop {
			pd.WhenRunning = infrav1alpha1.PlacementWhenRunningStop
		}
		r.Spec.Parameters = &infrav1alpha1.RecoveryParameters{PlacementDelete: pd}
	})
}

// run reconciles req, lets the APIService settle, and reconciles it again.
func (f *pdExecFixture) run(req *infrav1alpha1.FencingRecoveryRequest) *infrav1alpha1.FencingRecoveryRequest {
	f.t.Helper()
	req = f.reconcile(req)
	f.settle()
	return f.reconcile(req)
}

// pdRecord is req's per-host record on h1 (false when none).
func (f *pdExecFixture) pdRecord(req *infrav1alpha1.FencingRecoveryRequest) (LogRecord, bool) {
	f.t.Helper()
	recs, err := f.auth.HostActionRecords(context.Background(), string(f.provider.UID), string(req.UID))
	require.NoError(f.t, err)
	r, ok := recs["h1"]
	return r, ok
}

// finished reports whether the log ends req, and then whether it completed.
func (f *pdExecFixture) finished(req *infrav1alpha1.FencingRecoveryRequest) (completed, finished bool) {
	f.t.Helper()
	completed, finished, err := f.auth.HostActionFinished(context.Background(), string(f.provider.UID), string(req.UID))
	require.NoError(f.t, err)
	return completed, finished
}

// eventsSeen drains the recorded events.
func (f *pdExecFixture) eventsSeen() string {
	var out []string
	for {
		select {
		case e := <-f.events.Events:
			out = append(out, e)
		default:
			return strings.Join(out, "\n")
		}
	}
}

// requirePD requires req in phase with reason on its Execution condition.
func requirePD(t *testing.T, req *infrav1alpha1.FencingRecoveryRequest, phase infrav1alpha1.FencingRecoveryPhase,
	reason string) metav1.Condition {
	t.Helper()
	c := execCond(t, req)
	require.Equal(t, phase, req.Status.Phase, "%s: %s", c.Reason, c.Message)
	assert.Equal(t, reason, c.Reason, c.Message)
	return c
}

// The whole flow: an approved placement_delete whose VM is gone and whose
// host signs the placement PRESENT is consumed, its record (op_id, both
// evidence digests and enrolments, their evidence digest, whenRunning) is
// written before anything is sent, the grant carries that record, the host
// admits one Delete under that op_id and runs it, and the request completes
// only once the host signs the placement DELETED by that op_id; the
// finished record comes first. The VM's Orphaned claims are then released
// by a claim_release on the host's DELETED. Nothing more is sent after the
// end, even after a restart.
func TestPlacementDeleteExec_EndToEnd(t *testing.T) {
	f := newPDExecFixture(t)
	claims, _ := f.claimsOf("h1", true)
	early := f.run(f.file("cr-early", "h1", claims))
	requirePhase(t, early.Status, infrav1alpha1.PhaseApproved, ReasonApproved)
	assert.Equal(t, ReasonClaimProofMissing, execCond(t, early).Reason, "the host signs the placement PRESENT: no claim is released")

	f.host.set(func() { f.host.exec.vmm = false })
	req := f.run(f.filePD("pd", false))
	c := requirePD(t, req, infrav1alpha1.PhaseExecuting, ReasonHostActionsPending)
	assert.True(t, f.consumed(req))
	rec, ok := f.pdRecord(req)
	require.True(t, ok, "the record is written before the grant")
	pd := rec.HostAction.PlacementDelete
	require.NotNil(t, pd)
	assert.Equal(t, string(f.owner), pd.VMUID)
	assert.Equal(t, f.binding, hex.EncodeToString(pd.BindingID))
	assert.False(t, pd.AllowRunning)
	assert.Empty(t, pd.ReleasedOpID, "no operation held the placement")
	assert.Empty(t, pd.ReleasedAnswerDigest)
	assert.Equal(t, f.ns, pd.OwnerNamespace)
	assert.Equal(t, f.vmName, pd.OwnerName)
	assert.Equal(t, f.host.enrol, pd.PlacementEnrolmentID)
	assert.Equal(t, f.host.enrol, pd.ResidueEnrolmentID)
	assert.Len(t, pd.PlacementAnswerDigest, 32)
	assert.Len(t, pd.ResidueAnswerDigest, 32)
	assert.NotEqual(t, pd.PlacementAnswerDigest, pd.ResidueAnswerDigest)
	assert.Equal(t, PlacementEvidenceDigest(pd.PlacementAnswerDigest, pd.ResidueAnswerDigest), pd.EvidenceDigest)
	assert.Equal(t, hex.EncodeToString(f.host.enrol), rec.EnrolmentID)
	assert.Equal(t, hex.EncodeToString(f.host.storeID()), rec.HostAction.StoreID)
	require.Equal(t, 1, f.host.delivered())
	require.Len(t, f.host.admitted, 1)
	assert.Equal(t, pd.OpID, f.host.admitted[0], "the host admits the record's op_id")
	assert.Contains(t, c.Message, hex.EncodeToString(pd.OpID))
	assert.Contains(t, f.eventsSeen(), EventPlacementDeleteAccepted)

	// While the Delete has not run, nothing is delivered again.
	req = f.reconcile(req)
	requirePD(t, req, infrav1alpha1.PhaseExecuting, ReasonHostActionsPending)
	assert.Equal(t, 1, f.host.delivered())

	f.host.runAll()
	req = f.reconcile(req)
	c = requirePD(t, req, infrav1alpha1.PhaseCompleted, ReasonPlacementDeleted)
	assert.Contains(t, c.Message, "claim_release")
	completed, finished := f.finished(req)
	assert.True(t, finished)
	assert.True(t, completed)
	assert.Equal(t, 1, f.host.exec.deletes(f.host.admitted), "exactly one Delete ran")
	assert.Contains(t, f.eventsSeen(), EventPlacementDeleted)
	v, err := f.host.s.AnswerVM(context.Background(), string(f.owner), pd.BindingID, 0)
	require.NoError(t, err)
	assert.Equal(t, opstore.VMDeletedPresence, v.Presence)
	assert.Equal(t, pd.OpID, v.DeleteOpID)

	f.pdRestart()
	req = f.reconcile(req)
	requirePD(t, req, infrav1alpha1.PhaseCompleted, ReasonPlacementDeleted)
	assert.Equal(t, 1, f.host.delivered(), "nothing is sent after the end")

	cr := f.run(f.file("cr", "h1", claims))
	requirePhase(t, cr.Status, infrav1alpha1.PhaseCompleted, ReasonApproved)
	for _, cl := range claims {
		_, err := f.store.Get(context.Background(), cl.Name)
		assert.Error(t, err, "claim %s is released", cl.Name)
	}
}

// A check that fails immediately before the delivery sends nothing and ends
// the request truthfully: the VirtualMachine re-appeared (its uid found),
// or the host's evidence is not fresh (stays Executing, nothing sent, then
// Failed at notAfter). Before the record, a VM that re-appears after the
// consumption leaves no record and nothing sent (guard
// fencing-placement-exec-recheck-before-record); after the record, before a
// delivery (guard fencing-placement-exec-recheck-before-send).
func TestPlacementDeleteExec_RecheckBeforeSend(t *testing.T) {
	t.Run("vm-reappears-before-record", func(t *testing.T) {
		f := newPDExecFixture(t)
		f.host.set(func() { f.host.exec.vmm = false })
		req := f.filePD("pd", false)
		req = f.reconcile(req)
		f.settle()
		// The consumption's checks pass (the VM is read gone, then the
		// host is asked); the VM re-appears before the record's checks.
		r := &reappear{Reader: f.cl, ns: f.ns, name: f.vmName, uid: f.owner}
		f.px.Reader = r
		var calls int
		f.host.set(func() {
			calls = f.host.evidence
			f.host.onEvidence = func(n int) {
				if n == calls+1 {
					f.restoreVM()
				}
			}
		})
		req = f.reconcile(req)
		requirePD(t, req, infrav1alpha1.PhaseFailed, ReasonPreconditionFailed)
		_, recorded := f.pdRecord(req)
		assert.False(t, recorded, "no record")
		assert.Zero(t, f.host.delivered(), "nothing sent")
	})
	t.Run("vm-reappears-before-send", func(t *testing.T) {
		f := newPDExecFixture(t)
		f.host.set(func() { f.host.exec.vmm, f.host.notReady = false, true })
		req := f.run(f.filePD("pd", false))
		requirePD(t, req, infrav1alpha1.PhaseExecuting, ReasonHostActionsPending)
		_, recorded := f.pdRecord(req)
		require.True(t, recorded)
		f.host.set(func() { f.host.notReady = false })
		f.restoreVM()
		f.now = f.now.Add(placementDeleteSendMax)
		req = f.reconcile(req)
		c := requirePD(t, req, infrav1alpha1.PhaseFailed, ReasonPreconditionFailed)
		assert.Contains(t, c.Message, "nothing was sent")
		assert.Zero(t, f.host.delivered(), "nothing sent")
		_, finished := f.finished(req)
		assert.True(t, finished)
	})
	t.Run("stale-evidence", func(t *testing.T) {
		f := newPDExecFixture(t)
		f.host.set(func() { f.host.exec.vmm, f.host.notReady = false, true })
		req := f.run(f.filePD("pd", false))
		f.host.set(func() {
			f.host.notReady = false
			f.host.editRes = func(r *PlacementResidueAnswer) { r.Report.SnapshotAgeSeconds = 3600 }
		})
		f.now = f.now.Add(placementDeleteSendMax)
		req = f.reconcile(req)
		c := requirePD(t, req, infrav1alpha1.PhaseExecuting, ReasonPlacementResidueUnreported)
		assert.Contains(t, c.Message, "nothing was sent")
		assert.Zero(t, f.host.delivered())
		f.now = req.Spec.NotAfter.Add(time.Second)
		req = f.reconcile(req)
		requirePD(t, req, infrav1alpha1.PhaseFailed, ReasonHostActionFailed)
		assert.Zero(t, f.host.delivered())
	})
}

// reappear reads through Reader, and, once on, finds the request's
// VirtualMachine (namespace, name and the placement's uid) by name: a VM
// restored with its uid (etcd restore) after the request was approved.
type reappear struct {
	client.Reader
	mu       sync.Mutex
	on       bool
	ns, name string
	uid      types.UID
}

// Get implements client.Reader.
func (r *reappear) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	r.mu.Lock()
	on := r.on
	r.mu.Unlock()
	if vm, ok := obj.(*infrav1beta1.VirtualMachine); ok && on && key.Namespace == r.ns && key.Name == r.name {
		*vm = infrav1beta1.VirtualMachine{ObjectMeta: metav1.ObjectMeta{Namespace: r.ns, Name: r.name, UID: r.uid}}
		return nil
	}
	return r.Reader.Get(ctx, key, obj, opts...)
}

// restoreVM makes the gone VM re-appear from now on.
func (f *pdExecFixture) restoreVM() {
	r, ok := f.px.Reader.(*reappear)
	if !ok {
		r = &reappear{Reader: f.cl, ns: f.ns, name: f.vmName, uid: f.owner}
		f.px.Reader = r
	}
	r.mu.Lock()
	r.on = true
	r.mu.Unlock()
}
