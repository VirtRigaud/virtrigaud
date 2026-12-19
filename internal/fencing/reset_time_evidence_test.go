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

package fencing

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// evidenceReset reads the reset floor of w's reset sources through its
// clock (rt-b down: two of three answer) and returns the reset content the
// executor records, with the auditor's copy of the keys.
func evidenceReset(t *testing.T, w *rtWorld) (*ClockFloorReset, map[string]ed25519.PublicKey) {
	t.Helper()
	w.setDown("rt-b", true)
	e := &ResetExecutor{TimeSources: w.resetSources(), TimeQuorum: 2, Clock: w.clock}
	floor, src, err := e.authenticatedFloor(context.Background())
	require.NoError(t, err)
	require.NoError(t, e.requireResetEvidence(src))
	keys := map[string]ed25519.PublicKey{}
	for _, s := range w.cfg.Sources {
		keys[s.Name] = s.Key()
	}
	return &ClockFloorReset{ResetFloor: floor, CustodySource: src.names, CustodySourceKeyDigests: src.keys,
		TimeEvidence: src.evidence}, keys
}

// A reset read through the clock carries one entry per custody source in
// query order; the evidence verifies from the record content alone, after
// a round trip through the record's wire form, and against the auditor's
// own keys.
func TestResetTimeEvidence_Verifies(t *testing.T) {
	w := newRTWorld(t)
	r, keys := evidenceReset(t, w)
	assert.Equal(t, "rt-a,rt-c", r.CustodySource)
	require.Len(t, r.TimeEvidence, 2)
	assert.Equal(t, "rt-a", r.TimeEvidence[0].Source)
	assert.Equal(t, "rt-c", r.TimeEvidence[1].Source)
	require.NoError(t, VerifyResetTimeEvidence(r, nil))
	require.NoError(t, VerifyResetTimeEvidence(r, keys))
	require.NoError(t, checkResetEvidence(r))

	msgs, err := timeEvidenceMessages(r.TimeEvidence)
	require.NoError(t, err)
	wire, err := proto.Marshal(&providerv1.ClockFloorReset{TimeEvidence: msgs})
	require.NoError(t, err)
	var back providerv1.ClockFloorReset
	require.NoError(t, proto.Unmarshal(wire, &back))
	evs, err := timeEvidenceOf(back.GetTimeEvidence())
	require.NoError(t, err)
	r2 := *r
	r2.TimeEvidence = evs
	require.NoError(t, VerifyResetTimeEvidence(&r2, keys))

	back.TimeEvidence[0].KeyDigest[0] ^= 1
	_, err = timeEvidenceOf(back.GetTimeEvidence())
	require.ErrorIs(t, err, errRecordInvalid, "a key digest that is not the key's")
	require.ErrorIs(t, VerifyResetTimeEvidence(&ClockFloorReset{CustodySource: "a"}, nil), errNoTimeEvidence)
}

// Every tampering of the evidence is refused, and checkReset refuses it
// (guard fencing-reset-evidence-verified).
func TestResetTimeEvidence_TamperedRefused(t *testing.T) {
	w := newRTWorld(t)
	r, keys := evidenceReset(t, w)
	otherPub, _, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	for name, mut := range map[string]func(r *ClockFloorReset){
		"altered reply":        func(r *ClockFloorReset) { r.TimeEvidence[1].Reply[len(r.TimeEvidence[1].Reply)/2] ^= 1 },
		"another blind":        func(r *ClockFloorReset) { r.TimeEvidence[0].Blind[0] ^= 1 },
		"reordered":            func(r *ClockFloorReset) { r.TimeEvidence[0], r.TimeEvidence[1] = r.TimeEvidence[1], r.TimeEvidence[0] },
		"missing entry":        func(r *ClockFloorReset) { r.TimeEvidence = r.TimeEvidence[:1] },
		"another key":          func(r *ClockFloorReset) { r.TimeEvidence[0].PublicKey = otherPub },
		"not a custody source": func(r *ClockFloorReset) { r.TimeEvidence[1].Source = "rt-b" },
		"round trip above":     func(r *ClockFloorReset) { r.TimeEvidence[0].RoundTrip = r.TimeEvidence[0].MaxRoundTrip + time.Second },
		"bound above limit":    func(r *ClockFloorReset) { r.TimeEvidence[0].MaxRoundTrip = time.Minute },
		"bad protocol":         func(r *ClockFloorReset) { r.TimeEvidence[0].Protocol = "draft-15" },
		"no operator":          func(r *ClockFloorReset) { r.TimeEvidence[0].Operator = "" },
	} {
		t.Run(name, func(t *testing.T) {
			c := *r
			c.TimeEvidence = cloneEvidence(r.TimeEvidence)
			mut(&c)
			require.ErrorIs(t, VerifyResetTimeEvidence(&c, nil), errRecordInvalid)
			require.Error(t, checkResetEvidence(&c))
		})
	}
	// An auditor whose key for a source differs refuses the evidence.
	k2 := map[string]ed25519.PublicKey{"rt-a": keys["rt-c"], "rt-c": keys["rt-c"]}
	require.ErrorIs(t, VerifyResetTimeEvidence(r, k2), errRecordInvalid)
}

// A reset floor the evidence does not support is refused (guard
// fencing-reset-evidence-floor).
func TestResetTimeEvidence_FloorSupported(t *testing.T) {
	w := newRTWorld(t)
	r, _ := evidenceReset(t, w)
	for name, floor := range map[string]time.Time{
		"an hour early": r.ResetFloor.Add(-time.Hour),
		"an hour late":  r.ResetFloor.Add(time.Hour),
	} {
		c := *r
		c.ResetFloor = floor
		require.ErrorIs(t, VerifyResetTimeEvidence(&c, nil), errRecordInvalid, name)
	}
}

// A reset read through the clock without the evidence of every custody
// source is refused before it is recorded (guard
// fencing-reset-evidence-required); a reset without a clock needs none.
func TestResetTimeEvidence_Required(t *testing.T) {
	w := newRTWorld(t)
	r, _ := evidenceReset(t, w)
	e := &ResetExecutor{Clock: w.clock}
	require.Error(t, e.requireResetEvidence(custodySources{names: r.CustodySource, keys: r.CustodySourceKeyDigests}))
	require.Error(t, e.requireResetEvidence(custodySources{names: r.CustodySource, keys: r.CustodySourceKeyDigests,
		evidence: r.TimeEvidence[:1]}))
	require.NoError(t, e.requireResetEvidence(custodySources{names: r.CustodySource, evidence: r.TimeEvidence}))
	require.NoError(t, (&ResetExecutor{}).requireResetEvidence(custodySources{names: "a,b"}))
}
