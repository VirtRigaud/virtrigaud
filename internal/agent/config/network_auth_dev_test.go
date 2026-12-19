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

package config_test

import (
	"strings"
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/agent/config"
)

// TestStorageConfigNetworkAuthorization: cloudHypervisor.networkAuthorization
// is "required" or "legacy"; absent, it is required (the legacy unauthorised
// path is only ever explicit); a value other than those two, or one without
// a network section, is refused.
func TestStorageConfigNetworkAuthorization(t *testing.T) {
	const net = `"network":{"physnet":"lab","bridge":"br0"}`
	parse := func(section string) (*config.StorageConfig, error) {
		return config.ParseStorageConfig([]byte(withCHCommon(section)))
	}
	for name, tc := range map[string]struct {
		section string
		require bool
	}{
		"default":           {`{"firmware":"/fw",` + net + `}`, true},
		"explicit required": {`{"firmware":"/fw","networkAuthorization":"required",` + net + `}`, true},
		"explicit legacy":   {`{"firmware":"/fw","networkAuthorization":"legacy",` + net + `}`, false},
		"networks list":     {`{"firmware":"/fw","networks":[{"physnet":"lab","bridge":"br0"}]}`, true},
	} {
		sc, err := parse(tc.section)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := sc.CloudHypervisor.RequireNetworkAuthorization(); got != tc.require {
			t.Errorf("%s: require = %v, want %v", name, got, tc.require)
		}
	}
	for name, section := range map[string]string{
		"unknown value":    `{"firmware":"/fw","networkAuthorization":"optional",` + net + `}`,
		"wrong case":       `{"firmware":"/fw","networkAuthorization":"Legacy",` + net + `}`,
		"no network":       `{"firmware":"/fw","networkAuthorization":"legacy"}`,
		"required, no net": `{"firmware":"/fw","networkAuthorization":"required"}`,
	} {
		if _, err := parse(section); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	var none *config.CloudHypervisorConfig
	if none.RequireNetworkAuthorization() {
		t.Error("a nil section requires an authorisation")
	}
}

// withCHCommon is goodStorage with a cloudHypervisor section.
func withCHCommon(section string) string {
	return strings.Replace(goodStorage, `"defaultPool"`, `"cloudHypervisor":`+section+`,"defaultPool"`, 1)
}
