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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Claim types (NetworkAddressClaimSpec.Type).
const (
	// NetworkClaimTypeIPv4 claims an IPv4 address on a segment.
	NetworkClaimTypeIPv4 = "IPv4"
	// NetworkClaimTypeIPv6 claims an IPv6 address on a segment.
	NetworkClaimTypeIPv6 = "IPv6"
	// NetworkClaimTypeMAC claims a MAC address on a physical network.
	NetworkClaimTypeMAC = "MAC"
)

// Claim phases (NetworkAddressClaimStatus.Phase). An empty phase is a claim
// created by the manager whose first status write has not happened yet: it
// is treated as Reserved.
const (
	// NetworkClaimPhaseReserved: the claim was created for a realisation of
	// its owner; no request that carries it has been sent to any host.
	NetworkClaimPhaseReserved = "Reserved"
	// NetworkClaimPhaseInUse: a request carrying the claim may have reached
	// a host. The manager records it before it sends such a request.
	NetworkClaimPhaseInUse = "InUse"
	// NetworkClaimPhaseReleasing: the owner no longer wants the address; the
	// claim is held until the manager has proof that no host can still
	// authorise it.
	NetworkClaimPhaseReleasing = "Releasing"
	// NetworkClaimPhaseOrphaned: the owner VirtualMachine object is gone (or
	// was replaced by another object of the same name) without proof that no
	// host still authorises the address. The manager never releases or
	// reuses it on its own: only an approved recovery request with evidence
	// that the previous VM can no longer use it releases it.
	NetworkClaimPhaseOrphaned = "Orphaned"
	// NetworkClaimPhaseReleased: the manager decided to release the claim
	// and recorded it before deleting it. Only a deleted claim in this phase
	// loses its finalizer: a claim deleted by anyone else (or by the API
	// server when the CRD is deleted) keeps it, and so keeps its address.
	NetworkClaimPhaseReleased = "Released"
)

// Hold reasons (NetworkAddressClaimStatus.HoldReason) of a Releasing or
// Orphaned claim.
const (
	// NetworkClaimHoldHostUnreachable: the owner's host gives no fresh signed
	// answer.
	NetworkClaimHoldHostUnreachable = "HostUnreachable"
	// NetworkClaimHoldOperationInDoubt: an operation of the owner has an
	// undetermined outcome.
	NetworkClaimHoldOperationInDoubt = "OperationInDoubt"
	// NetworkClaimHoldStillAuthorised: the owner's host still reports the
	// address in a NIC's enforced set.
	NetworkClaimHoldStillAuthorised = "StillAuthorised"
	// NetworkClaimHoldOwnerGone: the owner VirtualMachine object is gone.
	NetworkClaimHoldOwnerGone = "OwnerGone"
)

const (
	// NetworkClaimFinalizer holds a claim until the manager has released it
	// (proved it unused, abandoned it before anything carrying it was sent,
	// or acted on an approved recovery request).
	NetworkClaimFinalizer = "network.virtrigaud.io/claim"
	// NetworkClaimOwnerUIDLabel indexes claims by the uid of their owner
	// VirtualMachine.
	NetworkClaimOwnerUIDLabel = "network.virtrigaud.io/owner-uid"
)

// NetworkAddressClaimSpec says which address a claim is for and who holds
// it. It is immutable: a claim is never handed to another owner, NIC or
// binding; the address is released (the claim deleted) and claimed anew.
// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="spec is immutable"
// +kubebuilder:validation:XValidation:rule="self.type == 'MAC' ? !has(self.segment.vlanID) : true",message="a MAC claim is per physical network (no vlanID)"
type NetworkAddressClaimSpec struct {
	// Type is the kind of address: IPv4, IPv6 or MAC.
	// +kubebuilder:validation:Enum=IPv4;IPv6;MAC
	Type string `json:"type"`

	// Segment is the uniqueness domain of the address: an IP address is
	// unique per (physical network, access VLAN or untagged), a MAC per
	// physical network.
	Segment NetworkClaimSegment `json:"segment"`

	// Address is the canonical address: dotted IPv4, RFC 5952 IPv6, or a
	// lower-case colon-separated MAC.
	// +kubebuilder:validation:MinLength=2
	// +kubebuilder:validation:MaxLength=39
	Address string `json:"address"`

	// Owner is the VirtualMachine that holds the claim. It is recorded here,
	// not as an ownerReference: the owner is namespaced and the claim is not,
	// and garbage collection must never release an address.
	Owner NetworkClaimOwner `json:"owner"`
}

// NetworkClaimSegment is the uniqueness domain of a claimed address.
type NetworkClaimSegment struct {
	// PhysicalNetwork is the catalogue entry's physical network.
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([a-z0-9-]{0,30}[a-z0-9])?$`
	PhysicalNetwork string `json:"physicalNetwork"`

	// VLANID is the access VLAN; absent: untagged (always absent for a MAC
	// claim).
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=4094
	VLANID *int32 `json:"vlanID,omitempty"`
}

// NetworkClaimOwner identifies the holder of a claim: a VirtualMachine (by
// uid, namespace and name), the host binding the claim was made for, and the
// NIC.
type NetworkClaimOwner struct {
	// UID is the owner VirtualMachine's metadata.uid.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=36
	UID string `json:"uid"`

	// Namespace is the owner VirtualMachine's namespace.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	Namespace string `json:"namespace"`

	// Name is the owner VirtualMachine's name.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`

	// Binding is the owner's host binding the claim was made for. A VM
	// re-placed after its previous binding was proven gone takes new claims.
	Binding NetworkClaimBinding `json:"binding"`

	// Interface is the spec.networks[].name of the NIC the address was
	// claimed for.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	Interface string `json:"interface"`

	// HostRef identifies the binding's Host beyond its name (Host names are
	// unique only per namespace): the Host's namespace and the uid of the
	// Provider it belongs to, as the manager resolved them when it created
	// the claim. Like the rest of the spec it is immutable and written only
	// by the manager. A claim without it (made by an earlier manager) is
	// never released by a recovery request.
	// +optional
	HostRef *NetworkClaimHostRef `json:"hostRef,omitempty"`
}

// NetworkClaimHostRef is the identity of a claim binding's Host: its
// namespace (its Provider's) and its Provider's uid. Together with the
// binding's host name it names one Host of one Provider.
type NetworkClaimHostRef struct {
	// Namespace is the Host's (and its Provider's) namespace.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	Namespace string `json:"namespace"`

	// ProviderUID is the metadata.uid of the Provider the Host belongs to.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	ProviderUID string `json:"providerUID"`
}

// NetworkClaimBinding identifies the host binding of the owner a claim was
// made for: the owner's host (status.placement.host, or pendingHost before
// the first Create is confirmed) and its binding id
// (status.placement.bindingID).
type NetworkClaimBinding struct {
	// Host is the Host (CR name) of the binding.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Host string `json:"host"`

	// ID is the binding id: 32 lowercase hexadecimal characters.
	// +kubebuilder:validation:Pattern=`^[0-9a-f]{32}$`
	ID string `json:"id"`
}

// NetworkAddressClaimStatus is the lifecycle state of a claim.
type NetworkAddressClaimStatus struct {
	// Phase is Reserved, InUse, Releasing, Orphaned or Released (empty:
	// Reserved).
	// +optional
	// +kubebuilder:validation:Enum=Reserved;InUse;Releasing;Orphaned;Released
	Phase string `json:"phase,omitempty"`

	// HoldReason says why a Releasing or Orphaned claim is still held.
	// +optional
	// +kubebuilder:validation:Enum=HostUnreachable;OperationInDoubt;StillAuthorised;OwnerGone
	HoldReason string `json:"holdReason,omitempty"`

	// Conditions of the claim.
	// +optional
	// +listType=map
	// +listMapKey=type
	// +kubebuilder:validation:MaxItems=8
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

//+kubebuilder:object:root=true
//+kubebuilder:subresource:status
//+kubebuilder:resource:scope=Cluster,shortName=nac
//+kubebuilder:printcolumn:name="Type",type=string,JSONPath=`.spec.type`
//+kubebuilder:printcolumn:name="Address",type=string,JSONPath=`.spec.address`
//+kubebuilder:printcolumn:name="Physnet",type=string,JSONPath=`.spec.segment.physicalNetwork`
//+kubebuilder:printcolumn:name="VLAN",type=integer,JSONPath=`.spec.segment.vlanID`
//+kubebuilder:printcolumn:name="Owner",type=string,JSONPath=`.spec.owner.name`
//+kubebuilder:printcolumn:name="Namespace",type=string,JSONPath=`.spec.owner.namespace`
//+kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`

// NetworkAddressClaim records that one VirtualMachine owns one IP or MAC
// address on one network segment. It is the source of truth for address
// ownership on the network catalogue of cloudhypervisor Providers: an
// address is authorised on a NIC only while its VM holds its claim. Its name
// is derived from the address and segment, so creating it is the atomic
// ownership decision (the first create wins). Only the manager creates,
// changes or deletes claims (an admission policy refuses everyone else);
// tenants have no access to them. Only development builds of the manager act
// on them.
type NetworkAddressClaim struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   NetworkAddressClaimSpec   `json:"spec,omitempty"`
	Status NetworkAddressClaimStatus `json:"status,omitempty"`
}

//+kubebuilder:object:root=true

// NetworkAddressClaimList contains a list of NetworkAddressClaim.
type NetworkAddressClaimList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []NetworkAddressClaim `json:"items"`
}

func init() {
	SchemeBuilder.Register(&NetworkAddressClaim{}, &NetworkAddressClaimList{})
}
