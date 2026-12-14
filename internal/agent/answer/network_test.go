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
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/agent/answer"
	"github.com/projectbeskar/virtrigaud/internal/agent/trust/trusttest"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

func physnets() []*providerv1.PhysnetState {
	return []*providerv1.PhysnetState{
		{Name: "datacenter", Ready: true, Mtu: 1500, Untagged: true},
		{Name: "storage", Reason: hostidentity.PhysnetBridgeMissing},
	}
}

// TestHostAnswerNetwork: the network state goes into the answer only of a
// request that asked for it, echoing its version; asked for, it is never
// left out, even with no physical networks; and the agent is at the API
// version from which managers rely on that.
func TestHostAnswerNetwork(t *testing.T) {
	p := trusttest.New(t)
	assert.GreaterOrEqual(t, answer.AgentAPIVersion, hostidentity.NetworkAgentAPIVersion)
	h := testHost(p)
	h.NetworkRequested, h.Physnets = 1, physnets()
	a, err := answer.HostAnswer(h)
	require.NoError(t, err)
	nw := a.GetNetwork()
	require.NotNil(t, nw)
	assert.EqualValues(t, 1, nw.GetRequestedVersion())
	assert.EqualValues(t, 1, nw.GetVersion())
	require.Len(t, nw.GetPhysnets(), 2)
	for i, want := range physnets() {
		assert.True(t, proto.Equal(want, nw.GetPhysnets()[i]), "physnet %d", i)
	}

	// A later request version is answered in the version this build has.
	h.NetworkRequested = 5
	a, err = answer.HostAnswer(h)
	require.NoError(t, err)
	assert.EqualValues(t, 5, a.GetNetwork().GetRequestedVersion())
	assert.EqualValues(t, hostidentity.NetworkVersion, a.GetNetwork().GetVersion())

	// Not asked for: never in the answer, whatever the caller passed.
	h.NetworkRequested = 0
	a, err = answer.HostAnswer(h)
	require.NoError(t, err)
	assert.Nil(t, a.GetNetwork())

	// Asked for with no VM networking: present and empty.
	h.NetworkRequested, h.Physnets = 1, nil
	a, err = answer.HostAnswer(h)
	require.NoError(t, err)
	require.NotNil(t, a.GetNetwork())
	assert.Empty(t, a.GetNetwork().GetPhysnets())
}

// TestHostAnswerNetworkInvalid: a network state that breaks the contract
// gives no answer.
func TestHostAnswerNetworkInvalid(t *testing.T) {
	p := trusttest.New(t)
	h := testHost(p)
	h.NetworkRequested = 1
	h.Physnets = []*providerv1.PhysnetState{{Name: "br0 on /sys", Ready: true, Mtu: 1500}}
	_, err := answer.HostAnswer(h)
	require.Error(t, err)
	assert.True(t, errors.Is(err, answer.ErrInvalidNetwork), "got %v", err)
}
