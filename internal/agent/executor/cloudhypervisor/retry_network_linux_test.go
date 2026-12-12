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
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	ch "github.com/projectbeskar/virtrigaud/internal/agent/executor/cloudhypervisor"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
)

// netCalls returns the network backend calls so far.
func (n *fakeNetwork) netCalls() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]string(nil), n.calls...)
}

// tapCount is the number of TAPs the fake network holds.
func (n *fakeNetwork) tapCount() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.taps)
}

// lastUp is the last forwarding change asked of the backend ("" for none).
func lastUp(calls []string) string {
	for i := len(calls) - 1; i >= 0; i-- {
		if strings.HasPrefix(calls[i], "up=") {
			return calls[i]
		}
	}
	return ""
}

// count is how often c occurs in calls.
func count(calls []string, c string) int {
	k := 0
	for _, s := range calls {
		if s == c {
			k++
		}
	}
	return k
}

// assertOwnQueue checks that the live VMM of vm holds exactly one NIC with
// one queue descriptor, open and the backend's endpoint.
func (x *hx) assertOwnQueue(vm string) {
	t := x.t
	t.Helper()
	p := x.vmm.proc(vm)
	require.NotNil(t, p)
	p.mu.Lock()
	defer p.mu.Unlock()
	require.Len(t, p.nets, 1, "the VMM that runs holds the one NIC")
	require.Len(t, p.nets[0].fds, 1)
	var got, want unix.Stat_t
	require.NoError(t, unix.Fstat(int(p.nets[0].fds[0].Fd()), &got), "its queue descriptor is open")
	require.NoError(t, unix.Stat(os.DevNull, &want))
	assert.Equal(t, want.Rdev, got.Rdev, "the queue is the backend's endpoint")
	assert.Equal(t, ch.StateRunning, p.state)
}

// A helper lost during the SPAWN of a Create with a NIC (before and after
// the VMM started): the launch spawns again; the Create ends Running with
// exactly one TAP (prepared once, reused, never made twice) and one VMM,
// which holds the one queue opened for it. The VMMs of the lost spawns were
// killed before vm.create, so no queue was ever opened for them; the TAP
// was set down by each discard and up again before vm.boot.
func TestSpawnLostWithNICIsRetried(t *testing.T) {
	for _, afterStart := range []bool{false, true} {
		t.Run(map[bool]string{false: "lost before the VMM started", true: "lost after the VMM started"}[afterStart], func(t *testing.T) {
			x, n := newNetHx(t)
			x.vmm.knobs(func(f *fakeVMM) { f.lostSpawns, f.lostAfterStart = 2, afterStart })
			vm, b := "vm-a", rid()
			v := x.run(vm, b, kCreate, netPayload(t, oneNetwork))
			require.Equal(t, opstore.StateCompleted, v.State, "reason %s", v.Reason)
			_, attempts, _, _ := x.vmm.counts()
			assert.Equal(t, 3, attempts)
			assert.Equal(t, 1, n.tapCount(), "exactly one TAP")
			tap := n.tap(vm)
			require.NotNil(t, tap)
			assert.True(t, tap.up, "forwarding again before the boot")
			assert.Equal(t, 1, tap.opened, "one queue, opened for the VMM that runs")
			calls := n.netCalls()
			assert.Equal(t, 1, count(calls, "prepare"))
			assert.Zero(t, count(calls, "release"), "nothing released between retries")
			assert.Equal(t, "up=true", lastUp(calls))
			x.assertOwnQueue(vm)

			require.Equal(t, opstore.StateCompleted, x.run(vm, b, kDelete, nil).State)
			assert.Zero(t, n.tapCount())
			x.nothingLeft(vm)
		})
	}
}

// A power on of a stopped VM with a NIC whose SPAWN is lost after the VMM
// started: the prepared TAP is reused (found, never made again), the killed
// VMM's discard set it down, the new VMM gets a new queue (vm.add-net,
// checked against vm.info) and the TAP is up again before vm.boot.
func TestSpawnLostWithNICOnPowerOn(t *testing.T) {
	x, n := newNetHx(t)
	vm, b := "vm-a", rid()
	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kCreate, netPayload(t, oneNetwork)).State)
	first := x.vmm.proc(vm)
	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kPowerOff, nil).State)
	assert.False(t, n.tap(vm).up)
	first.mu.Lock()
	require.Len(t, first.nets, 1)
	_, ferr := first.nets[0].fds[0].Stat()
	first.mu.Unlock()
	assert.Error(t, ferr, "the stopped VMM's queue is closed")

	x.vmm.knobs(func(f *fakeVMM) { f.lostSpawns, f.lostAfterStart = 1, true })
	before := n.netCalls()
	v := x.run(vm, b, kPowerOn, nil)
	require.Equal(t, opstore.StateCompleted, v.State, "reason %s", v.Reason)
	calls := n.netCalls()[len(before):]
	assert.Equal(t, 1, count(calls, "prepare"), "the TAP is found, once, for the VMM that runs")
	assert.Equal(t, 1, count(calls, "up=false"), "the lost spawn's discard set it down")
	assert.Equal(t, "up=true", lastUp(calls))
	assert.Equal(t, 1, n.tapCount())
	assert.Equal(t, 2, n.tap(vm).opened, "one queue per VMM that ran")
	x.assertOwnQueue(vm)
}

// Retries exhausted for a Create with a NIC: the launch is not performed
// and leaves no TAP (none was made, and the launch's release finds none).
func TestSpawnRetriesExhaustedWithNIC(t *testing.T) {
	x, n := newNetHx(t)
	x.vmm.knobs(func(f *fakeVMM) { f.lostSpawns = 100 })
	vm, b := "vm-a", rid()
	v := x.run(vm, b, kCreate, netPayload(t, oneNetwork))
	require.Equal(t, opstore.StateFailedDirty, v.State)
	require.Equal(t, opstore.ReasonNotPerformed, v.Reason)
	assert.Zero(t, n.tapCount())
	x.vmm.knobs(func(f *fakeVMM) { f.lostSpawns = 0 })
	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kDelete, nil).State)
	x.nothingLeft(vm)
}

// A Create with a NIC refused at the VM leaf cap: the refusal is at the
// prepare step, before the launch records any NIC intent, so the backend is
// never asked anything, no TAP exists and the failure is clean.
func TestLeafCapWithNICIsClean(t *testing.T) {
	x, n := newNetHx(t)
	x.vmm.knobs(func(f *fakeVMM) { f.leafCap = 1 })
	a, ba := "vm-a", rid()
	require.Equal(t, opstore.StateCompleted, x.run(a, ba, kCreate, netPayload(t, oneNetwork)).State)
	before := len(n.netCalls())

	vm, b := "vm-b", rid()
	v := x.run(vm, b, kCreate, netPayload(t, oneNetwork))
	require.Equal(t, opstore.StateFailedClean, v.State, "reason %s", v.Reason)
	assert.Equal(t, opstore.ReasonHostCapacity, v.Reason)
	assert.Len(t, n.netCalls(), before, "the backend was asked nothing")
	assert.Nil(t, n.tap(vm))
	assert.Equal(t, 1, n.tapCount(), "only vm-a's TAP")
	assert.False(t, x.vmm.hasLeaf(vm))

	require.Equal(t, opstore.StateCompleted, x.run(a, ba, kDelete, nil).State)
	v = x.run(vm, b, kCreate, netPayload(t, oneNetwork))
	require.Equal(t, opstore.StateCompleted, v.State, "reason %s", v.Reason)
	assert.Equal(t, 1, n.tapCount())
	x.assertOwnQueue(vm)
}
