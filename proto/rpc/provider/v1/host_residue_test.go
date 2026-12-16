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

package providerv1

import (
	"testing"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// These tests pin the host residue report wire shape: ResidueReport,
// ResidueCount and ResiduePlacement, carried in HostAnswer.residue, asked
// for by GetHostInfoRequest.residue_version.

const (
	residueReportMessageName    = "provider.v1.ResidueReport"
	residueCountMessageName     = "provider.v1.ResidueCount"
	residuePlacementMessageName = "provider.v1.ResiduePlacement"
)

func fullResidueCount() *ResidueCount {
	return &ResidueCount{Class: ResidueClass_RESIDUE_CLASS_UNRECORDED, Kind: ResidueKind_RESIDUE_KIND_TAP, Count: 3}
}

func fullResiduePlacement() *ResiduePlacement {
	return &ResiduePlacement{VmUid: "7d1e0000-0000-4000-8000-000000000001", BindingId: fill(0x9a, 16),
		ProviderUid: "3f0c0000-0000-4000-8000-000000000002", OwnerNamespace: "tenant-a", OwnerName: "web-1",
		Presence: VMPresence_VM_PRESENCE_PRESENT, BusyOpId: fill(0x0b, 16),
		BusyState: OperationRecordState_OPERATION_RECORD_STATE_OUTCOME_UNKNOWN, VmmRunning: true,
		ItemKinds: 1<<ResidueKind_RESIDUE_KIND_STORE_RECORD | 1<<ResidueKind_RESIDUE_KIND_TAP,
		Class:     ResidueClass_RESIDUE_CLASS_INCONSISTENT}
}

func fullResidueReport() *ResidueReport {
	return &ResidueReport{RequestedVersion: 1, Version: 1, State: ResidueReportState_RESIDUE_REPORT_STATE_MEASURED,
		SnapshotAgeSeconds: 12, TapListOverflow: true, Counts: []*ResidueCount{fullResidueCount()}, OverLimit: true,
		Placements: []*ResiduePlacement{fullResiduePlacement()}}
}

func TestResidueReport_RoundTrip(t *testing.T) {
	for _, m := range []proto.Message{fullResidueReport(), fullResidueCount(), fullResiduePlacement()} {
		assertEveryFieldSet(t, m)
		if got := roundTrip(t, m); !proto.Equal(got, m) {
			t.Errorf("round trip = %v, want %v", got, m)
		}
	}
	if got := roundTrip(t, &GetHostInfoRequest{HostId: "h"}).GetResidueVersion(); got != 0 {
		t.Errorf("unset residue_version = %d, want 0", got)
	}
	if got := roundTrip(t, &GetHostInfoRequest{HostId: "h", AnswerNonce: fill(0x01, 16), ResidueVersion: 1}).GetResidueVersion(); got != 1 {
		t.Errorf("residue_version = %d, want 1", got)
	}
	if (&HostAnswer{}).GetResidue() != nil {
		t.Error("an unset residue report is not nil")
	}
	// A report that holds nothing (not measured) still round-trips as a
	// present message.
	nm := &HostAnswer{Residue: &ResidueReport{RequestedVersion: 1, Version: 1, State: ResidueReportState_RESIDUE_REPORT_STATE_NOT_MEASURED}}
	if got := roundTrip(t, nm).GetResidue(); got == nil {
		t.Error("a residue report without counts decoded as absent")
	}
}

func TestResidueReport_FieldNumbersPinned(t *testing.T) {
	checkFields(t, (&ResidueReport{}).ProtoReflect().Descriptor(), []fieldSpec{
		{"requested_version", 1, protoreflect.Uint32Kind, "", false},
		{"version", 2, protoreflect.Uint32Kind, "", false},
		{"state", 3, protoreflect.EnumKind, "provider.v1.ResidueReportState", false},
		{"snapshot_age_seconds", 4, protoreflect.Uint32Kind, "", false},
		{"tap_list_overflow", 5, protoreflect.BoolKind, "", false},
		{"counts", 6, protoreflect.MessageKind, residueCountMessageName, true},
		{"over_limit", 7, protoreflect.BoolKind, "", false},
		{"placements", 8, protoreflect.MessageKind, residuePlacementMessageName, true},
	}, true)
	checkFields(t, (&ResidueCount{}).ProtoReflect().Descriptor(), []fieldSpec{
		{"class", 1, protoreflect.EnumKind, "provider.v1.ResidueClass", false},
		{"kind", 2, protoreflect.EnumKind, "provider.v1.ResidueKind", false},
		{"count", 3, protoreflect.Uint32Kind, "", false},
	}, true)
	checkFields(t, (&ResiduePlacement{}).ProtoReflect().Descriptor(), []fieldSpec{
		{"vm_uid", 1, protoreflect.StringKind, "", false},
		{"binding_id", 2, protoreflect.BytesKind, "", false},
		{"provider_uid", 3, protoreflect.StringKind, "", false},
		{"owner_namespace", 4, protoreflect.StringKind, "", false},
		{"owner_name", 5, protoreflect.StringKind, "", false},
		{"presence", 6, protoreflect.EnumKind, "provider.v1.VMPresence", false},
		{"busy_op_id", 7, protoreflect.BytesKind, "", false},
		{"busy_state", 8, protoreflect.EnumKind, "provider.v1.OperationRecordState", false},
		{"vmm_running", 9, protoreflect.BoolKind, "", false},
		{"item_kinds", 10, protoreflect.Uint32Kind, "", false},
		{"class", 11, protoreflect.EnumKind, "provider.v1.ResidueClass", false},
	}, true)
	if got := string((&ResidueReport{}).ProtoReflect().Descriptor().FullName()); got != residueReportMessageName {
		t.Errorf("ResidueReport full name = %q", got)
	}
}

func TestResidueReport_EnumValuesPinned(t *testing.T) {
	checkEnum(t, ResidueReportState(0).Descriptor(), []protoreflect.Name{
		"RESIDUE_REPORT_STATE_UNSPECIFIED",
		"RESIDUE_REPORT_STATE_MEASURED",
		"RESIDUE_REPORT_STATE_NOT_MEASURED",
	})
	checkEnum(t, ResidueClass(0).Descriptor(), []protoreflect.Name{
		"RESIDUE_CLASS_UNSPECIFIED",
		"RESIDUE_CLASS_OWNED",
		"RESIDUE_CLASS_TOMBSTONED",
		"RESIDUE_CLASS_UNRECORDED",
		"RESIDUE_CLASS_INCONSISTENT",
	})
	checkEnum(t, ResidueKind(0).Descriptor(), []protoreflect.Name{
		"RESIDUE_KIND_UNSPECIFIED",
		"RESIDUE_KIND_STORE_RECORD",
		"RESIDUE_KIND_EXECUTOR_RECORD",
		"RESIDUE_KIND_UID_CLAIM",
		"RESIDUE_KIND_VM_LEAF",
		"RESIDUE_KIND_RUNTIME_DIR",
		"RESIDUE_KIND_STORAGE_BINDING",
		"RESIDUE_KIND_TAP",
		"RESIDUE_KIND_FILTER_CHAIN",
		"RESIDUE_KIND_TEMP_FILE",
	})
}
