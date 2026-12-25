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

package hostidentity

import (
	"bytes"
	"regexp"

	"google.golang.org/protobuf/proto"

	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// PlacementDeleteAgentAPIVersion is the agent API version from which an
// agent admits placement deletes (an administrative grant of action
// placement_delete; development builds) and answers every request that asks
// for the residue report with one, so that a manager that asked can tell a
// request stripped in transit from an older agent. A manager delivers a
// placement delete only to a host of this version or later.
const PlacementDeleteAgentAPIVersion uint32 = 11

// StoppedReleaseAgentAPIVersion is the agent API version from which an agent
// in fencing mode accepts an operation_release that carries the host action
// record of a gone VirtualMachine, and ends with it an accepted or executing
// operation that was neither accepted nor adopted at the activated epoch
// (development builds only). An older agent refuses a release that carries a
// record.
const StoppedReleaseAgentAPIVersion uint32 = 12

// VerifyResidueFrom is VerifyResidue for the answer of an agent of API
// version agentAPI: when the manager asked for the report (requested at
// least 1), an agent of PlacementDeleteAgentAPIVersion or later must have
// answered with one; its absence means the request lost its
// residue_version in transit (or a faulty agent), never "not reported". A
// nil report from an older agent stays valid.
func VerifyResidueFrom(r *providerv1.ResidueReport, requested, agentAPI uint32) error {
	if r == nil && requested != 0 && agentAPI >= PlacementDeleteAgentAPIVersion &&
		!mutationOff(guardAnswerResidueAnsweredWhenAsked) {
		return refuse("the request asked for the residue report and an agent of API version %d answered without it "+
			"(the request was altered in transit, or the agent is faulty)", agentAPI)
	}
	return VerifyResidue(r, requested)
}

// ResidueVersion is the highest version of ResidueReport this build
// implements: what a manager sends as GetHostInfoRequest.residue_version and
// the highest an agent answers.
const ResidueVersion uint32 = 1

// Residue report bounds.
const (
	// MaxResiduePlacements bounds the placements one residue report lists.
	MaxResiduePlacements = 64
	// MaxResidueBytes bounds the encoded size of one residue report, so that
	// it cannot crowd the rest of a host answer out of its size bound.
	MaxResidueBytes = 16 << 10
	// MaxResidueSnapshotAgeSeconds bounds a report's snapshot age (five
	// minutes, five of the agent's snapshot periods): an agent whose last
	// snapshot is older (its collection keeps failing) reports NOT_MEASURED,
	// never an old snapshot as current.
	MaxResidueSnapshotAgeSeconds = 5 * 60
)

// The closed set of residue classes and kinds a report may carry, in wire
// order (the UNSPECIFIED values are never valid).
const (
	residueClassFirst = providerv1.ResidueClass_RESIDUE_CLASS_OWNED
	residueClassLast  = providerv1.ResidueClass_RESIDUE_CLASS_INCONSISTENT
	residueKindFirst  = providerv1.ResidueKind_RESIDUE_KIND_STORE_RECORD
	residueKindLast   = providerv1.ResidueKind_RESIDUE_KIND_TEMP_FILE
)

// MaxResidueCounts bounds the counts of one report: one per class and kind.
const MaxResidueCounts = int(residueClassLast-residueClassFirst+1) * int(residueKindLast-residueKindFirst+1)

// ResidueKindMask is every kind bit a placement's item_kinds may set.
const ResidueKindMask uint32 = (1<<(uint32(residueKindLast)+1) - 1) &^ 1

// residueIDRE is the shape of a VM UID or Provider UID in a residue report
// (a Kubernetes object UID; also the agent's file and leaf name rule).
var residueIDRE = regexp.MustCompile(`^[0-9a-z-]{1,128}$`)

// Kubernetes object name shapes of a recorded owner: the namespace is a
// DNS-1123 label, the VirtualMachine name a DNS-1123 subdomain.
var (
	ownerNamespaceRE = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)
	ownerNameRE      = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`)
)

// maxOwnerName is the longest VirtualMachine name.
const maxOwnerName = 253

// ResidueBusyState reports whether s is a state a placement's busy
// operation may be reported in (one that holds a VM).
func ResidueBusyState(s providerv1.OperationRecordState) bool { return residueBusyStates[s] }

// residueBusyStates are the operation states a placement's busy operation
// may be reported in: the ones that hold a VM.
var residueBusyStates = map[providerv1.OperationRecordState]bool{
	providerv1.OperationRecordState_OPERATION_RECORD_STATE_ACCEPTED:        true,
	providerv1.OperationRecordState_OPERATION_RECORD_STATE_EXECUTING:       true,
	providerv1.OperationRecordState_OPERATION_RECORD_STATE_OUTCOME_UNKNOWN: true,
	providerv1.OperationRecordState_OPERATION_RECORD_STATE_FAILED_DIRTY:    true,
}

// VerifyResidue checks the residue report r of a HostAnswer against the
// residue_version the manager sent (requested):
//   - none is allowed when it sent 0;
//   - a report echoes requested (requested_version) and names the content
//     version it used (version): at least 1, at most requested and at most
//     ResidueVersion;
//   - its encoded size is at most MaxResidueBytes;
//   - NOT_MEASURED holds nothing else; MEASURED has a snapshot age of at
//     most MaxResidueSnapshotAgeSeconds;
//   - counts are of known classes and kinds, each above 0, strictly
//     ascending by class then kind (so each at most once);
//   - at most MaxResiduePlacements placements, none when over_limit is
//     set, strictly ascending by VM UID then binding, each by the field
//     rules of residuePlacementRule (no free string: identifiers and
//     Kubernetes names of their shapes only).
//
// A nil r is valid: an agent that does not implement the report, or a
// request that lost its residue_version in transit, gives none, which the
// manager treats as "not reported" (never as "no residue"); nothing is
// decided from a report.
func VerifyResidue(r *providerv1.ResidueReport, requested uint32) error {
	if r == nil {
		return nil
	}
	switch {
	case requested == 0 && !mutationOff(guardAnswerResidueOnlyWhenAsked):
		return refuse("a residue report in the answer to a request that asked for none")
	case r.GetRequestedVersion() != requested:
		return refuse("the residue report echoes version %d, but the request sent %d", r.GetRequestedVersion(), requested)
	case r.GetVersion() == 0 || r.GetVersion() > requested || r.GetVersion() > ResidueVersion:
		return refuse("the residue report uses version %d, not between 1 and the lower of the request's %d and %d",
			r.GetVersion(), requested, ResidueVersion)
	case proto.Size(r) > MaxResidueBytes && !mutationOff(guardAnswerResidueBounded):
		return refuse("the residue report is %d bytes, above %d", proto.Size(r), MaxResidueBytes)
	}
	switch r.GetState() {
	case providerv1.ResidueReportState_RESIDUE_REPORT_STATE_NOT_MEASURED:
		if (r.GetSnapshotAgeSeconds() != 0 || r.GetTapListOverflow() || len(r.GetCounts()) != 0 || r.GetOverLimit() ||
			len(r.GetPlacements()) != 0) && !mutationOff(guardAnswerResidueNotMeasuredEmpty) {
			return refuse("a residue report that is not measured carries a snapshot")
		}
		return nil
	case providerv1.ResidueReportState_RESIDUE_REPORT_STATE_MEASURED:
	default:
		return refuse("the residue report state %d is not in the closed set", r.GetState())
	}
	switch {
	case r.GetSnapshotAgeSeconds() > MaxResidueSnapshotAgeSeconds:
		return refuse("the residue snapshot is %d seconds old, above %d", r.GetSnapshotAgeSeconds(), MaxResidueSnapshotAgeSeconds)
	case len(r.GetCounts()) > MaxResidueCounts:
		return refuse("the residue report has %d counts, above %d", len(r.GetCounts()), MaxResidueCounts)
	case len(r.GetPlacements()) > MaxResiduePlacements && !mutationOff(guardAnswerResidueBounded):
		return refuse("the residue report lists %d placements, above %d", len(r.GetPlacements()), MaxResiduePlacements)
	case r.GetOverLimit() && len(r.GetPlacements()) != 0:
		return refuse("a residue report over its limit lists placements")
	}
	var prevClass providerv1.ResidueClass
	var prevKind providerv1.ResidueKind
	for i, c := range r.GetCounts() {
		switch {
		case c.GetClass() < residueClassFirst || c.GetClass() > residueClassLast:
			return refuse("residue count %d: the class is not in the closed set", i)
		case c.GetKind() < residueKindFirst || c.GetKind() > residueKindLast:
			return refuse("residue count %d: the kind is not in the closed set", i)
		case c.GetCount() == 0:
			return refuse("residue count %d is 0", i)
		case i > 0 && (c.GetClass() < prevClass || (c.GetClass() == prevClass && c.GetKind() <= prevKind)):
			return refuse("residue count %d is repeated or out of order", i)
		}
		prevClass, prevKind = c.GetClass(), c.GetKind()
	}
	var prev *providerv1.ResiduePlacement
	for i, p := range r.GetPlacements() {
		if broken := residuePlacementRule(p); broken != "" {
			return refuse("residue placement %d: %s", i, broken)
		}
		if prev != nil && !residuePlacementBefore(prev, p) {
			return refuse("residue placement %d is repeated or out of order", i)
		}
		prev = p
	}
	return nil
}

// residuePlacementBefore reports whether a sorts strictly before b (by VM
// UID, then binding).
func residuePlacementBefore(a, b *providerv1.ResiduePlacement) bool {
	if a.GetVmUid() != b.GetVmUid() {
		return a.GetVmUid() < b.GetVmUid()
	}
	return bytes.Compare(a.GetBindingId(), b.GetBindingId()) < 0
}

// residuePlacementRule returns the field rule of one placement that p
// breaks, or "".
func residuePlacementRule(p *providerv1.ResiduePlacement) string {
	presence := p.GetPresence()
	recorded := presence == providerv1.VMPresence_VM_PRESENCE_CREATING || presence == providerv1.VMPresence_VM_PRESENCE_PRESENT
	switch {
	case !residueIDRE.MatchString(p.GetVmUid()):
		return "the VM UID is malformed"
	case len(p.GetBindingId()) != 0 && len(p.GetBindingId()) != IDLen:
		return "the binding is not 16 bytes"
	case presence < providerv1.VMPresence_VM_PRESENCE_CREATING || presence > providerv1.VMPresence_VM_PRESENCE_NO_RECORD:
		return "the presence is not in the closed set"
	case len(p.GetBindingId()) == 0 && presence != providerv1.VMPresence_VM_PRESENCE_NO_RECORD &&
		presence != providerv1.VMPresence_VM_PRESENCE_DELETED:
		return "a placement without a binding is recorded"
	case p.GetProviderUid() != "" && !residueIDRE.MatchString(p.GetProviderUid()):
		return "the Provider UID is malformed"
	case !recorded && (p.GetProviderUid() != "" || p.GetOwnerNamespace() != "" || p.GetOwnerName() != ""):
		return "a placement the store holds no record of names a Provider or owner"
	case (p.GetOwnerNamespace() == "") != (p.GetOwnerName() == ""):
		return "the owner is half named"
	case p.GetOwnerNamespace() != "" && p.GetProviderUid() == "":
		return "an owner without its Provider"
	case p.GetOwnerNamespace() != "" && !ResidueOwnerShaped(p.GetOwnerNamespace(), p.GetOwnerName()) &&
		!mutationOff(guardAnswerResidueOwnerShape):
		return "the owner is not a Kubernetes namespace and name"
	case len(p.GetBusyOpId()) != 0 && len(p.GetBusyOpId()) != IDLen:
		return "the busy operation is not 16 bytes"
	case (len(p.GetBusyOpId()) == 0) != (p.GetBusyState() == providerv1.OperationRecordState_OPERATION_RECORD_STATE_UNSPECIFIED):
		return "the busy operation and its state disagree"
	case len(p.GetBusyOpId()) != 0 && (!recorded || !residueBusyStates[p.GetBusyState()]):
		return "the busy operation's state does not hold a recorded VM"
	case p.GetItemKinds()&^ResidueKindMask != 0:
		return "an item kind is not in the closed set"
	case p.GetClass() < residueClassFirst || p.GetClass() > residueClassLast:
		return "the class is not in the closed set"
	case p.GetClass() == providerv1.ResidueClass_RESIDUE_CLASS_OWNED && !recorded:
		return "an owned placement the store holds no record of"
	}
	return ""
}

// ResidueIDShaped reports whether s has the shape of a VM UID or Provider
// UID in a residue report.
func ResidueIDShaped(s string) bool { return residueIDRE.MatchString(s) }

// ResidueOwnerShaped reports whether namespace and name have the shape
// Kubernetes admits for a namespace and a VirtualMachine name.
func ResidueOwnerShaped(namespace, name string) bool {
	return ownerNamespaceRE.MatchString(namespace) && len(name) <= maxOwnerName && ownerNameRE.MatchString(name)
}
