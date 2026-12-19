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

package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/internal/safefile"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
)

// StoragePool is one configured local storage pool.
type StoragePool struct {
	// Name is the pool name.
	Name string `json:"name"`
	// Path is the pool's mount point.
	Path string `json:"path"`
}

// ImageSource is one allowed image source (see the image cache's
// allow-list).
type ImageSource struct {
	// ID names the entry in audit records.
	ID string `json:"id"`
	// Scheme is https (default) or http.
	Scheme string `json:"scheme,omitempty"`
	// Host is the exact host name or IP literal.
	Host string `json:"host"`
	// Port is the port; 0 is the scheme's default.
	Port int `json:"port,omitempty"`
	// PathPrefix is the path prefix, starting and ending with "/".
	PathPrefix string `json:"pathPrefix"`
	// AllowedCIDRs, when set, are the only addresses the entry may dial.
	AllowedCIDRs []string `json:"allowedCIDRs,omitempty"`
}

// StorageConfig is the development storage configuration of the fakestorage
// executor.
type StorageConfig struct {
	// Pools are the configured pools; each is registered with the pool
	// administration command before it is used.
	Pools []StoragePool `json:"pools"`
	// DefaultPool is the pool bindings are placed on.
	DefaultPool string `json:"defaultPool"`
	// Profile is standard (default) or regulated.
	Profile string `json:"profile,omitempty"`
	// ImageSources is the image source allow-list; empty denies every
	// download.
	ImageSources []ImageSource `json:"imageSources,omitempty"`
	// MaxImageBytes caps an image download; 0 is the cache's default.
	MaxImageBytes uint64 `json:"maxImageBytes,omitempty"`
	// MaxVirtualBytes caps the virtual size of a qcow2 image the cache
	// converts (the raw output's size, reserved on the pool before the
	// conversion); 0 is the cache's default (256 GiB). When set it is at
	// least MinVirtualBytes and at most MaxVirtualBytesLimit.
	MaxVirtualBytes uint64 `json:"maxVirtualBytes,omitempty"`
	// VMUIDBase and VMUIDCount are the development VM unix uid range.
	VMUIDBase  uint32 `json:"vmUIDBase"`
	VMUIDCount uint32 `json:"vmUIDCount"`
	// AdminSocket is the pool administration socket; empty is the pool
	// layer's default.
	AdminSocket string `json:"adminSocket,omitempty"`
	// CloudHypervisor configures the cloudhypervisor executor; required by
	// it, ignored by the fakestorage executor.
	CloudHypervisor *CloudHypervisorConfig `json:"cloudHypervisor,omitempty"`
}

// CloudHypervisorConfig is the development configuration of the
// cloudhypervisor executor.
type CloudHypervisorConfig struct {
	// Firmware is the firmware file every VM boots (a clean absolute
	// path).
	Firmware string `json:"firmware"`
	// RuntimeDir holds each VM's runtime directory (API socket directory,
	// serial output); empty is DefaultCloudHypervisorRuntimeDir.
	RuntimeDir string `json:"runtimeDir,omitempty"`
	// MaxVCPUs and MaxMemoryMiB bound a VM's size; zero is the executor's
	// default.
	MaxVCPUs     uint32 `json:"maxVCPUs,omitempty"`
	MaxMemoryMiB uint64 `json:"maxMemoryMiB,omitempty"`
	// SerialMaxBytes bounds a VM's serial output; zero is 1 MiB.
	SerialMaxBytes int64 `json:"serialMaxBytes,omitempty"`
	// Network is the host's one physical network for VM NICs, a
	// preconfigured Linux bridge used through the net host helper. Absent,
	// with Networks absent too: a Create that asks for a network is
	// refused.
	Network *CloudHypervisorNetwork `json:"network,omitempty"`
	// Networks are the host's physical networks for VM NICs, in place of
	// Network (never both): at most MaxPhysnets, each named once and each
	// on a bridge of its own. A VM's NICs may be on different ones; which
	// one each NIC is on is chosen by the manager's network authorisation
	// only (a host with several realises no NIC without one).
	Networks []CloudHypervisorNetwork `json:"networks,omitempty"`
	// NetworkAuthorization chooses what the agent does with a Create,
	// power-on or reboot that asks for NICs and carries no network
	// authorisation: "required" (the default when absent) refuses it
	// before it is admitted (and the executor refuses it again), "legacy"
	// realises its NICs on the host's only physical network without a
	// catalogue entry or tenant check. It is one choice for the whole agent
	// (not per physical network): the request names no physical network
	// before the authorisation does, so admission cannot tell which one a
	// NIC without an authorisation would use. Set "legacy" only for a
	// manager whose HostPool has no network catalogue.
	NetworkAuthorization string `json:"networkAuthorization,omitempty"`
}

// The values of CloudHypervisorConfig.NetworkAuthorization.
const (
	// NetworkAuthorizationRequired refuses NICs without an authorisation.
	NetworkAuthorizationRequired = "required"
	// NetworkAuthorizationLegacy realises them on the host's only physical
	// network.
	NetworkAuthorizationLegacy = "legacy"
)

// RequireNetworkAuthorization reports whether the agent refuses NICs that
// carry no network authorisation: unless the configuration chose "legacy".
func (c *CloudHypervisorConfig) RequireNetworkAuthorization() bool {
	if c == nil {
		return false
	}
	if c.NetworkAuthorization == NetworkAuthorizationLegacy {
		return false
	}
	return c.NetworkAuthorization == NetworkAuthorizationRequired || !guard.Off(guard.ConfigNetworkAuthDefaultRequired)
}

// MaxPhysnets bounds cloudHypervisor.networks: the net helper's bound on
// its bridges (each physical network has a bridge of its own).
const MaxPhysnets = 8

// PhysicalNetworks returns the configured physical networks (Network or
// Networks), in configuration order; none without a network section.
func (c *CloudHypervisorConfig) PhysicalNetworks() []CloudHypervisorNetwork {
	switch {
	case c == nil:
		return nil
	case c.Network != nil:
		return []CloudHypervisorNetwork{*c.Network}
	}
	return c.Networks
}

// CloudHypervisorNetwork is one physical network of the host for VM NICs
// (development builds only).
type CloudHypervisorNetwork struct {
	// Physnet names the physical network.
	Physnet string `json:"physnet"`
	// Bridge is its preconfigured Linux bridge; the helper configuration
	// (network.bridges) must name it too.
	Bridge string `json:"bridge"`
	// AccessVLAN is the one VLAN (1 to 4094) every VM NIC on the physical
	// network is an untagged access port of; the bridge must filter VLANs
	// (802.1Q) and the helper configuration must allow the VLAN on it
	// (network.accessVLANs). 0 or absent: none, and the bridge must not
	// filter VLANs.
	AccessVLAN uint16 `json:"accessVLAN,omitempty"`
	// AccessVLANs are the VLANs (1 to 4094, each once, at most
	// MaxPhysnetAccessVLANs) a NIC may be made an untagged access port of
	// when its network authorisation (a catalogue entry with segmentation
	// Access) names that VLAN; AccessVLAN, when set, is one too. The bridge
	// must filter VLANs (802.1Q) and the helper configuration must allow
	// each on it (network.accessVLANs). A physical network with
	// AccessVLANs and no AccessVLAN realises no NIC without an
	// authorisation (it has no VLAN for one). Absent: only AccessVLAN.
	AccessVLANs []uint16 `json:"accessVLANs,omitempty"`
	// MTU is the physical network's MTU (1280 to 9216): the bridge's MTU
	// must be exactly this and no port of the bridge may have a smaller
	// one. 0 or absent: the bridge's MTU, unchecked.
	MTU uint32 `json:"mtu,omitempty"`
}

// MaxPhysnetAccessVLANs bounds CloudHypervisorNetwork.AccessVLANs: the
// helper's bound on the access VLANs of one bridge.
const MaxPhysnetAccessVLANs = 256

// FiltersVLANs reports whether the physical network's NICs are access ports
// of VLANs (AccessVLAN or AccessVLANs set): its bridge must filter VLANs.
func (n CloudHypervisorNetwork) FiltersVLANs() bool {
	return n.AccessVLAN != 0 || len(n.AccessVLANs) != 0
}

// PermittedVLANs returns the VLANs an authorised NIC may be an access port
// of on the physical network: AccessVLANs and AccessVLAN, ascending, each
// once.
func (n CloudHypervisorNetwork) PermittedVLANs() []uint16 {
	out := slices.Clone(n.AccessVLANs)
	if n.AccessVLAN != 0 && !slices.Contains(out, n.AccessVLAN) {
		out = append(out, n.AccessVLAN)
	}
	slices.Sort(out)
	return out
}

// The bounds of CloudHypervisorNetwork's VLAN and MTU (netlife's).
const (
	maxAccessVLAN = 4094
	minNetMTU     = 1280
	maxNetMTU     = 9216
)

// physnetRE is a physical network's name; bridgeRE an interface name the
// net helper accepts for a bridge (its own rule, checked again there).
var (
	physnetRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,30}[a-z0-9])?$`)
	bridgeRE  = regexp.MustCompile(`^[a-z][a-z0-9_.-]{0,14}$`)
)

// DefaultCloudHypervisorRuntimeDir is the default runtime directory of the
// cloudhypervisor executor, under the agent's runtime directory.
const DefaultCloudHypervisorRuntimeDir = "/run/virtrigaud-agent/ch"

// maxSerialMaxBytes bounds the configurable serial output bound (64 MiB).
const maxSerialMaxBytes = 64 << 20

// maxStoragePools bounds the configured pools: the pools a signed host
// answer can carry (hostidentity.MaxStoragePools).
const maxStoragePools = hostidentity.MaxStoragePools

// Bounds of StorageConfig.MaxVirtualBytes.
const (
	// MinVirtualBytes is the smallest configurable cap (1 MiB).
	MinVirtualBytes uint64 = 1 << 20
	// MaxVirtualBytesLimit is the largest configurable cap: the qemu-img
	// convert profile's output size limit (16 TiB).
	MaxVirtualBytesLimit uint64 = 1 << 44
)

// maxStorageConfigBytes bounds the storage configuration file.
const maxStorageConfigBytes = 64 << 10

var storagePoolNameRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// LoadStorageConfig reads and checks the storage configuration file: a
// regular file (not through a symbolic link) that group and others cannot
// write, of at most 64 KiB, with no unknown member.
func (c *Config) LoadStorageConfig() (*StorageConfig, error) {
	if c.DevStorageConfig == "" {
		return nil, fmt.Errorf("--%s is not set", FlagDevStorageConfig)
	}
	data, err := safefile.Read(c.DevStorageConfig, safefile.Policy{DenyMode: 0o022, Max: maxStorageConfigBytes})
	if err != nil {
		return nil, fmt.Errorf("read the storage configuration: %w", err)
	}
	return ParseStorageConfig(data)
}

// ParseStorageConfig parses and checks a storage configuration.
func ParseStorageConfig(data []byte) (*StorageConfig, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var sc StorageConfig
	if err := dec.Decode(&sc); err != nil {
		return nil, fmt.Errorf("storage configuration: %w", err)
	}
	if dec.More() {
		return nil, errors.New("storage configuration: trailing data")
	}
	if len(sc.Pools) > maxStoragePools {
		return nil, fmt.Errorf("storage configuration: %d pools, above %d", len(sc.Pools), maxStoragePools)
	}
	seen := map[string]bool{}
	for _, p := range sc.Pools {
		if !storagePoolNameRE.MatchString(p.Name) || seen[p.Name] {
			return nil, fmt.Errorf("storage configuration: pool name %q is invalid or repeated", p.Name)
		}
		if !filepath.IsAbs(p.Path) || filepath.Clean(p.Path) != p.Path || p.Path == "/" {
			return nil, fmt.Errorf("storage configuration: pool %q: the path must be a clean absolute path other than /", p.Name)
		}
		seen[p.Name] = true
	}
	switch {
	case !seen[sc.DefaultPool]:
		return nil, errors.New("storage configuration: the default pool is not configured")
	case sc.Profile != "" && sc.Profile != "standard" && sc.Profile != "regulated":
		return nil, fmt.Errorf("storage configuration: unknown profile %q", sc.Profile)
	case sc.VMUIDBase < 1000 || sc.VMUIDCount == 0 || uint64(sc.VMUIDBase)+uint64(sc.VMUIDCount) > 1<<31:
		return nil, errors.New("storage configuration: the VM uid range must be non-empty, start at 1000 or above and end below 2^31")
	case sc.AdminSocket != "" && (!filepath.IsAbs(sc.AdminSocket) || filepath.Clean(sc.AdminSocket) != sc.AdminSocket):
		return nil, errors.New("storage configuration: the admin socket must be a clean absolute path")
	case sc.MaxVirtualBytes != 0 && (sc.MaxVirtualBytes < MinVirtualBytes || sc.MaxVirtualBytes > MaxVirtualBytesLimit):
		return nil, fmt.Errorf("storage configuration: maxVirtualBytes %d is outside [%d, %d]", sc.MaxVirtualBytes, MinVirtualBytes, MaxVirtualBytesLimit)
	}
	if chc := sc.CloudHypervisor; chc != nil {
		clean := func(p string) bool { return filepath.IsAbs(p) && filepath.Clean(p) == p && p != "/" }
		switch {
		case !clean(chc.Firmware):
			return nil, errors.New("storage configuration: cloudHypervisor.firmware must be a clean absolute path")
		case chc.RuntimeDir != "" && !clean(chc.RuntimeDir):
			return nil, errors.New("storage configuration: cloudHypervisor.runtimeDir must be a clean absolute path")
		case chc.SerialMaxBytes < 0 || chc.SerialMaxBytes > maxSerialMaxBytes:
			return nil, fmt.Errorf("storage configuration: cloudHypervisor.serialMaxBytes must be between 0 and %d", maxSerialMaxBytes)
		}
		if err := checkPhysicalNetworks(chc); err != nil {
			return nil, err
		}
	}
	return &sc, nil
}

// checkPhysicalNetworks checks cloudHypervisor.network or .networks (never
// both): each needs a physnet name and a bridge interface name, a VLAN and
// an MTU within bounds; .networks holds 1 to MaxPhysnets entries, no physnet
// named twice and no bridge named twice (two names for one bridge would be
// one wire with two address-uniqueness domains).
func checkPhysicalNetworks(chc *CloudHypervisorConfig) error {
	field := "cloudHypervisor.network"
	switch {
	case chc.NetworkAuthorization != "" && chc.NetworkAuthorization != NetworkAuthorizationRequired &&
		chc.NetworkAuthorization != NetworkAuthorizationLegacy:
		return fmt.Errorf("storage configuration: cloudHypervisor.networkAuthorization must be %q or %q",
			NetworkAuthorizationRequired, NetworkAuthorizationLegacy)
	case chc.NetworkAuthorization != "" && len(chc.PhysicalNetworks()) == 0:
		return errors.New("storage configuration: cloudHypervisor.networkAuthorization needs cloudHypervisor.network or .networks")
	case chc.Network != nil && chc.Networks != nil:
		return errors.New("storage configuration: cloudHypervisor.network and cloudHypervisor.networks are exclusive")
	case chc.Networks != nil && (len(chc.Networks) == 0 || len(chc.Networks) > MaxPhysnets):
		return fmt.Errorf("storage configuration: cloudHypervisor.networks must name 1 to %d physical networks", MaxPhysnets)
	case chc.Networks != nil:
		field = "cloudHypervisor.networks[]"
	}
	physnets, bridges := map[string]bool{}, map[string]bool{}
	for _, n := range chc.PhysicalNetworks() {
		switch {
		case !physnetRE.MatchString(n.Physnet) || !bridgeRE.MatchString(n.Bridge):
			return fmt.Errorf("storage configuration: %s needs a physnet name and a bridge interface name", field)
		case n.AccessVLAN > maxAccessVLAN:
			return fmt.Errorf("storage configuration: %s.accessVLAN must be between 1 and %d", field, maxAccessVLAN)
		case len(n.AccessVLANs) > MaxPhysnetAccessVLANs:
			return fmt.Errorf("storage configuration: %s.accessVLANs names more than %d VLANs", field, MaxPhysnetAccessVLANs)
		case !distinctVLANs(n.AccessVLANs):
			return fmt.Errorf("storage configuration: %s.accessVLANs must name VLANs between 1 and %d, each once", field, maxAccessVLAN)
		case n.MTU != 0 && (n.MTU < minNetMTU || n.MTU > maxNetMTU):
			return fmt.Errorf("storage configuration: %s.mtu must be between %d and %d", field, minNetMTU, maxNetMTU)
		case physnets[n.Physnet]:
			return fmt.Errorf("storage configuration: %s names physnet %q twice", field, n.Physnet)
		case bridges[n.Bridge] && !guard.Off(guard.CHNetBridgeOncePerPhysnet):
			return fmt.Errorf("storage configuration: %s names bridge %q for two physnets", field, n.Bridge)
		}
		physnets[n.Physnet], bridges[n.Bridge] = true, true
	}
	return nil
}

// distinctVLANs reports whether every VLAN of vs is 1 to 4094 and named
// once.
func distinctVLANs(vs []uint16) bool {
	seen := make(map[uint16]bool, len(vs))
	for _, v := range vs {
		if v < 1 || v > maxAccessVLAN || seen[v] {
			return false
		}
		seen[v] = true
	}
	return true
}
