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
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/operation"
	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// recordOf is a stored record of generation gen signed by s.
func recordOf(t *testing.T, s *operation.DevSigner, gen uint64) *providerv1.SignedBlob {
	t.Helper()
	body, err := proto.Marshal(&providerv1.EALRecord{RecordVersion: operation.AuthorityRecordVersion, InstallId: s.InstallID(),
		ProviderUid: "p", Incarnation: 1, Seq: 5, PrevDigest: make([]byte, 32), Kind: providerv1.EALRecordKind_EAL_RECORD_KIND_HOST_ACTION,
		AuthorityGeneration: gen, TermNonce: make([]byte, 16), HostId: "h", EnrolmentId: make([]byte, 16)})
	require.NoError(t, err)
	signed, err := proto.Marshal(&providerv1.EALRecord{RecordVersion: operation.AuthorityRecordVersion, InstallId: s.InstallID(),
		ProviderUid: "p", Incarnation: 1, Seq: 5, PrevDigest: make([]byte, 32), Kind: providerv1.EALRecordKind_EAL_RECORD_KIND_HOST_ACTION,
		AuthorityGeneration: s.AuthorityGeneration(), TermNonce: make([]byte, 16), HostId: "h", EnrolmentId: make([]byte, 16)})
	require.NoError(t, err)
	input, err := operation.AuthorityRecordSignatureInput(signed)
	require.NoError(t, err)
	sig, cert, err := s.SignAuthorityRecord(context.Background(), input)
	require.NoError(t, err)
	return &providerv1.SignedBlob{BodyType: operation.BodyTypeEALRecord, Body: body, Signature: sig, SignerCertificate: cert}
}

// signersAt are two signers of one anchor, the second made d later (0: at
// the same time): its issuer certificate is another one.
func signersAt(t *testing.T, d time.Duration) (earlier, later *operation.DevSigner) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	id, err := operation.NewRandomID()
	require.NoError(t, err)
	now := time.Now()
	earlier, err = operation.NewDevSigner(key, id, func() time.Time { return now.Add(-d) })
	require.NoError(t, err)
	later, err = operation.NewDevSigner(key, id, func() time.Time { return now })
	require.NoError(t, err)
	return earlier, later
}

// releaseOrder is a release that carries record.
func releaseOrder(t *testing.T, record *providerv1.SignedBlob) contracts.AdminOrder {
	t.Helper()
	blob, err := proto.Marshal(record)
	require.NoError(t, err)
	return contracts.AdminOrder{HostID: "h", ProviderUID: "p", TargetNamespace: "ns", EnrolmentID: make([]byte, 16),
		Epoch: contracts.OperationEpoch{Counter: 3, Holder: append(make([]byte, 15), 1)}, EALSeq: 5, Action: grantverify.AdminActionOperationRelease,
		RequestUID: "req", SpecDigest: make([]byte, 32), StoreID: make([]byte, 16), AuthorityRecord: blob,
		Operation: &contracts.AdminOperation{OpID: make([]byte, 16), BindingID: make([]byte, 16), VMUID: "vm",
			Kind: providerv1.OperationKind_OPERATION_KIND_CREATE, Attempt: 1}}
}

// Admin sends a release's record only beside a grant whose issuer signed it,
// at the grant's generation: a host refuses any other. A record the grants
// are past is given up; one they may still reach is delivered later. Nothing
// is sent in either case.
func TestAdmin_RecordSignedByGrantIssuer(t *testing.T) {
	ctx := context.Background()
	earlier, later := signersAt(t, time.Minute)
	gen := later.AuthorityGeneration()
	first, second := signersAt(t, 0)
	require.NotEqual(t, recordOf(t, first, gen).GetSignerCertificate(), recordOf(t, second, gen).GetSignerCertificate())
	for name, tc := range map[string]struct {
		signer *operation.DevSigner
		record *providerv1.SignedBlob
		want   error
	}{
		"an earlier issuer": {later, recordOf(t, earlier, gen), contracts.ErrRecordSignerChanged},
		"a renewed issuer":  {earlier, recordOf(t, later, gen), contracts.ErrRecordSignerAhead},
		// Which of the two came first is not known: it waits.
		"an issuer of the same time":          {second, recordOf(t, first, gen), contracts.ErrRecordSignerAhead},
		"an issuer of the same time, swapped": {first, recordOf(t, second, gen), contracts.ErrRecordSignerAhead},
		"a later generation":                  {later, recordOf(t, later, gen+1), contracts.ErrRecordSignerAhead},
		"the issuer of the grant":             {later, recordOf(t, later, gen), nil},
	} {
		cli := identityClient(t, &opRecorderServer{}, tc.signer)
		read, err := cli.Admin(ctx, releaseOrder(t, tc.record))
		require.Error(t, err, "%s: this server serves no Admin", name)
		if tc.want != nil {
			require.ErrorIs(t, err, tc.want, name)
			require.Empty(t, read.Nonce, "%s: nothing was sent", name)
			continue
		}
		require.NotErrorIs(t, err, contracts.ErrRecordSignerChanged, name)
		require.NotErrorIs(t, err, contracts.ErrRecordSignerAhead, name)
		require.NotEmpty(t, read.Nonce, "%s: sent", name)
	}
	// An earlier generation.
	body, err := proto.Marshal(&providerv1.GrantBody{AuthorityGeneration: gen + 1})
	require.NoError(t, err)
	require.ErrorIs(t, recordSignedBy(recordOf(t, later, gen), &providerv1.OperationGrant{Body: body,
		SignerCertChain: [][]byte{nil, recordOf(t, later, gen).GetSignerCertificate()}}), contracts.ErrRecordSignerChanged)
	require.Error(t, recordSignedBy(recordOf(t, later, gen), &providerv1.OperationGrant{Body: body}), "a grant without a chain")
}
