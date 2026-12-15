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
	"crypto/sha256"
	"errors"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	ch "github.com/projectbeskar/virtrigaud/internal/agent/executor/cloudhypervisor"
	"github.com/projectbeskar/virtrigaud/internal/agent/netlife"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// refusingNetwork is the fake network whose helper refuses to make a TAP
// (TAP_ENSURE answered UNSUPPORTED_HOST, as a net helper that cannot
// install the TAP's filter does).
type refusingNetwork struct{ *fakeNetwork }

func (n refusingNetwork) Prepare(context.Context, netlife.Attachment) (netlife.Endpoint, error) {
	return netlife.Endpoint{}, errors.New("host helper refused: UNSUPPORTED_HOST (filter)")
}

// presence is what the store would sign about vm's placement b.
func (x *hx) presence(vm string, b []byte) opstore.VMPresence {
	x.t.Helper()
	v, err := x.s.AnswerVM(context.Background(), vm, b, 0)
	require.NoError(x.t, err)
	return v.Presence
}

// tryAdmit admits an operation and returns the decision, refused or not.
func (x *hx) tryAdmit(vm string, b []byte, kind providerv1.OperationKind) opstore.Decision {
	x.t.Helper()
	d := sha256.Sum256(rid())
	key := vm + kind.String()
	x.attempt[key]++
	dec, err := x.s.Admit(context.Background(), opstore.Request{ProviderUID: "p", EnrolmentID: x.enrol, OpID: rid(), VMUID: vm,
		BindingID: b, Kind: kind, Attempt: x.attempt[key], IntentDigest: d[:], MintEpoch: opstore.Epoch{Counter: 2, Holder: rid()},
		Actor: "test"})
	require.NoError(x.t, err)
	return dec
}

// The lab case: a Create whose launch the net helper refused (TAP_ENSURE
// UNSUPPORTED_HOST, after the VMM was spawned and vm.create sent; the VMM
// is killed and its leaf read empty) fails dirty with not_performed. What
// the earlier steps made stays: the VM's leaf, its uid binding, its record,
// its binding (disks and seed) and its runtime directory; the uid binding
// keeps the host at its VM cap, so another VM is refused for capacity. The
// failure does not hold the VM: its Delete is admitted, removes every one
// of them, and the store then signs the placement DELETED (the proof the
// manager releases the VM's address claims with). The host is back under
// its cap.
func TestDirtyNotPerformedCreateAtNICThenDeleteFreesTheHost(t *testing.T) {
	x := newHx(t)
	n := refusingNetwork{newFakeNetwork()}
	require.NoError(t, x.exec.AttachNetwork(n, "dev", netlife.Segment{}))
	x.exec.SetPhysnetState(devPhysnet)
	x.vmm.knobs(func(f *fakeVMM) { f.leafCap = 1 })

	vm, b := "vm-a", rid()
	v := x.run(vm, b, kCreate, netPayload(t, oneNetwork))
	require.Equal(t, opstore.StateFailedDirty, v.State)
	require.Equal(t, opstore.ReasonNotPerformed, v.Reason)
	spawns, _, _, _ := x.vmm.counts()
	require.Equal(t, 1, spawns, "the VMM was spawned before the NIC was refused")
	assert.Nil(t, x.vmm.proc(vm), "no VMM is left")
	assert.True(t, x.vmm.hasLeaf(vm), "the leaf is left")
	assert.NotZero(t, x.uidOf(vm), "the uid binding is left")
	assert.True(t, x.stor.has(vm), "the binding is left")
	assert.FileExists(t, filepath.Join(x.opts.StateDir, "vms", vm+".json"), "the record is left")
	assert.DirExists(t, filepath.Join(x.opts.RuntimeDir, vm), "the runtime directory is left")
	assert.Equal(t, opstore.VMCreating, x.presence(vm, b))

	other, ob := "vm-b", rid()
	v = x.run(other, ob, kCreate, payload(t, smallClass))
	require.Equal(t, opstore.StateFailedClean, v.State, "the host is at its VM cap")
	require.Equal(t, opstore.ReasonHostCapacity, v.Reason)

	v = x.run(vm, b, kDelete, nil)
	require.Equal(t, opstore.StateCompleted, v.State, "reason %s", v.Reason)
	x.nothingLeft(vm)
	assert.Equal(t, opstore.VMDeletedPresence, x.presence(vm, b), "the placement is signed DELETED")

	v = x.run(other, ob, kCreate, payload(t, smallClass))
	require.Equal(t, opstore.StateCompleted, v.State, "back under the cap: reason %s", v.Reason)
}

// A launch refused before any VMM was spawned (a NIC on a host without a
// network backend) fails dirty with not_performed too: the leaf, the uid
// binding and the binding stay, and the VM's Delete removes them and the
// placement is signed DELETED.
func TestDirtyNotPerformedCreateBeforeSpawnThenDelete(t *testing.T) {
	x := newHx(t)
	vm, b := "vm-a", rid()
	v := x.run(vm, b, kCreate, netPayload(t, oneNetwork))
	require.Equal(t, opstore.StateFailedDirty, v.State)
	require.Equal(t, opstore.ReasonNotPerformed, v.Reason)
	_, attempts, _, _ := x.vmm.counts()
	require.Zero(t, attempts, "no VMM was spawned")
	assert.True(t, x.vmm.hasLeaf(vm))
	assert.NotZero(t, x.uidOf(vm))
	assert.True(t, x.stor.has(vm))

	v = x.run(vm, b, kDelete, nil)
	require.Equal(t, opstore.StateCompleted, v.State, "reason %s", v.Reason)
	x.nothingLeft(vm)
	assert.Equal(t, opstore.VMDeletedPresence, x.presence(vm, b))
}

// A Create whose failure is not a definite not_performed holds the VM:
// one whose VMM was spawned and booted and then failed and could not be
// confirmed gone (a VMM that took no lock on the verified files, whose
// kill does not take: the boot is unconfirmed, OutcomeUnknown), and one
// whose launch began and whose effect is in doubt (a crash after the
// launch's witness, before its effect: OutcomeUnknown). Every other
// operation of the VM, its Delete included, is refused VM_BUSY and nothing
// of it is removed (guard dirty-held-unless-not-performed).
func TestDirtyInDoubtCreateHoldsTheVM(t *testing.T) {
	for _, tc := range []struct {
		name  string
		run   func(x *hx, vm string, b []byte) opstore.OpView
		state opstore.OpState
	}{
		{"VMM booted, failed, not confirmed gone", func(x *hx, vm string, b []byte) opstore.OpView {
			x.vmm.knobs(func(f *fakeVMM) { f.noLock, f.killNoop = true, true })
			v := x.run(vm, b, kCreate, payload(x.t, smallClass))
			require.NotNil(x.t, x.vmm.proc(vm), "a VMM was started and is still there")
			x.vmm.knobs(func(f *fakeVMM) { f.killNoop = false })
			return v
		}, opstore.StateOutcomeUnknown},
		{"launch in doubt", func(x *hx, vm string, b []byte) opstore.OpView {
			ctx := x.crashAt(ch.StepLaunch, true)
			ref := x.admit(vm, b, kCreate, payload(x.t, smallClass))
			_, _ = x.s.Execute(ctx, ref, payload(x.t, smallClass))
			x.restart()
			return x.view(ref)
		}, opstore.StateOutcomeUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := newHx(t)
			vm, b := "vm-a", rid()
			v := tc.run(x, vm, b)
			require.Equal(t, tc.state, v.State, "reason %s", v.Reason)
			require.NotEqual(t, opstore.ReasonNotPerformed, v.Reason)

			d := x.tryAdmit(vm, b, kDelete)
			require.Equal(t, opstore.OutcomeRefused, d.Outcome, "the Delete is not admitted")
			assert.Equal(t, opstore.RefusalVMBusy, d.Refusal)
			assert.True(t, x.vmm.hasLeaf(vm), "nothing is removed")
			assert.NotZero(t, x.uidOf(vm))
			assert.True(t, x.stor.has(vm))
			assert.Equal(t, opstore.VMCreating, x.presence(vm, b), "never signed DELETED")
		})
	}
}
