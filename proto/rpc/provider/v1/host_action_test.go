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
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/known/timestamppb"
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
		ResidueEnrolmentId: fill(0xb2, 16), DeletedAnswerDigest: fill(0xc1, 32), DeletedEnrolmentId: fill(0xc2, 16),
		ReleasedOpId: fill(0xd1, 16), ReleasedAnswerDigest: fill(0xd2, 32), Approvals: []*EALApproval{fullEALApproval(0xd4)},
		RequestNotAfter: 1767225600}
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
		{"released_op_id", 14, protoreflect.BytesKind, "", false},
		{"released_answer_digest", 15, protoreflect.BytesKind, "", false},
		{"approvals", 16, protoreflect.MessageKind, ealApprovalMessageName, true},
		{"request_not_after", 17, protoreflect.Int64Kind, "", false},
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

// TestHostAction_OperationFieldsPinned pins an operation action's
// operation, whose fields 6 to 9 (the signed answers a gone VirtualMachine's
// operation was named from) are additive: an operation without them encodes
// byte for byte as before they existed.
func TestHostAction_OperationFieldsPinned(t *testing.T) {
	checkFields(t, (&HostActionOperation{}).ProtoReflect().Descriptor(), []fieldSpec{
		{"op_id", 1, protoreflect.BytesKind, "", false},
		{"binding_id", 2, protoreflect.BytesKind, "", false},
		{"vm_uid", 3, protoreflect.StringKind, "", false},
		{"kind", 4, protoreflect.EnumKind, "provider.v1.OperationKind", false},
		{"attempt", 5, protoreflect.Uint64Kind, "", false},
		{"residue_answer_digest", 6, protoreflect.BytesKind, "", false},
		{"residue_verified_at", 7, protoreflect.MessageKind, "google.protobuf.Timestamp", false},
		{"operation_answer_digest", 8, protoreflect.BytesKind, "", false},
		{"operation_verified_at", 9, protoreflect.MessageKind, "google.protobuf.Timestamp", false},
	}, true)
	m := &HostActionOperation{OpId: fill(0x0c, 16), BindingId: fill(0x9a, 16), VmUid: "vm", Kind: OperationKind_OPERATION_KIND_CREATE,
		Attempt: 1, ResidueAnswerDigest: fill(0xb1, 32), ResidueVerifiedAt: timestamppb.New(time.Unix(1700000000, 0)),
		OperationAnswerDigest: fill(0xa1, 32), OperationVerifiedAt: timestamppb.New(time.Unix(1700000001, 0))}
	assertEveryFieldSet(t, m)
	if got := roundTrip(t, m); !proto.Equal(got, m) {
		t.Errorf("round trip = %v, want %v", got, m)
	}
	plain := &HostActionOperation{OpId: fill(0x0c, 16), BindingId: fill(0x9a, 16), VmUid: "vm", Kind: OperationKind_OPERATION_KIND_CREATE,
		Attempt: 1}
	got, err := proto.MarshalOptions{Deterministic: true}.Marshal(plain)
	if err != nil {
		t.Fatal(err)
	}
	want := []byte{0x0a, 16}
	want = append(want, fill(0x0c, 16)...)
	want = append(want, 0x12, 16)
	want = append(want, fill(0x9a, 16)...)
	want = append(want, 0x1a, 2, 'v', 'm', 0x20, byte(OperationKind_OPERATION_KIND_CREATE), 0x28, 1)
	if !bytes.Equal(got, want) {
		t.Errorf("an operation without the gone-VM fields encodes as %x, want %x", got, want)
	}
}
