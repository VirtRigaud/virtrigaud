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
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/projectbeskar/virtrigaud/internal/agent/executor"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
)

// stalePair is nested run 7's pattern on one host: vm-a runs; vm-b's Create
// runs while vm-a is operated on (its PowerOff), and vm-a's read of its own
// VMM walks the processes while vm-b's launcher is in vm-b's leaf, still as
// uid 0. That walk is shared for walkEvery, so vm-b's boot reads its VMM as
// running as uid 0: unknown.
func stalePair(t *testing.T, walkEvery time.Duration) (x *hx, a, b []byte) {
	t.Helper()
	x = newHx(t)
	a, b = rid(), rid()
	require.Equal(t, opstore.StateCompleted, x.run("vm-a", a, kCreate, payload(t, smallClass)).State)
	x.vmm.knobs(func(f *fakeVMM) {
		f.walkEvery = walkEvery
		f.duringSpawn = func(vm string) {
			if vm != "vm-b" {
				return
			}
			_, err := x.exec.Describe(context.Background(), "vm-a")
			assert.NoError(t, err, "vm-a's own read is not affected")
		}
	})
	return x, a, b
}

// runPair runs vm-b's Create and vm-a's PowerOff concurrently, as the
// crash matrix's parallel loop does.
func runPair(t *testing.T, x *hx, a, b []byte) (create, off opstore.OpView) {
	t.Helper()
	cref := x.admit("vm-b", b, kCreate, payload(t, smallClass))
	oref := x.admit("vm-a", a, kPowerOff, nil)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		create, _ = x.s.Execute(context.Background(), cref, payload(t, smallClass))
	}()
	go func() {
		defer wg.Done()
		off, _ = x.s.Execute(context.Background(), oref, nil)
	}()
	wg.Wait()
	return create, off
}

// A read that is unknown for a moment at the boot (the shared walk made
// during the VMM's start) is read again: the Create completes, with one
// VMM, and the other VM's PowerOff is unaffected.
func TestBootReadsAgainAfterStaleScan(t *testing.T) {
	x, a, b := stalePair(t, 50*time.Millisecond)
	create, off := runPair(t, x, a, b)
	require.Equal(t, opstore.StateCompleted, create.State, "reason %s", create.Reason)
	require.Equal(t, opstore.StateCompleted, off.State, "reason %s", off.Reason)
	assert.Equal(t, executor.VMState{Exists: true, Running: true}, x.describe("vm-b"))
	_, open, released, aborted := x.stor.handles()
	assert.Zero(t, open, "no boot handle is left")
	assert.Equal(t, 2, released)
	assert.Zero(t, aborted)

	require.Equal(t, opstore.StateCompleted, x.run("vm-b", b, kDelete, nil).State)
	require.Equal(t, opstore.StateCompleted, x.run("vm-a", a, kDelete, nil).State)
	x.nothingLeft("vm-b")
	x.nothingLeft("vm-a")
}

// A read that stays unknown (the walk stays shared) never leaves the Create
// OutcomeUnknown with a VMM in Created and its binding locked, as in nested
// run 7: no vm.boot is sent, the VMM is killed, its boot handle dropped, and
// the Create fails not_performed (which does not hold the VM). Its Delete
// then removes everything.
func TestBootUnreadVMMIsDiscarded(t *testing.T) {
	x, a, b := stalePair(t, time.Hour)
	create, off := runPair(t, x, a, b)
	require.Equal(t, opstore.StateFailedDirty, create.State, "reason %s", create.Reason)
	assert.Equal(t, opstore.ReasonNotPerformed, create.Reason)
	require.Equal(t, opstore.StateCompleted, off.State, "reason %s", off.Reason)
	assert.False(t, x.vmm.present("vm-b"), "the unread VMM was killed")
	_, open, _, aborted := x.stor.handles()
	assert.Zero(t, open, "the binding is not left locked")
	assert.Equal(t, 1, aborted)

	require.Equal(t, opstore.StateCompleted, x.run("vm-b", b, kDelete, nil).State)
	require.Equal(t, opstore.StateCompleted, x.run("vm-a", a, kDelete, nil).State)
	x.nothingLeft("vm-b")
	x.nothingLeft("vm-a")
}
