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

package daemon

import (
	"context"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"

	"github.com/projectbeskar/virtrigaud/internal/agent/config"
	chexec "github.com/projectbeskar/virtrigaud/internal/agent/executor/cloudhypervisor"
	hsconfig "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/config"
	"github.com/projectbeskar/virtrigaud/internal/agent/netlife"
)

// requireProbe is a storage executor that records what the agent tells it
// about network authorisations.
type requireProbe struct {
	storageExecutor
	require   *bool
	attached  bool
	unauthVMs int
}

func (p *requireProbe) SetRequireNetworkAuthorization(r bool) { p.require = &r }
func (p *requireProbe) AttachNetworks(chexec.Network, []chexec.Physnet) error {
	p.attached = true
	return nil
}
func (p *requireProbe) ReconcileNetwork(context.Context) (netlife.Report, error) {
	return netlife.Report{}, nil
}
func (p *requireProbe) UnauthorizedNICVMs() (int, error) { return p.unauthVMs, nil }

// A storage configuration that does not choose networkAuthorization yields
// "required" on both the server's options (admission) and the executor; only
// an explicit "legacy" lifts it. A host with no network section requires
// nothing.
func TestRequireNetworkAuthDefaultReachesServerAndExecutor(t *testing.T) {
	const net = `"network":{"physnet":"dev","bridge":"vrtgbr0"}`
	const base = `{"pools":[{"name":"pool-a","path":"/srv/pool-a"}],"defaultPool":"pool-a","vmUIDBase":200000,"vmUIDCount":1000,` +
		`"cloudHypervisor":{"firmware":"/fw",`
	for name, tc := range map[string]struct {
		cfg  string
		want bool
	}{
		"default":  {base + net + `}}`, true},
		"required": {base + `"networkAuthorization":"required",` + net + `}}`, true},
		"legacy":   {base + `"networkAuthorization":"legacy",` + net + `}}`, false},
	} {
		sc, err := config.ParseStorageConfig([]byte(tc.cfg))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		probe := &requireProbe{}
		h := &hostHelpers{cfg: &hsconfig.Config{Network: &hsconfig.Network{Bridges: []string{"vrtgbr0"}}}, net: &fakeNetHelper{}, log: logr.Discard()}
		s := &agentStorage{sc: sc, exec: probe, helpers: h}
		// The value the server's options carry (daemon.go) ...
		if got := s.requireNetworkAuth(); got != tc.want {
			t.Errorf("%s: server option = %v, want %v", name, got, tc.want)
		}
		// ... and the one the executor is given when the network is attached.
		if err := s.attachNetwork(context.Background(), logr.Discard()); err != nil {
			t.Fatalf("%s: attach: %v", name, err)
		}
		if !probe.attached || probe.require == nil || *probe.require != tc.want {
			t.Errorf("%s: executor setting = %v, want %v", name, probe.require, tc.want)
		}
	}
	none := &agentStorage{sc: &config.StorageConfig{CloudHypervisor: &config.CloudHypervisorConfig{Firmware: "/fw"}}}
	if none.requireNetworkAuth() {
		t.Error("a host without a network section requires an authorisation")
	}
}

// With authorisations required, the agent logs a warning at start naming how
// many VMs already have a NIC without one; it logs nothing when there are
// none, or when legacy is chosen.
func TestWarnUnauthorizedNICs(t *testing.T) {
	var lines []string
	log := funcr.New(func(prefix, args string) { lines = append(lines, prefix+args) }, funcr.Options{Verbosity: 1})
	net := &config.CloudHypervisorNetwork{Physnet: "dev", Bridge: "vrtgbr0"}
	req := &agentStorage{sc: &config.StorageConfig{CloudHypervisor: &config.CloudHypervisorConfig{Network: net}}}
	req.warnUnauthorizedNICs(&requireProbe{unauthVMs: 0}, log)
	if len(lines) != 0 {
		t.Fatalf("no VMs: %v", lines)
	}
	req.warnUnauthorizedNICs(&requireProbe{unauthVMs: 3}, log)
	if len(lines) != 1 || !strings.Contains(lines[0], "WARNING") || !strings.Contains(lines[0], `"vms"=3`) {
		t.Fatalf("three VMs: %v", lines)
	}
	legacy := &agentStorage{sc: &config.StorageConfig{CloudHypervisor: &config.CloudHypervisorConfig{Network: net,
		NetworkAuthorization: config.NetworkAuthorizationLegacy}}}
	legacy.warnUnauthorizedNICs(&requireProbe{unauthVMs: 3}, log)
	if len(lines) != 1 {
		t.Fatalf("legacy logged: %v", lines)
	}
}
