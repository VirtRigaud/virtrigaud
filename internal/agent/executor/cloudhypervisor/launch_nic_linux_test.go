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
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/projectbeskar/virtrigaud/internal/agent/executor"
	ch "github.com/projectbeskar/virtrigaud/internal/agent/executor/cloudhypervisor"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// recordView is the part of a VM record these tests read.
type recordView struct {
	PID       int32  `json:"pid"`
	StartTime uint64 `json:"startTime"`
	NICs      []struct {
		Name      string `json:"name"`
		Releasing bool   `json:"releasing"`
	} `json:"nics"`
}

func (x *hx) record(vm string) recordView {
	x.t.Helper()
	b, err := os.ReadFile(filepath.Join(x.opts.StateDir, "vms", vm+".json"))
	require.NoError(x.t, err)
	var r recordView
	require.NoError(x.t, json.Unmarshal(b, &r))
	return r
}

// stepsRun records the steps the executor is asked to run, in order.
func (x *hx) stepsRun() func() []string {
	var mu sync.Mutex
	var steps []string
	x.wrap.mu.Lock()
	x.wrap.beforeRun = func(_ executor.Operation, step string) {
		mu.Lock()
		steps = append(steps, step)
		mu.Unlock()
	}
	x.wrap.mu.Unlock()
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), steps...)
	}
}

// The net helper stops during a Create: the launch's prepare of the NIC
// fails (the VMM, spawned and created, is discarded and its leaf read
// empty), then the release of the NIC fails too. The launch is in doubt
// (a TAP of it may remain), and it is not done: its VMM is gone, the
// record names no process any more and its NIC is being released. The
// Create holds the VM OutcomeUnknown; its boot never runs, so the VM never
// starts without its NIC. Once the helper is back the network reconcile
// finishes the release; nothing can start the held VM (every operation of
// it but a Delete is refused, and that one only after the operation is
// released).
func TestLaunchNICPrepareAndReleaseFailNeverBootsWithoutNIC(t *testing.T) {
	x, n := newNetHx(t)
	steps := x.stepsRun()
	down := errors.New("net helper: connection refused")
	n.set(func(n *fakeNetwork) { n.prepareErr, n.releaseErr = down, down })

	vm, b := "vm-a", rid()
	v := x.run(vm, b, kCreate, netPayload(t, oneNetwork))
	require.Equal(t, opstore.StateOutcomeUnknown, v.State, "reason %s", v.Reason)
	assert.Equal(t, []string{ch.StepPrepareStorage, ch.StepLaunch}, steps(), "the boot never runs")
	assert.Nil(t, x.vmm.proc(vm), "no VMM runs")
	rec := x.record(vm)
	assert.Zero(t, rec.PID, "the discarded VMM is cleared from the record")
	assert.Zero(t, rec.StartTime)
	require.Len(t, rec.NICs, 1, "the NIC stays recorded until it is released")
	assert.True(t, rec.NICs[0].Releasing)

	n.set(func(n *fakeNetwork) { n.prepareErr, n.releaseErr = nil, nil })
	_, err := x.exec.ReconcileNetwork(context.Background())
	require.NoError(t, err)
	assert.Nil(t, n.tap(vm), "the release is finished")
	d := x.tryAdmit(vm, b, kPowerOn)
	assert.Equal(t, opstore.OutcomeRefused, d.Outcome, "the held VM is never started")
	assert.Nil(t, x.vmm.proc(vm))
}

// The same Create with a release that succeeds: nothing of the launch is
// left on the network and the VMM is gone, so the launch is not performed
// (FailedDirty not_performed), and a plain Delete cleans up.
func TestLaunchNICPrepareFailsReleasedNotPerformed(t *testing.T) {
	x, n := newNetHx(t)
	n.set(func(n *fakeNetwork) { n.prepareErr = errors.New("net helper: connection refused") })
	vm, b := "vm-a", rid()
	v := x.run(vm, b, kCreate, netPayload(t, oneNetwork))
	require.Equal(t, opstore.StateFailedDirty, v.State)
	require.Equal(t, opstore.ReasonNotPerformed, v.Reason)
	assert.Nil(t, x.vmm.proc(vm))
	assert.Nil(t, n.tap(vm))
	assert.Zero(t, x.record(vm).PID)

	n.set(func(n *fakeNetwork) { n.prepareErr = nil })
	v = x.run(vm, b, kDelete, nil)
	require.Equal(t, opstore.StateCompleted, v.State, "reason %s", v.Reason)
	x.nothingLeft(vm)
}

// A launch whose VMM lacks its NIC (vm.add-net kept nothing) and whose
// discard cannot be confirmed (the kill does not take) leaves a created
// VMM, a recorded pid and a NIC the VMM does not hold. The launch is not
// done: the boot never runs and the VMM is never booted without its NIC.
func TestLaunchVMMWithoutNICNotDone(t *testing.T) {
	x, _ := newNetHx(t)
	steps := x.stepsRun()
	x.vmm.knobs(func(f *fakeVMM) { f.addNetDrop, f.killNoop = true, true })
	vm := "vm-a"
	v := x.run(vm, rid(), kCreate, netPayload(t, oneNetwork))
	require.Equal(t, opstore.StateOutcomeUnknown, v.State, "reason %s", v.Reason)
	assert.Equal(t, []string{ch.StepPrepareStorage, ch.StepLaunch}, steps(), "the boot never runs")
	p := x.vmm.proc(vm)
	require.NotNil(t, p, "the VMM the kill did not take is still there")
	p.mu.Lock()
	state := p.state
	p.mu.Unlock()
	assert.NotEqual(t, ch.StateRunning, state, "it was never booted")
	x.vmm.knobs(func(f *fakeVMM) { f.killNoop = false })
}

// A launch whose VMM died after the launch ended (before the step was
// recorded done) is not done on the strength of its recorded pid: the
// recovery's inspection finds no VMM, and the Create holds the VM
// OutcomeUnknown instead of booting a VM whose launch it cannot prove.
func TestLaunchInspectionNeedsTheVMM(t *testing.T) {
	x, _ := newNetHx(t)
	vm, b := "vm-a", rid()
	pl := netPayload(t, oneNetwork)
	ctx := x.crashAt(ch.StepLaunch, false)
	ref := x.admit(vm, b, kCreate, pl)
	_, _ = x.s.Execute(ctx, ref, pl)
	p := x.vmm.proc(vm)
	require.NotNil(t, p)
	require.NotZero(t, x.record(vm).PID)
	x.vmm.exit(p)
	x.restart()
	v := x.view(ref)
	require.Equal(t, opstore.StateOutcomeUnknown, v.State, "reason %s", v.Reason)
	assert.Nil(t, x.vmm.proc(vm), "nothing was booted")
}

// A power-on of a stopped VM whose NIC's TAP cannot be made (the net
// helper is down) fails not performed and starts nothing; the NIC stays
// recorded, and the power-on succeeds with it once the helper is back.
func TestPowerOnNICPrepareFailsNotPerformed(t *testing.T) {
	x, n := newNetHx(t)
	vm, b := "vm-a", rid()
	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kCreate, netPayload(t, oneNetwork)).State)
	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kPowerOff, nil).State)

	n.set(func(n *fakeNetwork) { n.prepareErr = errors.New("net helper: connection refused") })
	v := x.run(vm, b, kPowerOn, nil)
	require.NotEqual(t, opstore.StateCompleted, v.State)
	assert.Equal(t, opstore.ReasonNotPerformed, v.Reason)
	assert.Nil(t, x.vmm.proc(vm), "nothing runs")
	rec := x.record(vm)
	require.Len(t, rec.NICs, 1)
	assert.False(t, rec.NICs[0].Releasing)

	n.set(func(n *fakeNetwork) { n.prepareErr = nil })
	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kPowerOn, nil).State)
	require.NotNil(t, x.vmm.proc(vm))
	assert.Len(t, x.vmm.proc(vm).nets, 1, "the VM runs with its NIC")
}

// A power-on or reboot of a stopped VM whose NIC is being released (a
// forget step stopped after marking it) refuses before anything is
// spawned: the VM is never started without its NIC.
func TestBootRefusesReleasingNIC(t *testing.T) {
	for _, kind := range []providerv1.OperationKind{kPowerOn, kReboot} {
		t.Run(kind.String(), func(t *testing.T) {
			x, n := newNetHx(t)
			vm, b := "vm-a", rid()
			require.Equal(t, opstore.StateCompleted, x.run(vm, b, kCreate, netPayload(t, oneNetwork)).State)
			require.Equal(t, opstore.StateCompleted, x.run(vm, b, kPowerOff, nil).State)
			n.set(func(n *fakeNetwork) { n.releaseErr = errors.New("net helper: connection refused") })
			op := executor.Operation{OpID: rid(), VMUID: vm, BindingID: b, Kind: kDelete}
			require.Error(t, x.exec.Run(context.Background(), op, executor.Step{Name: ch.StepForget}))
			require.True(t, x.record(vm).NICs[0].Releasing)
			spawns, _, _, _ := x.vmm.counts()

			v := x.run(vm, b, kind, nil)
			assert.NotEqual(t, opstore.StateCompleted, v.State)
			assert.Equal(t, opstore.ReasonNotPerformed, v.Reason)
			assert.Nil(t, x.vmm.proc(vm), "nothing runs")
			after, _, _, _ := x.vmm.counts()
			assert.Equal(t, spawns, after, "no VMM was spawned")
		})
	}
}
