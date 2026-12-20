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

package v1beta1

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/yaml"
)

// catalogEntry returns a valid MACOnly catalogue entry on VLAN 120 of
// physical network "datacenter" with the given address policies.
func catalogEntry(name string, v4, v6 *CatalogAddressPolicy) PoolNetworkRef {
	return PoolNetworkRef{
		Name:            name,
		PhysicalNetwork: "datacenter",
		Segmentation:    &NetworkSegmentation{Mode: NetworkSegmentationAccess, VLANID: ptr.To[int32](120)},
		MTU:             ptr.To[int32](1500),
		AntiSpoof:       NetworkAntiSpoofMACOnly,
		IPv4:            v4,
		IPv6:            v6,
	}
}

// v4Policy and v6Policy build address policies.
func v4Policy(prefixes []string, reserved ...string) *CatalogAddressPolicy {
	return &CatalogAddressPolicy{Prefixes: prefixes, Reserved: reserved}
}

func v6Policy(prefixes []string, reserved ...string) *CatalogAddressPolicy {
	return &CatalogAddressPolicy{Prefixes: prefixes, Reserved: reserved}
}

// errorsMention reports whether errs has an error whose field and message
// contain path and detail.
func errorsMention(errs field.ErrorList, path, detail string) bool {
	for _, e := range errs {
		if strings.Contains(e.Field, path) && strings.Contains(e.Error(), detail) {
			return true
		}
	}
	return false
}

func TestValidateNetworkCatalogEntry_Valid(t *testing.T) {
	for name, entry := range map[string]PoolNetworkRef{
		"descriptive item":  {Name: "br-vlan100"},
		"descriptive long":  {Name: strings.Repeat("a", 253)},
		"no address policy": catalogEntry("tenant-a", nil, nil),
		"ipv4 with reserved": catalogEntry("tenant-a",
			v4Policy([]string{"192.0.2.0/24", "198.51.100.0/25"}, "192.0.2.1", "192.0.2.240/28", "198.51.100.0/25"), nil),
		"ipv6 with reserved": catalogEntry("tenant-a", nil,
			v6Policy([]string{"2001:db8:1::/64", "2001:db8:2::/64"}, "2001:db8:1::1", "2001:db8:2::/120")),
		"dual stack": catalogEntry("tenant-a", v4Policy([]string{"10.20.0.0/16"}), v6Policy([]string{"fd00:20::/48"})),
		"adjacent prefixes": catalogEntry("tenant-a",
			v4Policy([]string{"192.0.2.0/25", "192.0.2.128/25"}), nil),
		"empty policies": catalogEntry("tenant-a", &CatalogAddressPolicy{}, &CatalogAddressPolicy{}),
		"untagged none": {
			Name: "lab", PhysicalNetwork: "lab", Segmentation: &NetworkSegmentation{Mode: NetworkSegmentationUntagged},
			MTU: ptr.To[int32](9216), AntiSpoof: NetworkAntiSpoofNone,
		},
		// Its selector is refused by ValidateNetworkCatalogSharing, not
		// here: the entry itself stays valid for the HostPool's namespace.
		"strict with ipv6 only": func() PoolNetworkRef {
			e := catalogEntry("tenant-a", nil, v6Policy([]string{"2001:db8::/64"}))
			e.AntiSpoof = NetworkAntiSpoofStrict
			e.ConsumerNamespaceSelector = &metav1.LabelSelector{}
			e.MACPolicy = &CatalogMACPolicy{TenantSupplied: MACPolicyAllow}
			return e
		}(),
	} {
		t.Run(name, func(t *testing.T) {
			if errs := ValidateNetworkCatalogEntry(field.NewPath("e"), &entry); len(errs) != 0 {
				t.Fatalf("want valid, got %v", errs)
			}
		})
	}
}

func TestValidateNetworkCatalogEntry_Invalid(t *testing.T) {
	strict := func(e PoolNetworkRef) PoolNetworkRef { e.AntiSpoof = NetworkAntiSpoofStrict; return e }
	cases := []struct {
		name   string
		entry  PoolNetworkRef
		path   string
		detail string
	}{
		{"prefix not a CIDR", catalogEntry("a", v4Policy([]string{"192.0.2.0"}), nil), "ipv4.prefixes[0]", "must be a CIDR"},
		{"prefix garbage", catalogEntry("a", v4Policy([]string{"10.0.0.0/33"}), nil), "ipv4.prefixes[0]", "must be a CIDR"},
		{"prefix host bits", catalogEntry("a", v4Policy([]string{"192.0.2.1/24"}), nil), "ipv4.prefixes[0]", "use 192.0.2.0/24"},
		{"prefix v6 host bits", catalogEntry("a", nil, v6Policy([]string{"2001:db8::1/64"})), "ipv6.prefixes[0]", "use 2001:db8::/64"},
		{"prefix not canonical", catalogEntry("a", nil, v6Policy([]string{"2001:DB8::/64"})), "ipv6.prefixes[0]", "canonical form; use 2001:db8::/64"},
		{"prefix uncompressed", catalogEntry("a", nil, v6Policy([]string{"2001:db8:0:0::/64"})), "ipv6.prefixes[0]", "canonical form"},
		{"v6 prefix under ipv4", catalogEntry("a", v4Policy([]string{"2001:db8::/64"}), nil), "ipv4.prefixes[0]", "must be an IPv4 prefix"},
		{"v4 prefix under ipv6", catalogEntry("a", nil, v6Policy([]string{"192.0.2.0/24"})), "ipv6.prefixes[0]", "must be an IPv6 prefix"},
		{"v4-mapped prefix", catalogEntry("a", nil, v6Policy([]string{"::ffff:192.0.2.0/120"})), "ipv6.prefixes[0]", "IPv4-mapped"},
		{"prefix with zone", catalogEntry("a", nil, v6Policy([]string{"fe80::%eth0/64"})), "ipv6.prefixes[0]", "must be a CIDR"},
		{"overlap nested", catalogEntry("a", v4Policy([]string{"10.0.0.0/8", "10.1.0.0/16"}), nil), "ipv4.prefixes[1]", "overlaps prefix 10.0.0.0/8"},
		{"overlap v6", catalogEntry("a", nil, v6Policy([]string{"2001:db8::/48", "2001:db8:0:1::/64"})), "ipv6.prefixes[1]", "overlaps"},
		{"reserved outside", catalogEntry("a", v4Policy([]string{"192.0.2.0/24"}, "198.51.100.1"), nil), "ipv4.reserved[0]", "must lie inside"},
		{"reserved cidr wider", catalogEntry("a", v4Policy([]string{"192.0.2.0/25"}, "192.0.2.0/24"), nil), "ipv4.reserved[0]", "must lie inside"},
		{"reserved without prefix", catalogEntry("a", v4Policy(nil, "192.0.2.1"), nil), "ipv4.reserved[0]", "must lie inside"},
		{"reserved wrong family", catalogEntry("a", v4Policy([]string{"192.0.2.0/24"}, "2001:db8::1"), nil), "ipv4.reserved[0]", "must be an IPv4 address"},
		{"reserved v4-mapped", catalogEntry("a", nil, v6Policy([]string{"::/0"}, "::ffff:192.0.2.1")), "ipv6.reserved[0]", "IPv4-mapped"},
		{"reserved zone", catalogEntry("a", nil, v6Policy([]string{"fe80::/64"}, "fe80::1%eth0")), "ipv6.reserved[0]", "zone"},
		{"reserved not canonical", catalogEntry("a", nil, v6Policy([]string{"2001:db8::/64"}, "2001:db8:0::1")), "ipv6.reserved[0]", "use 2001:db8::1"},
		{"reserved garbage", catalogEntry("a", v4Policy([]string{"192.0.2.0/24"}, "gateway"), nil), "ipv4.reserved[0]", "must be an IP address or a CIDR"},
		{"reserved cidr host bits", catalogEntry("a", v4Policy([]string{"192.0.2.0/24"}, "192.0.2.1/28"), nil), "ipv4.reserved[0]", "host bits"},
		{"name not a DNS label", catalogEntry("Tenant_A", nil, nil), "e.name", "DNS label"},
		{"segmentation missing", func() PoolNetworkRef { e := catalogEntry("a", nil, nil); e.Segmentation = nil; return e }(), "e.segmentation", "Required"},
		{"access without vlan", func() PoolNetworkRef {
			e := catalogEntry("a", nil, nil)
			e.Segmentation = &NetworkSegmentation{Mode: NetworkSegmentationAccess}
			return e
		}(), "segmentation.vlanID", "required for mode Access"},
		{"untagged with vlan", func() PoolNetworkRef {
			e := catalogEntry("a", nil, nil)
			e.Segmentation = &NetworkSegmentation{Mode: NetworkSegmentationUntagged, VLANID: ptr.To[int32](5)}
			return e
		}(), "segmentation.vlanID", "forbidden for mode Untagged"},
		{"vlan out of range", func() PoolNetworkRef {
			e := catalogEntry("a", nil, nil)
			e.Segmentation.VLANID = ptr.To[int32](4095)
			return e
		}(), "segmentation.vlanID", "between 1 and 4094"},
		{"mtu missing", func() PoolNetworkRef { e := catalogEntry("a", nil, nil); e.MTU = nil; return e }(), "e.mtu", "Required"},
		{"mtu too small", func() PoolNetworkRef { e := catalogEntry("a", nil, nil); e.MTU = ptr.To[int32](1279); return e }(), "e.mtu", "between 1280 and 9216"},
		{"antiSpoof missing", func() PoolNetworkRef { e := catalogEntry("a", nil, nil); e.AntiSpoof = ""; return e }(), "e.antiSpoof", "Required"},
		{"antiSpoof unknown", func() PoolNetworkRef { e := catalogEntry("a", nil, nil); e.AntiSpoof = "Lax"; return e }(), "e.antiSpoof", "Unsupported"},
		{"none granted", func() PoolNetworkRef {
			e := catalogEntry("a", nil, nil)
			e.AntiSpoof = NetworkAntiSpoofNone
			e.ConsumerNamespaceSelector = &metav1.LabelSelector{}
			return e
		}(), "consumerNamespaceSelector", "antiSpoof None may not be granted"},
		{"strict without prefixes", strict(catalogEntry("a", &CatalogAddressPolicy{}, nil)), "e.antiSpoof", "needs at least one ipv4 or ipv6 prefix"},
		{"mac policy unknown", func() PoolNetworkRef {
			e := catalogEntry("a", nil, nil)
			e.MACPolicy = &CatalogMACPolicy{TenantSupplied: "Maybe"}
			return e
		}(), "macPolicy.tenantSupplied", "Unsupported"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			errs := ValidateNetworkCatalogEntry(field.NewPath("e"), &tc.entry)
			if !errorsMention(errs, tc.path, tc.detail) {
				t.Fatalf("want an error on %q mentioning %q, got %v", tc.path, tc.detail, errs)
			}
		})
	}
}

func TestHostPoolWebhook_CreateAndUpdate(t *testing.T) {
	ctx := context.Background()
	v := &HostPoolValidator{}
	pool := func(networks ...PoolNetworkRef) *HostPool {
		return &HostPool{ObjectMeta: metav1.ObjectMeta{Name: "pool", Namespace: "ns"}, Spec: HostPoolSpec{Networks: networks}}
	}
	good := catalogEntry("tenant-a", v4Policy([]string{"192.0.2.0/24"}, "192.0.2.1"), nil)
	bad := catalogEntry("tenant-b", v4Policy([]string{"192.0.2.0/24", "192.0.2.0/25"}), nil)

	if _, err := v.ValidateCreate(ctx, pool(PoolNetworkRef{Name: "br0"}, good)); err != nil {
		t.Fatalf("create with a valid entry: %v", err)
	}
	_, err := v.ValidateCreate(ctx, pool(good, bad))
	if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "spec.networks[1].ipv4.prefixes[1]") {
		t.Fatalf("create with an overlapping entry: want Invalid naming spec.networks[1], got %v", err)
	}
	_, err = v.ValidateCreate(ctx, pool(good, good))
	if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "must be unique") {
		t.Fatalf("create with a duplicate entry name: got %v", err)
	}
	_, err = v.ValidateCreate(ctx, pool(PoolNetworkRef{Name: "tenant-a"}, good))
	if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "must be unique") {
		t.Fatalf("create with a descriptive item named like an entry: got %v", err)
	}
	if _, err := v.ValidateCreate(ctx, pool(PoolNetworkRef{Name: "br0"}, PoolNetworkRef{Name: "br0"})); err != nil {
		t.Fatalf("duplicate descriptive items are not the webhook's concern: %v", err)
	}

	// Ratcheting: an entry stored before the webhook existed does not block
	// an update that leaves it unchanged (finalizers, labels, status, or
	// another entry added), but a changed or new invalid entry is refused.
	stored := pool(bad)
	updated := stored.DeepCopy()
	updated.Finalizers = []string{"x"}
	if _, err := v.ValidateUpdate(ctx, stored, updated); err != nil {
		t.Fatalf("metadata-only update of a stored invalid entry: %v", err)
	}
	updated.Spec.Networks = append(updated.Spec.Networks, good)
	if _, err := v.ValidateUpdate(ctx, stored, updated); err != nil {
		t.Fatalf("adding a valid entry next to a stored invalid one: %v", err)
	}
	updated.Spec.Networks = append(updated.Spec.Networks, catalogEntry("tenant-c", v4Policy([]string{"10.0.0.1/8"}), nil))
	if _, err := v.ValidateUpdate(ctx, stored, updated); !apierrors.IsInvalid(err) {
		t.Fatalf("adding an invalid entry: want Invalid, got %v", err)
	}
	changed := pool(bad)
	changed.Spec.Networks[0].IPv4 = v4Policy([]string{"192.0.2.0/24"}, "203.0.113.1")
	if _, err := v.ValidateUpdate(ctx, stored, changed); !apierrors.IsInvalid(err) {
		t.Fatalf("changing a stored entry's reserved list to an invalid one: want Invalid, got %v", err)
	}

	// Address policies and grants are mutable.
	grown := pool(good)
	grown.Spec.Networks[0].IPv4 = v4Policy([]string{"192.0.2.0/24", "198.51.100.0/24"}, "192.0.2.1", "198.51.100.1")
	grown.Spec.Networks[0].ConsumerNamespaceSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"team": "a"}}
	if _, err := v.ValidateUpdate(ctx, pool(good), grown); err != nil {
		t.Fatalf("widening an entry's address policy and grant: %v", err)
	}
	// Removing an entry is allowed.
	if _, err := v.ValidateUpdate(ctx, pool(good), pool()); err != nil {
		t.Fatalf("removing an entry: %v", err)
	}
	if _, err := v.ValidateDelete(ctx, pool(bad)); err != nil {
		t.Fatalf("delete: %v", err)
	}
}

func TestHostPoolWebhook_Immutability(t *testing.T) {
	ctx := context.Background()
	v := &HostPoolValidator{}
	base := catalogEntry("tenant-a", nil, nil)
	pool := func(e PoolNetworkRef) *HostPool {
		return &HostPool{ObjectMeta: metav1.ObjectMeta{Name: "pool"}, Spec: HostPoolSpec{Networks: []PoolNetworkRef{e}}}
	}
	for name, mutate := range map[string]func(*PoolNetworkRef){
		"physicalNetwork": func(e *PoolNetworkRef) { e.PhysicalNetwork = "other" },
		"vlanID":          func(e *PoolNetworkRef) { e.Segmentation.VLANID = ptr.To[int32](121) },
		"segmentation mode": func(e *PoolNetworkRef) {
			e.Segmentation = &NetworkSegmentation{Mode: NetworkSegmentationUntagged}
		},
		"mtu":       func(e *PoolNetworkRef) { e.MTU = ptr.To[int32](9000) },
		"antiSpoof": func(e *PoolNetworkRef) { e.AntiSpoof = NetworkAntiSpoofNone },
		"made descriptive": func(e *PoolNetworkRef) {
			*e = PoolNetworkRef{Name: e.Name}
		},
	} {
		t.Run(name, func(t *testing.T) {
			next := *base.DeepCopy()
			mutate(&next)
			_, err := v.ValidateUpdate(ctx, pool(*base.DeepCopy()), pool(next))
			if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "immutable") {
				t.Fatalf("want an immutability refusal, got %v", err)
			}
		})
	}
	// A descriptive item may become a catalogue entry.
	if _, err := v.ValidateUpdate(ctx, pool(PoolNetworkRef{Name: "tenant-a"}), pool(base)); err != nil {
		t.Fatalf("descriptive item turned into an entry: %v", err)
	}
}

// TestHostPoolWebhook_Examples runs the webhook's validator over every
// HostPool in examples/ (the CRD schema and CEL rules are checked by the
// examples dry-run in internal/controller).
func TestHostPoolWebhook_Examples(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("..", "..", "..", "examples", "*.yaml"))
	if err != nil || len(files) == 0 {
		t.Fatalf("glob examples: %v (%d files)", err, len(files))
	}
	entries := 0
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for i, doc := range strings.Split(string(data), "\n---") {
			var meta metav1.TypeMeta
			if err := yaml.Unmarshal([]byte(doc), &meta); err != nil || meta.Kind != "HostPool" {
				continue
			}
			var pool HostPool
			if err := yaml.UnmarshalStrict([]byte(doc), &pool); err != nil {
				t.Fatalf("%s#%d: %v", f, i, err)
			}
			for j := range pool.Spec.Networks {
				if pool.Spec.Networks[j].IsNetworkCatalogEntry() {
					entries++
				}
			}
			if _, err := (&HostPoolValidator{}).ValidateCreate(context.Background(), &pool); err != nil {
				t.Errorf("%s#%d: %v", f, i, err)
			}
		}
	}
	if entries == 0 {
		t.Fatal("no example HostPool holds a catalogue entry")
	}
}
