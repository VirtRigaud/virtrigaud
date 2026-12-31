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

package controller

import (
	"context"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/agent/answer"
	"github.com/projectbeskar/virtrigaud/internal/k8s"
	"github.com/projectbeskar/virtrigaud/internal/providers/cloudhypervisor"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
	grpcClient "github.com/projectbeskar/virtrigaud/internal/transport/grpc"
	"github.com/projectbeskar/virtrigaud/test/conformance/clustered/agenttarget"
)

// TestAgentIncompatible_ConditionsNameTheVersions: when the real clustered
// Provider refuses a host whose real agent it does not support, the Ready
// conditions of the Host and of a VM bound to it name the agent's API version
// and the versions the Provider accepts.
func TestAgentIncompatible_ConditionsNameTheVersions(t *testing.T) {
	const provider = answer.AgentAPIVersion - 1
	tg, err := agenttarget.New(t, agenttarget.Config{Hosts: []string{agentHost}, ProviderAPIVersion: provider})
	require.NoError(t, err)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	srv := tg.NewGRPCServer()
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	want := fmt.Sprintf("its agent has API version %d and this Provider accepts %d to %d; upgrade the Provider",
		answer.AgentAPIVersion, cloudhypervisor.MinimumAgentAPIVersion, provider)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cli, err := grpcClient.NewClient(ctx, lis.Addr().String(), string(infravirtrigaudiov1beta1.ProviderTypeCloudHypervisor), "prov-a", nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = cli.Close() })
	s := coverageTestScheme(t)
	prov := clusterProvider("prov-a")
	prov.Spec.Type = infravirtrigaudiov1beta1.ProviderTypeCloudHypervisor
	hr := newHostReconciler(s, &stubResolver{provider: cli}, prov, hostCR(agentHost, prov.Name, nil))
	_, err = hr.Reconcile(ctx, hostReq(agentHost))
	require.NoError(t, err)
	ready := hostReadyCondition(t, getHost(t, hr.Client, agentHost))
	assert.Equal(t, metav1.ConditionFalse, ready.Status)
	assert.Equal(t, reasonProviderUnavailable, ready.Reason)
	assert.Contains(t, ready.Message, cloudhypervisor.CauseAgentIncompatible)
	assert.Contains(t, ready.Message, want)

	vm := clusterVM("vm-a", "default", prov.Name)
	vm.UID = "a1b2c3d4-0000-4000-8000-00000000000a"
	vm.Finalizers = []string{infravirtrigaudiov1beta1.VirtualMachineFinalizer}
	ref := contracts.VMRef{ID: "vm-1", HostID: agentHost, Owner: contracts.ObjectIdentity{Namespace: vm.Namespace, Name: vm.Name, UID: string(vm.UID)}}
	_, err = cli.Describe(ctx, ref)
	require.True(t, contracts.IsHostUnavailable(err), "%v", err)
	r := newTestReconciler(s, &stubResolver{provider: cli}, vm, prov)
	key := types.NamespacedName{Namespace: vm.Namespace, Name: vm.Name}
	require.NoError(t, r.Get(ctx, key, vm))
	res, err := r.handleBoundHostUnavailable(ctx, vm, ref, err, "describe")
	require.NoError(t, err)
	assert.Equal(t, ctrl.Result{RequeueAfter: boundHostUnavailableRetryInterval}, res)
	require.NoError(t, r.Get(ctx, key, vm))
	cond := k8s.GetCondition(vm.Status.Conditions, k8s.ConditionReady)
	require.NotNil(t, cond)
	assert.Equal(t, k8s.ReasonHostUnavailable, cond.Reason)
	assert.Contains(t, cond.Message, want)
}
