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

package answer_test

import (
	"errors"
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/agent/answer"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/agent/trust/trusttest"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// diskState is an admission state of free bytes and inodes against reserves
// of 100 and 10.
func diskState(l opstore.StateDiskLevel, free, inodes uint64) opstore.StateDiskState {
	return opstore.StateDiskState{Level: l, ReserveBytes: 100, ReserveInodes: 10,
		Space: opstore.DiskSpace{FreeBytes: free, TotalBytes: 10_000, FreeInodes: inodes, TotalInodes: 1000}}
}

// TestHostAnswerStateDisk: the state filesystem is in an answer of content
// version 2 only, with the level admission has, and never as fine when it was
// not measured or the store is quarantined.
func TestHostAnswerStateDisk(t *testing.T) {
	p := trusttest.New(t)
	ask := func(t *testing.T, requested uint32, st opstore.StateDiskState, edit func(h *answer.Host)) *providerv1.StoreCapacity {
		t.Helper()
		h := testHost(p)
		h.StoreCapacityRequested, h.StoreCapacity, h.StateDisk = requested, opstore.Capacity{LiveBytes: 10, MaxBytes: 1024}, st
		if edit != nil {
			edit(&h)
		}
		a, err := answer.HostAnswer(h)
		require.NoError(t, err)
		require.NoError(t, hostidentity.VerifyStoreCapacity(a.GetStoreCapacity(), requested, a.GetAgentApiVersion()), "the manager takes it")
		return a.GetStoreCapacity()
	}
	const (
		ok          = providerv1.StateDiskLevel_STATE_DISK_LEVEL_OK
		nearlyLow   = providerv1.StateDiskLevel_STATE_DISK_LEVEL_NEARLY_LOW
		low         = providerv1.StateDiskLevel_STATE_DISK_LEVEL_LOW
		notMeasured = providerv1.StateDiskLevel_STATE_DISK_LEVEL_NOT_MEASURED
	)
	healthy := diskState(opstore.StateDiskOK, 5000, 500)

	t.Run("a request of version 1 gets version 1", func(t *testing.T) {
		c := ask(t, 1, healthy, nil)
		assert.EqualValues(t, 1, c.GetVersion())
		assert.Nil(t, c.GetStateDisk())
	})
	t.Run("a request of a later version gets version 2", func(t *testing.T) {
		c := ask(t, 9, healthy, nil)
		assert.EqualValues(t, 2, c.GetVersion())
		assert.True(t, proto.Equal(&providerv1.StateDisk{FreeBytes: 5000, TotalBytes: 10_000, ReserveBytes: 100, FreeInodes: 500,
			TotalInodes: 1000, ReserveInodes: 10, Level: ok}, c.GetStateDisk()), "%v", c.GetStateDisk())
	})
	for name, tc := range map[string]struct {
		st   opstore.StateDiskState
		want providerv1.StateDiskLevel
	}{
		"four times the reserve":              {diskState(opstore.StateDiskOK, 400, 40), ok},
		"below four times, bytes":             {diskState(opstore.StateDiskOK, 399, 500), nearlyLow},
		"below four times, inodes":            {diskState(opstore.StateDiskOK, 5000, 39), nearlyLow},
		"at the reserve, not refusing":        {diskState(opstore.StateDiskOK, 100, 500), nearlyLow},
		"below the reserve":                   {diskState(opstore.StateDiskLow, 99, 500), low},
		"still refusing, below twice":         {diskState(opstore.StateDiskLow, 199, 500), low},
		"still refusing for inodes":           {diskState(opstore.StateDiskLow, 5000, 19), low},
		"the measurement failed":              {opstore.StateDiskState{Level: opstore.StateDiskUnmeasured, ReserveBytes: 100, ReserveInodes: 10, Err: errors.New("/a/path")}, notMeasured},
		"no measurement at all":               {opstore.StateDiskState{}, notMeasured},
		"numbers the contract does not allow": {opstore.StateDiskState{ReserveBytes: math.MaxUint64, ReserveInodes: 1, Space: opstore.DiskSpace{TotalBytes: 1}}, notMeasured},
	} {
		t.Run(name, func(t *testing.T) {
			d := ask(t, 2, tc.st, nil).GetStateDisk()
			require.NotNil(t, d)
			assert.Equal(t, tc.want, d.GetLevel(), "%v", d)
		})
	}
	t.Run("more free than the size", func(t *testing.T) {
		assert.EqualValues(t, 10_000, ask(t, 2, diskState(opstore.StateDiskOK, 20_000, 500), nil).GetStateDisk().GetFreeBytes())
	})
	for name, edit := range map[string]func(h *answer.Host){
		"a quarantined store": func(h *answer.Host) {
			h.State, h.StateReason = providerv1.AgentState_AGENT_STATE_QUARANTINED, string(journal.LostIOError)
		},
		"a store lost while it ran": func(h *answer.Host) {
			h.State, h.StateReason = providerv1.AgentState_AGENT_STATE_QUARANTINED, string(journal.LostIOError)
			h.View.Lost = journal.LostIOError
		},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, notMeasured, ask(t, 2, healthy, edit).GetStateDisk().GetLevel())
		})
	}
}

// TestStateDiskRulesAreTheAgents: the reserve a store accepts is one the
// contract accepts.
func TestStateDiskRulesAreTheAgents(t *testing.T) {
	assert.EqualValues(t, opstore.MaxStateDiskReserve, hostidentity.MaxStateDiskReserve)
	assert.EqualValues(t, answer.AgentAPIVersion, hostidentity.StateDiskAgentAPIVersion)
}
