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

package answer_test

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/agent/answer"
	"github.com/projectbeskar/virtrigaud/internal/agent/residue"
	"github.com/projectbeskar/virtrigaud/internal/agent/trust/trusttest"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// measuredResidue is the report of a snapshot with one owned VM and one
// unrecorded TAP.
func measuredResidue(requested uint32) *providerv1.ResidueReport {
	s := residue.Classify(residue.Facts{
		Records: map[string]residue.StoreVM{"7d1e0000-0000-4000-8000-00000000000a": {Binding: bytes.Repeat([]byte{1}, 16),
			ProviderUID: "3f0c0000-0000-4000-8000-000000000001", OwnerNamespace: "tenant-a", OwnerName: "web-1"}},
		Items: []residue.Item{{Kind: residue.KindTAP, VMUID: "7d1e0000-0000-4000-8000-00000000000b", Binding: bytes.Repeat([]byte{2}, 16)}},
	})
	return residue.Report(&s, requested, 30)
}

// TestHostAnswerResidue: the residue report goes into the answer only of a
// request that asked for it, echoing its version; asked for, it is never
// left out (NOT_MEASURED without a snapshot); a report that breaks the
// contract's rules is replaced by NOT_MEASURED, never signed, and never
// costs the host its answer.
func TestHostAnswerResidue(t *testing.T) {
	p := trusttest.New(t)
	h := testHost(p)
	h.ResidueRequested, h.Residue = 1, measuredResidue(1)
	a, err := answer.HostAnswer(h)
	require.NoError(t, err)
	require.NotNil(t, a.GetResidue())
	assert.True(t, proto.Equal(measuredResidue(1), a.GetResidue()))
	require.NoError(t, hostidentity.VerifyResidue(a.GetResidue(), 1))

	// A later request version is answered in the version this build has.
	h.ResidueRequested = 5
	a, err = answer.HostAnswer(h)
	require.NoError(t, err)
	assert.EqualValues(t, 5, a.GetResidue().GetRequestedVersion())
	assert.EqualValues(t, hostidentity.ResidueVersion, a.GetResidue().GetVersion())
	assert.Equal(t, providerv1.ResidueReportState_RESIDUE_REPORT_STATE_MEASURED, a.GetResidue().GetState())

	// Not asked for: never in the answer, whatever the caller passed.
	h.ResidueRequested = 0
	a, err = answer.HostAnswer(h)
	require.NoError(t, err)
	assert.Nil(t, a.GetResidue())

	// Asked for without a snapshot: NOT_MEASURED, never "no residue".
	h.ResidueRequested, h.Residue = 1, nil
	a, err = answer.HostAnswer(h)
	require.NoError(t, err)
	assert.Equal(t, providerv1.ResidueReportState_RESIDUE_REPORT_STATE_NOT_MEASURED, a.GetResidue().GetState())

	// A broken report (an owner that is a free string): NOT_MEASURED, and
	// the rest of the answer is still made.
	bad := measuredResidue(1)
	bad.Placements[0].OwnerName = "/etc/shadow"
	h.Residue = bad
	a, err = answer.HostAnswer(h)
	require.NoError(t, err)
	assert.Equal(t, providerv1.ResidueReportState_RESIDUE_REPORT_STATE_NOT_MEASURED, a.GetResidue().GetState())
	assert.Empty(t, a.GetResidue().GetPlacements())

	// Counts only (an answer above its size bound): the placements go, the
	// counts stay, and the report says it is over its limit.
	h.Residue, h.ResidueCountsOnly = measuredResidue(1), true
	a, err = answer.HostAnswer(h)
	require.NoError(t, err)
	r := a.GetResidue()
	require.NoError(t, hostidentity.VerifyResidue(r, 1))
	assert.True(t, r.GetOverLimit())
	assert.Empty(t, r.GetPlacements())
	assert.Equal(t, measuredResidue(1).GetCounts()[0].GetCount(), r.GetCounts()[0].GetCount())
}
