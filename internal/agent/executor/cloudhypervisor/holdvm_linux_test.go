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

	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
)

// TestHoldVM: HoldVM reports a VMM of a created VM, and none once its
// Delete completed; it holds the VM's lock until released, so a second hold
// (as a step would) waits, and gives up when its context ends.
func TestHoldVM(t *testing.T) {
	x := newHx(t)
	vm, b := "vm-hold", rid()
	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kCreate, payload(t, smallClass)).State)

	release, vmm, err := x.exec.HoldVM(context.Background(), vm)
	require.NoError(t, err)
	assert.True(t, vmm, "the created VM's VMM is found")

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	_, _, err = x.exec.HoldVM(ctx, vm)
	cancel()
	require.Error(t, err, "a second hold waits for the first, and ends with its context")
	release()

	release, _, err = x.exec.HoldVM(context.Background(), vm)
	require.NoError(t, err, "the released lock is free again")
	release()

	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kDelete, nil).State)
	release, vmm, err = x.exec.HoldVM(context.Background(), vm)
	require.NoError(t, err)
	release()
	assert.False(t, vmm, "no VMM of a deleted VM")
}
