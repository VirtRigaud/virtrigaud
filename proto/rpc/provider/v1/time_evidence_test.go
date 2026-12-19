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
	"google.golang.org/protobuf/types/known/timestamppb"
)

// These tests pin the authenticated time wire shape: a clock-floor reset
// record's time evidence (ClockFloorReset.time_evidence, TimeEvidence) and
// a time proof's Roughtime reply (TimeProof.roughtime_reply).

func fullTimeEvidence() *TimeEvidence {
	return &TimeEvidence{Source: "rt-a", Protocol: "ietf", KeyDigest: fill(0x01, 32), PublicKey: fill(0x02, 32),
		Blind: fill(0x03, 32), Nonce: fill(0x04, 32), Reply: fill(0x05, 300), RoundTripMs: 42, MaxRoundTripMs: 2000,
		Operator: "Operator A"}
}

func fullClockFloorReset() *ClockFloorReset {
	return &ClockFloorReset{ChallengeNonce: fill(0x06, 16), PreconditionFloor: timestamppb.Now(), ResetFloor: timestamppb.Now(),
		GenerationFloor: 1, CustodySource: "rt-a", IssuerCertDigest: fill(0x07, 32), CustodySourceKeyDigests: [][]byte{fill(0x01, 32)},
		TimeEvidence: []*TimeEvidence{fullTimeEvidence()}, TimeQuorum: 2, TimeToleranceMs: 2000, MaxEvidenceAgeMs: 30000}
}

func TestTimeEvidence_RoundTrip(t *testing.T) {
	proof := &TimeProof{Source: "rt-p", Nonce: fill(0x08, 16), Midpoint: timestamppb.Now(), RadiusMs: 3000, RoughtimeReply: fill(0x09, 400),
		RoughtimeProtocol: "ietf"}
	for _, m := range []proto.Message{fullTimeEvidence(), fullClockFloorReset(), proof} {
		if m != proof {
			assertEveryFieldSet(t, m)
		}
		if got := roundTrip(t, m); !proto.Equal(got, m) {
			t.Errorf("round trip = %v, want %v", got, m)
		}
	}
}

func TestTimeEvidence_FieldNumbersPinned(t *testing.T) {
	checkFields(t, (&TimeEvidence{}).ProtoReflect().Descriptor(), []fieldSpec{
		{"source", 1, protoreflect.StringKind, "", false},
		{"protocol", 2, protoreflect.StringKind, "", false},
		{"key_digest", 3, protoreflect.BytesKind, "", false},
		{"public_key", 4, protoreflect.BytesKind, "", false},
		{"blind", 5, protoreflect.BytesKind, "", false},
		{"nonce", 6, protoreflect.BytesKind, "", false},
		{"reply", 7, protoreflect.BytesKind, "", false},
		{"round_trip_ms", 8, protoreflect.Uint32Kind, "", false},
		{"max_round_trip_ms", 9, protoreflect.Uint32Kind, "", false},
		{"operator", 10, protoreflect.StringKind, "", false},
	}, true)
	checkFields(t, (&ClockFloorReset{}).ProtoReflect().Descriptor(), []fieldSpec{
		{"challenge_nonce", 1, protoreflect.BytesKind, "", false},
		{"precondition_floor", 2, protoreflect.MessageKind, "google.protobuf.Timestamp", false},
		{"reset_floor", 3, protoreflect.MessageKind, "google.protobuf.Timestamp", false},
		{"generation_floor", 4, protoreflect.Uint64Kind, "", false},
		{"custody_source", 5, protoreflect.StringKind, "", false},
		{"issuer_cert_digest", 6, protoreflect.BytesKind, "", false},
		{"custody_source_key_digests", 7, protoreflect.BytesKind, "", true},
		{"time_evidence", 8, protoreflect.MessageKind, "provider.v1.TimeEvidence", true},
		{"time_quorum", 9, protoreflect.Uint32Kind, "", false},
		{"time_tolerance_ms", 10, protoreflect.Uint32Kind, "", false},
		{"max_evidence_age_ms", 11, protoreflect.Uint32Kind, "", false},
	}, true)
	checkFields(t, (&TimeProof{}).ProtoReflect().Descriptor(), []fieldSpec{
		{"source", 1, protoreflect.StringKind, "", false},
		{"nonce", 2, protoreflect.BytesKind, "", false},
		{"midpoint", 3, protoreflect.MessageKind, "google.protobuf.Timestamp", false},
		{"radius_ms", 4, protoreflect.Uint32Kind, "", false},
		{"signature", 5, protoreflect.BytesKind, "", false},
		{"roughtime_reply", 6, protoreflect.BytesKind, "", false},
		{"roughtime_protocol", 7, protoreflect.StringKind, "", false},
	}, true)
}
