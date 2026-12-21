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

package nocloudnet

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"sigs.k8s.io/yaml"

	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
)

func TestParseIPSettings(t *testing.T) {
	cases := []struct {
		name    string
		in      contracts.NetworkAttachment
		want    IPSettings
		wantMsg string
	}{
		{name: "dhcp", in: contracts.NetworkAttachment{}, want: IPSettings{DHCP: true}},
		{name: "dhcp keeps dns, ignores prefix and gateway",
			in:   contracts.NetworkAttachment{DNS: " 192.0.2.53 ,,2001:db8::53", Prefix: 24, Gateway: "192.0.2.1"},
			want: IPSettings{DHCP: true, DNS: []string{"192.0.2.53", "2001:db8::53"}}},
		{name: "static ipv4", in: contracts.NetworkAttachment{StaticIP: "192.0.2.10", Prefix: 24, Gateway: "192.0.2.1", DNS: "192.0.2.53"},
			want: IPSettings{Address: "192.0.2.10/24", Gateway: "192.0.2.1", DNS: []string{"192.0.2.53"}}},
		{name: "static ipv4 in cidr form", in: contracts.NetworkAttachment{StaticIP: "192.0.2.10/26"},
			want: IPSettings{Address: "192.0.2.10/26"}},
		{name: "cidr form with an agreeing prefix", in: contracts.NetworkAttachment{StaticIP: "192.0.2.10/26", Prefix: 26},
			want: IPSettings{Address: "192.0.2.10/26"}},
		{name: "static ipv6", in: contracts.NetworkAttachment{StaticIP: "2001:DB8::10", Prefix: 64, Gateway: "2001:db8::1"},
			want: IPSettings{Address: "2001:db8::10/64", Gateway: "2001:db8::1"}},
		{name: "no prefix", in: contracts.NetworkAttachment{StaticIP: "192.0.2.10"}, wantMsg: PrefixInvalidMessage},
		{name: "ipv4 prefix too long", in: contracts.NetworkAttachment{StaticIP: "192.0.2.10", Prefix: 33}, wantMsg: PrefixInvalidMessage},
		{name: "cidr form with a disagreeing prefix", in: contracts.NetworkAttachment{StaticIP: "192.0.2.10/26", Prefix: 24},
			wantMsg: PrefixInvalidMessage},
		{name: "not an address", in: contracts.NetworkAttachment{StaticIP: "host.example", Prefix: 24}, wantMsg: StaticIPInvalidMessage},
		{name: "bad cidr", in: contracts.NetworkAttachment{StaticIP: "192.0.2.10/x"}, wantMsg: StaticIPInvalidMessage},
		{name: "loopback", in: contracts.NetworkAttachment{StaticIP: "127.0.0.1", Prefix: 8}, wantMsg: StaticIPInvalidMessage},
		{name: "unspecified", in: contracts.NetworkAttachment{StaticIP: "0.0.0.0", Prefix: 8}, wantMsg: StaticIPInvalidMessage},
		{name: "multicast", in: contracts.NetworkAttachment{StaticIP: "224.0.0.1", Prefix: 8}, wantMsg: StaticIPInvalidMessage},
		{name: "zoned", in: contracts.NetworkAttachment{StaticIP: "fe80::1%eth0", Prefix: 64}, wantMsg: StaticIPInvalidMessage},
		{name: "ipv4-mapped", in: contracts.NetworkAttachment{StaticIP: "::ffff:192.0.2.10", Prefix: 120}, wantMsg: StaticIPInvalidMessage},
		{name: "gateway of the other family", in: contracts.NetworkAttachment{StaticIP: "192.0.2.10", Prefix: 24, Gateway: "2001:db8::1"},
			wantMsg: GatewayInvalidMessage},
		{name: "gateway not an address", in: contracts.NetworkAttachment{StaticIP: "192.0.2.10", Prefix: 24, Gateway: "router"},
			wantMsg: GatewayInvalidMessage},
		{name: "dns hostname", in: contracts.NetworkAttachment{StaticIP: "192.0.2.10", Prefix: 24, DNS: "dns.example"},
			wantMsg: DNSInvalidMessage},
		{name: "dns space-separated", in: contracts.NetworkAttachment{DNS: "192.0.2.53 192.0.2.54"}, wantMsg: DNSInvalidMessage},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseIPSettings(3, &tc.in)
			if tc.wantMsg == "" {
				require.NoError(t, err)
				assert.Equal(t, tc.want, got)
				return
			}
			require.Error(t, err)
			assert.Equal(t, codes.InvalidArgument, status.Code(err))
			assert.Contains(t, err.Error(), fmt.Sprintf(tc.wantMsg, 3))
			for _, v := range []string{tc.in.StaticIP, tc.in.Gateway, tc.in.DNS} {
				if v != "" {
					assert.NotContains(t, err.Error(), v, "the message never echoes the value")
				}
			}
		})
	}
}

func TestRender(t *testing.T) {
	none, err := Render("# header\n", nil)
	require.NoError(t, err)
	assert.Nil(t, none, "no interface: no network-config")

	out, err := Render("# header\n", []Interface{
		{Name: "eth0", MAC: "52:54:00:00:00:01", Address: "192.0.2.10/24", Gateway: "192.0.2.1", DNS: []string{"192.0.2.53"}},
		{Name: "eth1", MAC: "52:54:00:00:00:02", Address: "2001:db8::10/64", Gateway: "2001:db8::1"},
		{Name: "eth2", MAC: "52:54:00:00:00:03", DHCP4: true, DHCP6: true},
		{Name: "eth3", MAC: "52:54:00:00:00:04", Address: "198.51.100.7/24"},
	})
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(string(out), "# header\nethernets:\n"), string(out))
	assert.Contains(t, string(out), "    dhcp4: true\n    dhcp6: true\n")

	var doc Network
	require.NoError(t, yaml.Unmarshal(out, &doc))
	assert.Equal(t, Network{Version: 2, Ethernets: map[string]Ethernet{
		"eth0": {Match: Match{MACAddress: "52:54:00:00:00:01"}, SetName: "eth0", Addresses: []string{"192.0.2.10/24"},
			Routes: []Route{{To: "0.0.0.0/0", Via: "192.0.2.1"}}, Nameservers: &Nameservers{Addresses: []string{"192.0.2.53"}}},
		"eth1": {Match: Match{MACAddress: "52:54:00:00:00:02"}, SetName: "eth1", Addresses: []string{"2001:db8::10/64"},
			Routes: []Route{{To: "::/0", Via: "2001:db8::1"}}},
		"eth2": {Match: Match{MACAddress: "52:54:00:00:00:03"}, SetName: "eth2", DHCP4: true, DHCP6: true},
		"eth3": {Match: Match{MACAddress: "52:54:00:00:00:04"}, SetName: "eth3", Addresses: []string{"198.51.100.7/24"}},
	}}, doc)

	// An all-digit MAC is quoted (it would read as a YAML 1.1 sexagesimal
	// number otherwise).
	plain, err := Render("", []Interface{{Name: "eth0", MAC: "52:54:00:00:00:01", DHCP4: true}})
	require.NoError(t, err)
	assert.Equal(t, "ethernets:\n  eth0:\n    dhcp4: true\n    match:\n      macaddress: \"52:54:00:00:00:01\"\n    set-name: eth0\nversion: 2\n",
		string(plain))
}
