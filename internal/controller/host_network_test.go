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
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// labNetwork is a host's report of one ready untagged physical network "lab"
// with MTU 1500 (ready) or not ready (BRIDGE_MISSING).
func labNetwork(ready bool) *providerv1.HostNetwork {
	p := &providerv1.PhysnetState{Name: "lab", Ready: true, Mtu: 1500, Untagged: true}
	if !ready {
		p = &providerv1.PhysnetState{Name: "lab", Reason: hostidentity.PhysnetBridgeMissing}
	}
	return &providerv1.HostNetwork{Physnets: []*providerv1.PhysnetState{p}}
}

// labPool is the fixture host's HostPool with one untagged None entry on
// physical network "lab" of MTU mtu.
func labPool(mtu int32) *infravirtrigaudiov1beta1.HostPool {
	return &infravirtrigaudiov1beta1.HostPool{
		ObjectMeta: metav1.ObjectMeta{Name: "pool-a", Namespace: clusteredNS},
		Spec: infravirtrigaudiov1beta1.HostPoolSpec{ProviderRef: infravirtrigaudiov1beta1.LocalObjectReference{Name: "prov-cluster"},
			Networks: []infravirtrigaudiov1beta1.PoolNetworkRef{
				{Name: "br-legacy"},
				{Name: "lab-net", PhysicalNetwork: "lab",
					Segmentation: &infravirtrigaudiov1beta1.NetworkSegmentation{Mode: infravirtrigaudiov1beta1.NetworkSegmentationUntagged},
					MTU:          ptr.To(mtu), AntiSpoof: infravirtrigaudiov1beta1.NetworkAntiSpoofNone},
			}},
	}
}

// TestHostReportedLabels: the heartbeat asks for the network state; a
// verified report sets the physical network label, and the entry label once
// the HostPool's catalogue has an entry the host can realise; the labels
// follow each report and catalogue change, and are removed when the answer
// is missing or the agent stops reporting.
func TestHostReportedLabels(t *testing.T) {
	ctx := context.Background()
	f := newInvFixture(t, testPolicy(t))
	f.signed.apiVersion = hostidentity.NetworkAgentAPIVersion
	f.signed.storeCapacity = func() *providerv1.StoreCapacity { return capacityOf(10) }
	f.signed.storage = func() *providerv1.HostStorage { return &providerv1.HostStorage{} }
	ready := true
	f.signed.network = func() *providerv1.HostNetwork { return labNetwork(ready) }

	h := f.reconcile(t)
	assert.EqualValues(t, hostidentity.NetworkVersion, f.lastQuery(t).NetworkVersion)
	assert.Equal(t, map[string]string{"physnet.net.virtrigaud.io/lab": "true"}, h.Status.ReportedLabels,
		"no HostPool: physical network label only")

	pool := labPool(1500)
	require.NoError(t, f.r.Create(ctx, pool))
	reqs := f.r.hostsOfPool(ctx, pool)
	require.Len(t, reqs, 1, "a HostPool change re-drives its Hosts")
	assert.Equal(t, "host-alpha", reqs[0].Name)
	f.clock.advance(time.Second)
	h = f.reconcile(t)
	want := map[string]string{"physnet.net.virtrigaud.io/lab": "true", "entry.net.virtrigaud.io/lab-net": "true"}
	assert.Equal(t, want, h.Status.ReportedLabels)

	// An identical report keeps exactly the same labels.
	f.clock.advance(time.Second)
	assert.Equal(t, want, f.reconcile(t).Status.ReportedLabels)
	// Two identical verified passes change nothing the network report
	// drives. (The Host is still rewritten on every pass: the inventory's
	// answer digest and the Verified condition's message change with every
	// signed answer, independently of the network state.)
	before := f.reconcile(t)
	after := f.reconcile(t)
	assert.Equal(t, want, after.Status.ReportedLabels)
	b, a := before.Status.DeepCopy(), after.Status.DeepCopy()
	b.AgentInventory, a.AgentInventory, b.Conditions, a.Conditions = nil, nil, nil, nil
	assert.Equal(t, b, a, "an identical report changed the Host's status")

	// The physical network goes down: every label goes.
	ready = false
	f.clock.advance(time.Second)
	assert.Empty(t, f.reconcile(t).Status.ReportedLabels)
	ready = true

	// A catalogue entry the host cannot realise as defined (other MTU).
	cur := &infravirtrigaudiov1beta1.HostPool{}
	require.NoError(t, f.r.Get(ctx, client.ObjectKeyFromObject(pool), cur))
	cur.Spec.Networks = labPool(9000).Spec.Networks
	require.NoError(t, f.r.Update(ctx, cur))
	f.clock.advance(time.Second)
	assert.Equal(t, map[string]string{"physnet.net.virtrigaud.io/lab": "true"}, f.reconcile(t).Status.ReportedLabels)
	cur.Spec.Networks = labPool(1500).Spec.Networks
	require.NoError(t, f.r.Update(ctx, cur))
	f.clock.advance(time.Second)
	assert.Equal(t, want, f.reconcile(t).Status.ReportedLabels)

	// The answer is missing: no label survives on stale data.
	f.signed.hostErr = errors.New("unreachable")
	f.clock.advance(time.Second)
	assert.Empty(t, f.reconcile(t).Status.ReportedLabels)
	f.signed.hostErr = nil
	f.clock.advance(time.Second)
	assert.Equal(t, want, f.reconcile(t).Status.ReportedLabels)

	// The agent is downgraded and stops reporting its network.
	f.signed.apiVersion, f.signed.network = hostidentity.NetworkAgentAPIVersion-1, nil
	f.clock.advance(time.Second)
	assert.Empty(t, f.reconcile(t).Status.ReportedLabels)
}

// TestHostReportedLabels_NeverFromSpec: Host.spec.labels never produce a
// reported label, and a report that fails verification sets none.
func TestHostReportedLabels_NeverFromSpec(t *testing.T) {
	ctx := context.Background()
	f := newInvFixture(t, testPolicy(t))
	f.signed.apiVersion = hostidentity.NetworkAgentAPIVersion
	f.signed.storeCapacity = func() *providerv1.StoreCapacity { return capacityOf(10) }
	f.signed.storage = func() *providerv1.HostStorage { return &providerv1.HostStorage{} }
	require.NoError(t, f.r.Create(ctx, labPool(1500)))
	h := &infravirtrigaudiov1beta1.Host{}
	require.NoError(t, f.r.Get(ctx, client.ObjectKey{Namespace: clusteredNS, Name: "host-alpha"}, h))
	h.Spec.Labels = map[string]string{"entry.net.virtrigaud.io/lab-net": "true", "physnet.net.virtrigaud.io/lab": "true"}
	require.NoError(t, f.r.Update(ctx, h))

	// No network reported (an agent that runs no VM networking).
	f.signed.network = func() *providerv1.HostNetwork { return &providerv1.HostNetwork{} }
	assert.Empty(t, f.reconcile(t).Status.ReportedLabels)

	// A report that breaks the contract (an open reason) is no answer.
	f.signed.network = func() *providerv1.HostNetwork {
		return &providerv1.HostNetwork{Physnets: []*providerv1.PhysnetState{{Name: "lab", Ready: true, Mtu: 1500, Untagged: true,
			Capabilities: []string{"isolation"}}}}
	}
	f.clock.advance(time.Second)
	assert.Empty(t, f.reconcile(t).Status.ReportedLabels)
}
