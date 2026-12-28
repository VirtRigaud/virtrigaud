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

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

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
// measure it (the agent then accepts no new operation), StateDiskNotReported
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

// stateDiskNumbers is the measurement d in words.
func stateDiskNumbers(d *providerv1.StateDisk) string {
	inodes := "no fixed number of inodes"
	if d.GetTotalInodes() != 0 {
		inodes = fmt.Sprintf("%d of %d inodes free, reserve %d", d.GetFreeInodes(), d.GetTotalInodes(), d.GetReserveInodes())
	}
	return fmt.Sprintf("%s of %s free, reserve %s; %s", mib(d.GetFreeBytes()), mib(d.GetTotalBytes()), mib(d.GetReserveBytes()), inodes)
}

// stateDiskCondition is the AgentStateDiskPressure status, reason and message
// of a verified state filesystem report d (non-nil), given the condition's
// previous reason (for the hysteresis).
func stateDiskCondition(d *providerv1.StateDisk, prevReason string) (metav1.ConditionStatus, string, string) {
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
	return metav1.ConditionUnknown, reasonStateDiskNotMeasured, "the host's agent did not measure the free space of its state directory's " +
		"filesystem, so it is not known, and the agent accepts no new operation: the measurement failed (the agent's log on the host " +
		"names the error, and new operations are refused until a measurement succeeds), its store is quarantined, or its build runs " +
		"no operation"
}

// applyStateDisk sets the AgentStateDiskPressure condition and the state
// filesystem gauges from the state filesystem report d of a verified host
// answer in agent state state (nil when the answer carried none), and emits a
// Warning event only when the severity rises, as applyStoreCapacity does. A
// quarantined agent's report is never read as fine, whatever it says.
func (r *HostReconciler) applyStateDisk(host *infravirtrigaudiov1beta1.Host, d *providerv1.StateDisk, state providerv1.AgentState) {
	prev := meta.FindStatusCondition(host.Status.Conditions, HostConditionAgentStateDiskPressure)
	prevReason := ""
	if prev != nil {
		prevReason = prev.Reason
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
	status, reason, msg := stateDiskCondition(d, prevReason)
	setHostCondition(host, HostConditionAgentStateDiskPressure, status, reason, msg)
	if status == metav1.ConditionUnknown {
		metrics.DeleteHostAgentStateDisk(host.Namespace, host.Name)
	} else {
		metrics.SetHostAgentStateDisk(host.Namespace, host.Name, metrics.HostAgentStateDisk{
			FreeBytes: d.GetFreeBytes(), ReserveBytes: d.GetReserveBytes(), FreeInodes: d.GetFreeInodes(), ReserveInodes: d.GetReserveInodes(),
			InodesLimited: d.GetTotalInodes() != 0, Refusing: d.GetLevel() == providerv1.StateDiskLevel_STATE_DISK_LEVEL_LOW})
	}
	if stateDiskSeverity(reason) <= stateDiskSeverity(prevReason) || r.Recorder == nil {
		return
	}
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
