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

package opstore

import (
	"context"
	"fmt"

	"github.com/projectbeskar/virtrigaud/internal/agent/executor"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
	"github.com/projectbeskar/virtrigaud/internal/agent/residue"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// ResidueVM is one VM record of the store, as a residue snapshot reads it.
type ResidueVM struct {
	// VMUID is the VirtualMachine metadata.uid the record is kept under.
	VMUID string
	// Binding is the placement the record belongs to.
	Binding []byte
	// Creating is set while the placement's Create has not completed.
	Creating bool
	// ProviderUID, OwnerNamespace and OwnerName are what the record names
	// (empty when it names none).
	ProviderUID, OwnerNamespace, OwnerName string
	// BusyOpID is the operation that marks the VM busy (nil: none), and
	// BusyState its state as the store holds it (its record's, or its
	// tombstone's; 0 when the store holds neither).
	BusyOpID  []byte
	BusyState OpState
}

// ResidueView is what a residue snapshot reads of the store, in one read
// transaction: every VM record, and the VM tombstones of the VMs it was
// asked about and of every recorded VM.
type ResidueView struct {
	// VMs are the store's VM records, in key order.
	VMs []ResidueVM
	// Tombstones are, by VM UID, the bindings of the VM's tombstones.
	Tombstones map[string][][]byte
}

// ResidueView reads the store's VM records, and the VM tombstones of every
// VM UID of uids, of every recorded VM and of every VM UID also returns, in
// one read transaction; also, when set, is called first in the same
// transaction (the storage layer's bindings are read there) and returns the
// VM UIDs of what it read. It reads only: it never changes a record. It answers only
// from a store that would admit operations (ErrStoreQuarantined, ErrNotReady
// otherwise), before and after the read, like the owner-filtered listing: a
// quarantine that lands while it reads voids it.
func (s *Store) ResidueView(ctx context.Context, uids []string, also func(tx *journal.Tx) ([]string, error)) (ResidueView, error) {
	if err := s.ownerListState(); err != nil {
		return ResidueView{}, err
	}
	var out ResidueView
	err := s.j.View(ctx, func(tx *journal.Tx) error {
		out = ResidueView{Tombstones: map[string][][]byte{}}
		more := uids
		if also != nil {
			extra, err := also(tx)
			if err != nil {
				return err
			}
			more = append(append([]string(nil), uids...), extra...)
		}
		if err := tx.ForEach(bucketVMs, nil, func(_, raw []byte) error {
			vm := &pb.VMRecord{}
			if err := unmarshalRecord(raw, vm); err != nil {
				return err
			}
			rv := ResidueVM{VMUID: vm.GetVmUid(), Binding: append([]byte(nil), vm.GetBindingId()...),
				Creating:    vm.GetLifecycle() == pb.VMLifecycle_VM_LIFECYCLE_CREATING,
				ProviderUID: vm.GetProviderUid(), OwnerNamespace: vm.GetOwnerNamespace(), OwnerName: vm.GetOwnerName()}
			if len(vm.GetBusyOpId()) != 0 {
				st, err := busyState(tx, vm)
				if err != nil {
					return err
				}
				rv.BusyOpID, rv.BusyState = append([]byte(nil), vm.GetBusyOpId()...), st
			}
			out.VMs = append(out.VMs, rv)
			return nil
		}); err != nil {
			return err
		}
		seen := map[string]bool{}
		read := func(vm string) error {
			if seen[vm] || vm == "" || len(vm) > 1024 {
				return nil
			}
			seen[vm] = true
			prefix := lp(vm)
			return tx.ForEach(bucketVMTombstones, prefix, func(k, _ []byte) error {
				if b := k[len(prefix):]; len(b) == idLen {
					out.Tombstones[vm] = append(out.Tombstones[vm], append([]byte(nil), b...))
				}
				return nil
			})
		}
		for _, vm := range out.VMs {
			if err := read(vm.VMUID); err != nil {
				return err
			}
		}
		for _, vm := range more {
			if err := read(vm); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return ResidueView{}, fmt.Errorf("read the store for the residue snapshot: %w", err)
	}
	if err := s.ownerListState(); err != nil {
		return ResidueView{}, err
	}
	return out, nil
}

// busyState is the state of the operation that marks vm busy: its record's
// while it has one, otherwise its tombstone's, otherwise 0.
func busyState(tx *journal.Tx, vm *pb.VMRecord) (OpState, error) {
	key := opKey(vm.GetBusyEnrolmentId(), vm.GetBusyOpId())
	rec := &pb.OpRecord{}
	ok, err := get(tx, bucketOps, key, rec)
	if err != nil || ok {
		return rec.GetState(), err
	}
	t := &pb.Tombstone{}
	ok, err = get(tx, bucketTombstones, key, t)
	if err != nil || !ok {
		return 0, err
	}
	return t.GetState(), nil
}

// Facts are the residue facts of the store view v, the executor's scan and
// the storage layer's items (its binding records): the store's records and
// tombstones from v, every item of scan and storage. The store's operation
// states map to the answer states number for number.
func (v ResidueView) Facts(scan executor.ResidueScan, storage []residue.Item) residue.Facts {
	f := residue.Facts{Records: make(map[string]residue.StoreVM, len(v.VMs)), Tombstones: v.Tombstones,
		Populated: scan.Populated, TapListOverflow: scan.TapListOverflow}
	for _, vm := range v.VMs {
		f.Records[vm.VMUID] = residue.StoreVM{Binding: vm.Binding, Creating: vm.Creating, ProviderUID: vm.ProviderUID,
			OwnerNamespace: vm.OwnerNamespace, OwnerName: vm.OwnerName, BusyOpID: vm.BusyOpID,
			BusyState: providerv1.OperationRecordState(vm.BusyState)}
	}
	f.Items = append(append(f.Items, scan.Items...), storage...)
	return f
}

// ResidueUIDs are the VM UIDs the items name, each once, for ResidueView.
func ResidueUIDs(items ...[]residue.Item) []string {
	seen := map[string]bool{}
	var out []string
	for _, its := range items {
		for _, it := range its {
			if it.VMUID != "" && !seen[it.VMUID] {
				seen[it.VMUID] = true
				out = append(out, it.VMUID)
			}
		}
	}
	return out
}
