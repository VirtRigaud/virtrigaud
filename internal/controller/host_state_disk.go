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
	"fmt"
	"maps"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	"github.com/projectbeskar/virtrigaud/internal/obs/metrics"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// HostConditionAgentStateDiskPressure is True while the host's last verified
// answer reported the filesystem of its agent's state directory with less
// than four times the agent's reserve free, in bytes or in inodes (reason
// StateDiskNearlyLow), or so low that the agent refuses new operations
// (reason StateDiskLow), and False above (reason StateDiskOK). Once True, it
// returns to False only from stateDiskRecovery times the reserve.
//
// It is Unknown with reason StateDiskNotMeasured when the agent did not
// measure it (the agent then accepts no new operation; the message and a
// Warning event tell a measurement that failed on a ready agent, see
// stateDiskFailed, from an agent that takes nothing anyway), StateDiskNotReported
// when a verified answer of an agent older than the report carries none after
// one did, and StateDiskStale when a heartbeat got no verified answer while
// it was False. Its other rules are those of AgentStorePressure: only a
// verified answer sets True or False, a True is kept while no answer
// verifies, and it is removed in the same cases (development builds).
//
// It is a condition of its own because it is another measure than
// AgentStorePressure with another cure: that one is about the evidence inside
// the store, which a re-key discards; this one about the disk, which neither
// a compaction nor a re-key frees. Both can be True at once.
//
// It is for operators only: nothing is scheduled, admitted or released by it.
const HostConditionAgentStateDiskPressure = "AgentStateDiskPressure"

// Reasons of the AgentStateDiskPressure condition. The two True reasons are
// also the reasons of the Warning event emitted when the severity rises to
// them.
const (
	reasonStateDiskOK          = "StateDiskOK"
	reasonStateDiskNearlyLow   = "StateDiskNearlyLow"
	reasonStateDiskLow         = "StateDiskLow"
	reasonStateDiskNotMeasured = "StateDiskNotMeasured"
	reasonStateDiskNotReported = "StateDiskNotReported"
	reasonStateDiskStale       = "StateDiskStale"
)

// stateDiskRecovery is how many times its reserve must be free before a True
// condition is False again, so that free space that hovers around four times
// the reserve does not raise the Warning event again and again.
const stateDiskRecovery = hostidentity.StateDiskWarning + 1

// stateDiskSeverity orders the reasons for the Warning event, as
// storeSeverity does.
func stateDiskSeverity(reason string) int {
	switch reason {
	case reasonStateDiskNearlyLow:
		return 1
	case reasonStateDiskLow:
		return 2
	}
	return 0
}

// stateDiskDoc is where the state filesystem's limits and what to do are
// documented.
const stateDiskDoc = "docs/per-host-agent-development.md#free-space-on-the-state-filesystem"

// stateDiskRecoveryAdvice is what an AgentStateDiskPressure message tells to
// do.
const stateDiskRecoveryAdvice = "free or add space on that filesystem; neither a compaction nor a re-key gives disk space back (see " +
	stateDiskDoc + ")"

// stateDiskFailedMessage is the condition's message while a ready agent cannot
// measure its state filesystem. It is constant: stateDiskMeasurementFailed
// tells the case by it, also after a manager restart.
const stateDiskFailedMessage = "the host's agent cannot measure the free space of its state directory's filesystem, so it is not known: " +
	"the agent refuses new operations, Deletes included (STATE_DISK_LOW, definitely not performed), until a measurement succeeds; the " +
	"host's VMs keep running; the agent's log on the host names the error (see " + stateDiskDoc + ")"

// stateDiskEventEvery is how often at most a Host gets the same Warning event
// about its state filesystem while its measurement fails on and off
// (stateDiskEvent).
const stateDiskEventEvery = time.Hour

// stateDiskFailed reports whether the verified store capacity c, signed in
// agent state state, says that the measurement of the state filesystem failed
// on an agent that otherwise takes operations: it is READY and measures its
// store. A quarantined agent, one that is not ready yet, and a release build,
// which measures neither, are not measured for a reason of their own.
func stateDiskFailed(c *providerv1.StoreCapacity, state providerv1.AgentState) bool {
	return c.GetStateDisk().GetLevel() == providerv1.StateDiskLevel_STATE_DISK_LEVEL_NOT_MEASURED &&
		(state == providerv1.AgentState_AGENT_STATE_READY && c.GetLevel() != providerv1.StoreLevel_STORE_LEVEL_NOT_MEASURED ||
			mutationOff(guardStateDiskFailedReady))
}

// stateDiskMeasurementFailed reports whether the AgentStateDiskPressure
// condition c (nil: absent) shows a failed measurement (stateDiskFailed).
func stateDiskMeasurementFailed(c *metav1.Condition) bool {
	return c != nil && c.Reason == reasonStateDiskNotMeasured && c.Message == stateDiskFailedMessage
}

// stateDiskNumbers is the measurement d in words.
func stateDiskNumbers(d *providerv1.StateDisk) string {
	inodes := "no fixed number of inodes"
	if d.GetTotalInodes() != 0 {
		inodes = fmt.Sprintf("%d of %d inodes free, reserve %d", d.GetFreeInodes(), d.GetTotalInodes(), d.GetReserveInodes())
	}
	return fmt.Sprintf("%s of %s free, reserve %s; %s", mib(d.GetFreeBytes()), mib(d.GetTotalBytes()), mib(d.GetReserveBytes()), inodes)
}

// stateDiskCondition is the AgentStateDiskPressure status, reason and message
// of a verified state filesystem report d (non-nil), given whether its
// measurement failed (stateDiskFailed) and the condition's previous reason (for
// the hysteresis).
func stateDiskCondition(d *providerv1.StateDisk, failed bool, prevReason string) (metav1.ConditionStatus, string, string) {
	const fs = "the filesystem of the host agent's state directory "
	switch d.GetLevel() {
	case providerv1.StateDiskLevel_STATE_DISK_LEVEL_LOW:
		return metav1.ConditionTrue, reasonStateDiskLow, fs + "is low on free space (" + stateDiskNumbers(d) + "): the agent refuses " +
			"new operations, Deletes included (STATE_DISK_LOW, definitely not performed), until twice the reserve is free; " +
			"the host's VMs keep running; " + stateDiskRecoveryAdvice
	case providerv1.StateDiskLevel_STATE_DISK_LEVEL_NEARLY_LOW:
		return metav1.ConditionTrue, reasonStateDiskNearlyLow, fs + "has less than four times its reserve free (" + stateDiskNumbers(d) +
			"); below the reserve the agent refuses new operations; " + stateDiskRecoveryAdvice
	case providerv1.StateDiskLevel_STATE_DISK_LEVEL_OK:
		if stateDiskSeverity(prevReason) > 0 && hostidentity.StateDiskBelow(d, stateDiskRecovery) {
			return metav1.ConditionTrue, reasonStateDiskNearlyLow, fs + fmt.Sprintf("has more than four times its reserve free but not yet "+
				"the %d times at which this condition clears (%s); ", stateDiskRecovery, stateDiskNumbers(d)) + stateDiskRecoveryAdvice
		}
		return metav1.ConditionFalse, reasonStateDiskOK, fs + "has at least four times its reserve free (" + stateDiskNumbers(d) + ")"
	}
	if failed {
		return metav1.ConditionUnknown, reasonStateDiskNotMeasured, stateDiskFailedMessage
	}
	return metav1.ConditionUnknown, reasonStateDiskNotMeasured, "the host's agent did not measure the free space of its state directory's " +
		"filesystem, so it is not known, and the agent accepts no new operation: its operation store is quarantined or not ready yet, or " +
		"its build runs no operation"
}

// applyStateDisk sets the AgentStateDiskPressure condition and the state
// filesystem gauges from the state filesystem report in the store capacity c
// of a verified host answer in agent state state (none when the agent reports
// none), and emits a Warning event when the severity rises, as
// applyStoreCapacity does, and when the measurement starts to fail. A
// quarantined agent's report is never read as fine, whatever it says.
func (r *HostReconciler) applyStateDisk(host *infravirtrigaudiov1beta1.Host, c *providerv1.StoreCapacity, state providerv1.AgentState) {
	d := c.GetStateDisk()
	prevReason, prevFailed := "", false
	prev := meta.FindStatusCondition(host.Status.Conditions, HostConditionAgentStateDiskPressure)
	if prev != nil {
		prevReason, prevFailed = prev.Reason, stateDiskMeasurementFailed(prev)
	}
	if d == nil {
		metrics.DeleteHostAgentStateDisk(host.Namespace, host.Name)
		if prev != nil {
			setHostCondition(host, HostConditionAgentStateDiskPressure, metav1.ConditionUnknown, reasonStateDiskNotReported,
				"the host's last verified answer reports no free space of its state directory's filesystem (its agent is older than the "+
					"report); it is not known")
		}
		return
	}
	if state == providerv1.AgentState_AGENT_STATE_QUARANTINED && !mutationOff(guardStateDiskQuarantined) {
		d = &providerv1.StateDisk{Level: providerv1.StateDiskLevel_STATE_DISK_LEVEL_NOT_MEASURED}
	}
	failed := stateDiskFailed(c, state)
	status, reason, msg := stateDiskCondition(d, failed, prevReason)
	setHostCondition(host, HostConditionAgentStateDiskPressure, status, reason, msg)
	switch {
	case failed:
		metrics.SetHostAgentStateDiskNotMeasured(host.Namespace, host.Name)
	case status != metav1.ConditionUnknown:
		metrics.SetHostAgentStateDisk(host.Namespace, host.Name, metrics.HostAgentStateDisk{
			FreeBytes: d.GetFreeBytes(), ReserveBytes: d.GetReserveBytes(), FreeInodes: d.GetFreeInodes(), ReserveInodes: d.GetReserveInodes(),
			InodesLimited: d.GetTotalInodes() != 0, Refusing: d.GetLevel() == providerv1.StateDiskLevel_STATE_DISK_LEVEL_LOW})
	default:
		metrics.DeleteHostAgentStateDisk(host.Namespace, host.Name)
	}
	if !failed && stateDiskSeverity(reason) == 0 {
		reason = "" // nothing to warn of
	}
	r.stateDiskEvent(host, reason, msg, stateDiskSeverity(reason) > stateDiskSeverity(prevReason) || failed && !prevFailed, failed || prevFailed)
}

// stateDiskTold is what this process told of a Host's state filesystem.
type stateDiskTold struct {
	// at is when each Warning event was last emitted, by reason.
	at map[string]time.Time
	// due is the reason of the present state when its event was held back
	// (stateDiskEventEvery); empty otherwise.
	due string
}

// stateDiskEvent emits a Warning event about host's state filesystem when the
// state reason ("": nothing to warn of) begins (begins). While its measurement
// fails on and off (limited), each reason is told at most once in
// stateDiskEventEvery, so that neither the failure nor the low free space it
// interrupts floods the events. An event held back for that is told once the
// time is over, if the state still lasts.
func (r *HostReconciler) stateDiskEvent(host *infravirtrigaudiov1beta1.Host, reason, msg string, begins, limited bool) {
	if r.Recorder == nil {
		return
	}
	key := client.ObjectKeyFromObject(host)
	v, _ := r.stateDiskEvents.Load(key)
	told, _ := v.(stateDiskTold)
	if reason == "" || !begins && told.due != reason {
		if told.due != "" {
			r.stateDiskEvents.Store(key, stateDiskTold{at: told.at})
		}
		return
	}
	now := time.Now()
	if r.HostAnswers != nil {
		now = r.HostAnswers.now()
	}
	if last, ok := told.at[reason]; ok && (limited || !begins) && now.Sub(last) < stateDiskEventEvery {
		r.stateDiskEvents.Store(key, stateDiskTold{at: told.at, due: reason})
		return
	}
	at := maps.Clone(told.at)
	if at == nil {
		at = map[string]time.Time{}
	}
	at[reason] = now
	r.stateDiskEvents.Store(key, stateDiskTold{at: at})
	r.Recorder.Event(host, corev1.EventTypeWarning, reason, msg)
}

// markStateDiskStale is markStorePressureStale for AgentStateDiskPressure: a
// False becomes Unknown/StateDiskStale, a True is kept, and the gauges are
// removed.
func markStateDiskStale(host *infravirtrigaudiov1beta1.Host) {
	metrics.DeleteHostAgentStateDisk(host.Namespace, host.Name)
	c := meta.FindStatusCondition(host.Status.Conditions, HostConditionAgentStateDiskPressure)
	if c == nil || c.Status != metav1.ConditionFalse || mutationOff(guardStateDiskStale) {
		return
	}
	setHostCondition(host, HostConditionAgentStateDiskPressure, metav1.ConditionUnknown, reasonStateDiskStale,
		"the last heartbeat got no verified answer from the host, so its last report (enough free space on its state directory's "+
			"filesystem) is not current")
}

// clearStateDisk removes the AgentStateDiskPressure condition and the gauges
// of a Host that is no longer polled for, or cannot be checked with, signed
// answers.
func clearStateDisk(host *infravirtrigaudiov1beta1.Host) {
	metrics.DeleteHostAgentStateDisk(host.Namespace, host.Name)
	meta.RemoveStatusCondition(&host.Status.Conditions, HostConditionAgentStateDiskPressure)
}
