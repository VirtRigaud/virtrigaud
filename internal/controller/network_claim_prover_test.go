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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/fencing"
	"github.com/projectbeskar/virtrigaud/internal/operation"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// claimProverClient is a Provider client whose signed reads a test host
// answers.
type claimProverClient struct {
	contracts.Provider
	opReader
	queries []contracts.VMAnswerQuery
}

// VMAnswer records the query and answers as the host.
func (c *claimProverClient) VMAnswer(ctx context.Context, q contracts.VMAnswerQuery) (contracts.DescribeResponse, contracts.SignedRead, error) {
	c.queries = append(c.queries, q)
	return c.opReader.VMAnswer(ctx, q)
}

// claimProverResolver resolves every Provider to c.
type claimProverResolver struct{ c *claimProverClient }

// GetProvider implements ProviderResolver.
func (r claimProverResolver) GetProvider(context.Context, *infravirtrigaudiov1beta1.Provider) (contracts.Provider, error) {
	return r.c, nil
}

// The host side of claim_release: it asks the claims' host, naming the VM
// uid and binding with a fresh nonce, and reports only an answer the host
// attestation driver verified (signer, enrolment, nonce, continuity), with
// the signing enrolment and the answer's digest; it reports what the host
// signed (DELETED, NO_RECORD) and leaves the decision to the executor. An
// unsigned read, a Provider of another uid, or an agent that is not READY is
// no proof.
func TestClaimRelease_PlacementProver(t *testing.T) {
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
	p := &ClaimPlacementProver{Answers: answers, Reader: reader, Providers: claimProverResolver{c: c}}
	binding := bytes.Repeat([]byte{0xcd}, 16)
	q := fencing.ClaimPlacementQuery{Provider: fencing.ProviderRef{Namespace: prov.Namespace, Name: prov.Name, UID: string(prov.UID)},
		HostID: "host-alpha", VMUID: "7d1e0000-0000-0000-0000-000000000001", VMNamespace: "tenant-a", VMName: "web-1",
		BindingID: binding}

	stub.vmDeleted = bytes.Repeat([]byte{0x0d}, 16)
	a, err := p.PlacementAnswer(ctx, q)
	require.NoError(t, err)
	assert.True(t, a.Verified)
	assert.Equal(t, providerv1.VMPresence_VM_PRESENCE_DELETED, a.Presence)
	assert.Equal(t, "host-alpha", a.HostID)
	assert.Equal(t, q.VMUID, a.VMUID)
	assert.Equal(t, binding, a.BindingID)
	assert.Equal(t, enrol, a.EnrolmentID, "the enrolment that signed")
	assert.Len(t, a.AnswerDigest, 32)
	assert.False(t, a.VerifiedAt.IsZero())
	require.NotEmpty(t, c.queries)
	last := c.queries[len(c.queries)-1]
	assert.Equal(t, q.VMUID, last.VM.Owner.UID)
	assert.Equal(t, "host-alpha", last.VM.HostID)
	assert.Equal(t, binding, last.BindingID)

	stub.vmDeleted = nil
	a, err = p.PlacementAnswer(ctx, q)
	require.NoError(t, err)
	assert.True(t, a.Verified)
	assert.Equal(t, providerv1.VMPresence_VM_PRESENCE_NO_RECORD, a.Presence, "reported as signed, never as deleted")

	stub.vmDeleted, stub.unsigned = bytes.Repeat([]byte{0x0d}, 16), true
	_, err = p.PlacementAnswer(ctx, q)
	require.Error(t, err, "an unsigned read is no proof")
	stub.unsigned = false

	h.state = providerv1.AgentState_AGENT_STATE_QUARANTINED
	a, err = p.PlacementAnswer(ctx, q)
	if err == nil {
		assert.False(t, a.Verified, "an agent that is not READY gives no proof")
	}
	h.state = providerv1.AgentState_AGENT_STATE_READY

	other := q
	other.Provider.UID = "another-uid"
	_, err = p.PlacementAnswer(ctx, other)
	require.ErrorContains(t, err, "not the one the request names")

	_, err = (&ClaimPlacementProver{}).PlacementAnswer(ctx, q)
	require.Error(t, err, "an unconfigured prover proves nothing")
}
