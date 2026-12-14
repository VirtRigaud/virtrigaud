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
	"fmt"
	"slices"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/k8s"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
)

// capacityExclusionWindow is how long a host whose agent refused this VM's
// Create for capacity (a signed FailedClean host_capacity) is left out of
// the VM's re-scheduling, counted from that refusal. After it the host is a
// candidate again (its room may have come back).
const capacityExclusionWindow = 10 * time.Minute

// capacityRefusedCreate returns the VM's latest Create attempt when it ended
// FailedClean with outcome reason host_capacity: the host's agent signed
// that the attempt was not performed, refused before any once-only or
// irreversible step because the host had no room (its VM leaf cap; an
// existing leaf of the VM is never refused for it, so no VMM of the VM runs
// there). The agent signs that reason only when the refused step made, and
// released, the VM's uid claim itself; a claim (or a prepared binding) of an
// earlier run kept on the host is reported not_performed instead. An agent
// older than that rule may still leave such state behind. Nil otherwise.
func capacityRefusedCreate(vm *infravirtrigaudiov1beta1.VirtualMachine) *infravirtrigaudiov1beta1.OperationAttempt {
	a := findAttempt(vm, contracts.OperationKindCreate)
	if a == nil || a.Phase != infravirtrigaudiov1beta1.OperationAttemptPhaseTerminal ||
		a.Outcome != infravirtrigaudiov1beta1.OperationAttemptOutcomeFailedClean || a.OutcomeReason != operationOutcomeHostCapacity {
		return nil
	}
	return a
}

// capacityExcludedHost is the host the scheduler leaves out for vm now: the
// host of its latest Create when that was refused for capacity less than
// capacityExclusionWindow ago, and only while vm is not bound. "" otherwise.
func capacityExcludedHost(vm *infravirtrigaudiov1beta1.VirtualMachine, now time.Time) string {
	if vm.Status.ID != "" || (vm.Status.Placement != nil && vm.Status.Placement.Host != "") {
		return ""
	}
	a := capacityRefusedCreate(vm)
	if a == nil || a.HostID == "" || now.Sub(a.LastTransitionTime.Time) >= capacityExclusionWindow {
		return ""
	}
	return a.HostID
}

// withCapacityExclusion returns excluded plus host when host is set and at
// least one schedulable candidate is neither host nor already excluded: a capacity
// refusal steers the VM to another host, but never leaves it with no
// candidate at all (the host may have room again before the window ends).
func withCapacityExclusion(excluded []string, host string, candidates []infravirtrigaudiov1beta1.Host) []string {
	if host == "" || slices.Contains(excluded, host) {
		return excluded
	}
	for i := range candidates {
		if n := candidates[i].Name; candidates[i].Spec.Schedulable && n != host && !slices.Contains(excluded, n) {
			return append(slices.Clone(excluded), host)
		}
	}
	return excluded
}

// releaseCapacityRefusedPendingHost releases the pending host of a clustered
// VM whose latest Create the host's agent refused for capacity, so that the
// VM is re-scheduled, for capacityExclusionWindow without that host, instead
// of retrying there while other hosts have room. It reports whether it
// handled the reconcile.
//
// It releases only within capacityExclusionWindow of the refusal and while
// another schedulable Host of the Provider (and of the pending host's pool)
// is left; otherwise the VM would be placed on the same host again, so it
// keeps it and retries there after its backoff, as before.
//
// It releases only a VM whose refused host runs nothing of it: no provider id, no
// bound host, no attempt in flight, and the latest Create attempt (one marker
// per kind; a new attempt starts only once the previous one is Terminal and
// not performed, and a FailedDirty Create holds the VM) a signed FailedClean
// host_capacity of this very pending host. It never releases a VM pinned to
// its pending host: a re-attach of its own domain (ADR-0007 A6, R4), or a
// migration target whose disk was imported there. Nor one whose NICs hold
// address claims: those are bound to the pending host, and another host's
// Create would be refused for the earlier binding until it is proven gone.
//
// The release is a checked status update (resourceVersion), like the record
// of the pending host: when it does not land, the pending host is kept and
// the next reconcile decides again. The attempt marker and its kept intent
// are untouched: the next Create attempt replaces them as usual, after its
// backoff.
func (r *VirtualMachineReconciler) releaseCapacityRefusedPendingHost(ctx context.Context,
	vm *infravirtrigaudiov1beta1.VirtualMachine, providerCR *infravirtrigaudiov1beta1.Provider, host string) (ctrl.Result, bool, error) {
	pl := vm.Status.Placement
	if !identityRequired(providerCR) || pl == nil || host == "" || pl.PendingHost != host || pl.Host != "" ||
		vm.Status.ID != "" || inFlightAttempt(vm) != nil || isReattachPlacement(pl) {
		return ctrl.Result{}, false, nil
	}
	// Only within the window the scheduler leaves the host out: after it,
	// or with no other candidate, the VM would be placed on the same host
	// again, so it stays and retries there.
	if capacityExcludedHost(vm, r.now()) != host {
		return ctrl.Result{}, false, nil
	}
	if r.claimsAvailable() && len(vm.Status.Networks) > 0 {
		return ctrl.Result{}, false, nil
	}
	a := capacityRefusedCreate(vm)
	var hosts infravirtrigaudiov1beta1.HostList
	if err := r.List(ctx, &hosts, client.InNamespace(providerCR.Namespace)); err != nil {
		return ctrl.Result{}, true, fmt.Errorf("list Hosts in namespace %s: %w", providerCR.Namespace, err)
	}
	var candidates []infravirtrigaudiov1beta1.Host
	for i := range hosts.Items {
		h := hosts.Items[i]
		if h.Spec.ProviderRef.Name == providerCR.Name && (pl.Pool == "" || h.Spec.PoolRef.Name == pl.Pool) && h.DeletionTimestamp.IsZero() {
			candidates = append(candidates, h)
		}
	}
	if !slices.Contains(withCapacityExclusion(pl.ExcludedHosts, host, candidates), host) {
		return ctrl.Result{}, false, nil
	}
	if required, err := r.migrationImportHost(ctx, vm); err != nil {
		return ctrl.Result{}, true, err
	} else if required != "" {
		return ctrl.Result{}, false, nil
	}
	logger := log.FromContext(ctx)
	persisted := vm.DeepCopy()
	pl.PendingHost = ""
	pl.PendingResources = nil
	// The VM no longer counts on the host: a leftover assumption of it there
	// must not keep counting.
	r.forgetPlacement(vm)
	msg := fmt.Sprintf("%s attempt %d was not performed on host %s, which signed that it had no room for it (%s); "+
		"the pending host is released and the VM is re-scheduled without that host for %s",
		a.Kind, a.Attempt, host, a.OutcomeReason, capacityExclusionWindow)
	setPlacedCondition(vm, metav1.ConditionFalse, k8s.ReasonOperationHostAtCapacity, msg)
	applyDerivedPhase(vm)
	if err := r.Status().Update(ctx, vm); err != nil {
		vm.Status = persisted.Status
		if apierrors.IsConflict(err) {
			logger.Info("The release of a capacity-refused pending host lost a resourceVersion race; requeueing", "host", host)
			return ctrl.Result{Requeue: true}, true, nil
		}
		return ctrl.Result{}, true, fmt.Errorf("release pending host %s of VirtualMachine %s/%s: %w", host, vm.Namespace, vm.Name, err)
	}
	logger.Info("Released the pending host of a Create refused for capacity; re-scheduling without it",
		"host", host, "attempt", a.Attempt, "window", capacityExclusionWindow.String())
	return ctrl.Result{Requeue: true}, true, nil
}
