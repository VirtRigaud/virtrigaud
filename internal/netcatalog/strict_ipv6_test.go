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

package netcatalog

import (
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	infrav1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/k8s"
)

// strictEntry is a Strict Access entry granted to namespaces labelled
// team=a, with the given IPv4 and IPv6 prefixes.
func strictEntry(name string, vlan int32, v4, v6 []string) infrav1beta1.PoolNetworkRef {
	e := accessEntry(name, vlan, 9000, infrav1beta1.NetworkAntiSpoofStrict)
	e.ConsumerNamespaceSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"team": "a"}}
	e.IPv4, e.IPv6 = nil, nil
	if len(v4) > 0 {
		e.IPv4 = &infrav1beta1.CatalogAddressPolicy{Prefixes: v4}
	}
	if len(v6) > 0 {
		e.IPv6 = &infrav1beta1.CatalogAddressPolicy{Prefixes: v6}
	}
	return e
}

// A Strict entry with IPv6 prefixes is usable only by VMs of the HostPool's
// own namespace: Strict does not bind IPv6 link-local addresses to the NIC.
// A VM of another namespace that the entry's selector selects is refused
// (StrictIPv6SingleNamespace, also once placed: it keeps running and is not
// started again), one the selector does not select keeps the ordinary
// NotGranted / GrantRevoked, and an IPv4-only Strict entry is shared as
// before.
func TestResolve_StrictIPv6SingleNamespace(t *testing.T) {
	dual := strictEntry("dual", 150, []string{"192.0.2.0/24"}, []string{"2001:db8:150::/64"})
	v6 := strictEntry("v6", 151, nil, []string{"2001:db8:151::/64"})
	v4 := strictEntry("v4", 152, []string{"198.51.100.0/24"}, nil)
	everyone := strictEntry("everyone", 153, nil, []string{"2001:db8:153::/64"})
	everyone.ConsumerNamespaceSelector = &metav1.LabelSelector{}
	entries := []infrav1beta1.PoolNetworkRef{dual, v6, v4, everyone}
	teamA := tenantGrant(map[string]string{"team": "a"})
	teamB := tenantGrant(map[string]string{"team": "b"})
	own := Grant{PoolNamespace: poolNS, Namespace: poolNS}
	recorded := func(e *infrav1beta1.PoolNetworkRef) []infrav1beta1.VMNetworkInterfaceStatus {
		return []infrav1beta1.VMNetworkInterfaceStatus{{Name: "eth0", CatalogEntry: e.Name, EntryIdentity: IdentityOf(e).Digest()}}
	}
	cases := []struct {
		name   string
		req    Request
		reason string
	}{
		{"second namespace, dual-stack entry", Request{Networks: entries, Grant: teamA, NICs: []NIC{nic("eth0", "dual")}},
			k8s.ReasonNetworkStrictIPv6SingleNamespace},
		{"second namespace, IPv6-only entry", Request{Networks: entries, Grant: teamA, NICs: []NIC{nic("eth0", "v6")}},
			k8s.ReasonNetworkStrictIPv6SingleNamespace},
		{"second namespace, entry granted to every namespace", Request{Networks: entries, Grant: teamB,
			NICs: []NIC{nic("eth0", "everyone")}}, k8s.ReasonNetworkStrictIPv6SingleNamespace},
		{"second namespace, already placed", Request{Networks: entries, Grant: teamA, NICs: []NIC{nic("eth0", "dual")},
			Placed: true, Recorded: recorded(&dual)}, k8s.ReasonNetworkStrictIPv6SingleNamespace},
		{"second namespace, not selected", Request{Networks: entries, Grant: teamB, NICs: []NIC{nic("eth0", "dual")}},
			k8s.ReasonNetworkNotGranted},
		{"second namespace, not selected, placed", Request{Networks: entries, Grant: teamB, NICs: []NIC{nic("eth0", "dual")},
			Placed: true, Recorded: recorded(&dual)}, k8s.ReasonNetworkGrantRevoked},
		{"the HostPool's namespace, dual-stack entry", Request{Networks: entries, Grant: own, NICs: []NIC{nic("eth0", "dual")}},
			k8s.ReasonNetworkAuthorized},
		{"the HostPool's namespace, placed", Request{Networks: entries, Grant: own, NICs: []NIC{nic("eth0", "v6")},
			Placed: true, Recorded: recorded(&v6)}, k8s.ReasonNetworkAuthorized},
		{"second namespace, IPv4-only Strict entry", Request{Networks: entries, Grant: teamA, NICs: []NIC{nic("eth0", "v4")}},
			k8s.ReasonNetworkAuthorized},
		{"second namespace, IPv4-only Strict entry, placed", Request{Networks: entries, Grant: teamA,
			NICs: []NIC{nic("eth0", "v4")}, Placed: true, Recorded: recorded(&v4)}, k8s.ReasonNetworkAuthorized},
		{"second namespace, one NIC on each", Request{Networks: entries, Grant: teamA,
			NICs: []NIC{nic("eth0", "v4"), nic("eth1", "dual")}}, k8s.ReasonNetworkStrictIPv6SingleNamespace},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := Resolve(tc.req)
			if d.Reason != tc.reason {
				t.Fatalf("reason = %q (%s), want %q", d.Reason, d.Message, tc.reason)
			}
			if !d.Authorized() && (len(d.NICs) != 0 || len(d.Record) != 0) {
				t.Fatal("a refusal carries NICs or a record")
			}
			if strings.Contains(d.Message, poolNS) || strings.Contains(d.Message, tenantNS) || strings.Contains(d.Message, "datacenter") {
				t.Fatalf("message %q names a namespace or the physical network", d.Message)
			}
			if tc.reason == k8s.ReasonNetworkStrictIPv6SingleNamespace {
				if !strings.Contains(d.Message, "link-local") {
					t.Fatalf("message %q does not say why", d.Message)
				}
				if tc.req.Placed != strings.Contains(d.Message, "keeps running") {
					t.Fatalf("message %q (placed %v)", d.Message, tc.req.Placed)
				}
			}
		})
	}
}

// Granted (also read by the VMNetworkAttachment status) never grants a
// Strict entry with IPv6 prefixes to another namespace, whatever its
// selector; SelectorGrants still reports what the selector selects.
func TestGranted_StrictIPv6(t *testing.T) {
	dual := strictEntry("dual", 150, []string{"192.0.2.0/24"}, []string{"2001:db8:150::/64"})
	v4 := strictEntry("v4", 152, []string{"198.51.100.0/24"}, nil)
	teamA := tenantGrant(map[string]string{"team": "a"})
	own := Grant{PoolNamespace: poolNS, Namespace: poolNS}
	if Granted(&dual, teamA) || !SelectorGrants(&dual, teamA) {
		t.Fatal("a Strict IPv6 entry is granted to another namespace")
	}
	if !Granted(&dual, own) || !Granted(&v4, teamA) {
		t.Fatal("the HostPool's namespace, or an IPv4-only Strict entry, is not granted")
	}
	// An empty ipv6 policy is no IPv6 prefix.
	dual.IPv6 = &infrav1beta1.CatalogAddressPolicy{}
	if !Granted(&dual, teamA) {
		t.Fatal("a Strict entry with an empty ipv6 policy is not granted")
	}
}
