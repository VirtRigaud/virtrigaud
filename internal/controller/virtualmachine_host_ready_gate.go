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
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/k8s"
)

// This file holds the power-on (and first Create) of a VM of a Provider whose
// type runs a per-host agent until the VM's Host is Ready. A host that lost
// power and came back answers its agent's calls before the manager has
// verified it again (its storage recovering, its components not yet
// verified); a power-on sent then starts the VM on a host the manager does not
// consider usable. Power-off, graceful shutdown, reboot, delete and
// orphan-on-delete are never held: an operator must always be able to stop or
// remove a VM on a degraded host. A signed PowerOn or Create already in
// flight is still asked about and closed on the host's answers as before;
// only a delivery that would execute it on the host (a new attempt, or the
// redelivery of one the host signed it holds no record of) is held.

const (
	// hostReadyWaiterIndex is the cache field index of every VirtualMachine
	// held by this gate (Ready=False/WaitingForHostReady), by the Host it
	// waits for ("namespace/name", the namespace being its Provider's). A VM
	// that is not held has no value, so a Host that becomes Ready lists only
	// its own waiters.
	hostReadyWaiterIndex = "virtrigaud.io/host-ready-waiter"
	// hostReadyRecheckInterval is the requeue of a held VM. The Host watch
	// wakes it as soon as its Host becomes Ready; this is only the fallback
	// for a missed event, so it is slow enough that a host down for long
	// does not turn its VMs into a poll.
	hostReadyRecheckInterval = 30 * time.Second
	// hostReadyOpPowerOn and hostReadyOpCreate name what is held, in the
	// condition message.
	hostReadyOpPowerOn = "power-on"
	hostReadyOpCreate  = "create"
)

// agentHostGateApplies reports whether the host-Ready gate applies to the VMs
// of providerCR: a Provider whose type runs a per-host agent (the predicate
// behind the host inventory, hostMaxVMs and the heartbeat age check). Other
// Providers are unchanged.
func agentHostGateApplies(providerCR *infravirtrigaudiov1beta1.Provider) bool {
	return hostInventoryInScope(providerCR)
}

// hostNotReadyCause returns "" when h is Ready for a power-on, or why it is
// not: its Ready condition True for its current generation, and each of
// ComponentsReady and StorageReady, when the Host carries it, True. Ready
// already folds in ComponentsReady (applyHostInventory demotes a host the
// Provider reports ready while ComponentsReady is not True) but not
// StorageReady, which only keeps a host out of placement; both are checked
// here so a recovering store holds the power-on. The cause names condition
// types and reasons only, so it is the same on every reconcile while the
// Host's state holds.
func hostNotReadyCause(h *infravirtrigaudiov1beta1.Host) string {
	if h == nil {
		return "it is not registered as a Host of the VM's Provider (if it is gone for good, delete the VM; for a create, " +
			"an administrator may instead clear status.placement.pendingHost)"
	}
	c := meta.FindStatusCondition(h.Status.Conditions, k8s.ConditionReady)
	switch {
	case c == nil:
		return "its Ready condition is not set yet"
	case c.Status != metav1.ConditionTrue:
		return fmt.Sprintf("its Ready condition is %s (%s)", c.Status, c.Reason)
	case c.ObservedGeneration != h.Generation:
		return "its Ready condition was not computed for its current generation yet"
	}
	for _, t := range []string{infravirtrigaudiov1beta1.HostConditionComponentsReady, infravirtrigaudiov1beta1.HostConditionStorageReady} {
		if c := meta.FindStatusCondition(h.Status.Conditions, t); c != nil && c.Status != metav1.ConditionTrue {
			return fmt.Sprintf("its %s condition is %s (%s)", t, c.Status, c.Reason)
		}
	}
	return ""
}

// hostReadyForPowerOn reports whether h is Ready for a power-on
// (hostNotReadyCause).
func hostReadyForPowerOn(h *infravirtrigaudiov1beta1.Host) bool {
	return h != nil && hostNotReadyCause(h) == ""
}

// hostReadyHoldMessage is the Ready message of a VM whose op is held for
// hostID: it names the host and why it is not Ready, and is the same on every
// reconcile while that holds, so a held VM's status is written once.
func hostReadyHoldMessage(op, hostID, cause string) string {
	return fmt.Sprintf("the %s of this VM waits for its host %s to be Ready: %s; nothing is sent to the host until it is Ready",
		op, hostID, cause)
}

// hostGateCause returns why the Host hostID of providerCR is not Ready for a
// power-on (hostNotReadyCause), or "" when it is, or when the gate does not
// apply (a Provider whose type runs no per-host agent, or no host). Only a
// failed read of the Host is an error.
func (r *VirtualMachineReconciler) hostGateCause(ctx context.Context, providerCR *infravirtrigaudiov1beta1.Provider,
	hostID, op string) (string, error) {
	if !agentHostGateApplies(providerCR) || hostID == "" {
		return "", nil
	}
	h, err := r.providerHost(ctx, providerCR, hostID)
	if err != nil {
		return "", fmt.Errorf("read the Host of a %s: %w", op, err)
	}
	return hostNotReadyCause(h), nil
}

// holdUntilHostReady holds op (hostReadyOpPowerOn or hostReadyOpCreate) of vm
// on hostID while that Host is not Ready, for a VM of a Provider whose type
// runs a per-host agent. When held it sets Ready=False/WaitingForHostReady
// (ObservedGeneration set), writes the status and returns the requeue;
// nothing is sent. held is false when the gate does not apply or the Host is
// Ready. Only a failed read of the Host is returned as an error.
func (r *VirtualMachineReconciler) holdUntilHostReady(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine,
	providerCR *infravirtrigaudiov1beta1.Provider, hostID, op string) (ctrl.Result, bool, error) {
	cause, err := r.hostGateCause(ctx, providerCR, hostID, op)
	if err != nil || cause == "" {
		return ctrl.Result{}, false, err
	}
	return r.holdForHost(ctx, vm, hostID, op, cause), true, nil
}

// holdForHost records the hold of op of vm for hostID, not Ready for cause:
// Ready=False/WaitingForHostReady, the status written, a bounded requeue.
func (r *VirtualMachineReconciler) holdForHost(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine,
	hostID, op, cause string) ctrl.Result {
	log.FromContext(ctx).Info("Holding the VM's "+op+" until its host is Ready", "host", hostID, "cause", cause)
	k8s.SetReadyCondition(&vm.Status.Conditions, metav1.ConditionFalse, k8s.ReasonWaitingForHostReady,
		hostReadyHoldMessage(op, hostID, cause), vm.Generation)
	r.updateStatus(ctx, vm)
	return ctrl.Result{RequeueAfter: hostReadyRecheckInterval}
}

// wantsPowerOn reports whether vm, not being deleted, asks to run: its
// spec.powerState is On (the default when unset).
func wantsPowerOn(vm *infravirtrigaudiov1beta1.VirtualMachine) bool {
	if !vm.DeletionTimestamp.IsZero() {
		return false
	}
	return vm.Spec.PowerState == "" || vm.Spec.PowerState == infravirtrigaudiov1beta1.PowerStateOn
}

// holdRedeliveryUntilHostReady applies the gate to the redelivery of the
// in-flight attempt a, which its host just signed it holds no record of
// (NO_RECORD): a PowerOn or a Create, which that delivery would execute
// anew, is not delivered while a's host is not Ready. done is false when the
// redelivery may go ahead (another kind, the gate does not apply, or the host
// is Ready). Otherwise:
//   - a PowerOn of a VM that no longer asks to run (spec.powerState changed
//     to Off or OffGraceful) is never delivered: it is superseded
//     (supersedeForPowerChange), so the power-off the spec now asks for is
//     not blocked behind it, and a later power-on is a new attempt;
//   - any other held redelivery is held with stepHeld, a hold a Delete may
//     supersede (a PowerOn, supersedableByDelete) and force-delete releases
//     (a PowerOn or a Create); a Create a plain Delete waits for, as for any
//     Create in flight.
func (r *VirtualMachineReconciler) holdRedeliveryUntilHostReady(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine,
	ia identityAttempt, a *infravirtrigaudiov1beta1.OperationAttempt) (step attemptStep, res ctrl.Result, done bool, err error) {
	var op string
	switch a.Kind {
	case infravirtrigaudiov1beta1.OperationAttemptKindPowerOn:
		op = hostReadyOpPowerOn
	case infravirtrigaudiov1beta1.OperationAttemptKindCreate:
		op = hostReadyOpCreate
	default:
		return stepWaiting, ctrl.Result{}, false, nil
	}
	cause, err := r.hostGateCause(ctx, ia.providerCR, a.HostID, op)
	if err != nil {
		return stepWaiting, ctrl.Result{}, true, err
	}
	if cause == "" {
		return stepWaiting, ctrl.Result{}, false, nil
	}
	if op == hostReadyOpPowerOn && vm.DeletionTimestamp.IsZero() && !wantsPowerOn(vm) {
		res, err := r.supersedeForPowerChange(ctx, vm, a)
		return stepWaiting, res, true, err
	}
	return stepHeld, r.holdForHost(ctx, vm, a.HostID, op, cause), true, nil
}

// waitingForHostReady reports whether vm, not being deleted, is held by this
// gate (Ready=False/WaitingForHostReady).
func waitingForHostReady(vm *infravirtrigaudiov1beta1.VirtualMachine) bool {
	if !vm.DeletionTimestamp.IsZero() {
		return false
	}
	c := meta.FindStatusCondition(vm.Status.Conditions, k8s.ConditionReady)
	return c != nil && c.Status == metav1.ConditionFalse && c.Reason == k8s.ReasonWaitingForHostReady
}

// gatedHostKey is the Host a held vm waits for: its bound host or, before it
// is bound, its pending host, in its Provider's namespace. ok is false when it
// names none.
func gatedHostKey(vm *infravirtrigaudiov1beta1.VirtualMachine) (types.NamespacedName, bool) {
	host := boundHost(vm)
	if host == "" {
		host = pendingHost(vm)
	}
	if host == "" {
		return types.NamespacedName{}, false
	}
	return types.NamespacedName{Namespace: placementProviderKey(vm).Namespace, Name: host}, true
}

// hostReadyWaiterIndexValue is the hostReadyWaiterIndex extractor.
func hostReadyWaiterIndexValue(obj client.Object) []string {
	vm, ok := obj.(*infravirtrigaudiov1beta1.VirtualMachine)
	if !ok || !waitingForHostReady(vm) {
		return nil
	}
	key, ok := gatedHostKey(vm)
	if !ok {
		return nil
	}
	return []string{key.String()}
}

// hostReadyWaiterIndexRegistered records the field indexers (one per manager
// cache) hostReadyWaiterIndex is registered in.
var hostReadyWaiterIndexRegistered sync.Map

// indexHostReadyWaiters registers hostReadyWaiterIndex in mgr's cache once.
func indexHostReadyWaiters(mgr ctrl.Manager) error {
	indexer := mgr.GetFieldIndexer()
	if _, done := hostReadyWaiterIndexRegistered.LoadOrStore(indexer, struct{}{}); done {
		return nil
	}
	if err := indexer.IndexField(context.Background(), &infravirtrigaudiov1beta1.VirtualMachine{},
		hostReadyWaiterIndex, hostReadyWaiterIndexValue); err != nil {
		hostReadyWaiterIndexRegistered.Delete(indexer)
		return fmt.Errorf("index VirtualMachine by %s: %w", hostReadyWaiterIndex, err)
	}
	return nil
}

// hostBecameReady reports whether a Host update made it Ready for a power-on
// (hostReadyForPowerOn) when it was not before, including a Ready condition
// that caught up with a new generation.
func hostBecameReady(oldHost, newHost *infravirtrigaudiov1beta1.Host) bool {
	return !hostReadyForPowerOn(oldHost) && hostReadyForPowerOn(newHost)
}

// hostReadyWaitersOf returns a reconcile request for every VirtualMachine held
// until host is Ready (hostReadyWaiterIndex). The fan-out is bounded to that
// host's held VMs. The listed items are shared with the cache and only read.
func hostReadyWaitersOf(ctx context.Context, reader client.Reader, host types.NamespacedName) []reconcile.Request {
	var vms infravirtrigaudiov1beta1.VirtualMachineList
	if err := reader.List(ctx, &vms, client.MatchingFields{hostReadyWaiterIndex: host.String()},
		client.UnsafeDisableDeepCopy); err != nil {
		log.FromContext(ctx).Error(err, "Failed to list the VirtualMachines waiting for their host to be Ready; "+
			"they are retried at the end of their requeue", "host", host.String())
		return nil
	}
	reqs := make([]reconcile.Request, 0, len(vms.Items))
	for i := range vms.Items {
		vm := &vms.Items[i]
		// The key is re-checked (defense in depth): the index value is the key.
		if key, ok := gatedHostKey(vm); !ok || key != host || !waitingForHostReady(vm) {
			continue
		}
		reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(vm)})
	}
	return reqs
}
