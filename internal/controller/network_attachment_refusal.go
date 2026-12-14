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
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/log"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/k8s"
	"github.com/projectbeskar/virtrigaud/internal/obs/metrics"
)

// A cloudhypervisor Provider puts every NIC on its host's physical network,
// with the access VLAN and the MTU the host's administrator configured, and
// enforces no network isolation, firewall or encryption. applyNetworkBlocks
// reads no block of a VMNetworkAttachment for it, so a VLAN, a trunk, an MTU
// or a security setting in an attachment would be dropped silently while
// the VM is made on whatever VLAN its host has. Instead, a VM whose
// attachments ask for any of them is not created: Ready=False and
// Provisioning=False with ReasonNetworkNotSupported name the fields, a
// Warning event is recorded, and nothing is sent to the Provider.
//
// Only a Create (or re-create) is held: the NIC of a VM already created is
// recorded on its host and does not change with its attachments.

// unsupportedNetworkRetryInterval is how often a held VM is checked again
// (an edit of its attachments is not watched).
const unsupportedNetworkRetryInterval = 30 * time.Second

// errReasonNetworkNotSupported is the metrics reason of such a hold.
const errReasonNetworkNotSupported = "network-not-supported"

// defaultNetworkMTU is spec.network.mtu's API default, which is the guest's
// own default MTU: an attachment that leaves it (or sets 1500) asks nothing
// a cloudhypervisor Provider does not do.
const defaultNetworkMTU = 1500

// cloudHypervisorUnsupportedNetworkFields lists, for one attachment, the
// fields a cloudhypervisor Provider does not apply and that ask for a VLAN,
// a trunk, an MTU or an isolation, firewall or encryption setting.
func cloudHypervisorUnsupportedNetworkFields(net *infravirtrigaudiov1beta1.VMNetworkAttachment) []string {
	if net == nil {
		return nil
	}
	var out []string
	n := net.Spec.Network
	if n.MTU != nil && *n.MTU != defaultNetworkMTU {
		out = append(out, "spec.network.mtu")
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
		if px.MTU != nil {
			out = append(out, "spec.network.proxmox.mtu")
		}
	}
	if lv := n.Libvirt; lv != nil && lv.FilterRef != nil {
		out = append(out, "spec.network.libvirt.filterRef")
	}
	if sec := net.Spec.Security; sec != nil {
		if sec.Isolation != nil {
			out = append(out, "spec.security.isolation")
		}
		if sec.Firewall != nil && (sec.Firewall.Enabled || len(sec.Firewall.Rules) != 0) {
			out = append(out, "spec.security.firewall")
		}
		if sec.Encryption != nil && sec.Encryption.Enabled {
			out = append(out, "spec.security.encryption")
		}
	}
	return out
}

// unsupportedNetworkRefusal returns the message of a Create provider cannot
// honour because of networks, or "" when it can. Only a cloudhypervisor
// Provider refuses.
func unsupportedNetworkRefusal(provider *infravirtrigaudiov1beta1.Provider, networks []*infravirtrigaudiov1beta1.VMNetworkAttachment) string {
	if providerType(provider) != infravirtrigaudiov1beta1.ProviderTypeCloudHypervisor {
		return ""
	}
	var parts []string
	for _, net := range networks {
		if fields := cloudHypervisorUnsupportedNetworkFields(net); len(fields) != 0 {
			parts = append(parts, fmt.Sprintf("VMNetworkAttachment %s sets %s", net.Name, strings.Join(fields, ", ")))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return "Not creating the VM: a cloudhypervisor Provider applies no VLAN, trunk, MTU, isolation, firewall or encryption " +
		"setting of a network attachment (every NIC is on its host's physical network, with the VLAN and MTU the host's " +
		"administrator configured, and no isolation is enforced); remove them: " + strings.Join(parts, "; ")
}

// refuseCreateUnsupportedNetworks holds vm when a Create of it through
// provider would drop a network attachment's VLAN, trunk, MTU or security
// setting. It reports whether it held vm; the caller must then return res.
// The hold sets Ready=False (and Provisioning=False unless a create marker is
// set) with ReasonNetworkNotSupported, records a Warning event when it begins
// or its message changes, and re-checks every
// unsupportedNetworkRetryInterval. persisted is the status as read.
func (r *VirtualMachineReconciler) refuseCreateUnsupportedNetworks(
	ctx context.Context,
	vm *infravirtrigaudiov1beta1.VirtualMachine,
	persisted *infravirtrigaudiov1beta1.VirtualMachineStatus,
	provider *infravirtrigaudiov1beta1.Provider,
	networks []*infravirtrigaudiov1beta1.VMNetworkAttachment,
) (ctrl.Result, bool) {
	msg := unsupportedNetworkRefusal(provider, networks)
	if msg == "" {
		return ctrl.Result{}, false
	}
	prev := meta.FindStatusCondition(vm.Status.Conditions, k8s.ConditionReady)
	isNew := prev == nil || prev.Reason != k8s.ReasonNetworkNotSupported || prev.Message != msg
	condTypes := []string{k8s.ConditionReady, k8s.ConditionProvisioning}
	if createRequested(vm) {
		condTypes = condTypes[:1]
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
	log.FromContext(ctx).Info("Not creating the VM: a network attachment asks for what its Provider does not apply",
		"reason", k8s.ReasonNetworkNotSupported, "retryAfter", unsupportedNetworkRetryInterval.String())
	metrics.RecordError(errReasonNetworkNotSupported, metrics.ComponentManager)
	if statusDiffers(persisted, vm) {
		r.updateStatus(ctx, vm)
	}
	if isNew {
		r.recordEvent(vm, corev1.EventTypeWarning, k8s.ReasonNetworkNotSupported, msg)
	}
	return ctrl.Result{RequeueAfter: unsupportedNetworkRetryInterval}, true
}
