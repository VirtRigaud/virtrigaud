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
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	infrav1alpha1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1alpha1"
)

// fencingKinds are the authority log record kinds a clock-floor reset, or
// anything that moves the fencing floor or the generation, writes.
var fencingKinds = []LogRecordKind{LogRecordRequestConsumed, LogRecordGenerationBatchOpen, LogRecordGenerationBatchClose,
	LogRecordClockFloorReset, LogRecordGenerationAdvance, LogRecordIssuerCertified, LogRecordCeremony, LogRecordHostAction}

// generationOf is the part of a floor record that fences: the generation and
// the highest generation issued.
type generationOf struct{ issued, generation uint64 }

// fencingSnapshot is what an unauthorised clock-floor reset must leave as
// it was: every Provider's floor record's generations, the Lease's
// generation, each log's fencing records by kind, and the simulated host's
// clock floor and the orders it received. (An approved request's recovery
// policy record is an ordinary record and may be appended.)
type fencingSnapshot struct {
	lease     uint64
	floors    map[string]generationOf
	kinds     map[string]map[LogRecordKind]int
	hostFloor time.Time
	orders    int
}

// snapshot reads f's fencing state.
func (f *resetFixture) snapshot(t *testing.T) fencingSnapshot {
	t.Helper()
	s := fencingSnapshot{lease: leaseGen(t, f.admin, f.ns), floors: map[string]generationOf{}, kinds: map[string]map[LogRecordKind]int{}}
	for _, uid := range []string{string(f.provider.UID), string(f.other.UID)} {
		fl := floorOf(t, f.admin, f.ns, uid)
		s.floors[uid] = generationOf{issued: fl.issued, generation: fl.generation}
		all := f.kinds(uid)
		s.kinds[uid] = map[LogRecordKind]int{}
		for _, k := range fencingKinds {
			s.kinds[uid][k] = all[k]
		}
	}
	f.hosts.mu.Lock()
	defer f.hosts.mu.Unlock()
	s.hostFloor, s.orders = f.hosts.floors["h-ch"], len(f.hosts.orders["h-ch"])
	return s
}

// A clock-floor reset that is not authorised leaves the fencing floor and
// the epoch as they were: one without an approval, one approved only by its
// requester, and one whose authenticated time has no quorum (a reset time
// source does not answer) are never consumed, open no batch, write no reset
// record, advance no generation and send the host nothing, whatever the
// number of reconciles.
func TestReset_UnauthorisedLeavesFencingUnchanged(t *testing.T) {
	ctx := context.Background()
	f := newResetFixture(t, time.Nanosecond)
	fileUnapproved := func(name string) *infrav1alpha1.FencingRecoveryRequest {
		return f.file(alice, name, func(r *infrav1alpha1.FencingRecoveryRequest) {
			r.Spec.Action = infrav1alpha1.ActionClockFloorReset
			r.Spec.Reason = "the host's clock floor was poisoned by a bad NTP server"
			r.Spec.Parameters = &infrav1alpha1.RecoveryParameters{ClockFloorReset: &infrav1alpha1.ClockFloorResetParameters{
				Host: "h-ch", ObservedFloor: metav1.NewTime(poisoned.Add(-time.Hour))}}
		})
	}
	unchanged := func(name string, req *infrav1alpha1.FencingRecoveryRequest, before fencingSnapshot) {
		t.Helper()
		for i := 0; i < 3; i++ {
			require.NoError(t, f.reconcile(req), name)
		}
		after := f.snapshot(t)
		assert.Equal(t, before, after, "%s: the fencing state is unchanged", name)
		assert.Nil(t, f.batchIn(string(f.provider.UID)), "%s: no batch is open", name)
		assert.Nil(t, f.resetRecord(string(f.provider.UID), string(req.UID)), "%s: no reset record", name)
		h, err := f.auth.RecoveryHistory(ctx, string(f.provider.UID))
		require.NoError(t, err)
		assert.False(t, h.Consumed[string(req.UID)], "%s: not consumed", name)
		assert.Zero(t, f.hosts.appliedCount("h-ch"), "%s: the host applied nothing", name)
	}

	before := f.snapshot(t)
	none := fileUnapproved("no-approval")
	unchanged("no approval", none, before)
	assert.Equal(t, infrav1alpha1.PhasePending, f.get(none).Status.Phase)

	self := fileUnapproved("self-approved")
	f.approve(alice, self, infrav1alpha1.DecisionApprove, nil)
	unchanged("approved by its requester only", self, before)
	assert.Equal(t, infrav1alpha1.PhasePending, f.get(self).Status.Phase)

	// Approved, but one of the two reset time sources does not answer:
	// no authenticated floor, so the request waits.
	f.times[1].err = errors.New("the time source does not answer")
	noQuorum := f.fileReset("no-time-quorum", f.provider, "h-ch")
	unchanged("no time quorum", noQuorum, before)
	got := f.get(noQuorum)
	assert.Equal(t, infrav1alpha1.PhaseApproved, got.Status.Phase)
	c := execCondition(got)
	require.NotNil(t, c)
	assert.Equal(t, ReasonPreconditionFailed, c.Reason)

	// The control: once the source answers again, the same request is
	// consumed and its batch opens, which the snapshot sees.
	f.times[1].err = nil
	got = f.consume(noQuorum)
	assert.Equal(t, infrav1alpha1.PhaseAwaitingIssuer, got.Status.Phase, "%+v", execCondition(got))
	assert.NotEqual(t, before, f.snapshot(t), "an authorised reset is seen by the snapshot")
}
