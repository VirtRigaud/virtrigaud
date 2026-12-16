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
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// The residue side of placement_delete's evidence: a signed host answer
// asking for the residue report, reported only when the host attestation
// driver verified it, with the signing enrolment and the report exactly as
// signed (an answer without one reports none, never "no residue"). A report
// altered after signing, an unsigned read, a Provider of another uid, and an
// agent that is not READY are no evidence.
func TestPlacementDelete_ResidueProver(t *testing.T) {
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
	p := &PlacementDeleteProver{ClaimPlacementProver{Answers: answers, Reader: reader, Providers: claimProverResolver{c: c}}}
	q := fencing.PlacementResidueQuery{Provider: fencing.ProviderRef{Namespace: prov.Namespace, Name: prov.Name, UID: string(prov.UID)},
		HostID: "host-alpha"}

	stub.residue = func() *providerv1.ResidueReport { return residueTestReport() }
	a, err := p.ResidueAnswer(ctx, q)
	require.NoError(t, err)
	assert.True(t, a.Verified)
	assert.Equal(t, "host-alpha", a.HostID)
	assert.Equal(t, enrol, a.EnrolmentID, "the enrolment that signed")
	assert.False(t, a.VerifiedAt.IsZero())
	require.NotNil(t, a.Report)
	assert.Equal(t, providerv1.ResidueReportState_RESIDUE_REPORT_STATE_MEASURED, a.Report.GetState())
	require.Len(t, a.Report.GetPlacements(), 1)
	assert.Equal(t, string(identityProviderUID), a.Report.GetPlacements()[0].GetProviderUid())

	stub.residue = nil
	a, err = p.ResidueAnswer(ctx, q)
	require.NoError(t, err)
	assert.True(t, a.Verified)
	assert.Nil(t, a.Report, "an answer without a report reports none")

	stub.residue, stub.tamperResidue = func() *providerv1.ResidueReport { return residueTestReport() }, true
	_, err = p.ResidueAnswer(ctx, q)
	require.Error(t, err, "a report altered after signing is no evidence")
	stub.tamperResidue = false

	stub.unsigned = true
	_, err = p.ResidueAnswer(ctx, q)
	require.Error(t, err, "an unsigned read is no evidence")
	stub.unsigned = false

	h.state = providerv1.AgentState_AGENT_STATE_QUARANTINED
	a, err = p.ResidueAnswer(ctx, q)
	if err == nil {
		assert.False(t, a.Verified, "an agent that is not READY gives no evidence")
	}
	h.state = providerv1.AgentState_AGENT_STATE_READY

	other := q
	other.Provider.UID = "another-uid"
	_, err = p.ResidueAnswer(ctx, other)
	require.ErrorContains(t, err, "not the one the request names")

	_, err = (&PlacementDeleteProver{}).ResidueAnswer(ctx, q)
	require.Error(t, err, "an unconfigured prover proves nothing")
}
