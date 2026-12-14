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

package netclaim

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strconv"

	infrav1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
)

// keyDomain versions the claim name derivation. A change to the derivation
// is a new domain: claims named under the old one would no longer be found.
const keyDomain = "virtrigaud-claim/1"

// Name prefixes per claim type.
const (
	prefixIPv4 = "ip4-"
	prefixIPv6 = "ip6-"
	prefixMAC  = "mac-"
)

// nameHexLen is the number of hexadecimal characters of the key digest in a
// claim name (128 bits).
const nameHexLen = 32

// maxVLAN is the largest access VLAN id.
const maxVLAN = 4094

// physnetPattern is the CRD pattern of a physical network name.
var physnetPattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,30}[a-z0-9])?$`)

// Key errors.
var (
	// ErrKey: the key is not well formed (unknown type, bad physical network
	// name, VLAN out of range, a VLAN on a MAC key, or an address that is
	// not canonical for its type).
	ErrKey = errors.New("malformed claim key")
	// ErrCollision: a claim's name is not the name of its spec's key (a
	// digest collision or an object the manager did not make). The manager
	// fails closed on it.
	ErrCollision = errors.New("claim name does not match its key")
)

// Key is the uniqueness key of a claim: the address and its segment. Two
// claims with the same Key are the same claim (the same object name).
type Key struct {
	// Type is infrav1beta1.NetworkClaimTypeIPv4, ...IPv6 or ...MAC.
	Type string
	// PhysicalNetwork is the segment's physical network.
	PhysicalNetwork string
	// VLAN is the access VLAN (1..4094); 0: untagged, and always 0 for MAC.
	VLAN int32
	// Address is canonical: ParseIP(...).String() or ParseMAC's result.
	Address string
}

// IPKey returns the key of the IP address addr on the segment (physnet,
// vlan; 0: untagged). addr is canonicalised (ParseIP); a value ParseIP
// refuses is never claimed.
func IPKey(physnet string, vlan int32, addr string) (Key, error) {
	a, err := ParseIP(addr)
	if err != nil {
		return Key{}, fmt.Errorf("%w: the address %w", ErrKey, err)
	}
	t := infrav1beta1.NetworkClaimTypeIPv6
	if a.Is4() {
		t = infrav1beta1.NetworkClaimTypeIPv4
	}
	k := Key{Type: t, PhysicalNetwork: physnet, VLAN: vlan, Address: a.String()}
	return k, k.Validate()
}

// MACKey returns the key of mac on the physical network physnet. mac is
// canonicalised (ParseMAC).
func MACKey(physnet, mac string) (Key, error) {
	m, _, err := ParseMAC(mac)
	if err != nil {
		return Key{}, fmt.Errorf("%w: the MAC %w", ErrKey, err)
	}
	k := Key{Type: infrav1beta1.NetworkClaimTypeMAC, PhysicalNetwork: physnet, Address: m}
	return k, k.Validate()
}

// Validate checks that k is well formed and its address canonical.
func (k Key) Validate() error {
	if !physnetPattern.MatchString(k.PhysicalNetwork) {
		return fmt.Errorf("%w: the physical network name is not valid", ErrKey)
	}
	if k.VLAN < 0 || k.VLAN > maxVLAN {
		return fmt.Errorf("%w: the VLAN is out of range", ErrKey)
	}
	switch k.Type {
	case infrav1beta1.NetworkClaimTypeIPv4, infrav1beta1.NetworkClaimTypeIPv6:
		a, err := ParseIP(k.Address)
		if err != nil || a.String() != k.Address || a.Is4() != (k.Type == infrav1beta1.NetworkClaimTypeIPv4) {
			return fmt.Errorf("%w: the address is not a canonical %s address", ErrKey, k.Type)
		}
	case infrav1beta1.NetworkClaimTypeMAC:
		if k.VLAN != 0 {
			return fmt.Errorf("%w: a MAC claim has no VLAN", ErrKey)
		}
		m, _, err := ParseMAC(k.Address)
		if err != nil || m != k.Address {
			return fmt.Errorf("%w: the MAC is not canonical", ErrKey)
		}
	default:
		return fmt.Errorf("%w: unknown claim type", ErrKey)
	}
	return nil
}

// Name returns the claim object name of k: the type's prefix (ip4-, ip6-,
// mac-) and the first 32 hexadecimal characters of the SHA-256 of
// "virtrigaud-claim/1" NUL type NUL physnet NUL (VLAN in decimal, or "-"
// untagged) NUL address. 36 characters, a DNS-1123 label. k must be valid.
func Name(k Key) string {
	vlan := "-"
	if k.VLAN != 0 {
		vlan = strconv.FormatInt(int64(k.VLAN), 10)
	}
	sum := sha256.Sum256([]byte(keyDomain + "\x00" + k.Type + "\x00" + k.PhysicalNetwork + "\x00" + vlan + "\x00" + k.Address))
	prefix := prefixMAC
	switch k.Type {
	case infrav1beta1.NetworkClaimTypeIPv4:
		prefix = prefixIPv4
	case infrav1beta1.NetworkClaimTypeIPv6:
		prefix = prefixIPv6
	}
	return prefix + hex.EncodeToString(sum[:])[:nameHexLen]
}

// KeyOf returns the key of a claim spec; the spec must hold a valid key.
func KeyOf(spec *infrav1beta1.NetworkAddressClaimSpec) (Key, error) {
	k := Key{Type: spec.Type, PhysicalNetwork: spec.Segment.PhysicalNetwork, Address: spec.Address}
	if spec.Segment.VLANID != nil {
		if *spec.Segment.VLANID == 0 {
			return Key{}, fmt.Errorf("%w: VLAN 0", ErrKey)
		}
		k.VLAN = *spec.Segment.VLANID
	}
	return k, k.Validate()
}

// Check verifies a claim read from the API server: its spec holds a valid
// key and its name is that key's Name. Any failure wraps ErrCollision: the
// manager trusts nothing about such an object.
func Check(c *infrav1beta1.NetworkAddressClaim) (Key, error) {
	k, err := KeyOf(&c.Spec)
	if err != nil {
		return Key{}, fmt.Errorf("%w: %w", ErrCollision, err)
	}
	if c.Name != Name(k) {
		return Key{}, ErrCollision
	}
	return k, nil
}

// SegmentOf returns the claim segment of k.
func SegmentOf(k Key) infrav1beta1.NetworkClaimSegment {
	s := infrav1beta1.NetworkClaimSegment{PhysicalNetwork: k.PhysicalNetwork}
	if k.VLAN != 0 {
		v := k.VLAN
		s.VLANID = &v
	}
	return s
}
