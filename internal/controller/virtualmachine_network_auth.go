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
	"maps"
	"slices"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	"github.com/projectbeskar/virtrigaud/internal/k8s"
	"github.com/projectbeskar/virtrigaud/internal/netcatalog"
	"github.com/projectbeskar/virtrigaud/internal/obs/metrics"
	"github.com/projectbeskar/virtrigaud/internal/operation"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
	"github.com/projectbeskar/virtrigaud/internal/scheduler"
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
	// hostReportPending is true when the only refusal is that the VM's
	// host has no current verified report of what it can carry: this
	// manager holds no verified host answer of it younger than
	// hostAnswerTTL (none yet, for example after the manager restarted, or
	// a stale one), or its Host's AgentAnswerVerified is not True (for
	// example after its agent restarted). The host may carry the
	// authorisation once it reports again, so an operation in flight waits
	// for that report (waitForHostNetworkReport) instead of being held as
	// for a definite refusal. Nothing is sent meanwhile.
	hostReportPending bool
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
		Grant:    netcatalog.Grant{PoolNamespace: providerCR.Namespace, Namespace: vm.Namespace},
		Placed:   vmPlaced(vm),
		Recorded: vm.Status.Networks,
		// A tenant MAC or a configured address is claimed before anything
		// carrying it is sent; without the claim store it is refused.
		ClaimsAvailable: r.claimsAvailable(),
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
	if vm.Status.ID == "" && len(d.Record) > 0 {
		// No hypervisor VM (not created yet, or a re-create of one that
		// vanished): nothing observed of the old NICs is carried into the
		// record as if it were current.
		d.Record = expiredNetworks(d.Record, true)
	}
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
	// A copy: SetCondition updates the condition in place.
	var prev *metav1.Condition
	if c := meta.FindStatusCondition(vm.Status.Conditions, k8s.ConditionNetworkAuthorized); c != nil {
		prev = c.DeepCopy()
	}
	k8s.SetCondition(&vm.Status.Conditions, k8s.ConditionNetworkAuthorized, status, g.decision.Reason, g.decision.Message, vm.Generation)
	return prev == nil || prev.Status != status || prev.Reason != g.decision.Reason || prev.Message != g.decision.Message
}

// noteNetworkCondition applies g to vm's NetworkAuthorized condition and
// records a Warning event when that turns it into another refusal: one event
// per transition, never one per reconcile.
func (r *VirtualMachineReconciler) noteNetworkCondition(vm *infravirtrigaudiov1beta1.VirtualMachine, g networkGate) {
	if applyNetworkCondition(vm, g) && g.applies && g.decision.Reason != "" && !g.decision.Authorized() {
		r.recordEvent(vm, corev1.EventTypeWarning, g.decision.Reason, g.decision.Message)
	}
}

// networkConditionReason is vm's NetworkAuthorized reason ("" when it has
// none) in conditions.
func networkConditionReason(conditions []metav1.Condition) string {
	if c := meta.FindStatusCondition(conditions, k8s.ConditionNetworkAuthorized); c != nil {
		return c.Reason
	}
	return ""
}

// networkGateHost is the host whose network enforcement a reconcile of vm
// decides with its catalogue resolution (decideNetworkGate), or "" for none.
// The host is decided on only while the VM's persisted NetworkAuthorized
// reason (persistedReason) is HostCannotEnforce, so that hold is kept and
// lifted by the same decision on every reconcile; the decision that first
// sets it is made where a Create, power-on or reboot would be sent
// (createVMOn, powerOnNetworkGate, the redelivery gate), never for a VM that
// is only observed. A VM never flips between Authorized and HostCannotEnforce
// within one reconcile.
func networkGateHost(vm *infravirtrigaudiov1beta1.VirtualMachine, persistedReason string) string {
	if persistedReason != k8s.ReasonNetworkHostCannotEnforce {
		return ""
	}
	if h := boundHost(vm); h != "" {
		return h
	}
	return pendingHost(vm)
}

// decideNetworkGate resolves vm's network gate (resolveNetworkGate) and,
// when it authorises catalogue entries and hostID is set, whether that host
// can carry the authorisation (networkHostRefusal): HostCannotEnforce when it
// cannot. It is the one decision applied to the condition.
func (r *VirtualMachineReconciler) decideNetworkGate(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine,
	providerCR *infravirtrigaudiov1beta1.Provider, networks []*infravirtrigaudiov1beta1.VMNetworkAttachment,
	hostID string) (networkGate, error) {
	g, err := r.resolveNetworkGate(ctx, vm, providerCR, networks)
	if err != nil || hostID == "" || !g.authorized() {
		return g, err
	}
	auth := networkAuthorizationFor(g)
	if auth == nil {
		return g, nil
	}
	why, pending, err := r.networkHostRefusal(ctx, vm, providerCR, hostID, auth)
	if err != nil {
		return networkGate{}, err
	}
	if why != "" {
		g := hostCannotEnforce(why)
		g.hostReportPending = pending
		return g, nil
	}
	return g, nil
}

// hostCannotEnforce is the gate of a VM whose host cannot carry its
// authorisation, for why.
func hostCannotEnforce(why string) networkGate {
	return networkGate{applies: true, decision: netcatalog.Decision{Catalogue: true,
		Reason: k8s.ReasonNetworkHostCannotEnforce, Message: why}}
}

// networkHostRefusal reports why host hostID cannot carry auth for vm ("":
// it can): its agent has not shown it takes network authorisations (agent
// API 8 or later in its last verified answer); or its Host is not one whose
// verified report carries every entry label auth needs (the scheduler's
// rules, scheduler.ReportedLabelsRejection: same HostPool, not being
// deleted, AgentAnswerVerified True); or its agent refused this very
// authorisation for vm recently (hostNetworkRefusals). Messages name only
// the VM's host and its own entries. pending is true when the refusal comes
// only from a host report that is not available now (no current verified
// host answer, or a Host whose AgentAnswerVerified is not True): the host
// has not shown what it can carry, which is not a refusal of the VM's
// authorisation. A verified answer of an older agent, a Host that is gone,
// being deleted or in another pool, a verified report without the VM's
// entries and an agent's refusal are definite (pending false).
func (r *VirtualMachineReconciler) networkHostRefusal(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine,
	providerCR *infravirtrigaudiov1beta1.Provider, hostID string, auth *providerv1.NetworkAuthorization) (string, bool, error) {
	if takes, known := r.HostAnswers.hostTakesNetworkAuthorization(providerCR, hostID); !takes {
		return msgNetworkHostCannotEnforce, !known, nil
	}
	pool, err := r.providerHostPool(ctx, providerCR)
	if err != nil {
		return "", false, err
	}
	poolName := ""
	if pool != nil {
		poolName = pool.Name
	}
	host := &infravirtrigaudiov1beta1.Host{}
	switch err := r.Get(ctx, types.NamespacedName{Namespace: providerCR.Namespace, Name: hostID}, host); {
	case apierrors.IsNotFound(err):
		host = nil
	case err != nil:
		return "", false, fmt.Errorf("get Host %s/%s: %w", providerCR.Namespace, hostID, err)
	}
	if why := scheduler.ReportedLabelsRejection(host, poolName, requiredEntryLabels(auth)); why != "" {
		// A refusal remembered for this VM there is lifted once the host
		// reports the entries again (never before).
		r.networkRefusals.lapse(providerCR, hostID, vm)
		return fmt.Sprintf(msgNetworkHostNotReporting, hostID, why), hostReportUnverified(host, poolName), nil
	}
	var labels map[string]string
	if host != nil {
		labels = host.Status.ReportedLabels
	}
	why, until, ok, woke := r.networkRefusals.refused(providerCR, hostID, vm, auth, labels, r.now())
	if ok {
		return fmt.Sprintf(msgNetworkAgentRefused, hostID, why, until.UTC().Format(time.RFC3339)), false, nil
	}
	if woke {
		log.FromContext(ctx).Info("The host's verified network report changed since its agent refused the VM's network "+
			"authorisation, and covers the VM's entries; the authorisation is sent to it again", "host", hostID)
	}
	return "", false, nil
}

// hostReportUnverified reports whether host, a Host of the HostPool pool
// that is not being deleted, is refused by scheduler.ReportedLabelsRejection
// only because its labels do not come from a currently verified signed
// answer (AgentAnswerVerified not True): what it can carry is not known now,
// as opposed to a Host that is gone, being deleted, in another pool, or whose
// verified report lacks an entry.
func hostReportUnverified(host *infravirtrigaudiov1beta1.Host, pool string) bool {
	return host != nil && host.DeletionTimestamp.IsZero() && pool != "" && host.Spec.PoolRef.Name == pool &&
		!meta.IsStatusConditionTrue(host.Status.Conditions, scheduler.ConditionAgentAnswerVerified)
}

// msgNetworkHostNotReporting is the HostCannotEnforce message of a host
// whose verified report does not show it can realise the VM's entries.
const msgNetworkHostNotReporting = "host %s has not shown in a verified report that it can realise the VM's network catalogue " +
	"entries (%s); nothing is sent until it does"

// msgNetworkAgentRefused is the HostCannotEnforce message of a host whose
// agent refused the VM's network authorisation (host, the agent's reason,
// the latest time it is held until).
const msgNetworkAgentRefused = "the agent of host %s refused the VM's network authorisation (%s); nothing is sent to it until " +
	"the host's verified network report changes and still covers the VM's entries, or the VM's authorisation changes, " +
	"or at the latest until %s"

// holdNetworkUnauthorized holds vm, whose realisation g refuses: nothing is
// sent. The refusal is on NetworkAuthorized and, for a VM not created yet,
// on Provisioning (Ready for a power-on of a VM that is not running); a
// Warning event marks the transition. A running VM is not touched.
func (r *VirtualMachineReconciler) holdNetworkUnauthorized(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine,
	g networkGate, powerOn bool) ctrl.Result {
	r.noteNetworkCondition(vm, g)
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
		// A Ready message that promises the next attempt after a backoff
		// is not true while the VM is held here: Ready says the hold.
		if c := meta.FindStatusCondition(vm.Status.Conditions, k8s.ConditionReady); c != nil &&
			(c.Reason == k8s.ReasonOperationRetryBackoff || c.Reason == k8s.ReasonOperationHostAtCapacity) {
			k8s.SetReadyCondition(&vm.Status.Conditions, metav1.ConditionFalse, g.decision.Reason, msg, vm.Generation)
		}
	}
	r.updateStatus(ctx, vm)
	// A host that cannot enforce, or a claim another VM may release (or a
	// claim store that may recover), is re-checked sooner than a refusal
	// only an administrator's change lifts (those changes re-drive the VM
	// through the watches anyway).
	if g.decision.Reason == k8s.ReasonNetworkHostCannotEnforce || claimHoldReason(g.decision.Reason) {
		return ctrl.Result{RequeueAfter: networkHostRetryInterval}
	}
	return ctrl.Result{RequeueAfter: networkRefusalRetryInterval}
}

// holdNetworkHost holds vm because its host cannot carry its network
// authorisation (why): nothing is sent.
func (r *VirtualMachineReconciler) holdNetworkHost(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine,
	powerOn bool, why string) ctrl.Result {
	return r.holdNetworkUnauthorized(ctx, vm, hostCannotEnforce(why), powerOn)
}

// hostTakesNetworkAuthorization reports whether the last verified host
// answer of host came from an agent that takes network authorisations
// (takes), and whether this manager holds a current verified host answer of
// it at all (known: one younger than hostAnswerTTL). takes false with known
// false means the agent's version is not known now (no verified answer
// since this manager started or since the last one expired), not that the
// agent cannot take them.
func (h *HostAnswers) hostTakesNetworkAuthorization(provider *infravirtrigaudiov1beta1.Provider, hostID string) (takes, known bool) {
	if h == nil || provider == nil {
		return false, false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.hosts[hostAnswerKey(provider, hostID)]
	if s == nil {
		return false, false
	}
	known = !s.hostAnswerAt.IsZero() && h.now().Sub(s.hostAnswerAt) <= hostAnswerTTL
	return s.hostAPIVersion >= hostidentity.NetworkAgentAPIVersion, known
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
// legacy mode. In catalogue mode a VM with no NICs gets a present version 1
// authorisation that names none: the signed statement that the Create has no
// NICs, which the agent accepts only against an empty networks list. Nil
// states nothing. The MAC is left empty: the agent derives it from the VM.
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
// catalogue entry, and, for more than one NIC, the label of an agent that
// realises several NICs (netcatalog.RequiredNICLabels).
func requiredEntryLabels(auth *providerv1.NetworkAuthorization) []string {
	out := slices.Clone(netcatalog.RequiredNICLabels(len(auth.GetNics())))
	if mutationOff(guardMultiNICAgentLabel) {
		out = nil
	}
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

// powerOnNetworkGate decides the network gate of a power-on or reboot of
// vm on host hostID (decideNetworkGate: the catalogue, and whether the host
// can carry the authorisation) and, when it is authorised, persists its
// record: the authorisation to send (nil in legacy mode) and, when the VM
// must be held, the result.
func (r *VirtualMachineReconciler) powerOnNetworkGate(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine,
	providerCR *infravirtrigaudiov1beta1.Provider, hostID string) (*providerv1.NetworkAuthorization, *ctrl.Result, error) {
	if providerType(providerCR) != infravirtrigaudiov1beta1.ProviderTypeCloudHypervisor {
		return nil, nil, nil
	}
	networks, err := r.vmNetworkAttachments(ctx, vm)
	if err != nil {
		return nil, nil, err
	}
	g, err := r.decideNetworkGate(ctx, vm, providerCR, networks, hostID)
	if err != nil {
		return nil, nil, err
	}
	if !g.authorized() {
		res := r.holdNetworkUnauthorized(ctx, vm, g, true)
		return nil, &res, nil
	}
	if !r.needsClaims(g) {
		r.noteNetworkCondition(vm, g)
	}
	if err := r.persistNetworkRecord(ctx, vm, g); err != nil {
		return nil, nil, err
	}
	// The NICs keep the MAC they were created with: no alternate is tried.
	auth, res, held, err := r.claimForSend(ctx, vm, providerCR, g, hostID, false, true)
	if err != nil {
		return nil, nil, err
	}
	if held {
		return nil, &res, nil
	}
	return auth, nil, nil
}

// redeliveryNetworkGate applies the network gate to the redelivery of the
// in-flight attempt a (its stored request prepared), which its host signed
// it holds no record of: the stored bytes were authorised when the attempt
// was made, and a grant revoked, an entry removed or re-added, or a host that
// can no longer carry the authorisation since must not be realised by
// delivering them again. For a Create, PowerOn or Reboot of a VM of a
// cloudhypervisor Provider, the gate is decided again (decideNetworkGate,
// on a's host) and the stored request's network_authorization must equal the
// one the gate authorises now (proto.Equal; nil for both in legacy mode).
// done is false when the redelivery may go ahead. Otherwise nothing is sent:
//   - a PowerOn is superseded (never delivered again): the power-on the spec
//     still asks for is a new attempt, gated as any new one;
//   - a Reboot is closed Cancelled (the VM exists and keeps running; the
//     reboot request is recorded as refused);
//   - a Create is held with the gate's reason (EntryChanged when only the
//     stored authorisation differs): a bare NO_RECORD never closes a Create
//     (a delivery may be in transit); it closes on the host's signed
//     retirement, and a Delete or force-delete of the VM ends it as for any
//     held Create.
//
// A refusal that comes only from a host report not available now (no
// current verified report of the host, g.hostReportPending) is none of
// these: nothing is sent, and the attempt waits for the report
// (waitForHostNetworkReport), a hold a Delete supersedes (a PowerOn or
// Reboot) and force-delete releases at its bound (forceHeld). A PowerOn the spec no longer asks for
// is superseded instead (supersedeForPowerChange), as it would be after the
// gate, but only when sent is false: sent is true when this reconcile
// already delivered the attempt, and driveSigned then decides the gate
// before the host ledger is asked whether it retires the operation
// (retireUnknown), which precedes the supersede it makes itself.
func (r *VirtualMachineReconciler) redeliveryNetworkGate(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine,
	ia identityAttempt, a *infravirtrigaudiov1beta1.OperationAttempt,
	prepared contracts.PreparedOperation, sent bool) (step attemptStep, res ctrl.Result, done bool, err error) {
	g, reason, why, refused, err := r.storedNetworkRefusal(ctx, vm, ia, a, prepared)
	if err != nil || !refused {
		return stepWaiting, ctrl.Result{}, err != nil, err
	}
	if g.hostReportPending {
		// Only where driveSigned would supersede it too: not for an attempt
		// this reconcile delivered (sent), whose NO_RECORD the ledger's
		// retirement has not been asked about.
		if !sent && powerIntentWithdrawn(vm, ia.networkRefusal, a) {
			res, err := r.supersedeForPowerChange(ctx, vm, ia.providerCR, a)
			return stepWaiting, res, true, err
		}
		step, res := r.waitForHostNetworkReport(ctx, vm, a, g)
		return step, res, true, nil
	}
	log.FromContext(ctx).Info("Not delivering the attempt again: its network authorisation does not hold now",
		append(r.opLogFields(ia.providerCR, a.OpID), "kind", a.Kind, "attempt", a.Attempt, "reason", reason)...)
	msg := fmt.Sprintf(msgNetworkRedeliveryRefused, a.Kind, a.Attempt, why)
	switch a.Kind {
	case infravirtrigaudiov1beta1.OperationAttemptKindPowerOn:
		res, err := r.supersedeAttempt(ctx, vm, ia.providerCR, a, "its network authorisation", msg+"; it is superseded and never delivered "+
			"again, and a later power-on is a new attempt, authorised again")
		return stepWaiting, res, true, err
	case infravirtrigaudiov1beta1.OperationAttemptKindReboot:
		r.recordEvent(vm, corev1.EventTypeWarning, reason, msg)
		step, res, err := r.closeAttempt(ctx, vm, ia, a, infravirtrigaudiov1beta1.OperationAttemptOutcomeCancelled,
			networkAuthorizationNotResent, "")
		return step, res, true, err
	}
	// A held Create: its status write (holdOperation) carries the gate's
	// NetworkAuthorized condition too. A superseded PowerOn or a cancelled
	// Reboot writes only its marker: the next reconcile's gate sets the
	// condition (and its one event).
	if !g.authorized() {
		r.noteNetworkCondition(vm, g)
	}
	if c := meta.FindStatusCondition(vm.Status.Conditions, k8s.ConditionReady); c == nil || c.Reason != reason || c.Message != msg {
		r.recordEvent(vm, corev1.EventTypeWarning, reason, msg)
	}
	if reason != k8s.ReasonNetworkClaimStoreUnavailable {
		// Nothing of the Create is at the host by its own signed word, and
		// the manager does not deliver it again.
		forceHoldOf(ctx).setDefinite()
	}
	return stepHeld, r.holdOperation(ctx, vm, reason, msg, operationHoldRecheckInterval), true, nil
}

// storedNetworkRefusal decides again the network gate of the in-flight
// attempt a of vm (a Create, PowerOn or Reboot of a cloudhypervisor
// Provider, its stored request prepared) on a's host (decideNetworkGate),
// and whether the stored request's network_authorization is the one the gate
// gives now (proto.Equal; nil for both in legacy mode). refused is true when
// it is not: reason and why say why (the gate's refusal, or EntryChanged
// when only the stored authorisation differs). Any other attempt is never
// refused.
func (r *VirtualMachineReconciler) storedNetworkRefusal(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine,
	ia identityAttempt, a *infravirtrigaudiov1beta1.OperationAttempt,
	prepared contracts.PreparedOperation) (g networkGate, reason, why string, refused bool, err error) {
	if providerType(ia.providerCR) != infravirtrigaudiov1beta1.ProviderTypeCloudHypervisor || len(prepared.RequestBytes) == 0 {
		// An empty request is never sent (sendAttempt holds it).
		return networkGate{}, "", "", false, nil
	}
	switch a.Kind {
	case infravirtrigaudiov1beta1.OperationAttemptKindCreate, infravirtrigaudiov1beta1.OperationAttemptKindPowerOn,
		infravirtrigaudiov1beta1.OperationAttemptKindReboot:
	default:
		return networkGate{}, "", "", false, nil
	}
	networks, err := r.vmNetworkAttachments(ctx, vm)
	if err != nil {
		return networkGate{}, "", "", false, err
	}
	g, err = r.decideNetworkGate(ctx, vm, ia.providerCR, networks, a.HostID)
	if err != nil {
		return networkGate{}, "", "", false, err
	}
	if !g.authorized() {
		return g, g.decision.Reason, g.decision.Message, true, nil
	}
	// With address claims, the stored request is delivered again or
	// adopted only while the VM still holds them InUse for the attempt's
	// binding, and it must carry exactly those.
	want, refusal := r.heldNetworkAuthorization(ctx, vm, g, a.HostID, a.BindingID)
	if refusal != nil {
		return *refusal, refusal.decision.Reason, refusal.decision.Message, true, nil
	}
	stored, derr := storedNetworkAuthorization(prepared)
	if derr == nil && proto.Equal(stored, want) {
		return g, "", "", false, nil
	}
	return g, k8s.ReasonNetworkEntryChanged, msgNetworkStoredAuthorizationDiffers, true, nil
}

// adoptionNetworkGate applies the network gate to the adoption of the
// in-flight attempt a (its stored request prepared): an operation its host
// holds, accepted under an earlier manager term, which a delivery under this
// term's epoch would adopt, and which then resumes (under fencing a step runs
// only once adopted). For a Create, PowerOn or Reboot whose stored
// authorisation the gate no longer gives (storedNetworkRefusal), it is not
// adopted and not closed: its outcome is unknown (it may have run part of
// its steps), so it is held as OperationOutcomeUnknown with the gate's reason
// in the message, never delivered again; a Delete supersedes it where the
// rules for a held attempt allow (a PowerOn or Reboot), and force-delete
// releases the VM. done is false when the adoption may go ahead.
//
// A refusal that comes only from a host report not available now (no
// current verified report of the host, g.hostReportPending: for example
// after the host's agent restarted, before the host reports its network
// capability again) is not a refusal of the stored authorisation: the
// attempt is neither adopted nor delivered, and waits for the report
// (waitForHostNetworkReport), a hold a Delete supersedes (a PowerOn or
// Reboot) and force-delete releases at its bound (forceHeld).
func (r *VirtualMachineReconciler) adoptionNetworkGate(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine,
	ia identityAttempt, a *infravirtrigaudiov1beta1.OperationAttempt,
	prepared contracts.PreparedOperation) (step attemptStep, res ctrl.Result, done bool, err error) {
	g, reason, why, refused, err := r.storedNetworkRefusal(ctx, vm, ia, a, prepared)
	if err != nil || !refused {
		return stepWaiting, ctrl.Result{}, err != nil, err
	}
	if g.hostReportPending {
		step, res := r.waitForHostNetworkReport(ctx, vm, a, g)
		return step, res, true, nil
	}
	log.FromContext(ctx).Info("Not adopting the attempt: its network authorisation does not hold now",
		"kind", a.Kind, "attempt", a.Attempt, "reason", reason)
	if !g.authorized() {
		r.noteNetworkCondition(vm, g)
	}
	msg := fmt.Sprintf(msgNetworkAdoptionRefused, a.Kind, a.Attempt, reason, why, operationHoldRecovery)
	if c := meta.FindStatusCondition(vm.Status.Conditions, k8s.ConditionReady); c == nil || c.Reason != k8s.ReasonOperationOutcomeUnknown ||
		c.Message != msg {
		r.recordEvent(vm, corev1.EventTypeWarning, reason, msg)
	}
	if reason == k8s.ReasonNetworkClaimStoreUnavailable {
		// The claims could not be read: the next read may authorise it.
		forceHoldOf(ctx).setTransient()
	} else {
		forceHoldOf(ctx).setDefinite()
	}
	return stepHeld, r.holdOperation(ctx, vm, k8s.ReasonOperationOutcomeUnknown, msg, operationHoldRecheckInterval), true, nil
}

// msgNetworkAdoptionRefused is the Ready message of an attempt not adopted
// by adoptionNetworkGate (kind, attempt, network reason, why, recovery). The
// gate guards both the adoption of an operation held from an earlier
// manager term and the redelivery of one its host waits for the request of
// (after an agent restart), so the message names neither.
const msgNetworkAdoptionRefused = "%s attempt %d is held on its host and is not adopted or delivered again: " +
	"the VM's networks are not authorised as they were when it was made (%s: %s); %s"

// hostReportWaitBound is how long an in-flight attempt may wait for its
// host's network report (waitForHostNetworkReport) before the wait is held
// as OperationOutcomeUnknown, so a cause that lasts (a host whose answers
// keep failing verification, an agent that never answers again) shows as a
// failed VM. It is sentAttemptDeadline, the bound after which a power
// operation reported running is treated as unknown: thirty host answer
// lifetimes (hostAnswerTTL), far longer than a host takes to answer again
// after its agent or the manager restarted. It is measured from when the
// wait began (the NetworkAuthorized condition's last transition to
// HostCannotEnforce), never from the attempt's Sent time: an operation sent
// long ago that its host waits for after a restart would otherwise be held
// at once.
const hostReportWaitBound = sentAttemptDeadline

// waitForHostNetworkReport holds the in-flight attempt a of vm while its host
// reports again what it can carry (g.hostReportPending): nothing is
// delivered, the attempt is neither adopted nor closed, and the stored
// authorisation is decided again on every reconcile (every
// networkHostRetryInterval, and at once when the Host's verified network
// report changes, vmsForHostNetworkChange). The gate's decision goes on
// NetworkAuthorized (HostCannotEnforce); Ready is
// False/WaitingForHostReport, a hold that never makes the VM Failed, that a
// Delete supersedes (a PowerOn or Reboot, supersedableHoldReasons) and that
// force-delete releases at its bound (forceHeld). After hostReportWaitBound the hold is
// OperationOutcomeUnknown instead (the VM is Failed), still decided again
// on every reconcile, so a host that reports again ends it.
func (r *VirtualMachineReconciler) waitForHostNetworkReport(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine,
	a *infravirtrigaudiov1beta1.OperationAttempt, g networkGate) (attemptStep, ctrl.Result) {
	// The wait began when NetworkAuthorized turned HostCannotEnforce (now,
	// when it is not that yet). A transition time in the future (a status
	// write can set it) never restarts the wait: it counts as past the
	// bound, as a Sent time in the future does for redeliverAwaiting.
	now := r.now()
	since := now
	if c := meta.FindStatusCondition(vm.Status.Conditions, k8s.ConditionNetworkAuthorized); c != nil &&
		c.Status == metav1.ConditionFalse && c.Reason == k8s.ReasonNetworkHostCannotEnforce {
		since = c.LastTransitionTime.Time
	}
	r.noteNetworkCondition(vm, g)
	if since.After(now) || now.Sub(since) > hostReportWaitBound {
		msg := fmt.Sprintf(msgNetworkHostReportWaitSpent, a.Kind, a.Attempt, a.HostID, hostReportWaitBound,
			g.decision.Message, operationHoldRecovery)
		if c := meta.FindStatusCondition(vm.Status.Conditions, k8s.ConditionReady); c == nil ||
			c.Reason != k8s.ReasonOperationOutcomeUnknown || c.Message != msg {
			r.recordEvent(vm, corev1.EventTypeWarning, k8s.ReasonOperationOutcomeUnknown, msg)
		}
		return stepHeld, r.holdOperation(ctx, vm, k8s.ReasonOperationOutcomeUnknown, msg, operationHoldRecheckInterval)
	}
	log.FromContext(ctx).Info("Not delivering the attempt yet: its host has no current verified network report",
		"kind", a.Kind, "attempt", a.Attempt, "host", a.HostID)
	msg := fmt.Sprintf(msgNetworkHostReportPending, a.Kind, a.Attempt, a.HostID, g.decision.Message) +
		forceHoldOf(ctx).note(ctx, vm, k8s.ReasonWaitingForHostReport)
	k8s.SetReadyCondition(&vm.Status.Conditions, metav1.ConditionFalse, k8s.ReasonWaitingForHostReport, msg, vm.Generation)
	r.updateStatus(ctx, vm)
	return stepHeld, ctrl.Result{RequeueAfter: networkHostRetryInterval}
}

// msgNetworkHostReportPending is the Ready message of an attempt held by
// waitForHostNetworkReport (kind, attempt, host, the gate's message).
const msgNetworkHostReportPending = "%s attempt %d is in flight and waits for its host %s to report its network " +
	"capability again in a verified answer (%s); it is not adopted or delivered again until the report shows the host can " +
	"carry the VM's network authorisation"

// msgNetworkHostReportWaitSpent is the Ready message of an attempt whose wait
// for its host's network report passed hostReportWaitBound (kind, attempt,
// host, the bound, the gate's message, recovery).
const msgNetworkHostReportWaitSpent = "%s attempt %d has waited for its host %s to report its network capability again " +
	"for more than %s (%s); its outcome is treated as unknown and it is not adopted or delivered again until the report " +
	"shows the host can carry the VM's network authorisation; %s"

// msgNetworkRedeliveryRefused is the message of an attempt not delivered
// again by redeliveryNetworkGate (kind, attempt, why).
const msgNetworkRedeliveryRefused = "%s attempt %d is not delivered again: its host signed it holds no record of it, and the " +
	"VM's networks are not authorised as they were when it was made (%s)"

// msgNetworkStoredAuthorizationDiffers is why when the gate authorises the
// VM, but not with the authorisation the stored request carries.
const msgNetworkStoredAuthorizationDiffers = "the network authorisation stored with the attempt is not the one the VM's NICs " +
	"resolve to now"

// networkAuthorizationNotResent is the outcome reason of a Reboot closed by
// redeliveryNetworkGate.
const networkAuthorizationNotResent = "not sent again: the VM's network authorisation does not hold now"

// storedNetworkAuthorization decodes the network_authorization of a stored
// Create or power request (nil when it carries none).
func storedNetworkAuthorization(p contracts.PreparedOperation) (*providerv1.NetworkAuthorization, error) {
	wire, ok := wireKinds[p.Kind]
	if !ok {
		return nil, fmt.Errorf("kind %s has no wire kind", p.Kind)
	}
	m, err := operation.DecodeRequest(wire, p.RequestBytes)
	if err != nil {
		return nil, fmt.Errorf("decode the stored %s request: %w", p.Kind, err)
	}
	switch req := m.(type) {
	case *providerv1.CreateRequest:
		return req.GetNetworkAuthorization(), nil
	case *providerv1.PowerRequest:
		return req.GetNetworkAuthorization(), nil
	}
	return nil, fmt.Errorf("the stored %s request carries no network authorisation field", p.Kind)
}

// networkAgentRefusalHold is how long a network authorisation a host's
// agent refused is not delivered to it again unchanged.
const networkAgentRefusalHold = 10 * time.Minute

// hostNetworkRefusals remembers, per Provider, host and VM, the network
// authorisation the host's agent refused before admission (an unsigned
// GRANT_MISMATCH with cause contracts.GrantMismatchCauseNetwork): the same
// authorisation is then HostCannotEnforce on that host
// (networkHostRefusal) until it changes, networkAgentRefusalHold passes,
// or the host's verified network report changes since the refusal while
// covering the VM's entries (the host may enforce now: a report that
// stopped covering them and covers them again, or other reported labels),
// instead of being delivered again on every reconcile. It is lifted only
// by a report that covers the entries: networkHostRefusal checks that
// first, so nothing is sent before the host reports them. It is only ever a
// reason not to send (a forged refusal can only delay), never evidence of
// what ran. In memory: a manager that restarts delivers it once more. The
// zero value is ready.
type hostNetworkRefusals struct {
	mu sync.Mutex
	m  map[string]hostNetworkRefusal
}

// hostNetworkRefusal is one remembered refusal.
type hostNetworkRefusal struct {
	auth  *providerv1.NetworkAuthorization
	why   string
	until time.Time
	// labels are the host's reported labels when the refusal was
	// remembered; labelsKnown is false when they could not be read (then
	// only a lapse lifts the refusal early).
	labels      map[string]string
	labelsKnown bool
	// lapsed: since the refusal, the host's verified report was seen not
	// covering the authorisation's entries.
	lapsed bool
}

func hostNetworkRefusalKey(provider *infravirtrigaudiov1beta1.Provider, hostID string, vm *infravirtrigaudiov1beta1.VirtualMachine) string {
	return string(provider.UID) + "/" + hostID + "/" + string(vm.UID)
}

// remember records that host hostID's agent refused auth for vm (why: its
// message, shortened), the host then reporting labels (labelsKnown false:
// not read).
func (n *hostNetworkRefusals) remember(provider *infravirtrigaudiov1beta1.Provider, hostID string,
	vm *infravirtrigaudiov1beta1.VirtualMachine, auth *providerv1.NetworkAuthorization, why string,
	labels map[string]string, labelsKnown bool, now time.Time) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.m == nil {
		n.m = map[string]hostNetworkRefusal{}
	}
	for k, v := range n.m {
		if !now.Before(v.until) {
			delete(n.m, k)
		}
	}
	n.m[hostNetworkRefusalKey(provider, hostID, vm)] = hostNetworkRefusal{auth: withoutClaims(auth),
		why: truncateForLog(why, 200), until: now.Add(networkAgentRefusalHold), labels: maps.Clone(labels),
		labelsKnown: labelsKnown}
}

// lapse records that host hostID's verified report does not cover vm's
// entries now: a refusal remembered for vm there is lifted once it does
// again (refused).
func (n *hostNetworkRefusals) lapse(provider *infravirtrigaudiov1beta1.Provider, hostID string,
	vm *infravirtrigaudiov1beta1.VirtualMachine) {
	n.mu.Lock()
	defer n.mu.Unlock()
	k := hostNetworkRefusalKey(provider, hostID, vm)
	if v, ok := n.m[k]; ok {
		v.lapsed = true
		n.m[k] = v
	}
}

// refused reports whether host hostID's agent refused auth for vm within
// networkAgentRefusalHold, with its message and the end of the hold. The
// caller has checked that the host's verified report (labels) covers the
// entries auth needs: a refusal is lifted (woke) when that report changed
// since the refusal, or stopped covering them in between (lapse).
func (n *hostNetworkRefusals) refused(provider *infravirtrigaudiov1beta1.Provider, hostID string,
	vm *infravirtrigaudiov1beta1.VirtualMachine, auth *providerv1.NetworkAuthorization, labels map[string]string,
	now time.Time) (why string, until time.Time, ok, woke bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	k := hostNetworkRefusalKey(provider, hostID, vm)
	v, found := n.m[k]
	if !found || !now.Before(v.until) || !proto.Equal(v.auth, withoutClaims(auth)) {
		return "", time.Time{}, false, false
	}
	if v.lapsed || (v.labelsKnown && !maps.Equal(v.labels, labels)) {
		delete(n.m, k)
		return "", time.Time{}, false, true
	}
	return v.why, v.until, true, false
}

// noteAgentNetworkRefusal remembers the network authorisation of the
// attempt a (its stored request prepared) when err, the answer to its
// delivery, is its host agent's network refusal: the next redelivery gate
// then holds it (HostCannotEnforce) instead of delivering it again.
func (r *VirtualMachineReconciler) noteAgentNetworkRefusal(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine,
	ia identityAttempt, a *infravirtrigaudiov1beta1.OperationAttempt, prepared contracts.PreparedOperation, err error) {
	why, ok := contracts.NetworkAuthorizationRefusal(err)
	if !ok {
		return
	}
	auth, derr := storedNetworkAuthorization(prepared)
	if derr != nil || auth == nil {
		return
	}
	log.FromContext(ctx).Info("The host's agent refused the VM's network authorisation; it is not delivered again unchanged",
		"kind", a.Kind, "attempt", a.Attempt, "host", a.HostID)
	// The host's report now: a later report that differs (the host may
	// enforce now) lifts the refusal early.
	host := &infravirtrigaudiov1beta1.Host{}
	labelsKnown := r.Get(ctx, types.NamespacedName{Namespace: ia.providerCR.Namespace, Name: a.HostID}, host) == nil
	r.networkRefusals.remember(ia.providerCR, a.HostID, vm, auth, why, host.Status.ReportedLabels, labelsKnown, r.now())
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

// vmsForHostNetworkChange maps a change of a Host's verified network report
// to the VMs of its Provider held HostCannotEnforce on it (bound or pending
// there), so a host that reports their entries again releases them at once.
func (r *VirtualMachineReconciler) vmsForHostNetworkChange(ctx context.Context, obj client.Object) []reconcile.Request {
	h, ok := obj.(*infravirtrigaudiov1beta1.Host)
	if !ok {
		return nil
	}
	vms, err := listProviderVMs(ctx, r.Client, types.NamespacedName{Namespace: h.Namespace, Name: h.Spec.ProviderRef.Name})
	if err != nil {
		log.FromContext(ctx).Error(err, "List the VirtualMachines of a Host's Provider")
		return nil
	}
	var out []reconcile.Request
	for i := range vms {
		vm := &vms[i]
		if networkConditionReason(vm.Status.Conditions) != k8s.ReasonNetworkHostCannotEnforce ||
			(boundHost(vm) != h.Name && pendingHost(vm) != h.Name) {
			continue
		}
		out = append(out, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: vm.Namespace, Name: vm.Name}})
	}
	metrics.RecordVMWake(types.NamespacedName{Namespace: h.Namespace, Name: h.Spec.ProviderRef.Name}.String(),
		metrics.WakeReasonHostNetworkReport, len(out))
	return out
}

// hostNetworkReportChanged passes a Host update whose reportedLabels or
// AgentAnswerVerified condition status changed.
func hostNetworkReportChanged() predicate.Funcs {
	return predicate.Funcs{
		CreateFunc:  func(event.CreateEvent) bool { return false },
		DeleteFunc:  func(event.DeleteEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
		UpdateFunc: func(e event.UpdateEvent) bool {
			o, okOld := e.ObjectOld.(*infravirtrigaudiov1beta1.Host)
			n, okNew := e.ObjectNew.(*infravirtrigaudiov1beta1.Host)
			if !okOld || !okNew {
				return false
			}
			return !equality.Semantic.DeepEqual(o.Status.ReportedLabels, n.Status.ReportedLabels) ||
				meta.IsStatusConditionTrue(o.Status.Conditions, HostConditionAgentAnswer) !=
					meta.IsStatusConditionTrue(n.Status.Conditions, HostConditionAgentAnswer)
		},
	}
}

// withNetworkCatalogWatches re-drives a Provider's VMs when its HostPool's
// spec changes (generation): the catalogue entries and their grants; and the
// VMs held HostCannotEnforce on a Host when its verified network report
// changes.
func (r *VirtualMachineReconciler) withNetworkCatalogWatches(b *builder.Builder) *builder.Builder {
	return b.Watches(&infravirtrigaudiov1beta1.HostPool{}, handler.EnqueueRequestsFromMapFunc(r.vmsForHostPoolChange),
		builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&infravirtrigaudiov1beta1.Host{}, handler.EnqueueRequestsFromMapFunc(r.vmsForHostNetworkChange),
			builder.WithPredicates(hostNetworkReportChanged()))
}

// withoutClaims is a copy of auth without its claimed MACs and addresses:
// a refusal is remembered for what was resolved, whatever the claims.
func withoutClaims(auth *providerv1.NetworkAuthorization) *providerv1.NetworkAuthorization {
	c := proto.CloneOf(auth)
	for _, n := range c.GetNics() {
		n.Mac, n.Addresses = nil, nil
	}
	return c
}

// requiredPlacementLabels are the Host.status.reportedLabels a host needs to
// be a placement for vm's Create: those of its network authorisation
// (requiredEntryLabels), and, for a cloudhypervisor VM with more than one
// NIC and no authorisation (legacy mode), the label of an agent that
// realises several NICs: an older agent refuses such a Create on every
// attempt.
func requiredPlacementLabels(providerCR *infravirtrigaudiov1beta1.Provider, auth *providerv1.NetworkAuthorization, nics int) []string {
	if auth != nil {
		return requiredEntryLabels(auth)
	}
	if providerType(providerCR) != infravirtrigaudiov1beta1.ProviderTypeCloudHypervisor || mutationOff(guardMultiNICAgentLabel) {
		return nil
	}
	return netcatalog.RequiredNICLabels(nics)
}
