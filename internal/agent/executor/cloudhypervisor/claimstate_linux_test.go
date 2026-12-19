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
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
)

// corruptClaim writes a uid claim file that does not decode.
func corruptClaim(t *testing.T, x *hx, uid string) string {
	t.Helper()
	uids := filepath.Join(x.opts.StateDir, "uids")
	require.NoError(t, os.MkdirAll(uids, 0o700))
	p := filepath.Join(uids, uid)
	require.NoError(t, os.WriteFile(p, []byte("{not json"), 0o600))
	return p
}

// TestClaimsUnreadableRefusesNewCreateClean: while a uid claim cannot be
// read, a Create of a VM that has nothing on the host (no record, no leaf, no
// VMM, all known) is refused clean at its prepare step, before it claims
// anything; the host-level state says why; once the claims can be read the
// same VM is created. (Guard ch-uid-claims-readable-gate.)
func TestClaimsUnreadableRefusesNewCreateClean(t *testing.T) {
	x := newHx(t)
	x.exec.AttachResidueLeaves(vmmLeaves{x.vmm})
	assert.Empty(t, x.exec.CheckClaimState(), "readable claims")
	bad := corruptClaim(t, x, "4000000")
	assert.NotEmpty(t, x.exec.CheckClaimState(), "the host-level state names the unreadable claim")

	vm := "vm-new"
	v := x.run(vm, rid(), kCreate, payload(t, smallClass))
	assert.Equal(t, opstore.StateFailedClean, v.State, "reason %s", v.Reason)
	assert.Nil(t, x.vmm.proc(vm), "nothing was booted")
	entries, err := os.ReadDir(filepath.Join(x.opts.StateDir, "uids"))
	require.NoError(t, err)
	assert.Len(t, entries, 1, "no claim was made for the refused VM")
	assert.NotEmpty(t, x.exec.CheckClaimState())

	// The claims can be read again: the same VM is created.
	require.NoError(t, os.Remove(bad))
	assert.Empty(t, x.exec.CheckClaimState())
	require.Equal(t, opstore.StateCompleted, x.run(vm, rid(), kCreate, payload(t, smallClass)).State)
}

// TestClaimsUnreadableSurvivesARestart: the host-level claim state is read
// from the claims on disk, never remembered: an agent that restarts with a
// claim still unreadable refuses new Creates clean again, and accepts them
// once the claim is readable.
func TestClaimsUnreadableSurvivesARestart(t *testing.T) {
	x := newHx(t)
	bad := corruptClaim(t, x, "4000000")
	x.restart()
	x.exec.AttachResidueLeaves(vmmLeaves{x.vmm})
	assert.NotEmpty(t, x.exec.CheckClaimState(), "the restarted agent reads the claims again")
	vm := "vm-after-restart"
	assert.Equal(t, opstore.StateFailedClean, x.run(vm, rid(), kCreate, payload(t, smallClass)).State)
	require.NoError(t, os.Remove(bad))
	x.restart()
	x.exec.AttachResidueLeaves(vmmLeaves{x.vmm})
	assert.Empty(t, x.exec.CheckClaimState())
	require.Equal(t, opstore.StateCompleted, x.run(vm, rid(), kCreate, payload(t, smallClass)).State)
}

// TestClaimsUnreadableHoldsAVMWhoseLeafIsUnknown: without a leaf lister (the
// VM's leaf and VMM cannot be ruled out) a Create is never refused clean for
// an unreadable claim: the claim may be this VM's own, so the step is in
// doubt and the VM is held.
func TestClaimsUnreadableHoldsAVMWhoseLeafIsUnknown(t *testing.T) {
	x := newHx(t)
	corruptClaim(t, x, "4000000")
	v := x.run("vm-b", rid(), kCreate, payload(t, smallClass))
	assert.Equal(t, opstore.StateOutcomeUnknown, v.State, "reason %s", v.Reason)
	assert.Nil(t, x.vmm.proc("vm-b"), "nothing was booted")
}
