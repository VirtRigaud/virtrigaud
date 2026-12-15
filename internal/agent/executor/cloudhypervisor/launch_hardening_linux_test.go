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
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/projectbeskar/virtrigaud/internal/agent/executor"
	ch "github.com/projectbeskar/virtrigaud/internal/agent/executor/cloudhypervisor"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
)

// A launch whose VMM is not found while a boot handle of the VM is kept (a
// kill the agent could not confirm) is a contradiction: the inspection is
// unknown, never present (guard ch-launch-held-absent-unknown).
func TestLaunchInspectionHeldHandleAbsentVMMUnknown(t *testing.T) {
	x := newHx(t)
	x.vmm.knobs(func(f *fakeVMM) { f.noLock, f.killNoop = true, true })
	vm, b := "vm-a", rid()
	pl := payload(t, smallClass)
	ref := x.admit(vm, b, kCreate, pl)
	v, _ := x.s.Execute(context.Background(), ref, pl)
	require.Equal(t, opstore.StateOutcomeUnknown, v.State, "reason %s", v.Reason)
	p := x.vmm.proc(vm)
	require.NotNil(t, p, "the unconfirmed VMM runs, its handle is kept")
	x.vmm.exit(p) // a find now reports it absent, the handle is still kept

	op := executor.Operation{OpID: ref.OpID, VMUID: vm, BindingID: b, Kind: kCreate, Payload: pl}
	ev, err := x.exec.Inspect(context.Background(), op, executor.Step{Name: ch.StepLaunch})
	require.NoError(t, err)
	assert.Equal(t, executor.EvidenceUnknown, ev)
}

// A Create's boot of a held, created VMM asks the net helper again whether
// it enforces the NIC's anti-spoofing mode: a helper that stops filtering
// between the launch and the boot gets the boot refused, not performed,
// the VMM discarded and nothing booted (guard ch-boot-held-filter-checked).
func TestBootHeldVMMChecksFiltering(t *testing.T) {
	x, n := newNetHx(t)
	x.exec.SetPhysnetState(capsPhysnet(allAntiSpoofCaps...))
	probesAtFlip := -1
	x.wrap.mu.Lock()
	x.wrap.beforeRun = func(_ executor.Operation, step string) {
		if step == ch.StepBoot {
			n.set(func(n *fakeNetwork) { n.notFiltering, probesAtFlip = true, n.probes })
		}
	}
	x.wrap.mu.Unlock()
	vm := "vm-a"
	v := x.run(vm, rid(), kCreate, authPayload(t, `[{"Name":"eth0"}]`, modeAuth(macOnlyMode)))
	require.Equal(t, opstore.StateFailedDirty, v.State, "reason %s", v.Reason)
	assert.Equal(t, opstore.ReasonNotPerformed, v.Reason)
	assert.Nil(t, x.vmm.proc(vm), "the held VMM is discarded, nothing booted")
	n.set(func(n *fakeNetwork) {
		assert.Greater(t, n.probes, probesAtFlip, "the boot asked the helper before it set the NICs forwarding")
	})
	_, _, released, aborted := x.stor.handles()
	assert.Zero(t, released, "the boot handle is never released")
	assert.Equal(t, 1, aborted)
}

// A uid claim that cannot be read at the prepare step may be this VM's
// own, with a leaf or binding of an earlier run: the step is in doubt, and
// its inspection says so (the VM is held), never a clean failure (guard
// ch-prepare-inspect-claim).
func TestPrepareClaimReadErrorInDoubt(t *testing.T) {
	x := newHx(t)
	uids := filepath.Join(x.opts.StateDir, "uids")
	require.NoError(t, os.MkdirAll(uids, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(uids, "4000000"), []byte("{not json"), 0o600))
	vm := "vm-a"
	v := x.run(vm, rid(), kCreate, payload(t, smallClass))
	assert.Equal(t, opstore.StateOutcomeUnknown, v.State, "reason %s", v.Reason)
	assert.Nil(t, x.vmm.proc(vm), "nothing was booted")
}

// A prepare that fails in doubt after it claimed the VM's uid, with its
// binding absent, is not a clean failure: the claim of this binding means
// the leaf may exist, so the inspection is unknown and the VM is held.
func TestPrepareClaimWithoutBindingInDoubt(t *testing.T) {
	x := newHx(t)
	x.stor.mu.Lock()
	x.stor.prepareErr = errors.New("fake storage: connection lost")
	x.stor.mu.Unlock()
	vm := "vm-a"
	v := x.run(vm, rid(), kCreate, payload(t, smallClass))
	assert.Equal(t, opstore.StateOutcomeUnknown, v.State, "reason %s", v.Reason)
	assert.NotZero(t, x.uidOf(vm), "the claim is kept")
}
