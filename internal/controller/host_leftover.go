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
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/log"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// Operations left over on a host. When a VirtualMachine goes away while the
// host still holds one of its operations (force-delete, orphan-on-delete), no
// VirtualMachine status names the operation any more, and its placement (a
// guest, its disks and records) stays on the host. The Host's HostResidue
// condition names each such operation that nothing settles by itself, and
// the recovery request that settles it, until its placement is gone.

// maxLeftoverMessages bounds the operations the condition's message names.
const maxLeftoverMessages = 3

// leftoverRunbook is where the way out is described.
const leftoverRunbook = "docs/fencing-recovery-requests.md, Left-over operations"

// hostLeftovers returns one text for each placement of the host's verified
// residue report rep (signed under enrolment) that an operation of a gone
// VirtualMachine holds and that nothing settles by itself:
//
//   - an operation held OUTCOME_UNKNOWN, or one that ended FAILED_DIRTY;
//   - an accepted or executing one that a new manager term stopped
//     (HostAnswers.inheritedAt). One that may still run is not left over, nor
//     is the Delete of a placement_delete that delivers it again.
//
// A VirtualMachine is gone when no object of the owner the host recorded for
// the placement has the placement's uid. A placement without a recorded
// owner is not reported: whether its VirtualMachine exists is not known here.
// A placement is reported only from a snapshot taken after its
// VirtualMachine was found gone, so an ordinary Delete that finished after
// the snapshot is not. A finding the Host's condition already names is kept
// while a restarted manager does not know yet whether the operation is
// stopped (its term has not completed its activation of the host), so a
// restart does not clear it for a moment. The texts name the operation, the VM uid and the
// binding only: the owner's name may be another namespace's.
func (r *HostReconciler) hostLeftovers(ctx context.Context, provider *infravirtrigaudiov1beta1.Provider, host *infravirtrigaudiov1beta1.Host,
	enrolment []byte, rep *providerv1.ResidueReport) []string {
	key := host.Namespace + "/" + host.Name
	prev, _ := r.leftoverGone.Load(key)
	was, _ := prev.(map[string]time.Time)
	seen := map[string]time.Time{}
	now := r.inventoryNow()
	named := ""
	if c := meta.FindStatusCondition(host.Status.Conditions, infravirtrigaudiov1beta1.HostConditionResidue); c != nil {
		named = c.Message
	}
	snapshotAt := now.Add(-time.Duration(rep.GetSnapshotAgeSeconds()) * time.Second)
	var out []string
	for _, p := range rep.GetPlacements() {
		op := hex.EncodeToString(p.GetBusyOpId())
		way := leftoverWayOut(p.GetBusyState(), op)
		if op == "" || way == "" || p.GetOwnerName() == "" {
			continue
		}
		id := p.GetVmUid() + "/" + hex.EncodeToString(p.GetBindingId())
		since, known := was[id]
		reported := strings.Contains(named, op)
		known = known || reported // since is then the zero time: any snapshot is later
		vm := &infravirtrigaudiov1beta1.VirtualMachine{}
		err := r.Get(ctx, types.NamespacedName{Namespace: p.GetOwnerNamespace(), Name: p.GetOwnerName()}, vm)
		switch {
		case err == nil && string(vm.UID) == p.GetVmUid():
			continue
		case err != nil && !apierrors.IsNotFound(err):
			log.FromContext(ctx).Info("Cannot read the VirtualMachine of a placement an operation holds", "host", host.Name,
				logKeyOpID, op, "error", err.Error())
			if !known {
				continue
			}
		}
		if !known {
			since = now
		}
		seen[id] = since
		if !snapshotAt.After(since) && !mutationOff(guardLeftoverSettledSnapshot) {
			continue
		}
		if unfinished(p.GetBusyState()) && !mutationOff(guardLeftoverStoppedOnly) {
			if r.HostAnswers == nil || (r.HostAnswers.PlacementDeletes != nil && r.HostAnswers.PlacementDeletes.Delivers(p.GetBusyOpId())) {
				continue
			}
			if stopped, _ := r.HostAnswers.inheritedAt(provider, host.Name, enrolment, op); !stopped &&
				(!reported || r.HostAnswers.readyAtTerm(provider, host.Name, enrolment)) {
				continue
			}
		}
		out = append(out, fmt.Sprintf("operation %s (%s) of the VirtualMachine with uid %s, which is gone, still holds binding %s: %s",
			op, strings.TrimPrefix(p.GetBusyState().String(), "OPERATION_RECORD_STATE_"), p.GetVmUid(),
			hex.EncodeToString(p.GetBindingId()), way))
	}
	if len(seen) == 0 {
		r.leftoverGone.Delete(key)
	} else {
		r.leftoverGone.Store(key, seen)
	}
	sort.Strings(out)
	return out
}

// unfinished reports whether a host records an operation in s as accepted or
// executing.
func unfinished(s providerv1.OperationRecordState) bool {
	return s == providerv1.OperationRecordState_OPERATION_RECORD_STATE_ACCEPTED ||
		s == providerv1.OperationRecordState_OPERATION_RECORD_STATE_EXECUTING
}

// leftoverWayOut is the recovery request that settles the operation op, left
// over in state s ("" for a state that holds nothing).
func leftoverWayOut(s providerv1.OperationRecordState, op string) string {
	switch {
	case unfinished(s):
		return "a restart or change of the manager stopped it; file an operation_release that names opID " + op +
			" and the binding, then a placement_delete"
	case s == providerv1.OperationRecordState_OPERATION_RECORD_STATE_OUTCOME_UNKNOWN:
		return "its outcome is unknown; file an operation_reinspect or operation_release that names opID " + op +
			" and the binding, then a placement_delete"
	case s == providerv1.OperationRecordState_OPERATION_RECORD_STATE_FAILED_DIRTY:
		return "it has ended; file a placement_delete that names the binding"
	}
	return ""
}

// leftoverMessage joins the first leftovers with where the way out is
// described.
func leftoverMessage(leftovers []string) string {
	shown := leftovers
	more := ""
	if len(shown) > maxLeftoverMessages {
		more = fmt.Sprintf("; and %d more", len(shown)-maxLeftoverMessages)
		shown = shown[:maxLeftoverMessages]
	}
	return strings.Join(shown, "; ") + more + " (" + leftoverRunbook + ")"
}
