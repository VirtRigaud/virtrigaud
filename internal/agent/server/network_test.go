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
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/agent/server"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// networkFunc is a server.NetworkSource.
type networkFunc func() []*providerv1.PhysnetState

func (f networkFunc) NetworkState(context.Context) []*providerv1.PhysnetState { return f() }

func reportedPhysnets() []*providerv1.PhysnetState {
	return []*providerv1.PhysnetState{{Name: "datacenter", Ready: true, Mtu: 1500, Untagged: true}}
}

// TestGetHostInfoNetwork: only a GetHostInfo with a nonce and a
// network_version of at least 1 carries the network state, signed; asked
// for, an agent without VM networking answers an empty one; a state that
// breaks the contract gives no signed answer.
func TestGetHostInfoNetwork(t *testing.T) {
	e := newEnvWith(t, server.Throttle{}, func(o *server.Options) { o.Network = networkFunc(reportedPhysnets) })
	pc := providerv1.NewProviderClient(e.dial(e.provider(), 0))
	info, err := pc.GetHostInfo(ctx(t), &providerv1.GetHostInfoRequest{AnswerNonce: nonce(3), NetworkVersion: 1})
	require.NoError(t, err)
	a := verifyAnswer(t, e, info.GetHostAnswer())
	require.NotNil(t, a.GetNetwork())
	require.Len(t, a.GetNetwork().GetPhysnets(), 1)
	assert.True(t, proto.Equal(reportedPhysnets()[0], a.GetNetwork().GetPhysnets()[0]))
	require.NoError(t, hostidentity.VerifyNetwork(a.GetNetwork(), 1, a.GetAgentApiVersion()))

	info, err = pc.GetHostInfo(ctx(t), &providerv1.GetHostInfoRequest{AnswerNonce: nonce(4), StorageVersion: 1})
	require.NoError(t, err)
	assert.Nil(t, verifyAnswer(t, e, info.GetHostAnswer()).GetNetwork(), "not asked for")

	_, err = pc.GetHostInfo(ctx(t), &providerv1.GetHostInfoRequest{NetworkVersion: 1})
	assert.Equal(t, codes.InvalidArgument, status.Code(err), "a version without a nonce")

	none := newEnv(t)
	info, err = providerv1.NewProviderClient(none.dial(none.provider(), 0)).GetHostInfo(ctx(t),
		&providerv1.GetHostInfoRequest{AnswerNonce: nonce(5), NetworkVersion: 1})
	require.NoError(t, err)
	a = verifyAnswer(t, none, info.GetHostAnswer())
	require.NotNil(t, a.GetNetwork())
	assert.Empty(t, a.GetNetwork().GetPhysnets())

	bad := newEnvWith(t, server.Throttle{}, func(o *server.Options) {
		o.Network = networkFunc(func() []*providerv1.PhysnetState {
			return []*providerv1.PhysnetState{{Name: "datacenter", Reason: "br0 is down"}}
		})
	})
	info, err = providerv1.NewProviderClient(bad.dial(bad.provider(), 0)).GetHostInfo(ctx(t),
		&providerv1.GetHostInfoRequest{AnswerNonce: nonce(6), NetworkVersion: 1})
	require.NoError(t, err)
	assert.Nil(t, info.GetHostAnswer())
}
