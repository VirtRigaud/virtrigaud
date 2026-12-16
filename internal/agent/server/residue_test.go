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

package server_test

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/projectbeskar/virtrigaud/internal/agent/residue"
	"github.com/projectbeskar/virtrigaud/internal/agent/server"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// residueFunc is a server.ResidueSource.
type residueFunc func(uint32) *providerv1.ResidueReport

func (f residueFunc) ResidueReport(requested uint32) *providerv1.ResidueReport { return f(requested) }

// oneTombstonedTAP is the report of a snapshot holding one tombstoned TAP.
func oneTombstonedTAP(requested uint32) *providerv1.ResidueReport {
	vm := "7d1e0000-0000-4000-8000-00000000000a"
	b := bytes.Repeat([]byte{1}, 16)
	s := residue.Classify(residue.Facts{Tombstones: map[string][][]byte{vm: {b}},
		Items: []residue.Item{{Kind: residue.KindTAP, VMUID: vm, Binding: b}}})
	return residue.Report(&s, requested, 10)
}

// TestGetHostInfoResidue: only a GetHostInfo with a nonce and a
// residue_version of at least 1 carries the residue report, signed; asked
// for, an agent without a snapshot answers NOT_MEASURED.
func TestGetHostInfoResidue(t *testing.T) {
	e := newEnvWith(t, server.Throttle{}, func(o *server.Options) { o.Residue = residueFunc(oneTombstonedTAP) })
	pc := providerv1.NewProviderClient(e.dial(e.provider(), 0))
	info, err := pc.GetHostInfo(ctx(t), &providerv1.GetHostInfoRequest{AnswerNonce: nonce(3), ResidueVersion: 1})
	require.NoError(t, err)
	a := verifyAnswer(t, e, info.GetHostAnswer())
	r := a.GetResidue()
	require.NotNil(t, r)
	require.NoError(t, hostidentity.VerifyResidue(r, 1))
	assert.Equal(t, providerv1.ResidueReportState_RESIDUE_REPORT_STATE_MEASURED, r.GetState())
	require.Len(t, r.GetPlacements(), 1)
	assert.Equal(t, providerv1.ResidueClass_RESIDUE_CLASS_TOMBSTONED, r.GetPlacements()[0].GetClass())

	info, err = pc.GetHostInfo(ctx(t), &providerv1.GetHostInfoRequest{AnswerNonce: nonce(4), StorageVersion: 1})
	require.NoError(t, err)
	assert.Nil(t, verifyAnswer(t, e, info.GetHostAnswer()).GetResidue(), "not asked for")

	_, err = pc.GetHostInfo(ctx(t), &providerv1.GetHostInfoRequest{ResidueVersion: 1})
	assert.Equal(t, codes.InvalidArgument, status.Code(err), "a version without a nonce")

	none := newEnv(t)
	info, err = providerv1.NewProviderClient(none.dial(none.provider(), 0)).GetHostInfo(ctx(t),
		&providerv1.GetHostInfoRequest{AnswerNonce: nonce(5), ResidueVersion: 1})
	require.NoError(t, err)
	a = verifyAnswer(t, none, info.GetHostAnswer())
	require.NotNil(t, a.GetResidue())
	assert.Equal(t, providerv1.ResidueReportState_RESIDUE_REPORT_STATE_NOT_MEASURED, a.GetResidue().GetState())
}
