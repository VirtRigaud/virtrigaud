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

package cloudhypervisor

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"

	"github.com/projectbeskar/virtrigaud/internal/agent/executor"
	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/netlife"
	"github.com/projectbeskar/virtrigaud/internal/agent/residue"
)

// The reasons CollectResidue leaves an item in place.
const (
	// SkipUnsupported: an item of a kind the collection never removes (an
	// executor record, a uid claim, a storage binding, a store record), or
	// one that names no placement.
	SkipUnsupported = "unsupported"
	// SkipStopping: the agent is stopping its VMs.
	SkipStopping = "stopping"
	// SkipVMBusy: the VM's lock is held (a step or a reconcile of the VM
	// runs).
	SkipVMBusy = "vm_busy"
	// SkipExecutorRecord: the executor holds a record or a uid claim of the
	// placement (of the VM, for an item keyed by the VM UID alone), or could
	// not read them.
	SkipExecutorRecord = "executor_record"
	// SkipVMM: the VM's leaf is populated, a VMM of the VM is found, or
	// either is unknown.
	SkipVMM = "vmm"
	// SkipStore: the store did not prove the placement deleted.
	SkipStore = "store"
	// SkipShape: the item is not of the shape the executor makes (a runtime
	// directory that is not a directory, a temporary file that is not a
	// regular file).
	SkipShape = "shape"
	// SkipTapList: the TAPs could not be listed in one answer.
	SkipTapList = "tap_list"
)

var _ executor.ResidueCollector = (*Executor)(nil)

// CollectResidue implements executor.ResidueCollector. It collects a TAP
// (and so its filter chain, which the net helper removes with it), a VM
// leaf, a runtime directory and the executor's temporary files; it never
// removes an executor record, a uid claim, a storage binding or anything a
// store record names.
//
// Under the VM's lock, taken only when it is free, it reads again, in this
// order, and leaves the item at the first condition that does not hold or
// cannot be read:
//  1. the executor holds no record and no uid claim of the item's placement
//     (of the VM at all, for an item keyed by the VM UID alone);
//  2. the VM's leaf is absent or empty, and no VMM of the VM is found;
//  3. proof: the store's VM tombstone of the placement, and no store record
//     of the VM, committed with the intent audit record (no removal when
//     either fails).
//
// Then it removes the item: every TAP whose stamp parses and names exactly
// the VM and the item's binding, under the name the stamp's VM and NIC
// derive (the net helper checks the stamp again); the leaf (the VMM helper
// refuses it while a process lives in it); the runtime directory when it is
// a directory, not followed through a symbolic link; a temporary file when
// it is a regular file. A missing item is success.
func (e *Executor) CollectResidue(ctx context.Context, it residue.Item, proof executor.ResidueProof) (executor.ResidueOutcome, error) {
	skip := func(why string) (executor.ResidueOutcome, error) { return executor.ResidueOutcome{Skipped: why}, nil }
	vm := it.VMUID
	if it.Unparsed || !vmUIDRE.MatchString(vm) || proof == nil {
		return skip(SkipUnsupported)
	}
	switch it.Kind {
	case residue.KindTAP, residue.KindFilterChain:
		if len(it.Binding) != netlife.IDLen {
			return skip(SkipUnsupported)
		}
	case residue.KindVMLeaf, residue.KindRuntimeDir, residue.KindTempFile:
		if it.Binding != nil {
			return skip(SkipUnsupported)
		}
	default:
		return skip(SkipUnsupported)
	}
	if e.stopping.Load() {
		return skip(SkipStopping)
	}
	release, ok := e.vmLocks.acquire(ctx, vm, true)
	if !ok && !guard.Off(guard.ResidueCollectVMLock) {
		return skip(SkipVMBusy)
	}
	if ok {
		defer release()
	}
	// A removal changes what a residue scan lists.
	e.mutated()
	defer e.mutated()
	if e.residueHeld(vm, it.Binding) && !guard.Off(guard.ResidueCollectNoExecutorClaim) {
		return skip(SkipExecutorRecord)
	}
	leaf, running := e.residueVMM(ctx, vm)
	if running && !guard.Off(guard.ResidueCollectNoVMM) {
		return skip(SkipVMM)
	}
	if err := proof(ctx, vm, it.Binding); err != nil {
		return skip(SkipStore)
	}
	switch it.Kind {
	case residue.KindTAP, residue.KindFilterChain:
		n, overflow, err := e.releaseStampedTAPs(ctx, vm, it.Binding, false)
		if overflow {
			return skip(SkipTapList)
		}
		return executor.ResidueOutcome{Removed: n}, err
	case residue.KindVMLeaf:
		if !leaf {
			return executor.ResidueOutcome{}, nil
		}
		v, err := e.vmmOnly()
		if err != nil {
			return executor.ResidueOutcome{}, err
		}
		if err := v.Remove(ctx, vm); err != nil {
			return executor.ResidueOutcome{}, fmt.Errorf("cloudhypervisor: remove the VM leaf: %w", err)
		}
		return executor.ResidueOutcome{Removed: 1}, nil
	case residue.KindRuntimeDir:
		return e.removeRuntimeDir(vm)
	default: // residue.KindTempFile
		return e.rec.removeTemps(vm)
	}
}

// residueHeld reports whether the executor holds a record or a uid claim of
// vm's placement binding (binding nil: of vm at all), or cannot tell.
func (e *Executor) residueHeld(vm string, binding []byte) bool {
	b := hex.EncodeToString(binding)
	rec, ok, err := e.rec.read(vm)
	if err != nil || (ok && (binding == nil || rec.Binding == b)) {
		return true
	}
	_, c, ok, err := e.rec.claimOf(vm)
	return err != nil || (ok && (binding == nil || c.Binding == b))
}

// residueVMM reads vm's leaf: whether it exists (leaf), and whether it may
// run a VMM (running: populated, a VMM found, or either unknown).
func (e *Executor) residueVMM(ctx context.Context, vm string) (leaf, running bool) {
	e.mu.Lock()
	leaves := e.leaves
	e.mu.Unlock()
	v, err := e.vmmOnly()
	if leaves == nil || err != nil {
		return false, true
	}
	all, err := leaves.VMLeaves(ctx)
	if err != nil {
		return false, true
	}
	populated, leaf := all[vm]
	if populated {
		return leaf, true
	}
	// No claim is held (residueHeld): any process in the leaf is unknown,
	// never "not found".
	_, found, err := v.Find(ctx, vm, 0)
	return leaf, err != nil || found
}

// removeRuntimeDir removes vm's runtime directory when it is a directory;
// a symbolic link or another object of its name is left.
func (e *Executor) removeRuntimeDir(vm string) (executor.ResidueOutcome, error) {
	dir, _, _, err := e.paths(vm)
	if err != nil {
		return executor.ResidueOutcome{Skipped: SkipUnsupported}, nil
	}
	fi, err := os.Lstat(dir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return executor.ResidueOutcome{}, nil
	case err != nil:
		return executor.ResidueOutcome{}, fmt.Errorf("cloudhypervisor: read the runtime directory: %w", err)
	case !fi.IsDir() && !guard.Off(guard.ResidueCollectShape):
		return executor.ResidueOutcome{Skipped: SkipShape}, nil
	}
	// Never across a mount: every entry must be on the directory's own
	// file system (an entry mounted over is left, and so is the directory).
	if one, err := oneFileSystem(dir); err != nil {
		return executor.ResidueOutcome{}, err
	} else if !one && !guard.Off(guard.ResidueCollectShape) {
		return executor.ResidueOutcome{Skipped: SkipShape}, nil
	}
	// RemoveAll never follows a symbolic link it finds inside.
	if err := os.RemoveAll(dir); err != nil {
		return executor.ResidueOutcome{}, fmt.Errorf("cloudhypervisor: remove the runtime directory: %w", err)
	}
	e.dropOutputs(vm)
	return executor.ResidueOutcome{Removed: 1}, nil
}

// fileDevice is the device of the file system a file is on (tests replace
// it: a mount cannot be made without privileges).
var fileDevice = func(fi fs.FileInfo) (uint64, bool) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return st.Dev, true
}

// oneFileSystem reports whether dir and every entry below it (read without
// following a symbolic link, at most maxResidueEntries) are on dir's file
// system; more entries than that are not checked, so they answer false.
func oneFileSystem(dir string) (bool, error) {
	dev := fileDevice
	root, err := os.Lstat(dir)
	if err != nil {
		return false, fmt.Errorf("cloudhypervisor: read the runtime directory: %w", err)
	}
	want, ok := dev(root)
	if !ok {
		return false, nil
	}
	one, n := true, 0
	err = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if n++; n > maxResidueEntries {
			one = false
			return filepath.SkipAll
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		if got, ok := dev(fi); !ok || got != want {
			one = false
			return filepath.SkipAll
		}
		return nil
	})
	if err != nil {
		return false, fmt.Errorf("cloudhypervisor: read the runtime directory: %w", err)
	}
	return one, nil
}

// removeTemps removes vm's temporary files (a VM record's "<vm>.json.tmp",
// a uid claim's ".claim-<vm>") that are regular files; anything else of
// their names is left.
func (r *records) removeTemps(vm string) (executor.ResidueOutcome, error) {
	var out executor.ResidueOutcome
	for _, p := range []string{filepath.Join(r.dir, vmsDir, vm+recordExt+tmpSuffix), filepath.Join(r.dir, uidsDir, claimLink+vm)} {
		fi, err := os.Lstat(p)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			continue
		case err != nil:
			return out, fmt.Errorf("cloudhypervisor: read a temporary file: %w", err)
		case !fi.Mode().IsRegular() && !guard.Off(guard.ResidueCollectShape):
			out.Skipped = SkipShape
			continue
		}
		if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return out, fmt.Errorf("cloudhypervisor: remove a temporary file: %w", err)
		}
		if err := syncDir(filepath.Dir(p)); err != nil {
			return out, err
		}
		out.Removed++
	}
	return out, nil
}

// releaseStampedTAPs releases every TAP whose stamp parses and names
// exactly vm and binding, under the name its stamp's VM and NIC derive
// (the net helper checks the stamp again at the release); n counts them.
// With no network backend there is no TAP. A list that overflows one answer
// lists nothing (overflow); with probe, each of the VM's NIC names
// (netlife.NICName below MaxNICs) is then released for the placement
// instead, which the net helper refuses for a TAP stamped otherwise
// (netlife.ErrConflict: that TAP is left).
func (e *Executor) releaseStampedTAPs(ctx context.Context, vm string, binding []byte, probe bool) (n int, overflow bool, err error) {
	b := e.network()
	if b == nil {
		return 0, false, nil
	}
	obs, err := b.List(ctx)
	switch {
	case errors.Is(err, netlife.ErrListOverflow) && probe:
		for i := 0; i < MaxNICs; i++ {
			err := b.Release(ctx, netlife.AttachmentID{VMUID: vm, NIC: netlife.NICName(i)}, binding)
			if err != nil && !errors.Is(err, netlife.ErrConflict) {
				return n, true, fmt.Errorf("cloudhypervisor: release NIC %s: %w", netlife.NICName(i), err)
			}
		}
		return n, true, nil
	case errors.Is(err, netlife.ErrListOverflow):
		return 0, true, nil
	case err != nil:
		return 0, false, fmt.Errorf("cloudhypervisor: list the TAPs: %w", err)
	}
	var errs []error
	for _, o := range obs {
		s, perr := netlife.ParseStamp(o.Stamp)
		if perr != nil {
			continue
		}
		if (s.VMUID != vm || !bytes.Equal(s.BindingID, binding)) && !guard.Off(guard.ResidueStampExact) {
			continue
		}
		if name, nerr := netlife.TapName(s.ID()); nerr != nil || name != o.TapName {
			continue
		}
		if err := b.Release(ctx, s.ID(), s.BindingID); err != nil {
			errs = append(errs, fmt.Errorf("cloudhypervisor: release NIC %s: %w", s.NIC, err))
			continue
		}
		n++
	}
	return n, false, errors.Join(errs...)
}
