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

package authtime

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/cloudflare/roughtime/protocol"

	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
)

// Roles of a configured time source.
const (
	// RoleReset is a source the reset floor (and the agreement the floor is
	// raised from) is read from.
	RoleReset = "reset"
	// RoleProof is a source that proves the time to a host in clock
	// probation. It is never a reset source: probation must end on a source
	// independent of the one that set the reset floor.
	RoleProof = "proof"
)

// Protocols of a configured time source.
const (
	// ProtocolIETF is the IETF Roughtime framing, draft-11 or draft-08
	// (32-byte nonces, whole-second midpoints and radii). The default.
	ProtocolIETF = "ietf"
	// ProtocolGoogle is the original Google-Roughtime format (64-byte
	// nonces, microsecond midpoints and radii, no version negotiation). Its
	// replies are signed the same way (a root-signed delegation, an online
	// key's signature over the midpoint, radius and Merkle root); it is
	// accepted only for a source configured with it.
	ProtocolGoogle = "google"
)

// Bounds of a configuration.
const (
	// MinResetSources is the fewest reset sources a configuration has: a
	// reset floor is taken only where two independent sources agree.
	MinResetSources = 2
	// MaxSources bounds the configured sources (and so the source label of
	// the metrics).
	MaxSources = 16
	// MaxConfigSize bounds a configuration file.
	MaxConfigSize = 64 << 10
	// MaxOperatorLen bounds an operator name.
	MaxOperatorLen = 128

	// DefaultMaxRadius is the default (and largest) radius a reply may have.
	DefaultMaxRadius = 10 * time.Second
	// DefaultMaxRoundTrip is the default largest round trip of a query.
	DefaultMaxRoundTrip = 2 * time.Second
	// LimitMaxRoundTrip is the largest round trip a configuration may allow.
	LimitMaxRoundTrip = 10 * time.Second
	// DefaultTolerance is the default tolerance two readings may miss each
	// other by.
	DefaultTolerance = 2 * time.Second
	// LimitTolerance is the largest tolerance a configuration may set.
	LimitTolerance = 30 * time.Second
	// DefaultMaxEvidenceAge is how long a sample is reused by default.
	DefaultMaxEvidenceAge = 30 * time.Second
	// LimitMaxEvidenceAge is the longest a configuration may reuse a sample.
	LimitMaxEvidenceAge = 5 * time.Minute
	// DefaultMaxOffline is how long, by default, the time of the last
	// agreement is extrapolated on the monotonic clock while no new
	// agreement can be reached.
	DefaultMaxOffline = time.Hour
	// LimitMaxOffline is the longest offline extrapolation a configuration
	// may allow.
	LimitMaxOffline = 7 * 24 * time.Hour
	// DefaultMaxDriftPPM is the default bound on the local oscillator's
	// frequency error, in parts per million.
	DefaultMaxDriftPPM = 200
	// LimitMaxDriftPPM is the largest drift bound a configuration may set.
	LimitMaxDriftPPM = 1000
)

// Duration is a time.Duration that a configuration file spells as a Go
// duration string ("2s").
type Duration time.Duration

// UnmarshalJSON implements json.Unmarshaler.
func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf("a duration is a string such as \"2s\": %w", err)
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("duration %q: %w", s, err)
	}
	*d = Duration(v)
	return nil
}

// MarshalJSON implements json.Marshaler.
func (d Duration) MarshalJSON() ([]byte, error) { return json.Marshal(time.Duration(d).String()) }

// Source is one configured Roughtime server: a trust anchor.
type Source struct {
	// Name names the source as hosts pin it and reset records carry it: 1
	// to 64 lower-case letters, digits, '-' and '.'.
	Name string `json:"name"`
	// Address is the server's UDP address, host:port.
	Address string `json:"address"`
	// PublicKey is the server's long-term Ed25519 public key, standard
	// base64 (the key hosts pin for it).
	PublicKey string `json:"publicKey"`
	// Operator names who operates the server and its clock: the source's
	// independence domain. It is an administrator's assertion; no two
	// sources may name the same operator.
	Operator string `json:"operator"`
	// Role is RoleReset or RoleProof.
	Role string `json:"role"`
	// Protocol is ProtocolIETF (the default) or ProtocolGoogle.
	Protocol string `json:"protocol,omitempty"`

	key ed25519.PublicKey
}

// versions are the Roughtime versions the source is asked in.
func (s Source) versions() []protocol.Version { return protocolVersions(s.Protocol) }

// protocolVersions are the Roughtime versions of a protocol.
func protocolVersions(p string) []protocol.Version {
	if p == ProtocolGoogle {
		return []protocol.Version{protocol.VersionGoogle}
	}
	return Versions
}

// NonceSizeOf is the nonce (and blind) size of a protocol.
func NonceSizeOf(p string) int {
	if p == ProtocolGoogle {
		return GoogleNonceSize
	}
	return NonceSize
}

// Key is the source's decoded public key (set by Config.Validate).
func (s Source) Key() ed25519.PublicKey { return s.key }

// KeyDigest is the SHA-256 digest of the source's public key.
func (s Source) KeyDigest() []byte {
	d := sha256.Sum256(s.key)
	return d[:]
}

// Config is the authenticated time configuration.
type Config struct {
	// Sources are the trust anchors, in the order a sample chains them.
	Sources []Source `json:"sources"`
	// ResetQuorum is how many reset sources must answer and agree (default:
	// every reset source). At least MinResetSources.
	ResetQuorum int `json:"resetQuorum,omitempty"`
	// MaxRadius bounds a reply's radius (default and limit DefaultMaxRadius).
	MaxRadius Duration `json:"maxRadius,omitempty"`
	// MaxRoundTrip bounds a query's round trip (default DefaultMaxRoundTrip).
	MaxRoundTrip Duration `json:"maxRoundTrip,omitempty"`
	// Tolerance is how far two readings may miss each other (default
	// DefaultTolerance).
	Tolerance Duration `json:"tolerance,omitempty"`
	// MaxEvidenceAge is how long a sample is reused (default
	// DefaultMaxEvidenceAge).
	MaxEvidenceAge Duration `json:"maxEvidenceAge,omitempty"`
	// MaxOffline is how long the last agreement is extrapolated (default
	// DefaultMaxOffline).
	MaxOffline Duration `json:"maxOffline,omitempty"`
	// MaxDriftPPM bounds the local oscillator's frequency error (default
	// DefaultMaxDriftPPM).
	MaxDriftPPM int `json:"maxDriftPPM,omitempty"`
}

// ResetSources are the sources of RoleReset, in order.
func (c *Config) ResetSources() []Source { return c.byRole(RoleReset) }

// ProofSources are the sources of RoleProof, in order.
func (c *Config) ProofSources() []Source { return c.byRole(RoleProof) }

func (c *Config) byRole(role string) []Source {
	var out []Source
	for _, s := range c.Sources {
		if s.Role == role {
			out = append(out, s)
		}
	}
	return out
}

// Source returns the configured source name.
func (c *Config) Source(name string) (Source, bool) {
	for _, s := range c.Sources {
		if s.Name == name {
			return s, true
		}
	}
	return Source{}, false
}

// durationSetting applies a default and an upper limit to *d.
func durationSetting(what string, d *Duration, def, limit time.Duration) error {
	switch {
	case *d == 0:
		*d = Duration(def)
	case *d < 0 || time.Duration(*d) > limit:
		return fmt.Errorf("%s %s is outside (0, %s]", what, time.Duration(*d), limit)
	}
	return nil
}

// Validate checks the configuration, decodes the keys and fills in the
// defaults. It refuses fewer than MinResetSources reset sources or no proof
// source, more than MaxSources, a malformed source, two sources that share a
// name, a key, an address or an operator (one operator's servers are not
// independent authorities), and settings outside their limits.
func (c *Config) Validate() error {
	if len(c.Sources) > MaxSources {
		return fmt.Errorf("%d time sources configured, at most %d", len(c.Sources), MaxSources)
	}
	names, keys, addrs, ops := map[string]bool{}, map[string]string{}, map[string]string{}, map[string]string{}
	for i := range c.Sources {
		s := &c.Sources[i]
		if err := s.validate(); err != nil {
			return err
		}
		if names[s.Name] {
			return fmt.Errorf("time source %q is configured twice", s.Name)
		}
		names[s.Name] = true
		k := string(s.key)
		if other, ok := keys[k]; ok && !mutationOff(guardConfigDistinctKeys) {
			return fmt.Errorf("time sources %q and %q have the same public key: one source under two names is not two sources",
				other, s.Name)
		}
		keys[k] = s.Name
		a := normalAddress(s.Address)
		if other, ok := addrs[a]; ok && !mutationOff(guardConfigDistinctAddresses) {
			return fmt.Errorf("time sources %q and %q have the same address %s", other, s.Name, s.Address)
		}
		addrs[a] = s.Name
		o := strings.ToLower(strings.TrimSpace(s.Operator))
		if other, ok := ops[o]; ok && !mutationOff(guardConfigDistinctOperators) {
			return fmt.Errorf("time sources %q and %q name the same operator %q: services of one operator are not independent "+
				"authorities", other, s.Name, s.Operator)
		}
		ops[o] = s.Name
	}
	reset, proof := len(c.ResetSources()), len(c.ProofSources())
	if reset < MinResetSources {
		return fmt.Errorf("%d reset time sources configured, at least %d independent sources are required", reset, MinResetSources)
	}
	if proof == 0 {
		return errors.New("no proof time source is configured: a host in clock probation could never leave it")
	}
	switch {
	case c.ResetQuorum == 0:
		c.ResetQuorum = reset
	case c.ResetQuorum < MinResetSources || c.ResetQuorum > reset:
		return fmt.Errorf("resetQuorum %d is outside [%d, %d] (the reset sources)", c.ResetQuorum, MinResetSources, reset)
	}
	if err := durationSetting("maxRadius", &c.MaxRadius, DefaultMaxRadius, DefaultMaxRadius); err != nil {
		return err
	}
	if err := durationSetting("maxRoundTrip", &c.MaxRoundTrip, DefaultMaxRoundTrip, LimitMaxRoundTrip); err != nil {
		return err
	}
	if err := durationSetting("tolerance", &c.Tolerance, DefaultTolerance, LimitTolerance); err != nil {
		return err
	}
	if err := durationSetting("maxEvidenceAge", &c.MaxEvidenceAge, DefaultMaxEvidenceAge, LimitMaxEvidenceAge); err != nil {
		return err
	}
	if err := durationSetting("maxOffline", &c.MaxOffline, DefaultMaxOffline, LimitMaxOffline); err != nil {
		return err
	}
	switch {
	case c.MaxDriftPPM == 0:
		c.MaxDriftPPM = DefaultMaxDriftPPM
	case c.MaxDriftPPM < 0 || c.MaxDriftPPM > LimitMaxDriftPPM:
		return fmt.Errorf("maxDriftPPM %d is outside (0, %d]", c.MaxDriftPPM, LimitMaxDriftPPM)
	}
	return nil
}

// normalAddress is a validated host:port with its host normalised
// (normalHost), so that one address spelled two ways is one address.
func normalAddress(addr string) string {
	h, p, err := net.SplitHostPort(addr)
	if err != nil {
		return strings.ToLower(addr)
	}
	return net.JoinHostPort(normalHost(h), p)
}

// validate checks one source and decodes its key.
func (s *Source) validate() error {
	if !grantverify.ValidTimeSourceName(s.Name) {
		return fmt.Errorf("time source name %q is not 1 to 64 lower-case letters, digits, '-' and '.'", s.Name)
	}
	host, port, err := net.SplitHostPort(s.Address)
	if err != nil || host == "" {
		return fmt.Errorf("time source %s: address %q is not host:port", s.Name, s.Address)
	}
	if p, err := strconv.ParseUint(port, 10, 16); err != nil || p == 0 {
		return fmt.Errorf("time source %s: port %q is not 1 to 65535", s.Name, port)
	}
	k, err := base64.StdEncoding.DecodeString(s.PublicKey)
	if err != nil || len(k) != ed25519.PublicKeySize {
		return fmt.Errorf("time source %s: the public key is not a base64 Ed25519 public key", s.Name)
	}
	if bytes.Equal(k, make([]byte, ed25519.PublicKeySize)) {
		return fmt.Errorf("time source %s: the public key is all zero", s.Name)
	}
	s.key = ed25519.PublicKey(k)
	op := strings.TrimSpace(s.Operator)
	if op == "" || len(op) > MaxOperatorLen || strings.IndexFunc(op, func(r rune) bool { return !unicode.IsPrint(r) }) >= 0 {
		return fmt.Errorf("time source %s: the operator must be 1 to %d printable characters", s.Name, MaxOperatorLen)
	}
	if s.Role != RoleReset && s.Role != RoleProof {
		return fmt.Errorf("time source %s: role %q is neither %q nor %q", s.Name, s.Role, RoleReset, RoleProof)
	}
	switch s.Protocol {
	case "":
		s.Protocol = ProtocolIETF
	case ProtocolIETF, ProtocolGoogle:
	default:
		return fmt.Errorf("time source %s: protocol %q is neither %q nor %q", s.Name, s.Protocol, ProtocolIETF, ProtocolGoogle)
	}
	return nil
}

// ParseConfig decodes and validates a configuration. Unknown fields are
// refused.
func ParseConfig(data []byte) (*Config, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var c Config
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("authenticated time configuration: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("authenticated time configuration: trailing data after the JSON object")
	}
	if err := c.Validate(); err != nil {
		return nil, fmt.Errorf("authenticated time configuration: %w", err)
	}
	return &c, nil
}

// LoadConfig reads and validates the configuration file at path: a regular
// file that group and others may not write (it holds the trust anchors), of
// at most MaxConfigSize bytes. The file is opened once: its mode is read
// from the open file and its content through a bounded reader.
func LoadConfig(path string) (*Config, error) {
	f, err := os.Open(path) // #nosec G304 -- an administrator-chosen configuration file
	if err != nil {
		return nil, fmt.Errorf("authenticated time configuration: %w", err)
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("authenticated time configuration: %w", err)
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("authenticated time configuration: %s is not a regular file", path)
	}
	if fi.Mode().Perm()&0o022 != 0 && !mutationOff(guardConfigFileMode) {
		return nil, fmt.Errorf("authenticated time configuration: %s has mode %#o: group and others must not write it", path,
			fi.Mode().Perm())
	}
	if fi.Size() > MaxConfigSize {
		return nil, fmt.Errorf("authenticated time configuration: %s is larger than %d bytes", path, MaxConfigSize)
	}
	data, err := io.ReadAll(io.LimitReader(f, MaxConfigSize+1))
	if err != nil {
		return nil, fmt.Errorf("authenticated time configuration: %w", err)
	}
	if len(data) > MaxConfigSize {
		return nil, fmt.Errorf("authenticated time configuration: %s is larger than %d bytes", path, MaxConfigSize)
	}
	return ParseConfig(data)
}
