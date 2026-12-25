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
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/obs/metrics"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// residueStaleAfter is the snapshot age above which a verified residue
// report is not current (three of the agent's snapshot periods; the agent
// itself reports NOT_MEASURED above hostidentity.MaxResidueSnapshotAgeSeconds).
const residueStaleAfter = 3 * time.Minute

// residueSnapshotGrain is what Host.status.agentResidue.snapshotAt is
// rounded down to, so that a new snapshot of the same content does not
// rewrite it at every heartbeat.
const residueSnapshotGrain = 5 * time.Minute

// maxResidueStatusPlacements bounds the placements Host.status.agentResidue
// names (the API's MaxItems).
const maxResidueStatusPlacements = 16

// residueClasses maps the wire classes to the API's, in order of
// seriousness (lowest first).
var residueClasses = map[providerv1.ResidueClass]infravirtrigaudiov1beta1.HostResidueClass{
	providerv1.ResidueClass_RESIDUE_CLASS_OWNED:        infravirtrigaudiov1beta1.HostResidueOwned,
	providerv1.ResidueClass_RESIDUE_CLASS_TOMBSTONED:   infravirtrigaudiov1beta1.HostResidueTombstoned,
	providerv1.ResidueClass_RESIDUE_CLASS_UNRECORDED:   infravirtrigaudiov1beta1.HostResidueUnrecorded,
	providerv1.ResidueClass_RESIDUE_CLASS_INCONSISTENT: infravirtrigaudiov1beta1.HostResidueInconsistent,
}

// residueKinds maps the wire kinds to the API's.
var residueKinds = map[providerv1.ResidueKind]infravirtrigaudiov1beta1.HostResidueKind{
	providerv1.ResidueKind_RESIDUE_KIND_STORE_RECORD:    infravirtrigaudiov1beta1.HostResidueStoreRecord,
	providerv1.ResidueKind_RESIDUE_KIND_EXECUTOR_RECORD: infravirtrigaudiov1beta1.HostResidueExecutorRecord,
	providerv1.ResidueKind_RESIDUE_KIND_UID_CLAIM:       infravirtrigaudiov1beta1.HostResidueUIDClaim,
	providerv1.ResidueKind_RESIDUE_KIND_VM_LEAF:         infravirtrigaudiov1beta1.HostResidueVMLeaf,
	providerv1.ResidueKind_RESIDUE_KIND_RUNTIME_DIR:     infravirtrigaudiov1beta1.HostResidueRuntimeDir,
	providerv1.ResidueKind_RESIDUE_KIND_STORAGE_BINDING: infravirtrigaudiov1beta1.HostResidueStorageBinding,
	providerv1.ResidueKind_RESIDUE_KIND_TAP:             infravirtrigaudiov1beta1.HostResidueTAP,
	providerv1.ResidueKind_RESIDUE_KIND_FILTER_CHAIN:    infravirtrigaudiov1beta1.HostResidueFilterChain,
	providerv1.ResidueKind_RESIDUE_KIND_TEMP_FILE:       infravirtrigaudiov1beta1.HostResidueTempFile,
}

// residuePresences maps the wire presences to the API's.
var residuePresences = map[providerv1.VMPresence]string{
	providerv1.VMPresence_VM_PRESENCE_CREATING:      "Creating",
	providerv1.VMPresence_VM_PRESENCE_PRESENT:       "Present",
	providerv1.VMPresence_VM_PRESENCE_DELETED:       "Deleted",
	providerv1.VMPresence_VM_PRESENCE_OTHER_BINDING: "OtherBinding",
	providerv1.VMPresence_VM_PRESENCE_NO_RECORD:     "NoRecord",
}

// residueMirror is the Host status mirror of a verified residue report r
// (without ObservedAt): its counts by class and kind, and up to
// maxResidueStatusPlacements placements that are not owned, the most
// serious class first, then by VM UID and binding. It names placements by
// VM UID and binding only: the owner namespace and name and the Provider
// the host recorded stay in the signed answer, never in the Host's status
// (whose readers need not be entitled to the names of other namespaces'
// VMs).
func residueMirror(r *providerv1.ResidueReport, snapshotAt time.Time) *infravirtrigaudiov1beta1.HostAgentResidueStatus {
	m := &infravirtrigaudiov1beta1.HostAgentResidueStatus{
		Measured: r.GetState() == providerv1.ResidueReportState_RESIDUE_REPORT_STATE_MEASURED,
	}
	if !m.Measured {
		return m
	}
	at := metav1.NewTime(snapshotAt.Truncate(residueSnapshotGrain))
	m.SnapshotAt = &at
	m.TapListOverflow, m.OverLimit = r.GetTapListOverflow(), r.GetOverLimit()
	for _, c := range r.GetCounts() {
		m.Counts = append(m.Counts, infravirtrigaudiov1beta1.HostAgentResidueCount{
			Class: residueClasses[c.GetClass()], Kind: residueKinds[c.GetKind()], Count: int64(c.GetCount())})
	}
	var ps []*providerv1.ResiduePlacement
	for _, p := range r.GetPlacements() {
		if p.GetClass() != providerv1.ResidueClass_RESIDUE_CLASS_OWNED || mutationOff(guardResidueStatusPlacements) {
			ps = append(ps, p)
		}
	}
	sort.SliceStable(ps, func(i, j int) bool { return ps[i].GetClass() > ps[j].GetClass() })
	for _, p := range ps {
		if len(m.Placements) >= maxResidueStatusPlacements && !mutationOff(guardResidueStatusPlacements) {
			break
		}
		sp := infravirtrigaudiov1beta1.HostAgentResiduePlacement{VMUID: p.GetVmUid(), BindingID: hex.EncodeToString(p.GetBindingId()),
			Class: residueClasses[p.GetClass()], Presence: residuePresences[p.GetPresence()], VMMRunning: p.GetVmmRunning()}
		for k := providerv1.ResidueKind_RESIDUE_KIND_STORE_RECORD; k <= providerv1.ResidueKind_RESIDUE_KIND_TEMP_FILE; k++ {
			if p.GetItemKinds()&(1<<uint32(k)) != 0 { // #nosec G115 -- small enum numbers
				sp.Kinds = append(sp.Kinds, residueKinds[k])
			}
		}
		m.Placements = append(m.Placements, sp)
	}
	return m
}

// residueClassCounts is the number of items of each class of a measured
// mirror m.
func residueClassCounts(m *infravirtrigaudiov1beta1.HostAgentResidueStatus) map[infravirtrigaudiov1beta1.HostResidueClass]int64 {
	out := map[infravirtrigaudiov1beta1.HostResidueClass]int64{}
	if m == nil {
		return out
	}
	for _, c := range m.Counts {
		out[c.Class] += c.Count
	}
	return out
}

// residueCondition is the HostResidue status, reason and message of a mirror
// m: Unknown/NotMeasured without a snapshot; True with the most serious
// reason (Inconsistent, Unrecorded, TapListOverflow, Tombstoned) when the
// host holds anything not owned or its TAPs overflowed; False/None
// otherwise. The message carries counts only.
//
// leftovers are the operations of gone VirtualMachines that still hold a
// placement (hostLeftovers): they make the condition True with the reason
// LeftoverOperation when nothing more serious does, and are named in the
// message either way.
func residueCondition(m *infravirtrigaudiov1beta1.HostAgentResidueStatus, leftovers ...string) (metav1.ConditionStatus, string, string) {
	if !m.Measured && !mutationOff(guardResidueNotMeasuredUnknown) {
		return metav1.ConditionUnknown, infravirtrigaudiov1beta1.HostReasonResidueNotMeasured,
			"the host's agent has no residue snapshot yet"
	}
	n := residueClassCounts(m)
	summary := fmt.Sprintf("items owned %d, tombstoned %d, unrecorded %d, inconsistent %d",
		n[infravirtrigaudiov1beta1.HostResidueOwned], n[infravirtrigaudiov1beta1.HostResidueTombstoned],
		n[infravirtrigaudiov1beta1.HostResidueUnrecorded], n[infravirtrigaudiov1beta1.HostResidueInconsistent])
	var reason string
	switch {
	case n[infravirtrigaudiov1beta1.HostResidueInconsistent] > 0:
		reason = infravirtrigaudiov1beta1.HostReasonResidueInconsistent
	case n[infravirtrigaudiov1beta1.HostResidueUnrecorded] > 0:
		reason = infravirtrigaudiov1beta1.HostReasonResidueUnrecorded
	case m.TapListOverflow:
		reason = infravirtrigaudiov1beta1.HostReasonResidueTapListOverflow
	case n[infravirtrigaudiov1beta1.HostResidueTombstoned] > 0:
		reason = infravirtrigaudiov1beta1.HostReasonResidueTombstoned
	case len(leftovers) > 0:
		return metav1.ConditionTrue, infravirtrigaudiov1beta1.HostReasonResidueLeftoverOperation, leftoverMessage(leftovers) + "; " + summary
	default:
		return metav1.ConditionFalse, infravirtrigaudiov1beta1.HostReasonResidueNone, "every item the host holds belongs to a VM its store records; " + summary
	}
	var msg string
	if reason == infravirtrigaudiov1beta1.HostReasonResidueTombstoned {
		msg = "the host holds items of VMs its store records as deleted (the agent collects them automatically once it proves them unowned); " + summary
	} else {
		msg = "the host holds items its store does not record as a live VM's (reported only; the agent never removes them automatically; " +
			"for a VM that is gone, the operator action placement_delete); " + summary
		if n[infravirtrigaudiov1beta1.HostResidueTombstoned] > 0 {
			msg += "; tombstoned items are collected automatically once proven unowned"
		}
	}
	if m.TapListOverflow {
		msg += "; the host has more TAPs than one list answer holds, so its TAPs are not counted"
	}
	if len(leftovers) > 0 {
		msg = leftoverMessage(leftovers) + "; also: " + msg
	}
	return metav1.ConditionTrue, reason, msg
}

// applyResidue writes the residue report r of a verified host answer (nil
// when the answer carried none) into host: the mirror and the HostResidue
// condition, with an event on each change of the condition's status (Warning
// to True, Normal back to False). The mirror is replaced only when the
// report's content changed, so its ObservedAt says since when it shows that
// content and an unchanged report writes nothing of it. An answer without a
// report from a host that never reported one leaves both absent (an agent
// older than the report); one from a host that did makes the condition
// Unknown/NotReported and drops the mirror (an agent downgrade, or a
// request that lost its residue version in transit: never "no residue").
// providerKey labels the residue metric. leftovers are the operations of gone
// VirtualMachines the report shows (hostLeftovers).
func (r *HostReconciler) applyResidue(host *infravirtrigaudiov1beta1.Host, providerKey string, rep *providerv1.ResidueReport,
	leftovers ...string) {
	hostKey := host.Namespace + "/" + host.Name
	if rep == nil {
		metrics.ObserveHostResidue(hostKey, providerKey, nil)
		if host.Status.AgentResidue == nil && meta.FindStatusCondition(host.Status.Conditions, infravirtrigaudiov1beta1.HostConditionResidue) == nil {
			return
		}
		host.Status.AgentResidue = nil
		if mutationOff(guardResidueWithdrawnUnknown) {
			meta.RemoveStatusCondition(&host.Status.Conditions, infravirtrigaudiov1beta1.HostConditionResidue)
			return
		}
		setHostCondition(host, infravirtrigaudiov1beta1.HostConditionResidue, metav1.ConditionUnknown,
			infravirtrigaudiov1beta1.HostReasonResidueNotReported,
			"the host's verified answer carries no residue report although an earlier one did (an older agent, or a request altered in transit)")
		return
	}
	now := r.inventoryNow()
	age := time.Duration(rep.GetSnapshotAgeSeconds()) * time.Second
	next := residueMirror(rep, now.Add(-age))
	if prev := host.Status.AgentResidue; prev != nil && !mutationOff(guardResidueUnchangedKeepsMirror) {
		was := prev.DeepCopy()
		was.ObservedAt = nil
		if equality.Semantic.DeepEqual(was, next) {
			next = prev
		}
	}
	if next != host.Status.AgentResidue {
		at := metav1.NewTime(now)
		next.ObservedAt = &at
		host.Status.AgentResidue = next
	}
	if next.Measured && age > residueStaleAfter && !mutationOff(guardResidueSnapshotStale) {
		// The agent's collection keeps failing: its last snapshot is not
		// presented as current.
		metrics.ObserveHostResidue(hostKey, providerKey, nil)
		setHostCondition(host, infravirtrigaudiov1beta1.HostConditionResidue, metav1.ConditionUnknown,
			infravirtrigaudiov1beta1.HostReasonResidueStale,
			fmt.Sprintf("the host's last residue snapshot is %d seconds old, so it is not current", rep.GetSnapshotAgeSeconds()))
		return
	}
	if next.Measured {
		counts := map[string]int64{}
		for c, n := range residueClassCounts(next) {
			counts[string(c)] = n
		}
		metrics.ObserveHostResidue(hostKey, providerKey, counts)
	} else {
		metrics.ObserveHostResidue(hostKey, providerKey, nil)
	}
	var prevStatus metav1.ConditionStatus
	if c := meta.FindStatusCondition(host.Status.Conditions, infravirtrigaudiov1beta1.HostConditionResidue); c != nil {
		prevStatus = c.Status
	}
	status, reason, msg := residueCondition(next, leftovers...)
	setHostCondition(host, infravirtrigaudiov1beta1.HostConditionResidue, status, reason, msg)
	if r.Recorder == nil || status == prevStatus || status == metav1.ConditionUnknown {
		return
	}
	switch {
	case status == metav1.ConditionTrue:
		r.Recorder.Event(host, corev1.EventTypeWarning, eventReasonHostResidue, msg)
	case prevStatus == metav1.ConditionTrue:
		r.Recorder.Event(host, corev1.EventTypeNormal, eventReasonHostResidue, msg)
	}
}

// markResidueStale is a heartbeat that got no verified answer from a host it
// still polls: a HostResidue that is not already Unknown becomes
// Unknown/Stale (no event), so neither "no residue" nor an old finding is
// presented as current, and the host leaves the residue metric. The mirror
// is kept: its observedAt and snapshotAt say how old it is.
func markResidueStale(host *infravirtrigaudiov1beta1.Host) {
	if mutationOff(guardResidueStaleUnknown) {
		return
	}
	metrics.ForgetHostResidue(host.Namespace + "/" + host.Name)
	c := meta.FindStatusCondition(host.Status.Conditions, infravirtrigaudiov1beta1.HostConditionResidue)
	if c == nil || c.Status == metav1.ConditionUnknown {
		return
	}
	setHostCondition(host, infravirtrigaudiov1beta1.HostConditionResidue, metav1.ConditionUnknown,
		infravirtrigaudiov1beta1.HostReasonResidueStale,
		"the last heartbeat got no verified answer from the host, so its last residue report is not current")
}

// eventReasonHostResidue is the reason of the events of a HostResidue
// condition that becomes True, or False again.
const eventReasonHostResidue = "HostResidue"

// clearAgentResidue removes the residue mirror and the HostResidue
// condition of a Host that is no longer polled for, or cannot be checked
// with, signed answers, and forgets it in the residue metric.
func clearAgentResidue(host *infravirtrigaudiov1beta1.Host) {
	host.Status.AgentResidue = nil
	meta.RemoveStatusCondition(&host.Status.Conditions, infravirtrigaudiov1beta1.HostConditionResidue)
	metrics.ForgetHostResidue(host.Namespace + "/" + host.Name)
}

// residueProviderKey is the residue metric's provider label of host: its
// Provider's "namespace/name" (a Host's Provider is in its namespace).
func residueProviderKey(host *infravirtrigaudiov1beta1.Host) string {
	return strings.Join([]string{host.Namespace, host.Spec.ProviderRef.Name}, "/")
}
