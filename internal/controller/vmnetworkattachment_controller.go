/*
Copyright 2025.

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
	"sort"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/netcatalog"
	"github.com/projectbeskar/virtrigaud/internal/obs/metrics"
)

// VMNetworkAttachmentReconciler reconciles a VMNetworkAttachment object. It
// is the only writer of the status of an attachment with a
// spec.network.cloudHypervisor block: whether the catalogue entry it names
// is usable from its namespace on each cloudhypervisor Provider that a VM of
// its namespace uses it with (providerStatus, by "<namespace>/<name>"). The
// status never shows the entry's physical network or VLAN, nor anything of
// another namespace, and is written only when it changes (no timestamps).
// Any other attachment is only watched: its status is never written. A
// release build, which does not act on the network catalogue, marks such
// an attachment Failed with reason DevelopmentBuildRequired.
type VMNetworkAttachmentReconciler struct {
	client.Client
	Scheme *runtime.Scheme
	// reconciled, set by tests, is called after each reconcile of an
	// attachment with a cloudHypervisor block.
	reconciled func()
}

// The VMNetworkAttachment object itself stays read-only to the manager (issue
// #152); its status is written for attachments with a cloudHypervisor block.
// The other kinds are read to decide that status. The apiGroup is
// infra.virtrigaud.io.
// +kubebuilder:rbac:groups=infra.virtrigaud.io,resources=vmnetworkattachments,verbs=get;list;watch
// +kubebuilder:rbac:groups=infra.virtrigaud.io,resources=vmnetworkattachments/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=infra.virtrigaud.io,resources=virtualmachines;providers;hostpools,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get;list;watch

// Reasons of an attachment's Validated condition (besides the entry states,
// netcatalog's AttachmentEntry*).
const (
	// attachmentReasonNotInUse: no VM of the namespace uses the attachment
	// with a cloudhypervisor Provider.
	attachmentReasonNotInUse = "NotInUse"
	// attachmentReasonDevelopmentOnly: this build does not act on the
	// network catalogue.
	attachmentReasonDevelopmentOnly = "DevelopmentBuildRequired"
)

// Fixed messages of an attachment's status: they name nothing but the
// attachment's own entry state, never a physical network, a VLAN or anything
// of another namespace.
const (
	msgAttachmentGranted       = "the catalogue entry exists, is valid and grants this namespace"
	msgAttachmentGrantedNone   = msgAttachmentGranted + "; its antiSpoof is None: no anti-spoofing and no isolation"
	msgAttachmentNotGranted    = "this namespace is not granted the catalogue entry on this Provider"
	msgAttachmentEntryNotFound = "the Provider's HostPool has no catalogue entry of this name"
	msgAttachmentEntryInvalid  = "the catalogue entry is invalid; the Provider's administrator must correct it"
	msgAttachmentNotInUse      = "no VM of this namespace uses the attachment with a cloudhypervisor Provider"
	msgAttachmentDevOnly       = "this build does not act on network catalogue entries: they are acted on only by " +
		"development builds until anti-spoofing enforcement and address ownership are available"
	msgAttachmentAllGranted = "the catalogue entry is usable on every cloudhypervisor Provider the namespace's VMs use it with"
	msgAttachmentRefusedFmt = "the catalogue entry is not usable on Provider %s: %s"
)

// maxAttachmentProviders bounds the Providers an attachment's status lists.
const maxAttachmentProviders = 32

// attachmentProviderState is the state of an attachment's entry on one
// Provider.
type attachmentProviderState struct {
	key   string
	state string
	none  bool
}

// Reconcile writes the status of a VMNetworkAttachment with a
// cloudHypervisor block when it changed (see VMNetworkAttachmentReconciler).
func (r *VMNetworkAttachmentReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, retErr error) {
	timer := metrics.NewReconcileTimer("VMNetworkAttachment")
	defer func() {
		outcome := metrics.OutcomeSuccess
		switch {
		case retErr != nil:
			outcome = metrics.OutcomeError
		case result.Requeue || result.RequeueAfter > 0:
			outcome = metrics.OutcomeRequeue
		}
		timer.Finish(outcome)
	}()

	att := &infravirtrigaudiov1beta1.VMNetworkAttachment{}
	if err := r.Get(ctx, req.NamespacedName, att); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	ch := att.Spec.Network.CloudHypervisor
	if ch == nil || !att.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}
	if r.reconciled != nil {
		defer r.reconciled()
	}
	var states []attachmentProviderState
	if netcatalog.ActsOnCatalogue {
		var err error
		if states, err = r.providerStates(ctx, att, ch.CatalogEntry); err != nil {
			return ctrl.Result{}, err
		}
	}
	next := att.Status.DeepCopy()
	applyAttachmentStatus(next, att.Generation, ch.CatalogEntry, states, netcatalog.ActsOnCatalogue)
	if equality.Semantic.DeepEqual(&att.Status, next) {
		return ctrl.Result{}, nil
	}
	att.Status = *next
	if err := r.Status().Update(ctx, att); err != nil {
		return ctrl.Result{}, fmt.Errorf("update status of VMNetworkAttachment %s/%s: %w", att.Namespace, att.Name, err)
	}
	return ctrl.Result{}, nil
}

// providerStates is the state of entry on each cloudhypervisor Provider a VM
// of att's namespace uses att with, sorted by Provider key, at most
// maxAttachmentProviders.
func (r *VMNetworkAttachmentReconciler) providerStates(ctx context.Context, att *infravirtrigaudiov1beta1.VMNetworkAttachment,
	entry string) ([]attachmentProviderState, error) {
	var vms infravirtrigaudiov1beta1.VirtualMachineList
	if err := r.List(ctx, &vms, client.InNamespace(att.Namespace)); err != nil {
		return nil, fmt.Errorf("list VirtualMachines in namespace %s: %w", att.Namespace, err)
	}
	keys := map[types.NamespacedName]bool{}
	for i := range vms.Items {
		if vmUsesAttachment(&vms.Items[i], att.Name) {
			keys[vmProviderKey(&vms.Items[i])] = true
		}
	}
	sorted := make([]types.NamespacedName, 0, len(keys))
	for k := range keys {
		sorted = append(sorted, k)
	}
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].String() < sorted[j].String() })
	var out []attachmentProviderState
	for _, k := range sorted {
		if len(out) == maxAttachmentProviders {
			break
		}
		p := &infravirtrigaudiov1beta1.Provider{}
		switch err := r.Get(ctx, k, p); {
		case apierrors.IsNotFound(err):
			continue
		case err != nil:
			return nil, fmt.Errorf("get Provider %s: %w", k, err)
		}
		if providerType(p) != infravirtrigaudiov1beta1.ProviderTypeCloudHypervisor {
			continue
		}
		s, err := r.entryState(ctx, p, att.Namespace, entry)
		if err != nil {
			return nil, err
		}
		s.key = k.String()
		out = append(out, s)
	}
	return out, nil
}

// entryState is the state of entry on Provider p for namespace ns: the
// Provider's own grant first (a namespace that may not use the Provider
// learns nothing of its catalogue), then the entry in its single HostPool,
// its validity and its grant (netcatalog.Granted).
func (r *VMNetworkAttachmentReconciler) entryState(ctx context.Context, p *infravirtrigaudiov1beta1.Provider, ns,
	entry string) (attachmentProviderState, error) {
	ok, err := consumerAllowed(ctx, r, p, ns)
	if err != nil {
		return attachmentProviderState{}, err
	}
	if !ok {
		return attachmentProviderState{state: infravirtrigaudiov1beta1.AttachmentEntryNotGranted}, nil
	}
	var pools infravirtrigaudiov1beta1.HostPoolList
	if err := r.List(ctx, &pools, client.InNamespace(p.Namespace)); err != nil {
		return attachmentProviderState{}, fmt.Errorf("list HostPools in namespace %s: %w", p.Namespace, err)
	}
	var pool *infravirtrigaudiov1beta1.HostPool
	for i := range pools.Items {
		if pools.Items[i].Spec.ProviderRef.Name != p.Name {
			continue
		}
		if pool != nil {
			// More than one: the Provider places nothing (placement says so).
			pool = nil
			break
		}
		pool = &pools.Items[i]
	}
	var e *infravirtrigaudiov1beta1.PoolNetworkRef
	if pool != nil {
		e = netcatalog.Entry(pool.Spec.Networks, entry)
	}
	switch {
	case e == nil:
		return attachmentProviderState{state: infravirtrigaudiov1beta1.AttachmentEntryNotFound}, nil
	case len(netcatalog.ValidateEntry(nil, e)) != 0:
		return attachmentProviderState{state: infravirtrigaudiov1beta1.AttachmentEntryInvalid}, nil
	}
	g := netcatalog.Grant{PoolNamespace: p.Namespace, Namespace: ns}
	if ns != p.Namespace {
		n := &corev1.Namespace{}
		switch err := r.Get(ctx, types.NamespacedName{Name: ns}, n); {
		case err == nil:
			g.Labels, g.NamespaceFound = n.Labels, true
		case !apierrors.IsNotFound(err):
			return attachmentProviderState{}, fmt.Errorf("get namespace %s: %w", ns, err)
		}
	}
	if !netcatalog.Granted(e, g) {
		return attachmentProviderState{state: infravirtrigaudiov1beta1.AttachmentEntryNotGranted}, nil
	}
	return attachmentProviderState{state: infravirtrigaudiov1beta1.AttachmentEntryGranted,
		none: e.AntiSpoof == infravirtrigaudiov1beta1.NetworkAntiSpoofNone}, nil
}

// vmUsesAttachment reports whether vm names the attachment name (in its own
// namespace) on a NIC.
func vmUsesAttachment(vm *infravirtrigaudiov1beta1.VirtualMachine, name string) bool {
	for _, n := range vm.Spec.Networks {
		if n.NetworkRef != nil && n.NetworkRef.Name == name {
			return true
		}
	}
	return false
}

// applyAttachmentStatus sets st (an attachment's status, entry its
// catalogue entry) from states, deterministically: providerStatus, ready,
// phase, the Validated condition and observedGeneration. acts is false in a
// build that does not act on the catalogue.
func applyAttachmentStatus(st *infravirtrigaudiov1beta1.VMNetworkAttachmentStatus, generation int64, entry string,
	states []attachmentProviderState, acts bool) {
	st.ObservedGeneration = generation
	cond := metav1.Condition{Type: infravirtrigaudiov1beta1.VMNetworkAttachmentConditionValidated, ObservedGeneration: generation}
	st.ProviderStatus = nil
	switch {
	case !acts:
		st.Ready, st.Phase = false, infravirtrigaudiov1beta1.NetworkAttachmentPhaseFailed
		cond.Status, cond.Reason, cond.Message = metav1.ConditionFalse, attachmentReasonDevelopmentOnly, msgAttachmentDevOnly
	case len(states) == 0:
		st.Ready, st.Phase = false, infravirtrigaudiov1beta1.NetworkAttachmentPhasePending
		cond.Status, cond.Reason, cond.Message = metav1.ConditionUnknown, attachmentReasonNotInUse, msgAttachmentNotInUse
	default:
		st.ProviderStatus = map[string]infravirtrigaudiov1beta1.ProviderNetworkStatus{}
		st.Ready = true
		cond.Status, cond.Reason, cond.Message = metav1.ConditionTrue, infravirtrigaudiov1beta1.AttachmentEntryGranted,
			msgAttachmentAllGranted
		for _, s := range states {
			ok := s.state == infravirtrigaudiov1beta1.AttachmentEntryGranted
			msg := attachmentStateMessage(s)
			st.ProviderStatus[s.key] = infravirtrigaudiov1beta1.ProviderNetworkStatus{Available: ok, ID: entry,
				State: s.state, Message: msg}
			if s.none && ok {
				cond.Message = msgAttachmentGrantedNone
			}
			if !ok && st.Ready {
				st.Ready = false
				cond.Status, cond.Reason, cond.Message = metav1.ConditionFalse, s.state, fmt.Sprintf(msgAttachmentRefusedFmt, s.key, msg)
			}
		}
		st.Phase = infravirtrigaudiov1beta1.NetworkAttachmentPhaseReady
		if !st.Ready {
			st.Phase = infravirtrigaudiov1beta1.NetworkAttachmentPhaseFailed
		}
	}
	meta.SetStatusCondition(&st.Conditions, cond)
}

// attachmentStateMessage is the fixed message of s.
func attachmentStateMessage(s attachmentProviderState) string {
	switch s.state {
	case infravirtrigaudiov1beta1.AttachmentEntryGranted:
		if s.none {
			return msgAttachmentGrantedNone
		}
		return msgAttachmentGranted
	case infravirtrigaudiov1beta1.AttachmentEntryNotGranted:
		return msgAttachmentNotGranted
	case infravirtrigaudiov1beta1.AttachmentEntryInvalid:
		return msgAttachmentEntryInvalid
	}
	return msgAttachmentEntryNotFound
}

// SetupWithManager sets up the controller with the Manager. Besides its
// attachments it watches what decides their status: the VMs that use them
// (spec changes), and the Providers, HostPools and Namespace labels that
// grant their entries.
func (r *VMNetworkAttachmentReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&infravirtrigaudiov1beta1.VMNetworkAttachment{}).
		Watches(&infravirtrigaudiov1beta1.VirtualMachine{}, handler.EnqueueRequestsFromMapFunc(r.attachmentsOfVM),
			builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&infravirtrigaudiov1beta1.Provider{}, handler.EnqueueRequestsFromMapFunc(r.chAttachmentsIn("")),
			builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&infravirtrigaudiov1beta1.HostPool{}, handler.EnqueueRequestsFromMapFunc(r.chAttachmentsIn("")),
			builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&corev1.Namespace{}, handler.EnqueueRequestsFromMapFunc(r.chAttachmentsOfNamespace),
			builder.WithPredicates(namespaceLabelsChanged())).
		Named("vmnetworkattachment").
		Complete(r)
}

// attachmentsOfVM enqueues the attachments a VM names.
func (r *VMNetworkAttachmentReconciler) attachmentsOfVM(_ context.Context, obj client.Object) []reconcile.Request {
	vm, ok := obj.(*infravirtrigaudiov1beta1.VirtualMachine)
	if !ok {
		return nil
	}
	var out []reconcile.Request
	seen := map[string]bool{}
	for _, n := range vm.Spec.Networks {
		if n.NetworkRef == nil || seen[n.NetworkRef.Name] {
			continue
		}
		seen[n.NetworkRef.Name] = true
		out = append(out, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: vm.Namespace, Name: n.NetworkRef.Name}})
	}
	return out
}

// chAttachmentsIn returns a map function enqueueing every attachment with a
// cloudHypervisor block in namespace ns ("" for all).
func (r *VMNetworkAttachmentReconciler) chAttachmentsIn(ns string) handler.MapFunc {
	return func(ctx context.Context, _ client.Object) []reconcile.Request {
		var l infravirtrigaudiov1beta1.VMNetworkAttachmentList
		opts := []client.ListOption{}
		if ns != "" {
			opts = append(opts, client.InNamespace(ns))
		}
		if err := r.List(ctx, &l, opts...); err != nil {
			return nil
		}
		var out []reconcile.Request
		for i := range l.Items {
			if l.Items[i].Spec.Network.CloudHypervisor != nil {
				out = append(out, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&l.Items[i])})
			}
		}
		return out
	}
}

// chAttachmentsOfNamespace enqueues the attachments with a cloudHypervisor
// block of a Namespace whose labels changed.
func (r *VMNetworkAttachmentReconciler) chAttachmentsOfNamespace(ctx context.Context, obj client.Object) []reconcile.Request {
	return r.chAttachmentsIn(obj.GetName())(ctx, obj)
}
