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

package hostidentity_test

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// residuePlacement is a well-formed owned placement of VM uid.
func residuePlacement(uid string) *providerv1.ResiduePlacement {
	return &providerv1.ResiduePlacement{VmUid: uid, BindingId: bytes.Repeat([]byte{0x9a}, 16),
		ProviderUid: "3f0c0000-0000-4000-8000-000000000002", OwnerNamespace: "tenant-a", OwnerName: "web-1",
		Presence:  providerv1.VMPresence_VM_PRESENCE_PRESENT,
		ItemKinds: 1<<providerv1.ResidueKind_RESIDUE_KIND_STORE_RECORD | 1<<providerv1.ResidueKind_RESIDUE_KIND_TAP,
		Class:     providerv1.ResidueClass_RESIDUE_CLASS_OWNED}
}

// residueReport is a measured report of the given placements with one
// count.
func residueReport(ps ...*providerv1.ResiduePlacement) *providerv1.ResidueReport {
	return &providerv1.ResidueReport{RequestedVersion: hostidentity.ResidueVersion, Version: hostidentity.ResidueVersion,
		State: providerv1.ResidueReportState_RESIDUE_REPORT_STATE_MEASURED, SnapshotAgeSeconds: 30,
		Counts: []*providerv1.ResidueCount{
			{Class: providerv1.ResidueClass_RESIDUE_CLASS_OWNED, Kind: providerv1.ResidueKind_RESIDUE_KIND_STORE_RECORD, Count: 1},
			{Class: providerv1.ResidueClass_RESIDUE_CLASS_OWNED, Kind: providerv1.ResidueKind_RESIDUE_KIND_TAP, Count: 2},
			{Class: providerv1.ResidueClass_RESIDUE_CLASS_UNRECORDED, Kind: providerv1.ResidueKind_RESIDUE_KIND_STORE_RECORD, Count: 1},
		},
		Placements: ps}
}

// residueAnswer is a host answer carrying r, and an expectation that asked
// for the residue report.
func (f *answerFixture) residueAnswer(r *providerv1.ResidueReport) (*providerv1.HostAnswer, hostidentity.AnswerExpectation) {
	exp := f.exp(hostidentity.BodyTypeHostAnswer)
	exp.ResidueVersion = hostidentity.ResidueVersion
	return &providerv1.HostAnswer{Context: f.ctx(), AgentApiVersion: 10, GrantVersions: []uint32{1},
		Mode: providerv1.AgentMode_AGENT_MODE_IDENTITY, Residue: r}, exp
}

func TestVerifyAnswer_Residue(t *testing.T) {
	f := newAnswerFixture(t)
	unrecorded := &providerv1.ResiduePlacement{VmUid: "9e000000-0000-4000-8000-000000000009", BindingId: bytes.Repeat([]byte{1}, 16),
		Presence: providerv1.VMPresence_VM_PRESENCE_NO_RECORD, ItemKinds: 1 << providerv1.ResidueKind_RESIDUE_KIND_TAP,
		Class: providerv1.ResidueClass_RESIDUE_CLASS_UNRECORDED}
	leafOnly := &providerv1.ResiduePlacement{VmUid: "9e000000-0000-4000-8000-000000000009",
		Presence: providerv1.VMPresence_VM_PRESENCE_DELETED, ItemKinds: 1 << providerv1.ResidueKind_RESIDUE_KIND_VM_LEAF,
		Class: providerv1.ResidueClass_RESIDUE_CLASS_TOMBSTONED}
	busy := residuePlacement("7d1e0000-0000-4000-8000-000000000001")
	busy.BusyOpId, busy.BusyState = bytes.Repeat([]byte{0x0b}, 16), providerv1.OperationRecordState_OPERATION_RECORD_STATE_OUTCOME_UNKNOWN
	busy.VmmRunning = true
	for name, r := range map[string]*providerv1.ResidueReport{
		"empty":        residueReport(),
		"owned":        residueReport(residuePlacement("7d1e0000-0000-4000-8000-000000000001")),
		"busy":         residueReport(busy),
		"no binding":   residueReport(busy, leafOnly, unrecorded),
		"not measured": {RequestedVersion: 1, Version: 1, State: providerv1.ResidueReportState_RESIDUE_REPORT_STATE_NOT_MEASURED},
		"over limit": {RequestedVersion: 1, Version: 1, State: providerv1.ResidueReportState_RESIDUE_REPORT_STATE_MEASURED,
			OverLimit: true, TapListOverflow: true},
	} {
		ha, exp := f.residueAnswer(r)
		v, err := hostidentity.VerifyAnswer(f.sign(t, ha), exp)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !proto.Equal(v.Host.GetResidue(), r) {
			t.Errorf("%s: verified residue = %v, want %v", name, v.Host.GetResidue(), r)
		}
	}
	// An agent that does not implement the report answers without it:
	// verified, no report (never "no residue").
	ha, exp := f.residueAnswer(nil)
	v, err := hostidentity.VerifyAnswer(f.sign(t, ha), exp)
	if err != nil || v.Host.GetResidue() != nil {
		t.Fatalf("an answer without a residue report: %v, %v", v.Host.GetResidue(), err)
	}
}

// TestVerifyAnswer_ResidueTampered: the residue report is covered by the
// answer's signature: a report changed after signing (a count lowered, a
// placement's class or owner changed, the report removed) is refused.
func TestVerifyAnswer_ResidueTampered(t *testing.T) {
	f := newAnswerFixture(t)
	for name, change := range map[string]func(*providerv1.ResidueReport){
		"count lowered": func(r *providerv1.ResidueReport) { r.Counts[2].Count = 0; r.Counts = r.Counts[:2] },
		"class changed": func(r *providerv1.ResidueReport) {
			r.Placements[0].Class = providerv1.ResidueClass_RESIDUE_CLASS_INCONSISTENT
		},
		"owner changed": func(r *providerv1.ResidueReport) { r.Placements[0].OwnerName = "web-2" },
		"overflow hidden": func(r *providerv1.ResidueReport) {
			r.TapListOverflow = false
		},
	} {
		r := residueReport(residuePlacement("7d1e0000-0000-4000-8000-000000000001"))
		if name == "overflow hidden" {
			r.TapListOverflow = true
		}
		ha, exp := f.residueAnswer(r)
		blob := f.sign(t, ha)
		// Re-encode the body with the change, keeping the signature.
		body := &providerv1.HostAnswer{}
		if err := proto.Unmarshal(blob.GetBody(), body); err != nil {
			t.Fatal(err)
		}
		change(body.Residue)
		b, err := proto.MarshalOptions{Deterministic: true}.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Equal(b, blob.GetBody()) {
			t.Fatalf("%s: the change did not change the body", name)
		}
		blob.Body = b
		if _, err := hostidentity.VerifyAnswer(blob, exp); !errors.Is(err, hostidentity.ErrAnswer) {
			t.Errorf("%s: a tampered residue report verified: %v", name, err)
		}
	}
	// The report removed after signing.
	ha, exp := f.residueAnswer(residueReport())
	blob := f.sign(t, ha)
	body := &providerv1.HostAnswer{}
	if err := proto.Unmarshal(blob.GetBody(), body); err != nil {
		t.Fatal(err)
	}
	body.Residue = nil
	b, err := proto.MarshalOptions{Deterministic: true}.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	blob.Body = b
	if _, err := hostidentity.VerifyAnswer(blob, exp); !errors.Is(err, hostidentity.ErrAnswer) {
		t.Errorf("an answer whose residue report was removed after signing verified: %v", err)
	}
}

func TestVerifyAnswer_ResidueRules(t *testing.T) {
	f := newAnswerFixture(t)
	const uid = "7d1e0000-0000-4000-8000-000000000001"
	edit := func(e func(*providerv1.ResiduePlacement)) *providerv1.ResidueReport {
		p := residuePlacement(uid)
		e(p)
		return residueReport(p)
	}
	editReport := func(e func(*providerv1.ResidueReport)) *providerv1.ResidueReport {
		r := residueReport(residuePlacement(uid))
		e(r)
		return r
	}
	tooMany := residueReport()
	for i := 0; i <= hostidentity.MaxResiduePlacements; i++ {
		tooMany.Placements = append(tooMany.Placements, residuePlacement(fmt.Sprintf("7d1e0000-0000-4000-8000-%012d", i)))
	}
	tooBig := residueReport()
	for i := 0; i < hostidentity.MaxResiduePlacements; i++ {
		p := residuePlacement(fmt.Sprintf("7d1e0000-0000-4000-8000-%012d", i))
		p.OwnerName = strings.Repeat("a", 253)
		tooBig.Placements = append(tooBig.Placements, p)
	}
	notMeasured := func(e func(*providerv1.ResidueReport)) *providerv1.ResidueReport {
		r := &providerv1.ResidueReport{RequestedVersion: 1, Version: 1, State: providerv1.ResidueReportState_RESIDUE_REPORT_STATE_NOT_MEASURED}
		e(r)
		return r
	}
	for name, tc := range map[string]struct {
		r    *providerv1.ResidueReport
		sent uint32
		want string
	}{
		"not asked for":             {residueReport(), 0, "asked for none"},
		"version above":             {nil, hostidentity.ResidueVersion + 1, "above"},
		"echo 0":                    {editReport(func(r *providerv1.ResidueReport) { r.RequestedVersion = 0 }), 1, "echoes version 0"},
		"version 0":                 {editReport(func(r *providerv1.ResidueReport) { r.Version = 0 }), 1, "uses version 0"},
		"version above the request": {editReport(func(r *providerv1.ResidueReport) { r.Version = 2 }), 1, "uses version 2"},
		"state unspecified": {editReport(func(r *providerv1.ResidueReport) {
			r.State = providerv1.ResidueReportState_RESIDUE_REPORT_STATE_UNSPECIFIED
		}), 1, "closed set"},
		"not measured with counts": {notMeasured(func(r *providerv1.ResidueReport) {
			r.Counts = residueReport().Counts
		}), 1, "not measured carries"},
		"not measured with age":      {notMeasured(func(r *providerv1.ResidueReport) { r.SnapshotAgeSeconds = 1 }), 1, "not measured carries"},
		"not measured with overflow": {notMeasured(func(r *providerv1.ResidueReport) { r.TapListOverflow = true }), 1, "not measured carries"},
		"not measured over limit":    {notMeasured(func(r *providerv1.ResidueReport) { r.OverLimit = true }), 1, "not measured carries"},
		"not measured with placements": {notMeasured(func(r *providerv1.ResidueReport) {
			r.Placements = []*providerv1.ResiduePlacement{residuePlacement(uid)}
		}), 1, "not measured carries"},
		"snapshot too old": {editReport(func(r *providerv1.ResidueReport) {
			r.SnapshotAgeSeconds = hostidentity.MaxResidueSnapshotAgeSeconds + 1
		}), 1, "seconds old"},
		"too many placements": {tooMany, 1, "above 64"},
		"too large":           {tooBig, 1, "bytes, above"},
		"over limit with placements": {editReport(func(r *providerv1.ResidueReport) { r.OverLimit = true }), 1,
			"over its limit lists"},
		"count class 0": {editReport(func(r *providerv1.ResidueReport) {
			r.Counts[0].Class = providerv1.ResidueClass_RESIDUE_CLASS_UNSPECIFIED
		}), 1, "class is not in the closed set"},
		"count kind unknown": {editReport(func(r *providerv1.ResidueReport) { r.Counts[0].Kind = 99 }), 1,
			"undefined value"},
		"count 0":           {editReport(func(r *providerv1.ResidueReport) { r.Counts[0].Count = 0 }), 1, "is 0"},
		"counts repeated":   {editReport(func(r *providerv1.ResidueReport) { r.Counts[1] = r.Counts[0] }), 1, "out of order"},
		"counts unordered":  {editReport(func(r *providerv1.ResidueReport) { r.Counts[0], r.Counts[2] = r.Counts[2], r.Counts[0] }), 1, "out of order"},
		"VM UID is a path":  {edit(func(p *providerv1.ResiduePlacement) { p.VmUid = "/var/lib/vrtg/vms/x" }), 1, "VM UID is malformed"},
		"binding 15 bytes":  {edit(func(p *providerv1.ResiduePlacement) { p.BindingId = p.BindingId[:15] }), 1, "not 16 bytes"},
		"presence 0":        {edit(func(p *providerv1.ResiduePlacement) { p.Presence = 0 }), 1, "presence is not"},
		"no binding, owned": {edit(func(p *providerv1.ResiduePlacement) { p.BindingId = nil }), 1, "without a binding is recorded"},
		"Provider UID with a space": {edit(func(p *providerv1.ResiduePlacement) { p.ProviderUid = "a b" }), 1,
			"Provider UID is malformed"},
		"unrecorded names an owner": {edit(func(p *providerv1.ResiduePlacement) {
			p.Presence, p.Class = providerv1.VMPresence_VM_PRESENCE_NO_RECORD, providerv1.ResidueClass_RESIDUE_CLASS_UNRECORDED
		}), 1, "names a Provider or owner"},
		"half an owner":            {edit(func(p *providerv1.ResiduePlacement) { p.OwnerName = "" }), 1, "half named"},
		"owner without a Provider": {edit(func(p *providerv1.ResiduePlacement) { p.ProviderUid = "" }), 1, "without its Provider"},
		"owner is guest text": {edit(func(p *providerv1.ResiduePlacement) { p.OwnerName = "secret: hunter2" }), 1,
			"not a Kubernetes namespace and name"},
		"owner too long": {edit(func(p *providerv1.ResiduePlacement) { p.OwnerName = strings.Repeat("a", 254) }), 1,
			"not a Kubernetes namespace and name"},
		"busy op 15 bytes": {edit(func(p *providerv1.ResiduePlacement) {
			p.BusyOpId, p.BusyState = bytes.Repeat([]byte{1}, 15), providerv1.OperationRecordState_OPERATION_RECORD_STATE_EXECUTING
		}), 1, "busy operation is not 16 bytes"},
		"busy op without state": {edit(func(p *providerv1.ResiduePlacement) { p.BusyOpId = bytes.Repeat([]byte{1}, 16) }), 1,
			"disagree"},
		"busy state without op": {edit(func(p *providerv1.ResiduePlacement) {
			p.BusyState = providerv1.OperationRecordState_OPERATION_RECORD_STATE_EXECUTING
		}), 1, "disagree"},
		"busy op completed": {edit(func(p *providerv1.ResiduePlacement) {
			p.BusyOpId, p.BusyState = bytes.Repeat([]byte{1}, 16), providerv1.OperationRecordState_OPERATION_RECORD_STATE_COMPLETED
		}), 1, "does not hold"},
		"unknown kind bit": {edit(func(p *providerv1.ResiduePlacement) { p.ItemKinds |= 1 << 20 }), 1, "item kind"},
		"kind bit 0":       {edit(func(p *providerv1.ResiduePlacement) { p.ItemKinds |= 1 }), 1, "item kind"},
		"class 0":          {edit(func(p *providerv1.ResiduePlacement) { p.Class = 0 }), 1, "class is not"},
		"owned but deleted": {edit(func(p *providerv1.ResiduePlacement) {
			p.Presence, p.ProviderUid, p.OwnerNamespace, p.OwnerName = providerv1.VMPresence_VM_PRESENCE_DELETED, "", "", ""
		}), 1, "owned placement the store holds no record of"},
		"placements repeated": {residueReport(residuePlacement(uid), residuePlacement(uid)), 1, "repeated or out of order"},
		"placements unordered": {residueReport(residuePlacement("b"), residuePlacement("a")), 1,
			"repeated or out of order"},
	} {
		ha, exp := f.residueAnswer(tc.r)
		exp.ResidueVersion = tc.sent
		_, err := hostidentity.VerifyAnswer(f.sign(t, ha), exp)
		if !errors.Is(err, hostidentity.ErrAnswer) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want one containing %q", name, err, tc.want)
		}
	}
}

// TestVerifyResidue_OwnerShapes: every shape Kubernetes admits for a
// namespace and a VirtualMachine name passes.
func TestVerifyResidue_OwnerShapes(t *testing.T) {
	for _, o := range [][2]string{{"a", "b"}, {"tenant-a", "web.v1"}, {strings.Repeat("a", 63), strings.Repeat("b", 253)}} {
		p := residuePlacement("7d1e0000-0000-4000-8000-000000000001")
		p.OwnerNamespace, p.OwnerName = o[0], o[1]
		if err := hostidentity.VerifyResidue(residueReport(p), 1); err != nil {
			t.Errorf("%v: %v", o, err)
		}
	}
	p := residuePlacement("7d1e0000-0000-4000-8000-000000000001")
	p.OwnerNamespace = strings.Repeat("a", 64)
	if err := hostidentity.VerifyResidue(residueReport(p), 1); err == nil {
		t.Error("a 64-character namespace passed")
	}
}

// TestVerifyAnswer_ResidueRequiredFromPlacementDeleteAgents: an agent of
// PlacementDeleteAgentAPIVersion or later that answers a request that asked
// for the residue report without one is refused (the request lost its
// residue_version in transit, or the agent is faulty); an older agent's
// answer without one stays valid, and no report is needed when none was
// asked for.
func TestVerifyAnswer_ResidueRequiredFromPlacementDeleteAgents(t *testing.T) {
	f := newAnswerFixture(t)
	ha, exp := f.residueAnswer(nil)
	ha.AgentApiVersion = hostidentity.PlacementDeleteAgentAPIVersion
	if _, err := hostidentity.VerifyAnswer(f.sign(t, ha), exp); err == nil {
		t.Fatal("an agent of the placement delete version answered without the residue report it was asked for")
	}
	exp.ResidueVersion = 0
	if _, err := hostidentity.VerifyAnswer(f.sign(t, ha), exp); err != nil {
		t.Fatalf("no report asked for: %v", err)
	}
	ha, exp = f.residueAnswer(nil)
	ha.AgentApiVersion = hostidentity.PlacementDeleteAgentAPIVersion - 1
	if _, err := hostidentity.VerifyAnswer(f.sign(t, ha), exp); err != nil {
		t.Fatalf("an older agent without the report: %v", err)
	}
	ha, exp = f.residueAnswer(residueReport())
	ha.AgentApiVersion = hostidentity.PlacementDeleteAgentAPIVersion
	if _, err := hostidentity.VerifyAnswer(f.sign(t, ha), exp); err != nil {
		t.Fatalf("an agent of the placement delete version with the report: %v", err)
	}
}
