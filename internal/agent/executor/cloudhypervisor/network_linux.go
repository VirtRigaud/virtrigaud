//go:build virtrigaud_dev && linux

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

package cloudhypervisor

// A VM's network (development builds only): up to MaxNICs virtio-net NICs,
// each on one of the host's configured physical networks (a preconfigured
// Linux bridge each), through the agent's backend-neutral attachment
// lifecycle (netlife).
//
//   - Intent: the launch step records the NIC (its name, its MAC derived
//     from the VM UID, the physical network with its access VLAN and MTU,
//     the launch operation) in the VM record before it makes anything.
//     The MTU is the host's configuration of the physical network; the
//     VLAN is its configuration's too for a NIC without a network
//     authorisation, and the signed authorisation's (one the host's
//     configuration permits and reports) for an authorised NIC; never a
//     request field.
//   - Prepare: after vm.create, the NIC's TAP is made (or found) stamped
//     with the VM, the NIC and the placement, owned by the VM's uid, on the
//     bridge (an access port of the recorded VLAN, the recorded MTU), down;
//     a recorded VLAN or MTU that is no longer the physical network's is
//     refused, never re-applied elsewhere; one queue is opened through the
//     net helper and passed to
//     the VMM with vm.add-net (SCM_RIGHTS); vm.info must then show exactly
//     the recorded NIC with its MAC. A launch that did not happen releases
//     the TAP again.
//   - Activate: right before vm.boot the TAP is set up.
//   - Deactivate: once a VM stopped (power button, power-off, kill) its
//     TAPs are set down.
//   - Release: the forget step of a Delete deletes every TAP of the VM, and
//     only then removes the VM's record and its uid claim, so a uid is never
//     claimed again while a TAP it owns exists.
//   - Recovery: at agent start, and again at every network report (every
//     30 seconds), ReconcileNetwork re-asserts every recorded NIC (a missing
//     TAP is made again, down, with its recorded VLAN and MTU; an existing
//     one has them re-asserted), sets each TAP's forwarding state to its
//     VM's (a running VM's filtered TAP that the net helper set down, or
//     whose filter is not its desired one, is attached and activated again
//     with its filter), finishes begun releases, and reports TAPs of other
//     placements and orphans without touching them. It holds each VM's
//     lock while it does, the lock every step of the VM's operations holds:
//     a VM with a step running is left to its operation.
//
// The guest-visible MTU: the VMM is given no MTU (it would need a network
// privilege to set it on the TAP), so the virtio-net device advertises
// none and the guest learns its MTU from DHCP or its cloud-init network
// configuration; the TAP and the bridge carry the physical network's.
//
// Several NICs (at most MaxNICs) are realised in the request's order: the
// i-th network is NIC net<i>, so the names, the TAPs and the derived MACs
// are the same at every launch, power cycle, recovery and agent restart.
// Each NIC is on its own physical network (a host may configure several,
// each a bridge with its own access VLAN and MTU): with a network
// authorisation, the one the authorisation names for it; without one, the
// host's only physical network (a host with several realises no NIC
// without an authorisation: a physical network is chosen per NIC only by
// the manager's catalogue and grant, never by a request's name). Every NIC
// is checked, prepared, added and read back; one that fails fails the whole
// launch (released, or in doubt), and a VM is never booted with fewer NICs
// than it asks for.
//
// The Create request's networks carry nothing else the executor honours: a
// network's name (without an authorisation) is empty or the host's
// physical network, and a MAC, a bridge, a network name, a VLAN or a NIC
// model (other than virtio) is refused rather than ignored (no request field
// selects a bridge or a VLAN: a NIC's VLAN is the host's configuration or
// its signed network authorisation's), and so is a member the manager's NetworkAttachment does
// not have, or a member named twice.

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/agent/executor"
	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/netlife"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	"github.com/projectbeskar/virtrigaud/internal/redact"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// Network is the executor's network backend: the attachment lifecycle and
// the opening of tap-fd endpoints.
type Network interface {
	netlife.Backend
	netlife.EndpointOpener
}

// MaxNICs is the number of NICs a VM may have: the API's bound on a VM's
// networks and on a network authorisation (10). Cloud Hypervisor puts every
// virtio device on PCI segment 0, which has 31 device slots; ten NICs leave
// room for the root, seed and data disks the agent attaches today, and keep
// every NIC name one digit (net0 to net9).
const MaxNICs = 10

// MaxPhysnets is the number of physical networks one host's agent may
// configure: the net helper's bound on its bridges (each physical network
// has a bridge of its own).
const MaxPhysnets = 8

// Physnet is one physical network of the host, as the executor realises
// NICs on it: its name, its segment (the access VLAN, or none, of a NIC
// without a network authorisation, and the MTU) and the further access VLANs
// an authorised NIC may be an access port of.
type Physnet struct {
	// Name is the physical network's name.
	Name string
	// Segment is its access VLAN (or none) and MTU (or the bridge's).
	Segment netlife.Segment
	// AccessVLANs are the further VLANs (1 to netlife.MaxVLAN, each once)
	// an authorised NIC may be an access port of on it (the agent's
	// configuration; the net helper's allow-list must allow each).
	AccessVLANs []uint16
}

// filters reports whether p's bridge filters VLANs: it has an access VLAN of
// any kind.
func (p Physnet) filters() bool {
	return p.Segment.AccessVLAN != 0 || len(p.AccessVLANs) != 0
}

// permitsVLAN reports whether an authorised NIC may be an access port of
// VLAN v (not 0) on p: its own access VLAN or a further one.
func (p Physnet) permitsVLAN(v uint16) bool {
	return v != 0 && (v == p.Segment.AccessVLAN || slices.Contains(p.AccessVLANs, v))
}

// permitsSegment reports whether p realises a NIC recorded with seg: at its
// MTU, on a VLAN it permits, or untagged on a bridge that does not filter
// VLANs.
func (p Physnet) permitsSegment(seg netlife.Segment) bool {
	if seg.MTU != p.Segment.MTU {
		return false
	}
	if seg.AccessVLAN == 0 {
		return !p.filters()
	}
	return p.permitsVLAN(seg.AccessVLAN)
}

// nicRecord is one NIC in a VM record.
type nicRecord struct {
	// Name is the agent's NIC name (netlife.NICName).
	Name string `json:"name"`
	// MAC is the guest MAC.
	MAC string `json:"mac"`
	// Physnet is the physical network.
	Physnet string `json:"physnet"`
	// Op is the hexadecimal op_id that recorded the NIC (its TAP's stamp).
	Op string `json:"op"`
	// Releasing marks a NIC whose release was begun.
	Releasing bool `json:"releasing,omitempty"`
	// Segment is the access VLAN and the MTU the NIC was recorded with (a
	// record written before they existed has neither).
	Segment netlife.Segment `json:"segment,omitzero"`
	// Authorized is the network authorisation the NIC was realised under
	// (nil: none, a NIC of a VM created without one). A power-on or reboot
	// resumed without its request (after an agent restart) is checked
	// against it.
	Authorized *nicAuthorization `json:"authorized,omitempty"`
}

// AttachNetwork gives the executor its network backend and one physical
// network with its segment (AttachNetworks).
func (e *Executor) AttachNetwork(b Network, physnet string, seg netlife.Segment) error {
	return e.AttachNetworks(b, []Physnet{{Name: physnet, Segment: seg}})
}

// AttachNetworks gives the executor its network backend and the host's
// physical networks (1 to MaxPhysnets, each named once), each with its
// segment (access VLAN and MTU) and further access VLANs. Without them, a
// Create that asks for a network is refused.
func (e *Executor) AttachNetworks(b Network, physnets []Physnet) error {
	if b == nil || len(physnets) == 0 || len(physnets) > MaxPhysnets {
		return fmt.Errorf("cloudhypervisor: a network backend and 1 to %d physical networks are required", MaxPhysnets)
	}
	m := make(map[string]Physnet, len(physnets))
	for _, p := range physnets {
		if _, dup := m[p.Name]; dup || !netlife.ValidPhysnet(p.Name) || p.Segment.Validate() != nil || !validVLANs(p.AccessVLANs) {
			return errors.New("cloudhypervisor: every physical network needs a valid name, used once, a valid segment and valid access VLANs")
		}
		p.AccessVLANs = slices.Clone(p.AccessVLANs)
		m[p.Name] = p
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.net, e.physnets = b, m
	return nil
}

// SetRequireNetworkAuthorization makes the executor refuse, independently of
// the server's admission, a Create that asks for NICs and a power-on or
// reboot of a VM that has NICs when the request carries no network
// authorisation. The zero value (not required) is the legacy behaviour:
// NICs without an authorisation go on the host's only physical network.
func (e *Executor) SetRequireNetworkAuthorization(require bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.requireAuth = require
}

// UnauthorizedNICVMs returns how many VMs of this host have a NIC recorded
// without a network authorisation: the VMs a requirement for authorisations
// does not stop (they keep running, their TAPs stay up), which an operator
// must stop or recreate.
func (e *Executor) UnauthorizedNICVMs() (int, error) {
	recs, err := e.rec.all()
	if err != nil {
		return 0, fmt.Errorf("cloudhypervisor: list the VM records: %w", err)
	}
	count := 0
	for _, rec := range recs {
		if slices.ContainsFunc(rec.NICs, func(n nicRecord) bool { return n.Authorized == nil }) {
			count++
		}
	}
	return count, nil
}

// requiresNetworkAuth reports whether NICs without an authorisation are
// refused.
func (e *Executor) requiresNetworkAuth() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.requireAuth
}

// network returns the backend (nil: none).
func (e *Executor) network() Network {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.net
}

// validVLANs reports whether every VLAN of vs is 1 to netlife.MaxVLAN and
// named once.
func validVLANs(vs []uint16) bool {
	seen := make(map[uint16]bool, len(vs))
	for _, v := range vs {
		if v < 1 || v > netlife.MaxVLAN || seen[v] {
			return false
		}
		seen[v] = true
	}
	return true
}

// physnetSegment returns the configured segment of physical network name,
// and whether this host has it.
func (e *Executor) physnetSegment(name string) (netlife.Segment, bool) {
	p, ok := e.physnet(name)
	return p.Segment, ok
}

// physnet returns the configuration of physical network name, and whether
// this host has it.
func (e *Executor) physnet(name string) (Physnet, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	p, ok := e.physnets[name]
	return p, ok
}

// physnetNames returns the host's physical networks, sorted.
func (e *Executor) physnetNames() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]string, 0, len(e.physnets))
	for p := range e.physnets {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// networkJSON is an entry of the Create request's networks_json: every
// field of the manager's NetworkAttachment (encoded without tags), and no
// other; an entry with any other member is refused.
type networkJSON struct {
	Name          string
	Portgroup     string
	NetworkName   string
	Bridge        string
	VLAN          int32
	Model         string
	MacAddress    string
	IPPolicy      string
	StaticIP      string
	Prefix        int32
	Gateway       string
	DNS           string
	PCISlotNumber *int32
}

// decodeNetworks decodes networks_json strictly: a JSON array of objects
// with no member outside networkJSON, no member twice (names compared
// without case, as the decoder matches them), and nothing after the array.
func decodeNetworks(raw string) ([]networkJSON, error) {
	if !guard.Off(guard.CHNetRequestStrict) {
		if err := checkNetworkKeys(raw); err != nil {
			return nil, err
		}
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	if !guard.Off(guard.CHNetRequestStrict) {
		dec.DisallowUnknownFields()
	}
	var nets []networkJSON
	if err := dec.Decode(&nets); err != nil {
		return nil, err
	}
	if dec.More() {
		return nil, errors.New("trailing data")
	}
	return nets, nil
}

// checkNetworkKeys refuses an array element that names a member twice
// (without case: "Bridge" and "bridge" are one member to the decoder,
// which would keep the last).
func checkNetworkKeys(raw string) error {
	dec := json.NewDecoder(strings.NewReader(raw))
	if t, err := dec.Token(); err != nil || t != json.Delim('[') {
		return errors.New("not an array")
	}
	for dec.More() {
		if t, err := dec.Token(); err != nil || t != json.Delim('{') {
			return errors.New("an element is not an object")
		}
		seen := map[string]bool{}
		for dec.More() {
			t, err := dec.Token()
			if err != nil {
				return err
			}
			k, ok := t.(string)
			if !ok {
				return errors.New("a member name is not a string")
			}
			// encoding/json matches member names with Unicode simple case
			// folding (U+017F matches "s", U+212A matches "k"), which
			// strings.ToLower does not undo; every known member name is
			// ASCII, so any other byte is refused outright.
			for i := 0; i < len(k); i++ {
				if k[i] >= utf8.RuneSelf {
					return errors.New("a member name is not ASCII")
				}
			}
			lk := strings.ToLower(k)
			if seen[lk] {
				return errors.New("a member is named twice")
			}
			seen[lk] = true
			var v json.RawMessage
			if err := dec.Decode(&v); err != nil {
				return err
			}
		}
		if _, err := dec.Token(); err != nil {
			return err
		}
	}
	_, err := dec.Token()
	return err
}

// nicIntent returns the NICs a Create asks for: none, or one per network,
// in order (NICName(i) for the i-th), each on its physical network with its
// MAC (claimed, or derived). With host it also checks them against the
// host's current state (a network backend, each physical network's report,
// the anti-spoofing capabilities); without, only the request itself and the
// host's configuration (the same answer for the same request at every run).
func (e *Executor) nicIntent(op executor.Operation, host bool) ([]nicRecord, error) {
	var req providerv1.CreateRequest
	if err := proto.Unmarshal(op.Payload, &req); err != nil {
		return nil, fmt.Errorf("%w: does not decode", errRequest)
	}
	auth := req.GetNetworkAuthorization()
	raw := strings.TrimSpace(req.GetNetworksJson())
	if raw == "" || raw == "null" {
		return nil, checkNoAuthorizedNICs(auth)
	}
	nets, err := decodeNetworks(raw)
	if err != nil {
		return nil, fmt.Errorf("%w: networks do not decode: %w", errRequest, err)
	}
	if len(nets) == 0 {
		return nil, checkNoAuthorizedNICs(auth)
	}
	if auth == nil && e.requiresNetworkAuth() && !guard.Off(guard.CHNetRequireAuthCreate) {
		return nil, fmt.Errorf("%w: the Create asks for %d NICs and carries no network authorisation, which this host requires",
			errRequest, len(nets))
	}
	if len(nets) > MaxNICs && !guard.Off(guard.CHNetMaxNICs) {
		return nil, fmt.Errorf("%w: %d networks, at most %d are supported", errRequest, len(nets), MaxNICs)
	}
	if !guard.Off(guard.CHNetTenantFieldsRefused) {
		for i, n := range nets {
			if n.MacAddress != "" || n.Bridge != "" || n.NetworkName != "" || n.Portgroup != "" || n.VLAN != 0 || n.PCISlotNumber != nil ||
				(n.Model != "" && n.Model != "virtio") {
				return nil, fmt.Errorf("%w: network %d names a MAC, bridge, network, VLAN, slot or model, which this executor does not honour",
					errRequest, i)
			}
		}
	}
	// One default route: a second gateway is refused, never dropped.
	if !guard.Off(guard.CHNetOneGateway) {
		first := -1
		for i, n := range nets {
			if strings.TrimSpace(n.Gateway) == "" {
				continue
			}
			if first >= 0 {
				return nil, fmt.Errorf("%w: networks %d and %d both set a gateway; the guest gets one default route", errRequest, first, i)
			}
			first = i
		}
	}
	if e.network() == nil && host {
		return nil, fmt.Errorf("%w: a network is requested and this host has none configured", errRequest)
	}
	// With a network authorisation, each NIC is on the physical network
	// its authorisation names (checkAuthorizedNICs); without one, on the
	// host's only physical network (unauthorizedPhysnet).
	physnets := make([]string, len(nets))
	if auth != nil {
		if err := e.checkAuthorizedNICs(auth, nets, host); err != nil {
			return nil, err
		}
		for i := range nets {
			physnets[i] = auth.GetNics()[i].GetPhysicalNetwork()
		}
	} else {
		for i, n := range nets {
			if physnets[i], err = e.unauthorizedPhysnet(i, n.Name); err != nil {
				return nil, err
			}
			// A physical network whose bridge filters VLANs and that has no
			// access VLAN of its own carries only authorised NICs: an
			// unauthorised one would have no VLAN (the net helper refuses
			// it too).
			if p, ok := e.physnet(physnets[i]); ok && p.Segment.AccessVLAN == 0 && p.filters() &&
				!guard.Off(guard.CHNetUnauthorizedNeedsHostVLAN) {
				return nil, fmt.Errorf("%w: network %d carries no network authorisation and its physical network has only "+
					"catalogue access VLANs", errRequest, i)
			}
		}
	}
	out := make([]nicRecord, 0, len(nets))
	for i := range nets {
		id := netlife.AttachmentID{VMUID: op.VMUID, NIC: netlife.NICName(i)}
		if !id.Valid() {
			return nil, fmt.Errorf("%w: the VM UID", errRequest)
		}
		mac := netlife.DeriveMAC(id).String()
		if auth != nil {
			// A claimed MAC is the NIC's MAC; without one the derived MAC is
			// (a VM created before claims keeps its MAC).
			if c := canonicalMAC(auth.GetNics()[i].GetMac()); c != "" {
				mac = c
			}
		}
		n := nicRecord{Name: id.NIC, MAC: mac, Physnet: physnets[i], Op: hex.EncodeToString(op.OpID)}
		if !guard.Off(guard.CHNetSegmentRecorded) {
			// The segment of the NIC's own physical network (a host's
			// physical networks may differ in VLAN and MTU); an authorised
			// NIC's access VLAN is its authorisation's (0: untagged), never
			// the physical network's own.
			n.Segment, _ = e.physnetSegment(physnets[i])
			if auth != nil && !guard.Off(guard.CHNetAuthorizedVLANRecorded) {
				v, err := authorizedVLAN(auth.GetNics()[i])
				if err != nil {
					return nil, fmt.Errorf("%w: authorised NIC %d: %w", errRequest, i, err)
				}
				n.Segment.AccessVLAN = v
			}
		}
		if auth != nil {
			n.Authorized = recordedAuthorization(auth.GetNics()[i])
		}
		out = append(out, n)
	}
	return out, nil
}

// unauthorizedPhysnet is the physical network of network i, named name, of
// a Create without a network authorisation: the host's only one. A host
// with several realises no NIC without an authorisation (which network a
// NIC is on is chosen only by the manager's catalogue and grant, never by
// a name in the request); a name other than the host's physical network is
// refused. A host with none (no backend, checked without the host) gives
// none.
func (e *Executor) unauthorizedPhysnet(i int, name string) (string, error) {
	names := e.physnetNames()
	if len(names) > 1 && !guard.Off(guard.CHNetUnauthorizedOnePhysnet) {
		return "", fmt.Errorf("%w: network %d carries no network authorisation and this host has %d physical networks: "+
			"a NIC's physical network is chosen only by an authorisation", errRequest, i, len(names))
	}
	switch {
	case name != "" && slices.Contains(names, name):
		return name, nil
	case name != "" && !guard.Off(guard.CHNetRequestStrict):
		return "", fmt.Errorf("%w: network %d names another physical network than the host's", errRequest, i)
	case len(names) == 0:
		return "", nil
	}
	return names[0], nil
}

// antiSpoof is the anti-spoofing mode n is realised with: its recorded
// authorisation's (none without one).
func (n nicRecord) antiSpoof() netlife.AntiSpoof {
	if n.Authorized == nil {
		return netlife.AntiSpoofNone
	}
	switch providerv1.AntiSpoofMode(n.Authorized.AntiSpoof) {
	case providerv1.AntiSpoofMode_ANTI_SPOOF_MODE_MAC_ONLY:
		return netlife.AntiSpoofMACOnly
	case providerv1.AntiSpoofMode_ANTI_SPOOF_MODE_STRICT:
		return netlife.AntiSpoofStrict
	}
	return netlife.AntiSpoofNone
}

// allowSet is what n is activated with: nothing without anti-spoofing; its
// guest MAC with a mode; and, Strict, its recorded authorised addresses
// (never an observed one).
func (n nicRecord) allowSet(mac net.HardwareAddr) netlife.AllowSet {
	m := n.antiSpoof()
	if m == netlife.AntiSpoofNone {
		return netlife.AllowSet{ExpectMTU: n.Segment.MTU}
	}
	out := netlife.AllowSet{Mode: m, MACs: []net.HardwareAddr{mac}, ExpectMTU: n.Segment.MTU}
	if m != netlife.AntiSpoofStrict {
		return out
	}
	for _, ad := range n.Authorized.Addresses {
		if ip, err := netip.ParseAddr(ad.IP); err == nil {
			out.Prefixes = append(out.Prefixes, netip.PrefixFrom(ip, ip.BitLen()))
		}
	}
	return out
}

// attachment is the lifecycle's attachment of n, a NIC of vm's record rec.
func attachment(vm string, rec *vmRecord, n nicRecord) (netlife.Attachment, error) {
	binding, err1 := hex.DecodeString(rec.Binding)
	op, err2 := hex.DecodeString(n.Op)
	mac, err3 := net.ParseMAC(n.MAC)
	a := netlife.Attachment{ID: netlife.AttachmentID{VMUID: vm, NIC: n.Name}, BindingID: binding, OpID: op, MAC: mac,
		Physnet: n.Physnet, OwnerUID: rec.UnixUID, Segment: n.Segment, AntiSpoof: n.antiSpoof()}
	if err := errors.Join(err1, err2, err3); err != nil {
		return netlife.Attachment{}, fmt.Errorf("cloudhypervisor: the NIC record of VM %s: %w", vm, err)
	}
	if err := a.Validate(); err != nil {
		return netlife.Attachment{}, fmt.Errorf("cloudhypervisor: the NIC record of VM %s: %w", vm, err)
	}
	return a, nil
}

// errNoNetwork is a recorded NIC on an executor without a network backend.
var errNoNetwork = errors.New("cloudhypervisor: the VM has a NIC and the executor no network backend")

// addNICs prepares every recorded NIC of vm, passes its TAP queue to the
// VMM (vm.add-net) and checks that the VMM holds exactly the recorded NICs.
// It runs after vm.create and before vm.boot.
func (e *Executor) addNICs(ctx context.Context, c *Client, vm string, rec *vmRecord) error {
	var want []nicRecord
	for _, n := range rec.NICs {
		if !n.Releasing {
			want = append(want, n)
		}
	}
	if len(want) == 0 {
		return nil
	}
	b := e.network()
	if b == nil {
		return errNoNetwork
	}
	for _, n := range want {
		a, err := attachment(vm, rec, n)
		if err != nil {
			return err
		}
		if _, err := b.Prepare(ctx, a); err != nil {
			return fmt.Errorf("cloudhypervisor: prepare NIC %s: %w", n.Name, err)
		}
		files, err := b.OpenEndpoint(ctx, a)
		if err != nil {
			return fmt.Errorf("cloudhypervisor: open NIC %s: %w", n.Name, err)
		}
		err = c.AddNet(ctx, NetConfig{ID: n.Name, MAC: n.MAC, NumQueues: NetNumQueues * len(files), QueueSize: NetQueueSize}, files)
		closeFiles(files)
		if err != nil {
			return fmt.Errorf("cloudhypervisor: add NIC %s: %w", n.Name, err)
		}
	}
	if guard.Off(guard.CHNetAddNetVerified) {
		return nil
	}
	info, err := c.Info(ctx)
	if err != nil {
		return fmt.Errorf("cloudhypervisor: read the NICs back: %w", err)
	}
	return holdsNICs(info, want)
}

// holdsNICs checks that the VM info shows exactly the NICs want, in order,
// with their recorded names and MACs.
func holdsNICs(info VMInfo, want []nicRecord) error {
	if len(info.Config.Net) != len(want) {
		return fmt.Errorf("cloudhypervisor: the VMM holds %d NICs, %d were added", len(info.Config.Net), len(want))
	}
	for i, n := range want {
		got := info.Config.Net[i]
		if got.ID != n.Name || !strings.EqualFold(got.MAC, n.MAC) {
			return fmt.Errorf("cloudhypervisor: the VMM's NIC %d is not the recorded one", i)
		}
	}
	return nil
}

// checkCreatedNICs checks, before vm.boot, that vm's created VMM holds
// exactly the NICs of its record rec: a VMM kept from a launch that failed
// after vm.create (its discard not confirmed) may lack one.
func (e *Executor) checkCreatedNICs(ctx context.Context, vm string, rec *vmRecord) error {
	if guard.Off(guard.CHBootRefusesMissingNIC) || len(rec.NICs) == 0 {
		return nil
	}
	c, err := e.client(vm)
	if err != nil {
		return err
	}
	defer c.Close()
	info, err := c.Info(ctx)
	if err != nil {
		return fmt.Errorf("cloudhypervisor: read the NICs before the boot: %w", err)
	}
	if err := holdsNICs(info, rec.NICs); err != nil {
		return fmt.Errorf("%w: %w", errNICNotRecorded, err)
	}
	return nil
}

// checkRecordedNICsAuthorized refuses, not performed, a boot or respawn of a
// VM with a NIC recorded without a network authorisation when this executor
// requires one. It does not depend on the step carrying its request, so a
// step resumed after an agent restart (the request is held in memory only)
// is refused as well. A VM with no NICs is unaffected.
func (e *Executor) checkRecordedNICsAuthorized(rec *vmRecord) error {
	if !e.requiresNetworkAuth() || guard.Off(guard.CHNetRequireAuthRecorded) {
		return nil
	}
	for i, n := range rec.NICs {
		if n.Authorized == nil {
			return fmt.Errorf("%w: %w: NIC %d was realised without a network authorisation, which this host requires; "+
				"stop or recreate the VM", executor.ErrNotPerformed, errRequest, i)
		}
	}
	return nil
}

// errNICNotRecorded refuses a boot that would start a VM without a NIC it
// asks for.
var errNICNotRecorded = errors.New("cloudhypervisor: a NIC the VM asks for is being released, not recorded or not held by its VMM")

// checkBootNICs refuses a boot of op's VM, before anything is booted or
// spawned (the caller reports the step not performed), when a NIC of its
// record rec is being released (addNICs would leave it out, and the VM
// would start without it), or when a NIC it asks for is not in the record
// (requestedNICsErr). The NIC is never silently dropped: the boot fails,
// and the VM's record keeps what is left of its NICs for the Delete (or the
// network reconcile) to release.
func (e *Executor) checkBootNICs(op executor.Operation, rec *vmRecord) error {
	if err := e.checkRecordedNICsAuthorized(rec); err != nil {
		return err
	}
	if guard.Off(guard.CHBootRefusesMissingNIC) {
		return nil
	}
	for _, n := range rec.NICs {
		if n.Releasing {
			return fmt.Errorf("%w: NIC %s", errNICNotRecorded, n.Name)
		}
	}
	_, err := e.requestedNICsErr(op, rec)
	return err
}

// requestedNICsErr checks vm record rec against the NICs the VM asks for:
// the record holds as many NICs as its launch recorded (RequestedNICs; a
// NIC leaves the record only once released), and, for a Create with its
// request, every NIC the request asks for is recorded. known reports
// whether either could be checked (a record written before RequestedNICs,
// read without the Create's request, cannot be).
func (e *Executor) requestedNICsErr(op executor.Operation, rec *vmRecord) (known bool, err error) {
	if rec.RequestedNICs != nil {
		known = true
		if len(rec.NICs) != *rec.RequestedNICs {
			return true, fmt.Errorf("%w: the record holds %d NICs, its launch recorded %d", errNICNotRecorded,
				len(rec.NICs), *rec.RequestedNICs)
		}
	}
	if op.Kind != providerv1.OperationKind_OPERATION_KIND_CREATE || len(op.Payload) == 0 {
		return known, nil
	}
	nics, err := e.nicIntent(op, false)
	if err != nil {
		return true, err
	}
	for _, want := range nics {
		found := false
		for _, n := range rec.NICs {
			if n.Name == want.Name && strings.EqualFold(n.MAC, want.MAC) && n.Physnet == want.Physnet {
				found = true
				break
			}
		}
		if !found {
			return true, fmt.Errorf("%w: NIC %s", errNICNotRecorded, want.Name)
		}
	}
	return true, nil
}

func closeFiles(fs []*os.File) {
	for _, f := range fs {
		_ = f.Close()
	}
}

// setForwarding sets every recorded NIC of vm forwarding (up) or not. A VM
// without a record or without NICs has nothing to set.
func (e *Executor) setForwarding(ctx context.Context, vm string, up bool) error {
	rec, ok, err := e.rec.read(vm)
	if err != nil || !ok || len(rec.NICs) == 0 {
		return err
	}
	b := e.network()
	if b == nil {
		return errNoNetwork
	}
	var errs []error
	for _, n := range rec.NICs {
		if n.Releasing {
			continue
		}
		a, err := attachment(vm, &rec, n)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if up {
			allow := n.allowSet(a.MAC)
			// A filtered NIC's TAP is re-asserted with its filter first
			// (a TAP made before the NIC's first authorised start has
			// none yet): it is deny-all until activated.
			if allow.Mode != netlife.AntiSpoofNone {
				err = b.Attach(ctx, a)
			}
			if err == nil {
				err = b.Activate(ctx, a.ID, a.BindingID, allow)
			}
		} else {
			err = b.Deactivate(ctx, a.ID, a.BindingID)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("cloudhypervisor: set NIC %s forwarding=%v: %w", n.Name, up, err))
		}
	}
	return errors.Join(errs...)
}

// stopForwarding stops vm's NICs forwarding once its VM no longer runs.
// Every caller has confirmed the VM stopped first.
//
// Without a network backend (the host-shutdown stop, or an agent whose
// configuration no longer has a network section) the NICs cannot be set
// down, and the stop is done all the same. A missing backend does not mean
// a missing TAP: the net helper's TAPs are persistent and outlive the
// agent's configuration. What makes the stop safe is the rest, and it
// relies on each part: no guest of the VM runs, and a TAP whose queue no
// VMM holds (or whose VMM runs no guest) carries no frame from the guest
// side, so nothing is sent through its TAPs; the VM's uid claim is kept (a
// TAP is owned by that uid, which is never claimed again while the record
// names the TAP, so no other VM can take it over); the record keeps its
// NICs, so the forget step refuses to drop them and the VM's NIC state
// stays unanswered (VMNetworkState: errNoNetwork), never "not active", so
// the manager releases no address claim of them; and the next network
// reconcile with a backend sets them down (a NIC is active only while its
// VM runs). Leaving the stop undecided instead would hold the operation
// until an operator resolved it, for a VM that is stopped.
func (e *Executor) stopForwarding(ctx context.Context, vm string) error {
	if guard.Off(guard.CHNetDeactivateOnStop) {
		return nil
	}
	err := e.setForwarding(ctx, vm, false)
	if errors.Is(err, errNoNetwork) && !guard.Off(guard.CHStopNoNetworkDone) {
		if e.shutdownOnly() {
			// The host-shutdown stop: its TAPs go with the host.
			e.log.V(1).Info("the stopped VM's NIC forwarding is left to the host shutdown", "vm", vm)
		} else {
			e.log.Info("the stopped VM's NICs were not set down: the agent has no network backend; they stay recorded, "+
				"their state unanswered, until a network reconcile with one sets them down", "vm", vm)
		}
		return nil
	}
	return err
}

// releaseNICs deletes every NIC of vm's record rec: each is first marked
// releasing (durably), then released; the record keeps only the NICs whose
// release failed. It returns the first failure (the caller keeps the VM's
// record and uid claim).
func (e *Executor) releaseNICs(ctx context.Context, vm string, rec *vmRecord) error {
	if len(rec.NICs) == 0 {
		return nil
	}
	b := e.network()
	if b == nil {
		return errNoNetwork
	}
	changed := false
	for i := range rec.NICs {
		if !rec.NICs[i].Releasing {
			rec.NICs[i].Releasing, changed = true, true
		}
	}
	if changed {
		if err := e.rec.write(vm, *rec); err != nil {
			return err
		}
	}
	var left []nicRecord
	var errs []error
	for _, n := range rec.NICs {
		a, err := attachment(vm, rec, n)
		if err == nil {
			err = b.Release(ctx, a.ID, a.BindingID)
		}
		if err != nil {
			left = append(left, n)
			errs = append(errs, fmt.Errorf("cloudhypervisor: release NIC %s: %w", n.Name, err))
		}
	}
	rec.NICs = left
	if err := e.rec.write(vm, *rec); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// releaseEarlierNICs releases the NICs vm's existing record holds that the
// launch's intent nics does not: those of another placement, and those of
// the same placement with another name, MAC, physical network or segment
// (so a Create after the physical network's VLAN or MTU changed makes the
// TAP again on the new one). They are
// marked releasing in the existing record, durably, then released; a NIC
// that is not released fails the launch (in doubt, never "not performed"),
// and the record keeps it, so the forget step or the next reconcile
// releases it before the VM's uid can be claimed again.
func (e *Executor) releaseEarlierNICs(ctx context.Context, vm, binding string, nics []nicRecord) error {
	if guard.Off(guard.CHNetRelaunchReleasesEarlier) {
		return nil
	}
	old, ok, err := e.rec.read(vm)
	if err != nil || !ok || len(old.NICs) == 0 {
		return err
	}
	key := func(n nicRecord) nicRecord {
		k := nicRecord{Name: n.Name, MAC: n.MAC, Physnet: n.Physnet}
		if !guard.Off(guard.CHNetSegmentRecorded) {
			k.Segment = n.Segment
		}
		return k
	}
	keep := map[nicRecord]bool{}
	for _, n := range nics {
		keep[key(n)] = true
	}
	var stale []nicRecord
	for _, n := range old.NICs {
		if old.Binding != binding || n.Releasing || !keep[key(n)] {
			stale = append(stale, n)
		}
	}
	if len(stale) == 0 {
		return nil
	}
	old.NICs = stale
	if err := e.releaseNICs(ctx, vm, &old); err != nil {
		return fmt.Errorf("cloudhypervisor: release the NICs of an earlier launch: %w", err)
	}
	return nil
}

// releaseLaunchNICs undoes a launch that did not happen: vm's TAPs are
// released, or the launch is reported in doubt.
func (e *Executor) releaseLaunchNICs(ctx context.Context, vm string, cause error) error {
	if guard.Off(guard.CHNetLaunchReleases) {
		return cause
	}
	rec, ok, err := e.rec.read(vm)
	if err == nil && ok {
		err = e.releaseNICs(context.WithoutCancel(ctx), vm, &rec)
	}
	if err != nil {
		// Not "not performed" any more: a TAP of the launch may remain.
		return fmt.Errorf("cloudhypervisor: release the NICs of a launch that did not happen (%v): %w", cause, err)
	}
	return cause
}

// ReconcileNetwork is the network's recovery, at agent start and at every
// network report: every recorded NIC is re-asserted (a missing TAP is made
// again, not forwarding), its forwarding state set to its VM's, begun
// releases finished; TAPs of other placements and TAPs no record names are
// reported and never touched. It goes VM by VM and holds a VM's lock (the
// one every step of the VM holds) only while it reads and acts on that VM,
// taken only when it is free: a VM with a step running is left to its
// operation, and so are its TAPs. A VM whose state cannot be read is left
// out (reported as drift). The TAPs are listed again before a VM's actions
// when a step ran since the last listing.
func (e *Executor) ReconcileNetwork(ctx context.Context) (netlife.Report, error) {
	b := e.network()
	if b == nil {
		return netlife.Report{}, nil
	}
	v, err := e.vmmOnly()
	if err != nil {
		return netlife.Report{}, err
	}
	listed, err := e.rec.all()
	if err != nil {
		return netlife.Report{}, err
	}
	seq := e.vmLocks.steps.Load()
	obs, err := b.List(ctx)
	if err != nil {
		return netlife.Report{}, fmt.Errorf("cloudhypervisor: list the TAPs: %w", err)
	}
	var rep netlife.Report
	var errs []error
	vms := make([]string, 0, len(listed))
	for vm := range listed {
		vms = append(vms, vm)
	}
	sort.Strings(vms)
	for _, vm := range vms {
		if ctx.Err() != nil {
			errs = append(errs, ctx.Err())
			break
		}
		if e.stopping.Load() && !guard.Off(guard.CHNetReconcileStopsWithVMs) {
			rep.Drift = append(rep.Drift, netlife.Finding{Detail: "the VMs are being stopped: the network is not reconciled"})
			break
		}
		release, ok := e.vmLocks.acquire(ctx, vm, true)
		if !ok {
			rep.Drift = append(rep.Drift, netlife.Finding{Detail: "VM " + vm + " has a step running: its NICs are left to its operation"})
			continue
		}
		if now := e.vmLocks.steps.Load(); now != seq {
			// A step ran since the listing: list again, under this lock.
			if obs, err = b.List(ctx); err != nil {
				release()
				errs = append(errs, fmt.Errorf("cloudhypervisor: list the TAPs: %w", err))
				break
			}
			seq = now
		}
		if e.stopping.Load() && !guard.Off(guard.CHNetReconcileStopsWithVMs) {
			release()
			break
		}
		r, err := e.reconcileVM(ctx, b, v, vm, obs)
		release()
		mergeReport(&rep, r)
		errs = append(errs, err)
	}
	// TAPs that no record names are orphans (reported, never touched).
	for _, o := range obs {
		if s, perr := netlife.ParseStamp(o.Stamp); perr == nil {
			if _, recorded := listed[s.VMUID]; recorded {
				continue
			}
		}
		rep.Orphans = append(rep.Orphans, netlife.Finding{TapName: o.TapName, Detail: "an endpoint with the agent's prefix that no record names"})
	}
	return rep, errors.Join(errs...)
}

// reconcileVM reconciles vm's NICs against obs, under vm's lock: its
// record is read again, its finished releases leave it.
func (e *Executor) reconcileVM(ctx context.Context, b Network, v VMM, vm string, obs []netlife.Observed) (netlife.Report, error) {
	rec, found, err := e.rec.read(vm)
	if err != nil || !found || len(rec.NICs) == 0 {
		return netlife.Report{}, err
	}
	st, err := e.read(ctx, v, vm)
	if err != nil {
		return netlife.Report{Drift: []netlife.Finding{{Detail: "the state of VM " + vm + " is unknown: its NICs were not reconciled"}}}, nil
	}
	var skipped []netlife.Finding
	var desired []netlife.Desired
	var offErrs []error
	var setDown []netlife.AttachmentID
	names, off := map[string]bool{}, map[string]bool{}
	for _, n := range rec.NICs {
		a, err := attachment(vm, &rec, n)
		if err != nil {
			// The detail is logged: redacted and bounded.
			skipped = append(skipped, netlife.Finding{Detail: redact.Bound(err.Error(), maxErrorText, "...")})
			continue
		}
		name, _ := a.TapName()
		names[name] = true
		if why := e.offSegment(n); why != "" {
			// Fail closed: a NIC whose recorded segment its physical
			// network no longer permits (or not its recorded
			// authorisation's), or whose access VLAN the bridge does not
			// enforce now, is never re-asserted (on any VLAN) and its TAP
			// is set down; a power-on or reboot refuses it. A NIC whose
			// bridge filters again is re-asserted on its recorded VLAN by
			// a later reconcile.
			off[name] = true
			if err := b.Deactivate(ctx, a.ID, a.BindingID); err != nil {
				offErrs = append(offErrs, fmt.Errorf("cloudhypervisor: set NIC %s of VM %s down: %w", n.Name, vm, err))
				skipped = append(skipped, netlife.Finding{TapName: name, Detail: why + ", and its TAP could not be set down: " +
					redact.Bound(err.Error(), maxErrorText, "...")})
				continue
			}
			setDown = append(setDown, a.ID)
			skipped = append(skipped, netlife.Finding{TapName: name, Detail: why + ": its TAP is set down and not re-asserted"})
			continue
		}
		desired = append(desired, netlife.Desired{Attachment: a, Active: st.running(), Releasing: n.Releasing, Allow: n.allowSet(a.MAC)})
	}
	// The VM's TAPs: the ones its NICs name, and any stamped for it (but
	// not the ones set down above, which are neither re-asserted nor
	// orphans).
	var mine []netlife.Observed
	for _, o := range obs {
		s, perr := netlife.ParseStamp(o.Stamp)
		if !off[o.TapName] && (names[o.TapName] || (perr == nil && s.VMUID == vm)) {
			mine = append(mine, o)
		}
	}
	plan := netlife.Plan(desired, mine)
	changes := planChanges(plan)
	if changes {
		// A TAP made again or released changes what a residue scan lists,
		// from the moment the plan starts to when it ends.
		e.mutated()
	}
	rep, err := netlife.RunPlan(ctx, b, plan)
	err = errors.Join(append([]error{err}, offErrs...)...)
	rep.Deactivated = append(rep.Deactivated, setDown...)
	rep.Drift = append(rep.Drift, skipped...)
	// Finished releases leave the record.
	done := map[netlife.AttachmentID]bool{}
	for _, id := range rep.Released {
		done[id] = true
	}
	var left []nicRecord
	for _, n := range rec.NICs {
		if !done[netlife.AttachmentID{VMUID: vm, NIC: n.Name}] {
			left = append(left, n)
		}
	}
	if len(left) != len(rec.NICs) {
		rec.NICs = left
		err = errors.Join(err, e.rec.write(vm, rec))
	}
	if changes || len(rep.Recreated) != 0 || len(rep.Released) != 0 {
		e.mutated()
	}
	return rep, err
}

// offSegment says why NIC n (not being released) is failed closed by the
// network reconcile, or "": an authorised NIC recorded on another access
// VLAN than its recorded authorisation's, or on a segment its physical
// network no longer permits (another MTU, a VLAN withdrawn from the
// agent's configuration, the physical network gone); a NIC without an
// authorisation recorded on another segment than its physical network's
// (its host VLAN or MTU changed); and any NIC on an access VLAN while the
// physical network's current report does not show the bridge filtering
// VLANs with that VLAN listed (a bridge that stopped filtering puts every
// port and the uplink on one segment). Without a report at all (before the
// first one) only the configuration is checked.
func (e *Executor) offSegment(n nicRecord) string {
	if n.Releasing {
		return ""
	}
	p, ok := e.physnet(n.Physnet)
	if !guard.Off(guard.CHNetVLANRecoveryFailClosed) {
		switch {
		case n.Authorized != nil && (n.Authorized.AccessVLAN != uint32(n.Segment.AccessVLAN) || !ok || !p.permitsSegment(n.Segment)):
			return "the NIC's recorded access VLAN is not its authorisation's or no longer permitted on its physical network"
		case n.Authorized == nil && (!ok || n.Segment != p.Segment):
			return "the NIC's recorded segment is no longer its physical network's"
		}
	}
	if n.Segment.AccessVLAN != 0 && e.hasPhysnetReport() && !e.vlanEnforcedNow(n.Physnet, n.Segment.AccessVLAN) &&
		!guard.Off(guard.CHNetVLANFilteringNow) {
		return "the NIC's physical network does not report its bridge filtering VLANs with the NIC's access VLAN now"
	}
	return ""
}

// hasPhysnetReport reports whether the executor has the physical networks'
// report (SetPhysnetStates).
func (e *Executor) hasPhysnetReport() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.physnetStates != nil
}

// vlanEnforcedNow reports whether physical network name's current report
// shows it ready, its bridge filtering VLANs (not untagged) and vlan listed
// among its access VLANs.
func (e *Executor) vlanEnforcedNow(name string, vlan uint16) bool {
	st := e.currentPhysnet(name)
	return st != nil && st.GetReady() && !st.GetUntagged() && hostidentity.PhysnetAllowsVLAN(st, uint32(vlan))
}

// mergeReport appends r to rep.
func mergeReport(rep *netlife.Report, r netlife.Report) {
	rep.Adopted = append(rep.Adopted, r.Adopted...)
	rep.Recreated = append(rep.Recreated, r.Recreated...)
	rep.Released = append(rep.Released, r.Released...)
	rep.Activated = append(rep.Activated, r.Activated...)
	rep.Deactivated = append(rep.Deactivated, r.Deactivated...)
	rep.Conflicts = append(rep.Conflicts, r.Conflicts...)
	rep.Orphans = append(rep.Orphans, r.Orphans...)
	rep.Drift = append(rep.Drift, r.Drift...)
}

// VMNetworkState reports vm's NICs as the host enforces them now (for the
// signed VM answer): every NIC of vm's record (whatever placement it is
// of: more NICs only ever hold more claims), in record order, each with
// whether its TAP may forward, the anti-spoofing its filter enforces and,
// for a NIC on an access VLAN, the VLAN its TAP is an access port of, read
// back from the host (List), never the record's. A NIC is not active
// only when its TAP is missing or down, or its filter is an intact
// deny-all: a TAP that is up with a filter that is not intact may forward.
// A NIC whose filter is missing or not intact enforces nothing (NONE), and
// a Strict one's authorised addresses are the ones its filter lets
// through. None when the host has neither a record of vm's NICs nor a TAP
// stamped for vm's placement binding (any placement when binding is
// empty). An error (the record or the TAPs cannot be read, or the host has
// a TAP of the placement that the record does not name) gives no answer.
func (e *Executor) VMNetworkState(ctx context.Context, vm string, binding []byte) ([]*providerv1.NICState, error) {
	rec, ok, err := e.rec.read(vm)
	if err != nil {
		return nil, err
	}
	if !ok {
		rec = vmRecord{}
	}
	b := e.network()
	if b == nil {
		if len(rec.NICs) == 0 {
			return nil, nil
		}
		return nil, errNoNetwork
	}
	obs, err := b.List(ctx)
	if err != nil {
		return nil, fmt.Errorf("cloudhypervisor: list the TAPs: %w", err)
	}
	byName := map[string]netlife.Observed{}
	for _, o := range obs {
		byName[o.TapName] = o
	}
	recorded := map[string]bool{}
	for _, n := range rec.NICs {
		if name, err := netlife.TapName(netlife.AttachmentID{VMUID: vm, NIC: n.Name}); err == nil {
			recorded[name] = true
		}
	}
	// A TAP of the placement that the record does not name (the record was
	// lost or is behind) may forward: no answer, never one without it.
	if !guard.Off(guard.CHNetNICStateUnrecorded) {
		for _, o := range obs {
			s, perr := netlife.ParseStamp(o.Stamp)
			if perr != nil || s.VMUID != vm || (len(binding) != 0 && !bytes.Equal(s.BindingID, binding)) || recorded[o.TapName] {
				continue
			}
			return nil, fmt.Errorf("cloudhypervisor: the host has a TAP of VM %s that its record does not name", vm)
		}
	}
	var out []*providerv1.NICState
	for _, n := range rec.NICs {
		mac, err := net.ParseMAC(n.MAC)
		if err != nil {
			return nil, fmt.Errorf("cloudhypervisor: the NIC record of VM %s: %w", vm, err)
		}
		st := &providerv1.NICState{Name: n.Name, Mac: mac, Enforced: providerv1.EnforcedAntiSpoof_ENFORCED_ANTI_SPOOF_NONE}
		name, err := netlife.TapName(netlife.AttachmentID{VMUID: vm, NIC: n.Name})
		if err != nil {
			return nil, err
		}
		o, found := byName[name]
		if found && o.Up {
			st.Active = true
		}
		// A NIC on an access VLAN reports the VLAN its TAP is read back as
		// exactly an access port of (0: not exactly one, or no TAP); an
		// untagged NIC's bridge does not filter VLANs, so its TAP's bridge
		// VLANs say nothing: 0.
		if n.Segment.AccessVLAN != 0 {
			// Only while the physical network's current report shows the
			// bridge filtering with the VLAN listed: on a bridge that
			// stopped filtering the TAP's VLAN entries isolate nothing.
			if found && (e.vlanEnforcedNow(n.Physnet, n.Segment.AccessVLAN) || guard.Off(guard.CHNetNICStateVLANReported)) {
				st.AccessVlan = uint32(o.AccessVLAN)
			}
			if guard.Off(guard.CHNetNICStateVLANObserved) {
				// The mutation: report the recorded VLAN.
				st.AccessVlan = uint32(n.Segment.AccessVLAN)
			}
		}
		f := o.Filter
		if guard.Off(guard.CHNetNICStateEnforced) {
			// The mutation: report the recorded authorisation as enforced.
			if m := n.antiSpoof(); m != netlife.AntiSpoofNone {
				allow := n.allowSet(mac)
				addrs, _ := allow.Addrs()
				f = &netlife.ObservedFilter{Mode: m, Intact: true, Active: true, MAC: mac, Addresses: addrs}
			}
		}
		if found && f != nil {
			// An up TAP forwards nothing only behind an intact deny-all
			// filter; a filter that is not intact proves nothing. It
			// enforces its mode only while it is intact.
			if f.Intact && !f.Active {
				st.Active = false
			} else if guard.Off(guard.CHNetNICActiveUnlessDenied) {
				st.Active = st.Active && f.Active && f.Intact
			}
			if f.Intact {
				switch f.Mode {
				case netlife.AntiSpoofMACOnly:
					st.Enforced = providerv1.EnforcedAntiSpoof_ENFORCED_ANTI_SPOOF_MAC_ONLY
				case netlife.AntiSpoofStrict:
					st.Enforced = providerv1.EnforcedAntiSpoof_ENFORCED_ANTI_SPOOF_STRICT
					for _, a := range f.Addresses {
						st.AuthorizedIps = append(st.AuthorizedIps, a.AsSlice())
					}
				}
			}
		}
		out = append(out, st)
	}
	return out, nil
}
