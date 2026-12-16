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
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/projectbeskar/virtrigaud/internal/agent/executor"
	ch "github.com/projectbeskar/virtrigaud/internal/agent/executor/cloudhypervisor"
	"github.com/projectbeskar/virtrigaud/internal/agent/netlife"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// assertCleanRefusal checks that a Create was refused before anything of it
// was made on the host: it failed clean, not performed, and left no VMM,
// leaf, binding, runtime directory, record, uid claim or TAP.
func assertCleanRefusal(t *testing.T, x *hx, n *fakeNetwork, vm string, v opstore.OpView) {
	t.Helper()
	assert.Equal(t, opstore.StateFailedClean, v.State, "a refusal before any once-only step is a clean failure")
	assert.Equal(t, opstore.ReasonNotPerformed, v.Reason)
	x.nothingLeft(vm)
	assert.Nil(t, n.tap(vm), "no TAP was made")
	spawns, attempts, _, _ := x.vmm.counts()
	assert.Zero(t, spawns, "no VMM was spawned")
	assert.Zero(t, attempts, "no spawn was attempted")
}

// A Create whose NIC's anti-spoofing mode the physical network does not
// enforce now (its live capabilities) is refused at its prepare-storage
// step, before its uid is claimed: it fails clean and leaves nothing on the
// host, so the manager's backoff retries it.
func TestNetworkAntiSpoofRefusedBeforePrepare(t *testing.T) {
	for name, tc := range map[string]struct {
		auth *providerv1.NetworkAuthorization
		caps []string
	}{
		"MACOnly without capabilities": {modeAuth(macOnlyMode), nil},
		"strict without capabilities":  {modeAuth(strictMode, addr4(192, 0, 2, 10, 24)), nil},
		"strict with MAC only":         {modeAuth(strictMode, addr4(192, 0, 2, 10, 24)), []string{"antispoof-mac"}},
	} {
		t.Run(name, func(t *testing.T) {
			x, n := newNetHx(t)
			x.exec.SetPhysnetState(capsPhysnet(tc.caps...))
			vm := "vm-a"
			v := x.run(vm, rid(), kCreate, authPayload(t, `[{"Name":"eth0"}]`, tc.auth))
			assertCleanRefusal(t, x, n, vm, v)
		})
	}
}

// The network report's capabilities can be up to a report period old: a
// net helper that stopped filtering since its last answer still shows them.
// The Create's admission asks the helper itself, at that moment, and
// refuses before the prepare step claims anything. (Without the question
// the Create reached its launch, spawned the VMM, and was refused only by
// the TAP's own refusal, failing dirty.)
func TestNetworkAntiSpoofHelperAskedAtAdmission(t *testing.T) {
	for name, auth := range map[string]*providerv1.NetworkAuthorization{
		"MACOnly": modeAuth(macOnlyMode),
		"strict":  modeAuth(strictMode, addr4(192, 0, 2, 10, 24)),
	} {
		t.Run(name, func(t *testing.T) {
			x, n := newNetHx(t)
			x.exec.SetPhysnetState(capsPhysnet(allAntiSpoofCaps...))
			n.set(func(n *fakeNetwork) { n.notFiltering = true })
			vm := "vm-a"
			v := x.run(vm, rid(), kCreate, authPayload(t, `[{"Name":"eth0"}]`, auth))
			assertCleanRefusal(t, x, n, vm, v)
			n.set(func(n *fakeNetwork) { assert.Positive(t, n.probes, "the net helper was asked") })
		})
	}
	// Once the helper filters again, the next attempt goes through.
	x, n := newNetHx(t)
	x.exec.SetPhysnetState(capsPhysnet(allAntiSpoofCaps...))
	n.set(func(n *fakeNetwork) { n.notFiltering = true })
	vm, b := "vm-a", rid()
	pl := authPayload(t, `[{"Name":"eth0"}]`, modeAuth(macOnlyMode))
	require.Equal(t, opstore.StateFailedClean, x.run(vm, b, kCreate, pl).State)
	n.set(func(n *fakeNetwork) { n.notFiltering = false })
	v := x.run(vm, b, kCreate, pl)
	require.Equal(t, opstore.StateCompleted, v.State, "reason %s", v.Reason)
	require.True(t, n.tap(vm).up)
}

// A NIC without an anti-spoofing mode needs no filtering: the helper is not
// asked, and a helper that does not filter does not refuse it.
func TestNetworkNoModeNotAsked(t *testing.T) {
	x, n := newNetHx(t)
	n.set(func(n *fakeNetwork) { n.notFiltering = true })
	vm := "vm-a"
	v := x.run(vm, rid(), kCreate, authPayload(t, `[{"Name":"eth0"}]`, devAuth("eth0")))
	require.Equal(t, opstore.StateCompleted, v.State, "reason %s", v.Reason)
	n.set(func(n *fakeNetwork) { assert.Zero(t, n.probes) })
}

// A power-on that would activate a filtered NIC is refused at its first
// step, before anything is started, when the net helper does not filter
// now although the report still shows the capabilities: it fails clean and
// the VM stays stopped, its TAP down.
func TestNetworkAntiSpoofPowerOnAsksHelper(t *testing.T) {
	x, n := newNetHx(t)
	x.exec.SetPhysnetState(capsPhysnet(allAntiSpoofCaps...))
	vm, b := "vm-a", rid()
	auth := modeAuth(strictMode, addr4(192, 0, 2, 10, 24))
	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kCreate, authPayload(t, `[{"Name":"eth0"}]`, auth)).State)
	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kPowerOff, nil).State)
	spawns, _, _, _ := x.vmm.counts()
	n.set(func(n *fakeNetwork) { n.notFiltering = true })
	v := x.run(vm, b, kPowerOn, powerPayload(t, providerv1.PowerOp_POWER_OP_ON, auth))
	assert.Equal(t, opstore.StateFailedClean, v.State)
	assert.Equal(t, opstore.ReasonNotPerformed, v.Reason)
	assert.False(t, n.tap(vm).up, "the NIC was not activated")
	after, _, _, _ := x.vmm.counts()
	assert.Equal(t, spawns, after, "no VMM was spawned")
	assert.False(t, x.describe(vm).Running)
}

// A power-on resumed without its request (after an agent restart) is
// checked against the recorded authorisation, the net helper asked now
// all the same.
func TestNetworkAntiSpoofResumedPowerOnAsksHelper(t *testing.T) {
	x, n := newNetHx(t)
	x.exec.SetPhysnetState(capsPhysnet(allAntiSpoofCaps...))
	vm, b := "vm-a", rid()
	auth := modeAuth(macOnlyMode)
	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kCreate, authPayload(t, `[{"Name":"eth0"}]`, auth)).State)
	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kPowerOff, nil).State)
	op := executor.Operation{OpID: rid(), VMUID: vm, BindingID: b, Kind: kPowerOn}
	n.set(func(n *fakeNetwork) { n.notFiltering = true })
	spawns, attempts, _, _ := x.vmm.counts()
	err := x.exec.Run(context.Background(), op, executor.Step{Name: ch.StepBoot})
	require.ErrorIs(t, err, executor.ErrNotPerformed)
	assert.False(t, n.tap(vm).up)
	s2, a2, _, _ := x.vmm.counts()
	assert.Equal(t, spawns, s2, "no VMM was spawned")
	assert.Equal(t, attempts, a2, "no spawn was attempted")
	n.set(func(n *fakeNetwork) { n.notFiltering = false })
	require.NoError(t, x.exec.Run(context.Background(), op, executor.Step{Name: ch.StepBoot}))
	assert.True(t, n.tap(vm).up)
}

// An agent without a network backend (its configuration lost the network
// section) whose VM stopped completes the stop: no guest runs to send
// through the TAP. The NIC stays recorded, its state unanswered (never "not
// active"), and the Delete's forget step keeps refusing to drop it. (The
// stop used to stay undecided until an operator resolved it.)
func TestNetworkStopWithoutBackend(t *testing.T) {
	x, n := newNetHx(t)
	vm, b := "vm-a", rid()
	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kCreate, netPayload(t, oneNetwork)).State)
	require.True(t, n.tap(vm).up)
	// The agent restarts without a network section: no backend.
	x.restart()
	x.vmm.exit(x.vmm.proc(vm))
	v := x.run(vm, b, kShutdown, nil)
	require.Equal(t, opstore.StateCompleted, v.State, "reason %s", v.Reason)
	assert.True(t, n.tap(vm).up, "nothing could set the TAP down")
	raw, err := os.ReadFile(filepath.Join(x.opts.StateDir, "vms", vm+".json"))
	require.NoError(t, err)
	assert.Contains(t, string(raw), `"nics"`, "the NIC stays recorded")
	_, err = x.exec.VMNetworkState(context.Background(), vm, b)
	require.Error(t, err, "the NIC state is no answer without a backend")
	v = x.run(vm, b, kDelete, nil)
	assert.NotEqual(t, opstore.StateCompleted, v.State, "the forget step keeps the recorded NIC")
}

// The stop steps' inspection and the kill's goal check take the VM's lock
// before they set a stopped VM's NICs down: while a step holds it, they
// wait, and fail when their context ends, leaving the TAP as it was.
func TestNetworkStopInspectionWaitsForVMLock(t *testing.T) {
	x, n := newNetHx(t)
	vm, b := "vm-a", rid()
	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kCreate, netPayload(t, oneNetwork)).State)
	x.vmm.exit(x.vmm.proc(vm))
	require.True(t, n.tap(vm).up)
	stop := executor.Operation{OpID: rid(), VMUID: vm, BindingID: b, Kind: kShutdown}
	del := executor.Operation{OpID: rid(), VMUID: vm, BindingID: b, Kind: kDelete}

	release := x.exec.HoldVMForTest(vm)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	ev, err := x.exec.Inspect(ctx, stop, executor.Step{Name: ch.StepShutdown})
	cancel()
	require.Error(t, err)
	assert.Equal(t, executor.EvidenceUnknown, ev)
	ctx, cancel = context.WithTimeout(context.Background(), 20*time.Millisecond)
	reached, err := x.exec.Goal(ctx, del, executor.Step{Name: ch.StepKill})
	cancel()
	require.Error(t, err)
	assert.False(t, reached)
	assert.True(t, n.tap(vm).up, "the TAP is untouched while the lock is held")
	release()

	ev, err = x.exec.Inspect(context.Background(), stop, executor.Step{Name: ch.StepShutdown})
	require.NoError(t, err)
	assert.Equal(t, executor.EvidencePresent, ev)
	assert.False(t, n.tap(vm).up)
}

// A prepare step run again after an earlier run of it claimed the VM's uid,
// made its leaf and prepared its binding (the agent stopped before the step
// was marked done) never ends the Create clean while those are left: the
// manager sends no Delete after a clean failure. With the net helper no
// longer filtering, the run leaves the host checks to the launch, which
// refuses dirty (not performed), and a Delete removes everything.
func TestNetworkResumedPrepareNeverCleanWithLeftovers(t *testing.T) {
	x, n := newNetHx(t)
	x.exec.SetPhysnetState(capsPhysnet(allAntiSpoofCaps...))
	vm, b := "vm-a", rid()
	pl := authPayload(t, `[{"Name":"eth0"}]`, modeAuth(macOnlyMode))
	ref := x.admit(vm, b, kCreate, pl)
	// The first run claims, makes the leaf and prepares the binding; the
	// agent stops before the step is marked done.
	_, _ = x.s.Execute(x.crashAt(ch.StepPrepareStorage, false), ref, pl)
	require.True(t, x.vmm.hasLeaf(vm), "the first run made the leaf")
	require.True(t, x.stor.has(vm), "the first run prepared the binding")
	n.set(func(n *fakeNetwork) { n.notFiltering = true })
	v, _ := x.s.Execute(context.Background(), ref, pl)
	require.NotEqual(t, opstore.StateFailedClean, v.State, "a clean failure would leave the claim, leaf and binding behind")
	assert.Equal(t, opstore.StateFailedDirty, v.State)
	assert.Equal(t, opstore.ReasonNotPerformed, v.Reason)
	assert.Nil(t, n.tap(vm), "no TAP was made")
	spawns, attempts, _, _ := x.vmm.counts()
	assert.Zero(t, spawns+attempts, "no VMM was spawned")
	d := x.run(vm, b, kDelete, nil)
	require.Equal(t, opstore.StateCompleted, d.State, "reason %s", d.Reason)
	x.nothingLeft(vm)
}

// The launch asks the net helper again: a helper that stops filtering
// between the prepare step and the launch fails the Create dirty (not
// performed) before the launch records or spawns anything, and a Delete
// cleans up what the prepare step made.
func TestNetworkLaunchRecheckRefusesDirty(t *testing.T) {
	x, n := newNetHx(t)
	x.exec.SetPhysnetState(capsPhysnet(allAntiSpoofCaps...))
	n.set(func(n *fakeNetwork) {
		n.afterProbe = func(n *fakeNetwork, probes int) {
			if probes == 1 {
				n.notFiltering = true // after the prepare step's answer
			}
		}
	})
	vm, b := "vm-a", rid()
	v := x.run(vm, b, kCreate, authPayload(t, `[{"Name":"eth0"}]`, modeAuth(macOnlyMode)))
	assert.Equal(t, opstore.StateFailedDirty, v.State)
	assert.Equal(t, opstore.ReasonNotPerformed, v.Reason)
	assert.NoFileExists(t, filepath.Join(x.opts.StateDir, "vms", vm+".json"), "the launch recorded nothing")
	assert.Nil(t, n.tap(vm), "no TAP was made")
	spawns, attempts, _, _ := x.vmm.counts()
	assert.Zero(t, spawns+attempts, "no VMM was spawned")
	n.set(func(n *fakeNetwork) { assert.Equal(t, 2, n.probes, "asked at the prepare step and at the launch") })
	d := x.run(vm, b, kDelete, nil)
	require.Equal(t, opstore.StateCompleted, d.State, "reason %s", d.Reason)
	x.nothingLeft(vm)
}

// A net helper whose TAP list overflows cannot say whether it filters: a
// filtered Create is refused (clean), like one on a helper that does not
// filter.
func TestNetworkAntiSpoofListOverflowRefused(t *testing.T) {
	// Also a list that never held still: neither says whether it filters.
	for _, listErr := range []error{netlife.ErrListOverflow, netlife.ErrListUnstable} {
		x, n := newNetHx(t)
		x.exec.SetPhysnetState(capsPhysnet(allAntiSpoofCaps...))
		n.set(func(n *fakeNetwork) { n.probeErr = fmt.Errorf("fake: %w", listErr) })
		vm := "vm-a"
		v := x.run(vm, rid(), kCreate, authPayload(t, `[{"Name":"eth0"}]`, modeAuth(macOnlyMode)))
		assertCleanRefusal(t, x, n, vm, v)
	}
}
