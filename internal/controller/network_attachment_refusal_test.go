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
)

func i32(v int32) *int32 { return &v }

func boolp(v bool) *bool { return &v }

// netAttachment is a VMNetworkAttachment named name with spec.
func netAttachment(name string, spec infravirtrigaudiov1beta1.VMNetworkAttachmentSpec) *infravirtrigaudiov1beta1.VMNetworkAttachment {
	return &infravirtrigaudiov1beta1.VMNetworkAttachment{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"}, Spec: spec}
}

// TestCloudHypervisorUnsupportedNetworkFields: every VLAN, trunk, MTU and
// security field a cloudhypervisor Provider does not apply is named; an
// attachment without them (the API's default MTU included) names none.
func TestCloudHypervisorUnsupportedNetworkFields(t *testing.T) {
	type spec = infravirtrigaudiov1beta1.VMNetworkAttachmentSpec
	type nc = infravirtrigaudiov1beta1.NetworkConfig
	for _, tc := range []struct {
		name string
		spec spec
		want []string
	}{
		{name: "nothing", spec: spec{}},
		{name: "default MTU", spec: spec{Network: nc{MTU: i32(1500)}}},
		{name: "a libvirt bridge", spec: spec{Network: nc{Libvirt: &infravirtrigaudiov1beta1.LibvirtNetworkConfig{
			Bridge: &infravirtrigaudiov1beta1.BridgeConfig{Name: "br0"}}}}},
		{name: "vsphere VLAN type none", spec: spec{Network: nc{VSphere: &infravirtrigaudiov1beta1.VSphereNetworkConfig{
			VLAN: &infravirtrigaudiov1beta1.VLANConfig{Type: "none"}}}}},
		{name: "MTU", spec: spec{Network: nc{MTU: i32(9000)}}, want: []string{"spec.network.mtu"}},
		{name: "vsphere VLAN", spec: spec{Network: nc{VSphere: &infravirtrigaudiov1beta1.VSphereNetworkConfig{
			VLAN: &infravirtrigaudiov1beta1.VLANConfig{VlanID: i32(120)}}}}, want: []string{"spec.network.vsphere.vlan"}},
		{name: "vsphere trunk", spec: spec{Network: nc{VSphere: &infravirtrigaudiov1beta1.VSphereNetworkConfig{
			VLAN: &infravirtrigaudiov1beta1.VLANConfig{TrunkVlanIDs: []int32{1, 2}}}}}, want: []string{"spec.network.vsphere.vlan"}},
		{name: "vsphere PVLAN type", spec: spec{Network: nc{VSphere: &infravirtrigaudiov1beta1.VSphereNetworkConfig{
			VLAN: &infravirtrigaudiov1beta1.VLANConfig{Type: "pvlan"}}}}, want: []string{"spec.network.vsphere.vlan"}},
		{name: "vsphere security", spec: spec{Network: nc{VSphere: &infravirtrigaudiov1beta1.VSphereNetworkConfig{
			Security: &infravirtrigaudiov1beta1.PortgroupSecurityConfig{AllowForgedTransmits: boolp(false)}}}},
			want: []string{"spec.network.vsphere.security"}},
		{name: "proxmox VLAN and MTU", spec: spec{Network: nc{Proxmox: &infravirtrigaudiov1beta1.ProxmoxNetworkConfig{
			VLANTag: i32(120), MTU: i32(9000)}}}, want: []string{"spec.network.proxmox.vlanTag", "spec.network.proxmox.mtu"}},
		{name: "libvirt filter", spec: spec{Network: nc{Libvirt: &infravirtrigaudiov1beta1.LibvirtNetworkConfig{
			FilterRef: &infravirtrigaudiov1beta1.NetworkFilterRef{Filter: "clean-traffic"}}}}, want: []string{"spec.network.libvirt.filterRef"}},
		{name: "isolation, firewall, encryption", spec: spec{Security: &infravirtrigaudiov1beta1.NetworkSecurityConfig{
			Isolation:  &infravirtrigaudiov1beta1.NetworkIsolationConfig{Mode: "strict"},
			Firewall:   &infravirtrigaudiov1beta1.FirewallConfig{Enabled: true},
			Encryption: &infravirtrigaudiov1beta1.NetworkEncryptionConfig{Enabled: true}}},
			want: []string{"spec.security.isolation", "spec.security.firewall", "spec.security.encryption"}},
	} {
		got := cloudHypervisorUnsupportedNetworkFields(netAttachment("n", tc.spec))
		assert.Equal(t, tc.want, got, tc.name)
	}
	assert.Nil(t, cloudHypervisorUnsupportedNetworkFields(nil))
}

// TestUnsupportedNetworkRefusal: only a cloudhypervisor Provider refuses,
// and the message names each attachment and its fields.
func TestUnsupportedNetworkRefusal(t *testing.T) {
	vlan := netAttachment("lan", infravirtrigaudiov1beta1.VMNetworkAttachmentSpec{Network: infravirtrigaudiov1beta1.NetworkConfig{
		Proxmox: &infravirtrigaudiov1beta1.ProxmoxNetworkConfig{VLANTag: i32(120)}}})
	plain := netAttachment("plain", infravirtrigaudiov1beta1.VMNetworkAttachmentSpec{})
	nets := []*infravirtrigaudiov1beta1.VMNetworkAttachment{nil, plain, vlan}
	ch := &infravirtrigaudiov1beta1.Provider{Spec: infravirtrigaudiov1beta1.ProviderSpec{Type: infravirtrigaudiov1beta1.ProviderTypeCloudHypervisor}}
	msg := unsupportedNetworkRefusal(ch, nets)
	assert.Contains(t, msg, "VMNetworkAttachment lan sets spec.network.proxmox.vlanTag")
	assert.NotContains(t, msg, "plain")
	for _, typ := range []infravirtrigaudiov1beta1.ProviderType{infravirtrigaudiov1beta1.ProviderTypeLibvirt,
		infravirtrigaudiov1beta1.ProviderTypeProxmox, infravirtrigaudiov1beta1.ProviderTypeVSphere} {
		p := &infravirtrigaudiov1beta1.Provider{Spec: infravirtrigaudiov1beta1.ProviderSpec{Type: typ}}
		assert.Empty(t, unsupportedNetworkRefusal(p, nets), typ)
	}
	assert.Empty(t, unsupportedNetworkRefusal(nil, nets))
	assert.Empty(t, unsupportedNetworkRefusal(ch, []*infravirtrigaudiov1beta1.VMNetworkAttachment{plain, nil}))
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
