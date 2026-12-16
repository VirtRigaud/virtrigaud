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
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/projectbeskar/virtrigaud/internal/agent/executor"
	ch "github.com/projectbeskar/virtrigaud/internal/agent/executor/cloudhypervisor"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	"github.com/projectbeskar/virtrigaud/internal/agent/netlife"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/agent/residue"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// leftovers is a deleted placement with what a crash after its forget can
// leave on the host: two TAPs stamped for it, its runtime directory, its VM
// leaf and both temporary files.
type leftovers struct {
	x  *hx
	n  *fakeNetwork
	vm string
	b  []byte
}

// newLeftovers creates vm with one network, deletes it (the store writes
// its VM tombstone), then leaves its residue behind.
func newLeftovers(t *testing.T) *leftovers {
	x, n := newNetHx(t)
	x.exec.AttachResidueLeaves(vmmLeaves{x.vmm})
	l := &leftovers{x: x, n: n, vm: "vm-gone", b: rid()}
	require.Equal(t, opstore.StateCompleted, x.run(l.vm, l.b, kCreate, netPayload(t, oneNetwork)).State)
	require.Equal(t, opstore.StateCompleted, x.run(l.vm, l.b, kDelete, nil).State)
	l.leave()
	return l
}

// leave puts the placement's residue on the host (again).
func (l *leftovers) leave() {
	t := l.x.t
	l.addTAP(l.vm, netlife.NICName(0), l.b)
	l.addTAP(l.vm, netlife.NICName(1), l.b)
	require.NoError(t, os.MkdirAll(filepath.Join(l.x.opts.RuntimeDir, l.vm, "api"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(l.x.opts.RuntimeDir, l.vm, "serial.log"), []byte("x"), 0o600))
	l.x.vmm.mu.Lock()
	l.x.vmm.leaves[l.vm] = 512
	l.x.vmm.mu.Unlock()
	require.NoError(t, os.WriteFile(filepath.Join(l.x.opts.StateDir, "vms", l.vm+".json.tmp"), []byte("{}"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(l.x.opts.StateDir, "uids", ".claim-"+l.vm), []byte("{}"), 0o600))
}

// addTAP puts a TAP of vm's NIC nic stamped for binding b (unstamped when
// b is nil) on the host.
func (l *leftovers) addTAP(vm, nic string, b []byte) string {
	id := netlife.AttachmentID{VMUID: vm, NIC: nic}
	name, err := netlife.TapName(id)
	require.NoError(l.x.t, err)
	tap := &fakeTap{owner: 4242}
	if b != nil {
		tap.stamp = netlife.Stamp{VMUID: vm, NIC: nic, BindingID: b, OwnerUID: 300001, OpID: rid()}
	}
	l.n.set(func(n *fakeNetwork) { n.taps[name] = tap })
	return name
}

// hasTAP reports whether the TAP named name is on the host.
func (l *leftovers) hasTAP(name string) bool {
	l.n.mu.Lock()
	defer l.n.mu.Unlock()
	return l.n.taps[name] != nil
}

// tapName is the name of vm's NIC nic's TAP.
func tapName(vm, nic string) string {
	name, _ := netlife.TapName(netlife.AttachmentID{VMUID: vm, NIC: nic})
	return name
}

// items are the residue items of the placement, one per kind the
// collection removes.
func (l *leftovers) items() []residue.Item {
	return []residue.Item{
		{Kind: residue.KindTAP, VMUID: l.vm, Binding: l.b},
		{Kind: residue.KindRuntimeDir, VMUID: l.vm},
		{Kind: residue.KindVMLeaf, VMUID: l.vm},
		{Kind: residue.KindTempFile, VMUID: l.vm},
	}
}

// collect collects it with the store's proof and intent record, as the
// agent does.
func (l *leftovers) collect(it residue.Item) (executor.ResidueOutcome, error) {
	return l.collectCtx(context.Background(), it)
}

func (l *leftovers) collectCtx(ctx context.Context, it residue.Item) (executor.ResidueOutcome, error) {
	return l.x.exec.CollectResidue(ctx, it, func(ctx context.Context, vm string, b []byte) error {
		return l.x.s.ResidueCollectIntent(ctx, vm, b, it.Kind.String())
	})
}

// intents are the residue collection intents the store committed.
func (x *hx) intents() []opstore.AuditEvent {
	x.auditMu.Lock()
	defer x.auditMu.Unlock()
	var out []opstore.AuditEvent
	for _, ev := range x.audit {
		if ev.Event == opstore.EventResidueCollectIntent {
			out = append(out, ev)
		}
	}
	return out
}

// TestCollectResidue_IntentBeforeRemoval: the intent record is committed
// before the item is removed (the item is still there when it is
// written), one per collected item; an intent that cannot be written
// (its context ended) removes nothing.
func TestCollectResidue_IntentBeforeRemoval(t *testing.T) {
	l := newLeftovers(t)
	// The write fails: nothing removed, nothing recorded.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for _, it := range l.items() {
		out, err := l.collectCtx(ctx, it)
		require.NoError(t, err)
		assert.Equal(t, ch.SkipStore, out.Skipped, "kind %s", it.Kind)
	}
	l.requireAllPresent("an intent that was not written")
	require.Empty(t, l.x.intents())

	for i, it := range l.items() {
		out, err := l.x.exec.CollectResidue(context.Background(), it, func(ctx context.Context, vm string, b []byte) error {
			before := l.present()
			err := l.x.s.ResidueCollectIntent(ctx, vm, b, it.Kind.String())
			assert.Equal(t, before, l.present(), "nothing is removed before the intent")
			assert.Len(t, l.x.intents(), i+1, "the intent is committed before the removal")
			return err
		})
		require.NoError(t, err)
		assert.Positive(t, out.Removed, "kind %s", it.Kind)
	}
	evs := l.x.intents()
	require.Len(t, evs, len(l.items()))
	assert.Contains(t, evs[0].Reason, "RESIDUE_KIND_TAP binding="+hexs(l.b))
	assert.Equal(t, opstore.ResidueActor, evs[0].Actor)
	assert.NotEmpty(t, evs[0].Ref.OpID, "the tombstone's Delete")
}

// present lists which of the placement's leftovers are still on the host.
func (l *leftovers) present() map[string]bool {
	x := l.x
	_, dirErr := os.Lstat(filepath.Join(x.opts.RuntimeDir, l.vm))
	_, tmpErr := os.Lstat(filepath.Join(x.opts.StateDir, "vms", l.vm+".json.tmp"))
	_, claimErr := os.Lstat(filepath.Join(x.opts.StateDir, "uids", ".claim-"+l.vm))
	return map[string]bool{
		"tap0":     l.hasTAP(tapName(l.vm, "net0")),
		"tap1":     l.hasTAP(tapName(l.vm, "net1")),
		"dir":      dirErr == nil,
		"leaf":     x.vmm.hasLeaf(l.vm),
		"tmp":      tmpErr == nil,
		"tmpClaim": claimErr == nil,
	}
}

// requireAllPresent fails unless every leftover is still on the host.
func (l *leftovers) requireAllPresent(msg string) {
	l.x.t.Helper()
	for k, ok := range l.present() {
		assert.True(l.x.t, ok, "%s: %s was removed", msg, k)
	}
}

// TestCollectResidue_TombstonedLeftovers: every kind of tombstoned leftover
// the snapshot classifies is removed, each item on its own, and a second
// collection finds nothing (a missing item is success); afterwards the
// snapshot holds nothing of the VM.
func TestCollectResidue_TombstonedLeftovers(t *testing.T) {
	l := newLeftovers(t)
	s := l.x.residueSnapshot()
	got := classes(s, l.vm)
	for _, k := range []providerv1.ResidueKind{residue.KindTAP, residue.KindRuntimeDir, residue.KindVMLeaf, residue.KindTempFile} {
		require.Equal(t, residue.ClassTombstoned, got[k], "kind %s", k)
	}
	want := map[providerv1.ResidueKind]int{residue.KindTAP: 2, residue.KindRuntimeDir: 1, residue.KindVMLeaf: 1, residue.KindTempFile: 2}
	for _, it := range l.items() {
		out, err := l.collect(it)
		require.NoError(t, err, "kind %s", it.Kind)
		assert.Empty(t, out.Skipped, "kind %s", it.Kind)
		assert.Equal(t, want[it.Kind], out.Removed, "kind %s", it.Kind)
	}
	for k, ok := range l.present() {
		assert.False(t, ok, "%s left", k)
	}
	assert.Empty(t, classes(l.x.residueSnapshot(), l.vm), "nothing of the VM is left")
	for _, it := range l.items() {
		out, err := l.collect(it)
		require.NoError(t, err)
		assert.Equal(t, executor.ResidueOutcome{}, out, "kind %s again", it.Kind)
	}
}

// TestCollectResidue_EachConditionBlocks: the base state is collectable
// (TestCollectResidue_TombstonedLeftovers); each case breaks exactly one
// condition of the rule, read under the VM's lock, and then nothing at all
// is removed.
func TestCollectResidue_EachConditionBlocks(t *testing.T) {
	cases := []struct {
		name    string
		breakIt func(l *leftovers) (undo func())
		why     string
	}{
		{"an executor record of the placement", func(l *leftovers) func() {
			p := filepath.Join(l.x.opts.StateDir, "vms", l.vm+".json")
			require.NoError(t, os.WriteFile(p, []byte(`{"binding":"`+hexs(l.b)+`","unixUID":300001}`), 0o600))
			return func() { require.NoError(t, os.Remove(p)) }
		}, ch.SkipExecutorRecord},
		{"a uid claim of the placement", func(l *leftovers) func() {
			p := filepath.Join(l.x.opts.StateDir, "uids", "300001")
			require.NoError(t, os.WriteFile(p, []byte(`{"vm":"`+l.vm+`","binding":"`+hexs(l.b)+`"}`), 0o600))
			return func() { require.NoError(t, os.Remove(p)) }
		}, ch.SkipExecutorRecord},
		{"a populated leaf", func(l *leftovers) func() {
			l.x.vmm.mu.Lock()
			l.x.vmm.procs[l.vm] = &fakeProc{pid: 9999, vm: l.vm, exited: true}
			l.x.vmm.mu.Unlock()
			return func() {
				l.x.vmm.mu.Lock()
				delete(l.x.vmm.procs, l.vm)
				l.x.vmm.mu.Unlock()
			}
		}, ch.SkipVMM},
		{"a VMM that may run (unknown)", func(l *leftovers) func() {
			l.x.vmm.mu.Lock()
			l.x.vmm.findErr = errors.New("fake: the leaf cannot be read")
			l.x.vmm.mu.Unlock()
			return func() {
				l.x.vmm.mu.Lock()
				l.x.vmm.findErr = nil
				l.x.vmm.mu.Unlock()
			}
		}, ch.SkipVMM},
		{"no tombstone of the placement", func(l *leftovers) func() {
			// The leftovers of another VM, never recorded nor deleted.
			l.vm = "vm-never"
			l.leave()
			return func() {}
		}, ch.SkipStore},
		{"a live store record (a new placement admitted)", func(l *leftovers) func() {
			l.x.admit(l.vm, rid(), kCreate, netPayload(t, oneNetwork))
			return nil
		}, ch.SkipStore},
		{"a store that does not admit operations", func(l *leftovers) func() {
			l.x.s.Journal().Quarantine(journal.LostLedgerAhead, "test")
			return nil
		}, ch.SkipStore},
		{"the VM's lock held", func(l *leftovers) func() {
			return l.x.exec.HoldVMForTest(l.vm)
		}, ch.SkipVMBusy},
		{"the agent stopping its VMs", func(l *leftovers) func() {
			l.x.exec.BeginStopForTest()
			return nil
		}, ch.SkipStopping},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			l := newLeftovers(t)
			undo := tc.breakIt(l)
			for _, it := range l.items() {
				it.VMUID = l.vm
				out, err := l.collect(it)
				require.NoError(t, err, "kind %s", it.Kind)
				assert.Equal(t, tc.why, out.Skipped, "kind %s", it.Kind)
				assert.Zero(t, out.Removed, "kind %s", it.Kind)
			}
			l.requireAllPresent(tc.name)
			if undo == nil {
				return
			}
			// The condition restored: collectable again.
			undo()
			if l.vm != "vm-never" {
				for _, it := range l.items() {
					out, err := l.collect(it)
					require.NoError(t, err)
					assert.Empty(t, out.Skipped, "kind %s once restored", it.Kind)
				}
			}
		})
	}
}

// TestCollectResidue_OnlyExactStamps: the TAP collection of a placement
// removes only TAPs whose stamp parses and names exactly the VM and that
// placement; a TAP of the VM stamped for another binding, an unstamped TAP
// under the VM's name, an UNRECORDED placement's TAP and an unparsed item
// stay.
func TestCollectResidue_OnlyExactStamps(t *testing.T) {
	l := newLeftovers(t)
	other := l.addTAP(l.vm, "net2", rid())
	unstamped := l.addTAP(l.vm, "net3", nil)
	orphan := l.addTAP("vm-z", netlife.FirstNIC, rid())

	out, err := l.collect(residue.Item{Kind: residue.KindTAP, VMUID: l.vm, Binding: l.b})
	require.NoError(t, err)
	assert.Equal(t, 2, out.Removed)
	assert.True(t, l.hasTAP(other), "a TAP stamped for another binding was removed")
	assert.True(t, l.hasTAP(unstamped), "an unstamped TAP was removed")

	// The UNRECORDED placement: no tombstone, never collected.
	s := l.x.residueSnapshot()
	require.Equal(t, residue.ClassUnrecorded, classes(s, "vm-z")[residue.KindTAP])
	out, err = l.collect(residue.Item{Kind: residue.KindTAP, VMUID: "vm-z", Binding: orphanBinding(l, orphan)})
	require.NoError(t, err)
	assert.Equal(t, ch.SkipStore, out.Skipped)
	assert.True(t, l.hasTAP(orphan))

	// An item that names no placement.
	out, err = l.collect(residue.Item{Kind: residue.KindTAP, Unparsed: true})
	require.NoError(t, err)
	assert.Equal(t, ch.SkipUnsupported, out.Skipped)
	// Kinds never collected: an executor record, a uid claim, a storage
	// binding, a store record.
	for _, k := range []providerv1.ResidueKind{residue.KindExecutorRecord, residue.KindUIDClaim, residue.KindStorageBinding,
		residue.KindStoreRecord} {
		out, err = l.collect(residue.Item{Kind: k, VMUID: l.vm, Binding: l.b})
		require.NoError(t, err)
		assert.Equal(t, ch.SkipUnsupported, out.Skipped, "kind %s", k)
	}
	assert.True(t, l.hasTAP(other) && l.hasTAP(unstamped) && l.hasTAP(orphan))
}

// orphanBinding is the binding of the TAP named name's stamp.
func orphanBinding(l *leftovers, name string) []byte {
	l.n.mu.Lock()
	defer l.n.mu.Unlock()
	return l.n.taps[name].stamp.BindingID
}

// TestCollectResidue_Shape: a runtime directory that is a symbolic link,
// and temporary files that are not regular files, are left (never
// followed).
func TestCollectResidue_Shape(t *testing.T) {
	l := newLeftovers(t)
	dir := filepath.Join(l.x.opts.RuntimeDir, l.vm)
	require.NoError(t, os.RemoveAll(dir))
	target := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(target, "keep"), []byte("x"), 0o600))
	require.NoError(t, os.Symlink(target, dir))
	tmp := filepath.Join(l.x.opts.StateDir, "vms", l.vm+".json.tmp")
	require.NoError(t, os.Remove(tmp))
	require.NoError(t, syscall.Mkfifo(tmp, 0o600))
	claim := filepath.Join(l.x.opts.StateDir, "uids", ".claim-"+l.vm)
	require.NoError(t, os.Remove(claim))
	require.NoError(t, os.Mkdir(claim, 0o700))

	out, err := l.collect(residue.Item{Kind: residue.KindRuntimeDir, VMUID: l.vm})
	require.NoError(t, err)
	assert.Equal(t, ch.SkipShape, out.Skipped)
	out, err = l.collect(residue.Item{Kind: residue.KindTempFile, VMUID: l.vm})
	require.NoError(t, err)
	assert.Equal(t, ch.SkipShape, out.Skipped)
	assert.Zero(t, out.Removed)
	for _, p := range []string{dir, tmp, claim, filepath.Join(target, "keep")} {
		_, err := os.Lstat(p)
		assert.NoError(t, err, "%s was removed", p)
	}
}

// TestCollectResidue_NewPlacementDuringCollection: a Create of a new
// placement of the same VM uid, with another binding, admitted while the old
// placement's TAPs are collected (after the store's proof, under the VM's
// lock) waits for the lock: it completes after the collection, and nothing
// of it is touched, then or by any later collection of the old placement,
// whose VM-keyed items are no longer proven.
func TestCollectResidue_NewPlacementDuringCollection(t *testing.T) {
	l := newLeftovers(t)
	x := l.x
	b2 := rid()
	pl := netPayload(t, oneNetwork)
	done := make(chan opstore.OpView, 1)
	raced := false
	racing := func(ctx context.Context, vm string, binding []byte) error {
		err := x.s.ResidueCollectIntent(ctx, vm, binding, residue.KindTAP.String())
		if !raced {
			raced = true
			ref := x.admit(l.vm, b2, kCreate, pl)
			go func() {
				v, _ := x.s.Execute(context.Background(), ref, pl)
				done <- v
			}()
		}
		return err
	}
	out, err := x.exec.CollectResidue(context.Background(), residue.Item{Kind: residue.KindTAP, VMUID: l.vm, Binding: l.b}, racing)
	require.NoError(t, err)
	assert.Equal(t, 2, out.Removed, "the old TAPs, proven before the Create was admitted, are collected")
	v := <-done
	require.Equal(t, opstore.StateCompleted, v.State, "the new placement's Create completes after the collection")
	require.NotNil(t, l.n.tap(l.vm))
	require.Equal(t, b2, l.n.tap(l.vm).stamp.BindingID, "the new placement's TAP")

	// Nothing of the old placement is proven any more: every item is left,
	// and the new placement's leaf, runtime directory, TAP and VMM stay.
	for _, it := range l.items() {
		out, err := l.collect(it)
		require.NoError(t, err)
		assert.NotEmpty(t, out.Skipped, "kind %s", it.Kind)
		assert.Zero(t, out.Removed, "kind %s", it.Kind)
	}
	assert.True(t, x.vmm.hasLeaf(l.vm), "the new placement's leaf")
	assert.DirExists(t, filepath.Join(x.opts.RuntimeDir, l.vm))
	assert.Equal(t, b2, l.n.tap(l.vm).stamp.BindingID)
	assert.True(t, x.describe(l.vm).Running)
	got := classes(x.residueSnapshot(), l.vm)
	assert.Equal(t, residue.ClassOwned, got[residue.KindTAP])
	assert.Equal(t, residue.ClassOwned, got[residue.KindVMLeaf])
}

// TestCollectResidue_InterruptedAndRetried: a removal that fails leaves the
// item for the next pass; an executor lost mid-collection (a crash) leaves
// only what is still tombstoned, which a new executor collects.
func TestCollectResidue_InterruptedAndRetried(t *testing.T) {
	l := newLeftovers(t)
	l.n.set(func(n *fakeNetwork) { n.releaseErr = errors.New("fake: the net helper did not answer") })
	_, err := l.collect(residue.Item{Kind: residue.KindTAP, VMUID: l.vm, Binding: l.b})
	require.Error(t, err)
	assert.True(t, l.hasTAP(tapName(l.vm, "net0")) && l.hasTAP(tapName(l.vm, "net1")))
	l.n.set(func(n *fakeNetwork) { n.releaseErr = nil })

	// Two items collected, then the agent is lost.
	for _, it := range l.items()[:2] {
		_, err := l.collect(it)
		require.NoError(t, err)
	}
	l.x.newExec()
	l.x.exec.AttachResidueLeaves(vmmLeaves{l.x.vmm})
	require.NoError(t, l.x.exec.AttachNetwork(l.n, "dev", netlife.Segment{}))
	got := classes(l.x.residueSnapshot(), l.vm)
	assert.Equal(t, map[providerv1.ResidueKind]providerv1.ResidueClass{residue.KindVMLeaf: residue.ClassTombstoned,
		residue.KindTempFile: residue.ClassTombstoned}, got, "only what was not collected, still tombstoned")
	for _, it := range l.items()[2:] {
		out, err := l.collect(it)
		require.NoError(t, err)
		assert.Positive(t, out.Removed, "kind %s", it.Kind)
	}
	assert.Empty(t, classes(l.x.residueSnapshot(), l.vm))
}

// TestCollectResidue_TapListOverflow: TAPs that cannot be listed in one
// answer are not collected.
func TestCollectResidue_TapListOverflow(t *testing.T) {
	// The TAPs that cannot be listed completely (more than the host
	// maximum, or a list that never held still) are not collected.
	for name, listErr := range map[string]error{"overflow": netlife.ErrListOverflow, "unstable": netlife.ErrListUnstable} {
		t.Run(name, func(t *testing.T) {
			l := newLeftovers(t)
			l.n.set(func(n *fakeNetwork) { n.listErr = listErr })
			out, err := l.collect(residue.Item{Kind: residue.KindTAP, VMUID: l.vm, Binding: l.b})
			require.NoError(t, err)
			assert.Equal(t, ch.SkipTapList, out.Skipped)
			assert.True(t, l.hasTAP(tapName(l.vm, "net0")) && l.hasTAP(tapName(l.vm, "net1")))
		})
	}
}

// TestForget_ReleasesUnlistedStampedTAPs: the Delete's forget step also
// releases a TAP stamped for the placement that the VM record does not
// list (a crash between the TAP's creation and the record's write), before
// the uid claim goes; a TAP of the VM stamped for another binding and an
// unstamped one stay. With the TAPs not listable in one answer, each of the
// VM's NIC names is released for the placement instead.
func TestForget_ReleasesUnlistedStampedTAPs(t *testing.T) {
	for _, listErr := range []error{nil, netlife.ErrListOverflow, netlife.ErrListUnstable} {
		overflow := listErr != nil
		t.Run(map[error]string{nil: "listed", netlife.ErrListOverflow: "list overflow", netlife.ErrListUnstable: "list unstable"}[listErr], func(t *testing.T) {
			x, n := newNetHx(t)
			l := &leftovers{x: x, n: n, vm: "vm-a", b: rid()}
			require.Equal(t, opstore.StateCompleted, x.run(l.vm, l.b, kCreate, netPayload(t, oneNetwork)).State)
			unlisted := l.addTAP(l.vm, "net1", l.b)
			other := l.addTAP(l.vm, "net2", rid())
			unstamped := l.addTAP(l.vm, "net3", nil)
			if overflow {
				n.set(func(n *fakeNetwork) { n.listErr = listErr })
			}
			require.Equal(t, opstore.StateCompleted, x.run(l.vm, l.b, kDelete, nil).State)
			assert.False(t, l.hasTAP(tapName(l.vm, "net0")), "the listed TAP")
			assert.False(t, l.hasTAP(unlisted), "the unlisted TAP stamped for the placement")
			assert.True(t, l.hasTAP(other), "a TAP stamped for another binding")
			assert.True(t, l.hasTAP(unstamped), "an unstamped TAP")
			assert.Zero(t, x.uidOf(l.vm), "the uid claim is released")
		})
	}
}

// TestCollectResidue_RuntimeDirOneFileSystem: a runtime directory with an
// entry on another file system (a mount inside it) is left whole; once no
// entry is, it is removed.
func TestCollectResidue_RuntimeDirOneFileSystem(t *testing.T) {
	l := newLeftovers(t)
	restore := ch.SetFileDeviceForTest(func(fi fs.FileInfo) (uint64, bool) {
		if fi.Name() == "api" {
			return 2, true
		}
		return 1, true
	})
	out, err := l.collect(residue.Item{Kind: residue.KindRuntimeDir, VMUID: l.vm})
	require.NoError(t, err)
	assert.Equal(t, ch.SkipShape, out.Skipped)
	assert.DirExists(t, filepath.Join(l.x.opts.RuntimeDir, l.vm, "api"))
	assert.FileExists(t, filepath.Join(l.x.opts.RuntimeDir, l.vm, "serial.log"))
	restore()
	out, err = l.collect(residue.Item{Kind: residue.KindRuntimeDir, VMUID: l.vm})
	require.NoError(t, err)
	assert.Equal(t, 1, out.Removed)
	assert.NoDirExists(t, filepath.Join(l.x.opts.RuntimeDir, l.vm))
}
