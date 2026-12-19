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
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/projectbeskar/virtrigaud/internal/agent/executor"
	ch "github.com/projectbeskar/virtrigaud/internal/agent/executor/cloudhypervisor"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/binding"
)

// The vmm helper restarts during a Create's SPAWN (its connection is lost
// before any VMM starts, or after the VMM started and before its answer):
// the launch kills the leaf, sees it empty, waits until the helper answers
// again and spawns again under the same intent. The Create completes with
// one running VMM; every spawn before it is gone and every earlier boot
// handle was dropped.
func TestSpawnLostToHelperIsRetried(t *testing.T) {
	for _, tc := range []struct {
		name       string
		afterStart bool
	}{
		{"lost before the VMM started", false},
		{"lost after the VMM started", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := newHx(t)
			x.vmm.knobs(func(f *fakeVMM) { f.lostSpawns, f.lostAfterStart, f.probeFails = 2, tc.afterStart, 1 })
			vm, b := "vm-a", rid()
			v := x.run(vm, b, kCreate, payload(t, smallClass))
			require.Equal(t, opstore.StateCompleted, v.State, "reason %s", v.Reason)
			assert.Equal(t, executor.VMState{Exists: true, Running: true}, x.describe(vm))
			spawns, attempts, kills, populated := x.vmm.counts()
			assert.Equal(t, 3, attempts, "two lost spawns, then the one that ran")
			assert.Zero(t, populated, "no spawn met a live VMM")
			assert.GreaterOrEqual(t, kills, 2, "each lost spawn's leaf was killed")
			if tc.afterStart {
				assert.Equal(t, 3, spawns, "two VMMs started and were killed before vm.create")
			} else {
				assert.Equal(t, 1, spawns)
			}
			x.vmm.knobs(func(f *fakeVMM) { assert.GreaterOrEqual(t, f.probes, 3, "the helper was probed before each retry") })
			boots, open, released, aborted := x.stor.handles()
			assert.Equal(t, 3, boots, "each spawn on a fresh verification")
			assert.Zero(t, open)
			assert.Equal(t, 1, released)
			assert.Equal(t, 2, aborted)
			p := x.vmm.proc(vm)
			require.NotNil(t, p)
			p.mu.Lock()
			assert.Equal(t, "Running", p.state)
			p.mu.Unlock()

			require.Equal(t, opstore.StateCompleted, x.run(vm, b, kDelete, nil).State)
			x.nothingLeft(vm)
		})
	}
}

// A spawn lost to the helper whose VMM may have run (the kill does not
// empty the leaf: the VMM is still found) is never spawned again: the
// launch is in doubt, the boot handle is kept and the helper is not even
// probed.
func TestSpawnLostNotConfirmedIsNotRetried(t *testing.T) {
	x := newHx(t)
	x.vmm.knobs(func(f *fakeVMM) { f.lostSpawns, f.lostAfterStart, f.killNoop = 1, true, true })
	vm, b := "vm-a", rid()
	v := x.run(vm, b, kCreate, payload(t, smallClass))
	assert.NotEqual(t, opstore.StateCompleted, v.State)
	assert.NotEqual(t, opstore.ReasonNotPerformed, v.Reason, "in doubt, never a definite failure")
	_, attempts, _, _ := x.vmm.counts()
	assert.Equal(t, 1, attempts, "no second spawn")
	x.vmm.knobs(func(f *fakeVMM) { assert.Zero(t, f.probes) })
	boots, open, _, aborted := x.stor.handles()
	assert.Equal(t, 1, boots, "the binding is not verified again")
	assert.Equal(t, 1, open, "the binding stays locked")
	assert.Zero(t, aborted)
}

// A spawn failure that is not a lost helper (the helper answered) is never
// spawned again: the launch is not performed, as before.
func TestSpawnFailureNotLostIsNotRetried(t *testing.T) {
	x := newHx(t)
	x.vmm.knobs(func(f *fakeVMM) { f.failSpawn = true })
	v := x.run("vm-a", rid(), kCreate, payload(t, smallClass))
	require.Equal(t, opstore.StateFailedDirty, v.State)
	assert.Equal(t, opstore.ReasonNotPerformed, v.Reason)
	_, attempts, _, _ := x.vmm.counts()
	assert.Equal(t, 1, attempts)
	x.vmm.knobs(func(f *fakeVMM) { assert.Zero(t, f.probes) })
}

// When every retry is lost too, the launch ends not performed after
// SpawnRetries more spawns: the step does not hold the VM, and its Delete
// removes everything.
func TestSpawnRetriesExhausted(t *testing.T) {
	x := newHx(t)
	x.vmm.knobs(func(f *fakeVMM) { f.lostSpawns = 100 })
	vm, b := "vm-a", rid()
	v := x.run(vm, b, kCreate, payload(t, smallClass))
	require.Equal(t, opstore.StateFailedDirty, v.State)
	require.Equal(t, opstore.ReasonNotPerformed, v.Reason)
	_, attempts, _, _ := x.vmm.counts()
	assert.Equal(t, 1+ch.DefaultSpawnRetries, attempts)
	_, open, _, aborted := x.stor.handles()
	assert.Zero(t, open)
	assert.Equal(t, 1+ch.DefaultSpawnRetries, aborted)

	x.vmm.knobs(func(f *fakeVMM) { f.lostSpawns = 0 })
	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kDelete, nil).State)
	x.nothingLeft(vm)
}

// A helper that does not answer again within the spawn retry wait: the
// launch spawns no more and ends not performed, within the bound.
func TestSpawnRetryWaitBounded(t *testing.T) {
	x := newHx(t)
	x.opts.SpawnRetryWait = 300 * time.Millisecond
	x.restart()
	x.vmm.knobs(func(f *fakeVMM) { f.lostSpawns, f.probeFails = 100, 1000 })
	start := time.Now()
	v := x.run("vm-a", rid(), kCreate, payload(t, smallClass))
	assert.Less(t, time.Since(start), 5*time.Second)
	require.Equal(t, opstore.StateFailedDirty, v.State)
	require.Equal(t, opstore.ReasonNotPerformed, v.Reason)
	_, attempts, _, _ := x.vmm.counts()
	assert.Equal(t, 1, attempts, "no spawn while the helper does not answer")
	x.vmm.knobs(func(f *fakeVMM) { assert.Positive(t, f.probes) })
}

// The host's VM leaf cap: a Create beyond it is refused at its prepare step,
// before the once-only launch's intent, as a clean failure with the
// capacity reason; nothing of it is left on the host (no leaf, no binding,
// no uid claim) and no spawn was tried. Once a VM is deleted, a new attempt
// of the same Create completes.
func TestLeafCapIsACleanRetryableFailure(t *testing.T) {
	x := newHx(t)
	x.vmm.knobs(func(f *fakeVMM) { f.leafCap = 1 })
	a, ba := "vm-a", rid()
	require.Equal(t, opstore.StateCompleted, x.run(a, ba, kCreate, payload(t, smallClass)).State)
	_, before, _, _ := x.vmm.counts()

	b, bb := "vm-b", rid()
	v := x.run(b, bb, kCreate, payload(t, smallClass))
	require.Equal(t, opstore.StateFailedClean, v.State, "reason %s", v.Reason)
	assert.Equal(t, opstore.ReasonHostCapacity, v.Reason)
	assert.False(t, v.Irrev, "no once step began")
	_, after, _, _ := x.vmm.counts()
	assert.Equal(t, before, after, "no spawn was tried")
	assert.False(t, x.vmm.hasLeaf(b))
	assert.False(t, x.stor.has(b), "the binding was not prepared")
	assert.Equal(t, executor.VMState{}, x.describe(b))
	entries, err := os.ReadDir(filepath.Join(x.opts.StateDir, "uids"))
	require.NoError(t, err)
	assert.Len(t, entries, 1, "only vm-a's uid claim")

	require.Equal(t, opstore.StateCompleted, x.run(a, ba, kDelete, nil).State)
	x.nothingLeft(a)
	v = x.run(b, bb, kCreate, payload(t, smallClass))
	require.Equal(t, opstore.StateCompleted, v.State, "reason %s", v.Reason)
	assert.Equal(t, executor.VMState{Exists: true, Running: true}, x.describe(b))
	require.Equal(t, opstore.StateCompleted, x.run(b, bb, kDelete, nil).State)
	x.nothingLeft(b)
}

// A prepare step run again (recovery after a host reboot) whose earlier run
// claimed the VM's uid and prepared its binding, and that the leaf cap now
// refuses, is not performed but never with the capacity reason: the claim
// and the binding are kept on the host, so the manager must not place the
// VM elsewhere.
func TestLeafCapWithEarlierClaimIsNotCapacity(t *testing.T) {
	x := newHx(t)
	x.vmm.knobs(func(f *fakeVMM) { f.leafCap = 2 })
	require.Equal(t, opstore.StateCompleted, x.run("vm-a", rid(), kCreate, payload(t, smallClass)).State)
	vm := "vm-b"
	op := executor.Operation{OpID: rid(), VMUID: vm, BindingID: rid(), Kind: kCreate, Attempt: 1, Payload: payload(t, smallClass)}
	prepare := executor.Step{Name: ch.StepPrepareStorage}
	require.NoError(t, x.exec.Run(context.Background(), op, prepare))
	require.True(t, x.stor.has(vm), "the binding is prepared")

	// The host reboots: the leaf is gone, and another VM took the last one.
	x.vmm.knobs(func(f *fakeVMM) {
		delete(f.leaves, vm)
		f.leafCap = 1
	})
	err := x.exec.Run(context.Background(), op, prepare)
	require.ErrorIs(t, err, executor.ErrNotPerformed)
	assert.NotErrorIs(t, err, executor.ErrNoCapacity, "the earlier claim is kept: not a capacity refusal")
	assert.True(t, x.stor.has(vm), "the binding is kept")
	entries, rerr := os.ReadDir(filepath.Join(x.opts.StateDir, "uids"))
	require.NoError(t, rerr)
	assert.Len(t, entries, 2, "vm-b's earlier claim is kept")
}

// The leaf is created at the prepare step, before the launch: a launch
// re-limits it (one EnsureLeaf each), so a VM that holds its leaf is never
// refused by the cap at its launch.
func TestPrepareCreatesTheLeaf(t *testing.T) {
	x := newHx(t)
	x.stor.mu.Lock()
	x.stor.notPerformed = true
	x.stor.mu.Unlock()
	// The binding is not prepared: the leaf made for the claim is removed
	// with the claim.
	v := x.run("vm-a", rid(), kCreate, payload(t, smallClass))
	require.Equal(t, opstore.StateFailedClean, v.State)
	x.vmm.knobs(func(f *fakeVMM) { assert.Equal(t, 1, f.leafCalls, "the prepare step created the leaf") })
	assert.Equal(t, 1, x.vmm.removeCount(), "and removed it")
	x.nothingLeft("vm-a")
}

// A leaf removal that fails after a prepare that was not performed keeps
// the uid claim and reports the step in doubt, never not performed (a clean
// failure would forget a placement whose leaf is left).
func TestPrepareLeafRemovalFailureInDoubt(t *testing.T) {
	x := newHx(t)
	x.stor.mu.Lock()
	x.stor.notPerformed = true
	x.stor.mu.Unlock()
	x.vmm.knobs(func(f *fakeVMM) { f.removeErr = assertErr("fake: REMOVE_LEAF refused") })
	vm := "vm-a"
	op := executor.Operation{OpID: rid(), VMUID: vm, BindingID: rid(), Kind: kCreate, Attempt: 1, Payload: payload(t, smallClass)}
	err := x.exec.Run(context.Background(), op, executor.Step{Name: ch.StepPrepareStorage})
	require.Error(t, err)
	assert.NotErrorIs(t, err, executor.ErrNotPerformed)
	assert.True(t, x.vmm.hasLeaf(vm))
	entries, err := os.ReadDir(filepath.Join(x.opts.StateDir, "uids"))
	require.NoError(t, err)
	assert.Len(t, entries, 1, "the claim stays with its leaf")
}

// A pool without the space the binding needs is a host with no room for the
// VM now: the prepare step's refusal for space (INSUFFICIENT_SPACE, from the
// binding's check or from the image cache) fails the Create clean with the
// capacity reason, so the manager places the VM on another host after its
// backoff; any other definite refusal stays a plain not-performed. Nothing
// of the VM is left on the host.
func TestInsufficientSpaceIsACapacityRefusal(t *testing.T) {
	for _, tc := range []struct {
		name   string
		reason string
		want   string
	}{
		{"binding check", binding.ReasonInsufficientSpace, opstore.ReasonHostCapacity},
		{"image cache", binding.ReasonInsufficientSpace + "{sub}", opstore.ReasonHostCapacity},
		{"other refusal", binding.ReasonStagingFailed, opstore.ReasonNotPerformed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := newHx(t)
			x.stor.mu.Lock()
			x.stor.prepareErr = &binding.Error{Reason: tc.reason, Definite: true}
			x.stor.mu.Unlock()
			v := x.run("vm-a", rid(), kCreate, payload(t, smallClass))
			require.Equal(t, opstore.StateFailedClean, v.State, "reason %s", v.Reason)
			assert.Equal(t, tc.want, v.Reason)
			assert.False(t, v.Irrev, "no once step began")
			x.nothingLeft("vm-a")
		})
	}
}

// An in-doubt storage error that carries the INSUFFICIENT_SPACE reason is not
// a refusal: the effect may exist, so it is never relabelled not performed
// with the capacity reason.
func TestInsufficientSpaceInDoubtStaysInDoubt(t *testing.T) {
	x := newHx(t)
	x.stor.mu.Lock()
	x.stor.prepareErr = &binding.Error{Reason: binding.ReasonInsufficientSpace}
	x.stor.mu.Unlock()
	op := executor.Operation{OpID: rid(), VMUID: "vm-a", BindingID: rid(), Kind: kCreate, Attempt: 1, Payload: payload(t, smallClass)}
	err := x.exec.Run(context.Background(), op, executor.Step{Name: ch.StepPrepareStorage})
	require.Error(t, err)
	assert.NotErrorIs(t, err, executor.ErrNotPerformed)
	assert.NotErrorIs(t, err, executor.ErrNoCapacity)
	assert.False(t, binding.IsSpaceRefusal(err))
}

type assertErr string

func (e assertErr) Error() string { return string(e) }
