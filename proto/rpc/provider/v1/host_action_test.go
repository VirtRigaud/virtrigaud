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
	"bytes"
	"testing"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// These tests pin the host action record payload (HostAction, the payload
// of an EAL_RECORD_KIND_HOST_ACTION authority log record) and its placement
// delete part (HostActionPlacementDelete), which a host verifies before it
// admits the Delete of a placement whose VirtualMachine is gone.

const hostActionPlacementDeleteName = "provider.v1.HostActionPlacementDelete"

func fullHostActionPlacementDelete() *HostActionPlacementDelete {
	return &HostActionPlacementDelete{VmUid: "7d1e0000-0000-4000-8000-000000000001", BindingId: fill(0x9a, 16),
		OpId: fill(0x0c, 16), AllowRunning: true, OwnerNamespace: "tenant-a", OwnerName: "web-1", EvidenceDigest: fill(0xe1, 32),
		PlacementAnswerDigest: fill(0xa1, 32), PlacementEnrolmentId: fill(0xa2, 16), ResidueAnswerDigest: fill(0xb1, 32),
		ResidueEnrolmentId: fill(0xb2, 16), DeletedAnswerDigest: fill(0xc1, 32), DeletedEnrolmentId: fill(0xc2, 16)}
}

func TestHostAction_PlacementDeleteRoundTrip(t *testing.T) {
	m := fullHostActionPlacementDelete()
	assertEveryFieldSet(t, m)
	if got := roundTrip(t, m); !proto.Equal(got, m) {
		t.Errorf("round trip = %v, want %v", got, m)
	}
	a := &HostAction{Action: "placement_delete", StoreId: fill(0x5e, 16), PlacementDelete: m}
	if got := roundTrip(t, a); !proto.Equal(got, a) {
		t.Errorf("round trip = %v, want %v", got, a)
	}
	if (&HostAction{}).GetPlacementDelete() != nil {
		t.Error("an unset placement delete is not nil")
	}
}

func TestHostAction_FieldNumbersPinned(t *testing.T) {
	checkFields(t, (&HostAction{}).ProtoReflect().Descriptor(), []fieldSpec{
		{"action", 1, protoreflect.StringKind, "", false},
		{"store_id", 2, protoreflect.BytesKind, "", false},
		{"target_counter", 3, protoreflect.Uint64Kind, "", false},
		{"counter", 4, protoreflect.Uint64Kind, "", false},
		{"finished", 5, protoreflect.BoolKind, "", false},
		{"completed", 6, protoreflect.BoolKind, "", false},
		{"rekey_request", 7, protoreflect.StringKind, "", false},
		{"operation", 8, protoreflect.MessageKind, "provider.v1.HostActionOperation", false},
		{"claim_release", 9, protoreflect.MessageKind, "provider.v1.HostActionClaimRelease", false},
		{"placement_delete", 10, protoreflect.MessageKind, hostActionPlacementDeleteName, false},
	}, true)
	checkFields(t, (&HostActionPlacementDelete{}).ProtoReflect().Descriptor(), []fieldSpec{
		{"vm_uid", 1, protoreflect.StringKind, "", false},
		{"binding_id", 2, protoreflect.BytesKind, "", false},
		{"op_id", 3, protoreflect.BytesKind, "", false},
		{"allow_running", 4, protoreflect.BoolKind, "", false},
		{"owner_namespace", 5, protoreflect.StringKind, "", false},
		{"owner_name", 6, protoreflect.StringKind, "", false},
		{"evidence_digest", 7, protoreflect.BytesKind, "", false},
		{"placement_answer_digest", 8, protoreflect.BytesKind, "", false},
		{"placement_enrolment_id", 9, protoreflect.BytesKind, "", false},
		{"residue_answer_digest", 10, protoreflect.BytesKind, "", false},
		{"residue_enrolment_id", 11, protoreflect.BytesKind, "", false},
		{"deleted_answer_digest", 12, protoreflect.BytesKind, "", false},
		{"deleted_enrolment_id", 13, protoreflect.BytesKind, "", false},
	}, true)
	if got := string((&HostActionPlacementDelete{}).ProtoReflect().Descriptor().FullName()); got != hostActionPlacementDeleteName {
		t.Errorf("HostActionPlacementDelete full name = %q", got)
	}
}

// TestHostAction_UnsetPlacementDeleteEncodesAsBefore: a record of every
// other action encodes byte for byte as before the field existed, so the
// digests of records already in an authority log do not change.
func TestHostAction_UnsetPlacementDeleteEncodesAsBefore(t *testing.T) {
	a := &HostAction{Action: "jump_approval", StoreId: fill(0x5e, 16), TargetCounter: 9}
	got, err := proto.MarshalOptions{Deterministic: true}.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	want := []byte{0x0a, 13}
	want = append(want, "jump_approval"...)
	want = append(want, 0x12, 16)
	want = append(want, fill(0x5e, 16)...)
	want = append(want, 0x18, 9)
	if !bytes.Equal(got, want) {
		t.Errorf("encoding = %x, want %x", got, want)
	}
}
