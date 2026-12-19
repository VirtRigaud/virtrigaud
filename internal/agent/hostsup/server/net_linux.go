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

package server

// The net role's verbs: TAP_ENSURE, TAP_OPEN, TAP_SET_STATE, TAP_DELETE and
// TAP_LIST (development networking).
//
// The net role makes and keeps one kind of object: a persistent TAP (tap
// mode, no packet information, a virtio-net header, one queue) whose name is
// netlife.TapName of the VM UID and NIC its stamp names, owned by a uid of
// the VM range, stamped with its owner in its interface alias, enslaved to a
// bridge the configuration names. Every verb:
//
//  1. validates the request without any I/O: the configuration names a
//     network; the stamp is in its grammar; the name is the one derived from
//     the stamp (the agent never names an interface); for TAP_ENSURE the
//     owner is in the VM uid range, the bridge is a configured one and the
//     guest MAC is locally administered unicast;
//  2. reads the named link: an existing one must be a tun device in TAP mode
//     whose stamp names the request's VM, NIC and binding, or it is refused
//     (TARGET_MISMATCH stamp) and never modified;
//  3. acts, serialised with every other verb of the role, and reads back.
//
// The role never creates, changes or deletes a bridge, an uplink, an
// address or a route, and touches no link it did not make: the only writes
// are to TAPs of the agent's shape and, for a filtered TAP, to the TAP's
// objects in the one nftables table it owns (netfilter_linux.go).

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"sort"
	"sync"

	"github.com/go-logr/logr"
	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/config"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/hostsuppb"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/wire"
	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/netfilter"
	"github.com/projectbeskar/virtrigaud/internal/agent/netlife"
)

// maxTapList bounds TAP_LIST's answer (the response's list bound).
const maxTapList = wire.MaxResponseList

// netOps are the net role's host calls; tests replace them.
type netOps interface {
	// link reads a link by name (index 0) or index; errNoLink when absent.
	link(name string, index int32) (link, error)
	// links reads every link.
	links() ([]link, error)
	// createTap makes a persistent TAP owned by netlife.TapOwnerUID with no
	// tun group; it fails when a device of the name exists.
	createTap(name string) error
	// set changes an existing link: its alias (when not empty), address,
	// MTU and master.
	set(index int32, alias string, mac []byte, mtu uint32, master int32) error
	// setAlias sets the link's alias alone.
	setAlias(index int32, alias string) error
	// setUp sets or clears IFF_UP.
	setUp(index int32, up bool) error
	// noIPv6 stops IPv6 address generation on the link.
	noIPv6(index int32) error
	// del deletes a link.
	del(index int32) error
	// openQueue attaches a new queue to the TAP and returns its
	// descriptor.
	openQueue(name string) (int, error)
	// portVLANs reads every bridge port's VLANs, by interface index (one
	// dump; a link on no bridge has none).
	portVLANs() (map[int32][]bridgeVLAN, error)
	// addPortVLAN adds (or re-flags) one VLAN of a bridge port.
	addPortVLAN(index int32, v bridgeVLAN) error
	// delPortVLAN removes one VLAN of a bridge port.
	delPortVLAN(index int32, vid uint16) error
}

// realNetOps are the host's rtnetlink and tun calls.
type realNetOps struct{}

func (realNetOps) with(fn func(r *rtnl) error) error {
	r, err := openRtnl()
	if err != nil {
		return err
	}
	defer r.close()
	return fn(r)
}

func (o realNetOps) link(name string, index int32) (l link, err error) {
	err = o.with(func(r *rtnl) error { l, err = r.getLink(name, index); return err })
	return l, err
}

func (o realNetOps) links() (ls []link, err error) {
	err = o.with(func(r *rtnl) error { ls, err = r.links(); return err })
	return ls, err
}

func (realNetOps) createTap(name string) error { return createTap(name, netlife.TapOwnerUID) }

func (o realNetOps) set(index int32, alias string, mac []byte, mtu uint32, master int32) error {
	return o.with(func(r *rtnl) error {
		// The alias goes first and alone: a TAP is never left enslaved and
		// unstamped by a failure halfway.
		if alias != "" {
			if err := r.change(index, 0, 0, attr(unix.IFLA_IFALIAS, []byte(alias))); err != nil {
				return fmt.Errorf("set the alias: %w", err)
			}
		}
		return r.change(index, 0, 0, attr(unix.IFLA_ADDRESS, mac), attr(unix.IFLA_MTU, u32(mtu)),
			attr(unix.IFLA_MASTER, u32(uint32(master)))) // #nosec G115 -- an interface index
	})
}

func (o realNetOps) setAlias(index int32, alias string) error {
	return o.with(func(r *rtnl) error { return r.change(index, 0, 0, attr(unix.IFLA_IFALIAS, []byte(alias))) })
}

func (o realNetOps) setUp(index int32, up bool) error {
	var flags uint32
	if up {
		flags = unix.IFF_UP
	}
	return o.with(func(r *rtnl) error { return r.change(index, flags, unix.IFF_UP) })
}

func (o realNetOps) noIPv6(index int32) error {
	return o.with(func(r *rtnl) error { return r.change(index, 0, 0, addrGenModeNone()) })
}

func (o realNetOps) del(index int32) error {
	return o.with(func(r *rtnl) error { return r.del(index) })
}

func (realNetOps) openQueue(name string) (int, error) { return tunOpen(name, tapFlags) }

func (o realNetOps) portVLANs() (vs map[int32][]bridgeVLAN, err error) {
	err = o.with(func(r *rtnl) error { vs, err = r.portVLANs(); return err })
	return vs, err
}

func (o realNetOps) addPortVLAN(index int32, v bridgeVLAN) error {
	return o.with(func(r *rtnl) error { return r.portVLAN(index, true, v) })
}

func (o realNetOps) delPortVLAN(index int32, vid uint16) error {
	return o.with(func(r *rtnl) error { return r.portVLAN(index, false, bridgeVLAN{VID: vid}) })
}

// The MTU bounds of TAP_ENSURE's mtu (the kernel's own for an Ethernet
// device: ETH_MIN_MTU and IP_MAX_MTU).
const (
	minTapMTU = 68
	maxTapMTU = 65535
)

// netBackend serves the net role's verbs.
type netBackend struct {
	cfg *config.Config
	ops netOps
	log logr.Logger
	// mu serialises the verbs: a TAP is checked and changed under it.
	mu sync.Mutex
	// f is the TAP filters' state (anti-spoofing), under mu.
	f filters
	// idMu guards bridgeIDs.
	idMu sync.Mutex
	// bridgeIDs are the interface indexes of the configured bridges as the
	// helper first saw them, by name: a bridge deleted and made again has
	// another index, and is not the bridge the helper's TAPs belong to.
	bridgeIDs map[string]int32
}

// noteBridge records the interface index of the configured bridge br when
// the helper has not seen one under its name yet, and reports whether br is
// the bridge it first saw: a bridge made again under the same name has, in
// the ordinary case, another index (the kernel hands indexes out in
// increasing order), so it is not the bridge the helper's TAPs and the
// agent's records were made for. This defends against an accidental
// replacement, not a deliberate one: a holder of CAP_NET_ADMIN can make a
// bridge with an explicit free index. That is a documented residual; the
// segment enforcement (VLAN filtering and the TAP's VLANs) is checked
// independently of the identity. A helper that starts
// after the bridge was replaced records the new one: the agent compares its
// own record of the index (its attach) too.
func (b *netBackend) noteBridge(br link) bool {
	b.idMu.Lock()
	defer b.idMu.Unlock()
	if b.bridgeIDs == nil {
		b.bridgeIDs = map[string]int32{}
	}
	have, ok := b.bridgeIDs[br.Name]
	if !ok {
		b.bridgeIDs[br.Name] = br.Index
		return true
	}
	return have == br.Index
}

// netOutcome is one verb's closed outcome.
type netOutcome struct {
	status pb.Status
	reason string
	err    error
	info   *pb.TapInfo
	list   *pb.TapListResult
	fd     int
}

func netRefuse(s pb.Status, reason string, err error) netOutcome {
	return netOutcome{status: s, reason: reason, err: err, fd: -1}
}

func netOK() netOutcome { return netOutcome{status: pb.Status_OK, reason: role.ReasonNone, fd: -1} }

// isNetVerb reports a net role verb.
func isNetVerb(v role.Verb) bool {
	switch v {
	case role.VerbTapEnsure, role.VerbTapOpen, role.VerbTapSetState, role.VerbTapDelete, role.VerbTapList:
		return true
	}
	return false
}

// checkStamp validates a request's name and stamp: the stamp is in its
// grammar and the name is the one derived from it.
func checkStamp(name, raw string) (netlife.Stamp, *netOutcome) {
	s, err := netlife.ParseStamp(raw)
	if err != nil {
		o := netRefuse(pb.Status_BAD_REQUEST, role.ReasonInvalid, err)
		return netlife.Stamp{}, &o
	}
	want, err := netlife.TapName(s.ID())
	if err != nil || (name != want && !guard.Off(guard.HelperNetTapNameDerived)) || !netlife.ValidTapName(name) {
		o := netRefuse(pb.Status_BAD_REQUEST, role.ReasonInvalid, errors.New("the TAP name is not the one derived from the stamp"))
		return netlife.Stamp{}, &o
	}
	return s, nil
}

// isAgentTap reports a link that is a tun device in TAP mode with a name of
// the agent's shape, other than the filter start check's probe TAP (which
// no verb lists or touches).
func isAgentTap(l link) bool {
	if l.Name == netfilter.ProbeDevice {
		return false
	}
	if guard.Off(guard.HelperNetTunOnly) {
		return netlife.ValidTapName(l.Name)
	}
	return netlife.ValidTapName(l.Name) && l.Kind == iflaInfoKindTun && l.Tun.Type == tunTypeTap
}

// hasAgentShape reports a TAP made the way the helper makes every TAP:
// persistent, one queue, no packet information, a virtio-net header, tun
// owner netlife.TapOwnerUID and no tun group. Every verb checks it, so a
// TAP whose ownership or flags were changed is never opened, set or
// deleted.
func hasAgentShape(l link) bool {
	if guard.Off(guard.HelperNetTapShape) {
		return true
	}
	t := l.Tun
	return t.HasOwner && t.Owner == netlife.TapOwnerUID && !t.HasGroup && t.Persist && !t.MultiQueue && !t.PI && t.VnetHdr
}

// owns checks an existing TAP against the request's stamp. An unstamped TAP
// (one the helper made but did not stamp before it stopped) is accepted only
// when adoptUnstamped is set (TAP_ENSURE, which stamps it): its name and
// shape are then all that identify it.
func owns(l link, s netlife.Stamp, adoptUnstamped bool) *netOutcome {
	mismatch := func(why string) *netOutcome {
		o := netRefuse(pb.Status_TARGET_MISMATCH, role.ReasonStamp, errors.New(why))
		return &o
	}
	if !isAgentTap(l) {
		return mismatch("the link is not a TAP of the agent's")
	}
	if !hasAgentShape(l) {
		return mismatch("the TAP's owner, group or flags are not the ones the helper sets")
	}
	if guard.Off(guard.HelperNetStampRequired) {
		return nil
	}
	stamp, _ := splitAlias(l.Alias)
	if stamp == "" {
		if adoptUnstamped {
			return nil
		}
		return mismatch("the TAP carries no stamp")
	}
	have, err := netlife.ParseStamp(stamp)
	if err != nil || !have.Owns(s) {
		return mismatch("the TAP is stamped for another VM, NIC or binding")
	}
	return nil
}

// info reads a link back as a TapInfo.
func (b *netBackend) info(l link) *pb.TapInfo {
	stamp, _ := splitAlias(l.Alias)
	ti := &pb.TapInfo{Name: l.Name, Stamp: stamp, Up: l.Up, Mac: l.MAC, Mtu: l.MTU, Ifindex: l.Index, AddrGenMode: l.AddrGenMode}
	if l.Tun.HasOwner {
		ti.OwnerUid = l.Tun.Owner
	}
	if l.Master != 0 {
		m, err2 := b.ops.link("", l.Master)
		if err2 == nil {
			ti.Master = m.Name
		}
		// A port's bridge VLANs mean something only on a bridge that
		// filters VLANs with 802.1Q: on any other, every port and the
		// uplink are one segment whatever VLAN entries the port keeps, so
		// none is answered (the TAP is then no access port of any VLAN).
		if vs, err := b.ops.portVLANs(); err == nil && (masterFilters(m, err2) || guard.Off(guard.HelperNetVLANReadbackFiltering)) {
			ti.Vlans = tapVlans(vs[l.Index])
		}
	}
	return ti
}

// tapVlans encodes a port's bridge VLANs.
func tapVlans(vs []bridgeVLAN) []*pb.TapVlan {
	out := make([]*pb.TapVlan, 0, len(vs))
	for _, v := range vs {
		out = append(out, &pb.TapVlan{Vid: uint32(v.VID), Pvid: v.PVID, Untagged: v.Untagged})
	}
	return out
}

// masterFilters reports whether m (read without error, err) is a Linux
// bridge that filters VLANs with 802.1Q.
func masterFilters(m link, err error) bool {
	return err == nil && m.Kind == iflaInfoKindBridge && m.Bridge.VLANFiltering && m.Bridge.VLANProtocol == unix.ETH_P_8021Q
}

// accessVLANs are the bridge VLANs of an access port of vlan: that VLAN
// only, its PVID, egress untagged.
func accessVLANs(vlan uint16) []bridgeVLAN {
	return []bridgeVLAN{{VID: vlan, PVID: true, Untagged: true}}
}

// sameVLANs reports two VLAN sets equal (in any order).
func sameVLANs(a, b []bridgeVLAN) bool {
	if len(a) != len(b) {
		return false
	}
	m := map[bridgeVLAN]int{}
	for _, v := range a {
		m[v]++
	}
	for _, v := range b {
		if m[v] == 0 {
			return false
		}
		m[v]--
	}
	return true
}

// checkSegment refuses, before any write, a request the bridge br cannot
// enforce: a VLAN on a bridge that does not filter VLANs with the 802.1Q
// protocol (the TAP would carry every VLAN), no VLAN on a bridge that does
// (the TAP would land on whatever default PVID the bridge has), or an MTU
// that is not the bridge's or that a port of the bridge (an uplink) cannot
// carry. A TAP's MTU is always the bridge's: a smaller one would lower the
// MTU of a bridge whose MTU follows its ports.
func (b *netBackend) checkSegment(br link, vlan uint16, mtu uint32) *netOutcome {
	refuse := func(reason string, why string) *netOutcome {
		o := netRefuse(pb.Status_UNSUPPORTED_HOST, reason, errors.New(why))
		return &o
	}
	if !guard.Off(guard.HelperNetVLANEnforceable) {
		filtering := br.Bridge.VLANFiltering && br.Bridge.VLANProtocol == unix.ETH_P_8021Q
		switch {
		case vlan != 0 && !filtering:
			return refuse(role.ReasonVLAN, "the bridge does not filter VLANs with 802.1Q: an access VLAN cannot be enforced on it")
		case vlan == 0 && br.Bridge.VLANFiltering:
			return refuse(role.ReasonVLAN, "the bridge filters VLANs and the request names none")
		case vlan == 0 && len(b.cfg.Network.AccessVLANs[br.Name]) != 0:
			return refuse(role.ReasonVLAN, "the bridge has access VLANs configured and the request names none (and the bridge does not filter VLANs)")
		}
	}
	if mtu == 0 || guard.Off(guard.HelperNetMTUChecked) {
		return nil
	}
	if br.MTU != mtu {
		return refuse(role.ReasonMTU, fmt.Sprintf("the bridge's MTU is %d, not %d", br.MTU, mtu))
	}
	ls, err := b.ops.links()
	if err != nil {
		o := netRefuse(pb.Status_INTERNAL, role.ReasonInternal, err)
		return &o
	}
	for _, l := range ls {
		if l.Master == br.Index && !isAgentTap(l) && l.MTU < mtu {
			return refuse(role.ReasonMTU, fmt.Sprintf("a port of the bridge has the MTU %d, smaller than %d", l.MTU, mtu))
		}
	}
	return nil
}

// makeAccessPort makes the TAP l exactly an access port of vlan: the VLAN is
// added as the PVID, egress untagged, first (the PVID moves with it), then
// every other VLAN (the bridge's default PVID, given to every new port) is
// removed, and the VLANs are read back. Only differences are written.
func (b *netBackend) makeAccessPort(l link, vlan uint16) error {
	want := accessVLANs(vlan)
	all, err := b.ops.portVLANs()
	if err != nil {
		return fmt.Errorf("read the TAP's VLANs: %w", err)
	}
	have := all[l.Index]
	if sameVLANs(have, want) {
		return nil
	}
	if !slices.Contains(have, want[0]) {
		if err := b.ops.addPortVLAN(l.Index, want[0]); err != nil {
			return fmt.Errorf("add VLAN %d: %w", vlan, err)
		}
	}
	if !guard.Off(guard.HelperNetAccessPortExact) {
		for _, v := range have {
			if v.VID != vlan {
				if err := b.ops.delPortVLAN(l.Index, v.VID); err != nil {
					return fmt.Errorf("remove VLAN %d: %w", v.VID, err)
				}
			}
		}
	}
	all, err = b.ops.portVLANs()
	if err != nil {
		return fmt.Errorf("read the TAP's VLANs back: %w", err)
	}
	if !sameVLANs(all[l.Index], want) && !guard.Off(guard.HelperNetAccessPortExact) {
		return errors.New("the TAP's VLANs read back are not its one access VLAN")
	}
	return nil
}

// readBack reads a TAP after a change.
func (b *netBackend) readBack(name string) netOutcome {
	l, err := b.ops.link(name, 0)
	if err != nil {
		return netRefuse(pb.Status_INTERNAL, role.ReasonInternal, fmt.Errorf("read the TAP back: %w", err))
	}
	o := netOK()
	o.info = b.info(l)
	return o
}

// ensure serves TAP_ENSURE.
func (b *netBackend) ensure(r *pb.TapEnsure) netOutcome {
	s, bad := checkStamp(r.GetName(), r.GetStamp())
	if bad != nil {
		return *bad
	}
	owner, bridge := r.GetOwnerUid(), r.GetBridge()
	if !inVMRange(b.cfg, owner) && !guard.Off(guard.HelperNetOwnerRange) {
		return netRefuse(pb.Status_OUT_OF_RANGE, role.ReasonRange, fmt.Errorf("owner uid %d is outside the VM uid range", owner))
	}
	if s.OwnerUID != owner {
		return netRefuse(pb.Status_BAD_REQUEST, role.ReasonInvalid, errors.New("the stamp names another VM uid than the request"))
	}
	if !b.cfg.Network.HasBridge(bridge) && !guard.Off(guard.HelperNetBridgeConfigured) {
		return netRefuse(pb.Status_UNSUPPORTED_HOST, role.ReasonBridge, errors.New("the bridge is not a configured one"))
	}
	if !netlife.LocalUnicast(r.GetGuestMac()) {
		return netRefuse(pb.Status_BAD_REQUEST, role.ReasonInvalid, errors.New("the guest MAC is not locally administered unicast"))
	}
	if r.GetAccessVlan() > config.MaxVLAN || (r.GetMtu() != 0 && (r.GetMtu() < minTapMTU || r.GetMtu() > maxTapMTU)) {
		return netRefuse(pb.Status_BAD_REQUEST, role.ReasonInvalid, errors.New("the access VLAN or the MTU is out of bounds"))
	}
	vlan, mtu := uint16(r.GetAccessVlan()), r.GetMtu() // #nosec G115 -- at most config.MaxVLAN, checked above
	if vlan != 0 && !b.cfg.Network.AllowsVLAN(bridge, vlan) && !guard.Off(guard.HelperNetVLANAllowed) {
		o := netRefuse(pb.Status_OUT_OF_RANGE, role.ReasonVLAN, fmt.Errorf("VLAN %d is not an access VLAN the configuration allows on the bridge", vlan))
		return b.downOnSegmentRefusal(r.GetName(), s, o)
	}
	br, err := b.ops.link(bridge, 0)
	if errors.Is(err, errNoLink) || (err == nil && br.Kind != iflaInfoKindBridge) {
		return netRefuse(pb.Status_UNSUPPORTED_HOST, role.ReasonBridge, errors.New("the host has no bridge of the configured name"))
	}
	if err != nil {
		return netRefuse(pb.Status_INTERNAL, role.ReasonInternal, err)
	}
	// The kernel resolves an alternative name of an interface too: the
	// link read is the configured bridge only when its primary name is the
	// configured one, and only when it is the bridge first seen under it.
	if br.Name != bridge && !guard.Off(guard.HelperNetBridgeNameExact) {
		return netRefuse(pb.Status_UNSUPPORTED_HOST, role.ReasonBridge, errors.New("the name resolves to another interface than the configured bridge (an alternative name)"))
	}
	if !b.noteBridge(br) && !guard.Off(guard.HelperNetBridgeIdentity) {
		return b.downOnSegmentRefusal(r.GetName(), s, netRefuse(pb.Status_UNSUPPORTED_HOST, role.ReasonBridge,
			errors.New("the bridge is not the one the helper first saw under its name (it was deleted and made again)")))
	}
	if bad := b.checkSegment(br, vlan, mtu); bad != nil {
		if bad.reason == role.ReasonVLAN {
			return b.downOnSegmentRefusal(r.GetName(), s, *bad)
		}
		return *bad
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	name := r.GetName()
	l, err := b.ops.link(name, 0)
	fresh := false
	switch {
	case errors.Is(err, errNoLink):
		fresh = true
		if err := b.ops.createTap(name); err != nil {
			return netRefuse(pb.Status_INTERNAL, role.ReasonInternal, fmt.Errorf("create the TAP: %w", err))
		}
		if l, err = b.ops.link(name, 0); err != nil {
			return netRefuse(pb.Status_INTERNAL, role.ReasonInternal, fmt.Errorf("read the new TAP: %w", err))
		}
		// A new TAP is down until it is activated.
	case err != nil:
		return netRefuse(pb.Status_INTERNAL, role.ReasonInternal, err)
	default:
		if bad := owns(l, s, true); bad != nil {
			return *bad
		}
		if st, _ := splitAlias(l.Alias); st != "" {
			if have, err := netlife.ParseStamp(st); err == nil && have.OwnerUID != owner {
				return netRefuse(pb.Status_TARGET_MISMATCH, role.ReasonStamp, errors.New("the TAP is stamped for another VM uid"))
			}
		}
	}
	if !hasAgentShape(l) || !isAgentTap(l) {
		return netRefuse(pb.Status_TARGET_MISMATCH, role.ReasonStamp, errors.New("the TAP's owner, group or flags are not the ones the helper sets"))
	}
	stamp, _ := splitAlias(l.Alias)
	if stamp == "" {
		stamp = s.String()
	}
	// A filtered TAP gets its filter (deny-all) before it is enslaved: a
	// TAP whose filter cannot be installed never forwards (a new one is
	// never enslaved, an existing one is set down). Its filter mark is
	// written first, so the TAP is known as a filtered one even when the
	// helper or its table is lost.
	if f := r.GetFilter(); f != nil {
		bad := b.markFiltered(l, stamp, f)
		if bad == nil {
			bad = b.ensureFilter(l, f, r.GetGuestMac(), fresh)
		}
		if bad != nil {
			if l.Up && !guard.Off(guard.HelperNetFilterFailClosed) {
				if err := b.ops.setUp(l.Index, false); err != nil {
					bad.err = errors.Join(bad.err, fmt.Errorf("set the TAP down: %w", err))
				}
			}
			return *bad
		}
		if l, err = b.ops.link(name, 0); err != nil {
			return netRefuse(pb.Status_INTERNAL, role.ReasonInternal, fmt.Errorf("read the TAP: %w", err))
		}
	}
	// The stamp is written when the TAP has none (a mark written above
	// carries it already).
	alias := stamp
	if marked(l) {
		alias = l.Alias
	}
	// An existing TAP is never moved to another bridge (it would carry that
	// bridge's default PVID until made an access port again), and one on no
	// bridge is set down before it is enslaved.
	if !guard.Off(guard.HelperNetNoReenslave) {
		switch {
		case l.Master != 0 && l.Master != br.Index:
			return netRefuse(pb.Status_TARGET_MISMATCH, role.ReasonBridge, errors.New("the TAP is enslaved to another bridge"))
		case l.Master == 0 && l.Up:
			if err := b.ops.setUp(l.Index, false); err != nil {
				return netRefuse(pb.Status_INTERNAL, role.ReasonInternal, fmt.Errorf("set the TAP down before it is enslaved: %w", err))
			}
		}
	}
	if alias == l.Alias {
		alias = "" // already written
	}
	// No IPv6 address on the host side of a VM's TAP, set before the TAP is
	// enslaved or ever up, so it never gets a link-local address. A host
	// without IPv6 refuses the attribute; the failure is logged and the
	// read-back reports the mode.
	ipv6First := !guard.Off(guard.HelperNetNoIPv6First)
	if ipv6First {
		b.noIPv6(l)
	}
	if err := b.ops.set(l.Index, alias, netlife.HostMAC(r.GetGuestMac()), br.MTU, br.Index); err != nil {
		return netRefuse(pb.Status_INTERNAL, role.ReasonInternal, fmt.Errorf("set the TAP: %w", err))
	}
	if !ipv6First {
		b.noIPv6(l)
	}
	if vlan != 0 {
		if err := b.makeAccessPort(l, vlan); err != nil {
			return b.failClosed(l, fmt.Errorf("make the TAP an access port: %w", err))
		}
	}
	o := b.readBack(name)
	if r.GetFilter() != nil {
		b.echoFilter(&o, name)
	}
	return o
}

// downOnSegmentRefusal answers o, a refusal of TAP_ENSURE's segment (a VLAN
// the configuration no longer allows on the bridge, a VLAN on a bridge that
// no longer filters VLANs with 802.1Q, no VLAN on a bridge that filters
// them), after setting the existing TAP name of stamp s down when it is up:
// a TAP whose segment cannot be enforced must not forward (a bridge that
// stopped filtering puts every port and the uplink on one segment). A TAP
// that is not the stamp's, or not the agent's, is never touched.
func (b *netBackend) downOnSegmentRefusal(name string, s netlife.Stamp, o netOutcome) netOutcome {
	if guard.Off(guard.HelperNetSegmentRefusalSetsDown) {
		return o
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	l, err := b.ops.link(name, 0)
	if err != nil || owns(l, s, false) != nil || !l.Up {
		return o
	}
	if err := b.ops.setUp(l.Index, false); err != nil {
		o.err = errors.Join(o.err, fmt.Errorf("set the TAP down: %w", err))
		return o
	}
	b.log.Info("TAP set down: its segment cannot be enforced on its bridge now", "role", role.Net.String(), "target", name)
	return o
}

// failClosed answers a TAP whose VLANs could not be made right: it is set
// down first when it was up (a running VM's TAP must not forward on a VLAN
// it was not given), and the failure is answered.
func (b *netBackend) failClosed(l link, cause error) netOutcome {
	if !guard.Off(guard.HelperNetSegmentFailClosed) {
		if cur, err := b.ops.link("", l.Index); err == nil && cur.Up {
			if err := b.ops.setUp(l.Index, false); err != nil {
				cause = errors.Join(cause, fmt.Errorf("set the TAP down: %w", err))
			}
		}
	}
	return netRefuse(pb.Status_INTERNAL, role.ReasonInternal, cause)
}

// noIPv6 stops IPv6 address generation on l, logging a failure.
func (b *netBackend) noIPv6(l link) {
	if err := b.ops.noIPv6(l.Index); err != nil {
		b.log.Info("cannot stop IPv6 address generation on a TAP", "role", role.Net.String(), "target", l.Name, "error", err.Error())
	}
}

// existing reads the request's TAP and checks its stamp; missing is true
// for an absent TAP. adoptUnstamped accepts an unstamped TAP of the agent's
// shape, as TAP_ENSURE does.
func (b *netBackend) existing(name, raw string, adoptUnstamped bool) (l link, missing bool, bad *netOutcome) {
	s, bad := checkStamp(name, raw)
	if bad != nil {
		return link{}, false, bad
	}
	l, err := b.ops.link(name, 0)
	if errors.Is(err, errNoLink) {
		return link{}, true, nil
	}
	if err != nil {
		o := netRefuse(pb.Status_INTERNAL, role.ReasonInternal, err)
		return link{}, false, &o
	}
	if bad := owns(l, s, adoptUnstamped); bad != nil {
		return link{}, false, bad
	}
	return l, false, nil
}

// open serves TAP_OPEN.
func (b *netBackend) open(r *pb.TapOpen) netOutcome {
	b.mu.Lock()
	defer b.mu.Unlock()
	l, missing, bad := b.existing(r.GetName(), r.GetStamp(), false)
	switch {
	case bad != nil:
		return *bad
	case missing:
		return netRefuse(pb.Status_LEAF_UNKNOWN, role.ReasonTapMissing, errors.New("no such TAP"))
	case l.Tun.Queues > 0:
		return netRefuse(pb.Status_LEAF_BUSY, role.ReasonTapBusy, errors.New("the TAP's queue is held"))
	}
	fd, err := b.ops.openQueue(l.Name)
	if errors.Is(err, unix.EBUSY) {
		return netRefuse(pb.Status_LEAF_BUSY, role.ReasonTapBusy, err)
	}
	if err != nil {
		return netRefuse(pb.Status_INTERNAL, role.ReasonInternal, err)
	}
	// The queue was attached by name: the TAP of that name must still be
	// the one checked (same index, same stamp and shape), or the queue is
	// closed. This closes the window between the check and the attach.
	if !guard.Off(guard.HelperNetOpenRechecked) {
		after, missing, bad := b.existing(r.GetName(), r.GetStamp(), false)
		if bad != nil || missing || after.Index != l.Index {
			_ = unix.Close(fd)
			return netRefuse(pb.Status_TARGET_MISMATCH, role.ReasonStamp, errors.New("the TAP changed while its queue was attached"))
		}
	}
	o := netOK()
	o.info, o.fd = b.info(l), fd
	return o
}

// setState serves TAP_SET_STATE.
func (b *netBackend) setState(r *pb.TapSetState) netOutcome {
	b.mu.Lock()
	defer b.mu.Unlock()
	l, missing, bad := b.existing(r.GetName(), r.GetStamp(), false)
	switch {
	case bad != nil:
		return *bad
	case missing:
		return netRefuse(pb.Status_LEAF_UNKNOWN, role.ReasonTapMissing, errors.New("no such TAP"))
	}
	if r.GetUp() && !guard.Off(guard.HelperNetUpRechecksVLAN) {
		if bad := b.checkForwarding(l); bad != nil {
			return *bad
		}
	}
	// A TAP is set up only with its filter active when it is a filtered
	// one, and never with a filter it does not have; a TAP whose filter
	// cannot be made active is set down.
	if r.GetUp() {
		var bad *netOutcome
		if f := r.GetFilter(); f != nil {
			bad = b.activateFilter(l, f)
		} else if !guard.Off(guard.HelperNetFilterRequired) {
			bad = b.unfilteredUp(l)
		}
		if bad != nil {
			if l.Up && !guard.Off(guard.HelperNetFilterFailClosed) {
				if err := b.ops.setUp(l.Index, false); err != nil {
					bad.err = errors.Join(bad.err, fmt.Errorf("set the TAP down: %w", err))
				}
			}
			return *bad
		}
	}
	if l.Up != r.GetUp() {
		if err := b.ops.setUp(l.Index, r.GetUp()); err != nil {
			return netRefuse(pb.Status_INTERNAL, role.ReasonInternal, err)
		}
	}
	if !r.GetUp() {
		b.denyFilter(l.Name)
	}
	o := b.readBack(l.Name)
	if _, filtered := b.f.filtered[l.Name]; filtered || r.GetFilter() != nil || marked(l) {
		b.echoFilter(&o, l.Name)
	}
	return o
}

// checkForwarding refuses to set the TAP l up unless its bridge VLANs are
// ones the helper would have made, read again now (TAP_ENSURE may have
// stopped between enslaving it and making it an access port, a VLAN may
// have been removed from the configuration, or the bridge's VLAN filtering
// changed since):
//
//   - on a bridge that filters VLANs, the bridge filters with 802.1Q and
//     the TAP is exactly an access port (PVID, egress untagged) of one VLAN
//     the configuration allows on that bridge;
//   - on a bridge that does not filter VLANs, the configuration allows no
//     access VLAN on the bridge (it is meant to filter), and the TAP carries
//     no VLAN or only the bridge's default PVID (it was never made an access
//     port).
//
// A TAP on no bridge forwards nowhere and may be set up; a TAP whose master
// is not a Linux bridge (a bond, a VRF, Open vSwitch) is refused.
func (b *netBackend) checkForwarding(l link) *netOutcome {
	if l.Master == 0 {
		return nil
	}
	br, err := b.ops.link("", l.Master)
	if err != nil {
		o := netRefuse(pb.Status_INTERNAL, role.ReasonInternal, fmt.Errorf("read the TAP's bridge: %w", err))
		return &o
	}
	return b.refuseForwarding(l, br, b.ops.portVLANs, true)
}

// refuseForwarding is checkForwarding's decision for the TAP l (enslaved to
// the link br, read now), with the bridge ports' VLANs read by portVLANs
// (the bridge watch reads them once for every TAP). withMTU adds the check
// that the TAP's MTU is its bridge's, which a TAP is set up with and a
// running one is not cut for.
func (b *netBackend) refuseForwarding(l, br link, portVLANs func() (map[int32][]bridgeVLAN, error), withMTU bool) *netOutcome {
	refuse := func(why string) *netOutcome {
		o := netRefuse(pb.Status_UNSUPPORTED_HOST, role.ReasonVLAN, errors.New(why))
		return &o
	}
	internal := func(err error) *netOutcome {
		o := netRefuse(pb.Status_INTERNAL, role.ReasonInternal, err)
		return &o
	}
	if br.Kind != iflaInfoKindBridge {
		// A bond, a VRF or an Open vSwitch port: no backend of the helper's
		// makes one, and its VLANs are not the bridge's.
		o := netRefuse(pb.Status_UNSUPPORTED_HOST, role.ReasonBridge, errors.New("the TAP's master is not a Linux bridge"))
		return &o
	}
	// The TAP's master must be a bridge the configuration names: a TAP moved
	// onto another bridge (one that may not filter VLANs) must not forward.
	if !b.cfg.Network.HasBridge(br.Name) && !guard.Off(guard.HelperNetForwardingConfiguredBridge) {
		o := netRefuse(pb.Status_UNSUPPORTED_HOST, role.ReasonBridge, errors.New("the TAP's bridge is not one the configuration names"))
		return &o
	}
	if b.cfg.Network.HasBridge(br.Name) && !b.noteBridge(br) && !guard.Off(guard.HelperNetForwardingBridgeIdentity) {
		o := netRefuse(pb.Status_UNSUPPORTED_HOST, role.ReasonBridge, errors.New("the TAP's bridge is not the one the helper first saw under its name"))
		return &o
	}
	if withMTU && l.MTU != br.MTU && !guard.Off(guard.HelperNetUpChecksMTU) {
		o := netRefuse(pb.Status_UNSUPPORTED_HOST, role.ReasonMTU, fmt.Errorf("the TAP's MTU is %d, not its bridge's %d", l.MTU, br.MTU))
		return &o
	}
	all, err := portVLANs()
	if err != nil {
		return internal(fmt.Errorf("read the TAP's VLANs: %w", err))
	}
	vs := all[l.Index]
	if br.Bridge.VLANFiltering {
		if br.Bridge.VLANProtocol != unix.ETH_P_8021Q || len(vs) != 1 || !vs[0].PVID || !vs[0].Untagged ||
			!b.cfg.Network.AllowsVLAN(br.Name, vs[0].VID) {
			return refuse("the TAP is not exactly an access port of a VLAN the configuration allows on its bridge")
		}
		return nil
	}
	if len(b.cfg.Network.AccessVLANs[br.Name]) != 0 {
		return refuse("the TAP's bridge has access VLANs configured and does not filter VLANs")
	}
	if len(vs) > 1 || (len(vs) == 1 && (vs[0].VID != br.Bridge.DefaultPVID || !vs[0].PVID || !vs[0].Untagged)) {
		return refuse("the TAP carries VLANs on a bridge that does not filter VLANs")
	}
	return nil
}

// remove serves TAP_DELETE: an absent TAP is deleted. An unstamped TAP of
// the agent's shape whose name is the request's (the helper stopped between
// making it and stamping it) is deleted too, by the rule TAP_ENSURE adopts
// it with: otherwise a launch that failed there could never release it.
func (b *netBackend) remove(r *pb.TapDelete) netOutcome {
	b.mu.Lock()
	defer b.mu.Unlock()
	l, missing, bad := b.existing(r.GetName(), r.GetStamp(), true)
	if bad != nil {
		return *bad
	}
	if !missing {
		if err := b.ops.del(l.Index); err != nil && !errors.Is(err, unix.ENODEV) {
			return netRefuse(pb.Status_INTERNAL, role.ReasonInternal, err)
		}
	}
	// The filter goes after its TAP: a TAP never forwards without it.
	if err := b.removeFilter(r.GetName()); err != nil {
		return netRefuse(pb.Status_INTERNAL, role.ReasonInternal, err)
	}
	return netOK()
}

// list serves the unpaged TAP_LIST (an empty request, the first protocol):
// the TAPs of the agent's shape with their filters, at most maxTapList of
// them; more are answered as an overflow, with the TAPs held.
func (b *netBackend) list() netOutcome {
	b.mu.Lock()
	defer b.mu.Unlock()
	taps, overflow, filtering, fail := b.snapshot(maxTapList)
	if fail != nil {
		return *fail
	}
	o := netOK()
	o.list = &pb.TapListResult{Taps: taps, Overflow: overflow, Filtering: filtering}
	return o
}

// snapshot reads the TAPs of the agent's shape and what the helper says
// about its filters, as one answer, under b.mu: at most limit TAPs (overflow
// when there are more; limit < 0: all). A snapshot whose VLANs or links
// cannot be read is a refusal, never an answer without them.
func (b *netBackend) snapshot(limit int) (taps []*pb.TapInfo, overflow, filtering bool, fail *netOutcome) {
	refuse := func(err error) *netOutcome {
		o := netRefuse(pb.Status_INTERNAL, role.ReasonInternal, err)
		return &o
	}
	ls, err := b.ops.links()
	if errors.Is(err, errRtnlTooMany) && !guard.Off(guard.HelperNetTapListLinkBound) {
		// More links than one dump holds (of any kind): the list is not
		// read, so it is overflow, the answer for a host past the maximum,
		// never an internal error.
		return nil, true, false, nil
	}
	if err != nil {
		return nil, false, false, refuse(err)
	}
	names := map[int32]string{}
	byIndex := map[int32]link{}
	for _, l := range ls {
		names[l.Index] = l.Name
		byIndex[l.Index] = l
	}
	// The VLANs of every port, read once: a list whose VLANs cannot be read
	// fails rather than answer TAPs without them.
	vlans, err := b.ops.portVLANs()
	if errors.Is(err, errRtnlTooMany) && !guard.Off(guard.HelperNetTapListLinkBound) {
		return nil, true, false, nil
	}
	if err != nil {
		return nil, false, false, refuse(fmt.Errorf("read the bridge VLANs: %w", err))
	}
	states, filtering, downed := b.listFilters(ls)
	for _, l := range ls {
		if !isAgentTap(l) {
			continue
		}
		if limit >= 0 && len(taps) == limit {
			overflow = true
			break
		}
		stamp, _ := splitAlias(l.Alias)
		ti := &pb.TapInfo{Name: l.Name, Stamp: stamp, Up: l.Up, Mac: l.MAC, Mtu: l.MTU, Ifindex: l.Index, Master: names[l.Master],
			AddrGenMode: l.AddrGenMode}
		// As info: a port's VLANs only on a bridge that filters VLANs.
		if m, ok := byIndex[l.Master]; l.Master != 0 &&
			(masterFilters(m, nil) && ok || guard.Off(guard.HelperNetVLANReadbackFiltering)) {
			ti.Vlans = tapVlans(vlans[l.Index])
		}
		if l.Tun.HasOwner {
			ti.OwnerUid = l.Tun.Owner
		}
		ti.Filter = states[l.Name]
		if downed[l.Name] {
			ti.Up = false
		}
		taps = append(taps, ti)
	}
	return taps, overflow, filtering, nil
}

// tapListPageBudget is the most bytes of TAPs one page holds: the response
// bound less what its other fields, the envelope and the version byte take.
const tapListPageBudget = wire.MaxResponse - 1024

// checkTapListRequest refuses a TAP_LIST request outside its bounds: the
// page size within role.MaxTapPage, the cursor a TAP name of the agent's
// shape, the epoch exactly role.TapListEpochLen bytes and present exactly
// with a cursor (a continuation always names the list it continues). An
// unpaged request has none of them.
func checkTapListRequest(r *pb.TapList) *netOutcome {
	if guard.Off(guard.HelperNetTapListRequestBounds) {
		return nil
	}
	bad := func(msg string) *netOutcome {
		o := netRefuse(pb.Status_BAD_REQUEST, role.ReasonInvalid, errors.New(msg))
		return &o
	}
	switch {
	case r.GetPageSize() == 0 && (r.GetAfter() != "" || len(r.GetEpoch()) != 0):
		return bad("a cursor or an epoch on an unpaged TAP_LIST")
	case r.GetPageSize() > role.MaxTapPage:
		return bad("the TAP_LIST page size is over the page bound")
	case r.GetAfter() != "" && !netlife.ValidTapName(r.GetAfter()):
		return bad("the TAP_LIST cursor is not a TAP name")
	case len(r.GetEpoch()) != 0 && len(r.GetEpoch()) != role.TapListEpochLen:
		return bad("the TAP_LIST epoch is not a digest")
	case (r.GetAfter() == "") != (len(r.GetEpoch()) == 0):
		return bad("a TAP_LIST cursor and its epoch go together")
	}
	return nil
}

// listRequest serves TAP_LIST: the unpaged answer of an empty request, else
// one page.
func (b *netBackend) listRequest(r *pb.TapList) netOutcome {
	if o := checkTapListRequest(r); o != nil {
		return *o
	}
	if r.GetPageSize() == 0 {
		return b.list()
	}
	return b.listPage(r)
}

// tapListEpoch is the epoch of a list: the SHA-256 of every TAP as listed
// (in the list's order) and of whether the helper filters. Any change of the
// list, of a TAP in it or of what the helper says about its filters, changes
// it.
func tapListEpoch(taps []*pb.TapInfo, filtering bool) ([]byte, error) {
	h := sha256.New()
	var n [8]byte
	for _, ti := range taps {
		b, err := proto.MarshalOptions{Deterministic: true}.Marshal(ti)
		if err != nil {
			return nil, fmt.Errorf("encode TAP %s: %w", ti.GetName(), err)
		}
		binary.BigEndian.PutUint64(n[:], uint64(len(b)))
		_, _ = h.Write(n[:])
		_, _ = h.Write(b)
	}
	if filtering {
		_, _ = h.Write([]byte{1})
	} else {
		_, _ = h.Write([]byte{0})
	}
	return h.Sum(nil), nil
}

// listPage serves one page of a paged TAP_LIST: the list is read as one
// snapshot, ordered by name, and cut after the request's cursor at the page
// size or the response size bound. Every page carries the list's epoch; a
// request that names another epoch (the list changed between its pages) is
// answered "changed" and no TAP. A host with more TAPs than role.MaxTapList
// is answered overflow and no TAP.
func (b *netBackend) listPage(r *pb.TapList) netOutcome {
	b.mu.Lock()
	defer b.mu.Unlock()
	limit := role.MaxTapList
	if guard.Off(guard.HelperNetTapListBound) {
		limit = -1
	}
	taps, overflow, filtering, fail := b.snapshot(limit)
	if fail != nil {
		return *fail
	}
	res := &pb.TapListResult{Filtering: filtering}
	o := netOK()
	o.list = res
	if overflow {
		res.Overflow = true
		return o
	}
	if !guard.Off(guard.HelperNetTapListSorted) {
		sort.Slice(taps, func(i, j int) bool { return taps[i].GetName() < taps[j].GetName() })
	}
	epoch, err := tapListEpoch(taps, filtering)
	if err != nil {
		return netRefuse(pb.Status_INTERNAL, role.ReasonInternal, err)
	}
	res.Epoch, res.Total = epoch, uint32(len(taps)) // #nosec G115 -- at most role.MaxTapList
	if len(r.GetEpoch()) != 0 && !bytes.Equal(r.GetEpoch(), epoch) && !guard.Off(guard.HelperNetTapListEpoch) {
		res.Changed = true
		return o
	}
	start := 0
	if after := r.GetAfter(); after != "" {
		start = sort.Search(len(taps), func(i int) bool { return taps[i].GetName() > after })
	}
	size := 0
	i := start
	for ; i < len(taps) && i-start < int(r.GetPageSize()); i++ {
		// Every page holds one TAP at least, so a list is always read.
		size += proto.Size(taps[i]) + 4
		if i > start && size > tapListPageBudget && !guard.Off(guard.HelperNetTapListPageBytes) {
			break
		}
		res.Taps = append(res.Taps, taps[i])
	}
	if i < len(taps) {
		res.Next = res.Taps[len(res.Taps)-1].GetName()
	}
	return o
}

// inVMRange reports a uid of the configured VM uid range.
func inVMRange(c *config.Config, uid uint32) bool {
	r := c.VMUIDs
	return r.Count > 0 && uid >= r.Base && uint64(uid) < uint64(r.Base)+uint64(r.Count)
}

// initNet builds the net role's backend.
func (s *Server) initNet() {
	if s.o.Role != role.Net {
		return
	}
	ops := s.o.netOps
	if ops == nil {
		ops = realNetOps{}
	}
	s.net = &netBackend{cfg: s.o.Config, ops: ops, log: s.o.Log}
	nft := s.o.nftOps
	if nft == nil && s.o.Config.Network != nil && s.o.Config.Network.Nft != "" {
		nft = realNft{path: s.o.Config.Network.Nft}
	}
	s.net.initFilters(nft)
}

// dispatchNet answers a net role verb.
func (s *Server) dispatchNet(x *exchange) (pb.Status, string, *pb.Response) {
	if s.net == nil {
		return pb.Status_NOT_IMPLEMENTED, role.ReasonNotImplemented, nil
	}
	if s.o.Config.Network == nil {
		return pb.Status_NOT_YET, role.ReasonNetwork, nil
	}
	var o netOutcome
	switch x.verb {
	case role.VerbTapEnsure:
		o = s.net.ensure(x.req.GetTapEnsure())
		x.rec.Target = x.req.GetTapEnsure().GetName()
	case role.VerbTapOpen:
		o = s.net.open(x.req.GetTapOpen())
		x.rec.Target = x.req.GetTapOpen().GetName()
	case role.VerbTapSetState:
		o = s.net.setState(x.req.GetTapSetState())
		x.rec.Target = x.req.GetTapSetState().GetName()
	case role.VerbTapDelete:
		o = s.net.remove(x.req.GetTapDelete())
		x.rec.Target = x.req.GetTapDelete().GetName()
	case role.VerbTapList:
		o = s.net.listRequest(x.req.GetTapList())
	}
	// Only a name of the agent's shape is recorded.
	if !netlife.ValidTapName(x.rec.Target) {
		x.rec.Target = ""
	}
	if o.status != pb.Status_OK {
		if o.fd >= 0 {
			_ = unix.Close(o.fd)
		}
		s.o.Log.Info("net verb refused", "role", s.o.Role.String(), "verb", x.verb.String(),
			"status", o.status.String(), "reason", o.reason, "target", x.rec.Target, "error", fmt.Sprint(o.err))
		return o.status, o.reason, nil
	}
	if o.fd >= 0 {
		x.respFDs = []int{o.fd}
	}
	switch {
	case o.info != nil:
		return o.status, o.reason, &pb.Response{Result: &pb.Response_Tap{Tap: o.info}}
	case o.list != nil:
		return o.status, o.reason, &pb.Response{Result: &pb.Response_Taps{Taps: o.list}}
	}
	return o.status, o.reason, nil
}
