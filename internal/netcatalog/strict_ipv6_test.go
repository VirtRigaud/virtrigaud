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
	"k8s.io/utils/ptr"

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

// macOnlyEntry is a MACOnly Access entry granted to namespaces labelled
// team=a.
func macOnlyEntry(name string, vlan int32) infrav1beta1.PoolNetworkRef {
	e := accessEntry(name, vlan, 1500, infrav1beta1.NetworkAntiSpoofMACOnly)
	e.ConsumerNamespaceSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"team": "a"}}
	return e
}

// untagged is e moved to the untagged segment of physical network "lab".
func untagged(e infrav1beta1.PoolNetworkRef) infrav1beta1.PoolNetworkRef {
	e.PhysicalNetwork = "lab"
	e.Segmentation = &infrav1beta1.NetworkSegmentation{Mode: infrav1beta1.NetworkSegmentationUntagged}
	return e
}

// The tenant boundary is the layer 2 segment: every entry on the same
// physical network and segmentation as a Strict entry with IPv6 prefixes
// (that entry included), or on a segment that mixes antiSpoof modes, is
// usable only by VMs of the HostPool's own namespace. A VM of another namespace that the entry's
// selector selects is refused (StrictIPv6SingleNamespace, also once placed:
// it keeps running and is not started again), one the selector does not
// select keeps the ordinary NotGranted / GrantRevoked, and entries on other
// segments are shared as before.
func TestResolve_StrictIPv6SingleNamespace(t *testing.T) {
	dual := strictEntry("dual", 150, []string{"192.0.2.0/24"}, []string{"2001:db8:150::/64"})
	v6 := strictEntry("v6", 151, nil, []string{"2001:db8:151::/64"})
	v4 := strictEntry("v4", 152, []string{"198.51.100.0/24"}, nil)
	everyone := strictEntry("everyone", 153, nil, []string{"2001:db8:153::/64"})
	everyone.ConsumerNamespaceSelector = &metav1.LabelSelector{}
	// On dual's segment (VLAN 150): an IPv4-only Strict entry with another
	// MTU and a MACOnly entry, both shared.
	sibV4 := strictEntry("sib-v4", 150, []string{"203.0.113.0/24"}, nil)
	sibV4.MTU = ptr.To[int32](1500)
	sibMAC := macOnlyEntry("sib-mac", 150)
	// Another segment of the same physical network, and another VLAN: shared.
	mac := macOnlyEntry("mac", 154)
	// The untagged scenario: "infra-v6" (Strict, IPv6, no selector) and
	// "tenant-v4" (Strict, IPv4 only, granted to every namespace) on the
	// untagged segment of "lab".
	infraV6 := untagged(strictEntry("infra-v6", 1, nil, []string{"2001:db8:1::/64"}))
	infraV6.ConsumerNamespaceSelector = nil
	tenantV4 := untagged(strictEntry("tenant-v4", 1, []string{"192.0.2.0/24"}, nil))
	tenantV4.ConsumerNamespaceSelector = &metav1.LabelSelector{}
	// The gratuitous-ARP scenario: an IPv4-only Strict entry and a MACOnly
	// entry on one segment (VLAN 160), both shared. A VM of the MACOnly entry
	// is checked for no IP address and could take over the Strict VMs'
	// addresses (or the gateway's) by gratuitous ARP.
	arpStrict := strictEntry("arp-strict", 160, []string{"192.0.2.0/24"}, nil)
	arpMAC := macOnlyEntry("arp-mac", 160)
	// Segments whose entries are all of one mode: two IPv4-only Strict
	// entries (VLAN 161), two MACOnly entries (VLAN 162).
	pairV4a := strictEntry("pair-v4a", 161, []string{"198.51.100.0/25"}, nil)
	pairV4b := strictEntry("pair-v4b", 161, []string{"198.51.100.128/25"}, nil)
	pairMACa, pairMACb := macOnlyEntry("pair-maca", 162), macOnlyEntry("pair-macb", 162)
	entries := []infrav1beta1.PoolNetworkRef{dual, v6, v4, everyone, sibV4, sibMAC, mac, infraV6, tenantV4,
		arpStrict, arpMAC, pairV4a, pairV4b, pairMACa, pairMACb}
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
			k8s.ReasonNetworkSegmentSingleNamespace},
		{"second namespace, IPv6-only entry", Request{Networks: entries, Grant: teamA, NICs: []NIC{nic("eth0", "v6")}},
			k8s.ReasonNetworkSegmentSingleNamespace},
		{"second namespace, entry granted to every namespace", Request{Networks: entries, Grant: teamB,
			NICs: []NIC{nic("eth0", "everyone")}}, k8s.ReasonNetworkSegmentSingleNamespace},
		{"second namespace, already placed", Request{Networks: entries, Grant: teamA, NICs: []NIC{nic("eth0", "dual")},
			Placed: true, Recorded: recorded(&dual)}, k8s.ReasonNetworkSegmentSingleNamespace},
		{"second namespace, IPv4-only Strict sibling on the segment", Request{Networks: entries, Grant: teamA,
			NICs: []NIC{nic("eth0", "sib-v4")}}, k8s.ReasonNetworkSegmentSingleNamespace},
		{"second namespace, MACOnly sibling on the segment", Request{Networks: entries, Grant: teamA,
			NICs: []NIC{nic("eth0", "sib-mac")}}, k8s.ReasonNetworkSegmentSingleNamespace},
		{"second namespace, MACOnly sibling, placed", Request{Networks: entries, Grant: teamA,
			NICs: []NIC{nic("eth0", "sib-mac")}, Placed: true, Recorded: recorded(&sibMAC)}, k8s.ReasonNetworkSegmentSingleNamespace},
		{"second namespace, untagged IPv4-only sibling of the HostPool's Strict IPv6 entry", Request{Networks: entries,
			Grant: teamB, NICs: []NIC{nic("eth0", "tenant-v4")}}, k8s.ReasonNetworkSegmentSingleNamespace},
		{"second namespace, not selected", Request{Networks: entries, Grant: teamB, NICs: []NIC{nic("eth0", "dual")}},
			k8s.ReasonNetworkNotGranted},
		{"second namespace, not selected, placed", Request{Networks: entries, Grant: teamB, NICs: []NIC{nic("eth0", "sib-mac")},
			Placed: true, Recorded: recorded(&sibMAC)}, k8s.ReasonNetworkGrantRevoked},
		{"the HostPool's namespace, dual-stack entry", Request{Networks: entries, Grant: own, NICs: []NIC{nic("eth0", "dual")}},
			k8s.ReasonNetworkAuthorized},
		{"the HostPool's namespace, placed", Request{Networks: entries, Grant: own, NICs: []NIC{nic("eth0", "v6")},
			Placed: true, Recorded: recorded(&v6)}, k8s.ReasonNetworkAuthorized},
		{"the HostPool's namespace, MACOnly sibling", Request{Networks: entries, Grant: own, NICs: []NIC{nic("eth0", "sib-mac")}},
			k8s.ReasonNetworkAuthorized},
		{"second namespace, IPv4-only Strict entry on its own segment", Request{Networks: entries, Grant: teamA,
			NICs: []NIC{nic("eth0", "v4")}}, k8s.ReasonNetworkAuthorized},
		{"second namespace, IPv4-only Strict entry on its own segment, placed", Request{Networks: entries, Grant: teamA,
			NICs: []NIC{nic("eth0", "v4")}, Placed: true, Recorded: recorded(&v4)}, k8s.ReasonNetworkAuthorized},
		{"second namespace, MACOnly entry on its own segment", Request{Networks: entries, Grant: teamA,
			NICs: []NIC{nic("eth0", "mac")}}, k8s.ReasonNetworkAuthorized},
		{"gratuitous ARP: second namespace, MACOnly entry next to a Strict IPv4 one", Request{Networks: entries,
			Grant: teamA, NICs: []NIC{nic("eth0", "arp-mac")}}, k8s.ReasonNetworkSegmentSingleNamespace},
		{"gratuitous ARP: second namespace, Strict IPv4 entry next to a MACOnly one", Request{Networks: entries,
			Grant: teamA, NICs: []NIC{nic("eth0", "arp-strict")}}, k8s.ReasonNetworkSegmentSingleNamespace},
		{"gratuitous ARP: second namespace, MACOnly entry, placed", Request{Networks: entries, Grant: teamA,
			NICs: []NIC{nic("eth0", "arp-mac")}, Placed: true, Recorded: recorded(&arpMAC)}, k8s.ReasonNetworkSegmentSingleNamespace},
		{"gratuitous ARP: the HostPool's namespace", Request{Networks: entries, Grant: own,
			NICs: []NIC{nic("eth0", "arp-mac"), nic("eth1", "arp-strict")}}, k8s.ReasonNetworkAuthorized},
		{"second namespace, two IPv4-only Strict entries on one segment", Request{Networks: entries, Grant: teamA,
			NICs: []NIC{nic("eth0", "pair-v4a")}}, k8s.ReasonNetworkAuthorized},
		{"second namespace, two MACOnly entries on one segment (no inter-tenant protection, not refused)",
			Request{Networks: entries, Grant: teamA, NICs: []NIC{nic("eth0", "pair-macb")}}, k8s.ReasonNetworkAuthorized},
		{"second namespace, one NIC on each", Request{Networks: entries, Grant: teamA,
			NICs: []NIC{nic("eth0", "v4"), nic("eth1", "dual")}}, k8s.ReasonNetworkSegmentSingleNamespace},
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
			// The message names only the VM's own entries: never a
			// namespace, the physical network or a sibling entry.
			leaks := []string{poolNS, tenantNS, "datacenter"}
			for _, e := range entries {
				own := false
				for _, n := range tc.req.NICs {
					own = own || n.Attachment.Spec.Network.CloudHypervisor.CatalogEntry == e.Name
				}
				if !own {
					leaks = append(leaks, `"`+e.Name+`"`)
				}
			}
			for _, leak := range leaks {
				if strings.Contains(d.Message, leak) {
					t.Fatalf("message %q names %s", d.Message, leak)
				}
			}
			if tc.reason == k8s.ReasonNetworkSegmentSingleNamespace {
				if !strings.Contains(d.Message, "segment") || !strings.Contains(d.Message, "antiSpoof") {
					t.Fatalf("message %q does not say why", d.Message)
				}
				if tc.req.Placed != strings.Contains(d.Message, "keeps running") {
					t.Fatalf("message %q (placed %v)", d.Message, tc.req.Placed)
				}
			}
		})
	}
}

// Granted (also read by the VMNetworkAttachment status) never grants an
// entry of an unsharable segment to another namespace, whatever its
// selector; SelectorGrants still reports what the selector selects.
func TestGranted_StrictIPv6Segment(t *testing.T) {
	dual := strictEntry("dual", 150, []string{"192.0.2.0/24"}, []string{"2001:db8:150::/64"})
	sib := macOnlyEntry("sib", 150)
	v4 := strictEntry("v4", 152, []string{"198.51.100.0/24"}, nil)
	networks := []infrav1beta1.PoolNetworkRef{dual, sib, v4}
	teamA := tenantGrant(map[string]string{"team": "a"})
	own := Grant{PoolNamespace: poolNS, Namespace: poolNS}
	if Granted(networks, &dual, teamA) || !SelectorGrants(&dual, teamA) {
		t.Fatal("a Strict IPv6 entry is granted to another namespace")
	}
	if Granted(networks, &sib, teamA) || !SelectorGrants(&sib, teamA) {
		t.Fatal("a MACOnly entry on a Strict IPv6 segment is granted to another namespace")
	}
	if !Granted(networks, &dual, own) || !Granted(networks, &sib, own) || !Granted(networks, &v4, teamA) {
		t.Fatal("the HostPool's namespace, or an entry on another segment, is not granted")
	}
	// Without the Strict IPv6 entry (or with an empty ipv6 policy) the
	// sibling is shared again.
	if !Granted([]infrav1beta1.PoolNetworkRef{sib, v4}, &sib, teamA) {
		t.Fatal("a MACOnly entry on a segment without Strict IPv6 is not granted")
	}
	// With an empty ipv6 policy the Strict entry is IPv4-only, but the
	// segment still mixes Strict and MACOnly: not shared (gratuitous ARP from
	// the MACOnly NICs). Two IPv4-only Strict entries are.
	dual.IPv6 = &infrav1beta1.CatalogAddressPolicy{}
	if Granted([]infrav1beta1.PoolNetworkRef{dual, sib}, &dual, teamA) || Granted([]infrav1beta1.PoolNetworkRef{dual, sib}, &sib, teamA) {
		t.Fatal("a segment mixing Strict and MACOnly is shared")
	}
	sibV4 := strictEntry("sib-v4", 150, []string{"203.0.113.0/24"}, nil)
	if !Granted([]infrav1beta1.PoolNetworkRef{dual, sibV4}, &dual, teamA) || !Granted([]infrav1beta1.PoolNetworkRef{dual, sibV4}, &sibV4, teamA) {
		t.Fatal("a segment of IPv4-only Strict entries is not shared")
	}
}
