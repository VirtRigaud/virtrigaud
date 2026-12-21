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

package libvirt

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"sigs.k8s.io/yaml"

	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
	"github.com/projectbeskar/virtrigaud/internal/providers/nocloudnet"
)

// These tests pin issue #696: a libvirt VM's spec.networks ipAddress, prefix,
// gateway and dns reach the guest in the seed's network-config, matched by
// MACs the provider chooses and writes into the domain XML.

// seqMACs draws 52:54:00:00:00:01, :02, ... in turn.
func seqMACs() func() (string, error) {
	n := 0
	return func() (string, error) {
		n++
		return fmt.Sprintf("52:54:00:00:00:%02x", n), nil
	}
}

// parseNetworkConfig parses a rendered network-config.
func parseNetworkConfig(t *testing.T, doc string) nocloudnet.Network {
	t.Helper()
	require.True(t, strings.HasPrefix(doc, renderedNetworkConfigHeader), "%s", doc)
	var n nocloudnet.Network
	require.NoError(t, yaml.Unmarshal([]byte(doc), &n), "%s", doc)
	return n
}

func TestPlanGuestNetwork_NoIPSettingsIsUnchanged(t *testing.T) {
	in := []contracts.NetworkAttachment{{Name: "a", Bridge: "br0"}, {Name: "b", NetworkName: "default"}}
	out, doc, err := planGuestNetwork(in, func() (string, error) {
		t.Fatal("no MAC is chosen for a VM without IP settings")
		return "", nil
	})
	require.NoError(t, err)
	assert.Empty(t, doc, "no network-config: cloud-init's fallback as before")
	assert.Equal(t, in, out)
	assert.Empty(t, out[0].MacAddress, "libvirt still picks the MACs")

	out, doc, err = planGuestNetwork(nil, seqMACs())
	require.NoError(t, err)
	assert.Empty(t, doc)
	assert.Nil(t, out)
}

func TestPlanGuestNetwork_StaticAndDHCPMatchedByMAC(t *testing.T) {
	in := []contracts.NetworkAttachment{
		{Name: "lan", Bridge: "br0", StaticIP: "192.0.2.10", Prefix: 24, Gateway: "192.0.2.1", DNS: "192.0.2.53, 192.0.2.54"},
		{Name: "mgmt", NetworkName: "default"},
		{Name: "own-mac", Bridge: "br1", MacAddress: "52-54-00-AA-BB-CC", DNS: "192.0.2.53"},
	}
	out, doc, err := planGuestNetwork(in, seqMACs())
	require.NoError(t, err)
	require.Len(t, out, 3)
	assert.Empty(t, in[0].MacAddress, "the caller's attachments are not changed")
	assert.Equal(t, "52:54:00:00:00:01", out[0].MacAddress)
	assert.Equal(t, "52:54:00:00:00:02", out[1].MacAddress)
	assert.Equal(t, "52:54:00:aa:bb:cc", out[2].MacAddress, "an attachment's own MAC is kept, normalised")
	assert.Equal(t, "br0", out[0].Bridge)

	assert.Equal(t, nocloudnet.Network{Version: 2, Ethernets: map[string]nocloudnet.Ethernet{
		"eth0": {Match: nocloudnet.Match{MACAddress: "52:54:00:00:00:01"}, SetName: "eth0", Addresses: []string{"192.0.2.10/24"},
			Routes:      []nocloudnet.Route{{To: "0.0.0.0/0", Via: "192.0.2.1"}},
			Nameservers: &nocloudnet.Nameservers{Addresses: []string{"192.0.2.53", "192.0.2.54"}}},
		"eth1": {Match: nocloudnet.Match{MACAddress: "52:54:00:00:00:02"}, SetName: "eth1", DHCP4: true, DHCP6: true},
		"eth2": {Match: nocloudnet.Match{MACAddress: "52:54:00:aa:bb:cc"}, SetName: "eth2", DHCP4: true, DHCP6: true,
			Nameservers: &nocloudnet.Nameservers{Addresses: []string{"192.0.2.53"}}},
	}}, parseNetworkConfig(t, doc))

	// The domain XML carries exactly the MACs the network-config matches.
	xml := (&Provider{}).generateNetworkInterfacesXMLFor(out, false)
	for _, mac := range []string{"52:54:00:00:00:01", "52:54:00:00:00:02", "52:54:00:aa:bb:cc"} {
		assert.Contains(t, xml, "<mac address='"+mac+"'/>")
	}
}

func TestPlanGuestNetwork_IPv6AndDNSOnly(t *testing.T) {
	out, doc, err := planGuestNetwork([]contracts.NetworkAttachment{
		{StaticIP: "2001:db8::10/64", Gateway: "2001:db8::1"},
	}, seqMACs())
	require.NoError(t, err)
	n := parseNetworkConfig(t, doc)
	assert.Equal(t, []string{"2001:db8::10/64"}, n.Ethernets["eth0"].Addresses)
	assert.Equal(t, []nocloudnet.Route{{To: "::/0", Via: "2001:db8::1"}}, n.Ethernets["eth0"].Routes)
	assert.Equal(t, "52:54:00:00:00:01", out[0].MacAddress)

	_, doc, err = planGuestNetwork([]contracts.NetworkAttachment{{DNS: "192.0.2.53"}}, seqMACs())
	require.NoError(t, err)
	eth := parseNetworkConfig(t, doc).Ethernets["eth0"]
	assert.True(t, eth.DHCP4, "dns alone: DHCP with those servers")
	assert.True(t, eth.DHCP6, "DHCPv6 too, as the default meta-data asks for")
	assert.Equal(t, []string{"192.0.2.53"}, eth.Nameservers.Addresses)
}

func TestPlanGuestNetwork_RefusesWhatItCannotApply(t *testing.T) {
	for _, tc := range []struct {
		name string
		nets []contracts.NetworkAttachment
		msg  string
	}{
		{"not an address", []contracts.NetworkAttachment{{StaticIP: "10.0.0.300", Prefix: 24}}, fmt.Sprintf(nocloudnet.StaticIPInvalidMessage, 0)},
		{"loopback", []contracts.NetworkAttachment{{StaticIP: "127.0.0.5", Prefix: 8}}, fmt.Sprintf(nocloudnet.StaticIPInvalidMessage, 0)},
		{"no prefix", []contracts.NetworkAttachment{{}, {StaticIP: "192.0.2.10"}}, fmt.Sprintf(nocloudnet.PrefixInvalidMessage, 1)},
		{"gateway of the other family", []contracts.NetworkAttachment{{StaticIP: "192.0.2.10", Prefix: 24, Gateway: "2001:db8::1"}},
			fmt.Sprintf(nocloudnet.GatewayInvalidMessage, 0)},
		{"dns hostname", []contracts.NetworkAttachment{{StaticIP: "192.0.2.10", Prefix: 24, DNS: "ns1.example.org"}},
			fmt.Sprintf(nocloudnet.DNSInvalidMessage, 0)},
		{"gateway without address", []contracts.NetworkAttachment{{Gateway: "192.0.2.1"}}, fmt.Sprintf(networkIPSettingsWithoutAddressMessage, 0)},
		{"prefix without address", []contracts.NetworkAttachment{{Prefix: 24}}, fmt.Sprintf(networkIPSettingsWithoutAddressMessage, 0)},
		{"bad MAC", []contracts.NetworkAttachment{{StaticIP: "192.0.2.10", Prefix: 24, MacAddress: "01:00:5e:00:00:01"}},
			fmt.Sprintf(networkMACInvalidMessage, 0)},
		{"duplicate MAC", []contracts.NetworkAttachment{
			{StaticIP: "192.0.2.10", Prefix: 24, MacAddress: "52:54:00:aa:bb:cc"}, {MacAddress: "52:54:00:AA:BB:CC"}},
			fmt.Sprintf(networkMACDuplicateMessage, 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := planGuestNetwork(tc.nets, seqMACs())
			require.Error(t, err)
			assert.True(t, contracts.IsInvalidSpec(err), "%v", err)
			assert.Contains(t, err.Error(), tc.msg)
			assert.Equal(t, err, validateGuestNetworks(tc.nets), "Create refuses it up front with the same error")
			st, _ := status.FromError(createRPCError(err))
			assert.Equal(t, codes.InvalidArgument, st.Code())
			for _, n := range tc.nets {
				for _, v := range []string{n.StaticIP, n.Gateway, n.DNS} {
					if v != "" {
						assert.NotContains(t, err.Error(), v, "the message never echoes the value")
					}
				}
			}
		})
	}
}

func TestPlanGuestNetwork_DrawsAnUnusedMAC(t *testing.T) {
	draws := []string{"52:54:00:aa:bb:cc", "52:54:00:00:00:09", "52:54:00:00:00:09", "52:54:00:00:00:0a"}
	next := func() (string, error) {
		mac := draws[0]
		draws = draws[1:]
		return mac, nil
	}
	out, _, err := planGuestNetwork([]contracts.NetworkAttachment{
		{StaticIP: "192.0.2.10", Prefix: 24, MacAddress: "52:54:00:aa:bb:cc"}, {}, {},
	}, next)
	require.NoError(t, err)
	assert.Equal(t, "52:54:00:aa:bb:cc", out[0].MacAddress)
	assert.Equal(t, "52:54:00:00:00:09", out[1].MacAddress, "a MAC another NIC has is drawn again")
	assert.Equal(t, "52:54:00:00:00:0a", out[2].MacAddress, "and so is one an earlier draw gave")
	assert.Empty(t, draws)

	// One more NIC than unused draws: an error, not a duplicate MAC.
	_, _, err = planGuestNetwork([]contracts.NetworkAttachment{{StaticIP: "192.0.2.10", Prefix: 24}, {}},
		func() (string, error) { return "52:54:00:00:00:01", nil })
	require.Error(t, err)
	assert.False(t, contracts.IsInvalidSpec(err))
}

func TestCloneNetworkConfig(t *testing.T) {
	_, rendered, err := planGuestNetwork([]contracts.NetworkAttachment{{StaticIP: "192.0.2.10", Prefix: 24}, {}}, seqMACs())
	require.NoError(t, err)
	cloneXML := `<domain><devices><interface type='bridge'><mac address='52:54:00:12:34:56'/></interface>` +
		`<interface type='network'><mac address="52:54:00:65:43:21"/></interface></devices></domain>`

	out, replaced, err := cloneNetworkConfig(rendered, cloneXML)
	require.NoError(t, err)
	assert.True(t, replaced)
	assert.NotContains(t, out, "192.0.2.10", "never the source's address")
	assert.Equal(t, map[string]nocloudnet.Ethernet{
		"eth0": {Match: nocloudnet.Match{MACAddress: "52:54:00:12:34:56"}, SetName: "eth0", DHCP4: true, DHCP6: true},
		"eth1": {Match: nocloudnet.Match{MACAddress: "52:54:00:65:43:21"}, SetName: "eth1", DHCP4: true, DHCP6: true},
	}, parseNetworkConfig(t, out).Ethernets, "DHCP on the clone's own MACs")

	out, replaced, err = cloneNetworkConfig(rendered, "<domain/>")
	require.NoError(t, err)
	assert.True(t, replaced)
	assert.Empty(t, out, "no interface: no network-config")

	own := "version: 2\nethernets:\n  eth0:\n    addresses: [198.51.100.7/24]\n"
	out, replaced, err = cloneNetworkConfig(own, cloneXML)
	require.NoError(t, err)
	assert.False(t, replaced)
	assert.Equal(t, own, out, "a network-config VirtRigaud did not render is kept")

	out, replaced, err = cloneNetworkConfig("", cloneXML)
	require.NoError(t, err)
	assert.False(t, replaced)
	assert.Empty(t, out)
}

// staticNetworks are a static NIC and a DHCP NIC.
var staticNetworks = []contracts.NetworkAttachment{
	{Name: "lan", Bridge: "br0", StaticIP: "192.0.2.10", Prefix: 24, Gateway: "192.0.2.1", DNS: "192.0.2.53"},
	{Name: "nat", NetworkName: "default"},
}

// requireSeedNetworkMatchesDomain checks that domain's seed carries a
// network-config whose MACs are the interfaces of its definition, in order,
// and returns it.
func (c *createHost) requireSeedNetworkMatchesDomain(domain string) nocloudnet.Network {
	c.t.Helper()
	files := c.seedFiles(c.seedOf(domain))
	require.Contains(c.t, files, seedFileNetworkConfig, "the seed carries a network-config")
	n := parseNetworkConfig(c.t, files[seedFileNetworkConfig])
	macs := reMACAddressValue.FindAllStringSubmatch(c.domainXML(domain), -1)
	require.Len(c.t, macs, len(n.Ethernets), "one MAC in the definition per network-config entry")
	for i, m := range macs {
		assert.Equal(c.t, m[1]+m[2], n.Ethernets[fmt.Sprintf("eth%d", i)].Match.MACAddress, "interface %d", i)
	}
	return n
}

func TestCreate_StaticIPReachesTheSeed(t *testing.T) {
	for _, tc := range []struct {
		name     string
		userData bool
	}{{"with user-data", true}, {"default user-data", false}} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCreateHost(t)
			req := c.createReq(ownerTeamA, c.file(c.images, "ubuntu.qcow2"))
			if !tc.userData {
				req.UserData = nil
			}
			req.Networks = staticNetworks
			_, err := c.p.Create(context.Background(), req)
			require.NoError(t, err)

			n := c.requireSeedNetworkMatchesDomain("team-a.web")
			assert.Equal(t, []string{"192.0.2.10/24"}, n.Ethernets["eth0"].Addresses)
			assert.Equal(t, []nocloudnet.Route{{To: "0.0.0.0/0", Via: "192.0.2.1"}}, n.Ethernets["eth0"].Routes)
			assert.Equal(t, []string{"192.0.2.53"}, n.Ethernets["eth0"].Nameservers.Addresses)
			assert.True(t, n.Ethernets["eth1"].DHCP4, "the NIC without a static IP is listed with DHCP")
			assert.True(t, n.Ethernets["eth1"].DHCP6, "with DHCPv6, as the default meta-data asks for")
			assert.False(t, n.Ethernets["eth0"].DHCP6, "a static NIC gets no DHCPv6")
			assert.Empty(t, staticNetworks[0].MacAddress, "the request is not changed")

			files := c.seedFiles(c.seedOf("team-a.web"))
			if tc.userData {
				assert.Equal(t, req.UserData.CloudInitData, files[seedFileUserData], "the user-data is written as it is")
			}
		})
	}
}

func TestCreate_NoIPSettingsNoNetworkConfig(t *testing.T) {
	c := newCreateHost(t)
	req := c.createReq(ownerTeamA, c.file(c.images, "ubuntu.qcow2"))
	req.Networks = []contracts.NetworkAttachment{{Name: "lan", Bridge: "br0"}}
	_, err := c.p.Create(context.Background(), req)
	require.NoError(t, err)
	assert.NotContains(t, c.seedFiles(c.seedOf("team-a.web")), seedFileNetworkConfig, "as before: cloud-init's fallback")
	assert.NotContains(t, c.domainXML("team-a.web"), "<mac ", "as before: libvirt picks the MAC")
}

func TestCreate_InvalidIPSettingsRefusedBeforeTheHost(t *testing.T) {
	c := newCreateHost(t)
	req := c.createReq(ownerTeamA, c.file(c.images, "ubuntu.qcow2"))
	req.Networks = []contracts.NetworkAttachment{{Name: "lan", StaticIP: "192.0.2.10"}}
	_, err := c.p.Create(context.Background(), req)
	require.Error(t, err)
	assert.True(t, contracts.IsInvalidSpec(err), "%v", err)
	assert.Contains(t, err.Error(), fmt.Sprintf(nocloudnet.PrefixInvalidMessage, 0))
	for _, call := range c.virshCalls("h1") {
		assert.True(t, strings.HasPrefix(call, "list"), "only the existing-domain check runs on the host: %q", call)
	}
	assert.Empty(t, c.stagingEntries(), "no seed, no staged definition")
	assert.NoFileExists(t, filepath.Join(c.images, "team-a.web-disk.qcow2"), "no disk")
}

// TestCreate_ResentCreateOfDefinedDomainRebinds: a create re-sent after its
// domain was defined (the status.id write lost) binds the VM's own domain,
// even when its IP settings would now be refused: on the single-host path the
// settings are checked after the existing-domain check.
func TestCreate_ResentCreateOfDefinedDomainRebinds(t *testing.T) {
	c := newCreateHost(t)
	ctx := context.Background()
	req := c.createReq(ownerTeamA, c.file(c.images, "ubuntu.qcow2"))
	req.Networks = staticNetworks
	first, err := c.p.Create(ctx, req)
	require.NoError(t, err)
	seed := c.seedOf("team-a.web")

	req.Networks = []contracts.NetworkAttachment{{Name: "lan", StaticIP: "192.0.2.10"}}
	again, err := c.p.Create(ctx, req)
	require.NoError(t, err, "the VM's own domain is bound, not refused")
	assert.Equal(t, first.ID, again.ID)
	assert.Equal(t, seed, c.seedOf("team-a.web"), "no second seed")

	other := c.createReq(ownerTeamB, c.file(c.images, "ubuntu.qcow2"))
	other.Networks = req.Networks
	_, err = c.p.Create(ctx, other)
	require.Error(t, err)
	assert.True(t, contracts.IsInvalidSpec(err), "a new domain still gets the refusal: %v", err)
}

func TestCreate_DefaultSeedFailureWithStaticIPFailsTheCreate(t *testing.T) {
	c := newCreateHost(t)
	require.NoError(t, os.WriteFile(filepath.Join(c.root, "fail-genisoimage"), nil, 0o600))
	req := c.createReq(ownerTeamA, c.file(c.images, "ubuntu.qcow2"))
	req.UserData = nil
	req.Networks = staticNetworks
	_, err := c.p.Create(context.Background(), req)
	require.Error(t, err, "a VM without its static IP would come up on another address")
	assert.True(t, contracts.IsRetryable(err), "%v", err)
	assert.Empty(t, c.seedEntries())

	// Without IP settings the default seed stays best-effort, as before.
	req.Networks = nil
	_, err = c.p.Create(context.Background(), req)
	require.NoError(t, err)
}

func TestSingleHostClone_DoesNotCopyTheSourcesStaticAddress(t *testing.T) {
	c := newCreateHost(t)
	ctx := context.Background()
	req := c.createReq(ownerTeamA, c.file(c.images, "ubuntu.qcow2"))
	req.Networks = staticNetworks
	_, err := c.p.Create(ctx, req)
	require.NoError(t, err)
	src := c.requireSeedNetworkMatchesDomain("team-a.web")

	_, err = c.p.Clone(ctx, r26CloneReq(""))
	require.NoError(t, err)
	clone := c.requireSeedNetworkMatchesDomain("team-a.web-copy")
	require.Len(t, clone.Ethernets, 2)
	for name, eth := range clone.Ethernets {
		assert.True(t, eth.DHCP4, "%s: DHCP on the clone", name)
		assert.True(t, eth.DHCP6, "%s: DHCPv6 on the clone", name)
		assert.Empty(t, eth.Addresses, "%s: never the source's address", name)
		assert.NotEqual(t, src.Ethernets[name].Match.MACAddress, eth.Match.MACAddress, "%s: the clone's own MAC", name)
	}
}

// TestCreate_Clustered_StaticIPReachesTheSeed: the routed create (clustered
// provider, target host host-a) plans the same network-config, and refuses
// invalid settings before any host is leased.
func TestCreate_Clustered_StaticIPReachesTheSeed(t *testing.T) {
	c := newCreateHost(t)
	c.host("host-a")
	c.host("host-b")
	p, _, _ := routedCluster(t)
	p.imageDirs = []string{c.images}
	p.hostStagingDir, p.hostSeedDir = c.staging, c.staging

	req := c.createReq(ownerTeamA, c.file(c.images, "ubuntu.qcow2"))
	req.TargetHostID = "host-a"
	req.Networks = []contracts.NetworkAttachment{{Name: "lan", Bridge: "br0", StaticIP: "192.0.2.10", Gateway: "192.0.2.1"}}
	_, err := p.Create(context.Background(), req)
	require.Error(t, err)
	assert.True(t, contracts.IsInvalidSpec(err), "%v", err)
	assert.Empty(t, c.virshCalls("host-a"), "refused before the host is touched")
	assert.Empty(t, c.virshCalls("host-b"))

	req.Networks = staticNetworks
	_, err = p.Create(context.Background(), req)
	require.NoError(t, err)
	n := c.requireSeedNetworkMatchesDomain("team-a.web")
	assert.Equal(t, []string{"192.0.2.10/24"}, n.Ethernets["eth0"].Addresses)
	assert.True(t, n.Ethernets["eth1"].DHCP4)
}
