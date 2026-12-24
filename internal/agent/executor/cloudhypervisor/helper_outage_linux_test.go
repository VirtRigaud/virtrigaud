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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/projectbeskar/virtrigaud/internal/agent/executor"
	ch "github.com/projectbeskar/virtrigaud/internal/agent/executor/cloudhypervisor"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// outageWaits is how many times an operation is driven while the vmm helper
// is down: more than the store's bound for a step refused not ready.
const outageWaits = opstore.DefaultNotReadyAttempts + 6

// through drives ref as the runner does. Every time the operation waits for
// the host it must still be executing; after outageWaits waits the vmm helper
// is started again and the operation must end.
func (x *hx) through(ref opstore.OpRef, pl []byte) opstore.OpView {
	x.t.Helper()
	for n := 1; n < 2*outageWaits; n++ {
		v, err := x.s.Execute(context.Background(), ref, pl)
		if err == nil {
			require.Greater(x.t, n, outageWaits, "ended %v{%s} while the helper was down", v.State, v.Reason)
			return v
		}
		require.ErrorIs(x.t, err, opstore.ErrAwaitingHost)
		require.Equal(x.t, opstore.StateExecuting, x.view(ref).State)
		if n == outageWaits {
			x.vmm.setDown(false)
		}
	}
	x.t.Fatal("the operation never ended after the helper's return")
	return opstore.OpView{}
}

// downOnce returns a hook that stops the vmm helper the first time it runs.
func (x *hx) downOnce() func() {
	done := false
	return func() {
		if !done {
			done = true
			x.vmm.setDown(true)
		}
	}
}

// downAt stops the vmm helper just before the first run of step.
func (x *hx) downAt(step string) {
	down := x.downOnce()
	x.wrap.mu.Lock()
	defer x.wrap.mu.Unlock()
	x.wrap.beforeRun = func(_ executor.Operation, s string) {
		if s == step {
			down()
		}
	}
}

// running creates vm and leaves it running.
func (x *hx) running(vm string, b []byte) {
	x.t.Helper()
	require.Equal(x.t, opstore.StateCompleted, x.run(vm, b, kCreate, payload(x.t, smallClass)).State)
}

// An outage of the vmm helper that begins at any step of a Delete, or inside
// one, and lasts longer than every bound of the store: the Delete waits, and
// completes by itself once the helper is back. The power button is pressed
// once, the kill is done once, and nothing of the VM is left.
func TestDeleteWaitsForTheHelper(t *testing.T) {
	for _, tc := range []struct {
		name  string
		begin func(x *hx)
	}{
		{"before stop", func(x *hx) { x.vmm.setDown(true) }},
		{"during stop, after the power button", func(x *hx) {
			down := x.downOnce()
			x.vmm.knobs(func(f *fakeVMM) { f.ignoreButton, f.onButton = true, down })
		}},
		{"before kill", func(x *hx) {
			x.vmm.knobs(func(f *fakeVMM) { f.ignoreButton = true })
			x.downAt(ch.StepKill)
		}},
		{"at the kill's request", func(x *hx) {
			// The helper stops between the kill step's question and its kill.
			down := x.downOnce()
			x.vmm.knobs(func(f *fakeVMM) { f.beforeKill = down })
		}},
		{"before storage-delete", func(x *hx) { x.downAt(ch.StepStorageDelete) }},
		{"before forget", func(x *hx) { x.downAt(ch.StepForget) }},
		{"during forget, at the leaf's removal", func(x *hx) {
			down := x.downOnce()
			x.vmm.knobs(func(f *fakeVMM) { f.beforeRemove = down })
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := newHx(t)
			vm, b := "vm-a", rid()
			x.running(vm, b)
			_, _, before, _ := x.vmm.counts()
			tc.begin(x)
			v := x.through(x.admit(vm, b, kDelete, nil), nil)
			require.Equal(t, opstore.StateCompleted, v.State, "reason %s", v.Reason)
			x.nothingLeft(vm)
			_, _, kills, _ := x.vmm.counts()
			assert.Equal(t, 1, kills-before)
			x.vmm.knobs(func(f *fakeVMM) { assert.Equal(t, 1, f.buttons) })
		})
	}
}

// The same for the operations on a VM that stays: each ends by itself once
// the helper is back, has its effect once, and the VM's Delete is then
// admitted and completes.
func TestPowerOperationsWaitForTheHelper(t *testing.T) {
	stopped := func(x *hx) { x.vmm.setDown(true) }
	for _, tc := range []struct {
		name    string
		kind    providerv1.OperationKind
		begin   func(x *hx)
		running bool
		reboots int
		buttons int
	}{
		{name: "power-off, before", kind: kPowerOff, begin: stopped},
		{name: "power-off, before its kill", kind: kPowerOff, begin: func(x *hx) {
			down := x.downOnce()
			x.vmm.knobs(func(f *fakeVMM) { f.shutdownStuck, f.beforeKill = map[string]bool{"vm-a": true}, down })
		}},
		{name: "shutdown, before", kind: kShutdown, begin: stopped, buttons: 1},
		{name: "reboot, before", kind: kReboot, begin: stopped, running: true, reboots: 1},
		{name: "reboot, before wait-running", kind: kReboot, begin: func(x *hx) { x.downAt(ch.StepWaitRunning) }, running: true, reboots: 1},
		{name: "power-on of a running VM", kind: kPowerOn, begin: func(x *hx) {
			// A boot reads the VMM for up to SocketWait before it gives up.
			x.opts.SocketWait = 50 * time.Millisecond
			x.restart()
			x.vmm.setDown(true)
		}, running: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := newHx(t)
			vm, b := "vm-a", rid()
			x.running(vm, b)
			p := x.vmm.proc(vm)
			tc.begin(x)
			v := x.through(x.admit(vm, b, tc.kind, nil), nil)
			require.Equal(t, opstore.StateCompleted, v.State, "reason %s", v.Reason)
			assert.Equal(t, executor.VMState{Exists: true, Running: tc.running}, x.describe(vm))
			spawns, _, _, _ := x.vmm.counts()
			assert.Equal(t, 1, spawns)
			p.mu.Lock()
			assert.Equal(t, tc.reboots, p.reboots)
			p.mu.Unlock()
			x.vmm.knobs(func(f *fakeVMM) { assert.Equal(t, tc.buttons, f.buttons) })

			require.Equal(t, opstore.StateCompleted, x.run(vm, b, kDelete, nil).State)
			x.nothingLeft(vm)
		})
	}
}

// A Create waits for the helper too after its launch: before its boot (the
// created VMM is kept and booted once, under the boot handle of its launch),
// between the boot and the confirmation of its disk locks, and at its
// wait-running. One VMM is ever started, no handle stays open, and the VM's
// Delete is admitted.
func TestCreateWaitsForTheHelper(t *testing.T) {
	for _, tc := range []struct {
		name  string
		begin func(x *hx)
	}{
		{"before boot", func(x *hx) { x.downAt(ch.StepBoot) }},
		{"before wait-running", func(x *hx) { x.downAt(ch.StepWaitRunning) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := newHx(t)
			// A boot reads the VMM for up to SocketWait before it gives up.
			x.opts.SocketWait = 50 * time.Millisecond
			x.restart()
			vm, b, pl := "vm-a", rid(), payload(t, smallClass)
			tc.begin(x)
			v := x.through(x.admit(vm, b, kCreate, pl), pl)
			require.Equal(t, opstore.StateCompleted, v.State, "reason %s", v.Reason)
			assert.Equal(t, executor.VMState{Exists: true, Running: true}, x.describe(vm))
			spawns, _, _, _ := x.vmm.counts()
			assert.Equal(t, 1, spawns)
			boots, open, released, _ := x.stor.handles()
			assert.Equal(t, 1, boots)
			assert.Zero(t, open)
			assert.Equal(t, 1, released, "the boot was confirmed under the launch's handle")
			require.Equal(t, opstore.StateCompleted, x.run(vm, b, kDelete, nil).State)
			x.nothingLeft(vm)
		})
	}
}

// A Create's boot whose VMM took no lock on the verified disks, and whose
// VMM could not be killed because the helper was down, is never reported
// done, also once the helper is back: the unconfirmed VMM is killed.
func TestCreateBootUnconfirmedDuringAnOutageIsNeverDone(t *testing.T) {
	x := newHx(t)
	x.opts.SocketWait, x.opts.LockWait = 50*time.Millisecond, 20*time.Millisecond
	x.restart()
	vm, b, pl := "vm-a", rid(), payload(t, smallClass)
	down := x.downOnce()
	x.vmm.knobs(func(f *fakeVMM) { f.noLock, f.beforeKill = true, down })
	v := x.through(x.admit(vm, b, kCreate, pl), pl)
	assert.NotEqual(t, opstore.StateCompleted, v.State)
	assert.Nil(t, x.vmm.proc(vm), "the unconfirmed VMM is gone")
	_, open, released, _ := x.stor.handles()
	assert.Zero(t, open)
	assert.Zero(t, released)
}

// A Delete that waited, whose VirtualMachine was released meanwhile, finishes
// by itself after another VM was created on the host: it removes its own VM
// alone, whatever the new VM is called (every object is keyed by VM UID).
func TestDeleteFinishedLateLeavesOtherVMs(t *testing.T) {
	x, n := newNetHx(t)
	oldB, newB := rid(), rid()
	require.Equal(t, opstore.StateCompleted, x.run("vm-a", oldB, kCreate, netPayload(t, oneNetwork)).State)
	x.vmm.setDown(true)
	ref := x.admit("vm-a", oldB, kDelete, nil)
	_, err := x.s.Execute(context.Background(), ref, nil)
	require.ErrorIs(t, err, opstore.ErrAwaitingHost)
	x.vmm.setDown(false)
	require.Equal(t, opstore.StateCompleted, x.run("vm-b", newB, kCreate, netPayload(t, oneNetwork)).State)
	uid := x.vmm.lastSpawn.UnixUID

	v, err := x.s.Execute(context.Background(), ref, nil)
	require.NoError(t, err)
	require.Equal(t, opstore.StateCompleted, v.State, "reason %s", v.Reason)
	assert.Nil(t, x.vmm.proc("vm-a"))
	assert.False(t, x.vmm.hasLeaf("vm-a"))
	assert.False(t, x.stor.has("vm-a"))
	assert.Nil(t, n.tap("vm-a"))

	assert.Equal(t, executor.VMState{Exists: true, Running: true}, x.describe("vm-b"))
	assert.True(t, x.stor.has("vm-b"))
	require.NotNil(t, n.tap("vm-b"))
	assert.True(t, n.tap("vm-b").up)
	assert.Equal(t, uid, n.tap("vm-b").stamp.OwnerUID)
}

// A guest that powers itself off during the outage: the power-off that waited
// finds no VMM and still sets the VM's NIC down.
func TestPowerOffWaitedStopsForwarding(t *testing.T) {
	x, n := newNetHx(t)
	vm, b := "vm-a", rid()
	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kCreate, netPayload(t, oneNetwork)).State)
	x.vmm.setDown(true)
	ref := x.admit(vm, b, kPowerOff, nil)
	_, err := x.s.Execute(context.Background(), ref, nil)
	require.ErrorIs(t, err, opstore.ErrAwaitingHost)
	require.True(t, n.tap(vm).up)
	x.vmm.exit(x.vmm.proc(vm))
	x.vmm.setDown(false)
	v, err := x.s.Execute(context.Background(), ref, nil)
	require.NoError(t, err)
	require.Equal(t, opstore.StateCompleted, v.State, "reason %s", v.Reason)
	assert.False(t, n.tap(vm).up)
}

// A kill accepted by a socket whose helper then dies is lost, and in doubt.
// A helper that does not answer the question before the kill is never sent
// one: the step stays not performed and runs once the helper answers.
func TestKillAsksTheHelperFirst(t *testing.T) {
	x := newHx(t)
	vm, b := "vm-a", rid()
	x.running(vm, b)
	x.vmm.knobs(func(f *fakeVMM) { f.ignoreButton, f.killLost = true, true })
	x.wrap.mu.Lock()
	x.wrap.beforeRun = func(_ executor.Operation, s string) {
		if s == ch.StepKill {
			x.vmm.knobs(func(f *fakeVMM) { f.probeLost = f.killLost })
		}
	}
	x.wrap.mu.Unlock()
	ref := x.admit(vm, b, kDelete, nil)
	_, err := x.s.Execute(context.Background(), ref, nil)
	require.ErrorIs(t, err, opstore.ErrAwaitingHost)
	require.Equal(t, opstore.StateExecuting, x.view(ref).State)
	x.vmm.knobs(func(f *fakeVMM) { f.killLost, f.probeLost = false, false })
	v, err := x.s.Execute(context.Background(), ref, nil)
	require.NoError(t, err)
	require.Equal(t, opstore.StateCompleted, v.State, "reason %s", v.Reason)
	x.nothingLeft(vm)
}

// The agent restarts during the outage, at each point of a Delete where a
// step was begun or is waiting: recovery resumes the Delete, it waits for the
// helper again, and completes. A resumed step that acted before the restart
// is never reported not performed.
func TestDeleteResumedDuringAHelperOutage(t *testing.T) {
	// begin leaves a Delete of a running VM whose guest ignores the power
	// button, crashed at step.
	begin := func(t *testing.T, step string, before bool) (x *hx, ref opstore.OpRef, kills int) {
		x = newHx(t)
		b := rid()
		x.running("vm-a", b)
		_, _, kills, _ = x.vmm.counts()
		x.vmm.knobs(func(f *fakeVMM) { f.ignoreButton = true })
		ctx := x.crashAt(step, before)
		ref = x.admit("vm-a", b, kDelete, nil)
		_, err := x.s.Execute(ctx, ref, nil)
		require.Error(t, err)
		x.vmm.setDown(true)
		x.restart()
		return x, ref, kills
	}
	t.Run("stop, the power button pressed before the restart", func(t *testing.T) {
		x, ref, _ := begin(t, ch.StepStop, false)
		x.vmm.knobs(func(f *fakeVMM) { require.Equal(t, 1, f.buttons) })
		v := x.through(ref, nil)
		require.Equal(t, opstore.StateCompleted, v.State, "reason %s", v.Reason)
		x.nothingLeft("vm-a")
	})
	t.Run("kill done before the restart", func(t *testing.T) {
		x, ref, before := begin(t, ch.StepKill, false)
		v := x.through(ref, nil)
		require.Equal(t, opstore.StateCompleted, v.State, "reason %s", v.Reason)
		x.nothingLeft("vm-a")
		_, _, kills, _ := x.vmm.counts()
		assert.Equal(t, 1, kills-before)
	})
	t.Run("kill waiting", func(t *testing.T) {
		x := newHx(t)
		vm, b := "vm-a", rid()
		x.running(vm, b)
		_, _, before, _ := x.vmm.counts()
		x.vmm.knobs(func(f *fakeVMM) { f.ignoreButton = true })
		x.downAt(ch.StepKill)
		ref := x.admit(vm, b, kDelete, nil)
		_, err := x.s.Execute(context.Background(), ref, nil)
		require.ErrorIs(t, err, opstore.ErrAwaitingHost)
		x.restart()
		v := x.through(ref, nil)
		require.Equal(t, opstore.StateCompleted, v.State, "reason %s", v.Reason)
		x.nothingLeft(vm)
		_, _, kills, _ := x.vmm.counts()
		assert.Equal(t, 1, kills-before)
	})
	t.Run("kill begun and in doubt is never run again", func(t *testing.T) {
		x, ref, before := begin(t, ch.StepKill, true)
		v := x.through(ref, nil)
		assert.NotEqual(t, opstore.StateCompleted, v.State, "the VMM lives: the goal is not reached")
		assert.NotEqual(t, opstore.ReasonNotPerformed, v.Reason)
		_, _, kills, _ := x.vmm.counts()
		assert.Zero(t, kills-before)
	})
}
