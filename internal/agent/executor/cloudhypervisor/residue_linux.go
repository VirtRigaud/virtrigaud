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
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/projectbeskar/virtrigaud/internal/agent/executor"
	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/netlife"
	"github.com/projectbeskar/virtrigaud/internal/agent/residue"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// LeafLister lists the VM leaves of the host's VM scope, each with whether
// it is populated, from the agent's own read of the scope. Any error is
// unknown, never "no leaf". *vmmfence.Scope satisfies it.
type LeafLister interface {
	VMLeaves(ctx context.Context) (map[string]bool, error)
}

// maxResidueEntries bounds the entries one residue scan reads from each of
// the executor's directories: a directory with more fails the scan (the
// report is then NOT_MEASURED), so a flood of entries cannot make the scan
// unbounded.
const maxResidueEntries = 16384

// AttachResidueLeaves gives the executor the reader of the VM scope's leaves
// its residue scans list (ResidueScan refuses to scan without one: whether
// a VMM runs would be unknown).
func (e *Executor) AttachResidueLeaves(l LeafLister) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.leaves = l
}

// MutationSeq implements executor.ResidueScanner: the actions so far that
// may change what a scan lists (mutated). A lock taken only to read (the
// network reconcile's try-lock of a VM with nothing to do, an inspection)
// does not count, so a host's periodic reads never starve the snapshot.
func (e *Executor) MutationSeq() uint64 {
	if guard.Off(guard.ResidueMutationCounter) {
		return e.vmLocks.steps.Load()
	}
	return e.mutations.Load()
}

// mutated counts one action that may change what a residue scan lists.
func (e *Executor) mutated() { e.mutations.Add(1) }

// planChanges reports whether a network reconcile plan makes a TAP again or
// releases one (what a residue scan lists changes).
func planChanges(p netlife.ReconcilePlan) bool {
	for _, a := range p.Actions {
		switch a.Kind {
		case netlife.ActRecreate, netlife.ActRelease, netlife.ActForget:
			return true
		}
	}
	return false
}

var _ executor.ResidueScanner = (*Executor)(nil)

// ResidueScan implements executor.ResidueScanner. It lists, reading only and
// without any VM's lock:
//   - the VM records (vms/<vm>.json) and the uid claims (uids/<uid>), each
//     keyed by its VM UID and binding; a record or claim whose content does
//     not name a placement is listed as unparsed;
//   - the temporary files a write leaves while it runs or a crash leaves
//     (vms/<vm>.json.tmp, uids/.claim-<vm>), keyed by VM UID;
//   - the runtime directories (<runtimeDir>/<vm>), keyed by VM UID;
//   - the VM leaves of the scope, keyed by VM UID, and which are populated;
//   - the TAPs of the agent's shape, keyed by their stamp's VM UID and
//     binding (unparsed when the stamp does not parse), and, for each TAP
//     with an anti-spoofing filter, its filter chain. A TAP list that
//     overflows one answer reports the overflow and no TAP.
//
// Names of any other shape are not the executor's and are not listed. Any
// read error fails the scan.
func (e *Executor) ResidueScan(ctx context.Context) (executor.ResidueScan, error) {
	e.mu.Lock()
	leaves := e.leaves
	e.mu.Unlock()
	if leaves == nil {
		return executor.ResidueScan{}, errors.New("cloudhypervisor: no leaf reader is attached for the residue scan")
	}
	var out executor.ResidueScan
	recs, err := e.rec.residueItems()
	if err != nil {
		return executor.ResidueScan{}, err
	}
	out.Items = append(out.Items, recs...)
	dirs, err := e.runtimeDirs()
	if err != nil {
		return executor.ResidueScan{}, err
	}
	out.Items = append(out.Items, dirs...)
	populated, err := leaves.VMLeaves(ctx)
	if err != nil {
		return executor.ResidueScan{}, fmt.Errorf("cloudhypervisor: list the VM leaves: %w", err)
	}
	out.Populated = map[string]bool{}
	for vm, p := range populated {
		out.Items = append(out.Items, residue.Item{Kind: residue.KindVMLeaf, VMUID: vm})
		if p {
			out.Populated[vm] = true
		}
	}
	if b := e.network(); b != nil {
		obs, err := b.List(ctx)
		switch {
		case errors.Is(err, netlife.ErrListOverflow):
			// A truncated list names no TAP: none is counted.
			out.TapListOverflow, obs = true, nil
		case err != nil:
			return executor.ResidueScan{}, fmt.Errorf("cloudhypervisor: list the TAPs: %w", err)
		}
		for _, o := range obs {
			it := residue.Item{Kind: residue.KindTAP, Unparsed: true}
			if s, perr := netlife.ParseStamp(o.Stamp); perr == nil && vmUIDRE.MatchString(s.VMUID) {
				it = residue.Item{Kind: residue.KindTAP, VMUID: s.VMUID, Binding: append([]byte(nil), s.BindingID...)}
			}
			out.Items = append(out.Items, it)
			if o.Filter != nil {
				chain := it
				chain.Kind = residue.KindFilterChain
				out.Items = append(out.Items, chain)
			}
		}
	}
	return out, nil
}

// residueItem is the item of kind keyed by vm and the hexadecimal binding
// hb: unparsed when either is malformed.
func residueItem(kind providerv1.ResidueKind, vm, hb string) residue.Item {
	b, err := hex.DecodeString(hb)
	if err != nil || len(b) != netlife.IDLen || !vmUIDRE.MatchString(vm) {
		return residue.Item{Kind: kind, Unparsed: true}
	}
	return residue.Item{Kind: kind, VMUID: vm, Binding: b}
}

// readNames lists dir's entry names, at most maxResidueEntries.
func readNames(dir string) ([]os.DirEntry, error) {
	f, err := os.Open(dir) // #nosec G304 -- one of the executor's own directories
	if err != nil {
		return nil, fmt.Errorf("cloudhypervisor: open %s: %w", filepath.Base(dir), err)
	}
	defer func() { _ = f.Close() }()
	entries, err := f.ReadDir(maxResidueEntries + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("cloudhypervisor: list %s: %w", filepath.Base(dir), err)
	}
	if len(entries) > maxResidueEntries {
		return nil, fmt.Errorf("cloudhypervisor: %s has more than %d entries", filepath.Base(dir), maxResidueEntries)
	}
	return entries, nil
}

// residueItems lists the VM records, the uid claims and the temporary files
// of both directories.
func (r *records) residueItems() ([]residue.Item, error) {
	var out []residue.Item
	vms, err := readNames(filepath.Join(r.dir, vmsDir))
	if err != nil {
		return nil, err
	}
	for _, en := range vms {
		name := en.Name()
		if vm, ok := strings.CutSuffix(name, recordExt+tmpSuffix); ok && vmUIDRE.MatchString(vm) && en.Type().IsRegular() {
			out = append(out, residue.Item{Kind: residue.KindTempFile, VMUID: vm})
			continue
		}
		vm, ok := strings.CutSuffix(name, recordExt)
		if !ok || !vmUIDRE.MatchString(vm) {
			continue
		}
		if !en.Type().IsRegular() {
			// Not a record the executor wrote (a FIFO would block the
			// open): listed, never opened.
			out = append(out, residue.Item{Kind: residue.KindExecutorRecord, Unparsed: true})
			continue
		}
		rec, found, err := r.read(vm)
		if err != nil {
			// A record that does not decode names no placement.
			out = append(out, residue.Item{Kind: residue.KindExecutorRecord, Unparsed: true})
			continue
		}
		if found {
			out = append(out, residueItem(residue.KindExecutorRecord, vm, rec.Binding))
		}
	}
	uids, err := readNames(filepath.Join(r.dir, uidsDir))
	if err != nil {
		return nil, err
	}
	for _, en := range uids {
		name := en.Name()
		if vm, ok := strings.CutPrefix(name, claimLink); ok && vmUIDRE.MatchString(vm) && en.Type().IsRegular() {
			out = append(out, residue.Item{Kind: residue.KindTempFile, VMUID: vm})
			continue
		}
		if _, err := strconv.ParseUint(name, 10, 32); err != nil {
			continue
		}
		if !en.Type().IsRegular() {
			out = append(out, residue.Item{Kind: residue.KindUIDClaim, Unparsed: true})
			continue
		}
		c, found, err := readJSON[uidClaim](filepath.Join(r.dir, uidsDir, name))
		if err != nil {
			out = append(out, residue.Item{Kind: residue.KindUIDClaim, Unparsed: true})
			continue
		}
		if found {
			out = append(out, residueItem(residue.KindUIDClaim, c.VM, c.Binding))
		}
	}
	return out, nil
}

// runtimeDirs lists the runtime directories, named by VM UID.
func (e *Executor) runtimeDirs() ([]residue.Item, error) {
	entries, err := readNames(e.o.RuntimeDir)
	if err != nil {
		return nil, err
	}
	var out []residue.Item
	for _, en := range entries {
		if en.IsDir() && vmUIDRE.MatchString(en.Name()) {
			out = append(out, residue.Item{Kind: residue.KindRuntimeDir, VMUID: en.Name()})
		}
	}
	return out, nil
}
