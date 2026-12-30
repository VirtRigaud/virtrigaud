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

package cloudhypervisor

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/agent/answer"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// publishedAgents are the published releases that have a per-host agent,
// prereleases included, oldest first, with the agent API version of each. Add
// a release when it is published; never remove or change one.
var publishedAgents = []struct {
	release string
	version uint32
}{
	{"v0.5.0-beta.1", 11},
}

// releaseStoresDir holds operation stores written by published agents, one
// directory for each release.
const releaseStoresDir = "../../agent/opstore/testdata/release-stores"

// TestMinimumCoversTheLastPublishedRelease: Providers are upgraded first, so
// the Provider must route the agent of the last published release. It fails
// when APIVersion is raised and the oldest version routed moves above that
// agent's.
func TestMinimumCoversTheLastPublishedRelease(t *testing.T) {
	last := publishedAgents[len(publishedAgents)-1]
	assert.LessOrEqual(t, MinimumAgentAPIVersion, last.version, "the agent of %s", last.release)
	assert.True(t, compatible(last.version, APIVersion),
		"a Provider of version %d must route the agent of %s (version %d): the hosts of that release have no manager until their agents "+
			"are upgraded otherwise", APIVersion, last.release, last.version)
	assert.LessOrEqual(t, last.version, answer.AgentAPIVersion, "agent versions only rise")

	known := map[string]bool{}
	for i, p := range publishedAgents {
		known[p.release] = true
		if i > 0 {
			assert.GreaterOrEqual(t, p.version, publishedAgents[i-1].version, "%s: oldest release first", p.release)
		}
	}
	dirs, err := os.ReadDir(filepath.FromSlash(releaseStoresDir))
	require.NoError(t, err)
	found := 0
	for _, d := range dirs {
		if !d.IsDir() {
			continue
		}
		found++
		assert.True(t, known[d.Name()], "%s has stores in %s: add its agent API version to publishedAgents", d.Name(), releaseStoresDir)
	}
	assert.NotZero(t, found, "no release in %s", releaseStoresDir)
}

// TestVersionWindow: the window's boundaries for this Provider, and for a
// Provider that stands for another release.
func TestVersionWindow(t *testing.T) {
	for _, tc := range []struct{ provider, oldest uint32 }{
		{1, 1}, {2, 1}, {5, 4}, {11, 10}, {12, 11}, {13, 11}, {14, 11}, {15, 11},
	} {
		assert.Equal(t, tc.oldest, oldestAgent(tc.provider), "Provider %d", tc.provider)
		assert.False(t, compatible(tc.oldest-1, tc.provider), "Provider %d, agent too old", tc.provider)
		assert.True(t, compatible(tc.oldest, tc.provider), "Provider %d, oldest agent", tc.provider)
		assert.True(t, compatible(tc.provider, tc.provider), "Provider %d, agent of the same version", tc.provider)
		assert.False(t, compatible(tc.provider+1, tc.provider), "Provider %d, newer agent", tc.provider)
	}
}

// TestHelloVersionBoundaries: a Provider of version 13 routes agents of
// versions 11, 12 and 13. Any other agent receives no call, and the refusal
// names its version, the versions accepted and the side to upgrade, in the
// message and in the metadata, with the cause and the code of before.
func TestHelloVersionBoundaries(t *testing.T) {
	p := newPKI(t)
	for _, tc := range []struct {
		agent   uint32
		refusal string // empty: routed
	}{
		{10, `host "host-a" is unavailable (AgentIncompatible): its agent has API version 10 and this Provider accepts 11 to 13; upgrade the host's agent`},
		{11, ""},
		{12, ""},
		{13, ""},
		{14, `host "host-a" is unavailable (AgentIncompatible): its agent has API version 14 and this Provider accepts 11 to 13; upgrade the Provider`},
	} {
		t.Run("agent "+strconv.Itoa(int(tc.agent)), func(t *testing.T) {
			a := newFakeAgent(t, p, "host-a", fakeAgentOptions{})
			a.apiVersion.Store(tc.agent)
			prov := newProvider(t, p, Options{APIVersion: 13}, a)
			client := providerv1.NewProviderClient(served(t, prov))
			for range 3 {
				_, err := client.Power(ctx(t), signedPower(t, "host-a"))
				if tc.refusal == "" {
					require.NoError(t, err)
					continue
				}
				requireHostUnavailable(t, err, CauseAgentIncompatible)
				assert.ErrorContains(t, err, tc.refusal)
				info, _ := errorInfo(err, contracts.HostUnavailableReason)
				assert.Equal(t, map[string]string{MetadataCause: CauseAgentIncompatible, contracts.HostUnavailableHostKey: "host-a",
					metadataAgentAPIVersion: strconv.Itoa(int(tc.agent)), metadataOldestAgentAPIVersion: "11",
					metadataNewestAgentAPIVersion: "13"}, info.GetMetadata())
			}
			if tc.refusal == "" {
				assert.Len(t, a.received(), 3)
			} else {
				assert.Empty(t, a.received(), "a refused agent receives no call")
			}
			assert.EqualValues(t, 1, a.hellos.Load(), "one Hello per connection")
		})
	}
}

// TestAgentIncompatibleWithoutVersion: the refusal of an agent that does not
// serve Hello says that it reports no version, and carries none.
func TestAgentIncompatibleWithoutVersion(t *testing.T) {
	err := agentIncompatible("host-a", 0, 13)
	requireHostUnavailable(t, err, CauseAgentIncompatible)
	assert.ErrorContains(t, err, "its agent reports no API version and this Provider accepts 11 to 13; upgrade the host's agent")
	info, _ := errorInfo(err, contracts.HostUnavailableReason)
	assert.NotContains(t, info.GetMetadata(), metadataAgentAPIVersion)
}

// TestOldestAgentRelayedUnchanged: what the manager asks since version 11
// reaches an agent of version 11 byte for byte, so that the agent itself
// answers what it knows of it or refuses it; the Provider drops nothing.
func TestOldestAgentRelayedUnchanged(t *testing.T) {
	p := newPKI(t)
	a := newFakeAgent(t, p, "host-a", fakeAgentOptions{})
	a.apiVersion.Store(MinimumAgentAPIVersion)
	cc := served(t, newProvider(t, p, Options{}, a))
	release := &providerv1.AdminRequest{TargetHostId: "host-a", AnswerNonce: make([]byte, 16),
		Grant:           &providerv1.OperationGrant{Body: []byte("operation_release"), Signature: []byte("sig"), SignerCertChain: [][]byte{[]byte("leaf")}},
		AuthorityRecord: &providerv1.SignedBlob{BodyType: "record", Body: []byte("gone")}}
	for method, req := range map[string]proto.Message{
		providerv1.Provider_GetHostInfo_FullMethodName: &providerv1.GetHostInfoRequest{HostId: "host-a", AnswerNonce: make([]byte, 16), StoreCapacityVersion: 2},
		providerv1.HostAuthority_Admin_FullMethodName:  release,
	} {
		raw, err := proto.Marshal(req)
		require.NoError(t, err)
		_, _ = invokeRaw(t, cc, method, raw)
		got := a.received()
		require.NotEmpty(t, got, method)
		assert.Equal(t, raw, got[len(got)-1].raw, method)
	}
}
