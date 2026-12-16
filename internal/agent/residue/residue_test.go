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

package residue_test

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/agent/residue"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

const (
	vmA      = "7d1e0000-0000-4000-8000-00000000000a"
	vmB      = "7d1e0000-0000-4000-8000-00000000000b"
	provider = "3f0c0000-0000-4000-8000-000000000001"
)

var (
	bind1 = bytes.Repeat([]byte{0x11}, 16)
	bind2 = bytes.Repeat([]byte{0x22}, 16)
)

func record(b []byte) residue.StoreVM {
	return residue.StoreVM{Binding: b, ProviderUID: provider, OwnerNamespace: "tenant-a", OwnerName: "web-1"}
}

// classOf classifies f and returns the class of its only executor item.
func classOf(t *testing.T, f residue.Facts) providerv1.ResidueClass {
	t.Helper()
	s := residue.Classify(f)
	if len(s.Items) != len(f.Records)+len(f.Items) {
		t.Fatalf("classified %d items, want %d", len(s.Items), len(f.Records)+len(f.Items))
	}
	return s.Items[len(s.Items)-1].Class
}

// TestClassify covers every class, for each kind of item, with the crash
// leftovers each class is meant for.
func TestClassify(t *testing.T) {
	tap := func(vm string, b []byte) residue.Item { return residue.Item{Kind: residue.KindTAP, VMUID: vm, Binding: b} }
	leaf := residue.Item{Kind: residue.KindVMLeaf, VMUID: vmA}
	dir := residue.Item{Kind: residue.KindRuntimeDir, VMUID: vmA}
	temp := residue.Item{Kind: residue.KindTempFile, VMUID: vmA}
	execRec := residue.Item{Kind: residue.KindExecutorRecord, VMUID: vmA, Binding: bind1}
	claim := residue.Item{Kind: residue.KindUIDClaim, VMUID: vmA, Binding: bind1}
	stor := residue.Item{Kind: residue.KindStorageBinding, VMUID: vmA, Binding: bind1}
	tomb1 := map[string][][]byte{vmA: {bind1}}
	for name, tc := range map[string]struct {
		f    residue.Facts
		want providerv1.ResidueClass
	}{
		// OWNED: the store records the VM, the item is of its placement.
		"owned TAP":          {residue.Facts{Records: map[string]residue.StoreVM{vmA: record(bind1)}, Items: []residue.Item{tap(vmA, bind1)}}, residue.ClassOwned},
		"owned exec record":  {residue.Facts{Records: map[string]residue.StoreVM{vmA: record(bind1)}, Items: []residue.Item{execRec}}, residue.ClassOwned},
		"owned claim":        {residue.Facts{Records: map[string]residue.StoreVM{vmA: record(bind1)}, Items: []residue.Item{claim}}, residue.ClassOwned},
		"owned leaf running": {residue.Facts{Records: map[string]residue.StoreVM{vmA: record(bind1)}, Items: []residue.Item{leaf}, Populated: map[string]bool{vmA: true}}, residue.ClassOwned},
		"owned runtime dir":  {residue.Facts{Records: map[string]residue.StoreVM{vmA: record(bind1)}, Items: []residue.Item{dir}}, residue.ClassOwned},
		"owned binding":      {residue.Facts{Records: map[string]residue.StoreVM{vmA: record(bind1)}, Items: []residue.Item{stor}}, residue.ClassOwned},
		"owned temp file":    {residue.Facts{Records: map[string]residue.StoreVM{vmA: record(bind1)}, Items: []residue.Item{temp}}, residue.ClassOwned},
		// TOMBSTONED: a crash after the Delete's forget left a TAP, a leaf
		// or a runtime directory of a placement the store tombstoned.
		"tombstoned TAP":         {residue.Facts{Tombstones: tomb1, Items: []residue.Item{tap(vmA, bind1)}}, residue.ClassTombstoned},
		"tombstoned filter":      {residue.Facts{Tombstones: tomb1, Items: []residue.Item{{Kind: residue.KindFilterChain, VMUID: vmA, Binding: bind1}}}, residue.ClassTombstoned},
		"tombstoned empty leaf":  {residue.Facts{Tombstones: tomb1, Items: []residue.Item{leaf}}, residue.ClassTombstoned},
		"tombstoned runtime dir": {residue.Facts{Tombstones: tomb1, Items: []residue.Item{dir}}, residue.ClassTombstoned},
		"tombstoned binding":     {residue.Facts{Tombstones: tomb1, Items: []residue.Item{stor}}, residue.ClassTombstoned},
		// A VM re-placed on this host after a Delete of an older placement:
		// the old placement's TAP is not tombstoned residue while the VM
		// lives (its record names a live placement).
		"old placement of a recorded VM": {residue.Facts{Records: map[string]residue.StoreVM{vmA: record(bind2)},
			Tombstones: tomb1, Items: []residue.Item{tap(vmA, bind1)}}, residue.ClassInconsistent},
		// A tombstone does not make an executor record or claim residue:
		// those are removed only by a Delete.
		"tombstoned but exec record": {residue.Facts{Tombstones: tomb1, Items: []residue.Item{execRec}}, residue.ClassInconsistent},
		"tombstoned but claim":       {residue.Facts{Tombstones: tomb1, Items: []residue.Item{claim}}, residue.ClassInconsistent},
		"tombstoned TAP, claim left": {residue.Facts{Tombstones: tomb1, Items: []residue.Item{claim, tap(vmA, bind1)}}, residue.ClassInconsistent},
		"tombstoned TAP, VMM runs": {residue.Facts{Tombstones: tomb1, Items: []residue.Item{tap(vmA, bind1)},
			Populated: map[string]bool{vmA: true}}, residue.ClassInconsistent},
		"tombstoned leaf, VMM runs": {residue.Facts{Tombstones: tomb1, Items: []residue.Item{leaf},
			Populated: map[string]bool{vmA: true}}, residue.ClassInconsistent},
		"tombstoned dir, claim of another placement": {residue.Facts{Tombstones: tomb1,
			Items: []residue.Item{{Kind: residue.KindUIDClaim, VMUID: vmA, Binding: bind2}, dir}}, residue.ClassInconsistent},
		// UNRECORDED: a placement the store knows nothing of (a lost or
		// replaced store).
		"unrecorded TAP":         {residue.Facts{Items: []residue.Item{tap(vmA, bind1)}}, residue.ClassUnrecorded},
		"unrecorded exec record": {residue.Facts{Items: []residue.Item{execRec}}, residue.ClassUnrecorded},
		"unrecorded claim":       {residue.Facts{Items: []residue.Item{claim}}, residue.ClassUnrecorded},
		"unrecorded binding":     {residue.Facts{Items: []residue.Item{stor}}, residue.ClassUnrecorded},
		"unrecorded, other placement tombstoned": {residue.Facts{Tombstones: map[string][][]byte{vmA: {bind2}},
			Items: []residue.Item{tap(vmA, bind1)}}, residue.ClassUnrecorded},
		// INCONSISTENT: anything else.
		"leaf without record":       {residue.Facts{Items: []residue.Item{leaf}}, residue.ClassInconsistent},
		"running VMM without record": {residue.Facts{Items: []residue.Item{leaf}, Populated: map[string]bool{vmA: true}}, residue.ClassInconsistent},
		"runtime dir without record": {residue.Facts{Items: []residue.Item{dir}}, residue.ClassInconsistent},
		"temp file of a lost VM":     {residue.Facts{Items: []residue.Item{temp}}, residue.ClassInconsistent},
		"claim of another placement": {residue.Facts{Records: map[string]residue.StoreVM{vmA: record(bind2)},
			Items: []residue.Item{claim}}, residue.ClassInconsistent},
		"TAP of another placement": {residue.Facts{Records: map[string]residue.StoreVM{vmA: record(bind2)},
			Items: []residue.Item{tap(vmA, bind1)}}, residue.ClassInconsistent},
		"unstamped TAP": {residue.Facts{Items: []residue.Item{{Kind: residue.KindTAP, Unparsed: true}}}, residue.ClassInconsistent},
		"unparsed TAP of a tombstoned VM": {residue.Facts{Tombstones: tomb1,
			Items: []residue.Item{{Kind: residue.KindTAP, VMUID: vmA, Binding: bind1, Unparsed: true}}}, residue.ClassInconsistent},
	} {
		if got := classOf(t, tc.f); got != tc.want {
			t.Errorf("%s: class = %s, want %s", name, got, tc.want)
		}
	}
}

// TestClassify_TombstonedNeedsEveryCondition: a TOMBSTONED verdict needs
// every condition; each one switched off on its own makes the item another
// class. Each case is the minimal change from a tombstoned TAP.
func TestClassify_TombstonedNeedsEveryCondition(t *testing.T) {
	base := func() residue.Facts {
		return residue.Facts{Tombstones: map[string][][]byte{vmA: {bind1}},
			Items: []residue.Item{{Kind: residue.KindTAP, VMUID: vmA, Binding: bind1}}}
	}
	if got := classOf(t, base()); got != residue.ClassTombstoned {
		t.Fatalf("base = %s, want TOMBSTONED", got)
	}
	for name, change := range map[string]func(*residue.Facts){
		"1 no tombstone":    func(f *residue.Facts) { f.Tombstones = nil },
		"2 live record":     func(f *residue.Facts) { f.Records = map[string]residue.StoreVM{vmA: record(bind2)} },
		"3 executor record": func(f *residue.Facts) { f.Items = append([]residue.Item{{Kind: residue.KindExecutorRecord, VMUID: vmA, Binding: bind1}}, f.Items...) },
		"3 uid claim":       func(f *residue.Facts) { f.Items = append([]residue.Item{{Kind: residue.KindUIDClaim, VMUID: vmA, Binding: bind1}}, f.Items...) },
		"4 populated leaf":  func(f *residue.Facts) { f.Populated = map[string]bool{vmA: true} },
		"5 stamp unparsed":  func(f *residue.Facts) { f.Items[0].Unparsed = true },
	} {
		f := base()
		change(&f)
		if got := classOf(t, f); got == residue.ClassTombstoned {
			t.Errorf("%s: still TOMBSTONED", name)
		}
	}
	// The same for an item keyed by the VM UID alone (a runtime directory):
	// a tombstone of any placement of the VM, and no claim of any placement.
	dirBase := func() residue.Facts {
		return residue.Facts{Tombstones: map[string][][]byte{vmA: {bind1}},
			Items: []residue.Item{{Kind: residue.KindRuntimeDir, VMUID: vmA}}}
	}
	if got := classOf(t, dirBase()); got != residue.ClassTombstoned {
		t.Fatalf("dir base = %s, want TOMBSTONED", got)
	}
	for name, change := range map[string]func(*residue.Facts){
		"1 no tombstone":                func(f *residue.Facts) { f.Tombstones = nil },
		"3 claim of another placement":  func(f *residue.Facts) { f.Items = append([]residue.Item{{Kind: residue.KindUIDClaim, VMUID: vmA, Binding: bind2}}, f.Items...) },
		"4 populated leaf":              func(f *residue.Facts) { f.Populated = map[string]bool{vmA: true} },
		"2 live record (other binding)": func(f *residue.Facts) { f.Records = map[string]residue.StoreVM{vmB: record(bind2), vmA: record(bind2)} },
	} {
		f := dirBase()
		change(&f)
		if got := classOf(t, f); got == residue.ClassTombstoned {
			t.Errorf("dir %s: still TOMBSTONED", name)
		}
	}
}

// TestClassify_Placements: items are grouped by placement with what the
// store records of it; the store's records are OWNED items; an unparsed
// item belongs to no placement.
func TestClassify_Placements(t *testing.T) {
	busy := bytes.Repeat([]byte{0x0b}, 16)
	rec := record(bind1)
	rec.BusyOpID, rec.BusyState = busy, providerv1.OperationRecordState_OPERATION_RECORD_STATE_OUTCOME_UNKNOWN
	rec.Creating = true
	s := residue.Classify(residue.Facts{
		Records:    map[string]residue.StoreVM{vmA: rec},
		Tombstones: map[string][][]byte{vmB: {bind2}},
		Populated:  map[string]bool{vmA: true},
		Items: []residue.Item{
			{Kind: residue.KindVMLeaf, VMUID: vmA},
			{Kind: residue.KindTAP, VMUID: vmA, Binding: bind1},
			{Kind: residue.KindTAP, VMUID: vmA, Binding: bind2},
			{Kind: residue.KindRuntimeDir, VMUID: vmB},
			{Kind: residue.KindTAP, Unparsed: true},
		},
	})
	want := []*providerv1.ResiduePlacement{
		{VmUid: vmA, BindingId: bind1, ProviderUid: provider, OwnerNamespace: "tenant-a", OwnerName: "web-1",
			Presence: providerv1.VMPresence_VM_PRESENCE_CREATING, BusyOpId: busy,
			BusyState: providerv1.OperationRecordState_OPERATION_RECORD_STATE_OUTCOME_UNKNOWN, VmmRunning: true,
			ItemKinds: 1<<residue.KindStoreRecord | 1<<residue.KindVMLeaf | 1<<residue.KindTAP, Class: residue.ClassOwned},
		{VmUid: vmA, BindingId: bind2, Presence: providerv1.VMPresence_VM_PRESENCE_OTHER_BINDING,
			ItemKinds: 1 << residue.KindTAP, Class: residue.ClassInconsistent},
		{VmUid: vmB, Presence: providerv1.VMPresence_VM_PRESENCE_DELETED, ItemKinds: 1 << residue.KindRuntimeDir,
			Class: residue.ClassTombstoned},
	}
	if len(s.Placements) != len(want) {
		t.Fatalf("placements = %v", s.Placements)
	}
	for i := range want {
		if !proto.Equal(s.Placements[i], want[i]) {
			t.Errorf("placement %d = %v, want %v", i, s.Placements[i], want[i])
		}
	}
	if n := s.Count(residue.ClassInconsistent, residue.KindTAP); n != 2 {
		t.Errorf("inconsistent TAPs = %d, want 2 (the other placement's and the unparsed one)", n)
	}
	r := residue.Report(&s, 1, 7)
	if err := hostidentity.VerifyResidue(r, 1); err != nil {
		t.Fatal(err)
	}
	if r.GetSnapshotAgeSeconds() != 7 || len(r.GetPlacements()) != 3 || r.GetOverLimit() {
		t.Errorf("report = %v", r)
	}
}

// TestReport_Redaction: a placement names its Provider and owner only when
// they have the shape Kubernetes admits; a VM the report cannot name makes
// it list none; the report never carries anything else of the host.
func TestReport_Redaction(t *testing.T) {
	rec := record(bind1)
	rec.OwnerName = "/var/lib/secret"
	s := residue.Classify(residue.Facts{Records: map[string]residue.StoreVM{vmA: rec}})
	r := residue.Report(&s, 1, 1)
	if err := hostidentity.VerifyResidue(r, 1); err != nil {
		t.Fatal(err)
	}
	if p := r.GetPlacements()[0]; p.GetOwnerName() != "" || p.GetOwnerNamespace() != "" || p.GetProviderUid() != provider {
		t.Errorf("an owner of no Kubernetes shape was reported: %v", p)
	}
	rec = record(bind1)
	rec.ProviderUID = "not a uid"
	s = residue.Classify(residue.Facts{Records: map[string]residue.StoreVM{vmA: rec}})
	if p := residue.Report(&s, 1, 1).GetPlacements()[0]; p.GetProviderUid() != "" || p.GetOwnerName() != "" {
		t.Errorf("a Provider of no UID shape was reported: %v", p)
	}
	// A store VM UID of no file-name shape (the store accepts longer ones).
	s = residue.Classify(residue.Facts{Records: map[string]residue.StoreVM{"Not/A/UID": record(bind1)}})
	r = residue.Report(&s, 1, 1)
	if err := hostidentity.VerifyResidue(r, 1); err != nil {
		t.Fatal(err)
	}
	if !r.GetOverLimit() || len(r.GetPlacements()) != 0 || len(r.GetCounts()) != 1 {
		t.Errorf("a VM the report cannot name: %v", r)
	}
}

// TestReport_Bounds: more placements than a report lists, or a report above
// its size bound, lists none and keeps the counts.
func TestReport_Bounds(t *testing.T) {
	recs := map[string]residue.StoreVM{}
	for i := 0; i <= hostidentity.MaxResiduePlacements; i++ {
		recs[fmt.Sprintf("7d1e0000-0000-4000-8000-%012d", i)] = record(bind1)
	}
	s := residue.Classify(residue.Facts{Records: recs})
	r := residue.Report(&s, 1, 1)
	if err := hostidentity.VerifyResidue(r, 1); err != nil {
		t.Fatal(err)
	}
	if !r.GetOverLimit() || len(r.GetPlacements()) != 0 || r.GetCounts()[0].GetCount() != uint32(len(recs)) {
		t.Errorf("over the placement bound: over=%v placements=%d counts=%v", r.GetOverLimit(), len(r.GetPlacements()), r.GetCounts())
	}
	// At the bound with the longest owner names: the size bound.
	recs = map[string]residue.StoreVM{}
	for i := 0; i < hostidentity.MaxResiduePlacements; i++ {
		rec := record(bind1)
		rec.OwnerName = strings.Repeat("a", 253)
		rec.BusyOpID, rec.BusyState = bind2, providerv1.OperationRecordState_OPERATION_RECORD_STATE_EXECUTING
		recs[fmt.Sprintf("7d1e0000-0000-4000-8000-%012d", i)] = rec
	}
	s = residue.Classify(residue.Facts{Records: recs})
	r = residue.Report(&s, 1, 1)
	if err := hostidentity.VerifyResidue(r, 1); err != nil {
		t.Fatal(err)
	}
	if !r.GetOverLimit() || len(r.GetPlacements()) != 0 {
		t.Errorf("over the size bound: over=%v placements=%d", r.GetOverLimit(), len(r.GetPlacements()))
	}
	// Exactly the bound, short names: listed.
	recs = map[string]residue.StoreVM{}
	for i := 0; i < hostidentity.MaxResiduePlacements; i++ {
		recs[fmt.Sprintf("7d1e0000-0000-4000-8000-%012d", i)] = record(bind1)
	}
	s = residue.Classify(residue.Facts{Records: recs})
	if r := residue.Report(&s, 1, 1); r.GetOverLimit() || len(r.GetPlacements()) != hostidentity.MaxResiduePlacements {
		t.Errorf("at the bound: over=%v placements=%d", r.GetOverLimit(), len(r.GetPlacements()))
	}
}

func TestReport_NotMeasured(t *testing.T) {
	for _, r := range []*providerv1.ResidueReport{residue.NotMeasured(1),
		residue.Report(&residue.Snapshot{}, 1, hostidentity.MaxResidueSnapshotAgeSeconds+1)} {
		if r.GetState() != providerv1.ResidueReportState_RESIDUE_REPORT_STATE_NOT_MEASURED {
			t.Errorf("state = %s", r.GetState())
		}
		if err := hostidentity.VerifyResidue(r, 1); err != nil {
			t.Error(err)
		}
	}
	// The echo and the content version follow the request.
	if r := residue.NotMeasured(7); r.GetRequestedVersion() != 7 || r.GetVersion() != hostidentity.ResidueVersion {
		t.Errorf("versions = %d, %d", r.GetRequestedVersion(), r.GetVersion())
	}
}

// FuzzClassify: over every combination of store, executor, leaf and TAP
// facts the fuzzer reaches, every item gets exactly one class, a TOMBSTONED
// item meets every condition of the rule, an OWNED item is of a recorded
// VM, and the report always passes the verifier's rules.
func FuzzClassify(f *testing.F) {
	f.Add(uint64(0), uint64(0))
	f.Add(uint64(0x123456789abcdef), uint64(0xfedcba987654321))
	f.Add(^uint64(0), uint64(1))
	f.Fuzz(func(t *testing.T, a, b uint64) {
		vms := []string{vmA, vmB}
		binds := [][]byte{bind1, bind2}
		bit := func(n uint) bool { return a>>(n%64)&1 == 1 }
		fs := residue.Facts{Records: map[string]residue.StoreVM{}, Tombstones: map[string][][]byte{}, Populated: map[string]bool{}}
		for i, vm := range vms {
			base := uint(i * 8)
			if bit(base) {
				rec := record(binds[b>>(base)&1])
				rec.Creating = bit(base + 1)
				fs.Records[vm] = rec
			}
			for j, bd := range binds {
				if bit(base + 2 + uint(j)) {
					fs.Tombstones[vm] = append(fs.Tombstones[vm], bd)
				}
			}
			fs.Populated[vm] = bit(base + 4)
		}
		for n := uint(16); n < 64; n += 4 {
			if !bit(n) {
				continue
			}
			k := residue.Kinds[1+int(b>>(n%60)&7)%(len(residue.Kinds)-1)]
			it := residue.Item{Kind: k, VMUID: vms[b>>((n+1)%64)&1]}
			switch k {
			case residue.KindVMLeaf, residue.KindRuntimeDir, residue.KindTempFile:
			default:
				it.Binding = binds[b>>((n+2)%64)&1]
			}
			if (k == residue.KindTAP || k == residue.KindFilterChain) && bit(n+3) {
				it.Unparsed = true
			}
			fs.Items = append(fs.Items, it)
		}
		s := residue.Classify(fs)
		if len(s.Items) != len(fs.Records)+len(fs.Items) {
			t.Fatalf("classified %d items", len(s.Items))
		}
		for _, it := range s.Items {
			switch it.Class {
			case residue.ClassOwned:
				if _, ok := fs.Records[it.VMUID]; !ok {
					t.Fatalf("OWNED item of an unrecorded VM: %+v", it)
				}
			case residue.ClassTombstoned:
				checkTombstoned(t, fs, it.Item)
			case residue.ClassUnrecorded:
				if _, ok := fs.Records[it.VMUID]; ok || it.Binding == nil || it.Unparsed {
					t.Fatalf("UNRECORDED item of a recorded VM or of no placement: %+v", it)
				}
			case residue.ClassInconsistent:
			default:
				t.Fatalf("item without a class: %+v", it)
			}
		}
		if err := hostidentity.VerifyResidue(residue.Report(&s, 1, 1), 1); err != nil {
			t.Fatalf("report refused: %v", err)
		}
	})
}

// checkTombstoned fails unless it meets every condition of the TOMBSTONED
// rule in fs.
func checkTombstoned(t *testing.T, fs residue.Facts, it residue.Item) {
	t.Helper()
	tombs := fs.Tombstones[it.VMUID]
	has := func(bs [][]byte, b []byte) bool {
		for _, x := range bs {
			if bytes.Equal(x, b) {
				return true
			}
		}
		return false
	}
	switch {
	case it.Unparsed:
		t.Fatalf("TOMBSTONED unparsed item: %+v", it)
	case it.Binding != nil && !has(tombs, it.Binding), it.Binding == nil && len(tombs) == 0:
		t.Fatalf("TOMBSTONED without a tombstone: %+v", it)
	case fs.Populated[it.VMUID]:
		t.Fatalf("TOMBSTONED with a populated leaf: %+v", it)
	}
	if rec, ok := fs.Records[it.VMUID]; ok && !has(tombs, rec.Binding) {
		t.Fatalf("TOMBSTONED with a live record: %+v", it)
	}
	for _, o := range fs.Items {
		if o.VMUID == it.VMUID && (o.Kind == residue.KindExecutorRecord || o.Kind == residue.KindUIDClaim) &&
			(it.Binding == nil || bytes.Equal(o.Binding, it.Binding)) {
			t.Fatalf("TOMBSTONED with an executor record or claim: %+v", it)
		}
	}
}
