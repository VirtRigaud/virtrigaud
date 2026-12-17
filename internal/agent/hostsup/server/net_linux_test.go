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
	"bytes"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/config"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/hostsuppb"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/wire"
	"github.com/projectbeskar/virtrigaud/internal/agent/netlife"
)

const (
	netTestBridge = "vrtgbr0"
	netTestVM     = "0f1e2d3c-4b5a-6978-8796-a5b4c3d2e1f0"
)

// fakeNet is an in-memory host of links.
type fakeNet struct {
	mu     sync.Mutex
	ls     map[string]*link
	next   int32
	writes []string
	fail   map[string]error
	// vlans are the bridge ports' VLANs; a port that joins a bridge gets
	// the bridge's default PVID (1), as the kernel gives it.
	vlans map[int32][]bridgeVLAN
	// alt maps an alternative name to the name of the link it resolves to,
	// as the kernel resolves one in a link read by name.
	alt map[string]string
}

func newFakeNet() *fakeNet {
	f := &fakeNet{ls: map[string]*link{}, next: 10, fail: map[string]error{}, vlans: map[int32][]bridgeVLAN{}}
	f.ls[netTestBridge] = &link{Index: 2, Name: netTestBridge, Kind: iflaInfoKindBridge, MTU: 1450, Up: true, Bridge: bridgeInfo{DefaultPVID: 1}}
	f.ls["eth0"] = &link{Index: 3, Name: "eth0", Kind: "", MTU: 1500, Master: 2, Up: true}
	return f
}

func (f *fakeNet) byIndex(i int32) *link {
	for _, l := range f.ls {
		if l.Index == i {
			return l
		}
	}
	return nil
}

func (f *fakeNet) link(name string, index int32) (link, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.fail["link"]; err != nil {
		return link{}, err
	}
	l := f.ls[name]
	if to, ok := f.alt[name]; ok && l == nil {
		l = f.ls[to]
	}
	if name == "" {
		l = f.byIndex(index)
	}
	if l == nil {
		return link{}, errNoLink
	}
	return *l, nil
}

func (f *fakeNet) links() ([]link, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	// A dump holds one message per link and one to end it, at most
	// rtnlMaxMessages, as the real one does.
	if len(f.ls)+1 > rtnlMaxMessages {
		return nil, errRtnlTooMany
	}
	var out []link
	for _, l := range f.ls {
		out = append(out, *l)
	}
	return out, nil
}

func (f *fakeNet) createTap(name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.writes = append(f.writes, "create "+name)
	if _, ok := f.ls[name]; ok {
		return unix.EBUSY
	}
	f.next++
	f.ls[name] = &link{Index: f.next, Name: name, Kind: iflaInfoKindTun, MTU: 1500, MAC: []byte{0x52, 0, 0, 0, 0, 1},
		Tun: tunInfo{HasOwner: true, Owner: netlife.TapOwnerUID, Type: tunTypeTap, VnetHdr: true, Persist: true}}
	return nil
}

func (f *fakeNet) set(index int32, alias string, mac []byte, mtu uint32, master int32) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	l := f.byIndex(index)
	f.writes = append(f.writes, "set "+l.Name)
	if err := f.fail["set"]; err != nil {
		return err
	}
	if alias != "" {
		l.Alias = alias
	}
	if l.Master != master {
		f.vlans[index] = []bridgeVLAN{{VID: 1, PVID: true, Untagged: true}}
	}
	l.MAC, l.MTU, l.Master = append([]byte(nil), mac...), mtu, master
	return nil
}

func (f *fakeNet) setAlias(index int32, alias string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	l := f.byIndex(index)
	f.writes = append(f.writes, "alias "+l.Name)
	if err := f.fail["alias"]; err != nil {
		return err
	}
	l.Alias = alias
	return nil
}

func (f *fakeNet) portVLANs() (map[int32][]bridgeVLAN, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.fail["portvlans"]; err != nil {
		return nil, err
	}
	out := map[int32][]bridgeVLAN{}
	for i, vs := range f.vlans {
		out[i] = append([]bridgeVLAN(nil), vs...)
	}
	return out, nil
}

func (f *fakeNet) addPortVLAN(index int32, v bridgeVLAN) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.writes = append(f.writes, fmt.Sprintf("addvlan %d", v.VID))
	if err := f.fail["addvlan"]; err != nil {
		return err
	}
	var out []bridgeVLAN
	for _, have := range f.vlans[index] {
		if have.VID == v.VID {
			continue
		}
		if v.PVID {
			have.PVID = false
		}
		out = append(out, have)
	}
	f.vlans[index] = append(out, v)
	return nil
}

func (f *fakeNet) delPortVLAN(index int32, vid uint16) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.writes = append(f.writes, fmt.Sprintf("delvlan %d", vid))
	if err := f.fail["delvlan"]; err != nil {
		return err
	}
	var out []bridgeVLAN
	for _, have := range f.vlans[index] {
		if have.VID != vid {
			out = append(out, have)
		}
	}
	f.vlans[index] = out
	return nil
}

func (f *fakeNet) setUp(index int32, up bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	l := f.byIndex(index)
	f.writes = append(f.writes, "up "+l.Name)
	l.Up = up
	return nil
}

func (f *fakeNet) noIPv6(index int32) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	l := f.byIndex(index)
	f.writes = append(f.writes, "noipv6 "+l.Name)
	if err := f.fail["noipv6"]; err != nil {
		return err
	}
	l.AddrGenMode = in6AddrGenModeNone + 1
	return nil
}

func (f *fakeNet) del(index int32) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	l := f.byIndex(index)
	f.writes = append(f.writes, "del "+l.Name)
	delete(f.ls, l.Name)
	return nil
}

func (f *fakeNet) openQueue(name string) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	l := f.ls[name]
	if l == nil {
		return -1, unix.ENODEV
	}
	var p [2]int
	if err := unix.Pipe2(p[:], unix.O_CLOEXEC); err != nil {
		return -1, err
	}
	_ = unix.Close(p[1])
	l.Tun.Queues++
	return p[0], nil
}

func netCfg(t *testing.T) *config.Config {
	c := testConfig(t, nil)
	c.Network = &config.Network{Bridges: []string{netTestBridge}}
	return c
}

func testAttachment(binding byte) netlife.Attachment {
	id := netlife.AttachmentID{VMUID: netTestVM, NIC: netlife.FirstNIC}
	return netlife.Attachment{ID: id, BindingID: bytes.Repeat([]byte{binding}, 16), OpID: bytes.Repeat([]byte{0xa0}, 16),
		MAC: netlife.DeriveMAC(id), Physnet: "dev", OwnerUID: 1000001}
}

func ensureReq(c *config.Config, a netlife.Attachment) *pb.TapEnsure {
	name, _ := a.TapName()
	return &pb.TapEnsure{Name: name, Stamp: a.Stamp().String(), OwnerUid: a.OwnerUID, Bridge: netTestBridge, GuestMac: a.MAC}
}

func TestNetEnsureCreatesStampedDownTap(t *testing.T) {
	c, f := netCfg(t), newFakeNet()
	b := &netBackend{cfg: c, ops: f}
	a := testAttachment(1)
	r := ensureReq(c, a)
	o := b.ensure(r)
	if o.status != pb.Status_OK {
		t.Fatalf("ensure: %v %s %v", o.status, o.reason, o.err)
	}
	ti := o.info
	if ti.GetStamp() != r.Stamp || ti.GetOwnerUid() != netlife.TapOwnerUID || ti.GetMaster() != netTestBridge || ti.GetUp() ||
		ti.GetMtu() != 1450 || !bytes.Equal(ti.GetMac(), netlife.HostMAC(a.MAC)) {
		t.Fatalf("info %+v", ti)
	}
	// Idempotent: a second ensure re-asserts and creates nothing.
	f.writes = nil
	if o := b.ensure(r); o.status != pb.Status_OK {
		t.Fatal(o.err)
	}
	for _, w := range f.writes {
		if w == "create "+r.Name {
			t.Fatal("a second ensure created again")
		}
	}
	// A later operation of the same placement owns it too.
	later := a
	later.OpID = bytes.Repeat([]byte{0xb0}, 16)
	if o := b.ensure(ensureReq(c, later)); o.status != pb.Status_OK || o.info.GetStamp() != r.Stamp {
		t.Fatalf("later op: %v %+v", o.status, o.info)
	}
}

func TestNetRefusals(t *testing.T) {
	c := netCfg(t)
	a := testAttachment(1)
	for _, tc := range []struct {
		name   string
		mod    func(r *pb.TapEnsure)
		status pb.Status
		reason string
	}{
		{"name not derived", func(r *pb.TapEnsure) { r.Name = "vraaaaaaaaaaaaa" }, pb.Status_BAD_REQUEST, role.ReasonInvalid},
		{"foreign interface", func(r *pb.TapEnsure) { r.Name = "eth0" }, pb.Status_BAD_REQUEST, role.ReasonInvalid},
		{"bad stamp", func(r *pb.TapEnsure) { r.Stamp = "eth0" }, pb.Status_BAD_REQUEST, role.ReasonInvalid},
		{"owner outside the range", func(r *pb.TapEnsure) { r.OwnerUid = 1000 }, pb.Status_OUT_OF_RANGE, role.ReasonRange},
		{"owner root", func(r *pb.TapEnsure) { r.OwnerUid = 0 }, pb.Status_OUT_OF_RANGE, role.ReasonRange},
		{"stamp of another uid", func(r *pb.TapEnsure) { r.OwnerUid = 1000002 }, pb.Status_BAD_REQUEST, role.ReasonInvalid},
		{"bridge not configured", func(r *pb.TapEnsure) { r.Bridge = "eth0" }, pb.Status_UNSUPPORTED_HOST, role.ReasonBridge},
		{"global MAC", func(r *pb.TapEnsure) { r.GuestMac = []byte{0, 1, 2, 3, 4, 5} }, pb.Status_BAD_REQUEST, role.ReasonInvalid},
	} {
		f := newFakeNet()
		b := &netBackend{cfg: c, ops: f}
		r := ensureReq(c, a)
		tc.mod(r)
		o := b.ensure(r)
		if o.status != tc.status || o.reason != tc.reason {
			t.Errorf("%s: %v/%s (%v), want %v/%s", tc.name, o.status, o.reason, o.err, tc.status, tc.reason)
		}
		if len(f.writes) != 0 {
			t.Errorf("%s: wrote %v", tc.name, f.writes)
		}
	}
	// A bridge the host has but the configuration does not name.
	f0 := newFakeNet()
	f0.ls["br-other"] = &link{Index: 4, Name: "br-other", Kind: iflaInfoKindBridge, MTU: 1500}
	r0 := ensureReq(c, a)
	r0.Bridge = "br-other"
	if o := (&netBackend{cfg: c, ops: f0}).ensure(r0); o.status != pb.Status_UNSUPPORTED_HOST || len(f0.writes) != 0 {
		t.Errorf("an unconfigured bridge: %v %v", o.status, f0.writes)
	}
	// A configured bridge that is missing on the host, or is no bridge.
	f := newFakeNet()
	delete(f.ls, netTestBridge)
	f.ls[netTestBridge] = &link{Index: 2, Name: netTestBridge, Kind: "dummy"}
	if o := (&netBackend{cfg: c, ops: f}).ensure(ensureReq(c, a)); o.status != pb.Status_UNSUPPORTED_HOST || len(f.writes) != 0 {
		t.Errorf("not a bridge: %v %v", o.status, f.writes)
	}
}

func TestNetForeignTapNeverModified(t *testing.T) {
	c, f := netCfg(t), newFakeNet()
	b := &netBackend{cfg: c, ops: f}
	mine := testAttachment(1)
	if o := b.ensure(ensureReq(c, mine)); o.status != pb.Status_OK {
		t.Fatal(o.err)
	}
	other := testAttachment(2) // the same VM and NIC, another binding
	name, _ := other.TapName()
	f.writes = nil
	for verb, o := range map[string]netOutcome{
		"ensure": b.ensure(ensureReq(c, other)),
		"open":   b.open(&pb.TapOpen{Name: name, Stamp: other.Stamp().String()}),
		"set":    b.setState(&pb.TapSetState{Name: name, Stamp: other.Stamp().String(), Up: true}),
		"delete": b.remove(&pb.TapDelete{Name: name, Stamp: other.Stamp().String()}),
	} {
		if o.status != pb.Status_TARGET_MISMATCH || o.reason != role.ReasonStamp {
			t.Errorf("%s: %v/%s", verb, o.status, o.reason)
		}
		if o.fd >= 0 {
			t.Errorf("%s: a descriptor of a foreign TAP", verb)
		}
	}
	if len(f.writes) != 0 {
		t.Fatalf("wrote %v", f.writes)
	}
	// A TAP stamped for the same placement but another VM uid is refused.
	otherUID := mine
	otherUID.OwnerUID = 1000002
	if o := b.ensure(ensureReq(c, otherUID)); o.status != pb.Status_TARGET_MISMATCH {
		t.Errorf("ensure of a TAP stamped for another uid: %v", o.status)
	}
	// An unstamped TAP of the name is refused to every verb but an ensure
	// (the helper stopped between create and stamp), and only while it has
	// the shape the helper gives every TAP.
	l := f.ls[name]
	l.Alias = ""
	if o := b.setState(&pb.TapSetState{Name: name, Stamp: mine.Stamp().String(), Up: true}); o.status != pb.Status_TARGET_MISMATCH {
		t.Errorf("set unstamped: %v", o.status)
	}
	l.Tun.Owner = c.VMUIDs.Base + 1 // the VM's own uid as the tun owner
	if o := b.ensure(ensureReq(c, mine)); o.status != pb.Status_TARGET_MISMATCH {
		t.Errorf("ensure unstamped of another tun owner: %v", o.status)
	}
	l.Tun.Owner = netlife.TapOwnerUID
	if o := b.ensure(ensureReq(c, mine)); o.status != pb.Status_OK || o.info.GetStamp() != mine.Stamp().String() {
		t.Errorf("ensure unstamped of the agent's shape: %v %+v", o.status, o.info)
	}
	// A link of the name that is not a TAP (a tun device, a dummy).
	l.Tun.Type = unix.IFF_TUN
	if o := b.ensure(ensureReq(c, mine)); o.status != pb.Status_TARGET_MISMATCH {
		t.Errorf("a tun device: %v", o.status)
	}
	l.Tun.Type, l.Tun.MultiQueue = tunTypeTap, true
	if o := b.ensure(ensureReq(c, mine)); o.status != pb.Status_TARGET_MISMATCH {
		t.Errorf("a multi-queue TAP: %v", o.status)
	}
}

func TestNetOpenSetDeleteList(t *testing.T) {
	c, f := netCfg(t), newFakeNet()
	b := &netBackend{cfg: c, ops: f}
	a := testAttachment(1)
	name, _ := a.TapName()
	st := a.Stamp().String()
	if o := b.open(&pb.TapOpen{Name: name, Stamp: st}); o.status != pb.Status_LEAF_UNKNOWN || o.reason != role.ReasonTapMissing {
		t.Fatalf("open missing: %v", o.status)
	}
	if o := b.setState(&pb.TapSetState{Name: name, Stamp: st, Up: true}); o.status != pb.Status_LEAF_UNKNOWN {
		t.Fatalf("set missing: %v", o.status)
	}
	if o := b.remove(&pb.TapDelete{Name: name, Stamp: st}); o.status != pb.Status_OK {
		t.Fatalf("delete missing: %v", o.status)
	}
	if o := b.ensure(ensureReq(c, a)); o.status != pb.Status_OK {
		t.Fatal(o.err)
	}
	o := b.open(&pb.TapOpen{Name: name, Stamp: st})
	if o.status != pb.Status_OK || o.fd < 0 {
		t.Fatalf("open: %v", o.status)
	}
	_ = unix.Close(o.fd)
	if o := b.open(&pb.TapOpen{Name: name, Stamp: st}); o.status != pb.Status_LEAF_BUSY || o.reason != role.ReasonTapBusy {
		t.Fatalf("a second open: %v", o.status)
	}
	if o := b.setState(&pb.TapSetState{Name: name, Stamp: st, Up: true}); o.status != pb.Status_OK || !o.info.GetUp() {
		t.Fatalf("up: %v %+v", o.status, o.info)
	}
	// An orphan of the agent's shape and a foreign interface: only the
	// former is listed.
	f.ls["vrzzzzzzzzzzzzz"] = &link{Index: 99, Name: "vrzzzzzzzzzzzzz", Kind: iflaInfoKindTun, Tun: tunInfo{Type: tunTypeTap}}
	lo := b.list()
	if lo.status != pb.Status_OK || len(lo.list.GetTaps()) != 2 {
		t.Fatalf("list: %+v", lo.list)
	}
	for _, ti := range lo.list.GetTaps() {
		if ti.GetName() == name && (ti.GetMaster() != netTestBridge || !ti.GetUp()) {
			t.Errorf("listed %+v", ti)
		}
	}
	if o := b.remove(&pb.TapDelete{Name: name, Stamp: st}); o.status != pb.Status_OK || f.ls[name] != nil {
		t.Fatalf("delete: %v", o.status)
	}
	if _, ok := f.ls["eth0"]; !ok || f.ls[netTestBridge] == nil {
		t.Fatal("a foreign link was deleted")
	}
}

// TestNetServerVerbs: through the server, the net role answers NOT_YET
// without a network section, and TAP_OPEN's queue travels with the answer.
func TestNetServerVerbs(t *testing.T) {
	h := start(t, role.Net, func(o *Options) { o.netOps = newFakeNet() })
	expect(t, "unconfigured", h.call(t, role.VerbTapList, nil), pb.Status_NOT_YET, role.ReasonNetwork)

	f := newFakeNet()
	c := netCfg(t)
	h = start(t, role.Net, func(o *Options) { o.Config, o.netOps = c, f })
	a := testAttachment(1)
	er := ensureReq(c, a)
	resp, fds := h.netCall(t, &pb.Request{Verb: &pb.Request_TapEnsure{TapEnsure: er}})
	if resp.GetStatus() != pb.Status_OK || resp.GetTap().GetStamp() != er.Stamp || len(fds) != 0 {
		t.Fatalf("ensure: %v %+v", resp.GetStatus(), resp.GetTap())
	}
	resp, fds = h.netCall(t, &pb.Request{Verb: &pb.Request_TapOpen{TapOpen: &pb.TapOpen{Name: er.Name, Stamp: er.Stamp}}})
	if resp.GetStatus() != pb.Status_OK || len(fds) != 1 {
		t.Fatalf("open: %v, %d fds", resp.GetStatus(), len(fds))
	}
	wire.CloseFDs(fds)
	// A refused open carries no descriptor.
	resp, fds = h.netCall(t, &pb.Request{Verb: &pb.Request_TapOpen{TapOpen: &pb.TapOpen{Name: er.Name, Stamp: er.Stamp}}})
	if resp.GetStatus() != pb.Status_LEAF_BUSY || len(fds) != 0 {
		t.Fatalf("second open: %v, %d fds", resp.GetStatus(), len(fds))
	}
	// Descriptors sent to the net role are refused.
	var p [2]int
	if err := unix.Pipe2(p[:], unix.O_CLOEXEC); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(p[0]); _ = unix.Close(p[1]) }()
	if r, err := h.try(role.VerbTapList, []int{p[0]}); err == nil && r.GetStatus() == pb.Status_OK {
		t.Fatal("a request with a descriptor was served")
	}
}

// netCall sends req and returns the response and its descriptors.
func (h *harness) netCall(t *testing.T, req *pb.Request) (*pb.Response, []int) {
	t.Helper()
	req.RequestId = bytes.Repeat([]byte{7}, 16)
	b, err := wire.EncodeRequest(req)
	if err != nil {
		t.Fatal(err)
	}
	c, err := net.DialUnix("unixpacket", nil, &net.UnixAddr{Name: h.path, Net: "unixpacket"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	if err := wire.Send(c, b, nil); err != nil {
		t.Fatal(err)
	}
	msg, fds, err := wire.Recv(c, wire.MaxResponse, role.MaxTapResponseFDs)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := wire.DecodeResponse(msg)
	if err != nil {
		t.Fatal(err)
	}
	return resp, fds
}

// TestRtnlCodec: attributes and messages round-trip; malformed input is
// refused.
func TestRtnlCodec(t *testing.T) {
	body := append(ifinfo(7, unix.IFF_UP, unix.IFF_UP), attr(unix.IFLA_IFNAME, []byte("vrabc\x00"))...)
	body = append(body, attr(unix.IFLA_IFALIAS, []byte("vrtg1:x"))...)
	body = append(body, attr(unix.IFLA_MTU, u32(1450))...)
	body = append(body, attr(unix.IFLA_MASTER, u32(2))...)
	info := append(attr(unix.IFLA_INFO_KIND, []byte("tun\x00")), attr(unix.IFLA_INFO_DATA,
		append(append(attr(unix.IFLA_TUN_OWNER, u32(1000001)), attr(unix.IFLA_TUN_TYPE, []byte{tunTypeTap})...),
			append(attr(unix.IFLA_TUN_VNET_HDR, []byte{1}), attr(unix.IFLA_TUN_NUM_QUEUES, u32(1))...)...))...)
	body = append(body, attr(unix.IFLA_LINKINFO, info)...)
	msgs, err := parseMsgs(nlmsg(unix.RTM_NEWLINK, 0, 5, body))
	if err != nil || len(msgs) != 1 || msgs[0].seq != 5 {
		t.Fatalf("parseMsgs: %v %+v", err, msgs)
	}
	l, err := parseLink(msgs[0].body)
	if err != nil {
		t.Fatal(err)
	}
	if l.Index != 7 || !l.Up || l.Name != "vrabc" || l.Alias != "vrtg1:x" || l.MTU != 1450 || l.Master != 2 || l.Kind != "tun" ||
		!l.Tun.HasOwner || l.Tun.Owner != 1000001 || l.Tun.Type != tunTypeTap || !l.Tun.VnetHdr || l.Tun.Queues != 1 {
		t.Fatalf("link %+v", l)
	}
	if _, err := parseMsgs([]byte{0xff, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}); err == nil {
		t.Error("an over-long message length parsed")
	}
	if _, err := parseAttrs([]byte{2, 0, 1, 0}); err == nil {
		t.Error("an attribute shorter than its header parsed")
	}
	if _, err := parseLink([]byte{1, 2}); err == nil {
		t.Error("a short link message parsed")
	}
	if len(addrGenModeNone()) != 16 {
		t.Errorf("addrGenModeNone is %d bytes", len(addrGenModeNone()))
	}
}

// TestRtnlReadsLoopback: reading links needs no privilege; the real
// rtnetlink client reads the loopback device and dumps every link, and
// answers errNoLink for a name that does not exist.
func TestRtnlReadsLoopback(t *testing.T) {
	ops := realNetOps{}
	lo, err := ops.link("lo", 0)
	if errors.Is(err, unix.EPERM) || errors.Is(err, unix.EAFNOSUPPORT) {
		t.Skipf("no rtnetlink here: %v", err)
	}
	if err != nil {
		t.Fatal(err)
	}
	if lo.Name != "lo" || lo.Index <= 0 || !lo.Up {
		t.Fatalf("lo = %+v", lo)
	}
	if _, err := ops.link("vrnonexistent00", 0); !errors.Is(err, errNoLink) {
		t.Fatalf("a missing link: %v", err)
	}
	all, err := ops.links()
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, l := range all {
		found = found || l.Name == "lo"
	}
	if !found {
		t.Fatalf("lo not in the dump of %d links", len(all))
	}
}

// TestNetVerbsRecheckShape: TAP_OPEN, TAP_SET_STATE and TAP_DELETE check the
// shape TAP_ENSURE gives a TAP: a stamped TAP whose tun owner, tun group or
// flags were changed since is refused and never opened, set or deleted.
func TestNetVerbsRecheckShape(t *testing.T) {
	a := testAttachment(1)
	name, _ := a.TapName()
	st := a.Stamp().String()
	for what, mod := range map[string]func(l *link){
		"tun owner the VM uid": func(l *link) { l.Tun.Owner = 1000001 },
		"no tun owner":         func(l *link) { l.Tun.HasOwner = false },
		"a tun group":          func(l *link) { l.Tun.HasGroup = true },
		"multi-queue":          func(l *link) { l.Tun.MultiQueue = true },
		"packet information":   func(l *link) { l.Tun.PI = true },
		"no vnet header":       func(l *link) { l.Tun.VnetHdr = false },
		"not persistent":       func(l *link) { l.Tun.Persist = false },
	} {
		c, f := netCfg(t), newFakeNet()
		b := &netBackend{cfg: c, ops: f}
		if o := b.ensure(ensureReq(c, a)); o.status != pb.Status_OK {
			t.Fatal(o.err)
		}
		mod(f.ls[name])
		f.writes = nil
		for verb, o := range map[string]netOutcome{
			"ensure": b.ensure(ensureReq(c, a)),
			"open":   b.open(&pb.TapOpen{Name: name, Stamp: st}),
			"set":    b.setState(&pb.TapSetState{Name: name, Stamp: st, Up: true}),
			"delete": b.remove(&pb.TapDelete{Name: name, Stamp: st}),
		} {
			if o.status != pb.Status_TARGET_MISMATCH || o.fd >= 0 {
				t.Errorf("%s, %s: %v", what, verb, o.status)
			}
		}
		if len(f.writes) != 0 {
			t.Errorf("%s: wrote %v", what, f.writes)
		}
	}
}

// TestNetDeleteUnstamped: a TAP the helper made but did not stamp (it
// stopped in between) is deleted by TAP_DELETE of its name, by the rule
// TAP_ENSURE adopts it with; one of another shape is not.
func TestNetDeleteUnstamped(t *testing.T) {
	c, f := netCfg(t), newFakeNet()
	b := &netBackend{cfg: c, ops: f}
	a := testAttachment(1)
	name, _ := a.TapName()
	// The selector of a release names the VM, NIC and binding only.
	sel := netlife.Stamp{VMUID: a.ID.VMUID, NIC: a.ID.NIC, BindingID: a.BindingID, OpID: make([]byte, 16)}.String()
	if err := f.createTap(name); err != nil {
		t.Fatal(err)
	}
	f.ls[name].Tun.HasGroup = true
	if o := b.remove(&pb.TapDelete{Name: name, Stamp: sel}); o.status != pb.Status_TARGET_MISMATCH || f.ls[name] == nil {
		t.Fatalf("an unstamped TAP of another shape: %v", o.status)
	}
	f.ls[name].Tun.HasGroup = false
	if o := b.remove(&pb.TapDelete{Name: name, Stamp: sel}); o.status != pb.Status_OK || f.ls[name] != nil {
		t.Fatalf("an unstamped TAP of the agent's shape: %v", o.status)
	}
}

// TestNetOpenRechecksAfterAttach: a TAP replaced between the check and the
// attach (another index, another stamp) is refused and its queue closed.
func TestNetOpenRechecksAfterAttach(t *testing.T) {
	c, f := netCfg(t), newFakeNet()
	b := &netBackend{cfg: c, ops: &swapOnOpen{fakeNet: f}}
	a := testAttachment(1)
	name, _ := a.TapName()
	if o := b.ensure(ensureReq(c, a)); o.status != pb.Status_OK {
		t.Fatal(o.err)
	}
	o := b.open(&pb.TapOpen{Name: name, Stamp: a.Stamp().String()})
	if o.status != pb.Status_TARGET_MISMATCH || o.fd >= 0 {
		t.Fatalf("a TAP replaced during the attach: %v fd %d", o.status, o.fd)
	}
}

// swapOnOpen replaces the TAP with another device of the same name and
// stamp, as a racing actor would, while its queue is attached.
type swapOnOpen struct{ *fakeNet }

func (s *swapOnOpen) openQueue(name string) (int, error) {
	fd, err := s.fakeNet.openQueue(name)
	s.mu.Lock()
	l := *s.ls[name]
	l.Index += 1000
	s.ls[name] = &l
	s.mu.Unlock()
	return fd, err
}

// TestNetIPv6OffBeforeEnslave: IPv6 address generation is stopped on a TAP
// before it is enslaved (and so before it is ever up); a host that refuses
// the attribute gets the TAP anyway, and the read-back reports the mode.
func TestNetIPv6OffBeforeEnslave(t *testing.T) {
	c, f := netCfg(t), newFakeNet()
	b := &netBackend{cfg: c, ops: f, log: logr.Discard()}
	a := testAttachment(1)
	name, _ := a.TapName()
	o := b.ensure(ensureReq(c, a))
	if o.status != pb.Status_OK || o.info.GetAddrGenMode() != in6AddrGenModeNone+1 {
		t.Fatalf("ensure: %v %+v", o.status, o.info)
	}
	if want := []string{"create " + name, "noipv6 " + name, "set " + name}; strings.Join(f.writes, ",") != strings.Join(want, ",") {
		t.Fatalf("writes %v, want %v", f.writes, want)
	}
	f2 := newFakeNet()
	f2.fail["noipv6"] = unix.EAFNOSUPPORT
	if o := (&netBackend{cfg: c, ops: f2, log: logr.Discard()}).ensure(ensureReq(c, a)); o.status != pb.Status_OK || o.info.GetAddrGenMode() != 0 {
		t.Fatalf("a host without IPv6: %v %+v", o.status, o.info)
	}
	// The codec reads the mode from IFLA_AF_SPEC.
	body := append(ifinfo(3, 0, 0), attr(unix.IFLA_AF_SPEC, attr(unix.AF_INET6, attr(unix.IFLA_INET6_ADDR_GEN_MODE, []byte{1})))...)
	l, err := parseLink(body)
	if err != nil || l.AddrGenMode != 2 {
		t.Fatalf("parseLink: %+v %v", l, err)
	}
}
