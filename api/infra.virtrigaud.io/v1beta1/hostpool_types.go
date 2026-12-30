/*
Copyright 2025.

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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Pool scheduling strategies (HostPoolSpec.Strategy).
const (
	// PoolStrategySpread spreads VMs across hosts to balance load. This is the
	// default strategy.
	PoolStrategySpread = "Spread"
	// PoolStrategyBinPack packs VMs onto the fewest hosts to maximize
	// consolidation.
	PoolStrategyBinPack = "BinPack"
)

// Intra-cluster migration storage modes (PoolMigrationPolicy.DefaultStorageMode).
// The policy is recorded but not acted on in this release (see
// PoolMigrationPolicy).
const (
	// MigrationStorageModeShared transfers RAM + device state only; both hosts
	// see the same disk at the same path. This is the default and the clean case.
	MigrationStorageModeShared = "shared"
	// MigrationStorageModeBlockAll is libvirt live block migration of the full
	// disk (--copy-storage-all) when the disk is host-local and the VM must stay
	// up.
	MigrationStorageModeBlockAll = "block_all"
	// MigrationStorageModeBlockInc is libvirt incremental live block migration
	// (--copy-storage-inc).
	MigrationStorageModeBlockInc = "block_inc"
	// MigrationStorageModeStageCopy is a cold copy through a staging location for
	// tolerate-downtime local-disk moves (intra-cluster qcow2->qcow2, no format
	// conversion).
	MigrationStorageModeStageCopy = "stage_copy"
)

// OvercommitRatios are the CPU and memory overcommit ratios applied when
// computing a pool's allocatable capacity. Ratios are expressed as decimal
// strings (e.g. "4.0") to keep floating-point values out of the API surface.
type OvercommitRatios struct {
	// CPU is the vCPU overcommit ratio (e.g. "4.0" = up to 4 vCPU per physical
	// core). Empty means no CPU overcommit ("1.0").
	// +optional
	CPU string `json:"cpu,omitempty"`

	// Memory is the memory overcommit ratio (e.g. "1.0" = no memory overcommit).
	// Empty means no memory overcommit ("1.0").
	// +optional
	Memory string `json:"memory,omitempty"`
}

// StoragePoolRef names a shared or local storage pool available in a HostPool.
// Per-host visibility is asserted via Host.spec.labels. VirtRigaud consumes
// pre-set-up storage; it does not deploy it. The list is descriptive in this
// release: no controller reads it.
type StoragePoolRef struct {
	// Name is the storage pool name (e.g. a libvirt pool name or an NFS export
	// identifier). A matching Host.spec.labels entry asserts per-host visibility.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
}

// Catalogue anti-spoofing modes (PoolNetworkRef.AntiSpoof).
const (
	// NetworkAntiSpoofNone enforces no anti-spoofing and provides NO
	// isolation, not even between VMs of one namespace: a VM on the entry can
	// send frames with any source MAC or IP address and impersonate any other
	// VM or host on the segment. Allowed only on an entry that grants no other
	// namespace (no consumerNamespaceSelector); never use it where isolation
	// matters.
	NetworkAntiSpoofNone = "None"
	// NetworkAntiSpoofMACOnly enforces, on the VM's TAP before the bridge: the
	// source MAC and the ARP sender MAC (the NIC's own; the ARP hardware type
	// must be Ethernet); the drop of DHCP and DHCPv6 server messages, router
	// advertisements, redirects and router renumbering sent by the VM; the
	// drop of VLAN-tagged frames; and an ethertype allow-list (ARP, IPv4,
	// IPv6). IP source addresses are NOT checked, and neither are the
	// link-layer address options of neighbour-discovery messages: a VM can
	// claim any IPv4 or IPv6 address on its segment, link-local included.
	NetworkAntiSpoofMACOnly = "MACOnly"
	// NetworkAntiSpoofStrict enforces MACOnly plus IP source addresses. IPv4:
	// only the VM's claimed static addresses may be the source of IPv4
	// packets and the sender address of ARP messages (apart from a DHCPv4
	// discovery from 0.0.0.0 and an ARP probe). IPv6, for a NIC with no
	// claimed IPv6 address: no IPv6 at all is sent (link-local, neighbour
	// discovery, duplicate address detection and multicast listener reports
	// included). IPv6, for a NIC with a claimed IPv6 address: only its claimed
	// static addresses and the one link-local address its MAC gives (modified
	// EUI-64) may be the source of IPv6 packets (apart from :: for duplicate
	// address detection and multicast listener reports) and the target of
	// neighbour advertisements and duplicate address detection. A guest that
	// makes its link-local address another way (stable privacy or random)
	// cannot use that address. A host whose net helper is of an earlier
	// version still lets such a VM use any link-local address, another VM's
	// or the gateway's included, and its report does not say so. The tenant
	// boundary is therefore the
	// layer 2 segment, not the entry: entries of a segment (the same
	// physicalNetwork and segmentation) may be granted to other namespaces
	// only when every entry of the segment is Strict without ipv6 prefixes
	// (or every one is MACOnly, which protects no IP address between
	// tenants); otherwise every entry of the segment is usable only by VMs of
	// the HostPool's own namespace (no consumerNamespaceSelector). A VM with
	// no static address cannot send IP traffic other than DHCPv4 discovery.
	NetworkAntiSpoofStrict = "Strict"
)

// Catalogue segmentation modes (NetworkSegmentation.Mode).
const (
	// NetworkSegmentationAccess makes the VM's TAP an untagged access port of
	// exactly one VLAN (NetworkSegmentation.VLANID).
	NetworkSegmentationAccess = "Access"
	// NetworkSegmentationUntagged puts the VM on the untagged segment of a
	// physical network whose bridge does not filter VLANs.
	NetworkSegmentationUntagged = "Untagged"
)

// Catalogue tenant MAC policies (CatalogMACPolicy.TenantSupplied).
const (
	// MACPolicyDeny refuses a tenant-supplied spec.networks[].macAddress; the
	// manager generates a stable MAC for the NIC. This is the default.
	MACPolicyDeny = "Deny"
	// MACPolicyAllow uses a tenant-supplied, locally administered unicast
	// spec.networks[].macAddress once it is claimed on the physical network.
	MACPolicyAllow = "Allow"
)

// PoolNetworkRef names a network available in a HostPool. An item with
// physicalNetwork set is a network catalogue entry: the administrator's
// definition of a network that VMs of a cloudhypervisor Provider (development
// builds) attach to through VMNetworkAttachment
// spec.network.cloudHypervisor.catalogEntry. An item without physicalNetwork
// is descriptive (as before): per-host presence is asserted via
// Host.spec.labels and no controller reads it.
//
// In this release the API server and the HostPool admission webhook validate
// catalogue entries; no controller resolves, grants or enforces them yet.
// Cloud Hypervisor networking is limited to development builds: release
// builds validate these fields but never act on them.
//
// +kubebuilder:validation:XValidation:rule="has(self.physicalNetwork) == has(self.segmentation) && has(self.physicalNetwork) == has(self.mtu) && has(self.physicalNetwork) == has(self.antiSpoof)",message="physicalNetwork, segmentation, mtu and antiSpoof are set together (a catalogue entry) or not at all"
// +kubebuilder:validation:XValidation:rule="has(self.physicalNetwork) || (!has(self.ipv4) && !has(self.ipv6) && !has(self.macPolicy) && !has(self.consumerNamespaceSelector))",message="ipv4, ipv6, macPolicy and consumerNamespaceSelector are only valid on a catalogue entry (physicalNetwork set)"
// +kubebuilder:validation:XValidation:rule="!has(self.physicalNetwork) || self.name.matches('^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$')",message="a catalogue entry's name must be a DNS label (at most 63 characters)"
// +kubebuilder:validation:XValidation:rule="!has(self.antiSpoof) || self.antiSpoof != 'None' || !has(self.consumerNamespaceSelector)",message="antiSpoof None may not be granted to other namespaces: remove consumerNamespaceSelector or use MACOnly or Strict"
// +kubebuilder:validation:XValidation:rule="!has(self.antiSpoof) || self.antiSpoof != 'Strict' || (has(self.ipv4) && has(self.ipv4.prefixes) && size(self.ipv4.prefixes) > 0) || (has(self.ipv6) && has(self.ipv6.prefixes) && size(self.ipv6.prefixes) > 0)",message="antiSpoof Strict needs at least one ipv4 or ipv6 prefix"
type PoolNetworkRef struct {
	// Name is the network name. For a descriptive item it is, for example, the
	// bridge name shared across the pool, and a matching Host.spec.labels entry
	// asserts per-host presence. For a catalogue entry it is the entry's
	// identifier that tenants name in catalogEntry (a DNS label).
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`

	// PhysicalNetwork is the opaque identifier of the physical network the
	// entry's NICs attach to. Each host's agent maps it to a bridge in its own
	// configuration and reports whether it can realise it. Setting it makes
	// the item a catalogue entry. Immutable per entry name.
	// +optional
	// +kubebuilder:validation:MaxLength=32
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([a-z0-9-]{0,30}[a-z0-9])?$`
	PhysicalNetwork string `json:"physicalNetwork,omitempty"`

	// Segmentation is the entry's place on the physical network. Required on a
	// catalogue entry. Immutable per entry name.
	// +optional
	Segmentation *NetworkSegmentation `json:"segmentation,omitempty"`

	// MTU is the physical network's MTU for this entry (1280 to 9216): the MTU
	// of the bridge and of every VM TAP. A host whose physical network has
	// another MTU cannot realise the entry. It bounds the tenant's guest MTU.
	// Required on a catalogue entry. Immutable per entry name.
	// +optional
	// +kubebuilder:validation:Minimum=1280
	// +kubebuilder:validation:Maximum=9216
	MTU *int32 `json:"mtu,omitempty"`

	// AntiSpoof is what the host enforces on every NIC of the entry: None
	// (nothing; provides no isolation), MACOnly or Strict. A host that cannot
	// enforce it cannot realise the entry, so a VM is never placed where its
	// entry would be weakened.
	// Required on a catalogue entry. Immutable per entry name.
	// +optional
	// +kubebuilder:validation:MaxLength=8
	// +kubebuilder:validation:Enum=None;MACOnly;Strict
	AntiSpoof string `json:"antiSpoof,omitempty"`

	// IPv4 bounds the static IPv4 addresses VMs may configure on the entry.
	// Absent: no static IPv4 address is permitted.
	// +optional
	IPv4 *CatalogAddressPolicy `json:"ipv4,omitempty"`

	// IPv6 bounds the static IPv6 addresses VMs may configure on the entry.
	// Absent: no static IPv6 address is permitted.
	// +optional
	IPv6 *CatalogAddressPolicy `json:"ipv6,omitempty"`

	// MACPolicy says whether tenants may supply a NIC's MAC. Absent: Deny.
	// +optional
	MACPolicy *CatalogMACPolicy `json:"macPolicy,omitempty"`

	// ConsumerNamespaceSelector selects the namespaces, other than the
	// HostPool's own, whose VMNetworkAttachments may name this entry. It has
	// the semantics of Provider spec.consumerNamespaceSelector:
	//   - unset (the default): only the HostPool's own namespace;
	//   - {} (an empty selector): EVERY namespace;
	//   - matchLabels / matchExpressions: the namespaces whose labels match.
	// A namespace must also be allowed to use the Provider itself. Whoever can
	// label namespaces controls this grant. Not allowed with antiSpoof None,
	// which provides no isolation, nor on an entry of a segment (the same
	// physicalNetwork and segmentation) that holds an antiSpoof Strict entry
	// with ipv6 prefixes (that entry included) or entries of more than one
	// antiSpoof mode: an older host does not bind IPv6 link-local addresses to the
	// NIC and MACOnly binds no IP address, so the tenant boundary is the
	// segment (a selector stored before this rule existed grants no other
	// namespace).
	// +optional
	ConsumerNamespaceSelector *metav1.LabelSelector `json:"consumerNamespaceSelector,omitempty"`
}

// NetworkSegmentation is a catalogue entry's segmentation on its physical
// network.
// +kubebuilder:validation:XValidation:rule="self.mode == 'Access' ? has(self.vlanID) : !has(self.vlanID)",message="vlanID is required for mode Access and forbidden for mode Untagged"
type NetworkSegmentation struct {
	// Mode is Access (one access VLAN) or Untagged (a bridge that does not
	// filter VLANs). Trunk ports are not supported.
	// +kubebuilder:validation:MaxLength=8
	// +kubebuilder:validation:Enum=Access;Untagged
	Mode string `json:"mode"`

	// VLANID is the access VLAN (1 to 4094) for mode Access.
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=4094
	VLANID *int32 `json:"vlanID,omitempty"`
}

// CatalogAddressPolicy bounds the static addresses of one IP family on a
// catalogue entry. Addresses are configured by tenants on the VirtualMachine
// (spec.networks[].addresses); this policy only bounds them. The HostPool
// admission webhook checks that every prefix and reserved item parses, is in
// canonical form and is of the policy's family, that the prefixes do not
// overlap and that every reserved item lies inside a prefix.
type CatalogAddressPolicy struct {
	// Prefixes are the CIDRs (canonical, host bits zero, for example
	// 192.0.2.0/24 or 2001:db8:1::/64) a configured address must be inside.
	// Empty: no address of this family is permitted.
	// +optional
	// +kubebuilder:validation:MaxItems=16
	// +listType=set
	// +kubebuilder:validation:items:MaxLength=43
	Prefixes []string `json:"prefixes,omitempty"`

	// Reserved are addresses or CIDRs inside the prefixes that no VM may
	// configure: gateways, routers, DHCP servers, other infrastructure. The
	// IPv4 network and broadcast addresses of each prefix are always
	// reserved.
	// +optional
	// +kubebuilder:validation:MaxItems=64
	// +listType=set
	// +kubebuilder:validation:items:MaxLength=43
	Reserved []string `json:"reserved,omitempty"`
}

// CatalogMACPolicy is a catalogue entry's tenant MAC policy.
type CatalogMACPolicy struct {
	// TenantSupplied is Deny (spec.networks[].macAddress is refused; the
	// manager generates a stable MAC) or Allow (a locally administered unicast
	// macAddress is used, after it is claimed on the physical network).
	// Defaults to Deny.
	// +optional
	// +kubebuilder:default=Deny
	// +kubebuilder:validation:MaxLength=5
	// +kubebuilder:validation:Enum=Deny;Allow
	TenantSupplied string `json:"tenantSupplied,omitempty"`
}

// PoolMigrationPolicy is the default migration policy for VMs in a HostPool.
// The API records it, but no controller reads it in this release: there is no
// live migration between the hosts of a pool, so none of these fields has an
// effect.
type PoolMigrationPolicy struct {
	// This is a defaulted bool and deliberately carries NO omitempty: with
	// omitempty an explicit false would be dropped on marshal and the apiserver
	// would re-apply the true default.

	// DefaultLive requests live (RAM-transfer) migration by default. When false,
	// migrations tolerate downtime and may fall back to stage_copy. Defaults
	// true. Accepted but not acted on in this release.
	// +optional
	// +kubebuilder:default=true
	DefaultLive bool `json:"defaultLive"`

	// DefaultStorageMode selects the intra-cluster data path. Defaults to shared.
	// Accepted but not acted on in this release.
	// +optional
	// +kubebuilder:default=shared
	// +kubebuilder:validation:Enum=shared;block_all;block_inc;stage_copy
	DefaultStorageMode string `json:"defaultStorageMode,omitempty"`

	// RequireTLS would force QEMU-native --tls on the migration data path.
	// Defaults false. Accepted but not acted on in this release.
	// +optional
	// +kubebuilder:default=false
	RequireTLS bool `json:"requireTLS,omitempty"`

	// BandwidthMbps optionally caps migration bandwidth in Mbps. Accepted but not
	// acted on in this release.
	// +optional
	// +kubebuilder:validation:Minimum=1
	BandwidthMbps *int32 `json:"bandwidthMbps,omitempty"`

	// MaxDowntimeMs optionally caps the tolerated switchover downtime in
	// milliseconds. Accepted but not acted on in this release.
	// +optional
	// +kubebuilder:validation:Minimum=1
	MaxDowntimeMs *int32 `json:"maxDowntimeMs,omitempty"`
}

// HostPoolSpec is admin-authored cluster policy for a named group of Hosts under
// one clustered Provider: scheduling strategy, overcommit, storage/network
// references, and the default migration policy. Only strategy and overcommit
// affect placement in this release.
//
// Same-namespace model (security): a HostPool lives in its clustered Provider's
// namespace, alongside that Provider's Hosts, so ProviderRef is a
// LocalObjectReference (see HostSpec).
type HostPoolSpec struct {
	// ProviderRef is the clustered Provider that owns this pool. It must be in
	// the HostPool's own namespace (no cross-namespace pool injection).
	ProviderRef LocalObjectReference `json:"providerRef"`

	// Strategy is the scheduling strategy for VMs placed in this pool: Spread
	// balances VMs across the hosts, BinPack fills the fewest hosts first.
	// Defaults to Spread.
	// +optional
	// +kubebuilder:default=Spread
	// +kubebuilder:validation:Enum=Spread;BinPack
	Strategy string `json:"strategy,omitempty"`

	// Overcommit ratios the scheduler applies to each host's CPU and memory when
	// it checks whether a new VM fits.
	// +optional
	Overcommit *OvercommitRatios `json:"overcommit,omitempty"`

	// StoragePools are the named shared/local storage pools available in this
	// pool. Per-host visibility is asserted via Host.spec.labels. Consumed, not
	// deployed, by VirtRigaud. Descriptive: no controller reads this list.
	// +optional
	StoragePools []StoragePoolRef `json:"storagePools,omitempty"`

	// Networks are the pool's networks. Items with physicalNetwork are the
	// network catalogue for cloudhypervisor Providers (development builds);
	// other items are descriptive (no controller reads them). At most 128
	// items; catalogue entry names are unique, and an entry's
	// physicalNetwork, segmentation, mtu and antiSpoof cannot be changed
	// (add a new entry instead).
	// +optional
	// +kubebuilder:validation:MaxItems=128
	// +kubebuilder:validation:XValidation:rule="self.filter(x, has(x.physicalNetwork)).all(x, self.filter(y, y.name == x.name).size() == 1)",message="catalogue entry names must be unique in spec.networks"
	// +kubebuilder:validation:XValidation:rule="self.all(x, !has(x.physicalNetwork) || !has(x.consumerNamespaceSelector) || !self.exists(y, has(y.physicalNetwork) && y.physicalNetwork == x.physicalNetwork && y.segmentation == x.segmentation && (y.antiSpoof != x.antiSpoof || (y.antiSpoof == 'Strict' && has(y.ipv6) && has(y.ipv6.prefixes) && size(y.ipv6.prefixes) > 0))))",message="an entry on the same physicalNetwork and segmentation as an antiSpoof Strict entry with ipv6 prefixes (that entry included), or as an entry of another antiSpoof mode, may not be granted to other namespaces: an older host does not bind IPv6 link-local addresses to the NIC, and MACOnly binds no IP address, so a VM could claim another namespace's addresses on the segment; remove consumerNamespaceSelector, or move one of the entries to another segment"
	// +kubebuilder:validation:XValidation:rule="oldSelf.all(o, !has(o.physicalNetwork) || self.all(n, n.name != o.name || (has(n.physicalNetwork) && n.physicalNetwork == o.physicalNetwork && n.segmentation == o.segmentation && n.mtu == o.mtu && n.antiSpoof == o.antiSpoof)))",message="a catalogue entry's physicalNetwork, segmentation, mtu and antiSpoof are immutable; add a new entry and move VMs to it"
	Networks []PoolNetworkRef `json:"networks,omitempty"`

	// Migration is the default migration policy for VMs in this pool. Accepted but
	// not acted on in this release.
	// +optional
	Migration *PoolMigrationPolicy `json:"migration,omitempty"`
}

// HostPoolStatus aggregates member-host counts and readiness for the pool. The
// HostPool controller writes it whenever a member Host joins, leaves, or
// changes health, schedulability, providerRef or deletion state. Its Ready
// condition is True when SchedulableHosts > 0.
//
// A count of 0 (an empty pool, or no schedulable host) is written as 0 rather
// than omitted, so it shows in the status and in the kubectl get columns.
type HostPoolStatus struct {
	// TotalHosts is the number of Hosts whose spec.poolRef points at this pool.
	// Only Hosts in the pool's own namespace are members (the same-namespace
	// model); a Host being deleted is counted until it is gone.
	// +optional
	TotalHosts int32 `json:"totalHosts"`

	// ReadyHosts is the number of member Hosts reporting Health=Ready.
	// +optional
	ReadyHosts int32 `json:"readyHosts"`

	// SchedulableHosts is the number of member Hosts that are both Health=Ready
	// and spec.schedulable=true, and that the scheduler can therefore place a
	// new VM on: a Host being deleted, or one whose spec.providerRef is not the
	// pool's Provider, is never a placement target and is not counted.
	// +optional
	SchedulableHosts int32 `json:"schedulableHosts"`

	// ObservedGeneration reflects the generation of the HostPool spec observed by
	// the controller.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Conditions represent the latest available observations of the pool's state.
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

//+kubebuilder:object:root=true
//+kubebuilder:subresource:status
//+kubebuilder:resource:shortName=hp
//+kubebuilder:printcolumn:name="Strategy",type=string,JSONPath=`.spec.strategy`
//+kubebuilder:printcolumn:name="Provider",type=string,JSONPath=`.spec.providerRef.name`
//+kubebuilder:printcolumn:name="Total",type=integer,JSONPath=`.status.totalHosts`,description="Member Hosts (spec.poolRef names this pool)"
//+kubebuilder:printcolumn:name="Ready",type=integer,JSONPath=`.status.readyHosts`,description="Member Hosts reporting Health=Ready"
//+kubebuilder:printcolumn:name="Schedulable",type=integer,JSONPath=`.status.schedulableHosts`,description="Member Hosts the scheduler can place a new VM on"
//+kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// HostPool is the Schema for the hostpools API: a named group of Hosts under one
// clustered Provider, carrying cluster scheduling and migration policy. It does
// not affect single-host (spec.topology=single) providers.
type HostPool struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   HostPoolSpec   `json:"spec,omitempty"`
	Status HostPoolStatus `json:"status,omitempty"`
}

//+kubebuilder:object:root=true

// HostPoolList contains a list of HostPool.
type HostPoolList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []HostPool `json:"items"`
}

func init() {
	SchemeBuilder.Register(&HostPool{}, &HostPoolList{})
}
