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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/k8s"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
)

func i32(v int32) *int32 { return &v }

func boolp(v bool) *bool { return &v }

// netAttachment is a VMNetworkAttachment named name with spec.
func netAttachment(name string, spec infravirtrigaudiov1beta1.VMNetworkAttachmentSpec) *infravirtrigaudiov1beta1.VMNetworkAttachment {
	return &infravirtrigaudiov1beta1.VMNetworkAttachment{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"}, Spec: spec}
}

// TestCloudHypervisorNetworkFields: every security control a cloudhypervisor
// Provider does not enforce is a security field; MTU, QoS, rate limit and
// traffic shaping are hints; an attachment without either (the API's default
// MTU, a bridged type, a disabled firewall) names none.
func TestCloudHypervisorNetworkFields(t *testing.T) {
	type spec = infravirtrigaudiov1beta1.VMNetworkAttachmentSpec
	type nc = infravirtrigaudiov1beta1.NetworkConfig
	one := int64(1)
	for _, tc := range []struct {
		name     string
		spec     spec
		security []string
		hints    []string
	}{
		{name: "nothing", spec: spec{}},
		{name: "default MTU, bridged", spec: spec{Network: nc{MTU: i32(1500), Type: infravirtrigaudiov1beta1.NetworkTypeBridged}}},
		{name: "a libvirt model only", spec: spec{Network: nc{Libvirt: &infravirtrigaudiov1beta1.LibvirtNetworkConfig{Model: "virtio"}}}},
		{name: "a libvirt bridge", spec: spec{Network: nc{Libvirt: &infravirtrigaudiov1beta1.LibvirtNetworkConfig{
			Bridge: &infravirtrigaudiov1beta1.BridgeConfig{Name: "br0"}}}}, security: []string{"spec.network.libvirt.bridge"}},
		{name: "a libvirt network", spec: spec{Network: nc{Libvirt: &infravirtrigaudiov1beta1.LibvirtNetworkConfig{
			NetworkName: "isolated-pci"}}}, security: []string{"spec.network.libvirt.networkName"}},
		{name: "a proxmox bridge", spec: spec{Network: nc{Proxmox: &infravirtrigaudiov1beta1.ProxmoxNetworkConfig{Bridge: "vmbr1"}}},
			security: []string{"spec.network.proxmox.bridge"}},
		{name: "a vsphere portgroup and switch", spec: spec{Network: nc{VSphere: &infravirtrigaudiov1beta1.VSphereNetworkConfig{
			Portgroup: "pg-dmz", DistributedSwitch: &infravirtrigaudiov1beta1.DistributedSwitchConfig{Name: "dvs"}}}},
			security: []string{"spec.network.vsphere.portgroup", "spec.network.vsphere.distributedSwitch"}},
		{name: "a firewall default policy alone", spec: spec{Security: &infravirtrigaudiov1beta1.NetworkSecurityConfig{
			Firewall: &infravirtrigaudiov1beta1.FirewallConfig{DefaultPolicy: "deny"}}}, security: []string{"spec.security.firewall"}},
		{name: "an encryption key, not enabled", spec: spec{Security: &infravirtrigaudiov1beta1.NetworkSecurityConfig{
			Encryption: &infravirtrigaudiov1beta1.NetworkEncryptionConfig{KeyRef: &infravirtrigaudiov1beta1.LocalObjectReference{Name: "k"}}}},
			security: []string{"spec.security.encryption"}},
		{name: "vsphere VLAN type none", spec: spec{Network: nc{VSphere: &infravirtrigaudiov1beta1.VSphereNetworkConfig{
			VLAN: &infravirtrigaudiov1beta1.VLANConfig{Type: "none"}}}}},
		{name: "proxmox firewall off", spec: spec{Network: nc{Proxmox: &infravirtrigaudiov1beta1.ProxmoxNetworkConfig{Firewall: boolp(false)}}}},
		{name: "type isolated", spec: spec{Network: nc{Type: infravirtrigaudiov1beta1.NetworkTypeIsolated}}, security: []string{"spec.network.type"}},
		{name: "type host-only", spec: spec{Network: nc{Type: infravirtrigaudiov1beta1.NetworkTypeHostOnly}}, security: []string{"spec.network.type"}},
		{name: "vsphere VLAN", spec: spec{Network: nc{VSphere: &infravirtrigaudiov1beta1.VSphereNetworkConfig{
			VLAN: &infravirtrigaudiov1beta1.VLANConfig{VlanID: i32(120)}}}}, security: []string{"spec.network.vsphere.vlan"}},
		{name: "vsphere trunk", spec: spec{Network: nc{VSphere: &infravirtrigaudiov1beta1.VSphereNetworkConfig{
			VLAN: &infravirtrigaudiov1beta1.VLANConfig{TrunkVlanIDs: []int32{1, 2}}}}}, security: []string{"spec.network.vsphere.vlan"}},
		{name: "vsphere PVLAN", spec: spec{Network: nc{VSphere: &infravirtrigaudiov1beta1.VSphereNetworkConfig{
			VLAN: &infravirtrigaudiov1beta1.VLANConfig{Type: "pvlan"}}}}, security: []string{"spec.network.vsphere.vlan"}},
		{name: "vsphere security", spec: spec{Network: nc{VSphere: &infravirtrigaudiov1beta1.VSphereNetworkConfig{
			Security: &infravirtrigaudiov1beta1.PortgroupSecurityConfig{AllowForgedTransmits: boolp(false)}}}},
			security: []string{"spec.network.vsphere.security"}},
		{name: "proxmox VLAN, firewall, MTU, rate limit", spec: spec{Network: nc{Proxmox: &infravirtrigaudiov1beta1.ProxmoxNetworkConfig{
			VLANTag: i32(120), Firewall: boolp(true), MTU: i32(9000), RateLimit: i32(10)}}},
			security: []string{"spec.network.proxmox.vlanTag", "spec.network.proxmox.firewall"},
			hints:    []string{"spec.network.proxmox.mtu", "spec.network.proxmox.rateLimit"}},
		{name: "libvirt filter", spec: spec{Network: nc{Libvirt: &infravirtrigaudiov1beta1.LibvirtNetworkConfig{
			FilterRef: &infravirtrigaudiov1beta1.NetworkFilterRef{Filter: "clean-traffic"}}}}, security: []string{"spec.network.libvirt.filterRef"}},
		{name: "isolation, firewall, encryption", spec: spec{Security: &infravirtrigaudiov1beta1.NetworkSecurityConfig{
			Isolation:  &infravirtrigaudiov1beta1.NetworkIsolationConfig{Mode: "strict"},
			Firewall:   &infravirtrigaudiov1beta1.FirewallConfig{Enabled: true},
			Encryption: &infravirtrigaudiov1beta1.NetworkEncryptionConfig{Enabled: true}}},
			security: []string{"spec.security.isolation", "spec.security.firewall", "spec.security.encryption"}},
		{name: "MTU, QoS, traffic shaping", spec: spec{Network: nc{MTU: i32(9000), VSphere: &infravirtrigaudiov1beta1.VSphereNetworkConfig{
			TrafficShaping: &infravirtrigaudiov1beta1.TrafficShapingConfig{Enabled: true}}},
			QoS: &infravirtrigaudiov1beta1.NetworkQoSConfig{EgressLimit: &one}},
			hints: []string{"spec.network.mtu", "spec.network.vsphere.trafficShaping", "spec.qos"}},
	} {
		net := netAttachment("n", tc.spec)
		assert.Equal(t, tc.security, cloudHypervisorSecurityFields(net), tc.name)
		assert.Equal(t, tc.hints, cloudHypervisorHintFields(net), tc.name)
	}
	assert.Nil(t, cloudHypervisorSecurityFields(nil))
	assert.Nil(t, cloudHypervisorHintFields(nil))
}

// TestUnsupportedNetworkRefusal: only a cloudhypervisor Provider refuses,
// only for security controls, and the detail names each attachment and its
// fields.
func TestUnsupportedNetworkRefusal(t *testing.T) {
	vlan := netAttachment("lan", infravirtrigaudiov1beta1.VMNetworkAttachmentSpec{Network: infravirtrigaudiov1beta1.NetworkConfig{
		Proxmox: &infravirtrigaudiov1beta1.ProxmoxNetworkConfig{VLANTag: i32(120)}}})
	hint := netAttachment("jumbo", infravirtrigaudiov1beta1.VMNetworkAttachmentSpec{Network: infravirtrigaudiov1beta1.NetworkConfig{MTU: i32(9000)}})
	nets := []*infravirtrigaudiov1beta1.VMNetworkAttachment{nil, hint, vlan}
	ch := chProvider()
	msg := unsupportedNetworkRefusal(ch, nets)
	assert.Contains(t, msg, "VMNetworkAttachment lan sets spec.network.proxmox.vlanTag")
	assert.NotContains(t, msg, "jumbo")
	for _, typ := range []infravirtrigaudiov1beta1.ProviderType{infravirtrigaudiov1beta1.ProviderTypeLibvirt,
		infravirtrigaudiov1beta1.ProviderTypeProxmox, infravirtrigaudiov1beta1.ProviderTypeVSphere} {
		p := &infravirtrigaudiov1beta1.Provider{Spec: infravirtrigaudiov1beta1.ProviderSpec{Type: typ}}
		assert.Empty(t, unsupportedNetworkRefusal(p, nets), typ)
	}
	assert.Empty(t, unsupportedNetworkRefusal(nil, nets))
	assert.Empty(t, unsupportedNetworkRefusal(ch, []*infravirtrigaudiov1beta1.VMNetworkAttachment{hint, nil}))
	assert.True(t, networkRefusedCreate(identityAttempt{networkRefusal: msg},
		&infravirtrigaudiov1beta1.OperationAttempt{Kind: infravirtrigaudiov1beta1.OperationAttemptKindCreate}))
	assert.True(t, networkRefusedCreate(identityAttempt{networkRefusal: msg},
		&infravirtrigaudiov1beta1.OperationAttempt{Kind: infravirtrigaudiov1beta1.OperationAttemptKindPowerOn}))
	assert.True(t, networkRefusedCreate(identityAttempt{networkRefusal: msg},
		&infravirtrigaudiov1beta1.OperationAttempt{Kind: infravirtrigaudiov1beta1.OperationAttemptKindReboot}))
	assert.False(t, networkRefusedCreate(identityAttempt{networkRefusal: msg},
		&infravirtrigaudiov1beta1.OperationAttempt{Kind: infravirtrigaudiov1beta1.OperationAttemptKindPowerOff}))
	assert.False(t, networkRefusedCreate(identityAttempt{networkRefusal: msg},
		&infravirtrigaudiov1beta1.OperationAttempt{Kind: infravirtrigaudiov1beta1.OperationAttemptKindDelete}))
	assert.False(t, networkRefusedCreate(identityAttempt{},
		&infravirtrigaudiov1beta1.OperationAttempt{Kind: infravirtrigaudiov1beta1.OperationAttemptKindCreate}))
}

func chProvider() *infravirtrigaudiov1beta1.Provider {
	return &infravirtrigaudiov1beta1.Provider{Spec: infravirtrigaudiov1beta1.ProviderSpec{Type: infravirtrigaudiov1beta1.ProviderTypeCloudHypervisor}}
}

// TestRefuseCreateUnsupportedNetworks: a VM on a cloudhypervisor Provider
// whose attachment sets a VLAN is held: Ready and Provisioning False with
// NetworkNotSupported, one Warning event, nothing sent; a repeated hold
// writes nothing; another Provider type is not held.
func TestRefuseCreateUnsupportedNetworks(t *testing.T) {
	ctx := context.Background()
	prov, class := providerAndClass("default")
	prov.Spec.Type = infravirtrigaudiov1beta1.ProviderTypeCloudHypervisor
	vm := creatableVM("default")
	rp := &routingProvider{}
	r := newTestReconciler(coverageTestScheme(t), &stubResolver{provider: rp}, prov, class, vm)
	rec := record.NewFakeRecorder(32)
	r.Recorder = rec
	nets := []*infravirtrigaudiov1beta1.VMNetworkAttachment{netAttachment("lan", infravirtrigaudiov1beta1.VMNetworkAttachmentSpec{
		Network: infravirtrigaudiov1beta1.NetworkConfig{VSphere: &infravirtrigaudiov1beta1.VSphereNetworkConfig{
			VLAN: &infravirtrigaudiov1beta1.VLANConfig{VlanID: i32(130)}}}})}

	stored, _ := storedVM(t, r)
	res, held := r.refuseCreateUnsupportedNetworks(ctx, stored, stored.Status.DeepCopy(), prov, nets)
	require.True(t, held)
	assert.Equal(t, unsupportedNetworkRetryInterval, res.RequeueAfter)
	assert.Empty(t, rp.createReqs)
	got, _ := storedVM(t, r)
	for _, condType := range []string{k8s.ConditionReady, k8s.ConditionProvisioning} {
		c := meta.FindStatusCondition(got.Status.Conditions, condType)
		require.NotNil(t, c, condType)
		assert.Equal(t, metav1.ConditionFalse, c.Status)
		assert.Equal(t, k8s.ReasonNetworkNotSupported, c.Reason)
		assert.Contains(t, c.Message, "Not creating the VM")
		assert.Contains(t, c.Message, "VMNetworkAttachment lan sets spec.network.vsphere.vlan")
		assert.Equal(t, got.Generation, c.ObservedGeneration)
	}
	assert.Len(t, diskLimitEvents(rec, k8s.ReasonNetworkNotSupported), 1)

	_, held = r.refuseCreateUnsupportedNetworks(ctx, got.DeepCopy(), got.Status.DeepCopy(), prov, nets)
	require.True(t, held)
	again, _ := storedVM(t, r)
	assert.Equal(t, got.ResourceVersion, again.ResourceVersion, "a repeated hold does not write the VM")
	assert.Empty(t, diskLimitEvents(rec, k8s.ReasonNetworkNotSupported))

	prov.Spec.Type = infravirtrigaudiov1beta1.ProviderTypeLibvirt
	_, held = r.refuseCreateUnsupportedNetworks(ctx, again, again.Status.DeepCopy(), prov, nets)
	assert.False(t, held)
}

// TestNoteIgnoredNetworkHints: a cloudhypervisor VM's ignored hints are named
// on NetworkSettingsApplied=False, with one Warning event per generation;
// the condition goes when the hints go; Ready is never touched; another
// Provider type gets no condition.
func TestNoteIgnoredNetworkHints(t *testing.T) {
	r := newTestReconciler(coverageTestScheme(t), nil)
	rec := record.NewFakeRecorder(32)
	r.Recorder = rec
	vm := creatableVM("default")
	jumbo := []*infravirtrigaudiov1beta1.VMNetworkAttachment{netAttachment("jumbo", infravirtrigaudiov1beta1.VMNetworkAttachmentSpec{
		Network: infravirtrigaudiov1beta1.NetworkConfig{MTU: i32(9000)}})}
	for range 3 {
		r.noteIgnoredNetworkHints(vm, chProvider(), jumbo)
	}
	c := meta.FindStatusCondition(vm.Status.Conditions, k8s.ConditionNetworkSettingsApplied)
	require.NotNil(t, c)
	assert.Equal(t, metav1.ConditionFalse, c.Status)
	assert.Equal(t, k8s.ReasonIgnoredByProvider, c.Reason)
	assert.Contains(t, c.Message, "VMNetworkAttachment jumbo sets spec.network.mtu")
	assert.Len(t, diskLimitEvents(rec, k8s.ReasonIgnoredByProvider), 1, "one Warning event per generation")
	assert.Nil(t, meta.FindStatusCondition(vm.Status.Conditions, k8s.ConditionReady))
	r.noteIgnoredNetworkHints(vm, chProvider(), nil)
	assert.Nil(t, meta.FindStatusCondition(vm.Status.Conditions, k8s.ConditionNetworkSettingsApplied))
	libvirt := &infravirtrigaudiov1beta1.Provider{Spec: infravirtrigaudiov1beta1.ProviderSpec{Type: infravirtrigaudiov1beta1.ProviderTypeLibvirt}}
	r.noteIgnoredNetworkHints(vm, libvirt, jumbo)
	assert.Nil(t, meta.FindStatusCondition(vm.Status.Conditions, k8s.ConditionNetworkSettingsApplied))
}

// TestReconcileVM_OtherProvidersUnaffected: through the reconcile, a VM on a
// libvirt Provider whose attachment carries a VLAN and an MTU is created as
// before, with no NetworkNotSupported and no NetworkSettingsApplied.
func TestReconcileVM_OtherProvidersUnaffected(t *testing.T) {
	prov, class := providerAndClass("default")
	prov.Spec.Type = infravirtrigaudiov1beta1.ProviderTypeLibvirt
	vm := creatableVM("default")
	vm.Spec.Networks = []infravirtrigaudiov1beta1.VMNetworkRef{{Name: "lan", NetworkRef: &infravirtrigaudiov1beta1.ObjectRef{Name: "lan"}}}
	lan := netAttachment("lan", infravirtrigaudiov1beta1.VMNetworkAttachmentSpec{Network: infravirtrigaudiov1beta1.NetworkConfig{
		MTU: i32(9000), Type: infravirtrigaudiov1beta1.NetworkTypeIsolated,
		Proxmox: &infravirtrigaudiov1beta1.ProxmoxNetworkConfig{VLANTag: i32(120), Firewall: boolp(true)}}})
	rp := &routingProvider{}
	r := newTestReconciler(coverageTestScheme(t), &stubResolver{provider: rp}, prov, class, vm, lan)
	r.Recorder = record.NewFakeRecorder(32)
	stored, _ := storedVM(t, r)
	_, err := r.reconcileVM(context.Background(), stored)
	require.NoError(t, err)
	require.Len(t, rp.createReqs, 1, "the Create is sent as before")
	got, _ := storedVM(t, r)
	if c := meta.FindStatusCondition(got.Status.Conditions, k8s.ConditionReady); c != nil {
		assert.NotEqual(t, k8s.ReasonNetworkNotSupported, c.Reason)
	}
	assert.Nil(t, meta.FindStatusCondition(got.Status.Conditions, k8s.ConditionNetworkSettingsApplied))
}

// TestHoldExistingUnsupportedNetworks: a cloudhypervisor VM that exists and
// is off, whose attachment asks for a VLAN, is held (Ready=False,
// NetworkNotSupported, "kept powered off", Provisioning untouched, one
// event) and nothing is sent; without such a field it is not held.
func TestHoldExistingUnsupportedNetworks(t *testing.T) {
	ctx := context.Background()
	prov, class := providerAndClass("default")
	prov.Spec.Type = infravirtrigaudiov1beta1.ProviderTypeCloudHypervisor
	vm := creatableVM("default")
	rp := &routingProvider{}
	r := newTestReconciler(coverageTestScheme(t), &stubResolver{provider: rp}, prov, class, vm)
	rec := record.NewFakeRecorder(32)
	r.Recorder = rec
	nets := []*infravirtrigaudiov1beta1.VMNetworkAttachment{netAttachment("lan", infravirtrigaudiov1beta1.VMNetworkAttachmentSpec{
		Security: &infravirtrigaudiov1beta1.NetworkSecurityConfig{Isolation: &infravirtrigaudiov1beta1.NetworkIsolationConfig{Mode: "strict"}}})}
	stored, _ := storedVM(t, r)
	stored.Status.ID = "vm-1"
	off := contracts.DescribeResponse{Exists: true, PowerState: "Off"}
	res, handled, err := r.holdExistingUnsupportedNetworks(ctx, stored, stored.Status.DeepCopy(), prov, rp, contracts.VMRef{ID: "vm-1"}, off, nets)
	require.NoError(t, err)
	require.True(t, handled)
	assert.Equal(t, unsupportedNetworkRetryInterval, res.RequeueAfter)
	c := meta.FindStatusCondition(stored.Status.Conditions, k8s.ConditionReady)
	require.NotNil(t, c)
	assert.Equal(t, k8s.ReasonNetworkNotSupported, c.Reason)
	assert.Contains(t, c.Message, networkRefusalExistingPrefix)
	assert.Contains(t, c.Message, "spec.security.isolation")
	assert.Nil(t, meta.FindStatusCondition(stored.Status.Conditions, k8s.ConditionProvisioning))
	assert.Len(t, diskLimitEvents(rec, k8s.ReasonNetworkNotSupported), 1)
	assert.Empty(t, rp.createReqs)
	_, handled, err = r.holdExistingUnsupportedNetworks(ctx, stored, stored.Status.DeepCopy(), prov, rp, contracts.VMRef{ID: "vm-1"}, off, nil)
	require.NoError(t, err)
	assert.False(t, handled)
}
