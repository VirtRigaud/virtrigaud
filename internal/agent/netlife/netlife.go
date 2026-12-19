//go:build virtrigaud_dev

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

// Package netlife is the per-host agent's backend-neutral network attachment
// lifecycle (development builds only).
//
// An attachment is one VM NIC on one host: it is identified by the VM UID and
// the NIC's name (AttachmentID) and owned by one placement (binding) at a
// time. A backend (the Linux bridge today; Open vSwitch later) realises it
// through the same states:
//
//	Absent --Prepare--> Prepared --Attach--> Attached --Activate--> Active
//	   ^                    |                    |                     |
//	   +------Release-------+--------------------+-----Deactivate<-----+
//
// Prepare creates the host-side endpoint (a TAP) in a non-forwarding state
// and stamps it with its owner (Stamp); Attach connects it to the physical
// network (a preconfigured bridge); Activate lets it forward; Deactivate
// stops forwarding without removing it; Release removes it. Every one is
// idempotent and acts only on an endpoint whose stamp names the same VM, NIC
// and binding: an endpoint stamped for another binding, or not stamped, is
// reported and never modified. Reconcile, after an agent restart, re-asserts
// what the agent's records name (Plan) and reports everything else; it never
// removes an endpoint no record names.
//
// The lifecycle is driven by VM operations only (the executor's steps), and
// Reconcile and List are the only calls made without one.
//
// Segmentation is access-only: an attachment's Segment names the one VLAN
// its endpoint is an untagged port of (or none) and the physical network's
// MTU. The administrator sets the MTU and the VLANs a physical network
// carries on the host; an attachment is recorded with one of them (the
// host's own, or the one its signed network authorisation names), and a
// backend realises it only on a segment its physical network permits and
// refuses another (ErrSegment), so a recorded attachment is never silently
// moved to another VLAN.
//
// Anti-spoofing: an attachment with a mode (AntiSpoof) has its endpoint
// filtered deny-all from the moment it exists; Activate makes the filter's
// allow-set (AllowSet: the guest MAC and, Strict, its addresses) active
// before the endpoint forwards, and a backend refuses an allow-set it does
// not enforce. Reconcile activates again an Active attachment whose filter
// read back (Observed.Filter) is not its desired one (drift repair).
//
// Not here yet (seams only): trunk segmentation, multi-queue endpoints, and
// migration (PrepareIncoming).
package netlife

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"os"
	"slices"
)

// EndpointKind is how the VMM receives its host-side endpoint.
type EndpointKind string

// The endpoint kinds.
const (
	// EndpointTapFD: the agent passes the VMM open TAP queue descriptors
	// (cloud-hypervisor vm.add-net with SCM_RIGHTS); the VMM needs no
	// network privilege.
	EndpointTapFD EndpointKind = "tap-fd"
	// EndpointTapNamed: the VMM opens a pre-created persistent TAP by name.
	// Not used yet (a seam for live migration).
	EndpointTapNamed EndpointKind = "tap-named"
)

// Endpoint is what Prepare answers: how the VMM gets the attachment.
type Endpoint struct {
	// Kind is the endpoint's kind.
	Kind EndpointKind
	// TapName is the host-side TAP's name (TapName of the attachment).
	TapName string
	// Queues is the number of queue pairs (1: no multi-queue).
	Queues int
}

// SegmentationAccess is the access segmentation mode: an endpoint is an
// untagged port of one VLAN.
const SegmentationAccess = "access"

// Capabilities are what a backend can realise: the generic set every backend
// reports, and backend-specific extensions.
type Capabilities struct {
	// Segmentation lists the segmentation modes ("access", "trunk"); empty:
	// untagged only.
	Segmentation []string
	// MTUMax is the largest MTU (0: the physical network's own).
	MTUMax uint32
	// Multiqueue reports multi-queue endpoints.
	Multiqueue bool
	// EndpointKinds lists the endpoint kinds the backend produces.
	EndpointKinds []EndpointKind
	// AntiSpoof lists the anti-spoofing guarantees ("l2", "ipv4", ...);
	// empty: none.
	AntiSpoof []string
	// Extensions are backend-specific capabilities ("ovs.mirror", ...).
	Extensions []string
}

// PhysnetReadiness is one physical network's readiness on the host.
type PhysnetReadiness struct {
	// Physnet is the physical network's name.
	Physnet string
	// Ready reports that attachments can be made on it.
	Ready bool
	// Reason explains a physical network that is not ready.
	Reason string
}

// AntiSpoof is an attachment's anti-spoofing mode.
type AntiSpoof int

// The modes.
const (
	// AntiSpoofNone: no anti-spoofing and no isolation; the endpoint
	// forwards whatever the guest sends.
	AntiSpoofNone AntiSpoof = iota
	// AntiSpoofMACOnly: the source MAC (and ARP sender MAC) is the
	// attachment's, no VLAN tag and no DHCP or router server message; any
	// IP source address.
	AntiSpoofMACOnly
	// AntiSpoofStrict: MACOnly and the IPv4 and IPv6 source addresses are
	// the allow-set's (netfilter documents the exact rules).
	AntiSpoofStrict
)

// AllowSet is the traffic an Active attachment may send. With Mode none it
// must be empty (nothing is enforced). With a mode, MACs holds exactly the
// attachment's guest MAC, and Prefixes the authorised single addresses
// (/32, /128; Strict only). A backend refuses an allow-set it does not
// enforce (ErrNotSupported) so that no caller believes it applied.
type AllowSet struct {
	// Mode is the anti-spoofing mode.
	Mode AntiSpoof
	// MACs are the source MACs the VM may use.
	MACs []net.HardwareAddr
	// Prefixes are the source addresses the VM may use.
	Prefixes []netip.Prefix
	// ExpectMTU, when not 0, is the MTU the endpoint must have when it is
	// set up (the attachment's recorded entry MTU): a backend that reads a
	// different one back sets the endpoint down again and refuses. It is no
	// part of the anti-spoofing allow-set (Empty ignores it).
	ExpectMTU uint32
}

// Empty reports an allow-set that names nothing and enforces nothing.
func (a AllowSet) Empty() bool {
	return a.Mode == AntiSpoofNone && len(a.MACs) == 0 && len(a.Prefixes) == 0
}

// Addrs returns the allow-set's addresses, sorted, IPv4 first; ok is false
// when a prefix is not a single address.
func (a AllowSet) Addrs() (out []netip.Addr, ok bool) {
	for _, p := range a.Prefixes {
		if !p.IsSingleIP() {
			return nil, false
		}
		out = append(out, p.Addr())
	}
	slices.SortFunc(out, func(x, y netip.Addr) int {
		if x.Is4() != y.Is4() {
			if x.Is4() {
				return -1
			}
			return 1
		}
		return x.Compare(y)
	})
	return out, true
}

// ObservedFilter is an endpoint's anti-spoofing filter as the backend read
// it back.
type ObservedFilter struct {
	// Mode is its mode.
	Mode AntiSpoof
	// Active: its allow-set passes; false: it drops everything.
	Active bool
	// Intact: every part of it is present and as made.
	Intact bool
	// MAC is the guest MAC it lets through.
	MAC net.HardwareAddr
	// Addresses are its authorised addresses, IPv4 first, sorted.
	Addresses []netip.Addr
}

// Enforces reports a filter that is intact, active and enforces exactly
// allow.
func (f *ObservedFilter) Enforces(allow AllowSet) bool {
	if f == nil || !f.Intact || !f.Active || f.Mode != allow.Mode || len(allow.MACs) != 1 || !slices.Equal(f.MAC, allow.MACs[0]) {
		return false
	}
	want, ok := allow.Addrs()
	return ok && slices.Equal(f.Addresses, want)
}

// Observed is one endpoint a backend found on the host.
type Observed struct {
	// TapName is the endpoint's name.
	TapName string
	// Stamp is its raw stamp ("" for none).
	Stamp string
	// OwnerUID is the TAP's tun owner (TapOwnerUID for a TAP the agent made).
	OwnerUID uint32
	// Master is the bridge it is attached to ("" for none).
	Master string
	// Up reports an administratively up endpoint.
	Up bool
	// MAC is its host-side MAC.
	MAC net.HardwareAddr
	// AccessVLAN is the VLAN it is exactly an access port of (0: none, or
	// not exactly one).
	AccessVLAN uint16
	// MTU is its MTU.
	MTU uint32
	// Filter is its anti-spoofing filter (nil: none).
	Filter *ObservedFilter
}

// Desired is one attachment the agent's records name, for Reconcile.
type Desired struct {
	// Attachment is the attachment.
	Attachment Attachment
	// Active reports that its VM runs: the endpoint should forward.
	Active bool
	// Releasing reports an attachment whose release was begun: Reconcile
	// finishes it.
	Releasing bool
	// Allow is what an Active attachment is activated with (empty: no
	// anti-spoofing).
	Allow AllowSet
}

// Finding is an endpoint Reconcile reports and leaves as it is.
type Finding struct {
	// TapName is the endpoint's name.
	TapName string
	// Detail explains the finding (no request content).
	Detail string
}

// Report is what a Reconcile did and found.
type Report struct {
	// Adopted are recorded attachments found whole on the host.
	Adopted []AttachmentID
	// Recreated are recorded attachments whose endpoint was missing and was
	// made again, not forwarding.
	Recreated []AttachmentID
	// Released are attachments whose begun release was finished.
	Released []AttachmentID
	// Activated and Deactivated are attachments whose forwarding state was
	// set to their VM's.
	Activated, Deactivated []AttachmentID
	// Conflicts are endpoints with a recorded attachment's name but another
	// owner (another binding, another uid, no stamp): never modified.
	Conflicts []Finding
	// Orphans are endpoints with the agent's prefix that no record names:
	// never modified.
	Orphans []Finding
	// Drift are recorded attachments the agent could not bring to their
	// desired state (a running VM whose endpoint was missing: its VMM is not
	// connected to the endpoint made again).
	Drift []Finding
}

// Backend realises attachments on one host. Every method that changes the
// host is idempotent and acts only on an endpoint whose stamp names the
// request's VM, NIC and binding.
type Backend interface {
	// Name is the backend's name ("linuxbridge").
	Name() string
	// Capabilities reports what the backend can realise.
	Capabilities() Capabilities
	// CheckReadiness reports each configured physical network's readiness.
	CheckReadiness(ctx context.Context) []PhysnetReadiness
	// Prepare creates a's endpoint, stamped and not forwarding, or finds it
	// already so. An endpoint stamped for another binding is refused
	// (ErrConflict).
	Prepare(ctx context.Context, a Attachment) (Endpoint, error)
	// Attach connects a's endpoint to its physical network.
	Attach(ctx context.Context, a Attachment) error
	// Activate lets the endpoint forward. allow must be empty until a
	// backend enforces one (ErrNotSupported).
	Activate(ctx context.Context, id AttachmentID, binding []byte, allow AllowSet) error
	// Deactivate stops the endpoint forwarding; it stays in place.
	Deactivate(ctx context.Context, id AttachmentID, binding []byte) error
	// Release removes the endpoint; an absent one is released.
	Release(ctx context.Context, id AttachmentID, binding []byte) error
	// Reconcile brings the recorded attachments back after an agent or host
	// restart (Plan) and reports the rest. It never removes an endpoint no
	// record names.
	Reconcile(ctx context.Context, desired []Desired) (Report, error)
	// List reports every endpoint with the agent's prefix on the host.
	List(ctx context.Context) ([]Observed, error)
}

// EndpointOpener is a backend whose endpoints are passed to the VMM as open
// descriptors (EndpointTapFD).
type EndpointOpener interface {
	// OpenEndpoint opens a's prepared endpoint's queues for the VMM. The
	// caller owns the files and closes them once the VMM holds its copies.
	OpenEndpoint(ctx context.Context, a Attachment) ([]*os.File, error)
}

var (
	// ErrConflict refuses an endpoint stamped for another VM, NIC or
	// binding, or not stamped: it is never modified.
	ErrConflict = errors.New("netlife: the endpoint belongs to another attachment")
	// ErrNotSupported refuses what the backend cannot realise (a non-empty
	// allow-set, multi-queue).
	ErrNotSupported = errors.New("netlife: not supported by this backend")
	// ErrInvalid refuses an attachment outside its grammar.
	ErrInvalid = errors.New("netlife: invalid attachment")
	// ErrSegment refuses an attachment whose recorded segment (VLAN, MTU)
	// is not its physical network's configured one: its endpoint is never
	// moved to another VLAN or MTU.
	ErrSegment = errors.New("netlife: the attachment's VLAN or MTU is not its physical network's")
	// ErrBridgeChanged refuses an attachment whose physical network's bridge
	// is not the one the agent attached to (it was deleted and made again,
	// or its identity cannot be read): nothing is made or re-asserted on it.
	ErrBridgeChanged = errors.New("netlife: the bridge is not the one the agent attached to")
	// ErrListOverflow is a list of endpoints larger than the backend lists
	// (the host maximum): an endpoint missing from it is unknown, and so is
	// whether the host filters.
	ErrListOverflow = errors.New("netlife: more endpoints than the backend lists")
	// ErrListUnstable is a list of endpoints that changed while it was read,
	// on every attempt: an endpoint missing from it is unknown, and so is
	// whether the host filters.
	ErrListUnstable = errors.New("netlife: the endpoint list kept changing while it was read")
)

// ListIncomplete reports an error of a list of endpoints that gave no
// complete, consistent list (ErrListOverflow, ErrListUnstable): nothing
// absent from it may be taken as absent from the host.
func ListIncomplete(err error) bool {
	return errors.Is(err, ErrListOverflow) || errors.Is(err, ErrListUnstable)
}
