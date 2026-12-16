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
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/projectbeskar/virtrigaud/internal/agent/netlife"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/agent/residue"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// vmmLeaves lists the fake VMM's leaves, populated while a process lives.
type vmmLeaves struct{ v *fakeVMM }

func (l vmmLeaves) VMLeaves(context.Context) (map[string]bool, error) {
	l.v.mu.Lock()
	defer l.v.mu.Unlock()
	out := map[string]bool{}
	for vm := range l.v.leaves {
		_, running := l.v.procs[vm]
		out[vm] = running
	}
	return out, nil
}

// TestResidueMutationSeq: the counter a snapshot is retaken on moves with
// a step and with a network reconcile that makes a TAP again, never with a
// network reconcile that only reads (its try-lock of each VM), so the
// periodic reconcile cannot starve the snapshot.
func TestResidueMutationSeq(t *testing.T) {
	x, n := newNetHx(t)
	vm, b := "vm-a", rid()
	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kCreate, netPayload(t, oneNetwork)).State)
	seq := x.exec.MutationSeq()
	for i := 0; i < 3; i++ {
		_, err := x.exec.ReconcileNetwork(context.Background())
		require.NoError(t, err)
	}
	assert.Equal(t, seq, x.exec.MutationSeq(), "a reconcile with nothing to do is not a mutation")

	// A TAP gone (a host reboot) is made again: a mutation.
	n.set(func(n *fakeNetwork) {
		for name := range n.taps {
			delete(n.taps, name)
		}
	})
	_, err := x.exec.ReconcileNetwork(context.Background())
	require.NoError(t, err)
	assert.GreaterOrEqual(t, x.exec.MutationSeq(), seq+2, "counted before and after the TAP is made again")

	seq = x.exec.MutationSeq()
	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kPowerOff, nil).State)
	assert.Greater(t, x.exec.MutationSeq(), seq, "a step is a mutation")
}

// residueSnapshot scans the executor, reads the store and classifies, as the
// agent's residue collector does.
func (x *hx) residueSnapshot() residue.Snapshot {
	x.t.Helper()
	scan, err := x.exec.ResidueScan(context.Background())
	require.NoError(x.t, err)
	view, err := x.s.ResidueView(context.Background(), opstore.ResidueUIDs(scan.Items), nil)
	require.NoError(x.t, err)
	return residue.Classify(view.Facts(scan, nil))
}

// classes are the classes of the snapshot's items of vm, by kind.
func classes(s residue.Snapshot, vm string) map[providerv1.ResidueKind]providerv1.ResidueClass {
	out := map[providerv1.ResidueKind]providerv1.ResidueClass{}
	for _, it := range s.Items {
		if it.VMUID == vm {
			out[it.Kind] = it.Class
		}
	}
	return out
}

// TestResidueScan: a VM the store records is OWNED item by item (record,
// claim, leaf, runtime directory, TAP); what a crash or a lost store leaves
// is classified: an orphan TAP stamped for a placement the store never
// recorded is UNRECORDED, an unstamped TAP and a temporary file of an
// unrecorded VM INCONSISTENT; after the VM's Delete, a TAP and a runtime
// directory of its placement left behind (a crash after forget) are
// TOMBSTONED. The scan changes nothing.
func TestResidueScan(t *testing.T) {
	x, n := newNetHx(t)
	_, err := x.exec.ResidueScan(context.Background())
	require.Error(t, err, "no scan without a leaf reader")
	x.exec.AttachResidueLeaves(vmmLeaves{x.vmm})

	vm, b := "vm-a", rid()
	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kCreate, netPayload(t, oneNetwork)).State)
	s := x.residueSnapshot()
	got := classes(s, vm)
	for _, k := range []providerv1.ResidueKind{residue.KindStoreRecord, residue.KindExecutorRecord, residue.KindUIDClaim,
		residue.KindVMLeaf, residue.KindRuntimeDir, residue.KindTAP} {
		assert.Equal(t, residue.ClassOwned, got[k], "kind %s", k)
	}
	require.Len(t, s.Placements, 1)
	assert.True(t, s.Placements[0].GetVmmRunning())
	assert.Equal(t, providerv1.VMPresence_VM_PRESENCE_PRESENT, s.Placements[0].GetPresence())

	// Leftovers of a lost store or a crash.
	orphan := netlife.Stamp{VMUID: "vm-z", NIC: netlife.FirstNIC, BindingID: rid(), OpID: rid()}
	on, _ := netlife.TapName(orphan.ID())
	stray := netlife.Stamp{VMUID: "vm-y", NIC: netlife.FirstNIC, BindingID: rid(), OpID: rid()}
	sn, _ := netlife.TapName(stray.ID())
	n.set(func(n *fakeNetwork) {
		n.taps[on] = &fakeTap{stamp: orphan, owner: 4242}
		n.taps[sn] = &fakeTap{owner: 4242} // no stamp
	})
	require.NoError(t, os.WriteFile(filepath.Join(x.opts.StateDir, "vms", "vm-w.json.tmp"), []byte("{}"), 0o600))
	s = x.residueSnapshot()
	assert.Equal(t, residue.ClassUnrecorded, classes(s, "vm-z")[residue.KindTAP])
	assert.Equal(t, residue.ClassInconsistent, classes(s, "vm-w")[residue.KindTempFile])
	assert.Equal(t, 1, s.Count(residue.ClassInconsistent, residue.KindTAP), "the unstamped TAP")

	// The Delete, then what a crash after its forget would leave.
	require.Equal(t, opstore.StateCompleted, x.run(vm, b, kDelete, nil).State)
	s = x.residueSnapshot()
	assert.Empty(t, classes(s, vm), "the Delete leaves nothing of the VM")
	left := netlife.Stamp{VMUID: vm, NIC: netlife.FirstNIC, BindingID: b, OpID: rid()}
	ln, _ := netlife.TapName(left.ID())
	n.set(func(n *fakeNetwork) { n.taps[ln] = &fakeTap{stamp: left, owner: 4242} })
	require.NoError(t, os.Mkdir(filepath.Join(x.opts.RuntimeDir, vm), 0o700))
	s = x.residueSnapshot()
	got = classes(s, vm)
	assert.Equal(t, residue.ClassTombstoned, got[residue.KindTAP])
	assert.Equal(t, residue.ClassTombstoned, got[residue.KindRuntimeDir])

	// A FIFO of a record's or claim's name is listed, never opened (an
	// open would block the collector).
	require.NoError(t, syscall.Mkfifo(filepath.Join(x.opts.StateDir, "vms", "vm-f.json"), 0o600))
	require.NoError(t, syscall.Mkfifo(filepath.Join(x.opts.StateDir, "uids", "300099"), 0o600))
	done := make(chan residue.Snapshot, 1)
	go func() { done <- x.residueSnapshot() }()
	select {
	case s = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the scan blocked on a FIFO")
	}
	assert.Equal(t, 1, s.Count(residue.ClassInconsistent, residue.KindExecutorRecord))
	assert.Equal(t, 1, s.Count(residue.ClassInconsistent, residue.KindUIDClaim))

	// Read only: everything is still there.
	assert.NotNil(t, n.tap(vm))
	assert.DirExists(t, filepath.Join(x.opts.RuntimeDir, vm))
	assert.FileExists(t, filepath.Join(x.opts.StateDir, "vms", "vm-w.json.tmp"))
}
