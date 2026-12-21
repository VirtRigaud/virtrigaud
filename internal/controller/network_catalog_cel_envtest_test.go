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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// These envtest specs pin the CRD schema and CEL rules of the HostPool
// network catalogue (spec.networks items with physicalNetwork), the
// VMNetworkAttachment spec.network.cloudHypervisor block and the
// VirtualMachine spec.networks[].addresses list. Admission webhooks are not
// installed in this suite, so every refusal here comes from the CRD itself.
// Objects are sent unstructured so the stored JSON can be compared with what
// was sent (no new field materialised on an old-shape object).
var _ = Describe("Network catalogue API (CRD schema and CEL rules)", func() {
	ctx := context.Background()
	const ns = "default"
	n := 0
	nextName := func(prefix string) string {
		n++
		return fmt.Sprintf("%s-%d", prefix, n)
	}

	newObj := func(kind, prefix string, spec map[string]any) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "infra.virtrigaud.io/v1beta1",
			"kind":       kind,
			"metadata":   map[string]any{"name": nextName(prefix), "namespace": ns},
			"spec":       spec,
		}}
	}
	create := func(u *unstructured.Unstructured) error {
		err := k8sClient.Create(ctx, u)
		if err == nil {
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, u) })
		}
		return err
	}
	expectRejected := func(err error, msg string) {
		GinkgoHelper()
		Expect(err).To(HaveOccurred())
		Expect(apierrors.IsInvalid(err)).To(BeTrue(), "got %v", err)
		Expect(err.Error()).To(ContainSubstring(msg))
	}
	get := func(u *unstructured.Unstructured) *unstructured.Unstructured {
		GinkgoHelper()
		got := &unstructured.Unstructured{}
		got.SetGroupVersionKind(u.GroupVersionKind())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(u), got)).To(Succeed())
		return got
	}

	// entry returns a valid MACOnly catalogue entry on access VLAN 120.
	entry := func(name string) map[string]any {
		return map[string]any{
			"name":            name,
			"physicalNetwork": "datacenter",
			"segmentation":    map[string]any{"mode": "Access", "vlanID": int64(120)},
			"mtu":             int64(1500),
			"antiSpoof":       "MACOnly",
		}
	}
	with := func(m map[string]any, kv ...any) map[string]any {
		out := make(map[string]any, len(m)+len(kv)/2)
		for k, v := range m {
			out[k] = v
		}
		for i := 0; i < len(kv); i += 2 {
			key, ok := kv[i].(string)
			Expect(ok).To(BeTrue(), "with: key %v is not a string", kv[i])
			if kv[i+1] == nil {
				delete(out, key)
				continue
			}
			out[key] = kv[i+1]
		}
		return out
	}
	pool := func(networks ...any) *unstructured.Unstructured {
		return newObj("HostPool", "netcat-pool", map[string]any{
			"providerRef": map[string]any{"name": "ch"},
			"networks":    networks,
		})
	}

	Context("HostPool spec.networks", func() {
		It("accepts descriptive items and complete catalogue entries", func() {
			Expect(create(pool(map[string]any{"name": "br-vlan100"}, map[string]any{"name": "Some_Bridge.Name"}))).To(Succeed())
			Expect(create(pool(
				map[string]any{"name": "br-vlan100"},
				with(entry("tenant-a"),
					"ipv4", map[string]any{"prefixes": []any{"192.0.2.0/24"}, "reserved": []any{"192.0.2.1"}},
					"macPolicy", map[string]any{"tenantSupplied": "Allow"},
					"consumerNamespaceSelector", map[string]any{"matchLabels": map[string]any{"team": "a"}},
					"antiSpoof", "Strict"),
				with(entry("infra-a"), "segmentation", map[string]any{"mode": "Access", "vlanID": int64(130)},
					"ipv4", map[string]any{"prefixes": []any{"192.0.2.0/24"}, "reserved": []any{"192.0.2.1"}},
					"ipv6", map[string]any{"prefixes": []any{"2001:db8:1::/64"}},
					"antiSpoof", "Strict"),
				with(entry("lab"), "segmentation", map[string]any{"mode": "Untagged"}, "antiSpoof", "None", "mtu", int64(9216)),
			))).To(Succeed())
		})

		It("defaults macPolicy.tenantSupplied to Deny inside a new macPolicy block", func() {
			u := pool(with(entry("tenant-a"), "macPolicy", map[string]any{}))
			Expect(create(u)).To(Succeed())
			nets, _, _ := unstructured.NestedSlice(get(u).Object, "spec", "networks")
			Expect(nets).To(HaveLen(1))
			Expect(nets[0]).To(HaveKeyWithValue("macPolicy", map[string]any{"tenantSupplied": "Deny"}))
		})

		It("requires physicalNetwork, segmentation, mtu and antiSpoof together", func() {
			const msg = "physicalNetwork, segmentation, mtu and antiSpoof are set together"
			for _, missing := range []string{"segmentation", "mtu", "antiSpoof"} {
				expectRejected(create(pool(with(entry("tenant-a"), missing, nil))), msg)
			}
			expectRejected(create(pool(with(entry("tenant-a"), "physicalNetwork", nil))), msg)
			expectRejected(create(pool(map[string]any{"name": "br0", "mtu": int64(1500)})), msg)
		})

		It("allows ipv4, ipv6, macPolicy and consumerNamespaceSelector only on a catalogue entry", func() {
			const msg = "only valid on a catalogue entry"
			for field, value := range map[string]any{
				"ipv4":                      map[string]any{"prefixes": []any{"192.0.2.0/24"}},
				"ipv6":                      map[string]any{"prefixes": []any{"2001:db8::/64"}},
				"macPolicy":                 map[string]any{"tenantSupplied": "Deny"},
				"consumerNamespaceSelector": map[string]any{},
			} {
				expectRejected(create(pool(map[string]any{"name": "br0", field: value})), msg)
			}
		})

		It("requires a catalogue entry's name to be a DNS label", func() {
			for _, name := range []string{"Tenant-A", "tenant.a", "tenant_a", "-a", fmt.Sprintf("%064d", 0)} {
				expectRejected(create(pool(entry(name))), "a catalogue entry's name must be a DNS label")
			}
		})

		It("refuses antiSpoof None granted to other namespaces", func() {
			expectRejected(create(pool(with(entry("tenant-a"), "antiSpoof", "None",
				"consumerNamespaceSelector", map[string]any{}))), "antiSpoof None may not be granted")
			Expect(create(pool(with(entry("tenant-a"), "antiSpoof", "MACOnly",
				"consumerNamespaceSelector", map[string]any{})))).To(Succeed())
		})

		It("refuses granting any entry of an unsharable segment to other namespaces", func() {
			const msg = "or as an entry of another antiSpoof mode, may not be granted to other namespaces"
			v4 := map[string]any{"prefixes": []any{"192.0.2.0/24"}}
			v6 := map[string]any{"prefixes": []any{"2001:db8::/64"}}
			team := map[string]any{"matchLabels": map[string]any{"team": "a"}}
			expectRejected(create(pool(with(entry("tenant-a"), "antiSpoof", "Strict", "ipv6", v6,
				"consumerNamespaceSelector", map[string]any{}))), msg)
			expectRejected(create(pool(with(entry("tenant-a"), "antiSpoof", "Strict", "ipv4", v4, "ipv6", v6,
				"consumerNamespaceSelector", team))), msg)
			// IPv4-only Strict, an empty ipv6 policy, Strict IPv6 of the
			// HostPool's namespace and shared MACOnly IPv6 are admitted.
			Expect(create(pool(with(entry("tenant-a"), "antiSpoof", "Strict", "ipv4", v4,
				"consumerNamespaceSelector", team)))).To(Succeed())
			Expect(create(pool(with(entry("tenant-a"), "antiSpoof", "Strict", "ipv4", v4,
				"ipv6", map[string]any{"prefixes": []any{}}, "consumerNamespaceSelector", team)))).To(Succeed())
			Expect(create(pool(with(entry("tenant-a"), "antiSpoof", "Strict", "ipv4", v4, "ipv6", v6)))).To(Succeed())
			Expect(create(pool(with(entry("tenant-a"), "ipv6", v6, "consumerNamespaceSelector", team)))).To(Succeed())

			// Adding ipv6 prefixes to a shared IPv4-only Strict entry is
			// refused.
			u := pool(with(entry("tenant-a"), "antiSpoof", "Strict", "ipv4", v4, "consumerNamespaceSelector", team))
			Expect(create(u)).To(Succeed())
			stored := get(u)
			Expect(unstructured.SetNestedSlice(stored.Object, []any{with(entry("tenant-a"), "antiSpoof", "Strict",
				"ipv4", v4, "ipv6", v6, "consumerNamespaceSelector", team)}, "spec", "networks")).To(Succeed())
			expectRejected(k8sClient.Update(ctx, stored), msg)

			// The segment, not the entry: a Strict IPv6 entry of the
			// HostPool's namespace refuses a shared IPv4-only Strict or
			// MACOnly sibling on its physical network and VLAN (another MTU
			// included), not one on another VLAN or physical network.
			infraV6 := with(entry("infra-v6"), "antiSpoof", "Strict", "ipv6", v6)
			expectRejected(create(pool(infraV6, with(entry("tenant-v4"), "antiSpoof", "Strict", "ipv4", v4,
				"consumerNamespaceSelector", map[string]any{}))), msg)
			expectRejected(create(pool(infraV6, with(entry("tenant-mac"), "mtu", int64(9000),
				"consumerNamespaceSelector", team))), msg)
			untaggedSeg := map[string]any{"mode": "Untagged"}
			expectRejected(create(pool(with(infraV6, "segmentation", untaggedSeg, "physicalNetwork", "lab"),
				with(entry("tenant-v4"), "segmentation", untaggedSeg, "physicalNetwork", "lab", "antiSpoof", "Strict",
					"ipv4", v4, "consumerNamespaceSelector", map[string]any{}))), msg)
			Expect(create(pool(infraV6, with(entry("tenant-mac"), "segmentation", map[string]any{"mode": "Access", "vlanID": int64(121)},
				"consumerNamespaceSelector", team)))).To(Succeed())
			Expect(create(pool(infraV6, with(entry("tenant-mac"), "physicalNetwork", "storage",
				"consumerNamespaceSelector", team)))).To(Succeed())

			// Gratuitous ARP: a shared MACOnly entry next to a shared
			// IPv4-only Strict one on one segment is refused (MACOnly binds
			// no IP address); so is a MACOnly entry next to an unshared
			// Strict one. Segments of one mode are admitted: two IPv4-only
			// Strict entries, or two MACOnly entries (no inter-tenant
			// protection, documented, not refused).
			tenantV4 := with(entry("tenant-v4"), "antiSpoof", "Strict", "ipv4", v4, "consumerNamespaceSelector", team)
			expectRejected(create(pool(tenantV4, with(entry("tenant-mac"), "consumerNamespaceSelector", team))), msg)
			expectRejected(create(pool(with(tenantV4, "consumerNamespaceSelector", nil),
				with(entry("tenant-mac"), "consumerNamespaceSelector", team))), msg)
			Expect(create(pool(tenantV4, with(entry("tenant-v4b"), "antiSpoof", "Strict",
				"ipv4", map[string]any{"prefixes": []any{"198.51.100.0/24"}}, "consumerNamespaceSelector", team)))).To(Succeed())
			Expect(create(pool(with(entry("tenant-mac"), "consumerNamespaceSelector", team),
				with(entry("tenant-mac-b"), "consumerNamespaceSelector", map[string]any{})))).To(Succeed())
			// Adding a MACOnly entry next to a stored shared Strict one is
			// refused, though the Strict entry is unchanged.
			sv := pool(tenantV4)
			Expect(create(sv)).To(Succeed())
			ssv := get(sv)
			svNets, _, _ := unstructured.NestedSlice(ssv.Object, "spec", "networks")
			Expect(unstructured.SetNestedSlice(ssv.Object, append(svNets, entry("infra-mac")), "spec", "networks")).To(Succeed())
			expectRejected(k8sClient.Update(ctx, ssv), msg)

			// Adding a Strict IPv6 entry next to a shared MACOnly one is
			// refused, though the MACOnly entry is unchanged.
			m := pool(with(entry("tenant-mac"), "consumerNamespaceSelector", team))
			Expect(create(m)).To(Succeed())
			sm := get(m)
			nets, _, _ := unstructured.NestedSlice(sm.Object, "spec", "networks")
			Expect(unstructured.SetNestedSlice(sm.Object, append(nets, infraV6), "spec", "networks")).To(Succeed())
			expectRejected(k8sClient.Update(ctx, sm), msg)
		})

		It("requires at least one prefix for antiSpoof Strict", func() {
			const msg = "antiSpoof Strict needs at least one ipv4 or ipv6 prefix"
			expectRejected(create(pool(with(entry("tenant-a"), "antiSpoof", "Strict"))), msg)
			expectRejected(create(pool(with(entry("tenant-a"), "antiSpoof", "Strict",
				"ipv4", map[string]any{"reserved": []any{"192.0.2.1"}}))), msg)
			expectRejected(create(pool(with(entry("tenant-a"), "antiSpoof", "Strict",
				"ipv4", map[string]any{"prefixes": []any{}}, "ipv6", map[string]any{}))), msg)
			Expect(create(pool(with(entry("tenant-a"), "antiSpoof", "Strict",
				"ipv6", map[string]any{"prefixes": []any{"2001:db8::/64"}})))).To(Succeed())
		})

		It("ties vlanID to the segmentation mode", func() {
			const msg = "vlanID is required for mode Access and forbidden for mode Untagged"
			expectRejected(create(pool(with(entry("tenant-a"), "segmentation", map[string]any{"mode": "Access"}))), msg)
			expectRejected(create(pool(with(entry("tenant-a"),
				"segmentation", map[string]any{"mode": "Untagged", "vlanID": int64(5)}))), msg)
			expectRejected(create(pool(with(entry("tenant-a"),
				"segmentation", map[string]any{"mode": "Trunk"}))), "Unsupported value")
			expectRejected(create(pool(with(entry("tenant-a"),
				"segmentation", map[string]any{"mode": "Access", "vlanID": int64(4095)}))), "vlanID")
		})

		It("bounds the entry fields", func() {
			expectRejected(create(pool(with(entry("tenant-a"), "mtu", int64(1279)))), "mtu")
			expectRejected(create(pool(with(entry("tenant-a"), "mtu", int64(9217)))), "mtu")
			expectRejected(create(pool(with(entry("tenant-a"), "physicalNetwork", "Data_Center"))), "physicalNetwork")
			expectRejected(create(pool(with(entry("tenant-a"), "physicalNetwork", fmt.Sprintf("p%032d", 0)))), "physicalNetwork")
			expectRejected(create(pool(with(entry("tenant-a"), "antiSpoof", "Lax"))), "Unsupported value")
			expectRejected(create(pool(with(entry("tenant-a"), "macPolicy", map[string]any{"tenantSupplied": "Maybe"}))), "Unsupported value")
			expectRejected(create(pool(with(entry("tenant-a"),
				"ipv4", map[string]any{"prefixes": []any{"192.0.2.0/24", "192.0.2.0/24"}}))), "Duplicate value")
		})

		It("requires catalogue entry names to be unique, descriptive items included", func() {
			const msg = "catalogue entry names must be unique in spec.networks"
			expectRejected(create(pool(entry("tenant-a"), entry("tenant-a"))), msg)
			expectRejected(create(pool(map[string]any{"name": "tenant-a"}, entry("tenant-a"))), msg)
			// Duplicate descriptive items keep being accepted, as before.
			Expect(create(pool(map[string]any{"name": "br0"}, map[string]any{"name": "br0"}, entry("tenant-a")))).To(Succeed())
		})

		It("caps spec.networks at 128 items", func() {
			items := make([]any, 129)
			for i := range items {
				items[i] = map[string]any{"name": fmt.Sprintf("br%d", i)}
			}
			expectRejected(create(pool(items...)), "spec.networks: Too many")
			Expect(create(pool(items[:128]...))).To(Succeed())
		})

		It("keeps an entry's physicalNetwork, segmentation, mtu and antiSpoof immutable", func() {
			const msg = "a catalogue entry's physicalNetwork, segmentation, mtu and antiSpoof are immutable"
			for name, changed := range map[string]map[string]any{
				"physicalNetwork":  with(entry("tenant-a"), "physicalNetwork", "other"),
				"vlanID":           with(entry("tenant-a"), "segmentation", map[string]any{"mode": "Access", "vlanID": int64(121)}),
				"mode":             with(entry("tenant-a"), "segmentation", map[string]any{"mode": "Untagged"}),
				"mtu":              with(entry("tenant-a"), "mtu", int64(9000)),
				"antiSpoof":        with(entry("tenant-a"), "antiSpoof", "None"),
				"made descriptive": {"name": "tenant-a"},
			} {
				u := pool(entry("tenant-a"))
				Expect(create(u)).To(Succeed(), name)
				cur := get(u)
				Expect(unstructured.SetNestedSlice(cur.Object, []any{changed}, "spec", "networks")).To(Succeed())
				expectRejected(k8sClient.Update(ctx, cur), msg)
			}
		})

		It("allows mutable entry fields to change and entries to be added, removed or created from a descriptive item", func() {
			u := pool(map[string]any{"name": "tenant-b"}, entry("tenant-a"))
			Expect(create(u)).To(Succeed())
			cur := get(u)
			Expect(unstructured.SetNestedSlice(cur.Object, []any{
				with(entry("tenant-b")),
				with(entry("tenant-a"),
					"ipv4", map[string]any{"prefixes": []any{"192.0.2.0/24"}},
					"consumerNamespaceSelector", map[string]any{"matchLabels": map[string]any{"team": "a"}},
					"macPolicy", map[string]any{"tenantSupplied": "Allow"}),
			}, "spec", "networks")).To(Succeed())
			Expect(k8sClient.Update(ctx, cur)).To(Succeed())
			cur = get(u)
			Expect(unstructured.SetNestedSlice(cur.Object, []any{with(entry("tenant-b"))}, "spec", "networks")).To(Succeed())
			Expect(k8sClient.Update(ctx, cur)).To(Succeed())
			cur = get(u)
			unstructured.RemoveNestedField(cur.Object, "spec", "networks")
			Expect(k8sClient.Update(ctx, cur)).To(Succeed())
		})

		It("stores an old-shape HostPool unchanged and keeps updating it", func() {
			networks := []any{map[string]any{"name": "br-vlan100"}, map[string]any{"name": "br-storage"}}
			u := pool(networks...)
			Expect(create(u)).To(Succeed())
			cur := get(u)
			got, _, _ := unstructured.NestedSlice(cur.Object, "spec", "networks")
			Expect(got).To(Equal(networks), "no new field may be materialised on a name-only item")
			cur.SetLabels(map[string]string{"touched": "true"})
			Expect(k8sClient.Update(ctx, cur)).To(Succeed())
			got, _, _ = unstructured.NestedSlice(get(u).Object, "spec", "networks")
			Expect(got).To(Equal(networks))
		})
	})

	Context("VMNetworkAttachment spec.network.cloudHypervisor", func() {
		attachment := func(network map[string]any) *unstructured.Unstructured {
			return newObj("VMNetworkAttachment", "netcat-att", map[string]any{"network": network})
		}

		It("accepts a cloudHypervisor block and leaves the top-level mtu at its default", func() {
			u := attachment(map[string]any{"cloudHypervisor": map[string]any{"catalogEntry": "tenant-a"}})
			Expect(create(u)).To(Succeed())
			network, _, _ := unstructured.NestedMap(get(u).Object, "spec", "network")
			Expect(network["mtu"]).To(BeEquivalentTo(1500))
			Expect(network["cloudHypervisor"]).To(Equal(map[string]any{"catalogEntry": "tenant-a"}),
				"no default may be materialised inside the cloudHypervisor block")
			Expect(create(attachment(map[string]any{
				"cloudHypervisor": map[string]any{"catalogEntry": "tenant-a", "mtu": int64(9000)}, "mtu": int64(1500),
			}))).To(Succeed())
		})

		It("refuses a top-level mtu other than 1500 with a cloudHypervisor block", func() {
			expectRejected(create(attachment(map[string]any{
				"cloudHypervisor": map[string]any{"catalogEntry": "tenant-a"}, "mtu": int64(9000),
			})), "with a cloudHypervisor block, set the guest MTU in cloudHypervisor.mtu")
			// Without the block, the top-level mtu keeps its old meaning.
			Expect(create(attachment(map[string]any{"libvirt": map[string]any{"networkName": "default"}, "mtu": int64(9000)}))).To(Succeed())
		})

		It("bounds catalogEntry and the guest mtu", func() {
			for _, bad := range []map[string]any{
				{"catalogEntry": "Tenant_A"},
				{"catalogEntry": fmt.Sprintf("%064d", 0)},
				{"catalogEntry": "tenant-a", "mtu": int64(1279)},
				{"catalogEntry": "tenant-a", "mtu": int64(9217)},
				{},
			} {
				err := create(attachment(map[string]any{"cloudHypervisor": bad}))
				Expect(err).To(HaveOccurred(), "%v", bad)
				Expect(apierrors.IsInvalid(err)).To(BeTrue(), "%v", err)
			}
		})

		It("keeps catalogEntry immutable and the block in place once set", func() {
			const msg = "cloudHypervisor.catalogEntry is immutable"
			u := attachment(map[string]any{"cloudHypervisor": map[string]any{"catalogEntry": "tenant-a"}})
			Expect(create(u)).To(Succeed())

			cur := get(u)
			Expect(unstructured.SetNestedField(cur.Object, "tenant-b", "spec", "network", "cloudHypervisor", "catalogEntry")).To(Succeed())
			expectRejected(k8sClient.Update(ctx, cur), msg)

			cur = get(u)
			unstructured.RemoveNestedField(cur.Object, "spec", "network", "cloudHypervisor")
			expectRejected(k8sClient.Update(ctx, cur), msg)

			cur = get(u)
			Expect(unstructured.SetNestedField(cur.Object, int64(1400), "spec", "network", "cloudHypervisor", "mtu")).To(Succeed())
			Expect(k8sClient.Update(ctx, cur)).To(Succeed(), "the guest mtu is mutable")
		})

		It("lets an attachment without the block gain one, and stores an old-shape attachment unchanged", func() {
			network := map[string]any{
				"type":    "bridged",
				"mtu":     int64(1500),
				"libvirt": map[string]any{"networkName": "default", "model": "virtio"},
			}
			u := attachment(network)
			Expect(create(u)).To(Succeed())
			got, _, _ := unstructured.NestedMap(get(u).Object, "spec", "network")
			Expect(got).To(Equal(network), "no new field may be materialised on an old-shape attachment")

			cur := get(u)
			Expect(unstructured.SetNestedField(cur.Object, map[string]any{"catalogEntry": "tenant-a"},
				"spec", "network", "cloudHypervisor")).To(Succeed())
			Expect(k8sClient.Update(ctx, cur)).To(Succeed())
		})
	})

	Context("VirtualMachine spec.networks[].addresses", func() {
		vm := func(networks ...any) *unstructured.Unstructured {
			return newObj("VirtualMachine", "netcat-vm", map[string]any{
				"providerRef": map[string]any{"name": "ch"},
				"classRef":    map[string]any{"name": "small"},
				"imageRef":    map[string]any{"name": "ubuntu"},
				"networks":    networks,
			})
		}
		addr := func(a string, prefix int64) map[string]any { return map[string]any{"address": a, "prefix": prefix} }

		It("accepts IPv4 and IPv6 addresses with their prefix lengths", func() {
			Expect(create(vm(map[string]any{
				"name":      "net0",
				"addresses": []any{addr("192.0.2.10", 24), addr("2001:db8::10", 64), addr("2001:db8::11", 128), addr("192.0.2.11", 32)},
			}))).To(Succeed())
		})

		It("refuses addresses together with ipAddress", func() {
			expectRejected(create(vm(map[string]any{
				"name": "net0", "ipAddress": "192.0.2.10", "prefix": int64(24),
				"addresses": []any{addr("192.0.2.11", 24)},
			})), "set either ipAddress/prefix or addresses, not both")
		})

		It("bounds the prefix by the address family", func() {
			const msg = "prefix must be at most 32 for IPv4 and at most 128 for IPv6"
			expectRejected(create(vm(map[string]any{"name": "net0", "addresses": []any{addr("192.0.2.10", 33)}})), msg)
			expectRejected(create(vm(map[string]any{"name": "net0", "addresses": []any{addr("2001:db8::10", 129)}})), "prefix")
			expectRejected(create(vm(map[string]any{"name": "net0", "addresses": []any{addr("2001:db8::10", 0)}})), "prefix")
		})

		It("bounds the address list and its syntax", func() {
			many := make([]any, 9)
			for i := range many {
				many[i] = addr(fmt.Sprintf("192.0.2.%d", i+10), 24)
			}
			expectRejected(create(vm(map[string]any{"name": "net0", "addresses": many})), "Too many")
			expectRejected(create(vm(map[string]any{"name": "net0", "addresses": []any{addr("192.0.2.0/24", 24)}})), "address")
			expectRejected(create(vm(map[string]any{"name": "net0", "addresses": []any{addr("fe80::1%eth0", 64)}})), "address")
		})

		It("stores an old-shape VM with ipAddress/prefix unchanged", func() {
			nic := map[string]any{
				"name": "net0", "networkRef": map[string]any{"name": "lan"},
				"ipAddress": "192.0.2.10", "prefix": int64(24), "gateway": "192.0.2.1", "dns": "192.0.2.53",
				"macAddress": "02:00:00:00:00:01",
			}
			u := vm(nic)
			Expect(create(u)).To(Succeed())
			got, _, _ := unstructured.NestedSlice(get(u).Object, "spec", "networks")
			Expect(got).To(Equal([]any{nic}), "no new field may be materialised on an old-shape NIC")
			cur := get(u)
			cur.SetLabels(map[string]string{"touched": "true"})
			Expect(k8sClient.Update(ctx, cur)).To(Succeed())
		})
	})
})
