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
	"github.com/projectbeskar/virtrigaud/internal/agent/netlife"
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

// crashedLaunch runs a Create of vm whose agent stops right after its
// launch step ran (knobs set before it, undone by after), so the launch is
// left to recovery.
func (x *hx) crashedLaunch(vm string, b, pl []byte, knobs, after func(f *fakeVMM)) opstore.OpRef {
	x.t.Helper()
	if knobs != nil {
		x.vmm.knobs(knobs)
	}
	ctx := x.crashAt(ch.StepLaunch, false)
	ref := x.admit(vm, b, kCreate, pl)
	_, _ = x.s.Execute(ctx, ref, pl)
	if after != nil {
		x.vmm.knobs(after)
	}
	return ref
}

// keepNetwork attaches n to every executor a restart makes, before its
// recovery (the agent attaches its network at start).
func (x *hx) keepNetwork(n *fakeNetwork) {
	x.onNewExec = func(e *ch.Executor) {
		require.NoError(x.t, e.AttachNetwork(n, "dev", netlife.Segment{}))
		e.SetPhysnetState(devPhysnet)
	}
}

// rewriteRecord edits vm's record on disk (a record of another agent
// version, or one a crash left at a given point).
func (x *hx) rewriteRecord(vm string, edit func(m map[string]any)) {
	x.t.Helper()
	p := filepath.Join(x.opts.StateDir, "vms", vm+".json")
	b, err := os.ReadFile(p)
	require.NoError(x.t, err)
	m := map[string]any{}
	require.NoError(x.t, json.Unmarshal(b, &m))
	edit(m)
	b, err = json.Marshal(m)
	require.NoError(x.t, err)
	require.NoError(x.t, os.WriteFile(p, b, 0o600))
}

// The agent stops after a launch and the host reboots (the VMM is gone):
// the recovery's inspection counts the launch done (its record says which
// NICs the VM asks for, all recorded), and the boot spawns a new VMM with
// every NIC. Likewise when the agent stopped between the spawn and
// vm.create, or in the middle of the NICs' vm.add-net (a VMM is found and
// no boot handle is kept: the boot kills it and spawns a new one).
func TestLaunchInDoubtRecoveredCompletesWithNICs(t *testing.T) {
	for name, tc := range map[string]struct {
		knobs, after func(f *fakeVMM)
		vmmGone      bool
	}{
		"host reboot":              {vmmGone: true},
		"before vm.create":         {knobs: func(f *fakeVMM) { f.failCreate, f.killNoop = true, true }, after: func(f *fakeVMM) { f.failCreate, f.killNoop = false, false }},
		"in the middle of add-net": {knobs: func(f *fakeVMM) { f.addNetFail, f.killNoop = true, true }, after: func(f *fakeVMM) { f.addNetFail, f.killNoop = false, false }},
	} {
		t.Run(name, func(t *testing.T) {
			x, n := newNetHx(t)
			x.keepNetwork(n)
			vm, b := "vm-a", rid()
			ref := x.crashedLaunch(vm, b, netPayload(t, oneNetwork), tc.knobs, tc.after)
			p := x.vmm.proc(vm)
			require.NotNil(t, p, "a VMM of the launch is there")
			if tc.vmmGone {
				x.vmm.exit(p)
			}
			x.restart()
			v := x.view(ref)
			require.Equal(t, opstore.StateCompleted, v.State, "reason %s", v.Reason)
			require.NotNil(t, x.vmm.proc(vm))
			assert.Len(t, x.vmm.proc(vm).nets, 1, "the VM runs with its NIC")
			assert.True(t, n.tap(vm).up)
		})
	}
}

// A launch in doubt whose record holds fewer NICs than its launch recorded
// (the launch's release of its NIC finished, and the agent stopped before
// the step's failure was recorded) is never counted done.
func TestLaunchInspectionRequestedNICsMissing(t *testing.T) {
	x, n := newNetHx(t)
	x.keepNetwork(n)
	n.set(func(n *fakeNetwork) { n.prepareErr = errors.New("net helper: connection refused") })
	vm, b := "vm-a", rid()
	ref := x.crashedLaunch(vm, b, netPayload(t, oneNetwork), nil, nil)
	require.Empty(t, x.record(vm).NICs, "the release finished")
	n.set(func(n *fakeNetwork) { n.prepareErr = nil })
	x.restart()
	v := x.view(ref)
	require.Equal(t, opstore.StateOutcomeUnknown, v.State, "reason %s", v.Reason)
	assert.Nil(t, x.vmm.proc(vm), "nothing was booted")
}

// A launch in doubt whose record does not say which NICs the VM asks for
// (written before it did) and that is read without the Create's request is
// counted done only with its VMM found: after a host reboot the Create is
// held OutcomeUnknown.
func TestLaunchInspectionLegacyRecordNeedsTheVMM(t *testing.T) {
	x, n := newNetHx(t)
	x.keepNetwork(n)
	vm, b := "vm-a", rid()
	ref := x.crashedLaunch(vm, b, netPayload(t, oneNetwork), nil, nil)
	x.vmm.exit(x.vmm.proc(vm))
	x.rewriteRecord(vm, func(m map[string]any) { delete(m, "requestedNICs") })
	x.restart()
	v := x.view(ref)
	require.Equal(t, opstore.StateOutcomeUnknown, v.State, "reason %s", v.Reason)
	assert.Nil(t, x.vmm.proc(vm), "nothing was booted")
}

// A Create's boot that would spawn a new VMM asks the net helper again
// whether it enforces the NIC's anti-spoofing mode: after a helper restart
// that stopped filtering, the boot is not performed and no VMM is spawned.
func TestBootRespawnChecksFiltering(t *testing.T) {
	x, n := newNetHx(t)
	x.exec.SetPhysnetState(capsPhysnet(allAntiSpoofCaps...))
	vm, b := "vm-a", rid()
	pl := authPayload(t, `[{"Name":"eth0"}]`, modeAuth(macOnlyMode))
	ref := x.crashedLaunch(vm, b, pl, nil, nil)
	x.vmm.exit(x.vmm.proc(vm))
	n.set(func(n *fakeNetwork) { n.notFiltering = true })
	// The agent restarts: the kept boot handle (memory only) is gone, so the
	// launch inspection finds the VMM absent with none held.
	x.keepNetwork(n)
	spawns, _, _, _ := x.vmm.counts()
	x.restart()
	v, _ := x.s.Execute(context.Background(), ref, pl)
	require.Equal(t, opstore.StateFailedDirty, v.State)
	assert.Equal(t, opstore.ReasonNotPerformed, v.Reason)
	after, _, _, _ := x.vmm.counts()
	assert.Equal(t, spawns, after, "no VMM was spawned")
	assert.Nil(t, x.vmm.proc(vm))
}

// A Create's boot whose kept VMM no longer holds its NIC discards it: the
// boot is not performed and nothing runs.
func TestBootHeldVMMWithoutNICDiscarded(t *testing.T) {
	x, _ := newNetHx(t)
	x.wrap.mu.Lock()
	x.wrap.beforeRun = func(op executor.Operation, step string) {
		if step != ch.StepBoot {
			return
		}
		if p := x.vmm.proc(op.VMUID); p != nil {
			// The VMM's configuration no longer shows the NIC.
			p.mu.Lock()
			var cfg map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(p.cfg, &cfg))
			delete(cfg, "net")
			p.cfg, _ = json.Marshal(cfg)
			p.nets = nil
			p.mu.Unlock()
		}
	}
	x.wrap.mu.Unlock()
	vm := "vm-a"
	v := x.run(vm, rid(), kCreate, netPayload(t, oneNetwork))
	require.Equal(t, opstore.StateFailedDirty, v.State)
	assert.Equal(t, opstore.ReasonNotPerformed, v.Reason)
	assert.Nil(t, x.vmm.proc(vm), "the VMM is discarded, never booted")
}

// A discard whose record cannot be cleared of the killed VMM leaves the
// launch in doubt (never not performed): it goes to inspection, which
// counts it done once the record is writable again, and the Create
// completes.
func TestDiscardClearFailureInDoubt(t *testing.T) {
	x := newHx(t)
	vms := filepath.Join(x.opts.StateDir, "vms")
	var once sync.Once
	x.vmm.knobs(func(f *fakeVMM) {
		f.failCreate = true
		f.afterKill = func() {
			once.Do(func() {
				require.NoError(t, os.Chmod(vms, 0o500))
				x.vmm.knobs(func(f *fakeVMM) { f.failCreate = false })
			})
		}
	})
	var inspected []string
	x.wrap.mu.Lock()
	x.wrap.beforeInspect = func(step string) {
		inspected = append(inspected, step)
		require.NoError(t, os.Chmod(vms, 0o700))
	}
	x.wrap.mu.Unlock()
	v := x.run("vm-a", rid(), kCreate, payload(t, smallClass))
	require.Equal(t, opstore.StateCompleted, v.State, "reason %s", v.Reason)
	assert.Equal(t, []string{ch.StepLaunch}, inspected, "the launch was in doubt")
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
