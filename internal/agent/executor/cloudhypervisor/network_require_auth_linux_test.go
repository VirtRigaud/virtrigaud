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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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
