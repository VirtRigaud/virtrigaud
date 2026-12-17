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
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/fencing"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	"github.com/projectbeskar/virtrigaud/internal/operation"
	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// pdAdminClient is a Provider client that records the administrative orders
// it is asked to deliver and answers each with err (no signed answer).
type pdAdminClient struct {
	contracts.Provider
	contracts.HostAnswerReader
	orders []contracts.AdminOrder
	err    error
}

// Admin implements contracts.HostAdministrator.
func (c *pdAdminClient) Admin(_ context.Context, o contracts.AdminOrder) (contracts.AuthorityRead, error) {
	c.orders = append(c.orders, o)
	return contracts.AuthorityRead{}, c.err
}

// pdAdminResolver resolves every Provider to c.
type pdAdminResolver struct{ c *pdAdminClient }

// GetProvider implements ProviderResolver.
func (r pdAdminResolver) GetProvider(context.Context, *infravirtrigaudiov1beta1.Provider) (contracts.Provider, error) {
	return r.c, nil
}

// pdDeliveryFixture is a host h1 of Provider p-uid that is ready for a
// placement delete: held in fencing mode, agent API version 11, activated
// at the term's epoch under its enrolment with every inherited page read,
// and with an adopted attestation session.
type pdDeliveryFixture struct {
	p       *PlacementDeleteHost
	h       *HostAnswers
	client  *pdAdminClient
	trust   *staticTrust
	prov    *infravirtrigaudiov1beta1.Provider
	enrol   []byte
	term    operation.Epoch
	session [16]byte
}

func newPDDeliveryFixture(t *testing.T) *pdDeliveryFixture {
	t.Helper()
	prov := hostActionProvider()
	enrol := fid(0x31)
	term := operation.Epoch{Counter: 9, Holder: fid(0xE9)}
	f := &pdDeliveryFixture{prov: prov, enrol: enrol, term: term, session: [16]byte{7, 7, 7}, client: &pdAdminClient{}}
	f.trust = &staticTrust{trusts: map[string]HostTrust{"h1": {FencingMode: true, Enrolment: operation.Enrolment{EnrolmentID: enrol}}}}
	f.h = &HostAnswers{Trust: f.trust, Fencing: &fakeFencingAuthority{epochs: map[string]operation.Epoch{string(prov.UID): term}}}
	f.h.hosts = map[string]*hostAnswerState{hostAnswerKey(prov, "h1"): {hostAPIVersion: hostidentity.PlacementDeleteAgentAPIVersion}}
	f.h.updateFencing(prov, "h1", func(st *hostFencingState) { st.enrolment, st.activated, st.complete = enrol, term, true })
	f.h.updateLedger(prov, "h1", func(st *hostLedgerState) { st.ready, st.session = true, f.session })
	reader := fake.NewClientBuilder().WithScheme(cloudInitScheme(t)).WithObjects(prov.DeepCopy()).Build()
	f.p = &PlacementDeleteHost{PlacementDeleteProver{ClaimPlacementProver{Answers: f.h, Reader: reader, Providers: pdAdminResolver{c: f.client}}}}
	return f
}

// order is a placement delete order to h1 at the term's epoch.
func (f *pdDeliveryFixture) order() fencing.PlacementDeleteOrder {
	return fencing.PlacementDeleteOrder{Provider: fencing.ProviderRef{Namespace: f.prov.Namespace, Name: f.prov.Name, UID: string(f.prov.UID)},
		HostID: "h1", RequestUID: "req-uid", SpecDigest: bytes.Repeat([]byte{1}, 32), EnrolmentID: bytes.Clone(f.enrol),
		StoreID: fid(0x5e), Epoch: f.term, EALSeq: 4, Record: []byte("record"), OpID: fid(0x0c), VMUID: "vm-uid", BindingID: fid(0x9a)}
}

// A placement delete goes only to a host held in fencing mode (guard
// placement-deliver-fencing-mode), whose agent advertises the API version
// that admits it (guard placement-deliver-api-version), that completed its
// activation of the term's epoch under the record's enrolment (guard
// placement-deliver-activated), and whose ledger adopted an attestation
// session (guard placement-deliver-session); otherwise nothing is sent and
// the delivery is not ready (retried). The grant names that session, the
// record, and a Delete at attempt 1 of the record's op_id. An agent that
// advertises the version but answers Unimplemented is final.
func TestPlacementDeleteHost_Delivery(t *testing.T) {
	ctx := context.Background()
	for name, edit := range map[string]func(f *pdDeliveryFixture){
		"identity mode": func(f *pdDeliveryFixture) {
			f.trust.trusts["h1"] = HostTrust{FencingMode: false, Enrolment: operation.Enrolment{EnrolmentID: f.enrol}}
		},
		"old agent": func(f *pdDeliveryFixture) {
			f.h.hosts[hostAnswerKey(f.prov, "h1")].hostAPIVersion = hostidentity.PlacementDeleteAgentAPIVersion - 1
		},
		"not activated": func(f *pdDeliveryFixture) {
			f.h.updateFencing(f.prov, "h1", func(st *hostFencingState) { st.activated = operation.Epoch{Counter: 8, Holder: fid(0xE8)} })
		},
		"no session": func(f *pdDeliveryFixture) {
			f.h.updateLedger(f.prov, "h1", func(st *hostLedgerState) { st.ready, st.session = false, [16]byte{} })
		},
		"another enrolment": func(f *pdDeliveryFixture) {
			f.trust.trusts["h1"] = HostTrust{FencingMode: true, Enrolment: operation.Enrolment{EnrolmentID: fid(0x32)}}
		},
	} {
		f := newPDDeliveryFixture(t)
		edit(f)
		_, err := f.p.DeliverPlacementDelete(ctx, f.order())
		require.ErrorIs(t, err, fencing.ErrPlacementDeleteNotReady, name)
		assert.Empty(t, f.client.orders, "%s: nothing is sent", name)
	}
	f := newPDDeliveryFixture(t)
	old := f.order()
	old.Epoch = operation.Epoch{Counter: 8, Holder: fid(0xE8)}
	_, err := f.p.DeliverPlacementDelete(ctx, old)
	require.ErrorIs(t, err, fencing.ErrPlacementDeleteNotReady, "an order of another epoch than the term's")

	f = newPDDeliveryFixture(t)
	f.client.err = errors.New("the host is unavailable")
	_, err = f.p.DeliverPlacementDelete(ctx, f.order())
	require.Error(t, err)
	assert.NotErrorIs(t, err, fencing.ErrPlacementDeleteNotReady)
	assert.NotErrorIs(t, err, fencing.ErrPlacementDeleteUnsupported)
	require.Len(t, f.client.orders, 1)
	o := f.client.orders[0]
	assert.Equal(t, grantverify.AdminActionPlacementDelete, o.Action)
	assert.Equal(t, f.session[:], o.AttestationID, "the grant names the ledger's adopted session")
	assert.Equal(t, []byte("record"), o.AuthorityRecord)
	assert.Equal(t, f.enrol, o.EnrolmentID)
	assert.Equal(t, f.term.Counter, o.Epoch.Counter)
	require.NotNil(t, o.Operation)
	assert.Equal(t, providerv1.OperationKind_OPERATION_KIND_DELETE, o.Operation.Kind)
	assert.Equal(t, uint64(1), o.Operation.Attempt)
	assert.Equal(t, fid(0x0c), o.Operation.OpID)

	f = newPDDeliveryFixture(t)
	f.client.err = contracts.NewNotSupportedError("unknown method Admin")
	_, err = f.p.DeliverPlacementDelete(ctx, f.order())
	require.ErrorIs(t, err, fencing.ErrPlacementDeleteUnsupported, "a release agent that reports the version")
}

// The host's signed answer about the request's op_id is reported only when
// the host attestation driver verified it, with the recorded identity and
// intent digest as signed; an unsigned read is no answer. The answer about
// the placement names the store and, for DELETED, the Delete's op_id; the
// residue answer names its digest and store.
func TestPlacementDeleteHost_Answers(t *testing.T) {
	ctx := context.Background()
	prov := withRuntime(clusteredProviderCR("prov-cluster", clusteredNS))
	prov.Spec.Type = infravirtrigaudiov1beta1.ProviderTypeCloudHypervisor
	prov.UID = identityProviderUID
	enrol := bytes.Repeat([]byte{0x44}, 16)
	h := newTestHost(t, prov, "host-alpha", enrol, operation.Epoch{Counter: 2, Holder: bytes.Repeat([]byte{1}, operation.IDLen)})
	stub := newSignedHostStub(t, h)
	c := &claimProverClient{opReader: opReader{stub}}
	answers := &HostAnswers{Trust: &staticTrust{hosts: map[string]*testHost{"host-alpha": h}}}
	_, _, verdict, err := answers.RefreshHostAnswer(ctx, prov, c, "host-alpha")
	require.NoError(t, err)
	require.Equal(t, answerVerified, verdict)
	reader := fake.NewClientBuilder().WithScheme(cloudInitScheme(t)).WithObjects(prov.DeepCopy()).Build()
	p := &PlacementDeleteHost{PlacementDeleteProver{ClaimPlacementProver{Answers: answers, Reader: reader, Providers: claimProverResolver{c: c}}}}
	ref := fencing.ProviderRef{Namespace: prov.Namespace, Name: prov.Name, UID: string(prov.UID)}
	op, binding := bytes.Repeat([]byte{0x0c}, 16), bytes.Repeat([]byte{0xcd}, 16)
	q := fencing.PlacementOperationQuery{Provider: ref, HostID: "host-alpha", OpID: op, EnrolmentID: enrol}

	a, err := p.OperationAnswer(ctx, q)
	require.NoError(t, err)
	assert.True(t, a.Verified)
	assert.Equal(t, providerv1.OperationRecordState_OPERATION_RECORD_STATE_NO_RECORD, a.State)
	assert.Equal(t, enrol, a.EnrolmentID)

	stub.accept(contracts.PreparedOperation{Kind: contracts.OperationKindDelete, Identity: contracts.OperationAttemptIdentity{OpID: op,
		EnrolmentID: enrol, VMUID: "vm-1", BindingID: binding, Attempt: 3}, DigestSalt: []byte("salt"), RequestBytes: []byte("req")}, "")
	a, err = p.OperationAnswer(ctx, q)
	require.NoError(t, err)
	assert.Equal(t, providerv1.OperationRecordState_OPERATION_RECORD_STATE_COMPLETED, a.State)
	assert.Equal(t, providerv1.OperationKind_OPERATION_KIND_DELETE, a.Kind)
	assert.Equal(t, "vm-1", a.VMUID)
	assert.Equal(t, binding, a.BindingID)
	assert.Equal(t, operation.IntentDigest([]byte("salt"), []byte("req")), a.IntentDigest)
	assert.Equal(t, op, a.OpID)
	assert.Equal(t, enrol, a.OpEnrolmentID)

	stub.unsigned = true
	_, err = p.OperationAnswer(ctx, q)
	require.Error(t, err, "an unsigned read is no answer")
	stub.unsigned = false

	_, err = p.OperationAnswer(ctx, fencing.PlacementOperationQuery{Provider: ref, HostID: "host-alpha", OpID: op})
	require.Error(t, err, "a query without the record's enrolment")

	stub.vmDeleted = op
	vm, err := p.PlacementAnswer(ctx, fencing.ClaimPlacementQuery{Provider: ref, HostID: "host-alpha", VMUID: "vm-1", BindingID: binding})
	require.NoError(t, err)
	assert.Equal(t, providerv1.VMPresence_VM_PRESENCE_DELETED, vm.Presence)
	assert.Equal(t, op, vm.DeleteOpID, "the tombstone's delete_op_id")
	assert.Len(t, vm.StoreID, 16)

	stub.residue = func() *providerv1.ResidueReport { return residueTestReport() }
	res, err := p.ResidueAnswer(ctx, fencing.PlacementResidueQuery{Provider: ref, HostID: "host-alpha"})
	require.NoError(t, err)
	assert.Len(t, res.AnswerDigest, 32)
	assert.Equal(t, vm.StoreID, res.StoreID)
}

// The answer about an operation of a gone VM's placement is asked under the
// host's active enrolment (the one its trust names, never one a caller
// supplies), verified by the host attestation driver, and reports the
// recorded attempt and the store; an unsigned read is no answer, and the
// Provider is checked by uid.
func TestPlacementDeleteHost_HeldOperationAnswer(t *testing.T) {
	ctx := context.Background()
	prov := withRuntime(clusteredProviderCR("prov-cluster", clusteredNS))
	prov.Spec.Type = infravirtrigaudiov1beta1.ProviderTypeCloudHypervisor
	prov.UID = identityProviderUID
	enrol := bytes.Repeat([]byte{0x45}, 16)
	h := newTestHost(t, prov, "host-alpha", enrol, operation.Epoch{Counter: 2, Holder: bytes.Repeat([]byte{1}, operation.IDLen)})
	stub := newSignedHostStub(t, h)
	c := &claimProverClient{opReader: opReader{stub}}
	answers := &HostAnswers{Trust: &staticTrust{hosts: map[string]*testHost{"host-alpha": h}}}
	_, _, verdict, err := answers.RefreshHostAnswer(ctx, prov, c, "host-alpha")
	require.NoError(t, err)
	require.Equal(t, answerVerified, verdict)
	reader := fake.NewClientBuilder().WithScheme(cloudInitScheme(t)).WithObjects(prov.DeepCopy()).Build()
	p := &PlacementDeleteHost{PlacementDeleteProver{ClaimPlacementProver{Answers: answers, Reader: reader, Providers: claimProverResolver{c: c}}}}
	ref := fencing.ProviderRef{Namespace: prov.Namespace, Name: prov.Name, UID: string(prov.UID)}
	op, binding := bytes.Repeat([]byte{0x0d}, 16), bytes.Repeat([]byte{0xce}, 16)

	stub.accept(contracts.PreparedOperation{Kind: contracts.OperationKindCreate, Identity: contracts.OperationAttemptIdentity{OpID: op,
		EnrolmentID: enrol, VMUID: "vm-2", BindingID: binding, Attempt: 4}, DigestSalt: []byte("salt"), RequestBytes: []byte("req")}, "")
	a, err := p.HeldOperationAnswer(ctx, fencing.HeldOperationQuery{Provider: ref, HostID: "host-alpha", OpID: op})
	require.NoError(t, err)
	assert.True(t, a.Verified)
	assert.Equal(t, enrol, a.EnrolmentID)
	assert.Equal(t, enrol, a.OpEnrolmentID, "asked under the host's active enrolment")
	assert.Equal(t, op, a.OpID)
	assert.Equal(t, providerv1.OperationKind_OPERATION_KIND_CREATE, a.Kind)
	assert.Equal(t, uint64(4), a.Attempt)
	assert.Equal(t, "vm-2", a.VMUID)
	assert.Equal(t, binding, a.BindingID)
	assert.Len(t, a.StoreID, 16)
	assert.Len(t, a.AnswerDigest, 32, "the digest of the verified signed answer")
	again, err := p.HeldOperationAnswer(ctx, fencing.HeldOperationQuery{Provider: ref, HostID: "host-alpha", OpID: op})
	require.NoError(t, err)
	assert.NotEqual(t, a.AnswerDigest, again.AnswerDigest, "each answer (fresh nonce) has its own digest")

	stub.unsigned = true
	_, err = p.HeldOperationAnswer(ctx, fencing.HeldOperationQuery{Provider: ref, HostID: "host-alpha", OpID: op})
	require.Error(t, err, "an unsigned read is no answer")
	stub.unsigned = false
	_, err = p.HeldOperationAnswer(ctx, fencing.HeldOperationQuery{Provider: ref, HostID: "host-alpha"})
	require.Error(t, err, "a query without an op_id")
	other := ref
	other.UID = "another-uid"
	_, err = p.HeldOperationAnswer(ctx, fencing.HeldOperationQuery{Provider: other, HostID: "host-alpha", OpID: op})
	require.Error(t, err, "the Provider is checked by uid")
}
