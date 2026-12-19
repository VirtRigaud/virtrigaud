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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/types"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
)

// A manager that stops right after it wrote a Create as Terminal has already
// recorded the VM's size: without it needsReconfigure takes the VM for one
// whose size is not tracked yet, and every later resize is ignored.
func TestIdentityCreate_SizeRecordedWithTerminal(t *testing.T) {
	stub := newIdentityStub()
	r, req := identityFixture(t, stub)
	honestReconfigure(t, r)
	r.operationCrashHook = func(_ context.Context, p operationCrashPoint) bool { return p == crashAfterTerminal }
	_, err := r.Reconcile(context.Background(), req)
	require.ErrorIs(t, err, errOperationCrashed)

	vm := idVM(t, r)
	require.Equal(t, "vm-1", vm.Status.ID)
	require.NotNil(t, vm.Status.CurrentResources, "the size is written with the Terminal marker")
	assert.Equal(t, int32(2), *vm.Status.CurrentResources.CPU)
	assert.Equal(t, int64(4096), *vm.Status.CurrentResources.MemoryMiB)

	// The spec is changed before the next manager's first reconcile.
	r.operationCrashHook = nil
	setVMSpec(t, r, func(vm *infravirtrigaudiov1beta1.VirtualMachine) {
		vm.Spec.Resources = &infravirtrigaudiov1beta1.VirtualMachineResources{CPU: i32p(3)}
	})
	reconcileN(t, r, req, 2)
	require.NotNil(t, findAttempt(idVM(t, r), contracts.OperationKindReconfigure), "the resize is sent")
}

// The size recorded is the one the Create asked for, not the class's when the
// Create ends: a class changed meanwhile is a resize still to be sent.
func TestIdentityCreate_SizeIsTheRequestedOne(t *testing.T) {
	stub := newIdentityStub()
	r, req := identityFixture(t, stub)
	honestReconfigure(t, r)
	outcome := contracts.TaskOutcomeRunning
	stub.onSend = func(contracts.PreparedOperation) (contracts.OperationAnswer, error) {
		return contracts.OperationAnswer{ID: "vm-1", TaskRef: "create-task"}, nil
	}
	stub.onTask = func(string) (contracts.TaskStatus, error) { return contracts.TaskStatus{Outcome: outcome}, nil }
	reconcileN(t, r, req, 1)
	require.Empty(t, idVM(t, r).Status.ID, "the Create is still running")

	class := &infravirtrigaudiov1beta1.VMClass{}
	require.NoError(t, r.Get(context.Background(), types.NamespacedName{Namespace: clusteredNS, Name: smallVMClass(clusteredNS).Name}, class))
	class.Spec.CPU = 6
	require.NoError(t, r.Update(context.Background(), class))

	outcome = contracts.TaskOutcomeSucceeded
	reconcileN(t, r, req, 1)
	vm := idVM(t, r)
	require.Equal(t, "vm-1", vm.Status.ID)
	require.NotNil(t, vm.Status.CurrentResources)
	assert.Equal(t, int32(2), *vm.Status.CurrentResources.CPU)
}
