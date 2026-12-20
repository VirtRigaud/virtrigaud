//go:build virtrigaud_dev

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

package server_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/projectbeskar/virtrigaud/internal/agent/answer"
	"github.com/projectbeskar/virtrigaud/internal/agent/clockfloor"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// fencedState is what a refused RESET grant must leave as it was at the
// host: the clock floor and its state, the activated epoch, the lowest
// accepted generation, the log position, the journalled resets and
// probation.
type fencedState struct {
	floor         time.Time
	floorState    clockfloor.StateKind
	hw            opstore.Epoch
	minGeneration uint64
	position      *opstore.EALPosition
	resets        int
	probation     bool
}

// fenced reads e's fenced state.
func (e *resetEnv) fenced(t *testing.T) fencedState {
	t.Helper()
	st := e.floor.Status()
	fs, ok, err := e.store.Fencing(ctx(t))
	require.NoError(t, err)
	require.True(t, ok)
	return fencedState{floor: st.Floor, floorState: st.State, hw: fs.HW, minGeneration: fs.MinGeneration, position: fs.EALPosition,
		resets: fs.ClockResets, probation: fs.Probation}
}

// A RESET grant whose reset record does not carry the approvals of two
// distinct people (one approver named twice, the requester alone, no
// approval at all) is refused at the host, though the reset custody signed
// the grant: the clock floor, the activated epoch, the generation floor and
// the log position are unchanged, and the host enters no probation.
func TestFencingReset_UnapprovedRecordLeavesFencingUnchanged(t *testing.T) {
	for name, edit := range map[string]func(m *providerv1.EALRecord){
		"one approver twice": func(m *providerv1.EALRecord) { m.Approvals[1].IdentityDigest = m.Approvals[0].IdentityDigest },
		"requester only":     func(m *providerv1.EALRecord) { m.Approvals = m.Approvals[:1] },
		"no approval":        func(m *providerv1.EALRecord) { m.Approvals = nil },
	} {
		t.Run(name, func(t *testing.T) {
			e := newResetEnv(t, 365*24*time.Hour)
			ch := e.resetChallenge(t)
			reported := ch.GetFencing().GetClockFloor().AsTime()
			before := e.fenced(t)
			require.Equal(t, clockfloor.StateClockFloorAhead, before.floorState)
			m := e.record(ch.GetChallengeNonce(), reported, time.Now().Add(-time.Second))
			edit(m)
			wantOutcome(t, e.reset(t, m), providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED, answer.ReasonGrantInvalid)
			assert.Equal(t, before, e.fenced(t))
		})
	}
	// The control: the same record with both approvers is applied, and the
	// state the test compares does change.
	e := newResetEnv(t, 365*24*time.Hour)
	ch := e.resetChallenge(t)
	before := e.fenced(t)
	m := e.record(ch.GetChallengeNonce(), ch.GetFencing().GetClockFloor().AsTime(), time.Now().Add(-time.Second))
	wantOutcome(t, e.reset(t, m), providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_APPLIED, "")
	assert.NotEqual(t, before, e.fenced(t))
}
