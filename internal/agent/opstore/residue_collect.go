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
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
)

// The residue collection's audit.
const (
	// EventResidueCollectIntent is the audit event the agent writes before
	// it removes one item of tombstoned residue, with the proof (the VM
	// tombstone's Delete and its terminal position); nothing is removed
	// unless it was committed.
	EventResidueCollectIntent = "residue_collect_intent"
	// EventResidueCollected is the audit event of one item of tombstoned
	// residue the agent removed.
	EventResidueCollected = "residue_collected"
	// ResidueActor is the audit actor of the residue collection.
	ResidueActor = "agent/residue"
)

// Errors of the residue proof: the placement is not proven deleted, and its
// residue is left in place.
var (
	// ErrResidueNotTombstoned: the store holds no VM tombstone of the
	// placement (of the VM, for an item keyed by the VM UID alone).
	ErrResidueNotTombstoned = errors.New("the store holds no VM tombstone of the placement")
	// ErrResidueLiveRecord: the store holds a VM record of the VM.
	ErrResidueLiveRecord = errors.New("the store holds a VM record of the VM")
)

// residueTomb is the VM tombstone a residue proof rests on.
type residueTomb struct {
	binding []byte
	t       *pb.VMTombstone
}

// residueProof is the residue proof of the placement (vm, binding) in tx:
// the store holds the placement's VM tombstone (binding nil: any VM
// tombstone of vm, the latest Delete's is returned), and no VM record of vm
// at all. A record whose own placement is tombstoned is not a state the
// store writes, so it is refused like any other: fail closed.
func residueProof(tx *journal.Tx, vm string, binding []byte) (residueTomb, error) {
	if vm == "" || len(vm) > 1024 || (binding != nil && len(binding) != idLen) {
		return residueTomb{}, fmt.Errorf("%w: a malformed placement", ErrResidueNotTombstoned)
	}
	prefix := lp(vm)
	var best residueTomb
	found := false
	if err := tx.ForEach(bucketVMTombstones, prefix, func(k, raw []byte) error {
		b := k[len(prefix):]
		if len(b) != idLen || (binding != nil && !bytes.Equal(b, binding)) {
			return nil
		}
		t := &pb.VMTombstone{}
		if err := unmarshalRecord(raw, t); err != nil {
			return err
		}
		if !found || t.GetTerminalSeq() > best.t.GetTerminalSeq() {
			best, found = residueTomb{binding: append([]byte(nil), b...), t: t}, true
		}
		return nil
	}); err != nil {
		return residueTomb{}, err
	}
	if !found && !guard.Off(guard.ResidueCollectTombstone) {
		return residueTomb{}, ErrResidueNotTombstoned
	}
	if !found {
		best = residueTomb{binding: binding, t: &pb.VMTombstone{}}
	}
	ok, err := has(tx, bucketVMs, []byte(vm))
	if err != nil {
		return residueTomb{}, err
	}
	if ok && !guard.Off(guard.ResidueCollectNoLiveRecord) {
		return residueTomb{}, ErrResidueLiveRecord
	}
	return best, nil
}

// ResidueTombstoned proves, from the store alone and reading only, that the
// residue of the placement (vm, binding) is the store's to collect: in one
// read transaction, the store holds the placement's VM tombstone (with
// binding nil, for an item keyed by the VM UID alone: a VM tombstone of vm
// of any binding), and no VM record of vm. Only a completed Delete writes a
// VM tombstone, and no rollback writes the record again. It answers only
// from a store that would admit operations (ErrStoreQuarantined,
// ErrNotReady otherwise), before and after the read, so a quarantine or a
// re-enrolment freeze that lands while it reads voids the proof. Any error
// leaves the residue. ResidueCollectIntent is the same proof, recorded.
func (s *Store) ResidueTombstoned(ctx context.Context, vm string, binding []byte) error {
	if err := s.ResidueReady(); err != nil && !guard.Off(guard.ResidueCollectStoreReady) {
		return err
	}
	err := s.j.View(ctx, func(tx *journal.Tx) error {
		_, err := residueProof(tx, vm, binding)
		return err
	})
	if err != nil {
		return fmt.Errorf("residue proof: %w", err)
	}
	if err := s.ResidueReady(); err != nil && !guard.Off(guard.ResidueCollectStoreReady) {
		return err
	}
	return nil
}

// ResidueCollectIntent is the residue proof of ResidueTombstoned and its
// record, in one write transaction: when the proof holds, it commits the
// audit event EventResidueCollectIntent (kind, VM UID, binding, and the
// proof: the VM tombstone's Delete op_id, enrolment and terminal position)
// before anything is removed. Any error (the proof, the write, a store that
// does not admit operations before the transaction or after its commit)
// means the item must not be removed.
//
// The executor calls it under the VM's lock, immediately before it removes
// an item: a step of a new placement of vm (a Create admitted after this
// transaction) waits for that lock.
func (s *Store) ResidueCollectIntent(ctx context.Context, vm string, binding []byte, kind string) error {
	if err := s.ResidueReady(); err != nil && !guard.Off(guard.ResidueCollectStoreReady) {
		return err
	}
	buf := s.newAuditBuf()
	s.mu.Lock()
	_, err := s.j.Update(ctx, func(tx *journal.Tx) error {
		tomb, err := residueProof(tx, vm, binding)
		if err != nil {
			return err
		}
		if guard.Off(guard.ResidueCollectIntent) {
			return nil
		}
		reason := fmt.Sprintf("%s binding=%s delete_op=%s terminal_seq=%d", kind, hex.EncodeToString(tomb.binding),
			hex.EncodeToString(tomb.t.GetDeleteOpId()), tomb.t.GetTerminalSeq())
		return buf.write(tx, AuditEvent{Event: EventResidueCollectIntent, VMUID: vm, Actor: ResidueActor, Reason: reason,
			Ref: OpRef{EnrolmentID: tomb.t.GetEnrolmentId(), OpID: tomb.t.GetDeleteOpId()}})
	})
	s.mu.Unlock()
	s.settle(buf, err)
	if err != nil {
		return fmt.Errorf("residue collection intent: %w", err)
	}
	if err := s.ResidueReady(); err != nil && !guard.Off(guard.ResidueCollectStoreReady) {
		return err
	}
	return nil
}

// ResidueReady reports whether the store would admit operations now: nil,
// or ErrStoreQuarantined, or ErrNotReady (recovery has not run, the
// journal's continuity is not established, or a re-enrolment freeze is
// incomplete). No residue is collected otherwise.
func (s *Store) ResidueReady() error { return s.ownerListState() }

// RecordResidueCollected writes the audit event of one item of tombstoned
// residue the agent removed: its kind (kind), its VM and its placement's
// binding (binding, nil for an item keyed by the VM UID alone), and how
// many it removed (n); never a path, a TAP name or an address.
func (s *Store) RecordResidueCollected(ctx context.Context, vm string, binding []byte, kind string, n int) error {
	reason := fmt.Sprintf("%s removed=%d", kind, n)
	if binding != nil {
		reason += " binding=" + hex.EncodeToString(binding)
	}
	buf := s.newAuditBuf()
	s.mu.Lock()
	_, err := s.j.Update(ctx, func(tx *journal.Tx) error {
		return buf.write(tx, AuditEvent{Event: EventResidueCollected, VMUID: vm, Actor: ResidueActor, Reason: reason})
	})
	s.mu.Unlock()
	s.settle(buf, err)
	if err != nil {
		return fmt.Errorf("audit the residue collection: %w", err)
	}
	return nil
}
