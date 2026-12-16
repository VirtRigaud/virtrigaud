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

// Package residue classifies what a per-host agent holds for VM placements
// against its operation store, and builds the read-only residue report the
// agent signs into its host answer.
//
// A snapshot is a set of facts: the store's VM records and VM tombstones,
// and the items the executor and the storage layer hold (executor records,
// uid claims, VM leaves, runtime directories, storage bindings, TAPs and
// their filter chains, executor temporary files). Classify puts every item
// in exactly one class, by a pure function of the facts:
//
//   - OWNED: the store holds a VM record of the item's VM, and the item is
//     of that record's placement (or keyed by the VM UID alone);
//   - TOMBSTONED: every one of these holds: the store holds a VM tombstone
//     of the item's placement (any tombstone of the VM, for an item keyed by
//     the VM UID alone); no live store VM record of the VM exists (none, or
//     one whose own placement is tombstoned); no executor record or uid
//     claim names the item's placement (any placement of the VM, for an
//     item keyed by the VM UID alone); the VM has no populated leaf; and the
//     item's stamp, when it has one, parsed;
//   - UNRECORDED: the item names a placement (VM UID and binding) of a VM
//     the store holds no record of, and the store holds no tombstone of that
//     placement;
//   - INCONSISTENT: anything else.
//
// Nothing here removes anything: the report is evidence and a discovery
// tool. It names placements by VM UID and binding, and owners only by the
// namespace and name the store recorded; never a path, a TAP name, an
// address, a MAC or error text.
package residue

import (
	"bytes"
	"sort"

	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// The classes and kinds, as the report carries them.
const (
	// ClassOwned is RESIDUE_CLASS_OWNED.
	ClassOwned = providerv1.ResidueClass_RESIDUE_CLASS_OWNED
	// ClassTombstoned is RESIDUE_CLASS_TOMBSTONED.
	ClassTombstoned = providerv1.ResidueClass_RESIDUE_CLASS_TOMBSTONED
	// ClassUnrecorded is RESIDUE_CLASS_UNRECORDED.
	ClassUnrecorded = providerv1.ResidueClass_RESIDUE_CLASS_UNRECORDED
	// ClassInconsistent is RESIDUE_CLASS_INCONSISTENT.
	ClassInconsistent = providerv1.ResidueClass_RESIDUE_CLASS_INCONSISTENT

	// KindStoreRecord is RESIDUE_KIND_STORE_RECORD.
	KindStoreRecord = providerv1.ResidueKind_RESIDUE_KIND_STORE_RECORD
	// KindExecutorRecord is RESIDUE_KIND_EXECUTOR_RECORD.
	KindExecutorRecord = providerv1.ResidueKind_RESIDUE_KIND_EXECUTOR_RECORD
	// KindUIDClaim is RESIDUE_KIND_UID_CLAIM.
	KindUIDClaim = providerv1.ResidueKind_RESIDUE_KIND_UID_CLAIM
	// KindVMLeaf is RESIDUE_KIND_VM_LEAF.
	KindVMLeaf = providerv1.ResidueKind_RESIDUE_KIND_VM_LEAF
	// KindRuntimeDir is RESIDUE_KIND_RUNTIME_DIR.
	KindRuntimeDir = providerv1.ResidueKind_RESIDUE_KIND_RUNTIME_DIR
	// KindStorageBinding is RESIDUE_KIND_STORAGE_BINDING.
	KindStorageBinding = providerv1.ResidueKind_RESIDUE_KIND_STORAGE_BINDING
	// KindTAP is RESIDUE_KIND_TAP.
	KindTAP = providerv1.ResidueKind_RESIDUE_KIND_TAP
	// KindFilterChain is RESIDUE_KIND_FILTER_CHAIN.
	KindFilterChain = providerv1.ResidueKind_RESIDUE_KIND_FILTER_CHAIN
	// KindTempFile is RESIDUE_KIND_TEMP_FILE.
	KindTempFile = providerv1.ResidueKind_RESIDUE_KIND_TEMP_FILE
)

// Classes lists every class, in wire order.
var Classes = []providerv1.ResidueClass{ClassOwned, ClassTombstoned, ClassUnrecorded, ClassInconsistent}

// Kinds lists every kind, in wire order.
var Kinds = []providerv1.ResidueKind{KindStoreRecord, KindExecutorRecord, KindUIDClaim, KindVMLeaf, KindRuntimeDir,
	KindStorageBinding, KindTAP, KindFilterChain, KindTempFile}

// Item is one thing the host holds for a VM placement.
type Item struct {
	// Kind is the item's kind (never KindStoreRecord: Classify makes those
	// items from Facts.Records itself).
	Kind providerv1.ResidueKind
	// VMUID is the VM UID the item is keyed by; empty when Unparsed.
	VMUID string
	// Binding is the item's 16-byte placement binding; nil for an item
	// keyed by the VM UID alone (a leaf, a runtime directory, a temporary
	// file).
	Binding []byte
	// Unparsed marks an item of the agent's shape whose stamp does not parse
	// (a TAP with no stamp, or one outside its grammar): it names no
	// placement.
	Unparsed bool
}

// StoreVM is the operation store's VM record of one VM.
type StoreVM struct {
	// Binding is the placement the record belongs to.
	Binding []byte
	// Creating is set while the placement's Create has not completed.
	Creating bool
	// ProviderUID, OwnerNamespace and OwnerName are the Provider and owner
	// the record names (empty when it names none).
	ProviderUID, OwnerNamespace, OwnerName string
	// BusyOpID is the operation that holds the VM (nil: none), and
	// BusyState its state.
	BusyOpID  []byte
	BusyState providerv1.OperationRecordState
}

// Facts are the facts of one snapshot.
type Facts struct {
	// Records are the store's VM records, by VM UID.
	Records map[string]StoreVM
	// Tombstones are the bindings the store holds a VM tombstone of, by VM
	// UID (only for the VM UIDs the snapshot names; others are not needed).
	Tombstones map[string][][]byte
	// Items are the executor's and the storage layer's items.
	Items []Item
	// Populated are the VM UIDs whose leaf is populated (a VMM of the VM
	// runs).
	Populated map[string]bool
	// TapListOverflow reports that the TAPs could not be listed in one
	// answer: Items then holds no TAP and no filter chain.
	TapListOverflow bool
}

// Classified is one item with its class.
type Classified struct {
	Item
	// Class is the item's class.
	Class providerv1.ResidueClass
}

// Snapshot is the classification of one set of facts.
type Snapshot struct {
	// Items are every item with its class, the store records first (as
	// items of KindStoreRecord), then Facts.Items in order.
	Items []Classified
	// Placements are the placements the items name, sorted by VM UID then
	// binding.
	Placements []*providerv1.ResiduePlacement
	// TapListOverflow is Facts.TapListOverflow.
	TapListOverflow bool
}

// Count returns the number of items of class and kind.
func (s Snapshot) Count(class providerv1.ResidueClass, kind providerv1.ResidueKind) int {
	n := 0
	for _, it := range s.Items {
		if it.Class == class && it.Kind == kind {
			n++
		}
	}
	return n
}

// facts is Facts with its per-VM indexes.
type facts struct {
	Facts
	// claims are, by VM UID, the bindings executor records and uid claims
	// name.
	claims map[string][][]byte
}

func index(f Facts) facts {
	x := facts{Facts: f, claims: map[string][][]byte{}}
	for _, it := range f.Items {
		if it.Unparsed || (it.Kind != KindExecutorRecord && it.Kind != KindUIDClaim) {
			continue
		}
		x.claims[it.VMUID] = append(x.claims[it.VMUID], it.Binding)
	}
	return x
}

// hasBinding reports whether bs holds b.
func hasBinding(bs [][]byte, b []byte) bool {
	for _, x := range bs {
		if bytes.Equal(x, b) {
			return true
		}
	}
	return false
}

// tombstoned reports whether the item is tombstoned residue: every condition
// of the package's TOMBSTONED rule holds.
func (x facts) tombstoned(it Item) bool {
	tombs := x.Tombstones[it.VMUID]
	// 1. A tombstone of the item's placement (of the VM, for an item keyed
	//    by the VM UID alone).
	if !guard.Off(guard.ResidueTombstoneRequired) {
		if it.Binding == nil && len(tombs) == 0 {
			return false
		}
		if it.Binding != nil && !hasBinding(tombs, it.Binding) {
			return false
		}
	}
	// 2. No live store VM record of the VM: none, or one whose own
	//    placement is tombstoned.
	if rec, ok := x.Records[it.VMUID]; ok && !hasBinding(tombs, rec.Binding) && !guard.Off(guard.ResidueNoLiveRecord) {
		return false
	}
	// 3. No executor record or uid claim names the item's placement (any
	//    placement of the VM, for an item keyed by the VM UID alone).
	if claims := x.claims[it.VMUID]; !guard.Off(guard.ResidueNoExecutorClaim) {
		if it.Binding == nil && len(claims) != 0 {
			return false
		}
		if it.Binding != nil && hasBinding(claims, it.Binding) {
			return false
		}
	}
	// 4. No populated leaf of the VM.
	if x.Populated[it.VMUID] && !guard.Off(guard.ResidueNoPopulatedLeaf) {
		return false
	}
	return true
}

// classify is the class of one item.
func (x facts) classify(it Item) providerv1.ResidueClass {
	// 5. An item whose stamp does not parse names no placement.
	if it.Unparsed && !guard.Off(guard.ResidueStampParsed) {
		return ClassInconsistent
	}
	if rec, ok := x.Records[it.VMUID]; ok {
		if it.Binding == nil || bytes.Equal(it.Binding, rec.Binding) || guard.Off(guard.ResidueRecordBindingMatch) {
			return ClassOwned
		}
		// Another placement of a recorded VM.
		if x.tombstoned(it) {
			return ClassTombstoned
		}
		return ClassInconsistent
	}
	if x.tombstoned(it) {
		return ClassTombstoned
	}
	if it.Binding != nil && !hasBinding(x.Tombstones[it.VMUID], it.Binding) {
		return ClassUnrecorded
	}
	return ClassInconsistent
}

// placementKey identifies one placement of a snapshot.
type placementKey struct {
	vm      string
	binding string
}

// Classify classifies every item of f, and the store's records as items of
// KindStoreRecord (always OWNED), and groups them by placement. An item
// keyed by the VM UID alone belongs to the placement of the VM's store
// record, when there is one, and otherwise to a placement without a
// binding. An item whose stamp does not parse belongs to no placement.
func Classify(f Facts) Snapshot {
	x := index(f)
	out := Snapshot{TapListOverflow: f.TapListOverflow}
	vms := make([]string, 0, len(f.Records))
	for vm := range f.Records {
		vms = append(vms, vm)
	}
	sort.Strings(vms)
	for _, vm := range vms {
		out.Items = append(out.Items, Classified{Item: Item{Kind: KindStoreRecord, VMUID: vm, Binding: f.Records[vm].Binding},
			Class: ClassOwned})
	}
	for _, it := range f.Items {
		out.Items = append(out.Items, Classified{Item: it, Class: x.classify(it)})
	}
	byKey := map[placementKey]*providerv1.ResiduePlacement{}
	for _, it := range out.Items {
		if it.Unparsed {
			continue
		}
		b := it.Binding
		rec, recorded := f.Records[it.VMUID]
		if b == nil && recorded {
			b = rec.Binding
		}
		k := placementKey{vm: it.VMUID, binding: string(b)}
		p := byKey[k]
		if p == nil {
			p = x.placement(it.VMUID, b)
			byKey[k] = p
		}
		p.ItemKinds |= 1 << uint32(it.Kind) // #nosec G115 -- kinds are small enum numbers
		if it.Class > p.Class {
			p.Class = it.Class
		}
		if it.Binding == nil && f.Populated[it.VMUID] {
			p.VmmRunning = true
		}
	}
	for _, p := range byKey {
		out.Placements = append(out.Placements, p)
	}
	sort.Slice(out.Placements, func(i, j int) bool {
		a, b := out.Placements[i], out.Placements[j]
		if a.GetVmUid() != b.GetVmUid() {
			return a.GetVmUid() < b.GetVmUid()
		}
		return bytes.Compare(a.GetBindingId(), b.GetBindingId()) < 0
	})
	return out
}

// placement is the placement (vm, binding) with what the store records of
// it: its record's Provider, owner and busy operation when the store's VM
// record is of that placement, and its presence by the rules of
// VMAnswer.presence.
func (x facts) placement(vm string, binding []byte) *providerv1.ResiduePlacement {
	p := &providerv1.ResiduePlacement{VmUid: vm, BindingId: append([]byte(nil), binding...)}
	if len(binding) == 0 {
		p.BindingId = nil
	}
	tombs := x.Tombstones[vm]
	rec, recorded := x.Records[vm]
	switch {
	case recorded && bytes.Equal(rec.Binding, binding):
		p.Presence = providerv1.VMPresence_VM_PRESENCE_PRESENT
		if rec.Creating {
			p.Presence = providerv1.VMPresence_VM_PRESENCE_CREATING
		}
		if hostidentity.ResidueIDShaped(rec.ProviderUID) || guard.Off(guard.ResidueOwnerShape) {
			p.ProviderUid = rec.ProviderUID
			if hostidentity.ResidueOwnerShaped(rec.OwnerNamespace, rec.OwnerName) || guard.Off(guard.ResidueOwnerShape) {
				p.OwnerNamespace, p.OwnerName = rec.OwnerNamespace, rec.OwnerName
			}
		}
		if len(rec.BusyOpID) == hostidentity.IDLen && hostidentity.ResidueBusyState(rec.BusyState) {
			p.BusyOpId, p.BusyState = append([]byte(nil), rec.BusyOpID...), rec.BusyState
		}
	case len(binding) == 0 && len(tombs) != 0:
		p.Presence = providerv1.VMPresence_VM_PRESENCE_DELETED
	case len(binding) == 0:
		p.Presence = providerv1.VMPresence_VM_PRESENCE_NO_RECORD
	case hasBinding(tombs, binding):
		p.Presence = providerv1.VMPresence_VM_PRESENCE_DELETED
	case recorded:
		p.Presence = providerv1.VMPresence_VM_PRESENCE_OTHER_BINDING
	default:
		p.Presence = providerv1.VMPresence_VM_PRESENCE_NO_RECORD
	}
	return p
}

// Report is the ResidueReport of snapshot s, taken ageSeconds ago, for a
// request that asked for residue version requested (which it echoes), in
// content version min(requested, hostidentity.ResidueVersion): the counts
// of every class and kind above 0, and the placements when there are at
// most hostidentity.MaxResiduePlacements, each named by an identifier of
// its shape, and the report stays within hostidentity.MaxResidueBytes;
// otherwise no placement, over its limit. A nil s is NOT_MEASURED.
func Report(s *Snapshot, requested, ageSeconds uint32) *providerv1.ResidueReport {
	r := &providerv1.ResidueReport{RequestedVersion: requested, Version: max(min(requested, hostidentity.ResidueVersion), 1)}
	if s == nil || (ageSeconds > hostidentity.MaxResidueSnapshotAgeSeconds && !guard.Off(guard.ResidueSnapshotFresh)) {
		r.State = providerv1.ResidueReportState_RESIDUE_REPORT_STATE_NOT_MEASURED
		return r
	}
	r.State = providerv1.ResidueReportState_RESIDUE_REPORT_STATE_MEASURED
	r.SnapshotAgeSeconds, r.TapListOverflow = ageSeconds, s.TapListOverflow
	for _, c := range Classes {
		for _, k := range Kinds {
			if n := s.Count(c, k); n > 0 {
				r.Counts = append(r.Counts, &providerv1.ResidueCount{Class: c, Kind: k, Count: uint32(min(n, 1<<31))}) // #nosec G115 -- bounded above
			}
		}
	}
	listable := len(s.Placements) <= hostidentity.MaxResiduePlacements
	for _, p := range s.Placements {
		if !hostidentity.ResidueIDShaped(p.GetVmUid()) {
			// A VM the report cannot name: the list would be incomplete.
			listable = false
		}
	}
	if !listable && !guard.Off(guard.ResiduePlacementsBounded) {
		r.OverLimit = true
		return r
	}
	for _, p := range s.Placements {
		r.Placements = append(r.Placements, proto.CloneOf(p))
	}
	if proto.Size(r) > hostidentity.MaxResidueBytes && !guard.Off(guard.ResiduePlacementsBounded) {
		r.Placements, r.OverLimit = nil, true
	}
	return r
}

// NotMeasured is the NOT_MEASURED report for a request that asked for
// residue version requested.
func NotMeasured(requested uint32) *providerv1.ResidueReport {
	return Report(nil, requested, 0)
}
