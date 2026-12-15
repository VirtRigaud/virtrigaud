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

import (
	"encoding/binary"
	"errors"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/config"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/hostsuppb"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
)

// netTestVLAN is the access VLAN of the segment tests.
const netTestVLAN = 120

// vlanCfg is netCfg allowing netTestVLAN on the test bridge.
func vlanCfg(t *testing.T) *config.Config {
	c := netCfg(t)
	c.Network.AccessVLANs = map[string][]uint16{netTestBridge: {netTestVLAN}}
	return c
}

// filteringNet is a fake host whose test bridge filters VLANs with 802.1Q.
func filteringNet() *fakeNet {
	f := newFakeNet()
	f.ls[netTestBridge].Bridge = bridgeInfo{VLANFiltering: true, VLANProtocol: unix.ETH_P_8021Q}
	return f
}

// vlanReq is an ensure request of the test attachment as an access port of
// netTestVLAN on the test bridge's MTU.
func vlanReq(c *config.Config) *pb.TapEnsure {
	r := ensureReq(c, testAttachment(1))
	r.AccessVlan, r.Mtu = netTestVLAN, 1450
	return r
}

func tapVlan(vid uint32) []*pb.TapVlan { return []*pb.TapVlan{{Vid: vid, Pvid: true, Untagged: true}} }

func sameTapVlans(a, b []*pb.TapVlan) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].GetVid() != b[i].GetVid() || a[i].GetPvid() != b[i].GetPvid() || a[i].GetUntagged() != b[i].GetUntagged() {
			return false
		}
	}
	return true
}

// TestNetEnsureAccessVLAN: TAP_ENSURE with an access VLAN makes the TAP an
// access port of exactly that VLAN (PVID, egress untagged), removing the
// default PVID the bridge gave it, after it is enslaved and while it is
// down; a second ensure writes no VLAN again; the read-back answers the
// VLAN and the bridge's MTU.
func TestNetEnsureAccessVLAN(t *testing.T) {
	c, f := vlanCfg(t), filteringNet()
	b := &netBackend{cfg: c, ops: f, log: logr.Discard()}
	r := vlanReq(c)
	o := b.ensure(r)
	if o.status != pb.Status_OK {
		t.Fatalf("ensure: %v %s %v", o.status, o.reason, o.err)
	}
	if !sameTapVlans(o.info.GetVlans(), tapVlan(netTestVLAN)) || o.info.GetMtu() != 1450 || o.info.GetUp() {
		t.Fatalf("info %+v", o.info)
	}
	want := []string{"create " + r.Name, "noipv6 " + r.Name, "set " + r.Name, "addvlan 120", "delvlan 1"}
	if strings.Join(f.writes, ",") != strings.Join(want, ",") {
		t.Fatalf("writes %v, want %v", f.writes, want)
	}
	f.writes = nil
	if o := b.ensure(r); o.status != pb.Status_OK || !sameTapVlans(o.info.GetVlans(), tapVlan(netTestVLAN)) {
		t.Fatalf("again: %v %+v", o.status, o.info)
	}
	for _, w := range f.writes {
		if strings.Contains(w, "vlan") || strings.HasPrefix(w, "create") {
			t.Fatalf("a second ensure wrote %v", f.writes)
		}
	}
	// TAP_LIST answers the VLANs too.
	if o := b.list(); len(o.list.GetTaps()) != 1 || !sameTapVlans(o.list.GetTaps()[0].GetVlans(), tapVlan(netTestVLAN)) {
		t.Fatalf("list %+v", o.list)
	}
}

// TestNetEnsureRepairsVLANDrift: an existing (up) TAP of the attachment
// that carries other VLANs, or its VLAN as no PVID, is made exactly the
// access port again and stays up.
func TestNetEnsureRepairsVLANDrift(t *testing.T) {
	c, f := vlanCfg(t), filteringNet()
	b := &netBackend{cfg: c, ops: f, log: logr.Discard()}
	r := vlanReq(c)
	if o := b.ensure(r); o.status != pb.Status_OK {
		t.Fatal(o.err)
	}
	l := f.ls[r.Name]
	l.Up = true
	f.vlans[l.Index] = []bridgeVLAN{{VID: netTestVLAN, Untagged: true}, {VID: 1, PVID: true, Untagged: true}, {VID: 130}}
	o := b.ensure(r)
	if o.status != pb.Status_OK || !sameTapVlans(o.info.GetVlans(), tapVlan(netTestVLAN)) || !o.info.GetUp() {
		t.Fatalf("repair: %v %v %+v", o.status, o.err, o.info)
	}
}

// TestNetSegmentRefusals: a VLAN the configuration does not allow on the
// bridge, a VLAN on a bridge that does not filter VLANs with 802.1Q, no
// VLAN on a bridge that does, out-of-bounds values, an MTU that is not the
// bridge's or that an uplink cannot carry: each is refused before any
// write.
func TestNetSegmentRefusals(t *testing.T) {
	for _, tc := range []struct {
		name   string
		cfg    func(c *config.Config)
		host   func(f *fakeNet)
		mod    func(r *pb.TapEnsure)
		status pb.Status
		reason string
	}{
		{name: "VLAN not allowed", mod: func(r *pb.TapEnsure) { r.AccessVlan = 130 }, status: pb.Status_OUT_OF_RANGE, reason: role.ReasonVLAN},
		{name: "no allow-list", cfg: func(c *config.Config) { c.Network.AccessVLANs = nil }, status: pb.Status_OUT_OF_RANGE, reason: role.ReasonVLAN},
		{name: "VLAN 4095", mod: func(r *pb.TapEnsure) { r.AccessVlan = 4095 }, status: pb.Status_BAD_REQUEST, reason: role.ReasonInvalid},
		{name: "VLAN on a bridge without filtering", host: func(f *fakeNet) { f.ls[netTestBridge].Bridge = bridgeInfo{} },
			status: pb.Status_UNSUPPORTED_HOST, reason: role.ReasonVLAN},
		{name: "VLAN on an 802.1ad bridge", host: func(f *fakeNet) { f.ls[netTestBridge].Bridge.VLANProtocol = unix.ETH_P_8021AD },
			status: pb.Status_UNSUPPORTED_HOST, reason: role.ReasonVLAN},
		{name: "no VLAN on a filtering bridge", mod: func(r *pb.TapEnsure) { r.AccessVlan = 0 }, status: pb.Status_UNSUPPORTED_HOST, reason: role.ReasonVLAN},
		{name: "MTU not the bridge's", mod: func(r *pb.TapEnsure) { r.Mtu = 9000 }, status: pb.Status_UNSUPPORTED_HOST, reason: role.ReasonMTU},
		{name: "uplink MTU smaller", host: func(f *fakeNet) { f.ls["eth0"].MTU = 1400 }, status: pb.Status_UNSUPPORTED_HOST, reason: role.ReasonMTU},
		{name: "MTU too small", mod: func(r *pb.TapEnsure) { r.Mtu = 60 }, status: pb.Status_BAD_REQUEST, reason: role.ReasonInvalid},
		{name: "MTU too large", mod: func(r *pb.TapEnsure) { r.Mtu = 70000 }, status: pb.Status_BAD_REQUEST, reason: role.ReasonInvalid},
	} {
		c, f := vlanCfg(t), filteringNet()
		if tc.cfg != nil {
			tc.cfg(c)
		}
		if tc.host != nil {
			tc.host(f)
		}
		r := vlanReq(c)
		if tc.mod != nil {
			tc.mod(r)
		}
		o := (&netBackend{cfg: c, ops: f, log: logr.Discard()}).ensure(r)
		if o.status != tc.status || o.reason != tc.reason {
			t.Errorf("%s: %v/%s (%v), want %v/%s", tc.name, o.status, o.reason, o.err, tc.status, tc.reason)
		}
		if len(f.writes) != 0 {
			t.Errorf("%s: wrote %v", tc.name, f.writes)
		}
	}
}

// TestNetUntaggedUnchanged: without a VLAN or an MTU, a bridge that does not
// filter VLANs gets the TAP as before (no VLAN write, the bridge's MTU, no
// port MTU check).
func TestNetUntaggedUnchanged(t *testing.T) {
	c, f := netCfg(t), newFakeNet()
	f.ls["eth0"].MTU = 1400
	r := ensureReq(c, testAttachment(1))
	o := (&netBackend{cfg: c, ops: f, log: logr.Discard()}).ensure(r)
	if o.status != pb.Status_OK || o.info.GetMtu() != 1450 {
		t.Fatalf("ensure: %v %v %+v", o.status, o.err, o.info)
	}
	for _, w := range f.writes {
		if strings.Contains(w, "vlan") {
			t.Fatalf("an untagged ensure wrote %v", f.writes)
		}
	}
}

// TestNetSegmentFailClosed: when the TAP's VLANs cannot be made exactly its
// access VLAN, the ensure fails and a TAP that was up is set down; one that
// was down stays down.
func TestNetSegmentFailClosed(t *testing.T) {
	c, f := vlanCfg(t), filteringNet()
	b := &netBackend{cfg: c, ops: f, log: logr.Discard()}
	r := vlanReq(c)
	if o := b.ensure(r); o.status != pb.Status_OK {
		t.Fatal(o.err)
	}
	l := f.ls[r.Name]
	l.Up = true
	f.vlans[l.Index] = append(f.vlans[l.Index], bridgeVLAN{VID: 130})
	f.fail["delvlan"] = unix.EPERM
	o := b.ensure(r)
	if o.status != pb.Status_INTERNAL || f.ls[r.Name].Up {
		t.Fatalf("a failed VLAN repair: %v, up=%v", o.status, f.ls[r.Name].Up)
	}
	// A new TAP whose VLAN cannot be added is left down.
	f2 := filteringNet()
	f2.fail["addvlan"] = unix.EOPNOTSUPP
	if o := (&netBackend{cfg: c, ops: f2, log: logr.Discard()}).ensure(r); o.status != pb.Status_INTERNAL || f2.ls[r.Name].Up {
		t.Fatalf("a failed VLAN add: %v", o.status)
	}
	// VLANs that cannot be read are a failure too.
	f3 := filteringNet()
	f3.fail["portvlans"] = errors.New("dump failed")
	if o := (&netBackend{cfg: c, ops: f3, log: logr.Discard()}).ensure(r); o.status != pb.Status_INTERNAL {
		t.Fatalf("unreadable VLANs: %v", o.status)
	}
}

// TestRtnlBridgeCodec: a bridge's IFLA_INFO_DATA gives its VLAN filtering
// and protocol; a bridge family message gives the port's VLANs; a compressed
// VLAN range (never asked for) is refused.
func TestRtnlBridgeCodec(t *testing.T) {
	proto := make([]byte, 2)
	binary.BigEndian.PutUint16(proto, unix.ETH_P_8021Q)
	data := append(attr(unix.IFLA_BR_VLAN_FILTERING, []byte{1}), attr(unix.IFLA_BR_VLAN_PROTOCOL, proto)...)
	data = append(data, attr(unix.IFLA_BR_VLAN_DEFAULT_PVID, []byte{1, 0})...)
	body := append(ifinfo(2, 0, 0), attr(unix.IFLA_IFNAME, []byte("vrtgbr0\x00"))...)
	body = append(body, attr(unix.IFLA_LINKINFO, append(attr(unix.IFLA_INFO_KIND, []byte("bridge\x00")), attr(unix.IFLA_INFO_DATA, data)...))...)
	l, err := parseLink(body)
	if err != nil || l.Kind != iflaInfoKindBridge || !l.Bridge.VLANFiltering || l.Bridge.VLANProtocol != unix.ETH_P_8021Q ||
		l.Bridge.DefaultPVID != 1 {
		t.Fatalf("bridge: %+v %v", l, err)
	}
	entry := func(flags, vid uint16) []byte {
		b := make([]byte, 4)
		binary.NativeEndian.PutUint16(b[0:2], flags)
		binary.NativeEndian.PutUint16(b[2:4], vid)
		return attr(iflaBridgeVLANInfo, b)
	}
	spec := append(entry(bridgeVLANInfoPVID|bridgeVLANInfoUntagged, 120), entry(0, 130)...)
	port := append(ifinfoFamily(unix.AF_BRIDGE, 11, 0, 0), attr(unix.IFLA_AF_SPEC, spec)...)
	l, err = parseLink(port)
	want := []bridgeVLAN{{VID: 120, PVID: true, Untagged: true}, {VID: 130}}
	if err != nil || l.Index != 11 || !sameVLANs(l.VLANs, want) {
		t.Fatalf("port: %+v %v", l, err)
	}
	ranged := append(ifinfoFamily(unix.AF_BRIDGE, 11, 0, 0), attr(unix.IFLA_AF_SPEC, entry(1<<3, 100))...)
	if _, err := parseLink(ranged); err == nil {
		t.Error("a compressed VLAN range parsed")
	}
	if sameVLANs(want, want[:1]) || !sameVLANs([]bridgeVLAN{want[1], want[0]}, want) {
		t.Error("sameVLANs")
	}
}

// upReq asks to set r's TAP up.
func upReq(r *pb.TapEnsure) *pb.TapSetState {
	return &pb.TapSetState{Name: r.Name, Stamp: r.Stamp, Up: true}
}

// TestNetUpRechecksVLAN: TAP_SET_STATE up reads the TAP's bridge VLANs again
// and refuses (leaving the TAP down) one that is not exactly an allowed
// access VLAN on a filtering bridge: a TAP enslaved by an ensure that
// stopped before it was made an access port (default PVID 1), one that
// kept VLAN 1 beside its VLAN, one whose VLAN was removed from the
// configuration, a bridge whose filtering was switched off or uses 802.1ad,
// and VLANs that cannot be read. A down request is never refused.
func TestNetUpRechecksVLAN(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mod    func(c *config.Config, f *fakeNet, idx int32)
		status pb.Status
	}{
		{name: "an access port", status: pb.Status_OK},
		{name: "default PVID only", mod: func(_ *config.Config, f *fakeNet, i int32) {
			f.vlans[i] = []bridgeVLAN{{VID: 1, PVID: true, Untagged: true}}
		}, status: pb.Status_UNSUPPORTED_HOST},
		{name: "VLAN 1 kept", mod: func(_ *config.Config, f *fakeNet, i int32) {
			f.vlans[i] = append(f.vlans[i], bridgeVLAN{VID: 1})
		}, status: pb.Status_UNSUPPORTED_HOST},
		{name: "tagged egress", mod: func(_ *config.Config, f *fakeNet, i int32) {
			f.vlans[i] = []bridgeVLAN{{VID: netTestVLAN, PVID: true}}
		}, status: pb.Status_UNSUPPORTED_HOST},
		{name: "VLAN revoked", mod: func(c *config.Config, _ *fakeNet, _ int32) {
			c.Network.AccessVLANs = map[string][]uint16{netTestBridge: {130}}
		}, status: pb.Status_UNSUPPORTED_HOST},
		{name: "filtering off", mod: func(_ *config.Config, f *fakeNet, _ int32) {
			f.ls[netTestBridge].Bridge.VLANFiltering = false
		}, status: pb.Status_UNSUPPORTED_HOST},
		{name: "802.1ad", mod: func(_ *config.Config, f *fakeNet, _ int32) {
			f.ls[netTestBridge].Bridge.VLANProtocol = unix.ETH_P_8021AD
		}, status: pb.Status_UNSUPPORTED_HOST},
		{name: "VLANs unreadable", mod: func(_ *config.Config, f *fakeNet, _ int32) {
			f.fail["portvlans"] = errors.New("dump failed")
		}, status: pb.Status_INTERNAL},
	} {
		c, f := vlanCfg(t), filteringNet()
		b := &netBackend{cfg: c, ops: f, log: logr.Discard()}
		r := vlanReq(c)
		if o := b.ensure(r); o.status != pb.Status_OK {
			t.Fatal(o.err)
		}
		l := f.ls[r.Name]
		if tc.mod != nil {
			tc.mod(c, f, l.Index)
		}
		o := b.setState(upReq(r))
		if o.status != tc.status || (tc.status != pb.Status_OK && l.Up) {
			t.Errorf("%s: %v (%v), up=%v", tc.name, o.status, o.err, l.Up)
		}
		down := upReq(r)
		down.Up = false
		if o := b.setState(down); tc.status != pb.Status_INTERNAL && o.status != pb.Status_OK {
			t.Errorf("%s: down refused: %v", tc.name, o.status)
		}
	}
}

// TestNetUpUntaggedBridge: on a bridge that does not filter VLANs, a TAP
// that carries only the bridge's default PVID is set up; one that was made
// an access port (the filtering was switched off since), or whose bridge has
// access VLANs configured, is refused.
func TestNetUpUntaggedBridge(t *testing.T) {
	c, f := netCfg(t), newFakeNet()
	b := &netBackend{cfg: c, ops: f, log: logr.Discard()}
	r := ensureReq(c, testAttachment(1))
	if o := b.ensure(r); o.status != pb.Status_OK {
		t.Fatal(o.err)
	}
	if o := b.setState(upReq(r)); o.status != pb.Status_OK {
		t.Fatalf("an untagged TAP: %v %v", o.status, o.err)
	}
	f.ls[r.Name].Up = false
	f.vlans[f.ls[r.Name].Index] = []bridgeVLAN{{VID: netTestVLAN, PVID: true, Untagged: true}}
	if o := b.setState(upReq(r)); o.status != pb.Status_UNSUPPORTED_HOST || f.ls[r.Name].Up {
		t.Fatalf("an access port on a non-filtering bridge: %v", o.status)
	}
	f.vlans[f.ls[r.Name].Index] = []bridgeVLAN{{VID: 1, PVID: true, Untagged: true}}
	c.Network.AccessVLANs = map[string][]uint16{netTestBridge: {netTestVLAN}}
	if o := b.setState(upReq(r)); o.status != pb.Status_UNSUPPORTED_HOST || f.ls[r.Name].Up {
		t.Fatalf("a bridge with access VLANs that does not filter: %v", o.status)
	}
}

// TestNetEnsureNeverReenslaves: an existing TAP on another bridge is refused
// and left where it is; an up TAP on no bridge is set down before it is
// enslaved.
func TestNetEnsureNeverReenslaves(t *testing.T) {
	c, f := netCfg(t), newFakeNet()
	c.Network.Bridges = append(c.Network.Bridges, "br-b")
	f.ls["br-b"] = &link{Index: 4, Name: "br-b", Kind: iflaInfoKindBridge, MTU: 1450, Up: true, Bridge: bridgeInfo{DefaultPVID: 1}}
	b := &netBackend{cfg: c, ops: f, log: logr.Discard()}
	r := ensureReq(c, testAttachment(1))
	if o := b.ensure(r); o.status != pb.Status_OK {
		t.Fatal(o.err)
	}
	l := f.ls[r.Name]
	l.Up = true
	other := ensureReq(c, testAttachment(1))
	other.Bridge = "br-b"
	f.writes = nil
	if o := b.ensure(other); o.status != pb.Status_TARGET_MISMATCH || o.reason != role.ReasonBridge || l.Master != 2 || !l.Up || len(f.writes) != 0 {
		t.Fatalf("another bridge: %v/%s master=%d up=%v writes=%v", o.status, o.reason, l.Master, l.Up, f.writes)
	}
	l.Master = 0
	f.writes = nil
	if o := b.ensure(r); o.status != pb.Status_OK || l.Up || len(f.writes) < 1 || f.writes[0] != "up "+r.Name {
		t.Fatalf("an up TAP on no bridge: %v up=%v writes=%v", o.status, l.Up, f.writes)
	}
}

// TestNetListFailsOnUnreadableVLANs: TAP_LIST fails rather than answer TAPs
// without their VLANs.
func TestNetListFailsOnUnreadableVLANs(t *testing.T) {
	c, f := vlanCfg(t), filteringNet()
	b := &netBackend{cfg: c, ops: f, log: logr.Discard()}
	if o := b.ensure(vlanReq(c)); o.status != pb.Status_OK {
		t.Fatal(o.err)
	}
	f.fail["portvlans"] = errors.New("dump failed")
	if o := b.list(); o.status != pb.Status_INTERNAL || o.list != nil {
		t.Fatalf("list: %v %+v", o.status, o.list)
	}
}

// TestPortVLANMsg: adding a port VLAN is an RTM_SETLINK and removing one an
// RTM_DELLINK, both of the bridge family (an AF_UNSPEC RTM_DELLINK would
// delete the TAP itself) and naming the port, with one
// IFLA_BRIDGE_VLAN_INFO of the flags and the VLAN ID in IFLA_AF_SPEC.
func TestPortVLANMsg(t *testing.T) {
	for _, tc := range []struct {
		add   bool
		v     bridgeVLAN
		typ   uint16
		flags uint16
	}{
		{true, bridgeVLAN{VID: 120, PVID: true, Untagged: true}, unix.RTM_SETLINK, bridgeVLANInfoPVID | bridgeVLANInfoUntagged},
		{true, bridgeVLAN{VID: 7}, unix.RTM_SETLINK, 0},
		{false, bridgeVLAN{VID: 1}, unix.RTM_DELLINK, 0},
	} {
		typ, body := portVLANMsg(11, tc.add, tc.v)
		if typ != tc.typ {
			t.Errorf("%+v: type %d, want %d", tc.v, typ, tc.typ)
		}
		if len(body) < unix.SizeofIfInfomsg || body[0] != unix.AF_BRIDGE || int32(binary.NativeEndian.Uint32(body[4:8])) != 11 {
			t.Fatalf("%+v: ifinfomsg %x", tc.v, body)
		}
		as, err := parseAttrs(body[unix.SizeofIfInfomsg:])
		if err != nil || len(as) != 1 {
			t.Fatalf("%+v: attributes %v %v", tc.v, as, err)
		}
		spec, err := parseAttrs(as[unix.IFLA_AF_SPEC])
		info := spec[iflaBridgeVLANInfo]
		if err != nil || len(spec) != 1 || len(info) != 4 {
			t.Fatalf("%+v: IFLA_AF_SPEC %v %v", tc.v, spec, err)
		}
		if f, vid := binary.NativeEndian.Uint16(info[0:2]), binary.NativeEndian.Uint16(info[2:4]); f != tc.flags || vid != tc.v.VID {
			t.Errorf("%+v: flags %#x vid %d", tc.v, f, vid)
		}
	}
}

// TestNetUpRefusesNonBridgeMaster: a TAP whose master is not a Linux bridge
// (a bond, a VRF, an Open vSwitch port) is never set up.
func TestNetUpRefusesNonBridgeMaster(t *testing.T) {
	for _, kind := range []string{"bond", "vrf", "openvswitch"} {
		c, f := netCfg(t), newFakeNet()
		b := &netBackend{cfg: c, ops: f, log: logr.Discard()}
		r := ensureReq(c, testAttachment(1))
		if o := b.ensure(r); o.status != pb.Status_OK {
			t.Fatal(o.err)
		}
		f.ls[kind] = &link{Index: 40, Name: kind, Kind: kind, MTU: 1450, Up: true}
		f.ls[r.Name].Master = 40
		if o := b.setState(upReq(r)); o.status != pb.Status_UNSUPPORTED_HOST || o.reason != role.ReasonBridge || f.ls[r.Name].Up {
			t.Errorf("%s master: %v/%s up=%v", kind, o.status, o.reason, f.ls[r.Name].Up)
		}
	}
}

// TestNetSegmentLostSetsTapDown: when the bridge of an up access TAP stops
// filtering VLANs (filtering off, or another VLAN protocol), or its VLAN is
// removed from the configuration's allow-list, the TAP's VLANs are no longer
// answered (the bridge does not filter) and the re-assertion (TAP_ENSURE) is
// refused and sets the TAP down; a TAP of another stamp is never touched.
func TestNetSegmentLostSetsTapDown(t *testing.T) {
	for name, lose := range map[string]func(c *config.Config, f *fakeNet){
		"filtering off":   func(_ *config.Config, f *fakeNet) { f.ls[netTestBridge].Bridge.VLANFiltering = false },
		"802.1ad":         func(_ *config.Config, f *fakeNet) { f.ls[netTestBridge].Bridge.VLANProtocol = unix.ETH_P_8021AD },
		"VLAN disallowed": func(c *config.Config, _ *fakeNet) { c.Network.AccessVLANs[netTestBridge] = []uint16{130} },
	} {
		t.Run(name, func(t *testing.T) {
			c, f := vlanCfg(t), filteringNet()
			b := &netBackend{cfg: c, ops: f, log: logr.Discard()}
			r := vlanReq(c)
			if o := b.ensure(r); o.status != pb.Status_OK {
				t.Fatal(o.err)
			}
			f.ls[r.Name].Up = true
			lose(c, f)
			if name != "VLAN disallowed" {
				if o := b.list(); len(o.list.GetTaps()) != 1 || len(o.list.GetTaps()[0].GetVlans()) != 0 {
					t.Fatalf("list on a bridge that does not filter: %+v", o.list)
				}
			}
			o := b.ensure(r)
			if o.status == pb.Status_OK || o.reason != role.ReasonVLAN || f.ls[r.Name].Up {
				t.Fatalf("re-assert: %v/%s up=%v", o.status, o.reason, f.ls[r.Name].Up)
			}
			// Another stamp's TAP of that name is never set down.
			f.ls[r.Name].Up = true
			other := proto.CloneOf(r)
			other.Stamp = ensureReq(c, testAttachment(2)).Stamp
			if b.ensure(other); !f.ls[r.Name].Up {
				t.Fatal("a TAP of another stamp was set down")
			}
		})
	}
}

// TestNetUntaggedRefusedOnVLANBridge: an untagged request on a bridge that
// has access VLANs configured is refused at TAP_ENSURE even while the bridge
// does not filter VLANs, before any write.
func TestNetUntaggedRefusedOnVLANBridge(t *testing.T) {
	c, f := vlanCfg(t), newFakeNet()
	r := ensureReq(c, testAttachment(1))
	o := (&netBackend{cfg: c, ops: f, log: logr.Discard()}).ensure(r)
	if o.status != pb.Status_UNSUPPORTED_HOST || o.reason != role.ReasonVLAN || len(f.writes) != 0 {
		t.Fatalf("%v/%s %v writes %v", o.status, o.reason, o.err, f.writes)
	}
}
