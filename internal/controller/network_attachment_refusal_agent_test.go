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
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/k8s"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
)

// These tests run the network refusal of an in-flight Create against a real
// per-host agent (agenttarget): a bare NO_RECORD never closes the Create.

// withNetwork gives e's VM one network on VMNetworkAttachment "lan" (no
// field the Provider refuses yet).
func (e *agentEnv) withNetwork(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, e.r.Create(ctx, &infravirtrigaudiov1beta1.VMNetworkAttachment{
		ObjectMeta: metav1.ObjectMeta{Name: "lan", Namespace: e.req.Namespace}}))
	vm := e.vm(t)
	vm.Spec.Networks = []infravirtrigaudiov1beta1.VMNetworkRef{{Name: "lan", NetworkRef: &infravirtrigaudiov1beta1.ObjectRef{Name: "lan"}}}
	require.NoError(t, e.r.Update(ctx, vm))
}

// askIsolation edits "lan" to ask for an isolation the Provider does not
// enforce.
func (e *agentEnv) askIsolation(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	lan := &infravirtrigaudiov1beta1.VMNetworkAttachment{}
	require.NoError(t, e.r.Get(ctx, client.ObjectKey{Namespace: e.req.Namespace, Name: "lan"}, lan))
	lan.Spec.Security = &infravirtrigaudiov1beta1.NetworkSecurityConfig{
		Isolation: &infravirtrigaudiov1beta1.NetworkIsolationConfig{Mode: "strict"}}
	require.NoError(t, e.r.Update(ctx, lan))
}

// On a host the host ledger drives, a refused Create lost before it reached
// the agent closes only on the agent's signed retirement (Retired, never
// Cancelled on a bare NO_RECORD); the VM is then held as not created, and a
// plain Delete releases it (the agent signs RETIRED again), without force
// or orphan.
func TestAgentIdentity_NetworkRefusalRetiredCreateThenDelete(t *testing.T) {
	e := newAgentEnv(t)
	e.withNetwork(t)
	_, a, _, _ := e.lostCreate(t)
	e.askIsolation(t)

	var closed *infravirtrigaudiov1beta1.OperationAttempt
	for i := 0; i < 10 && closed == nil; i++ {
		e.step(t, 1)
		if c := findAttempt(e.vm(t), contracts.OperationKindCreate); c != nil && c.Phase == infravirtrigaudiov1beta1.OperationAttemptPhaseTerminal {
			closed = c
		}
	}
	require.NotNil(t, closed, "the lost Create did not close: ready %s: %s", readyReason(e.vm(t)), readyMessage(e.vm(t)))
	assert.Equal(t, a.OpID, closed.OpID)
	assert.Equal(t, infravirtrigaudiov1beta1.OperationAttemptOutcomeRetired, closed.Outcome, "closed only on the signed retirement")
	e.step(t, 2)
	vm := e.vm(t)
	assert.Equal(t, k8s.ReasonNetworkNotSupported, readyReason(vm))
	assert.True(t, strings.HasPrefix(readyMessage(vm), networkRefusalCreatePrefix), readyMessage(vm))
	assert.Empty(t, vm.Status.ID)
	assert.Zero(t, e.createOps(t), "the Create never ran")

	e.markDeleted(t)
	for i := 0; i < 10 && e.vm(t) != nil; i++ {
		e.step(t, 1)
	}
	require.Nil(t, e.vm(t), "a plain Delete releases the VM")
	assert.Zero(t, e.createOps(t))
}

// While no retirement is signed (here every retirement is lost on its way),
// a refused Create the agent signs it has no record of is held and never
// delivered again by the manager. A copy still in transit that the agent
// admits afterwards (delivered here once, as a delivery under its grant
// would be) is discovered: the VM is recorded (id and host) and held as
// existing and kept powered off, never reported as not created.
func TestAgentIdentity_NetworkRefusalLateAdmittedCreateDiscovered(t *testing.T) {
	e := newAgentEnv(t)
	e.withNetwork(t)
	_, a, p, _ := e.lostCreate(t)
	e.askIsolation(t)
	e.auth.dropRetires.Store(true)
	e.step(t, 3)
	vm := e.vm(t)
	held := findAttempt(vm, contracts.OperationKindCreate)
	require.NotNil(t, held)
	assert.NotEqual(t, infravirtrigaudiov1beta1.OperationAttemptPhaseTerminal, held.Phase, "a bare NO_RECORD never closes it")
	// Held: by the retirement path's own hold here (its answer is lost),
	// with the refused fields named.
	assert.Contains(t, readyMessage(vm), networkRefusalDetail)
	assert.Zero(t, e.createOps(t), "the manager never delivered it again")

	// The copy in transit arrives (and retirements reach the agent again:
	// it refuses to retire an operation it holds).
	e.auth.dropRetires.Store(false)
	ctx := context.Background()
	ia, _, ok := e.r.identityAttemptFor(ctx, vm, e.provider, e.cli)
	require.True(t, ok)
	_, err := e.r.signedSend(ctx, vm, ia, a, &p, false)
	require.NoError(t, err, "late delivery: %v", err)

	for i := 0; i < 10; i++ {
		e.step(t, 1)
		if vm = e.vm(t); vm.Status.ID != "" && readyReason(vm) == k8s.ReasonNetworkNotSupported &&
			strings.HasPrefix(readyMessage(vm), networkRefusalExistingPrefix) {
			break
		}
	}
	require.NotEmpty(t, vm.Status.ID, "the VM the late Create made is recorded: ready %s: %s", readyReason(vm), readyMessage(vm))
	require.NotNil(t, vm.Status.Placement)
	assert.Equal(t, agentHost, vm.Status.Placement.Host)
	assert.Equal(t, k8s.ReasonNetworkNotSupported, readyReason(vm))
	assert.True(t, strings.HasPrefix(readyMessage(vm), networkRefusalExistingPrefix), "never reported as not created: %s", readyMessage(vm))
	assert.Equal(t, 1, e.createOps(t))
}
