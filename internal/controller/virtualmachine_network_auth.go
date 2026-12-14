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
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	"github.com/projectbeskar/virtrigaud/internal/k8s"
	"github.com/projectbeskar/virtrigaud/internal/netcatalog"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// Network catalogue authorisation of VMs of a cloudhypervisor Provider.
//
// Before a VM of such a Provider is created, started or restarted, its NICs
// are resolved against its HostPool's network catalogue (netcatalog.Resolve):
// entry lookup and validation, the entry's namespace grant (the same
// semantics as a Provider's consumerNamespaceSelector), the recorded entry
// identity of a placed VM (an entry removed and re-added with another
// definition is EntryChanged, never applied to a NIC), the MAC policy and the
// address policy. The outcome is the VM's NetworkAuthorized condition. A
// refusal sends nothing (no placement, no image preparation, no Create, no
// power-on); a VM that is running is never stopped by it. An authorised VM's
// NICs are sent to its host as a NetworkAuthorization inside the signed
// request, only to an agent of API version 8 or later; the scheduler places
// it only on hosts whose verified report shows they can realise its entries.
//
// Only development builds act on a catalogue (netcatalog.ActsOnCatalogue):
// a release build refuses every VM that uses one with reason
// DevelopmentBuildRequired.

// networkRefusalRetryInterval re-checks a VM refused for its networks. The
// grant, catalogue and Namespace label watches re-drive it as soon as an
// administrator changes something; this is the safety net.
const networkRefusalRetryInterval = consumerNotAllowedRetryInterval

// networkHostRetryInterval re-checks a VM held because its host's agent has
// not (yet) shown it takes network authorisations: a manager that restarted
// learns the agent's API version at the host's next heartbeat.
const networkHostRetryInterval = 30 * time.Second

// msgNetworkDevelopmentOnly is the NetworkAuthorized message of a release
// build.
const msgNetworkDevelopmentOnly = "this build does not act on network catalogue entries: they are acted on only by " +
	"development builds until anti-spoofing enforcement and address ownership are available; nothing is sent"

// msgNetworkHostCannotEnforce is the NetworkAuthorized message for a host
// whose agent does not take network authorisations.
const msgNetworkHostCannotEnforce = "the VM's host has not shown that its agent takes network authorisations " +
	"(agent API 8 or later); nothing is sent until it does"

// networkGate is the network decision for one VM in one reconcile.
type networkGate struct {
	// applies is true for a VM of a cloudhypervisor Provider.
	applies bool
	// decision is the resolution (zero when !applies).
	decision netcatalog.Decision
}

// authorized reports whether the VM may be realised.
func (g networkGate) authorized() bool { return !g.applies || g.decision.Authorized() }

// vmPlaced reports whether vm was placed on a host (pending or bound) or has
// a provider id: from then on its NICs are fixed.
func vmPlaced(vm *infravirtrigaudiov1beta1.VirtualMachine) bool {
	return vm.Status.ID != "" || pendingHost(vm) != "" || boundHost(vm) != ""
}

// providerHostPool returns the clustered Provider's single HostPool (in its
// namespace, naming it), or nil when there is none or more than one
// (placement reports those).
func (r *VirtualMachineReconciler) providerHostPool(ctx context.Context,
	providerCR *infravirtrigaudiov1beta1.Provider) (*infravirtrigaudiov1beta1.HostPool, error) {
	var list infravirtrigaudiov1beta1.HostPoolList
	if err := r.List(ctx, &list, client.InNamespace(providerCR.Namespace)); err != nil {
		return nil, fmt.Errorf("list HostPools in namespace %s: %w", providerCR.Namespace, err)
	}
	var pool *infravirtrigaudiov1beta1.HostPool
	for i := range list.Items {
		p := &list.Items[i]
		if p.Namespace != providerCR.Namespace || p.Spec.ProviderRef.Name != providerCR.Name {
			continue
		}
		if pool != nil {
			return nil, nil
		}
		pool = p
	}
	return pool, nil
}

// resolveNetworkGate resolves vm's NICs (networks are its attachments,
// index-aligned with spec.networks) against its Provider's catalogue. It
// applies only to a cloudhypervisor Provider. A read error is returned (the
// caller fails closed).
func (r *VirtualMachineReconciler) resolveNetworkGate(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine,
	providerCR *infravirtrigaudiov1beta1.Provider, networks []*infravirtrigaudiov1beta1.VMNetworkAttachment) (networkGate, error) {
	if providerType(providerCR) != infravirtrigaudiov1beta1.ProviderTypeCloudHypervisor {
		return networkGate{}, nil
	}
	pool, err := r.providerHostPool(ctx, providerCR)
	if err != nil {
		return networkGate{}, err
	}
	req := netcatalog.Request{
		Grant:     netcatalog.Grant{PoolNamespace: providerCR.Namespace, Namespace: vm.Namespace},
		Placed:    vmPlaced(vm),
		Recorded:  vm.Status.Networks,
		DigestKey: string(providerCR.UID),
	}
	if pool != nil {
		req.Networks = pool.Spec.Networks
	}
	for i, ref := range vm.Spec.Networks {
		n := netcatalog.NIC{Ref: ref}
		if i < len(networks) {
			n.Attachment = networks[i]
		}
		req.NICs = append(req.NICs, n)
	}
	if vm.Namespace != providerCR.Namespace && netcatalog.HasCatalogue(req.Networks) {
		ns := &corev1.Namespace{}
		switch err := r.Get(ctx, types.NamespacedName{Name: vm.Namespace}, ns); {
		case err == nil:
			req.Grant.Labels, req.Grant.NamespaceFound = ns.Labels, true
		case !apierrors.IsNotFound(err):
			return networkGate{}, fmt.Errorf("get namespace %s: %w", vm.Namespace, err)
		}
	}
	d := netcatalog.Resolve(req)
	if !netcatalog.ActsOnCatalogue && (d.Catalogue || d.Reason != "") {
		d = netcatalog.Decision{Catalogue: d.Catalogue, Reason: k8s.ReasonNetworkDevelopmentOnly, Message: msgNetworkDevelopmentOnly}
	}
	return networkGate{applies: true, decision: d}, nil
}

// applyNetworkCondition records g on vm's NetworkAuthorized condition and
// reports whether it changed: set when the decision has a reason, removed
// otherwise (legacy mode with nothing refused, or not a cloudhypervisor
// Provider).
func applyNetworkCondition(vm *infravirtrigaudiov1beta1.VirtualMachine, g networkGate) bool {
	if !g.applies || g.decision.Reason == "" {
		return meta.RemoveStatusCondition(&vm.Status.Conditions, k8s.ConditionNetworkAuthorized)
	}
	status := metav1.ConditionFalse
	if g.decision.Authorized() {
		status = metav1.ConditionTrue
	}
	prev := meta.FindStatusCondition(vm.Status.Conditions, k8s.ConditionNetworkAuthorized)
	k8s.SetCondition(&vm.Status.Conditions, k8s.ConditionNetworkAuthorized, status, g.decision.Reason, g.decision.Message, vm.Generation)
	return prev == nil || prev.Status != status || prev.Reason != g.decision.Reason || prev.Message != g.decision.Message
}

// holdNetworkUnauthorized holds vm, whose realisation g refuses: nothing is
// sent. The refusal is on NetworkAuthorized and, for a VM not created yet,
// on Provisioning (Ready for a power-on of a VM that is not running); a
// Warning event marks the transition. A running VM is not touched.
func (r *VirtualMachineReconciler) holdNetworkUnauthorized(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine,
	g networkGate, powerOn bool) ctrl.Result {
	if applyNetworkCondition(vm, g) {
		r.recordEvent(vm, corev1.EventTypeWarning, g.decision.Reason, g.decision.Message)
	}
	log.FromContext(ctx).Info("Not realising the VM: its networks are not authorised; nothing is sent",
		"reason", g.decision.Reason)
	msg := "Networks not authorised: " + g.decision.Message
	switch {
	case powerOn && vm.Status.PowerState == infravirtrigaudiov1beta1.ObservedPowerStateOn:
		// A running VM's reboot is held: the VM keeps running, and Ready
		// keeps describing it.
	case powerOn:
		k8s.SetReadyCondition(&vm.Status.Conditions, metav1.ConditionFalse, g.decision.Reason, msg, vm.Generation)
	default:
		setCreateFailure(vm, g.decision.Reason, msg)
	}
	r.updateStatus(ctx, vm)
	return ctrl.Result{RequeueAfter: networkRefusalRetryInterval}
}

// holdNetworkHost holds vm because its host's agent does not take network
// authorisations: nothing is sent.
func (r *VirtualMachineReconciler) holdNetworkHost(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine,
	powerOn bool) ctrl.Result {
	g := networkGate{applies: true, decision: netcatalog.Decision{Catalogue: true,
		Reason: k8s.ReasonNetworkHostCannotEnforce, Message: msgNetworkHostCannotEnforce}}
	res := r.holdNetworkUnauthorized(ctx, vm, g, powerOn)
	res.RequeueAfter = networkHostRetryInterval
	return res
}

// hostTakesNetworkAuthorization reports whether the last verified host
// answer of host came from an agent that takes network authorisations.
func (h *HostAnswers) hostTakesNetworkAuthorization(provider *infravirtrigaudiov1beta1.Provider, hostID string) bool {
	if h == nil || provider == nil {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.hosts[hostAnswerKey(provider, hostID)]
	return s != nil && s.hostAPIVersion >= hostidentity.NetworkAgentAPIVersion
}

// persistNetworkRecord makes vm's status.networks the record g's decision
// keeps, writing it before anything is sent when it differs. An error means
// the record may not be stored: nothing may be sent.
func (r *VirtualMachineReconciler) persistNetworkRecord(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine,
	g networkGate) error {
	if !g.applies || !g.decision.Catalogue || equality.Semantic.DeepEqual(vm.Status.Networks, g.decision.Record) {
		return nil
	}
	vm.Status.Networks = g.decision.Record
	if err := r.writeStatus(ctx, vm); err != nil {
		return fmt.Errorf("record the VM's network entries: %w", err)
	}
	return nil
}

// networkAuthorizationFor is the wire authorisation of g's decision, nil in
// legacy mode. The MAC is left empty: the agent derives it from the VM.
func networkAuthorizationFor(g networkGate) *providerv1.NetworkAuthorization {
	if !g.applies || !g.decision.Catalogue || !g.decision.Authorized() {
		return nil
	}
	auth := &providerv1.NetworkAuthorization{Version: 1}
	for _, n := range g.decision.NICs {
		auth.Nics = append(auth.Nics, &providerv1.NICAuthorization{
			Name:            n.Name,
			CatalogEntry:    n.Entry,
			PhysicalNetwork: n.Identity.PhysicalNetwork,
			AccessVlan:      uint32(n.Identity.VLANID), // #nosec G115 -- validated 0..4094
			Mtu:             uint32(n.Identity.MTU),    // #nosec G115 -- validated 1280..9216
			GuestMtu:        uint32(n.GuestMTU),        // #nosec G115 -- validated <= MTU
			AntiSpoof:       antiSpoofModeOf(n.Identity.AntiSpoof),
		})
	}
	return auth
}

// antiSpoofModeOf maps a catalogue antiSpoof mode to the wire enum
// (UNSPECIFIED, which every agent refuses, for anything unknown).
func antiSpoofModeOf(mode string) providerv1.AntiSpoofMode {
	switch mode {
	case infravirtrigaudiov1beta1.NetworkAntiSpoofNone:
		return providerv1.AntiSpoofMode_ANTI_SPOOF_MODE_NONE
	case infravirtrigaudiov1beta1.NetworkAntiSpoofMACOnly:
		return providerv1.AntiSpoofMode_ANTI_SPOOF_MODE_MAC_ONLY
	case infravirtrigaudiov1beta1.NetworkAntiSpoofStrict:
		return providerv1.AntiSpoofMode_ANTI_SPOOF_MODE_STRICT
	}
	return providerv1.AntiSpoofMode_ANTI_SPOOF_MODE_UNSPECIFIED
}

// requiredEntryLabels are the Host.status.reportedLabels a host needs to be
// a placement for a Create carrying auth: one entry label per distinct
// catalogue entry.
func requiredEntryLabels(auth *providerv1.NetworkAuthorization) []string {
	var out []string
	seen := map[string]bool{}
	for _, n := range auth.GetNics() {
		if seen[n.GetCatalogEntry()] {
			continue
		}
		seen[n.GetCatalogEntry()] = true
		out = append(out, netcatalog.EntryLabel(n.GetCatalogEntry()))
	}
	return out
}

// vmNetworkAttachments reads vm's VMNetworkAttachments, index-aligned with
// spec.networks (nil for a NIC without networkRef).
func (r *VirtualMachineReconciler) vmNetworkAttachments(ctx context.Context,
	vm *infravirtrigaudiov1beta1.VirtualMachine) ([]*infravirtrigaudiov1beta1.VMNetworkAttachment, error) {
	var networks []*infravirtrigaudiov1beta1.VMNetworkAttachment
	for _, netRef := range vm.Spec.Networks {
		if netRef.NetworkRef == nil {
			networks = append(networks, nil)
			continue
		}
		network := &infravirtrigaudiov1beta1.VMNetworkAttachment{}
		if err := r.Get(ctx, types.NamespacedName{Name: netRef.NetworkRef.Name, Namespace: vm.Namespace}, network); err != nil {
			return nil, fmt.Errorf("failed to get vmnetworkattachment %s: %w", netRef.NetworkRef.Name, err)
		}
		networks = append(networks, network)
	}
	return networks, nil
}

// powerOnNetworkGate resolves the network gate of a power-on or reboot of
// vm and, when it is authorised, persists its record: the authorisation to
// send (nil in legacy mode) and, when the VM must be held, the result.
func (r *VirtualMachineReconciler) powerOnNetworkGate(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine,
	providerCR *infravirtrigaudiov1beta1.Provider, hostID string) (*providerv1.NetworkAuthorization, *ctrl.Result, error) {
	if providerType(providerCR) != infravirtrigaudiov1beta1.ProviderTypeCloudHypervisor {
		return nil, nil, nil
	}
	networks, err := r.vmNetworkAttachments(ctx, vm)
	if err != nil {
		return nil, nil, err
	}
	g, err := r.resolveNetworkGate(ctx, vm, providerCR, networks)
	if err != nil {
		return nil, nil, err
	}
	if !g.authorized() {
		res := r.holdNetworkUnauthorized(ctx, vm, g, true)
		return nil, &res, nil
	}
	applyNetworkCondition(vm, g)
	auth := networkAuthorizationFor(g)
	if auth != nil && !r.HostAnswers.hostTakesNetworkAuthorization(providerCR, hostID) {
		res := r.holdNetworkHost(ctx, vm, true)
		return nil, &res, nil
	}
	if err := r.persistNetworkRecord(ctx, vm, g); err != nil {
		return nil, nil, err
	}
	return auth, nil, nil
}

// vmsForHostPoolChange maps a HostPool spec change to the VMs of its
// Provider (any namespace, through placementProviderIndex), so a catalogue
// change (an entry removed, re-added or regranted) is reflected at once on
// their NetworkAuthorized condition.
func (r *VirtualMachineReconciler) vmsForHostPoolChange(ctx context.Context, obj client.Object) []reconcile.Request {
	pool, ok := obj.(*infravirtrigaudiov1beta1.HostPool)
	if !ok {
		return nil
	}
	vms, err := listProviderVMs(ctx, r.Client, types.NamespacedName{Namespace: pool.Namespace, Name: pool.Spec.ProviderRef.Name})
	if err != nil {
		log.FromContext(ctx).Error(err, "List the VirtualMachines of a HostPool's Provider")
		return nil
	}
	out := make([]reconcile.Request, 0, len(vms))
	for i := range vms {
		out = append(out, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: vms[i].Namespace, Name: vms[i].Name}})
	}
	return out
}

// withNetworkCatalogWatches re-drives a Provider's VMs when its HostPool's
// spec changes (generation): the catalogue entries and their grants.
func (r *VirtualMachineReconciler) withNetworkCatalogWatches(b *builder.Builder) *builder.Builder {
	return b.Watches(&infravirtrigaudiov1beta1.HostPool{}, handler.EnqueueRequestsFromMapFunc(r.vmsForHostPoolChange),
		builder.WithPredicates(predicate.GenerationChangedPredicate{}))
}
