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

package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	"github.com/projectbeskar/virtrigaud/internal/obs/metrics"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// The reserve of diskReport.
const (
	testReserveBytes  = 1 << 20
	testReserveInodes = 10
)

// diskReport is a report of free bytes and of free inodes of 10,000; refusing
// is whether the agent refuses new operations.
func diskReport(free, inodes uint64, refusing bool) *providerv1.StateDisk {
	d := &providerv1.StateDisk{FreeBytes: free, TotalBytes: 1 << 40, ReserveBytes: testReserveBytes, FreeInodes: inodes, TotalInodes: 10_000,
		ReserveInodes: testReserveInodes}
	d.Level = hostidentity.StateDiskLevelOf(d, refusing)
	return d
}

func diskReportNotMeasured() *providerv1.StateDisk {
	return &providerv1.StateDisk{Level: providerv1.StateDiskLevel_STATE_DISK_LEVEL_NOT_MEASURED}
}

// newDiskFixture is a Host whose agent reports a store of live bytes (of
// 1000) and the state filesystem disk points to.
func newDiskFixture(t *testing.T, live *uint64, disk **providerv1.StateDisk) *invFixture {
	t.Helper()
	f := newInvFixture(t, testPolicy(t))
	t.Cleanup(func() { metrics.DeleteHostAgentStateDisk(clusteredNS, "host-alpha") })
	f.signed.storeCapacity = func() *providerv1.StoreCapacity { return capacityOf(*live) }
	f.signed.stateDisk = func() *providerv1.StateDisk { return *disk }
	return f
}

// diskEvents returns the recorded events of the AgentStateDiskPressure
// reasons.
func diskEvents(f *invFixture) []string {
	var out []string
	for _, e := range drainEvents(f.events) {
		if strings.Contains(e, " "+reasonStateDiskNearlyLow+" ") || strings.Contains(e, " "+reasonStateDiskLow+" ") ||
			strings.Contains(e, " "+reasonStateDiskNotMeasured+" ") {
			out = append(out, e)
		}
	}
	return out
}

// diskGauges returns the state filesystem gauges of the fixture's Host that
// exist, by the end of their name.
func diskGauges(t *testing.T) map[string]float64 {
	t.Helper()
	out := map[string]float64{}
	for _, name := range []string{"free_bytes", "reserve_bytes", "free_inodes", "reserve_inodes", "refusing", "not_measured"} {
		if v, ok := gaugeValue(t, "virtrigaud_host_agent_state_disk_"+name, map[string]string{"namespace": clusteredNS, "host": "host-alpha"}); ok {
			out[name] = v
		}
	}
	return out
}

// Each verified report sets AgentStateDiskPressure by the agent's level: the
// numbers and what to do are in the message, one Warning event marks each rise
// in severity, and once True the condition clears only at five times the
// reserve. The store's own condition is untouched.
func TestHostStateDisk_Transitions(t *testing.T) {
	const r = testReserveBytes
	live, disk := uint64(10), diskReport(100*r, 5000, false)
	f := newDiskFixture(t, &live, &disk)
	h := f.reconcile(t)
	assert.EqualValues(t, 2, f.lastQuery(t).StoreCapacityVersion)
	c := requireCond(t, h, HostConditionAgentStateDiskPressure, metav1.ConditionFalse, reasonStateDiskOK)
	assert.Contains(t, c.Message, "100.0 MiB of 1048576.0 MiB free, reserve 1.0 MiB; 5000 of 10000 inodes free, reserve 10")

	for _, s := range []struct {
		name   string
		disk   *providerv1.StateDisk
		status metav1.ConditionStatus
		reason string
		event  bool
	}{
		{"at four times", diskReport(4*r, 5000, false), metav1.ConditionFalse, reasonStateDiskOK, false},
		{"below four times", diskReport(4*r-1, 5000, false), metav1.ConditionTrue, reasonStateDiskNearlyLow, true},
		{"the agent says OK, below five times", diskReport(5*r-1, 5000, false), metav1.ConditionTrue, reasonStateDiskNearlyLow, false},
		{"low", diskReport(r-1, 5000, true), metav1.ConditionTrue, reasonStateDiskLow, true},
		{"still refusing below twice", diskReport(2*r-1, 5000, true), metav1.ConditionTrue, reasonStateDiskLow, false},
		{"accepting again", diskReport(2*r, 5000, false), metav1.ConditionTrue, reasonStateDiskNearlyLow, false},
		{"cleared", diskReport(5*r, 5000, false), metav1.ConditionFalse, reasonStateDiskOK, false},
		{"few inodes", diskReport(100*r, 39, false), metav1.ConditionTrue, reasonStateDiskNearlyLow, true},
		{"too few inodes", diskReport(100*r, 9, true), metav1.ConditionTrue, reasonStateDiskLow, true},
		{"not measured", diskReportNotMeasured(), metav1.ConditionUnknown, reasonStateDiskNotMeasured, true},
		{"measured again", diskReport(100*r, 5000, false), metav1.ConditionFalse, reasonStateDiskOK, false},
		{"low at once", diskReport(0, 5000, true), metav1.ConditionTrue, reasonStateDiskLow, true},
	} {
		disk = s.disk
		f.clock.advance(time.Second)
		h := f.reconcile(t)
		c := requireCond(t, h, HostConditionAgentStateDiskPressure, s.status, s.reason)
		requireCond(t, h, HostConditionAgentStorePressure, metav1.ConditionFalse, reasonStoreCapacityOK)
		switch s.status {
		case metav1.ConditionTrue:
			assert.Contains(t, c.Message, "neither a compaction nor a re-key gives disk space back", s.name)
			assert.Contains(t, c.Message, stateDiskDoc, s.name)
		case metav1.ConditionUnknown:
			assert.Equal(t, stateDiskFailedMessage, c.Message, s.name)
		}
		ev := diskEvents(f)
		if !s.event {
			assert.Empty(t, ev, s.name)
			continue
		}
		require.Len(t, ev, 1, s.name)
		assert.True(t, strings.HasPrefix(ev[0], corev1.EventTypeWarning+" "+s.reason+" "), ev[0])
	}
}

// A full store and a low state filesystem both show, each in its own
// condition, and each goes by itself.
func TestHostStateDisk_BothPressures(t *testing.T) {
	live, disk := uint64(1001), diskReport(0, 5000, true)
	f := newDiskFixture(t, &live, &disk)
	h := f.reconcile(t)
	requireCond(t, h, HostConditionAgentStorePressure, metav1.ConditionTrue, reasonStoreFull)
	requireCond(t, h, HostConditionAgentStateDiskPressure, metav1.ConditionTrue, reasonStateDiskLow)
	disk = diskReport(1<<39, 5000, false)
	f.clock.advance(time.Second)
	h = f.reconcile(t)
	requireCond(t, h, HostConditionAgentStorePressure, metav1.ConditionTrue, reasonStoreFull)
	requireCond(t, h, HostConditionAgentStateDiskPressure, metav1.ConditionFalse, reasonStateDiskOK)
	live, disk = 10, diskReport(0, 5000, true)
	f.clock.advance(time.Second)
	h = f.reconcile(t)
	requireCond(t, h, HostConditionAgentStorePressure, metav1.ConditionFalse, reasonStoreCapacityOK)
	requireCond(t, h, HostConditionAgentStateDiskPressure, metav1.ConditionTrue, reasonStateDiskLow)
}

// An agent older than the report (store capacity version 1) sets nothing; one
// that replaces a newer agent makes the condition Unknown, never OK.
func TestHostStateDisk_OlderAgent(t *testing.T) {
	live, disk := uint64(10), diskReport(1<<39, 5000, false)
	f := newDiskFixture(t, &live, &disk)
	report := f.signed.stateDisk
	f.signed.stateDisk = nil
	h := f.reconcile(t)
	requireCond(t, h, HostConditionAgentAnswer, metav1.ConditionTrue, reasonHostAnswerVerified)
	requireCond(t, h, HostConditionAgentStorePressure, metav1.ConditionFalse, reasonStoreCapacityOK)
	assert.Nil(t, meta.FindStatusCondition(h.Status.Conditions, HostConditionAgentStateDiskPressure))
	assert.Empty(t, diskGauges(t))

	f.signed.stateDisk = report
	f.clock.advance(time.Second)
	requireCond(t, f.reconcile(t), HostConditionAgentStateDiskPressure, metav1.ConditionFalse, reasonStateDiskOK)
	f.signed.stateDisk = nil
	f.clock.advance(time.Second)
	requireCond(t, f.reconcile(t), HostConditionAgentStateDiskPressure, metav1.ConditionUnknown, reasonStateDiskNotReported)
	assert.Empty(t, diskGauges(t))
}

// An OK is never shown as current once the host's answers no longer verify,
// or its agent signs that its store is quarantined, whatever that answer says
// about the disk. A True stays until a verified answer lifts it.
func TestHostStateDisk_NeverAnOldOK(t *testing.T) {
	for name, tc := range map[string]struct {
		edit   func(f *invFixture, disk **providerv1.StateDisk)
		reason string
		// keepsTrue: a True is kept.
		keepsTrue bool
	}{
		"the heartbeat fails": {func(f *invFixture, _ **providerv1.StateDisk) {
			f.signed.hostErr = contracts.NewRetryableError("getHostInfo: connection refused", nil)
		}, reasonStateDiskStale, true},
		"the answer does not verify": {func(f *invFixture, _ **providerv1.StateDisk) { f.signed.unsigned = true }, reasonStateDiskStale, true},
		"a level that contradicts its numbers": {func(_ *invFixture, disk **providerv1.StateDisk) {
			*disk = diskReport(0, 5000, true)
			(*disk).Level = providerv1.StateDiskLevel_STATE_DISK_LEVEL_OK
		}, reasonStateDiskStale, true},
		"the trust state is unreadable": {func(f *invFixture, _ **providerv1.StateDisk) {
			f.r.HostAnswers.Trust = &unreadableTrustOf{HostTrustSource: f.r.HostAnswers.Trust}
		}, reasonStateDiskStale, true},
		"the store is quarantined": {func(f *invFixture, disk **providerv1.StateDisk) {
			f.signed.host.state = providerv1.AgentState_AGENT_STATE_QUARANTINED
			*disk = diskReport(1<<39, 5000, false)
		}, reasonStateDiskNotMeasured, false},
	} {
		t.Run(name, func(t *testing.T) {
			live, disk := uint64(10), diskReport(1<<39, 5000, false)
			f := newDiskFixture(t, &live, &disk)
			requireCond(t, f.reconcile(t), HostConditionAgentStateDiskPressure, metav1.ConditionFalse, reasonStateDiskOK)
			require.Len(t, diskGauges(t), 6)
			tc.edit(f, &disk)
			f.clock.advance(time.Second)
			requireCond(t, f.reconcile(t), HostConditionAgentStateDiskPressure, metav1.ConditionUnknown, tc.reason)
			assert.Empty(t, diskGauges(t))
		})
		if !tc.keepsTrue {
			continue
		}
		t.Run(name+", low before", func(t *testing.T) {
			live, disk := uint64(10), diskReport(0, 5000, true)
			f := newDiskFixture(t, &live, &disk)
			requireCond(t, f.reconcile(t), HostConditionAgentStateDiskPressure, metav1.ConditionTrue, reasonStateDiskLow)
			diskEvents(f)
			tc.edit(f, &disk)
			f.clock.advance(time.Second)
			requireCond(t, f.reconcile(t), HostConditionAgentStateDiskPressure, metav1.ConditionTrue, reasonStateDiskLow)
			assert.Empty(t, diskEvents(f))
			assert.Empty(t, diskGauges(t))
		})
	}
}

// A Host whose answers can no longer be checked at all has neither the
// condition nor the gauges.
func TestHostStateDisk_Removed(t *testing.T) {
	for name, edit := range map[string]func(t *testing.T, f *invFixture){
		"no host answer verification": func(_ *testing.T, f *invFixture) { f.r.HostAnswers = nil },
		"no trust state": func(_ *testing.T, f *invFixture) {
			f.r.HostAnswers.Trust = &staticTrust{hosts: map[string]*testHost{}}
		},
		"store regressed": func(t *testing.T, f *invFixture) {
			for range 4 {
				f.clock.advance(time.Second)
				f.reconcile(t)
			}
			f.signed.host.rollBack(3)
		},
		"GetHostInfo not implemented": func(_ *testing.T, f *invFixture) {
			f.signed.hostErr = contracts.NewNotSupportedError("getHostInfo: not a clustered provider")
		},
	} {
		t.Run(name, func(t *testing.T) {
			live, disk := uint64(10), diskReport(0, 5000, true)
			f := newDiskFixture(t, &live, &disk)
			requireCond(t, f.reconcile(t), HostConditionAgentStateDiskPressure, metav1.ConditionTrue, reasonStateDiskLow)
			edit(t, f)
			f.clock.advance(time.Second)
			assert.Nil(t, meta.FindStatusCondition(f.reconcile(t).Status.Conditions, HostConditionAgentStateDiskPressure))
			assert.Empty(t, diskGauges(t))
		})
	}
	t.Run("the Host is gone", func(t *testing.T) {
		metrics.SetHostAgentStateDisk(clusteredNS, "host-alpha", metrics.HostAgentStateDisk{InodesLimited: true})
		require.Len(t, diskGauges(t), 6)
		r := newHostReconciler(coverageTestScheme(t), &stubResolver{provider: &stubProvider{}})
		_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: clusteredNS, Name: "host-alpha"}})
		require.NoError(t, err)
		assert.Empty(t, diskGauges(t))
	})
}

// A ready agent that cannot measure its state filesystem refuses every new
// operation: one Warning event tells it, and the refusing gauge, which the
// alert rests on, is 1 for it as for a low state filesystem, so that it stays 1
// while the two alternate; not_measured tells them apart.
func TestHostStateDisk_MeasurementFails(t *testing.T) {
	live, disk := uint64(10), diskReport(0, 5000, true)
	f := newDiskFixture(t, &live, &disk)
	f.reconcile(t)
	require.Len(t, diskEvents(f), 1)
	step := func(d *providerv1.StateDisk, after time.Duration) []string {
		t.Helper()
		disk = d
		f.clock.advance(after)
		f.reconcile(t)
		return diskEvents(f)
	}
	ev := step(diskReportNotMeasured(), time.Second)
	require.Len(t, ev, 1)
	assert.Equal(t, corev1.EventTypeWarning+" "+reasonStateDiskNotMeasured+" "+stateDiskFailedMessage, ev[0])
	assert.Equal(t, map[string]float64{"not_measured": 1, "refusing": 1}, diskGauges(t))
	assert.Empty(t, step(diskReportNotMeasured(), time.Second), "it lasts")

	// It fails on and off: nothing is told again within the hour, neither
	// the failure nor the low free space it interrupts.
	for range 5 {
		assert.Empty(t, step(diskReport(0, 5000, true), time.Minute))
		assert.Equal(t, 0.0, diskGauges(t)["not_measured"])
		assert.Equal(t, 1.0, diskGauges(t)["refusing"])
		assert.Empty(t, step(diskReportNotMeasured(), time.Minute))
		assert.Equal(t, 1.0, diskGauges(t)["refusing"])
	}
	// Space is measured as fine in between: a failure is told once an hour.
	assert.Empty(t, step(diskReport(1<<39, 5000, false), time.Minute))
	assert.Empty(t, step(diskReportNotMeasured(), time.Minute))
	step(diskReport(1<<39, 5000, false), time.Minute)
	assert.Len(t, step(diskReportNotMeasured(), stateDiskEventEvery), 1)

	// No verified answer: the gauge goes, as the others do.
	f.signed.hostErr = contracts.NewRetryableError("getHostInfo: connection refused", nil)
	assert.Empty(t, step(disk, time.Second))
	assert.Empty(t, diskGauges(t))
}

// The hourly limit only delays an event of a state that lasts: a failure, or a
// low state filesystem after one, that begins within the hour is told once the
// hour is over, once, and not at all when it ended before.
func TestHostStateDisk_LimitedEventIsToldLater(t *testing.T) {
	low, failed, fine := diskReport(0, 5000, true), diskReportNotMeasured(), diskReport(1<<39, 5000, false)
	for name, tc := range map[string]struct {
		lasts  *providerv1.StateDisk
		reason string
	}{
		"a second failure":  {failed, reasonStateDiskNotMeasured},
		"low after failing": {low, reasonStateDiskLow},
	} {
		t.Run(name, func(t *testing.T) {
			live, disk := uint64(10), fine
			f := newDiskFixture(t, &live, &disk)
			f.reconcile(t)
			step := func(d *providerv1.StateDisk) []string {
				t.Helper()
				disk = d
				f.clock.advance(time.Minute)
				f.reconcile(t)
				return diskEvents(f)
			}
			require.Len(t, step(low), 1)
			require.Len(t, step(failed), 1)
			require.Empty(t, step(low))
			require.Empty(t, step(failed))
			require.Empty(t, step(fine))
			require.Empty(t, step(failed), "within the hour")
			var told []string
			at := 0
			for i := range 180 {
				if ev := step(tc.lasts); len(ev) > 0 {
					told, at = append(told, ev...), i
				}
			}
			require.Len(t, told, 1, "told once in the three hours it lasts")
			assert.True(t, strings.HasPrefix(told[0], corev1.EventTypeWarning+" "+tc.reason+" "), told[0])
			assert.InDelta(t, 55, at, 3, "once the hour since the last one is over")
		})
	}
	t.Run("over before the hour", func(t *testing.T) {
		live, disk := uint64(10), failed
		f := newDiskFixture(t, &live, &disk)
		f.reconcile(t)
		require.Len(t, diskEvents(f), 1)
		for _, d := range []*providerv1.StateDisk{fine, failed, fine} {
			disk = d
			f.clock.advance(time.Minute)
			f.reconcile(t)
		}
		for range 90 {
			f.clock.advance(time.Minute)
			f.reconcile(t)
		}
		assert.Empty(t, diskEvents(f))
	})
}

// Not measured by an agent that takes no operation anyway (quarantined, not
// ready, a release build, which measures neither) raises neither the event nor
// the gauge; once such an agent is ready and still cannot measure, both come.
func TestHostStateDisk_NotMeasuredWithoutFailure(t *testing.T) {
	for name, edit := range map[string]func(f *invFixture){
		"quarantined": func(f *invFixture) { f.signed.host.state = providerv1.AgentState_AGENT_STATE_QUARANTINED },
		"not ready":   func(f *invFixture) { f.signed.host.state = providerv1.AgentState_AGENT_STATE_UNATTESTED },
		"release build": func(f *invFixture) {
			f.signed.storeCapacity = func() *providerv1.StoreCapacity {
				return &providerv1.StoreCapacity{Level: providerv1.StoreLevel_STORE_LEVEL_NOT_MEASURED}
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			live, disk := uint64(10), diskReportNotMeasured()
			f := newDiskFixture(t, &live, &disk)
			measured := f.signed.storeCapacity
			edit(f)
			c := requireCond(t, f.reconcile(t), HostConditionAgentStateDiskPressure, metav1.ConditionUnknown, reasonStateDiskNotMeasured)
			assert.Contains(t, c.Message, "accepts no new operation")
			assert.NotEqual(t, stateDiskFailedMessage, c.Message)
			assert.Empty(t, diskEvents(f))
			assert.Empty(t, diskGauges(t))

			f.signed.host.state, f.signed.storeCapacity = providerv1.AgentState_AGENT_STATE_READY, measured
			f.clock.advance(time.Second)
			f.reconcile(t)
			assert.Len(t, diskEvents(f), 1)
			assert.Equal(t, map[string]float64{"not_measured": 1, "refusing": 1}, diskGauges(t))
		})
	}
}

// The gauges carry the last measured report; a filesystem without a fixed
// number of inodes has no inode series, also after one that had it.
func TestHostStateDisk_Gauges(t *testing.T) {
	live, disk := uint64(10), diskReport(testReserveBytes+5, 5000, true)
	f := newDiskFixture(t, &live, &disk)
	f.reconcile(t)
	assert.Equal(t, map[string]float64{"free_bytes": testReserveBytes + 5, "reserve_bytes": testReserveBytes, "free_inodes": 5000,
		"reserve_inodes": testReserveInodes, "refusing": 1, "not_measured": 0}, diskGauges(t))
	disk = diskReport(1<<30, 0, false)
	disk.TotalInodes = 0
	disk.Level = providerv1.StateDiskLevel_STATE_DISK_LEVEL_OK
	f.clock.advance(time.Second)
	c := requireCond(t, f.reconcile(t), HostConditionAgentStateDiskPressure, metav1.ConditionFalse, reasonStateDiskOK)
	assert.Contains(t, c.Message, "no fixed number of inodes")
	assert.Equal(t, map[string]float64{"free_bytes": 1 << 30, "reserve_bytes": testReserveBytes, "refusing": 0, "not_measured": 0}, diskGauges(t))
}

// The condition's name and reasons are what alerts and scripts match on.
func TestHostStateDisk_Names(t *testing.T) {
	assert.Equal(t, "AgentStateDiskPressure", HostConditionAgentStateDiskPressure)
	assert.Equal(t, []string{"StateDiskOK", "StateDiskNearlyLow", "StateDiskLow", "StateDiskNotMeasured", "StateDiskNotReported", "StateDiskStale"},
		[]string{reasonStateDiskOK, reasonStateDiskNearlyLow, reasonStateDiskLow, reasonStateDiskNotMeasured, reasonStateDiskNotReported, reasonStateDiskStale})
}
