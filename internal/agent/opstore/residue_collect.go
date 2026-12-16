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
	// EventResidueCollected is the audit event of one item of tombstoned
	// residue the agent removed.
	EventResidueCollected = "residue_collected"
	// ResidueActor is the audit actor of the residue collection.
	ResidueActor = "agent/residue"
)

// Errors of ResidueTombstoned: the placement is not proven deleted, and its
// residue is left in place.
var (
	// ErrResidueNotTombstoned: the store holds no VM tombstone of the
	// placement (of the VM, for an item keyed by the VM UID alone).
	ErrResidueNotTombstoned = errors.New("the store holds no VM tombstone of the placement")
	// ErrResidueLiveRecord: the store holds a VM record of the VM whose own
	// placement is not tombstoned.
	ErrResidueLiveRecord = errors.New("the store holds a live VM record of the VM")
)

// ResidueTombstoned proves, from the store alone, that the residue of the
// placement (vm, binding) is the store's to collect: in one read
// transaction, the store holds the placement's VM tombstone (with binding
// nil, for an item keyed by the VM UID alone: a VM tombstone of vm of any
// binding), and no live VM record of vm (none, or one whose own placement
// is tombstoned). Only a completed Delete writes a VM tombstone, and no
// rollback writes the record again. It answers only from a store that
// would admit operations (ErrStoreQuarantined, ErrNotReady otherwise),
// before and after the read, so a quarantine or a re-enrolment freeze that
// lands while it reads voids the proof. Any error leaves the residue.
//
// The executor calls it under the VM's lock, immediately before it removes
// an item: a step of a new placement of vm (a Create admitted after this
// read) waits for that lock.
func (s *Store) ResidueTombstoned(ctx context.Context, vm string, binding []byte) error {
	if err := s.ResidueReady(); err != nil && !guard.Off(guard.ResidueCollectStoreReady) {
		return err
	}
	if vm == "" || len(vm) > 1024 || (binding != nil && len(binding) != idLen) {
		return fmt.Errorf("residue proof: %w: a malformed placement", ErrResidueNotTombstoned)
	}
	err := s.j.View(ctx, func(tx *journal.Tx) error {
		prefix := lp(vm)
		var tombs [][]byte
		if err := tx.ForEach(bucketVMTombstones, prefix, func(k, _ []byte) error {
			if b := k[len(prefix):]; len(b) == idLen {
				tombs = append(tombs, append([]byte(nil), b...))
			}
			return nil
		}); err != nil {
			return err
		}
		has := func(b []byte) bool {
			for _, t := range tombs {
				if bytes.Equal(t, b) {
					return true
				}
			}
			return false
		}
		if !guard.Off(guard.ResidueCollectTombstone) {
			if binding == nil && len(tombs) == 0 {
				return ErrResidueNotTombstoned
			}
			if binding != nil && !has(binding) {
				return ErrResidueNotTombstoned
			}
		}
		rec := &pb.VMRecord{}
		ok, err := get(tx, bucketVMs, []byte(vm), rec)
		if err != nil {
			return err
		}
		if ok && !has(rec.GetBindingId()) && !guard.Off(guard.ResidueCollectNoLiveRecord) {
			return ErrResidueLiveRecord
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("residue proof: %w", err)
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
