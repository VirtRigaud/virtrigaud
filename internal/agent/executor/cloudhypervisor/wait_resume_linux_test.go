//go:build virtrigaud_dev && linux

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

package cloudhypervisor_test

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/projectbeskar/virtrigaud/internal/agent/executor"
	ch "github.com/projectbeskar/virtrigaud/internal/agent/executor/cloudhypervisor"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
)

// powerLossAtWaitRunning runs a Create until the agent stops right before
// its wait-running step (the step's intent recorded, the VM booted), then
// ends the VM's VMM, as a host power loss does.
func powerLossAtWaitRunning(t *testing.T, x *hx, vm string) opstore.OpRef {
	t.Helper()
	ctx := x.crashAt(ch.StepWaitRunning, true)
	ref := x.admit(vm, rid(), kCreate, payload(t, smallClass))
	_, _ = x.s.Execute(ctx, ref, payload(t, smallClass))
	p := x.vmm.proc(vm)
	require.NotNil(t, p)
	x.vmm.exit(p)
	require.Equal(t, executor.VMState{Exists: true}, x.describe(vm), "the record is kept, the VMM is gone")
	return ref
}

// A Create stopped at wait-running by a host power loss: after the restart
// the resumed wait finds the VM's VMM positively gone and boots the VM
// again, as the boot step does for a VMM whose handle was lost; the Create
// completes, and the launch is never run again.
func TestResumedWaitRunningBootsGoneVMM(t *testing.T) {
	x := newHx(t)
	vm := "vm-a"
	ref := powerLossAtWaitRunning(t, x, vm)
	x.restart()
	v := x.view(ref)
	require.Equal(t, opstore.StateCompleted, v.State, "reason %s", v.Reason)
	spawns, _, _, populated := x.vmm.counts()
	assert.Equal(t, 2, spawns, "one new VMM, for the boot")
	assert.Zero(t, populated, "never two VMMs of the VM")
	assert.Equal(t, executor.VMState{Exists: true, Running: true}, x.describe(vm))
}

// Unknown no-VMM evidence (the VMM cannot be read) never boots: the resumed
// wait fails as before, and nothing is spawned.
func TestResumedWaitRunningUnknownEvidenceSpawnsNothing(t *testing.T) {
	x := newHx(t)
	vm := "vm-a"
	ref := powerLossAtWaitRunning(t, x, vm)
	x.vmm.knobs(func(f *fakeVMM) { f.findErr = errors.New("fake: the VM scope is not verified") })
	x.restart()
	v := x.view(ref)
	assert.Equal(t, opstore.StateOutcomeUnknown, v.State, "held, never decided on unknown evidence")
	assert.Equal(t, opstore.ReasonProbeError, v.Reason)
	spawns, _, _, populated := x.vmm.counts()
	assert.Equal(t, 1, spawns, "nothing spawned on unknown evidence")
	assert.Zero(t, populated, "never two VMMs of the VM")
}

// A wait retried in the same agent process (its run ended on a store
// error, here a stop before the step; the agent did not restart) is not
// resumed: a VMM gone meanwhile is not booted again, and the Create fails
// as before.
func TestWaitRunningRetriedInProcessDoesNotBoot(t *testing.T) {
	x := newHx(t)
	vm := "vm-a"
	ctx := x.crashAt(ch.StepWaitRunning, true)
	ref := x.admit(vm, rid(), kCreate, payload(t, smallClass))
	_, _ = x.s.Execute(ctx, ref, payload(t, smallClass))
	p := x.vmm.proc(vm)
	require.NotNil(t, p)
	x.vmm.exit(p)
	v, _ := x.s.Execute(context.Background(), ref, payload(t, smallClass))
	assert.Equal(t, opstore.StateFailedDirty, v.State, "reason %s", v.Reason)
	spawns, _, _, _ := x.vmm.counts()
	assert.Equal(t, 1, spawns, "no boot on an in-process retry")
}

// A wait that was not resumed (the VMM ended during this run) never boots:
// the Create fails as before.
func TestWaitRunningNotResumedDoesNotBoot(t *testing.T) {
	x := newHx(t)
	vm := "vm-a"
	x.wrap.mu.Lock()
	x.wrap.beforeRun = func(_ executor.Operation, step string) {
		if step == ch.StepWaitRunning {
			if p := x.vmm.proc(vm); p != nil {
				x.vmm.exit(p)
			}
		}
	}
	x.wrap.mu.Unlock()
	v := x.runCtx(context.Background(), vm, rid(), kCreate, payload(t, smallClass))
	assert.Equal(t, opstore.StateFailedDirty, v.State, "reason %s", v.Reason)
	spawns, _, _, _ := x.vmm.counts()
	assert.Equal(t, 1, spawns)
}
