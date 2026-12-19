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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/projectbeskar/virtrigaud/internal/agent/executor"
	ch "github.com/projectbeskar/virtrigaud/internal/agent/executor/cloudhypervisor"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// An executor told to require network authorisations refuses, before
// anything is made, a Create that asks for NICs and carries none (whatever
// the admission in front of it did), and a power-on or reboot of a VM that
// has NICs when the request carries none; nothing runs and no TAP is made.
// A Create or start with an authorisation, a Create that asks for no NICs
// and a power-on of a VM with none are performed as before.
func TestRequireNetworkAuthorization(t *testing.T) {
	t.Run("Create with NICs and no authorisation", func(t *testing.T) {
		x, n := newNetHx(t)
		x.exec.SetRequireNetworkAuthorization(true)
		r := x.run("vm-a", rid(), kCreate, authPayload(t, `[{"Name":"dev"}]`, nil))
		assert.Equal(t, opstore.StateFailedClean, r.State)
		assert.Equal(t, opstore.ReasonNotPerformed, r.Reason)
		assert.Empty(t, n.calls)
		assert.Nil(t, x.vmm.proc("vm-a"))
	})
	t.Run("Create with an authorisation", func(t *testing.T) {
		x, _ := newNetHx(t)
		x.exec.SetRequireNetworkAuthorization(true)
		r := x.run("vm-a", rid(), kCreate, authPayload(t, `[{"Name":"eth0"}]`, devAuth("eth0")))
		require.Equal(t, opstore.StateCompleted, r.State, "reason %s", r.Reason)
	})
	for name, nets := range map[string]string{"empty": ``, "null": `null`, "empty list": `[]`} {
		t.Run("zero-NIC Create "+name, func(t *testing.T) {
			x, _ := newNetHx(t)
			x.exec.SetRequireNetworkAuthorization(true)
			vm, b := "vm-a", rid()
			r := x.run(vm, b, kCreate, authPayload(t, nets, nil))
			require.Equal(t, opstore.StateCompleted, r.State, "reason %s", r.Reason)
			require.Equal(t, opstore.StateCompleted, x.run(vm, b, kPowerOff, nil).State)
			r = x.run(vm, b, kPowerOn, powerPayload(t, providerv1.PowerOp_POWER_OP_ON, nil))
			assert.Equal(t, opstore.StateCompleted, r.State, "a VM with no NICs starts without an authorisation: %s", r.Reason)
		})
	}
	t.Run("legacy", func(t *testing.T) {
		x, _ := newNetHx(t)
		r := x.run("vm-a", rid(), kCreate, authPayload(t, `[{"Name":"dev"}]`, nil))
		require.Equal(t, opstore.StateCompleted, r.State, "reason %s", r.Reason)
	})
	for name, kind := range map[string]providerv1.OperationKind{"power-on": kPowerOn, "reboot": kReboot} {
		t.Run(name+" of a VM with NICs and no authorisation", func(t *testing.T) {
			x, n := newNetHx(t)
			op := providerv1.PowerOp_POWER_OP_ON
			if kind == kReboot {
				op = providerv1.PowerOp_POWER_OP_REBOOT
			}
			vm, b := "vm-a", rid()
			// Created while legacy (no authorisation), then the host is told to require one.
			require.Equal(t, opstore.StateCompleted, x.run(vm, b, kCreate, authPayload(t, `[{"Name":"dev"}]`, nil)).State)
			if kind == kPowerOn {
				require.Equal(t, opstore.StateCompleted, x.run(vm, b, kPowerOff, nil).State)
			}
			x.exec.SetRequireNetworkAuthorization(true)
			r := x.run(vm, b, kind, powerPayload(t, op, nil))
			assert.Equal(t, opstore.ReasonNotPerformed, r.Reason)
			if kind == kPowerOn {
				assert.False(t, n.tap(vm).up, "the VM was not started")
			}
			// With an authorisation it is performed.
			r = x.run(vm, b, kind, powerPayload(t, op, devAuth("eth0")))
			require.Equal(t, opstore.StateCompleted, r.State, "reason %s", r.Reason)
		})
	}
}

// A step run without its request (resumed after an agent restart: the request
// is held in memory only) never starts or respawns a VM with a NIC recorded
// without an authorisation once the executor requires one, whatever the kind:
// a power-on or reboot through the whole run, and a boot step of a Create or
// power-on on its own. The refusal is not performed: no VMM is spawned and no
// TAP is raised. With the authorisation recorded, or no NICs, the resumed
// step is unchanged.
func TestRequireNetworkAuthorizationResumedSteps(t *testing.T) {
	t.Run("power-on with a nil payload", func(t *testing.T) {
		x, n := newNetHx(t)
		vm, b := "vm-a", rid()
		require.Equal(t, opstore.StateCompleted, x.run(vm, b, kCreate, authPayload(t, `[{"Name":"dev"}]`, nil)).State)
		require.Equal(t, opstore.StateCompleted, x.run(vm, b, kPowerOff, nil).State)
		x.exec.SetRequireNetworkAuthorization(true)
		spawns, attempts, _, _ := x.vmm.counts()
		r := x.run(vm, b, kPowerOn, nil)
		assert.Equal(t, opstore.ReasonNotPerformed, r.Reason)
		assert.False(t, n.tap(vm).up)
		s2, a2, _, _ := x.vmm.counts()
		assert.Equal(t, spawns, s2)
		assert.Equal(t, attempts, a2)
	})
	t.Run("reboot with a nil payload", func(t *testing.T) {
		x, _ := newNetHx(t)
		vm, b := "vm-a", rid()
		require.Equal(t, opstore.StateCompleted, x.run(vm, b, kCreate, authPayload(t, `[{"Name":"dev"}]`, nil)).State)
		x.exec.SetRequireNetworkAuthorization(true)
		r := x.run(vm, b, kReboot, nil)
		assert.Equal(t, opstore.ReasonNotPerformed, r.Reason)
	})
	for name, kind := range map[string]providerv1.OperationKind{"power-on": kPowerOn, "Create": kCreate} {
		t.Run("boot step of a resumed "+name, func(t *testing.T) {
			x, n := newNetHx(t)
			vm, b := "vm-a", rid()
			require.Equal(t, opstore.StateCompleted, x.run(vm, b, kCreate, authPayload(t, `[{"Name":"dev"}]`, nil)).State)
			require.Equal(t, opstore.StateCompleted, x.run(vm, b, kPowerOff, nil).State)
			x.exec.SetRequireNetworkAuthorization(true)
			op := executor.Operation{OpID: rid(), VMUID: vm, BindingID: b, Kind: kind}
			spawns, attempts, _, _ := x.vmm.counts()
			err := x.exec.Run(context.Background(), op, executor.Step{Name: ch.StepBoot})
			require.ErrorIs(t, err, executor.ErrNotPerformed)
			assert.False(t, n.tap(vm).up)
			s2, a2, _, _ := x.vmm.counts()
			assert.Equal(t, spawns, s2, "no VMM was spawned")
			assert.Equal(t, attempts, a2, "no spawn was attempted")
			// Not required: the same resumed step starts it.
			x.exec.SetRequireNetworkAuthorization(false)
			require.NoError(t, x.exec.Run(context.Background(), op, executor.Step{Name: ch.StepBoot}))
		})
	}
	t.Run("recorded authorisation and no NICs are unchanged", func(t *testing.T) {
		x, _ := newNetHx(t)
		x.exec.SetRequireNetworkAuthorization(true)
		vm, b := "vm-a", rid()
		require.Equal(t, opstore.StateCompleted, x.run(vm, b, kCreate, authPayload(t, `[{"Name":"eth0"}]`, devAuth("eth0"))).State)
		require.Equal(t, opstore.StateCompleted, x.run(vm, b, kPowerOff, nil).State)
		r := x.run(vm, b, kPowerOn, nil)
		assert.Equal(t, opstore.StateCompleted, r.State, "reason %s", r.Reason)
		x2, _ := newNetHx(t)
		x2.exec.SetRequireNetworkAuthorization(true)
		vm2, b2 := "vm-b", rid()
		require.Equal(t, opstore.StateCompleted, x2.run(vm2, b2, kCreate, authPayload(t, ``, nil)).State)
		require.Equal(t, opstore.StateCompleted, x2.run(vm2, b2, kPowerOff, nil).State)
		assert.Equal(t, opstore.StateCompleted, x2.run(vm2, b2, kPowerOn, nil).State)
	})
}

// UnauthorizedNICVMs counts the VMs with a NIC recorded without an
// authorisation (the ones requiring authorisations does not stop), and not
// the authorised ones or those without NICs.
func TestUnauthorizedNICVMs(t *testing.T) {
	x, _ := newNetHx(t)
	n, err := x.exec.UnauthorizedNICVMs()
	require.NoError(t, err)
	assert.Zero(t, n)
	require.Equal(t, opstore.StateCompleted, x.run("vm-a", rid(), kCreate, authPayload(t, `[{"Name":"dev"}]`, nil)).State)
	require.Equal(t, opstore.StateCompleted, x.run("vm-b", rid(), kCreate, authPayload(t, `[{"Name":"eth0"}]`, devAuth("eth0"))).State)
	require.Equal(t, opstore.StateCompleted, x.run("vm-c", rid(), kCreate, authPayload(t, ``, nil)).State)
	n, err = x.exec.UnauthorizedNICVMs()
	require.NoError(t, err)
	assert.Equal(t, 1, n)
}
