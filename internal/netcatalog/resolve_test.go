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
	"reflect"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	infrav1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/k8s"
)

const (
	poolNS   = "provider-system"
	tenantNS = "tenant-a"
)

// grantedEntry is a MACOnly Access entry granted to namespaces labelled
// team=a, with an IPv4 policy.
func grantedEntry(name string, vlan int32) infrav1beta1.PoolNetworkRef {
	e := accessEntry(name, vlan, 9000, infrav1beta1.NetworkAntiSpoofMACOnly)
	e.ConsumerNamespaceSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"team": "a"}}
	e.IPv4 = &infrav1beta1.CatalogAddressPolicy{Prefixes: []string{"192.0.2.0/24"}, Reserved: []string{"192.0.2.1"}}
	e.IPv6 = &infrav1beta1.CatalogAddressPolicy{Prefixes: []string{"2001:db8::/64"}}
	return e
}

func attachment(entry string, mtu *int32) *infrav1beta1.VMNetworkAttachment {
	a := &infrav1beta1.VMNetworkAttachment{}
	if entry != "" {
		a.Spec.Network.CloudHypervisor = &infrav1beta1.CloudHypervisorNetworkConfig{CatalogEntry: entry, MTU: mtu}
	}
	return a
}

func nic(name, entry string) NIC {
	return NIC{Ref: infrav1beta1.VMNetworkRef{Name: name}, Attachment: attachment(entry, nil)}
}

func tenantGrant(labels map[string]string) Grant {
	return Grant{PoolNamespace: poolNS, Namespace: tenantNS, Labels: labels, NamespaceFound: true}
}

func TestGranted(t *testing.T) {
	sel := func(s *metav1.LabelSelector) *infrav1beta1.PoolNetworkRef {
		e := grantedEntry("prod", 120)
		e.ConsumerNamespaceSelector = s
		return &e
	}
	team := &metav1.LabelSelector{MatchLabels: map[string]string{"team": "a"}}
	bad := &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "team", Operator: "Bogus"}}}
	cases := []struct {
		name  string
		entry *infrav1beta1.PoolNetworkRef
		grant Grant
		want  bool
	}{
		{"own namespace, unset selector", sel(nil), Grant{PoolNamespace: poolNS, Namespace: poolNS}, true},
		{"other namespace, unset selector", sel(nil), tenantGrant(map[string]string{"team": "a"}), false},
		{"empty selector grants every namespace", sel(&metav1.LabelSelector{}), tenantGrant(nil), true},
		{"empty selector, namespace missing", sel(&metav1.LabelSelector{}), Grant{PoolNamespace: poolNS, Namespace: tenantNS}, false},
		{"matching labels", sel(team), tenantGrant(map[string]string{"team": "a"}), true},
		{"non-matching labels", sel(team), tenantGrant(map[string]string{"team": "b"}), false},
		{"unparsable selector", sel(bad), tenantGrant(map[string]string{"team": "a"}), false},
		{"empty consumer namespace", sel(&metav1.LabelSelector{}), Grant{PoolNamespace: poolNS, NamespaceFound: true}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Granted([]infrav1beta1.PoolNetworkRef{*tc.entry}, tc.entry, tc.grant); got != tc.want {
				t.Fatalf("Granted = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestIdentityDigest(t *testing.T) {
	a := grantedEntry("prod", 120)
	b := grantedEntry("prod", 121)
	da, db := IdentityOf(&a).Digest(), IdentityOf(&b).Digest()
	if da == db {
		t.Fatal("entries on different VLANs have the same digest")
	}
	if !strings.HasPrefix(da, EntryIdentityVersion) || len(da) != len(EntryIdentityVersion)+32 {
		t.Fatalf("digest %q is not %q and 32 hexadecimal characters", da, EntryIdentityVersion)
	}
	// Fields outside the identity (grant, address policy) do not change it.
	c := grantedEntry("prod", 120)
	c.ConsumerNamespaceSelector = nil
	c.IPv4 = nil
	if IdentityOf(&c).Digest() != da {
		t.Fatal("the digest depends on fields outside the entry's identity")
	}
}

// TestIdentityDigest_GoldenVector pins the canonical form: the value is
// unkeyed and stable, so a VM placed under one Provider object keeps its
// identity when the Provider is re-created (another UID) and on every
// manager. A change of this vector is a change of the canonical form and
// needs another EntryIdentityVersion.
func TestIdentityDigest_GoldenVector(t *testing.T) {
	id := Identity{PhysicalNetwork: "datacenter", Mode: "Access", VLANID: 120, MTU: 1500, AntiSpoof: "None"}
	const want = "v1:21d40983778ca150d8dba58b2e95b6ea"
	if got := id.Digest(); got != want {
		t.Fatalf("Digest() = %q, want %q", got, want)
	}
	untagged := Identity{PhysicalNetwork: "datacenter", Mode: "Untagged", MTU: 1500, AntiSpoof: "None"}
	if untagged.Digest() == want {
		t.Fatal("the mode is not part of the digest")
	}
}

func TestResolve(t *testing.T) {
	entries := []infrav1beta1.PoolNetworkRef{
		grantedEntry("prod", 120),
		{Name: "descriptive"},
		untaggedEntry("infra-only", 1500),
	}
	invalid := grantedEntry("broken", 130)
	invalid.IPv4 = &infrav1beta1.CatalogAddressPolicy{Prefixes: []string{"192.0.2.1/24"}} // not canonical
	allowMAC := grantedEntry("macs", 140)
	allowMAC.MACPolicy = &infrav1beta1.CatalogMACPolicy{TenantSupplied: infrav1beta1.MACPolicyAllow}
	withExtra := append([]infrav1beta1.PoolNetworkRef{invalid, allowMAC}, entries...)
	teamA := tenantGrant(map[string]string{"team": "a"})
	teamB := tenantGrant(map[string]string{"team": "b"})
	prod := grantedEntry("prod", 120)
	prodDigest := IdentityOf(&prod).Digest()
	recorded := []infrav1beta1.VMNetworkInterfaceStatus{{Name: "eth0", CatalogEntry: "prod", EntryIdentity: prodDigest}}
	withIP := func(ip string, prefix int32) NIC {
		n := nic("eth0", "prod")
		n.Ref.IPAddress, n.Ref.Prefix = ip, prefix
		return n
	}
	withMAC := func(entry, mac string) NIC {
		n := nic("eth0", entry)
		n.Ref.MACAddress = mac
		return n
	}
	cases := []struct {
		name   string
		req    Request
		reason string
	}{
		{"legacy: no CH block", Request{Networks: []infrav1beta1.PoolNetworkRef{{Name: "descriptive"}},
			NICs: []NIC{{Ref: infrav1beta1.VMNetworkRef{Name: "eth0"}}}}, ""},
		{"legacy: no HostPool", Request{NICs: []NIC{nic("eth0", "")}}, ""},
		{"legacy: catalogue removed under a placed VM", Request{Networks: []infrav1beta1.PoolNetworkRef{{Name: "descriptive"}},
			NICs: []NIC{nic("eth0", "prod")}, Placed: true, Recorded: recorded}, k8s.ReasonNetworkEntryNotFound},
		{"legacy: catalogue removed, attachment without CH block", Request{NICs: []NIC{{Ref: infrav1beta1.VMNetworkRef{Name: "eth0"}}},
			Placed: true, Recorded: recorded}, k8s.ReasonNetworkEntryNotFound},
		{"legacy: CH block names an entry", Request{Networks: []infrav1beta1.PoolNetworkRef{{Name: "descriptive"}},
			NICs: []NIC{nic("eth0", "prod")}}, k8s.ReasonNetworkEntryNotFound},
		{"catalogue: NIC without networkRef", Request{Networks: entries, Grant: teamA,
			NICs: []NIC{{Ref: infrav1beta1.VMNetworkRef{Name: "eth0"}}}}, k8s.ReasonNetworkCatalogEntryRequired},
		{"catalogue: attachment without CH block (a libvirt bridge is ignored)", Request{Networks: entries, Grant: teamA,
			NICs: []NIC{{Ref: infrav1beta1.VMNetworkRef{Name: "eth0"}, Attachment: libvirtBridge()}}}, k8s.ReasonNetworkCatalogEntryRequired},
		{"catalogue: descriptive item is not an entry", Request{Networks: entries, Grant: teamA,
			NICs: []NIC{nic("eth0", "descriptive")}}, k8s.ReasonNetworkEntryNotFound},
		{"catalogue: unknown entry", Request{Networks: entries, Grant: teamA,
			NICs: []NIC{nic("eth0", "nope")}}, k8s.ReasonNetworkEntryNotFound},
		{"catalogue: invalid entry", Request{Networks: withExtra, Grant: teamA,
			NICs: []NIC{nic("eth0", "broken")}}, k8s.ReasonNetworkEntryInvalid},
		{"granted", Request{Networks: entries, Grant: teamA, NICs: []NIC{nic("eth0", "prod")}}, k8s.ReasonNetworkAuthorized},
		{"not granted (never placed)", Request{Networks: entries, Grant: teamB, NICs: []NIC{nic("eth0", "prod")}},
			k8s.ReasonNetworkNotGranted},
		{"grant revoked (placed)", Request{Networks: entries, Grant: teamB, NICs: []NIC{nic("eth0", "prod")},
			Placed: true, Recorded: recorded}, k8s.ReasonNetworkGrantRevoked},
		{"None entry: other namespace never granted", Request{Networks: entries, Grant: teamA,
			NICs: []NIC{nic("eth0", "infra-only")}}, k8s.ReasonNetworkNotGranted},
		{"None entry: the pool's namespace", Request{Networks: entries, Grant: Grant{PoolNamespace: poolNS, Namespace: poolNS},
			NICs: []NIC{nic("eth0", "infra-only")}}, k8s.ReasonNetworkAuthorized},
		{"placed, recorded identity matches", Request{Networks: entries, Grant: teamA, NICs: []NIC{nic("eth0", "prod")},
			Placed: true, Recorded: recorded}, k8s.ReasonNetworkAuthorized},
		{"placed, entry re-added with another VLAN", Request{Networks: []infrav1beta1.PoolNetworkRef{grantedEntry("prod", 121)},
			Grant: teamA, NICs: []NIC{nic("eth0", "prod")}, Placed: true, Recorded: recorded},
			k8s.ReasonNetworkEntryChanged},
		{"placed, entry re-added and not granted any more: EntryChanged first", Request{
			Networks: []infrav1beta1.PoolNetworkRef{grantedEntry("prod", 121)}, Grant: teamB, NICs: []NIC{nic("eth0", "prod")},
			Placed: true, Recorded: recorded}, k8s.ReasonNetworkEntryChanged},
		{"placed, recorded under another identity version", Request{Networks: entries, Grant: teamA, NICs: []NIC{nic("eth0", "prod")},
			Placed: true, Recorded: []infrav1beta1.VMNetworkInterfaceStatus{{Name: "eth0", CatalogEntry: "prod",
				EntryIdentity: strings.TrimPrefix(prodDigest, EntryIdentityVersion)}}}, k8s.ReasonNetworkEntryChanged},
		{"placed, NIC added", Request{Networks: entries, Grant: teamA, NICs: []NIC{nic("eth0", "prod"), nic("eth1", "prod")},
			Placed: true, Recorded: recorded}, k8s.ReasonNetworkChangeNeedsRecreate},
		{"placed, NIC renamed", Request{Networks: entries, Grant: teamA, NICs: []NIC{nic("eth9", "prod")},
			Placed: true, Recorded: recorded}, k8s.ReasonNetworkChangeNeedsRecreate},
		{"placed, other entry", Request{Networks: withExtra, Grant: teamA, NICs: []NIC{nic("eth0", "macs")},
			Placed: true, Recorded: recorded}, k8s.ReasonNetworkChangeNeedsRecreate},
		{"placed with no record (adopted)", Request{Networks: entries, Grant: teamA, NICs: []NIC{nic("eth0", "prod")},
			Placed: true}, k8s.ReasonNetworkAuthorized},
		{"MAC on a Deny entry", Request{Networks: entries, Grant: teamA, NICs: []NIC{withMAC("prod", "06:00:00:00:00:01")}},
			k8s.ReasonNetworkMACNotPermitted},
		{"universal MAC on an Allow entry", Request{Networks: withExtra, Grant: teamA,
			NICs: []NIC{withMAC("macs", "00:50:56:00:00:01")}}, k8s.ReasonNetworkMACNotPermitted},
		{"multicast MAC on an Allow entry", Request{Networks: withExtra, Grant: teamA,
			NICs: []NIC{withMAC("macs", "03:00:00:00:00:01")}}, k8s.ReasonNetworkMACNotPermitted},
		{"local MAC on an Allow entry needs a claim", Request{Networks: withExtra, Grant: teamA,
			NICs: []NIC{withMAC("macs", "06:00:00:00:00:01")}}, k8s.ReasonNetworkClaimStoreUnavailable},
		{"local MAC on an Allow entry, claims available", Request{Networks: withExtra, Grant: teamA, ClaimsAvailable: true,
			NICs: []NIC{withMAC("macs", "06:00:00:00:00:01")}}, k8s.ReasonNetworkAuthorized},
		{"tenant MAC in the derived range", Request{Networks: withExtra, Grant: teamA, ClaimsAvailable: true,
			NICs: []NIC{withMAC("macs", "02:00:00:00:00:01")}}, k8s.ReasonNetworkMACNotPermitted},
		{"tenant MAC with the host-side first octet", Request{Networks: withExtra, Grant: teamA, ClaimsAvailable: true,
			NICs: []NIC{withMAC("macs", "fe:00:00:00:00:01")}}, k8s.ReasonNetworkMACNotPermitted},
		{"MAC on a Deny entry, claims available", Request{Networks: entries, Grant: teamA, ClaimsAvailable: true,
			NICs: []NIC{withMAC("prod", "06:00:00:00:00:01")}}, k8s.ReasonNetworkMACNotPermitted},
		{"address inside the prefix", Request{Networks: entries, Grant: teamA, ClaimsAvailable: true,
			NICs: []NIC{withIP("192.0.2.10", 24)}}, k8s.ReasonNetworkAuthorized},
		{"address inside the prefix, claims not available", Request{Networks: entries, Grant: teamA,
			NICs: []NIC{withIP("192.0.2.10", 24)}}, k8s.ReasonNetworkClaimStoreUnavailable},
		{"IPv6 address via addresses[]", Request{Networks: entries, Grant: teamA, ClaimsAvailable: true, NICs: []NIC{{
			Ref:        infrav1beta1.VMNetworkRef{Name: "eth0", Addresses: []infrav1beta1.VMNetworkAddress{{Address: "2001:DB8::0:10", Prefix: 64}}},
			Attachment: attachment("prod", nil)}}}, k8s.ReasonNetworkAuthorized},
		{"shape-valid but unparsable address", Request{Networks: entries, Grant: teamA, NICs: []NIC{withIP("ff", 24)}},
			k8s.ReasonNetworkAddressOutsidePolicy},
		{"IPv4-mapped IPv6", Request{Networks: entries, Grant: teamA, NICs: []NIC{withIP("::ffff:192.0.2.10", 24)}},
			k8s.ReasonNetworkAddressOutsidePolicy},
		{"outside the prefix", Request{Networks: entries, Grant: teamA, NICs: []NIC{withIP("198.51.100.10", 24)}},
			k8s.ReasonNetworkAddressOutsidePolicy},
		{"reserved", Request{Networks: entries, Grant: teamA, NICs: []NIC{withIP("192.0.2.1", 24)}},
			k8s.ReasonNetworkAddressOutsidePolicy},
		{"network address", Request{Networks: entries, Grant: teamA, NICs: []NIC{withIP("192.0.2.0", 24)}},
			k8s.ReasonNetworkAddressOutsidePolicy},
		{"broadcast address", Request{Networks: entries, Grant: teamA, NICs: []NIC{withIP("192.0.2.255", 24)}},
			k8s.ReasonNetworkAddressOutsidePolicy},
		{"missing prefix length", Request{Networks: entries, Grant: teamA, NICs: []NIC{withIP("192.0.2.10", 0)}},
			k8s.ReasonNetworkAddressOutsidePolicy},
		{"family without policy", Request{Networks: []infrav1beta1.PoolNetworkRef{accessEntry("v4only", 120, 9000, infrav1beta1.NetworkAntiSpoofNone)},
			Grant: Grant{PoolNamespace: poolNS, Namespace: poolNS}, NICs: []NIC{{
				Ref:        infrav1beta1.VMNetworkRef{Name: "eth0", IPAddress: "192.0.2.10", Prefix: 24},
				Attachment: attachment("v4only", nil)}}}, k8s.ReasonNetworkAddressOutsidePolicy},
		{"same address twice on one segment", Request{Networks: entries, Grant: teamA, ClaimsAvailable: true, NICs: []NIC{withIP("192.0.2.10", 24),
			{Ref: infrav1beta1.VMNetworkRef{Name: "eth1", IPAddress: "192.0.2.10", Prefix: 24}, Attachment: attachment("prod", nil)}}},
			k8s.ReasonNetworkAddressOutsidePolicy},
		{"guest MTU above the entry's", Request{Networks: entries, Grant: teamA, NICs: []NIC{{
			Ref: infrav1beta1.VMNetworkRef{Name: "eth0"}, Attachment: attachment("prod", ptr.To[int32](9216))}}},
			k8s.ReasonNetworkAddressOutsidePolicy},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := Resolve(tc.req)
			if d.Reason != tc.reason {
				t.Fatalf("reason = %q (%s), want %q", d.Reason, d.Message, tc.reason)
			}
			if d.Authorized() != (tc.reason == "" || tc.reason == k8s.ReasonNetworkAuthorized) {
				t.Fatalf("Authorized() = %v for reason %q", d.Authorized(), d.Reason)
			}
			if !d.Authorized() && (len(d.NICs) != 0 || len(d.Record) != 0) {
				t.Fatal("a refusal carries NICs or a record")
			}
			if strings.Contains(d.Message, poolNS) || strings.Contains(d.Message, "datacenter") || strings.Contains(d.Message, "120") {
				t.Fatalf("message %q names the pool namespace, the physical network or the VLAN", d.Message)
			}
		})
	}
}

func TestResolve_RecordAndGuestMTU(t *testing.T) {
	prod := grantedEntry("prod", 120)
	d := Resolve(Request{Networks: []infrav1beta1.PoolNetworkRef{prod}, Grant: tenantGrant(map[string]string{"team": "a"}),
		NICs: []NIC{
			{Ref: infrav1beta1.VMNetworkRef{Name: "eth0"}, Attachment: attachment("prod", ptr.To[int32](1500))},
			nic("eth1", "prod"),
		}})
	if !d.Authorized() || len(d.NICs) != 2 || len(d.Record) != 2 {
		t.Fatalf("decision = %+v", d)
	}
	if d.NICs[0].GuestMTU != 1500 || d.NICs[1].GuestMTU != 9000 {
		t.Fatalf("guest MTUs = %d, %d", d.NICs[0].GuestMTU, d.NICs[1].GuestMTU)
	}
	want := infrav1beta1.VMNetworkInterfaceStatus{Name: "eth1", CatalogEntry: "prod", EntryIdentity: IdentityOf(&prod).Digest()}
	if !reflect.DeepEqual(d.Record[1], want) {
		t.Fatalf("record = %+v, want %+v", d.Record[1], want)
	}
	if d.NICs[0].Identity != (Identity{PhysicalNetwork: "datacenter", Mode: infrav1beta1.NetworkSegmentationAccess, VLANID: 120,
		MTU: 9000, AntiSpoof: infrav1beta1.NetworkAntiSpoofMACOnly}) {
		t.Fatalf("identity = %+v", d.NICs[0].Identity)
	}
}

// The resolution carries what the caller claims: the tenant MAC and the
// configured addresses, canonical, in spec order.
func TestResolve_ClaimedValues(t *testing.T) {
	e := grantedEntry("macs", 140)
	e.MACPolicy = &infrav1beta1.CatalogMACPolicy{TenantSupplied: infrav1beta1.MACPolicyAllow}
	n := nic("eth0", "macs")
	n.Ref.MACAddress = "06-AB-00-00-00-01"
	n.Ref.IPAddress, n.Ref.Prefix = "192.0.2.10", 24
	d := Resolve(Request{Networks: []infrav1beta1.PoolNetworkRef{e}, Grant: tenantGrant(map[string]string{"team": "a"}),
		NICs: []NIC{n, nic("eth1", "macs")}, ClaimsAvailable: true})
	if !d.Authorized() || len(d.NICs) != 2 {
		t.Fatalf("decision = %+v", d)
	}
	if d.NICs[0].MAC != "06:ab:00:00:00:01" || d.NICs[1].MAC != "" {
		t.Fatalf("MACs = %q, %q", d.NICs[0].MAC, d.NICs[1].MAC)
	}
	if len(d.NICs[0].Addresses) != 1 || d.NICs[0].Addresses[0].Addr.String() != "192.0.2.10" || d.NICs[0].Addresses[0].Prefix != 24 ||
		len(d.NICs[1].Addresses) != 0 {
		t.Fatalf("addresses = %+v / %+v", d.NICs[0].Addresses, d.NICs[1].Addresses)
	}
}

func libvirtBridge() *infrav1beta1.VMNetworkAttachment {
	a := &infrav1beta1.VMNetworkAttachment{}
	a.Spec.Network.Libvirt = &infrav1beta1.LibvirtNetworkConfig{Bridge: &infrav1beta1.BridgeConfig{Name: "br-other"}}
	return a
}

// A placed VM's record keeps what the operator observed of each NIC (MAC,
// MTU, enforcement, addresses): re-deciding the VM never erases it, so its
// status is not rewritten on every reconcile.
func TestResolve_RecordKeepsObserved(t *testing.T) {
	prod := grantedEntry("prod", 120)
	observed := infrav1beta1.VMNetworkInterfaceStatus{Name: "eth0", CatalogEntry: "prod",
		EntryIdentity: IdentityOf(&prod).Digest(), MAC: "06:00:00:00:00:01", MTU: 9000,
		AntiSpoof: infrav1beta1.NetworkAntiSpoofMACOnly, Enforcement: infrav1beta1.NICEnforcementCurrent,
		Addresses: []infrav1beta1.VMNetworkInterfaceAddress{{Address: "192.0.2.10", Prefix: 24,
			Source: infrav1beta1.NICAddressSourceConfigured, State: infrav1beta1.NICAddressClaimed}}}
	recorded := []infrav1beta1.VMNetworkInterfaceStatus{observed}
	d := Resolve(Request{Networks: []infrav1beta1.PoolNetworkRef{prod}, Grant: tenantGrant(map[string]string{"team": "a"}),
		NICs: []NIC{nic("eth0", "prod")}, Placed: true, Recorded: recorded})
	if !d.Authorized() || len(d.Record) != 1 {
		t.Fatalf("decision = %+v", d)
	}
	if !reflect.DeepEqual(d.Record[0], observed) {
		t.Fatalf("record = %+v, want %+v", d.Record[0], observed)
	}
	// A copy: the caller's status is not aliased.
	d.Record[0].Addresses[0].State = infrav1beta1.NICAddressAuthorized
	if recorded[0].Addresses[0].State != infrav1beta1.NICAddressClaimed {
		t.Fatal("the record aliases the recorded status")
	}
}

// A NIC on an entry with antiSpoof None is authorised with a message that
// says it has no anti-spoofing and no isolation; others are not so named.
func TestResolve_NoneIsNeverIsolation(t *testing.T) {
	none := untaggedEntry("infra-only", 1500)
	prod := grantedEntry("prod", 120)
	pool := Grant{PoolNamespace: poolNS, Namespace: poolNS}
	d := Resolve(Request{Networks: []infrav1beta1.PoolNetworkRef{none, prod}, Grant: pool,
		NICs: []NIC{nic("eth0", "infra-only"), nic("eth1", "prod")}})
	if !d.Authorized() {
		t.Fatalf("decision = %+v", d)
	}
	if !strings.Contains(d.Message, "NIC eth0 is on an entry with antiSpoof None: no anti-spoofing and no isolation") ||
		strings.Contains(d.Message, "eth1") {
		t.Fatalf("message = %q", d.Message)
	}
	d = Resolve(Request{Networks: []infrav1beta1.PoolNetworkRef{prod}, Grant: pool, NICs: []NIC{nic("eth1", "prod")}})
	if d.Message != msgAuthorized || strings.Contains(d.Message, "isolation") {
		t.Fatalf("message = %q", d.Message)
	}
}

// A VM that sets a gateway on more than one NIC is refused in both modes,
// naming both NICs; one gateway passes.
func TestResolve_MultipleGateways(t *testing.T) {
	entries := []infrav1beta1.PoolNetworkRef{grantedEntry("prod", 120)}
	teamA := tenantGrant(map[string]string{"team": "a"})
	gw := func(name, gateway string) NIC {
		n := nic(name, "prod")
		n.Ref.Gateway = gateway
		return n
	}
	d := Resolve(Request{Networks: entries, Grant: teamA, NICs: []NIC{gw("eth0", "10.0.0.1"), gw("eth1", ""), gw("eth2", "10.2.0.1")}})
	if d.Reason != k8s.ReasonNetworkMultipleGateways || !d.Catalogue || len(d.NICs) != 0 ||
		!strings.Contains(d.Message, "spec.networks[0] (eth0)") || !strings.Contains(d.Message, "spec.networks[2] (eth2)") {
		t.Fatalf("catalogue: %+v", d)
	}
	legacy := []NIC{{Ref: infrav1beta1.VMNetworkRef{Name: "dev", Gateway: "10.0.0.1"}},
		{Ref: infrav1beta1.VMNetworkRef{Name: "dev", Gateway: "10.0.0.2"}}}
	if d := Resolve(Request{NICs: legacy}); d.Reason != k8s.ReasonNetworkMultipleGateways || d.Catalogue || d.Authorized() {
		t.Fatalf("legacy: %+v", d)
	}
	if d := Resolve(Request{Networks: entries, Grant: teamA, NICs: []NIC{gw("eth0", "10.0.0.1"), gw("eth1", "")}}); !d.Authorized() {
		t.Fatalf("one gateway: %+v", d)
	}
}
