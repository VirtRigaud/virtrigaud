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
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newKey is a fresh base64 public key.
func newKey(t *testing.T) string {
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	return base64.StdEncoding.EncodeToString(pub)
}

// validConfig is three sources of three operators.
func validConfig(t *testing.T) Config {
	return Config{Sources: []Source{
		{Name: "a", Address: "a.example.test:2002", PublicKey: newKey(t), Operator: "org a", Role: RoleReset},
		{Name: "b", Address: "b.example.test:2002", PublicKey: newKey(t), Operator: "org b", Role: RoleReset},
		{Name: "c", Address: "c.example.test:2002", PublicKey: newKey(t), Operator: "org c", Role: RoleProof},
	}}
}

// A valid configuration takes the defaults; every reset source is the
// default quorum.
func TestConfig_Defaults(t *testing.T) {
	c := validConfig(t)
	require.NoError(t, c.Validate())
	assert.Equal(t, 2, c.ResetQuorum)
	assert.Equal(t, Duration(DefaultMaxRadius), c.MaxRadius)
	assert.Equal(t, Duration(DefaultMaxRoundTrip), c.MaxRoundTrip)
	assert.Equal(t, Duration(DefaultMaxOffline), c.MaxOffline)
	assert.Equal(t, DefaultMaxDriftPPM, c.MaxDriftPPM)
	assert.Len(t, c.ResetSources(), 2)
	assert.Len(t, c.ProofSources(), 1)
	assert.Equal(t, ProtocolIETF, c.Sources[0].Protocol)
}

// Each malformed configuration is refused.
func TestConfig_Refusals(t *testing.T) {
	for name, mut := range map[string]func(c *Config){
		"one reset source":   func(c *Config) { c.Sources[1].Role = RoleProof },
		"no proof source":    func(c *Config) { c.Sources[2].Role = RoleReset },
		"bad name":           func(c *Config) { c.Sources[0].Name = "A" },
		"duplicate name":     func(c *Config) { c.Sources[1].Name = "a" },
		"no port":            func(c *Config) { c.Sources[0].Address = "a.example.test" },
		"bad port":           func(c *Config) { c.Sources[0].Address = "a.example.test:0" },
		"bad key":            func(c *Config) { c.Sources[0].PublicKey = "AAAA" },
		"zero key":           func(c *Config) { c.Sources[0].PublicKey = base64.StdEncoding.EncodeToString(make([]byte, 32)) },
		"no operator":        func(c *Config) { c.Sources[0].Operator = " " },
		"bad role":           func(c *Config) { c.Sources[0].Role = "both" },
		"bad protocol":       func(c *Config) { c.Sources[0].Protocol = "draft-15" },
		"quorum above":       func(c *Config) { c.ResetQuorum = 3 },
		"quorum below":       func(c *Config) { c.ResetQuorum = 1 },
		"radius above":       func(c *Config) { c.MaxRadius = Duration(11 * time.Second) },
		"round trip above":   func(c *Config) { c.MaxRoundTrip = Duration(time.Minute) },
		"offline above":      func(c *Config) { c.MaxOffline = Duration(8 * 24 * time.Hour) },
		"evidence age above": func(c *Config) { c.MaxEvidenceAge = Duration(time.Hour) },
		"tolerance negative": func(c *Config) { c.Tolerance = Duration(-time.Second) },
		"drift above":        func(c *Config) { c.MaxDriftPPM = 5000 },
		"too many sources":   func(c *Config) { c.Sources = append(c.Sources, make([]Source, MaxSources)...) },
		"shared key":         func(c *Config) { c.Sources[1].PublicKey = c.Sources[0].PublicKey },
		"shared operator":    func(c *Config) { c.Sources[2].Operator = "ORG A" },
		"shared address":     func(c *Config) { c.Sources[2].Address = "A.example.test:2002" },
		"shared mapped IP": func(c *Config) {
			c.Sources[0].Address, c.Sources[2].Address = "192.0.2.7:2002", "[::ffff:192.0.2.7]:2002"
		},
		"proof shares reset ": func(c *Config) { c.Sources[2].PublicKey = c.Sources[1].PublicKey },
	} {
		t.Run(name, func(t *testing.T) {
			c := validConfig(t)
			mut(&c)
			require.Error(t, c.Validate())
		})
	}
}

// One key under two names is refused.
func TestConfig_DistinctKeys(t *testing.T) {
	c := validConfig(t)
	c.Sources[1].PublicKey = c.Sources[0].PublicKey
	require.ErrorContains(t, c.Validate(), "same public key")
}

// Two sources of one operator are refused: they are not independent
// authorities.
func TestConfig_DistinctOperators(t *testing.T) {
	c := validConfig(t)
	c.Sources[1].Operator = "Org A "
	require.ErrorContains(t, c.Validate(), "same operator")
}

// Two sources at one address are refused.
func TestConfig_DistinctAddresses(t *testing.T) {
	c := validConfig(t)
	c.Sources[1].Address = c.Sources[0].Address
	require.ErrorContains(t, c.Validate(), "same address")
}

// LoadConfig reads a file, refuses unknown fields and trailing data, and
// refuses a file group or others may write.
func TestLoadConfig(t *testing.T) {
	c := validConfig(t)
	c.MaxOffline = Duration(2 * time.Hour)
	data, err := json.Marshal(c)
	require.NoError(t, err)
	p := filepath.Join(t.TempDir(), "authtime.json")
	require.NoError(t, os.WriteFile(p, data, 0o600))
	got, err := LoadConfig(p)
	require.NoError(t, err)
	assert.Equal(t, Duration(2*time.Hour), got.MaxOffline)
	assert.Len(t, got.Sources[0].Key(), ed25519.PublicKeySize)

	require.NoError(t, os.WriteFile(p, append(append([]byte(nil), data[:len(data)-1]...), []byte(`,"extra":1}`)...), 0o600))
	_, err = LoadConfig(p)
	require.ErrorContains(t, err, "unknown field")
	require.NoError(t, os.WriteFile(p, append(append([]byte(nil), data...), []byte(`{}`)...), 0o600))
	_, err = LoadConfig(p)
	require.ErrorContains(t, err, "trailing")
}

// LoadConfig refuses a file above MaxConfigSize, read through a bounded
// reader.
func TestLoadConfig_Size(t *testing.T) {
	p := filepath.Join(t.TempDir(), "authtime.json")
	require.NoError(t, os.WriteFile(p, make([]byte, MaxConfigSize+10), 0o600))
	_, err := LoadConfig(p)
	require.ErrorContains(t, err, "larger than")
}

// A configuration file that group or others may write is refused.
func TestLoadConfig_Mode(t *testing.T) {
	c := validConfig(t)
	data, err := json.Marshal(c)
	require.NoError(t, err)
	p := filepath.Join(t.TempDir(), "authtime.json")
	require.NoError(t, os.WriteFile(p, data, 0o600))
	require.NoError(t, os.Chmod(p, 0o664))
	_, err = LoadConfig(p)
	require.ErrorContains(t, err, fmt.Sprintf("%#o", 0o664))
}
