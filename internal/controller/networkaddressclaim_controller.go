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
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/devgate"
	"github.com/projectbeskar/virtrigaud/internal/netclaim"
	"github.com/projectbeskar/virtrigaud/internal/obs/metrics"
)

// Event reasons of the claim controller.
const (
	// EventReasonNetworkClaimOrphaned: a claim's owner is gone without proof
	// that no host still authorises its address.
	EventReasonNetworkClaimOrphaned = "NetworkClaimOrphaned"
	// EventReasonNetworkClaimCollision: an object under a claim name does
	// not match its key.
	EventReasonNetworkClaimCollision = "NetworkClaimCollision"
)

// DevNetworkClaimsFlagName is the manager flag that runs the network address
// claim controller (development builds only).
const DevNetworkClaimsFlagName = "dev-network-claims"

// errNetworkClaimsRelease refuses --dev-network-claims in a release build.
var errNetworkClaimsRelease = errors.New("--" + DevNetworkClaimsFlagName + " needs a development build (the " +
	devgate.BuildTag + " build tag): release builds never act on network address claims")

// CheckNetworkClaimsFlag refuses --dev-network-claims (on) in a release
// build.
func CheckNetworkClaimsFlag(on bool) error {
	if on && !devgate.Compiled {
		return errNetworkClaimsRelease
	}
	return nil
}

// msgNetworkClaimOrphaned is the Orphaned event message. It names no tenant
// object: the claim itself carries its owner.
const msgNetworkClaimOrphaned = "the owner VirtualMachine is gone without proof that no host still authorises this " +
	"address; it is held (never reused) until an approved recovery request releases it"

// NetworkAddressClaimReconciler handles claims whose owner VirtualMachine is
// gone, and completes the manager's own deletes. Every decision rests on
// uncached reads (APIReader) and is applied with the read's resourceVersion
// (netclaim.Store), so a stale informer cache or a second manager instance
// cannot make it release a claim that is still owned:
//
//   - owner present (same namespace, name and uid): nothing (the owner's
//     reconcile decides);
//   - owner gone, claim Reserved (never sent to a host): deleted;
//   - owner gone, claim InUse or Releasing: Orphaned (held, Warning event,
//     metric); never released here;
//   - Orphaned: kept; only an approved recovery request releases it;
//   - being deleted (only the manager can have deleted it): finalized.
//
// It is registered only by a development build started with the network
// claims flag (release builds never act on claims).
type NetworkAddressClaimReconciler struct {
	client.Client
	// APIReader reads claims and VirtualMachines from the API server.
	APIReader client.Reader
	// Recorder receives the claim events.
	Recorder record.EventRecorder
}

// +kubebuilder:rbac:groups=infra.virtrigaud.io,resources=networkaddressclaims,verbs=get;list;watch;create;update;delete
// +kubebuilder:rbac:groups=infra.virtrigaud.io,resources=networkaddressclaims/status,verbs=update;patch
// +kubebuilder:rbac:groups=infra.virtrigaud.io,resources=networkaddressclaims/finalizers,verbs=update

// store returns the claim store of r.
func (r *NetworkAddressClaimReconciler) store() *netclaim.Store {
	return &netclaim.Store{Client: r.Client, Reader: r.APIReader}
}

// Reconcile applies the owner-gone rows of the release table to one claim.
func (r *NetworkAddressClaimReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
	s := r.store()
	c, err := s.Get(ctx, req.Name)
	if err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !c.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, s.Apply(ctx, c, netclaim.Decide(netclaim.Facts{Phase: c.Status.Phase, Deleting: true}))
	}
	if _, err := netclaim.Check(c); err != nil {
		// Never acted on: neither released nor orphaned.
		logger.Error(err, "An object under a claim name does not match its key; it is left as it is", "claim", c.Name)
		if r.Recorder != nil {
			r.Recorder.Event(c, corev1.EventTypeWarning, EventReasonNetworkClaimCollision,
				"this object's name is not the name of its address key; the manager does not act on it")
		}
		return ctrl.Result{}, nil
	}
	present, err := r.ownerPresent(ctx, c)
	if err != nil {
		return ctrl.Result{}, err
	}
	if present {
		return ctrl.Result{}, nil
	}
	d := netclaim.Decide(netclaim.Facts{Phase: c.Status.Phase, OwnerPresent: false})
	if err := s.Apply(ctx, c, d); err != nil {
		if apierrors.IsConflict(err) {
			return ctrl.Result{Requeue: true}, nil
		}
		return ctrl.Result{}, err
	}
	switch d.Action {
	case netclaim.ActionOrphan:
		metrics.RecordNetworkClaimOrphaned()
		logger.Info("Network address claim orphaned: its owner is gone", "claim", c.Name)
		if r.Recorder != nil {
			r.Recorder.Event(c, corev1.EventTypeWarning, EventReasonNetworkClaimOrphaned, msgNetworkClaimOrphaned)
		}
	case netclaim.ActionDelete:
		logger.Info("Network address claim released: its owner is gone and nothing carrying it was sent", "claim", c.Name)
	}
	return ctrl.Result{}, nil
}

// ownerPresent reads the claim's owner from the API server: present when an
// object of that namespace and name exists with the claim's owner uid.
func (r *NetworkAddressClaimReconciler) ownerPresent(ctx context.Context, c *infravirtrigaudiov1beta1.NetworkAddressClaim) (bool, error) {
	vm := &infravirtrigaudiov1beta1.VirtualMachine{}
	o := c.Spec.Owner
	err := r.APIReader.Get(ctx, types.NamespacedName{Namespace: o.Namespace, Name: o.Name}, vm)
	switch {
	case apierrors.IsNotFound(err):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("read the owner of claim %s: %w", c.Name, err)
	}
	return string(vm.UID) == o.UID, nil
}

// SetupWithManager watches claims, and VirtualMachines (a VM's deletion
// re-drives its claims, found by the owner-uid label).
func (r *NetworkAddressClaimReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.APIReader == nil {
		return errors.New("the network address claim controller needs an uncached API reader")
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&infravirtrigaudiov1beta1.NetworkAddressClaim{}).
		Watches(&infravirtrigaudiov1beta1.VirtualMachine{}, handler.EnqueueRequestsFromMapFunc(r.claimsOfVM)).
		Named("networkaddressclaim").
		Complete(r)
}

// claimsOfVM maps a VirtualMachine to its claims (from the cache: the
// reconcile re-reads each).
func (r *NetworkAddressClaimReconciler) claimsOfVM(ctx context.Context, obj client.Object) []reconcile.Request {
	l := &infravirtrigaudiov1beta1.NetworkAddressClaimList{}
	if err := r.List(ctx, l, client.MatchingLabels{infravirtrigaudiov1beta1.NetworkClaimOwnerUIDLabel: string(obj.GetUID())}); err != nil {
		return nil
	}
	out := make([]reconcile.Request, 0, len(l.Items))
	for i := range l.Items {
		out = append(out, reconcile.Request{NamespacedName: types.NamespacedName{Name: l.Items[i].Name}})
	}
	return out
}
