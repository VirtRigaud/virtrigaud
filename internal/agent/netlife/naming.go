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

package netlife

import (
	"bytes"
	"crypto/sha256"
	"encoding/base32"
	"encoding/hex"
	"fmt"
	"net"
	"regexp"
	"strconv"
	"strings"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/netmac"
)

// Names and stamps.
const (
	// TapPrefix starts every TAP name the agent makes.
	TapPrefix = "vr"
	// tapHashLen is the number of base32 characters after the prefix: a
	// TAP name is 15 bytes, the longest interface name (IFNAMSIZ - 1).
	tapHashLen = 13
	// StampVersion starts every stamp.
	StampVersion = "vrtg1"
	// MaxStamp bounds a stamp (an interface alias holds 255 bytes).
	MaxStamp = 255
	// IDLen is the length of a binding or operation identifier.
	IDLen = 16
	// FirstNIC is the name of a VM's first NIC.
	FirstNIC = "net0"
	// TapOwnerUID is the tun owner of every TAP the agent makes: root, with
	// no tun group. The kernel then lets only root or a holder of
	// CAP_NET_ADMIN attach a queue to it, never the VM's own uid: a VMM
	// receives its queue already attached and cannot open another. The VM's
	// uid is recorded in the stamp instead.
	TapOwnerUID uint32 = 0
	// maxUIDDigits bounds the decimal uid of a stamp.
	maxUIDDigits = 10
)

var (
	// vmUIDRE is the VM UID grammar (also the executor's and the helper's
	// VM leaf grammar).
	vmUIDRE = regexp.MustCompile(`^[0-9a-z-]{1,128}$`)
	// nicRE is a NIC name: never a tenant's name, always one the agent
	// chooses (NICName).
	nicRE = regexp.MustCompile(`^[a-z][a-z0-9]{0,14}$`)
	// physnetRE is a physical network's name.
	physnetRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,30}[a-z0-9])?$`)
	// tapNameRE is the shape of a TAP name the agent makes.
	tapNameRE = regexp.MustCompile(`^` + TapPrefix + `[a-z2-7]{13}$`)
	// tapEncoding is lower-case base32 without padding.
	tapEncoding = base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)
)

// ValidVMUID reports a VM UID of the grammar.
func ValidVMUID(s string) bool { return vmUIDRE.MatchString(s) }

// ValidNIC reports a NIC name of the grammar.
func ValidNIC(s string) bool { return nicRE.MatchString(s) }

// ValidPhysnet reports a physical network name of the grammar.
func ValidPhysnet(s string) bool { return physnetRE.MatchString(s) }

// ValidTapName reports a name of the shape TapName makes. It does not say
// whose it is: that is the stamp's.
func ValidTapName(s string) bool { return tapNameRE.MatchString(s) }

// NICName is the agent's name of a VM's i-th NIC ("net0", ...).
func NICName(i int) string { return "net" + strconv.Itoa(i) }

// AttachmentID identifies an attachment: a VM's NIC.
type AttachmentID struct {
	// VMUID is the VirtualMachine metadata.uid.
	VMUID string
	// NIC is the agent's name of the NIC (NICName).
	NIC string
}

// Valid reports an identifier of the grammar.
func (id AttachmentID) Valid() bool { return ValidVMUID(id.VMUID) && ValidNIC(id.NIC) }

// String renders the identifier for logs.
func (id AttachmentID) String() string { return id.VMUID + "/" + id.NIC }

// TapName returns the deterministic TAP name of the attachment: the prefix
// and 13 base32 characters of sha256(vm "/" nic). It does not depend on the
// binding, so two placements of one VM cannot both hold a TAP on one host,
// and the agent finds the TAP again after a restart from its record alone.
func TapName(id AttachmentID) (string, error) {
	if !id.Valid() {
		return "", fmt.Errorf("%w: identifier", ErrInvalid)
	}
	sum := sha256.Sum256([]byte(id.VMUID + "/" + id.NIC))
	return TapPrefix + tapEncoding.EncodeToString(sum[:])[:tapHashLen], nil
}

// DeriveMAC returns the attachment's guest MAC when no other source names
// one: netmac.Derive's original derivation (locally administered, unicast,
// first octet 0x02, the other 40 bits from a hash of the VM UID and the
// NIC), which the manager computes too. It is stable for the attachment, so
// a VM keeps its MAC across restarts and relaunches; the agent records it
// anyway.
func DeriveMAC(id AttachmentID) net.HardwareAddr {
	return netmac.Derive(id.VMUID, id.NIC, 0)
}

// HostMAC returns the host-side MAC of a TAP whose guest uses mac: the guest
// MAC with its first octet 0xfe, high enough that a bridge never takes it as
// its own address (a bridge without a fixed address takes its ports'
// lowest).
func HostMAC(mac net.HardwareAddr) net.HardwareAddr {
	out := append(net.HardwareAddr(nil), mac...)
	if len(out) == 6 {
		out[0] = 0xfe
	}
	return out
}

// LocalUnicast reports a 6-byte MAC that is unicast and locally administered.
func LocalUnicast(mac net.HardwareAddr) bool {
	if guard.Off(guard.NetMACLocalUnicast) {
		return len(mac) == 6
	}
	return len(mac) == 6 && mac[0]&0x01 == 0 && mac[0]&0x02 != 0
}

// Attachment is one attachment as the agent records it.
type Attachment struct {
	// ID identifies it.
	ID AttachmentID
	// BindingID is the owning placement (16 bytes).
	BindingID []byte
	// OpID is the operation that first prepared it (16 bytes), stamped for
	// audit; it plays no part in ownership.
	OpID []byte
	// MAC is the guest MAC (locally administered unicast).
	MAC net.HardwareAddr
	// Physnet is the physical network it attaches to.
	Physnet string
	// OwnerUID is the VM's unix uid, recorded in the TAP's stamp (the
	// TAP's tun owner is TapOwnerUID, never this uid).
	OwnerUID uint32
	// Segment is the attachment's segmentation and MTU on its physical
	// network, as recorded when it was first prepared.
	Segment Segment
	// AntiSpoof is the anti-spoofing mode its endpoint is made with: with
	// a mode, the endpoint is filtered deny-all from the moment it exists,
	// and forwards only once activated with an allow-set of that mode.
	AntiSpoof AntiSpoof
}

// The bounds of a Segment.
const (
	// MaxVLAN is the largest 802.1Q VLAN ID (4095 is reserved).
	MaxVLAN = 4094
	// MinMTU is the smallest MTU of a physical network: the IPv6 minimum
	// link MTU, so that a guest's IPv6 works on every one.
	MinMTU = 1280
	// MaxMTU is the largest MTU of a physical network: the largest frame
	// the future anti-spoofing filters bound a packet's length by.
	MaxMTU = 9216
)

// Segment is an attachment's place on its physical network: the access VLAN
// it is an untagged port of and the MTU. The administrator sets the MTU and
// the VLANs each physical network carries on the host; the VLAN of an
// authorised attachment is its signed network authorisation's (the
// catalogue's), one of those; no tenant field selects either.
type Segment struct {
	// AccessVLAN is the one VLAN (1 to MaxVLAN) the endpoint is an access
	// port of: untagged frames from the VM enter that VLAN, and frames of
	// that VLAN leave to the VM untagged. 0: none (the physical network is
	// an untagged bridge that does not filter VLANs).
	AccessVLAN uint16 `json:"accessVLAN,omitempty"`
	// MTU is the physical network's MTU (MinMTU to MaxMTU), which the
	// endpoint gets; 0: the bridge's own, unchecked.
	MTU uint32 `json:"mtu,omitempty"`
}

// Validate refuses a segment outside its bounds.
func (s Segment) Validate() error {
	switch {
	case s.AccessVLAN > MaxVLAN:
		return fmt.Errorf("%w: VLAN %d is outside 1 to %d", ErrInvalid, s.AccessVLAN, MaxVLAN)
	case s.MTU != 0 && (s.MTU < MinMTU || s.MTU > MaxMTU):
		return fmt.Errorf("%w: MTU %d is outside %d to %d", ErrInvalid, s.MTU, MinMTU, MaxMTU)
	}
	return nil
}

// Validate refuses an attachment outside its grammar.
func (a Attachment) Validate() error {
	switch {
	case !a.ID.Valid():
		return fmt.Errorf("%w: identifier", ErrInvalid)
	case len(a.BindingID) != IDLen || len(a.OpID) != IDLen:
		return fmt.Errorf("%w: binding or operation identifier", ErrInvalid)
	case !LocalUnicast(a.MAC):
		return fmt.Errorf("%w: the MAC must be a locally administered unicast address", ErrInvalid)
	case !ValidPhysnet(a.Physnet):
		return fmt.Errorf("%w: physical network", ErrInvalid)
	case a.OwnerUID == 0:
		return fmt.Errorf("%w: owner uid", ErrInvalid)
	case a.AntiSpoof < AntiSpoofNone || a.AntiSpoof > AntiSpoofStrict:
		return fmt.Errorf("%w: anti-spoofing mode", ErrInvalid)
	}
	return a.Segment.Validate()
}

// TapName is TapName of a's identifier.
func (a Attachment) TapName() (string, error) { return TapName(a.ID) }

// Stamp is a's stamp.
func (a Attachment) Stamp() Stamp {
	return Stamp{VMUID: a.ID.VMUID, NIC: a.ID.NIC, BindingID: a.BindingID, OwnerUID: a.OwnerUID, OpID: a.OpID}
}

// Stamp is the ownership mark on an endpoint (a TAP's interface alias):
// "vrtg1:<vm-uid>:<binding hex>:<nic>:<vm unix uid>:<op hex>".
type Stamp struct {
	// VMUID and NIC identify the attachment.
	VMUID, NIC string
	// BindingID is the owning placement.
	BindingID []byte
	// OwnerUID is the VM's unix uid (decimal in the stamp).
	OwnerUID uint32
	// OpID is the operation that made the endpoint.
	OpID []byte
}

// String encodes the stamp.
func (s Stamp) String() string {
	return strings.Join([]string{StampVersion, s.VMUID, hex.EncodeToString(s.BindingID), s.NIC,
		strconv.FormatUint(uint64(s.OwnerUID), 10), hex.EncodeToString(s.OpID)}, ":")
}

// ID is the stamp's attachment.
func (s Stamp) ID() AttachmentID { return AttachmentID{VMUID: s.VMUID, NIC: s.NIC} }

// Owns reports whether the stamp names the same VM, NIC and binding as other:
// the ownership test of every lifecycle call. The operation is not compared:
// a later operation of the same placement (a relaunch) owns the endpoint too.
func (s Stamp) Owns(other Stamp) bool {
	if guard.Off(guard.NetStampMatch) {
		return s.VMUID == other.VMUID
	}
	return s.VMUID == other.VMUID && s.NIC == other.NIC && bytes.Equal(s.BindingID, other.BindingID)
}

// ParseStamp decodes a stamp; anything outside its grammar is refused.
func ParseStamp(raw string) (Stamp, error) {
	if len(raw) > MaxStamp {
		return Stamp{}, fmt.Errorf("%w: stamp too long", ErrInvalid)
	}
	parts := strings.Split(raw, ":")
	if len(parts) != 6 || parts[0] != StampVersion {
		return Stamp{}, fmt.Errorf("%w: not a stamp", ErrInvalid)
	}
	b, err1 := decodeID(parts[2])
	op, err2 := decodeID(parts[5])
	uid, err3 := decodeUID(parts[4])
	s := Stamp{VMUID: parts[1], NIC: parts[3], BindingID: b, OwnerUID: uid, OpID: op}
	if err1 != nil || err2 != nil || err3 != nil || !s.ID().Valid() {
		return Stamp{}, fmt.Errorf("%w: stamp fields", ErrInvalid)
	}
	return s, nil
}

// decodeID decodes a lower-case hexadecimal 16-byte identifier.
func decodeID(s string) ([]byte, error) {
	if len(s) != 2*IDLen || strings.ToLower(s) != s {
		return nil, ErrInvalid
	}
	return hex.DecodeString(s)
}

// decodeUID decodes a canonical decimal uid (no sign, no leading zero).
func decodeUID(s string) (uint32, error) {
	if s == "" || len(s) > maxUIDDigits || (len(s) > 1 && s[0] == '0') || strings.Trim(s, "0123456789") != "" {
		return 0, ErrInvalid
	}
	v, err := strconv.ParseUint(s, 10, 32)
	if err != nil {
		return 0, ErrInvalid
	}
	return uint32(v), nil
}
