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
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/log"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/k8s"
	"github.com/projectbeskar/virtrigaud/internal/obs/metrics"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
)

// A cloudhypervisor Provider puts every NIC on its host's physical network,
// with the access VLAN and the MTU the host's administrator configured, and
// enforces no network isolation, firewall, port security or encryption.
// applyNetworkBlocks reads no block of a VMNetworkAttachment for it. What
// an attachment asks of it falls in two classes:
//
//   - Security controls (cloudHypervisorSecurityFields): a segment selector
//     (a libvirt network or bridge, a Proxmox bridge, a vSphere portgroup or
//     distributed switch: the NIC would land on the host's own physical
//     network instead), a network type other than bridged, a VLAN, trunk or
//     private VLAN, port security, a filter, isolation, any firewall or
//     encryption block. A VM that asks for one is never run without it:
//   - no Create is sent: Ready and Provisioning are False with
//     ReasonNetworkNotSupported (refuseCreateUnsupportedNetworks);
//   - a Create attempt already in flight is never sent again: the host is
//     asked about its op_id (the operation-identity machinery). A bare
//     NO_RECORD is no proof it will not run (a delivery may still be in
//     transit under its grant), so the attempt is held, never delivered
//     again (networkRefusedCreate); it is closed only on durable evidence:
//     on a host the host ledger drives (identity or fencing mode), for an
//     attempt prepared under its host ledger, the host signs its
//     retirement (retireUnknown, RETIRED: Retired), which a Delete of the
//     VM also accepts. One the host ran is recorded (id and placement) when its
//     record shows it, and the VM is then kept powered off and held
//     (holdExistingUnsupportedNetworks); one whose outcome is unknown stays
//     in the operation-identity hold, with the security reason added to its
//     message (noteNetworkRefusalOnHold);
//   - a VM that exists is powered off (a hard power-off, never held) and
//     kept off, with Ready=False and ReasonNetworkNotSupported, until the
//     fields are removed or the VM is deleted.
//   - Configuration hints (cloudHypervisorHintFields): an MTU other than
//     the default, QoS, a rate limit, traffic shaping. They claim no
//     guarantee, so they are ignored, and said so: the condition
//     NetworkSettingsApplied=False (reason IgnoredByProvider) names them,
//     with a Warning event once per generation (noteIgnoredNetworkHints).
//
// Other Provider types are unaffected.

// unsupportedNetworkRetryInterval is how often a held VM is checked again
// (an edit of its attachments is not watched).
const unsupportedNetworkRetryInterval = 30 * time.Second

// errReasonNetworkNotSupported is the metrics reason of such a hold.
const errReasonNetworkNotSupported = "network-not-supported"

// defaultNetworkMTU is spec.network.mtu's API default, which is the guest's
// own default MTU: an attachment that leaves it (or sets 1500) asks nothing.
const defaultNetworkMTU = 1500

// The parts of the NetworkNotSupported messages.
const (
	networkRefusalCreatePrefix   = "Not creating the VM: "
	networkRefusalExistingPrefix = "The VM exists and is kept powered off: "
	networkRefusalDetail         = "a cloudhypervisor Provider enforces no network type, VLAN, trunk, port-security, filter, " +
		"isolation, firewall or encryption setting of a network attachment (every NIC is on its host's physical network, with " +
		"the VLAN the host's administrator configured, and no isolation is enforced): "
	networkRefusalCreateTail   = "; remove them"
	networkRefusalExistingTail = "; remove them or delete the VM"
	// networkRefusalNotResent is the outcome reason of a power-on or reboot
	// attempt the host had no record of and that was therefore not sent
	// again.
	networkRefusalNotResent = "not sent again: a network attachment asks for a security control the Provider does not enforce"
	// msgNetworkCreateHeld is the hold of an in-flight Create the host has
	// no record of whose VM's network attachments ask for a security
	// control the Provider does not enforce (followed by the detail), for
	// an attempt the host ledger retires (ledgerRetires).
	msgNetworkCreateHeld = "Create attempt %d is held and never delivered again: its host signs it holds no record of it, which " +
		"does not prove a delivery still in transit will not run; it closes when its host signs its retirement (asked for " +
		"again at each re-check), and the VM is recorded and kept powered off if its host ever shows it ran. Remove the " +
		"refused fields to let it complete, or force-delete the VM (any VM it made is then left on the host): "
	// msgNetworkCreateHeldNoRetirement is that hold for an attempt the host
	// ledger never retires (no host ledger drives the host, or the attempt
	// is not continuous with the host's current ledger, has a receipt the
	// ledger covers, or predates the last restore ceremony).
	msgNetworkCreateHeldNoRetirement = "Create attempt %d is held and never delivered again: its host signs it holds no record " +
		"of it, which does not prove a delivery still in transit will not run; its host is never asked to retire it (the " +
		"attempt is not one the host ledger retires), so it stays held, and the VM is recorded and kept powered off if its " +
		"host ever shows it ran. Remove the refused fields to let it complete, or force-delete the VM (any VM it made is " +
		"then left on the host): "
)

// networkCreateHeldMessage is the hold message of in-flight Create attempt a
// that networkRefusedCreate holds on a bare NO_RECORD; retires is whether the
// host ledger retires it (ledgerRetires).
func networkCreateHeldMessage(a *infravirtrigaudiov1beta1.OperationAttempt, retires bool) string {
	if retires {
		return fmt.Sprintf(msgNetworkCreateHeld, a.Attempt)
	}
	return fmt.Sprintf(msgNetworkCreateHeldNoRetirement, a.Attempt)
}

// ledgerRetires reports whether the host ledger would ask the host to retire
// attempt a (prepared as p) on the verified NO_RECORD of poll, by the rules
// retireUnknown applies: a host the ledger drives, a marker not older than
// the last restore ceremony, and an attempt continuous with the ledger of
// the answer's store (read bound) whose receipt, if any, does not count as
// ledgered. Any doubt (a read that fails) reports false.
func (r *VirtualMachineReconciler) ledgerRetires(ctx context.Context, ia identityAttempt, a *infravirtrigaudiov1beta1.OperationAttempt,
	p contracts.PreparedOperation, poll opPoll) bool {
	l := r.HostAnswers.Ledger
	if !poll.ledger || l == nil {
		return false
	}
	if old, err := r.HostAnswers.predatesCeremony(ctx, ia.providerCR, a.LastTransitionTime.Time); err != nil || old {
		return false
	}
	rec, err := l.LoadBound(ctx, ia.providerCR, a.HostID, poll.v.Position.StoreID)
	if err != nil || !ledgerContinuous(p, rec) {
		return false
	}
	return a.Receipt == nil || !receiptLedgered(rec, a.Receipt)
}

// cloudHypervisorSecurityFields lists, for one attachment, the security
// controls a cloudhypervisor Provider does not enforce.
func cloudHypervisorSecurityFields(net *infravirtrigaudiov1beta1.VMNetworkAttachment) []string {
	if net == nil {
		return nil
	}
	var out []string
	n := net.Spec.Network
	if n.Type != "" && n.Type != infravirtrigaudiov1beta1.NetworkTypeBridged {
		out = append(out, "spec.network.type")
	}
	// A segment selector names a network of another hypervisor: the NIC
	// would land on the host's own physical network instead, so it is
	// refused like a VLAN.
	if vs := n.VSphere; vs != nil {
		if vs.Portgroup != "" {
			out = append(out, "spec.network.vsphere.portgroup")
		}
		if vs.DistributedSwitch != nil {
			out = append(out, "spec.network.vsphere.distributedSwitch")
		}
	}
	if lv := n.Libvirt; lv != nil {
		if lv.NetworkName != "" {
			out = append(out, "spec.network.libvirt.networkName")
		}
		if lv.Bridge != nil {
			out = append(out, "spec.network.libvirt.bridge")
		}
	}
	if px := n.Proxmox; px != nil && px.Bridge != "" {
		out = append(out, "spec.network.proxmox.bridge")
	}
	if vs := n.VSphere; vs != nil {
		if v := vs.VLAN; v != nil && (v.VlanID != nil || len(v.TrunkVlanIDs) != 0 || v.PrimaryVlanID != nil ||
			v.SecondaryVlanID != nil || (v.Type != "" && v.Type != "none")) {
			out = append(out, "spec.network.vsphere.vlan")
		}
		if sec := vs.Security; sec != nil && (sec.AllowPromiscuous != nil || sec.AllowMACChanges != nil || sec.AllowForgedTransmits != nil) {
			out = append(out, "spec.network.vsphere.security")
		}
	}
	if px := n.Proxmox; px != nil {
		if px.VLANTag != nil {
			out = append(out, "spec.network.proxmox.vlanTag")
		}
		if px.Firewall != nil && *px.Firewall {
			out = append(out, "spec.network.proxmox.firewall")
		}
	}
	if lv := n.Libvirt; lv != nil && lv.FilterRef != nil {
		out = append(out, "spec.network.libvirt.filterRef")
	}
	if sec := net.Spec.Security; sec != nil {
		if sec.Isolation != nil {
			out = append(out, "spec.security.isolation")
		}
		// Any firewall or encryption block asks for something (a default
		// policy, a key) whether or not it is marked enabled.
		if sec.Firewall != nil {
			out = append(out, "spec.security.firewall")
		}
		if sec.Encryption != nil {
			out = append(out, "spec.security.encryption")
		}
	}
	return out
}

// cloudHypervisorHintFields lists, for one attachment, the configuration
// hints a cloudhypervisor Provider ignores: they claim no guarantee.
func cloudHypervisorHintFields(net *infravirtrigaudiov1beta1.VMNetworkAttachment) []string {
	if net == nil {
		return nil
	}
	var out []string
	n := net.Spec.Network
	if n.MTU != nil && *n.MTU != defaultNetworkMTU {
		out = append(out, "spec.network.mtu")
	}
	if px := n.Proxmox; px != nil {
		if px.MTU != nil {
			out = append(out, "spec.network.proxmox.mtu")
		}
		if px.RateLimit != nil {
			out = append(out, "spec.network.proxmox.rateLimit")
		}
	}
	if vs := n.VSphere; vs != nil && vs.TrafficShaping != nil && vs.TrafficShaping.Enabled {
		out = append(out, "spec.network.vsphere.trafficShaping")
	}
	if net.Spec.QoS != nil {
		out = append(out, "spec.qos")
	}
	return out
}

// networkFieldList renders, per attachment of networks, what fields lists.
func networkFieldList(networks []*infravirtrigaudiov1beta1.VMNetworkAttachment,
	fields func(*infravirtrigaudiov1beta1.VMNetworkAttachment) []string) string {
	var parts []string
	for _, net := range networks {
		if fs := fields(net); len(fs) != 0 {
			parts = append(parts, fmt.Sprintf("VMNetworkAttachment %s sets %s", net.Name, strings.Join(fs, ", ")))
		}
	}
	return strings.Join(parts, "; ")
}

// unsupportedNetworkRefusal returns why provider does not enforce what
// networks ask for (the NetworkNotSupported detail, without a prefix), or ""
// when it enforces all of it. Only a cloudhypervisor Provider refuses.
func unsupportedNetworkRefusal(provider *infravirtrigaudiov1beta1.Provider, networks []*infravirtrigaudiov1beta1.VMNetworkAttachment) string {
	if providerType(provider) != infravirtrigaudiov1beta1.ProviderTypeCloudHypervisor || mutationOff(guardCHNetworkRefused) {
		return ""
	}
	list := networkFieldList(networks, cloudHypervisorSecurityFields)
	if list == "" {
		return ""
	}
	return networkRefusalDetail + list
}

// setNetworkRefusal sets Ready (and, with provisioning, Provisioning) False
// with ReasonNetworkNotSupported and msg, records the Warning event when the
// condition is new or its message changed, and writes the status when it
// changed (persisted nil: always).
func (r *VirtualMachineReconciler) setNetworkRefusal(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine,
	persisted *infravirtrigaudiov1beta1.VirtualMachineStatus, msg string, provisioning bool) {
	prev := meta.FindStatusCondition(vm.Status.Conditions, k8s.ConditionReady)
	isNew := prev == nil || prev.Reason != k8s.ReasonNetworkNotSupported || prev.Message != msg
	condTypes := []string{k8s.ConditionReady}
	if provisioning {
		condTypes = append(condTypes, k8s.ConditionProvisioning)
	}
	for _, condType := range condTypes {
		meta.SetStatusCondition(&vm.Status.Conditions, metav1.Condition{
			Type:               condType,
			Status:             metav1.ConditionFalse,
			Reason:             k8s.ReasonNetworkNotSupported,
			Message:            msg,
			ObservedGeneration: vm.Generation,
		})
	}
	log.FromContext(ctx).Info("VM held: a network attachment asks for a security control its Provider does not enforce",
		"reason", k8s.ReasonNetworkNotSupported, "retryAfter", unsupportedNetworkRetryInterval.String())
	metrics.RecordError(errReasonNetworkNotSupported, metrics.ComponentManager)
	if persisted == nil || statusDiffers(persisted, vm) {
		r.updateStatus(ctx, vm)
	}
	if isNew {
		r.recordEvent(vm, corev1.EventTypeWarning, k8s.ReasonNetworkNotSupported, msg)
	}
}

// refuseCreateUnsupportedNetworks holds vm before a Create (or re-create)
// through provider whose network attachments ask for a security control
// the Provider does not enforce: nothing is sent, not even an image prepare
// or a placement. It reports whether it held vm; the caller must then
// return res. A Create attempt in flight never reaches it: the
// operation-identity gate drives that attempt first (networkRefusedCreate).
// The Provisioning condition is left alone while a create marker is set.
func (r *VirtualMachineReconciler) refuseCreateUnsupportedNetworks(
	ctx context.Context,
	vm *infravirtrigaudiov1beta1.VirtualMachine,
	persisted *infravirtrigaudiov1beta1.VirtualMachineStatus,
	provider *infravirtrigaudiov1beta1.Provider,
	networks []*infravirtrigaudiov1beta1.VMNetworkAttachment,
) (ctrl.Result, bool) {
	detail := unsupportedNetworkRefusal(provider, networks)
	if detail == "" {
		return ctrl.Result{}, false
	}
	r.setNetworkRefusal(ctx, vm, persisted, networkRefusalCreatePrefix+detail+networkRefusalCreateTail, !createRequested(vm))
	return ctrl.Result{RequeueAfter: unsupportedNetworkRetryInterval}, true
}

// holdExistingUnsupportedNetworks keeps a VM that exists (its id recorded:
// a Create completed, or its attachments were edited since) powered off
// while its network attachments ask for a security control provider does
// not enforce: a VM described as anything but off is sent a hard power-off
// (desc, ref as described this reconcile); one that is off is held with
// Ready=False and ReasonNetworkNotSupported, and nothing else is sent for it
// (no power-on, reboot or reconfigure). handled is false when nothing is
// asked that the Provider does not enforce.
func (r *VirtualMachineReconciler) holdExistingUnsupportedNetworks(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine,
	persisted *infravirtrigaudiov1beta1.VirtualMachineStatus, provider *infravirtrigaudiov1beta1.Provider, instance contracts.Provider,
	ref contracts.VMRef, desc contracts.DescribeResponse, networks []*infravirtrigaudiov1beta1.VMNetworkAttachment) (ctrl.Result, bool, error) {
	detail := unsupportedNetworkRefusal(provider, networks)
	if detail == "" || mutationOff(guardCHNetworkExistingKeptOff) {
		return ctrl.Result{}, false, nil
	}
	msg := networkRefusalExistingPrefix + detail + networkRefusalExistingTail
	if !poweredOff(desc) {
		log.FromContext(ctx).Info("Powering the VM off: a network attachment asks for a security control its Provider does not enforce",
			"powerState", desc.PowerState)
		prev := meta.FindStatusCondition(vm.Status.Conditions, k8s.ConditionReady)
		if prev == nil || prev.Reason != k8s.ReasonNetworkNotSupported || prev.Message != msg {
			r.recordEvent(vm, corev1.EventTypeWarning, k8s.ReasonNetworkNotSupported, msg)
		}
		res, err := r.setPowerState(ctx, vm, provider, instance, ref, string(infravirtrigaudiov1beta1.PowerStateOff))
		return res, true, err
	}
	r.setNetworkRefusal(ctx, vm, persisted, msg, false)
	return ctrl.Result{RequeueAfter: unsupportedNetworkRetryInterval}, true, nil
}

// networkRefusedCreate reports whether the in-flight attempt a, which its
// host signed it has no record of, must not be sent again: ia.networkRefusal
// is set (the VM's network attachments ask for a security control the
// Provider does not enforce) and a would start the VM's guest on its
// network (a Create, a PowerOn or a Reboot). A Create is then held (no
// closure on a bare NO_RECORD); a PowerOn or Reboot is closed Cancelled
// (the VM exists: should a delivery in transit still run it, the next
// Describe shows it running and holdExistingUnsupportedNetworks powers it
// off). Other kinds (a power-off, a Delete) are delivered again as usual.
func networkRefusedCreate(ia identityAttempt, a *infravirtrigaudiov1beta1.OperationAttempt) bool {
	if ia.networkRefusal == "" || mutationOff(guardCHNetworkNoResend) {
		return false
	}
	switch a.Kind {
	case infravirtrigaudiov1beta1.OperationAttemptKindCreate, infravirtrigaudiov1beta1.OperationAttemptKindPowerOn,
		infravirtrigaudiov1beta1.OperationAttemptKindReboot:
		return true
	}
	return false
}

// noteNetworkRefusalOnHold adds, to the Ready condition of a VM whose
// in-flight attempt is held by the operation-identity machinery (an outcome
// unknown, an intent lost, ...), why its network attachments are refused, so
// the security reason is visible beside the hold's own; the hold and its
// recovery path are unchanged. A Warning event is recorded when it is first
// added.
func (r *VirtualMachineReconciler) noteNetworkRefusalOnHold(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine, detail string) {
	c := meta.FindStatusCondition(vm.Status.Conditions, k8s.ConditionReady)
	if c == nil || c.Status != metav1.ConditionFalse || strings.Contains(c.Message, networkRefusalDetail) {
		return
	}
	add := "; and it is never run as asked: " + detail
	k8s.SetReadyCondition(&vm.Status.Conditions, metav1.ConditionFalse, c.Reason, c.Message+add, vm.Generation)
	r.updateStatus(ctx, vm)
	r.recordEvent(vm, corev1.EventTypeWarning, k8s.ReasonNetworkNotSupported, "An operation of the VM is held ("+c.Reason+")"+add)
}

// noteIgnoredNetworkHints records on vm the configuration hints of its
// network attachments that provider ignores (cloudhypervisor only):
// NetworkSettingsApplied=False with ReasonIgnoredByProvider naming them,
// and a Warning event once per generation; no condition otherwise. Ready is
// never touched. The reconcile's status write persists it.
func (r *VirtualMachineReconciler) noteIgnoredNetworkHints(vm *infravirtrigaudiov1beta1.VirtualMachine,
	provider *infravirtrigaudiov1beta1.Provider, networks []*infravirtrigaudiov1beta1.VMNetworkAttachment) {
	list := ""
	if providerType(provider) == infravirtrigaudiov1beta1.ProviderTypeCloudHypervisor {
		list = networkFieldList(networks, cloudHypervisorHintFields)
	}
	if list == "" {
		meta.RemoveStatusCondition(&vm.Status.Conditions, k8s.ConditionNetworkSettingsApplied)
		return
	}
	msg := "A cloudhypervisor Provider ignores these network settings (the MTU is the host's physical network's; " +
		"bandwidth is not shaped): " + list + ". The VM runs without them. Remove them to clear this condition"
	prev := meta.FindStatusCondition(vm.Status.Conditions, k8s.ConditionNetworkSettingsApplied)
	warned := prev != nil && prev.Status == metav1.ConditionFalse && prev.Reason == k8s.ReasonIgnoredByProvider &&
		prev.ObservedGeneration == vm.Generation && prev.Message == msg
	meta.SetStatusCondition(&vm.Status.Conditions, metav1.Condition{
		Type:               k8s.ConditionNetworkSettingsApplied,
		Status:             metav1.ConditionFalse,
		Reason:             k8s.ReasonIgnoredByProvider,
		Message:            msg,
		ObservedGeneration: vm.Generation,
	})
	if !warned {
		r.recordEvent(vm, corev1.EventTypeWarning, k8s.ReasonIgnoredByProvider, msg)
	}
}

// networkRefusalOf is unsupportedNetworkRefusal of vm's network attachments
// read now, for a path that has not resolved them (the Delete). An
// attachment that cannot be read is refused (fail closed: an in-flight
// Create is then never delivered again).
func (r *VirtualMachineReconciler) networkRefusalOf(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine,
	provider *infravirtrigaudiov1beta1.Provider) string {
	if providerType(provider) != infravirtrigaudiov1beta1.ProviderTypeCloudHypervisor {
		return ""
	}
	var nets []*infravirtrigaudiov1beta1.VMNetworkAttachment
	var unreadable []string
	for _, ref := range vm.Spec.Networks {
		if ref.NetworkRef == nil {
			continue
		}
		n := &infravirtrigaudiov1beta1.VMNetworkAttachment{}
		if err := r.Get(ctx, types.NamespacedName{Namespace: vm.Namespace, Name: ref.NetworkRef.Name}, n); err != nil {
			unreadable = append(unreadable, ref.NetworkRef.Name)
			continue
		}
		nets = append(nets, n)
	}
	detail := unsupportedNetworkRefusal(provider, nets)
	if len(unreadable) != 0 && !mutationOff(guardCHNetworkRefused) {
		u := "VMNetworkAttachment " + strings.Join(unreadable, ", ") + " cannot be read"
		if detail == "" {
			return networkRefusalDetail + u
		}
		return detail + "; " + u
	}
	return detail
}
