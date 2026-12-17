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

// A minimal rtnetlink client for the net role: read one link or every link,
// change a link's alias, address, MTU, master and up flag, and delete a link.
// Nothing else is encoded; the decoder reads only the attributes listed in
// link.

import (
	"encoding/binary"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
)

// rtnlTimeout bounds one rtnetlink exchange.
const rtnlTimeout = 2 * time.Second

// rtnlMaxMessages bounds the messages of one dump. A link dump holds every
// link of the host, not only the agent's TAPs, so the bound leaves room
// above role.MaxTapList for the others (bridges, physical ports, other
// tools' TAPs, veth pairs): 16 times the TAP maximum, 65536 messages. The
// helper holds at most this many parsed links; a dump past it is an
// errRtnlTooMany, which a TAP_LIST answers as overflow.
const rtnlMaxMessages = 16 * role.MaxTapList

// errRtnlTooMany is a dump that did not end within rtnlMaxMessages.
var errRtnlTooMany = errors.New("rtnetlink: too many messages")

// rtnlRecvBuf is the receive buffer of one read (a dump answers in
// several).
const rtnlRecvBuf = 1 << 16

// in6AddrGenModeNone is IN6_ADDR_GEN_MODE_NONE: no IPv6 link-local
// address is made for the link.
const in6AddrGenModeNone = 1

// iflaInfoKindTun is the link kind of a tun or tap device.
const iflaInfoKindTun = "tun"

// iflaInfoKindBridge is the link kind of a bridge.
const iflaInfoKindBridge = "bridge"

// tunTypeTap is IFLA_TUN_TYPE of a tap device (IFF_TAP).
const tunTypeTap = unix.IFF_TAP

// The bridge VLAN netlink constants (linux/if_bridge.h, linux/rtnetlink.h)
// x/sys/unix does not name.
const (
	// iflaBridgeVLANInfo is IFLA_BRIDGE_VLAN_INFO: a struct bridge_vlan_info
	// (u16 flags, u16 vid) in a bridge family IFLA_AF_SPEC.
	iflaBridgeVLANInfo = 2
	// bridgeVLANInfoPVID is BRIDGE_VLAN_INFO_PVID.
	bridgeVLANInfoPVID = 1 << 1
	// bridgeVLANInfoUntagged is BRIDGE_VLAN_INFO_UNTAGGED.
	bridgeVLANInfoUntagged = 1 << 2
	// bridgeVLANInfoRange are BRIDGE_VLAN_INFO_RANGE_BEGIN and _END: the
	// uncompressed dump the helper asks for never carries them.
	bridgeVLANInfoRange = 1<<3 | 1<<4
	// rtextFilterBrVLAN is RTEXT_FILTER_BRVLAN: a bridge family dump with
	// each port's VLANs, one entry per VLAN.
	rtextFilterBrVLAN = 1 << 1
)

// bridgeVLAN is one bridge VLAN of a bridge port.
type bridgeVLAN struct {
	// VID is the VLAN ID.
	VID uint16
	// PVID: untagged ingress frames are classified into VID.
	PVID bool
	// Untagged: egress frames of VID leave the port untagged.
	Untagged bool
}

// bridgeInfo is what the net role reads of a bridge's IFLA_INFO_DATA.
type bridgeInfo struct {
	// VLANFiltering reports a bridge that filters VLANs.
	VLANFiltering bool
	// VLANProtocol is its VLAN protocol (ETH_P_8021Q or ETH_P_8021AD).
	VLANProtocol uint16
	// DefaultPVID is the PVID the bridge gives every new port (0: none).
	DefaultPVID uint16
}

// link is what the net role reads of one network interface.
type link struct {
	// Index is the interface index.
	Index int32
	// Name is the interface name.
	Name string
	// Alias is the interface alias ("" for none).
	Alias string
	// Kind is IFLA_INFO_KIND ("tun", "bridge", ...).
	Kind string
	// Up reports IFF_UP.
	Up bool
	// MAC is the link-layer address.
	MAC []byte
	// MTU is the MTU.
	MTU uint32
	// Master is the master's index (0 for none).
	Master int32
	// Tun is the tun data (Kind "tun" only).
	Tun tunInfo
	// AddrGenMode is the link's IPv6 address generation mode plus one
	// (IN6_ADDR_GEN_MODE_NONE is 2); 0 when the link reports no IPv6.
	AddrGenMode uint32
	// Bridge is the bridge data (Kind "bridge" only).
	Bridge bridgeInfo
	// VLANs are the port's bridge VLANs (a bridge family message only).
	VLANs []bridgeVLAN
}

// tunInfo is IFLA_INFO_DATA of a tun or tap device.
type tunInfo struct {
	// HasOwner reports an owner; Owner is it.
	HasOwner bool
	Owner    uint32
	// HasGroup reports a tun group.
	HasGroup bool
	// Type is IFF_TUN or IFF_TAP.
	Type uint8
	// PI, VnetHdr, Persist and MultiQueue are the device's flags.
	PI, VnetHdr, Persist, MultiQueue bool
	// Queues is the number of attached queues.
	Queues uint32
}

// errNoLink is a link that does not exist.
var errNoLink = errors.New("no such link")

// rtnlSeq numbers requests.
var rtnlSeq atomic.Uint32

// align4 rounds n up to a multiple of 4.
func align4(n int) int { return (n + 3) &^ 3 }

// attr encodes one rtnetlink attribute.
func attr(typ uint16, data []byte) []byte {
	l := unix.SizeofRtAttr + len(data)
	b := make([]byte, align4(l))
	binary.NativeEndian.PutUint16(b[0:2], uint16(l)) // #nosec G115 -- attributes are small
	binary.NativeEndian.PutUint16(b[2:4], typ)
	copy(b[unix.SizeofRtAttr:], data)
	return b
}

// u32 encodes a native-endian uint32.
func u32(v uint32) []byte {
	b := make([]byte, 4)
	binary.NativeEndian.PutUint32(b, v)
	return b
}

// ifinfo encodes an ifinfomsg.
func ifinfo(index int32, flags, change uint32) []byte {
	return ifinfoFamily(unix.AF_UNSPEC, index, flags, change)
}

// ifinfoFamily encodes an ifinfomsg of an address family.
func ifinfoFamily(family uint8, index int32, flags, change uint32) []byte {
	b := make([]byte, unix.SizeofIfInfomsg)
	b[0] = family
	binary.NativeEndian.PutUint32(b[4:8], uint32(index)) // #nosec G115 -- an interface index
	binary.NativeEndian.PutUint32(b[8:12], flags)
	binary.NativeEndian.PutUint32(b[12:16], change)
	return b
}

// nlmsg encodes one netlink message.
func nlmsg(typ, flags uint16, seq uint32, body []byte) []byte {
	b := make([]byte, unix.NLMSG_HDRLEN+len(body))
	binary.NativeEndian.PutUint32(b[0:4], uint32(len(b))) // #nosec G115 -- a small message
	binary.NativeEndian.PutUint16(b[4:6], typ)
	binary.NativeEndian.PutUint16(b[6:8], flags)
	binary.NativeEndian.PutUint32(b[8:12], seq)
	copy(b[unix.NLMSG_HDRLEN:], body)
	return b
}

// rawMsg is one decoded netlink message.
type rawMsg struct {
	typ  uint16
	seq  uint32
	body []byte
}

// parseMsgs splits a datagram into its netlink messages.
func parseMsgs(b []byte) ([]rawMsg, error) {
	var out []rawMsg
	for len(b) >= unix.NLMSG_HDRLEN {
		l := int(binary.NativeEndian.Uint32(b[0:4]))
		if l < unix.NLMSG_HDRLEN || l > len(b) {
			return nil, errors.New("rtnetlink: malformed message")
		}
		out = append(out, rawMsg{typ: binary.NativeEndian.Uint16(b[4:6]), seq: binary.NativeEndian.Uint32(b[8:12]), body: b[unix.NLMSG_HDRLEN:l]})
		b = b[min(align4(l), len(b)):]
	}
	return out, nil
}

// parseAttrs splits attributes by type (the last of a type wins).
func parseAttrs(b []byte) (map[uint16][]byte, error) {
	out := map[uint16][]byte{}
	if err := eachAttr(b, func(typ uint16, data []byte) error { out[typ] = data; return nil }); err != nil {
		return nil, err
	}
	return out, nil
}

// eachAttr calls fn with every attribute of b in order (attributes of one
// type may repeat).
func eachAttr(b []byte, fn func(typ uint16, data []byte) error) error {
	for len(b) >= unix.SizeofRtAttr {
		l := int(binary.NativeEndian.Uint16(b[0:2]))
		typ := binary.NativeEndian.Uint16(b[2:4]) &^ unix.NLA_F_NESTED
		if l < unix.SizeofRtAttr || l > len(b) {
			return errors.New("rtnetlink: malformed attribute")
		}
		if err := fn(typ, b[unix.SizeofRtAttr:l]); err != nil {
			return err
		}
		b = b[min(align4(l), len(b)):]
	}
	return nil
}

// parseBridgeVLANs decodes a bridge family IFLA_AF_SPEC: its
// IFLA_BRIDGE_VLAN_INFO entries.
func parseBridgeVLANs(spec []byte) ([]bridgeVLAN, error) {
	var out []bridgeVLAN
	err := eachAttr(spec, func(typ uint16, data []byte) error {
		if typ != iflaBridgeVLANInfo {
			return nil
		}
		if len(data) < 4 {
			return errors.New("rtnetlink: short bridge VLAN entry")
		}
		flags := binary.NativeEndian.Uint16(data[0:2])
		if flags&bridgeVLANInfoRange != 0 {
			return errors.New("rtnetlink: a compressed bridge VLAN range")
		}
		out = append(out, bridgeVLAN{VID: binary.NativeEndian.Uint16(data[2:4]), PVID: flags&bridgeVLANInfoPVID != 0,
			Untagged: flags&bridgeVLANInfoUntagged != 0})
		return nil
	})
	return out, err
}

// parseBridge decodes a bridge's IFLA_INFO_DATA.
func parseBridge(b []byte) (bridgeInfo, error) {
	as, err := parseAttrs(b)
	if err != nil {
		return bridgeInfo{}, err
	}
	var bi bridgeInfo
	if v := as[unix.IFLA_BR_VLAN_FILTERING]; len(v) == 1 {
		bi.VLANFiltering = v[0] != 0
	}
	if v := as[unix.IFLA_BR_VLAN_PROTOCOL]; len(v) == 2 {
		bi.VLANProtocol = binary.BigEndian.Uint16(v)
	}
	if v := as[unix.IFLA_BR_VLAN_DEFAULT_PVID]; len(v) == 2 {
		bi.DefaultPVID = binary.NativeEndian.Uint16(v)
	}
	return bi, nil
}

// cstring decodes a NUL-terminated (or not) attribute string.
func cstring(b []byte) string {
	for i, c := range b {
		if c == 0 {
			return string(b[:i])
		}
	}
	return string(b)
}

// parseLink decodes an RTM_NEWLINK body.
func parseLink(body []byte) (link, error) {
	if len(body) < unix.SizeofIfInfomsg {
		return link{}, errors.New("rtnetlink: short link message")
	}
	l := link{
		Index: int32(binary.NativeEndian.Uint32(body[4:8])), // #nosec G115 -- an interface index
		Up:    binary.NativeEndian.Uint32(body[8:12])&unix.IFF_UP != 0,
	}
	as, err := parseAttrs(body[unix.SizeofIfInfomsg:])
	if err != nil {
		return link{}, err
	}
	l.Name = cstring(as[unix.IFLA_IFNAME])
	l.Alias = cstring(as[unix.IFLA_IFALIAS])
	if a := as[unix.IFLA_ADDRESS]; len(a) > 0 {
		l.MAC = append([]byte(nil), a...)
	}
	if a := as[unix.IFLA_MTU]; len(a) == 4 {
		l.MTU = binary.NativeEndian.Uint32(a)
	}
	if a := as[unix.IFLA_MASTER]; len(a) == 4 {
		l.Master = int32(binary.NativeEndian.Uint32(a)) // #nosec G115 -- an interface index
	}
	if spec, ok := as[unix.IFLA_AF_SPEC]; ok && body[0] == unix.AF_BRIDGE {
		if l.VLANs, err = parseBridgeVLANs(spec); err != nil {
			return link{}, err
		}
	} else if ok {
		fam, err := parseAttrs(spec)
		if err != nil {
			return link{}, err
		}
		if in6, ok := fam[unix.AF_INET6]; ok {
			a6, err := parseAttrs(in6)
			if err != nil {
				return link{}, err
			}
			if m := a6[unix.IFLA_INET6_ADDR_GEN_MODE]; len(m) == 1 {
				l.AddrGenMode = uint32(m[0]) + 1
			}
		}
	}
	if li, ok := as[unix.IFLA_LINKINFO]; ok {
		info, err := parseAttrs(li)
		if err != nil {
			return link{}, err
		}
		l.Kind = cstring(info[unix.IFLA_INFO_KIND])
		switch l.Kind {
		case iflaInfoKindTun:
			if l.Tun, err = parseTun(info[unix.IFLA_INFO_DATA]); err != nil {
				return link{}, err
			}
		case iflaInfoKindBridge:
			if l.Bridge, err = parseBridge(info[unix.IFLA_INFO_DATA]); err != nil {
				return link{}, err
			}
		}
	}
	return l, nil
}

// parseTun decodes a tun device's IFLA_INFO_DATA.
func parseTun(b []byte) (tunInfo, error) {
	as, err := parseAttrs(b)
	if err != nil {
		return tunInfo{}, err
	}
	u8 := func(t uint16) uint8 {
		if v := as[t]; len(v) == 1 {
			return v[0]
		}
		return 0
	}
	t := tunInfo{Type: u8(unix.IFLA_TUN_TYPE), PI: u8(unix.IFLA_TUN_PI) != 0, VnetHdr: u8(unix.IFLA_TUN_VNET_HDR) != 0,
		Persist: u8(unix.IFLA_TUN_PERSIST) != 0, MultiQueue: u8(unix.IFLA_TUN_MULTI_QUEUE) != 0}
	if v := as[unix.IFLA_TUN_OWNER]; len(v) == 4 {
		t.HasOwner, t.Owner = true, binary.NativeEndian.Uint32(v)
	}
	_, t.HasGroup = as[unix.IFLA_TUN_GROUP]
	if v := as[unix.IFLA_TUN_NUM_QUEUES]; len(v) == 4 {
		t.Queues = binary.NativeEndian.Uint32(v)
	}
	return t, nil
}

// rtnl is one rtnetlink socket.
type rtnl struct{ fd int }

// openRtnl opens a NETLINK_ROUTE socket bound to the kernel.
func openRtnl() (*rtnl, error) {
	fd, err := unix.Socket(unix.AF_NETLINK, unix.SOCK_RAW|unix.SOCK_CLOEXEC, unix.NETLINK_ROUTE)
	if err != nil {
		return nil, fmt.Errorf("rtnetlink socket: %w", err)
	}
	tv := unix.NsecToTimeval(rtnlTimeout.Nanoseconds())
	if err := unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &tv); err != nil {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("rtnetlink socket: %w", err)
	}
	if err := unix.Bind(fd, &unix.SockaddrNetlink{Family: unix.AF_NETLINK}); err != nil {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("rtnetlink bind: %w", err)
	}
	return &rtnl{fd: fd}, nil
}

// close closes the socket.
func (r *rtnl) close() { _ = unix.Close(r.fd) }

// do sends one request and reads its answer: the link messages of a dump or
// a get, and nil for an acknowledged change. A kernel error is returned as
// its errno.
func (r *rtnl) do(typ, flags uint16, body []byte) ([]link, error) {
	seq := rtnlSeq.Add(1)
	if err := unix.Sendto(r.fd, nlmsg(typ, flags|unix.NLM_F_REQUEST, seq, body), 0, &unix.SockaddrNetlink{Family: unix.AF_NETLINK}); err != nil {
		return nil, fmt.Errorf("rtnetlink send: %w", err)
	}
	var out []link
	buf := make([]byte, rtnlRecvBuf)
	for n := 0; n < rtnlMaxMessages; {
		got, _, err := unix.Recvfrom(r.fd, buf, 0)
		if err != nil {
			return nil, fmt.Errorf("rtnetlink receive: %w", err)
		}
		msgs, err := parseMsgs(buf[:got])
		if err != nil {
			return nil, err
		}
		for _, m := range msgs {
			if m.seq != seq {
				continue
			}
			n++
			switch m.typ {
			case unix.NLMSG_DONE:
				return out, nil
			case unix.NLMSG_ERROR:
				if len(m.body) < 4 {
					return nil, errors.New("rtnetlink: short error message")
				}
				if code := int32(binary.NativeEndian.Uint32(m.body[0:4])); code != 0 { // #nosec G115 -- an errno
					return nil, unix.Errno(-code)
				}
				return out, nil
			case unix.RTM_NEWLINK:
				l, err := parseLink(m.body)
				if err != nil {
					return nil, err
				}
				out = append(out, l)
				if flags&unix.NLM_F_DUMP == 0 {
					return out, nil
				}
			}
		}
	}
	return nil, errRtnlTooMany
}

// getLink reads one link by name (index 0) or index; errNoLink when it
// does not exist.
func (r *rtnl) getLink(name string, index int32) (link, error) {
	body := ifinfo(index, 0, 0)
	if name != "" {
		body = append(body, attr(unix.IFLA_IFNAME, append([]byte(name), 0))...)
	}
	ls, err := r.do(unix.RTM_GETLINK, 0, body)
	if errors.Is(err, unix.ENODEV) {
		return link{}, errNoLink
	}
	if err != nil {
		return link{}, err
	}
	if len(ls) != 1 {
		return link{}, errNoLink
	}
	return ls[0], nil
}

// links dumps every link.
func (r *rtnl) links() ([]link, error) {
	return r.do(unix.RTM_GETLINK, unix.NLM_F_DUMP, ifinfo(0, 0, 0))
}

// change sends one RTM_NEWLINK change of an existing link with an ack.
func (r *rtnl) change(index int32, flags, change uint32, attrs ...[]byte) error {
	body := ifinfo(index, flags, change)
	for _, a := range attrs {
		body = append(body, a...)
	}
	_, err := r.do(unix.RTM_NEWLINK, unix.NLM_F_ACK, body)
	return err
}

// portVLANs reads the bridge VLANs of every bridge port, by interface
// index: one bridge family dump with the VLANs (the kernel answers no
// single-link get in that family). A link that is no bridge port has none.
func (r *rtnl) portVLANs() (map[int32][]bridgeVLAN, error) {
	body := append(ifinfoFamily(unix.AF_BRIDGE, 0, 0, 0), attr(unix.IFLA_EXT_MASK, u32(rtextFilterBrVLAN))...)
	ls, err := r.do(unix.RTM_GETLINK, unix.NLM_F_DUMP, body)
	if err != nil {
		return nil, err
	}
	out := make(map[int32][]bridgeVLAN, len(ls))
	for _, l := range ls {
		out[l.Index] = l.VLANs
	}
	return out, nil
}

// portVLAN adds (RTM_SETLINK) or deletes (RTM_DELLINK) one bridge VLAN of
// port index, on its master bridge.
func (r *rtnl) portVLAN(index int32, add bool, v bridgeVLAN) error {
	typ, body := portVLANMsg(index, add, v)
	_, err := r.do(typ, unix.NLM_F_ACK, body)
	return err
}

// portVLANMsg is portVLAN's request: its message type and body. The body is
// of the bridge family (AF_BRIDGE): an RTM_DELLINK of family AF_UNSPEC would
// delete the link itself, not one of its VLANs.
func portVLANMsg(index int32, add bool, v bridgeVLAN) (uint16, []byte) {
	info := make([]byte, 4)
	var flags uint16
	if v.PVID {
		flags |= bridgeVLANInfoPVID
	}
	if v.Untagged {
		flags |= bridgeVLANInfoUntagged
	}
	binary.NativeEndian.PutUint16(info[0:2], flags)
	binary.NativeEndian.PutUint16(info[2:4], v.VID)
	body := append(ifinfoFamily(unix.AF_BRIDGE, index, 0, 0), attr(unix.IFLA_AF_SPEC, attr(iflaBridgeVLANInfo, info))...)
	typ := uint16(unix.RTM_DELLINK)
	if add {
		typ = unix.RTM_SETLINK
	}
	return typ, body
}

// del deletes a link.
func (r *rtnl) del(index int32) error {
	_, err := r.do(unix.RTM_DELLINK, unix.NLM_F_ACK, ifinfo(index, 0, 0))
	return err
}

// addrGenModeNone is the IFLA_AF_SPEC attribute that stops IPv6 address
// generation on a link.
func addrGenModeNone() []byte {
	return attr(unix.IFLA_AF_SPEC, attr(unix.AF_INET6, attr(unix.IFLA_INET6_ADDR_GEN_MODE, []byte{in6AddrGenModeNone})))
}

// tunDevice is the tun clone device.
const tunDevice = "/dev/net/tun"

// tapFlags are a TAP's tun flags: a tap, no packet information, a virtio-net
// header, one queue.
const tapFlags = unix.IFF_TAP | unix.IFF_NO_PI | unix.IFF_VNET_HDR

// iffTunExcl is IFF_TUN_EXCL: TUNSETIFF fails with EBUSY when the device
// exists, so creating never attaches to someone else's device.
const iffTunExcl = 0x8000

// tunOpen opens the tun clone device and runs TUNSETIFF for name with
// flags; it returns the descriptor, which the caller closes.
func tunOpen(name string, flags uint16) (int, error) {
	fd, err := unix.Open(tunDevice, unix.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, fmt.Errorf("open %s: %w", tunDevice, err)
	}
	ifr, err := unix.NewIfreq(name)
	if err != nil {
		_ = unix.Close(fd)
		return -1, err
	}
	ifr.SetUint16(flags)
	if err := unix.IoctlIfreq(fd, unix.TUNSETIFF, ifr); err != nil {
		_ = unix.Close(fd)
		return -1, fmt.Errorf("TUNSETIFF %s: %w", name, err)
	}
	// The kernel writes back the name of the device it attached the queue
	// to: it must be the one asked for.
	if got := ifr.Name(); got != name {
		_ = unix.Close(fd)
		return -1, fmt.Errorf("TUNSETIFF %s attached to %q", name, got)
	}
	return fd, nil
}

// createTap makes a persistent TAP named name owned by owner, with no tun
// group: it fails when a device of that name exists. With owner root (the
// helper's choice) only root or a holder of CAP_NET_ADMIN can attach a
// queue to it. A failure before TUNSETPERSIST leaves no
// device (closing the only queue of a non-persistent TAP removes it).
func createTap(name string, owner uint32) error {
	fd, err := tunOpen(name, tapFlags|iffTunExcl)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(fd) }()
	if err := unix.IoctlSetInt(fd, unix.TUNSETOWNER, int(owner)); err != nil {
		return fmt.Errorf("TUNSETOWNER %s: %w", name, err)
	}
	if err := unix.IoctlSetInt(fd, unix.TUNSETPERSIST, 1); err != nil {
		return fmt.Errorf("TUNSETPERSIST %s: %w", name, err)
	}
	return nil
}
