//go:build virtrigaud_dev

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

package grpc

import (
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/operation"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// A release's record is sent only beside a grant whose issuer signed it, at
// the grant's authority generation: a host refuses any other, always. A
// record of a later generation waits for the grants to reach it.
func TestAdmin_RecordSignedByGrantIssuer(t *testing.T) {
	issuer := []byte("issuer certificate")
	record := func(gen uint64, cert []byte) *providerv1.SignedBlob {
		body, err := proto.Marshal(&providerv1.EALRecord{RecordVersion: operation.AuthorityRecordVersion, InstallId: make([]byte, 16),
			ProviderUid: "p", Incarnation: 1, Seq: 5, PrevDigest: make([]byte, 32), Kind: providerv1.EALRecordKind_EAL_RECORD_KIND_HOST_ACTION,
			AuthorityGeneration: gen, TermNonce: make([]byte, 16), HostId: "h", EnrolmentId: make([]byte, 16)})
		require.NoError(t, err)
		return &providerv1.SignedBlob{Body: body, SignerCertificate: cert}
	}
	body, err := proto.Marshal(&providerv1.GrantBody{AuthorityGeneration: 3})
	require.NoError(t, err)
	grant := &providerv1.OperationGrant{Body: body, SignerCertChain: [][]byte{[]byte("grant key"), issuer}}
	require.NoError(t, recordSignedBy(record(3, issuer), grant))
	require.ErrorIs(t, recordSignedBy(record(3, []byte("an earlier certificate")), grant), contracts.ErrRecordSignerChanged)
	require.ErrorIs(t, recordSignedBy(record(2, issuer), grant), contracts.ErrRecordSignerChanged)
	require.ErrorIs(t, recordSignedBy(record(4, issuer), grant), contracts.ErrRecordSignerAhead)
	require.Error(t, recordSignedBy(&providerv1.SignedBlob{Body: []byte{0xff}}, grant))
}
