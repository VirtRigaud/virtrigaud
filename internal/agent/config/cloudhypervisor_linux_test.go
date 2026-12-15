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

package config_test

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/agent/config"
	chexec "github.com/projectbeskar/virtrigaud/internal/agent/executor/cloudhypervisor"
)

func withCH(section string) string {
	return strings.Replace(goodStorage, `"defaultPool"`, `"cloudHypervisor":`+section+`,"defaultPool"`, 1)
}

// The cloudhypervisor executor needs the storage configuration, the host
// helpers in storage mode (its VMMs start through them, and its fence is the
// real one) and the configuration's cloudHypervisor section.
func TestCloudHypervisorExecutorConfig(t *testing.T) {
	dir := t.TempDir()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	runtime, err := os.MkdirTemp(home, ".chcfg")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(runtime) })
	good := filepath.Join(dir, "storage.json")
	if err := os.WriteFile(good, []byte(withCH(`{"firmware":"/etc/passwd","runtimeDir":"`+runtime+`","maxVCPUs":4}`)), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, args := range map[string][]string{
		"no storage config": {"--executor=cloudhypervisor", "--dev-host-helper=storage"},
		"no host helpers":   {"--executor=cloudhypervisor", "--dev-storage-config=" + good},
		"identify only":     {"--executor=cloudhypervisor", "--dev-storage-config=" + good, "--dev-host-helper=identify"},
	} {
		if err := parse(t, args...).Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	c := parse(t, "--executor=cloudhypervisor", "--dev-storage-config="+good, "--dev-host-helper=storage", "--state-dir="+dir)
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	e, err := c.NewExecutor()
	if err != nil {
		t.Fatal(err)
	}
	ex, ok := e.(*chexec.Executor)
	if !ok {
		t.Fatalf("executor = %T", e)
	}
	if _, err := os.Stat(filepath.Join(dir, config.CloudHypervisorExecutorDirName, "uids")); err != nil {
		t.Errorf("the executor's directory: %v", err)
	}
	if _, err := ex.Describe(t.Context(), "vm-a"); err == nil {
		t.Error("an executor without its VMM answers")
	}

	// Without the section the executor is refused.
	plain := filepath.Join(dir, "plain.json")
	if err := os.WriteFile(plain, []byte(goodStorage), 0o600); err != nil {
		t.Fatal(err)
	}
	c = parse(t, "--executor=cloudhypervisor", "--dev-storage-config="+plain, "--dev-host-helper=storage", "--state-dir="+dir)
	if _, err := c.NewExecutor(); err == nil {
		t.Error("no cloudHypervisor section: accepted")
	}
}

func TestCloudHypervisorSection(t *testing.T) {
	sc, err := config.ParseStorageConfig([]byte(withCH(`{"firmware":"/fw.bin"}`)))
	if err != nil || sc.CloudHypervisor == nil || sc.CloudHypervisor.Firmware != "/fw.bin" {
		t.Fatalf("%+v %v", sc, err)
	}
	for name, sec := range map[string]string{
		"no firmware":       `{}`,
		"relative firmware": `{"firmware":"fw.bin"}`,
		"unclean runtime":   `{"firmware":"/fw.bin","runtimeDir":"/run/../x"}`,
		"serial too large":  `{"firmware":"/fw.bin","serialMaxBytes":1099511627776}`,
		"negative serial":   `{"firmware":"/fw.bin","serialMaxBytes":-1}`,
		"unknown member":    `{"firmware":"/fw.bin","net":true}`,
	} {
		if _, err := config.ParseStorageConfig([]byte(withCH(sec))); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// The network section names a physical network and its bridge; anything
// else is refused.
func TestCloudHypervisorNetworkSection(t *testing.T) {
	sc, err := config.ParseStorageConfig([]byte(withCH(`{"firmware":"/fw.bin","network":{"physnet":"dev","bridge":"vrtgbr0"}}`)))
	if err != nil || sc.CloudHypervisor.Network == nil || sc.CloudHypervisor.Network.Physnet != "dev" || sc.CloudHypervisor.Network.Bridge != "vrtgbr0" {
		t.Fatalf("%+v %v", sc, err)
	}
	for name, sec := range map[string]string{
		"no physnet":     `{"firmware":"/fw.bin","network":{"bridge":"br0"}}`,
		"no bridge":      `{"firmware":"/fw.bin","network":{"physnet":"dev"}}`,
		"bad physnet":    `{"firmware":"/fw.bin","network":{"physnet":"Dev Net","bridge":"br0"}}`,
		"bad bridge":     `{"firmware":"/fw.bin","network":{"physnet":"dev","bridge":"br/0"}}`,
		"long bridge":    `{"firmware":"/fw.bin","network":{"physnet":"dev","bridge":"abcdefghijklmnop"}}`,
		"unknown member": `{"firmware":"/fw.bin","network":{"physnet":"dev","bridge":"br0","trunk":[5]}}`,
		"VLAN 4095":      `{"firmware":"/fw.bin","network":{"physnet":"dev","bridge":"br0","accessVLAN":4095}}`,
		"VLAN negative":  `{"firmware":"/fw.bin","network":{"physnet":"dev","bridge":"br0","accessVLAN":-1}}`,
		"MTU too small":  `{"firmware":"/fw.bin","network":{"physnet":"dev","bridge":"br0","mtu":1279}}`,
		"MTU too large":  `{"firmware":"/fw.bin","network":{"physnet":"dev","bridge":"br0","mtu":9217}}`,
	} {
		if _, err := config.ParseStorageConfig([]byte(withCH(sec))); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// The network section may name the physical network's access VLAN and MTU.
func TestCloudHypervisorNetworkSegment(t *testing.T) {
	sc, err := config.ParseStorageConfig([]byte(withCH(`{"firmware":"/fw.bin","network":{"physnet":"lab","bridge":"vrtgbr0","accessVLAN":120,"mtu":9000}}`)))
	if err != nil || sc.CloudHypervisor.Network.AccessVLAN != 120 || sc.CloudHypervisor.Network.MTU != 9000 {
		t.Fatalf("%+v %v", sc, err)
	}
	for _, sec := range []string{
		`{"firmware":"/fw.bin","network":{"physnet":"lab","bridge":"vrtgbr0","accessVLAN":4094,"mtu":1280}}`,
		`{"firmware":"/fw.bin","network":{"physnet":"lab","bridge":"vrtgbr0","accessVLAN":1,"mtu":9216}}`,
	} {
		if _, err := config.ParseStorageConfig([]byte(withCH(sec))); err != nil {
			t.Errorf("%s: %v", sec, err)
		}
	}
}

// The networks section names several physical networks, each on its own
// bridge; it excludes the network section, and is bounded.
func TestCloudHypervisorNetworksSection(t *testing.T) {
	sc, err := config.ParseStorageConfig([]byte(withCH(`{"firmware":"/fw.bin","networks":[` +
		`{"physnet":"dev","bridge":"vrtgbr0"},{"physnet":"san","bridge":"vrtgbr1","mtu":9000},` +
		`{"physnet":"lab","bridge":"vrtgbr2","accessVLAN":120}]}`)))
	if err != nil {
		t.Fatal(err)
	}
	got := sc.CloudHypervisor.PhysicalNetworks()
	if len(got) != 3 || got[0].Physnet != "dev" || got[1].MTU != 9000 || got[2].AccessVLAN != 120 || got[2].Bridge != "vrtgbr2" {
		t.Fatalf("%+v", got)
	}
	one, err := config.ParseStorageConfig([]byte(withCH(`{"firmware":"/fw.bin","network":{"physnet":"dev","bridge":"vrtgbr0"}}`)))
	if err != nil || len(one.CloudHypervisor.PhysicalNetworks()) != 1 || one.CloudHypervisor.PhysicalNetworks()[0].Physnet != "dev" {
		t.Fatalf("the network section is one physical network: %+v %v", one, err)
	}
	var nine []string
	for i := range config.MaxPhysnets + 1 {
		nine = append(nine, fmt.Sprintf(`{"physnet":"p%d","bridge":"br%d"}`, i, i))
	}
	for name, sec := range map[string]string{
		"both":             `{"firmware":"/fw.bin","network":{"physnet":"dev","bridge":"br0"},"networks":[{"physnet":"san","bridge":"br1"}]}`,
		"empty":            `{"firmware":"/fw.bin","networks":[]}`,
		"too many":         `{"firmware":"/fw.bin","networks":[` + strings.Join(nine, ",") + `]}`,
		"physnet twice":    `{"firmware":"/fw.bin","networks":[{"physnet":"dev","bridge":"br0"},{"physnet":"dev","bridge":"br1"}]}`,
		"bridge twice":     `{"firmware":"/fw.bin","networks":[{"physnet":"dev","bridge":"br0"},{"physnet":"san","bridge":"br0"}]}`,
		"bad entry":        `{"firmware":"/fw.bin","networks":[{"physnet":"dev","bridge":"br0"},{"physnet":"San","bridge":"br1"}]}`,
		"entry VLAN 4095":  `{"firmware":"/fw.bin","networks":[{"physnet":"dev","bridge":"br0"},{"physnet":"san","bridge":"br1","accessVLAN":4095}]}`,
		"entry MTU small":  `{"firmware":"/fw.bin","networks":[{"physnet":"dev","bridge":"br0","mtu":576}]}`,
		"entry unknown":    `{"firmware":"/fw.bin","networks":[{"physnet":"dev","bridge":"br0","trunk":true}]}`,
		"entry no bridge":  `{"firmware":"/fw.bin","networks":[{"physnet":"dev"}]}`,
		"entry no physnet": `{"firmware":"/fw.bin","networks":[{"bridge":"br0"}]}`,
	} {
		if _, err := config.ParseStorageConfig([]byte(withCH(sec))); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// A physical network may name the VLANs authorised NICs may be access ports
// of (accessVLANs): 1 to 4094, each once, at most 256; with accessVLAN they
// are the VLANs permitted, ascending.
func TestCloudHypervisorNetworkAccessVLANs(t *testing.T) {
	sc, err := config.ParseStorageConfig([]byte(withCH(`{"firmware":"/fw.bin","networks":[` +
		`{"physnet":"dev","bridge":"vrtgbr0"},{"physnet":"lab","bridge":"vrtgbr1","accessVLAN":120,"accessVLANs":[130,121]}]}`)))
	if err != nil {
		t.Fatal(err)
	}
	got := sc.CloudHypervisor.PhysicalNetworks()
	if got[0].FiltersVLANs() || len(got[0].PermittedVLANs()) != 0 {
		t.Errorf("an untagged physical network permits no VLAN: %+v", got[0])
	}
	if !got[1].FiltersVLANs() || !slices.Equal(got[1].PermittedVLANs(), []uint16{120, 121, 130}) {
		t.Errorf("permitted VLANs: %v", got[1].PermittedVLANs())
	}
	only, err := config.ParseStorageConfig([]byte(withCH(`{"firmware":"/fw.bin","network":{"physnet":"lab","bridge":"br0","accessVLANs":[4094,1]}}`)))
	if err != nil || !only.CloudHypervisor.Network.FiltersVLANs() || !slices.Equal(only.CloudHypervisor.Network.PermittedVLANs(), []uint16{1, 4094}) {
		t.Fatalf("%+v %v", only, err)
	}
	var many []string
	for i := range config.MaxPhysnetAccessVLANs + 1 {
		many = append(many, strconv.Itoa(i+1))
	}
	for name, sec := range map[string]string{
		"VLAN 0":    `{"firmware":"/fw.bin","network":{"physnet":"dev","bridge":"br0","accessVLANs":[0]}}`,
		"VLAN 4095": `{"firmware":"/fw.bin","network":{"physnet":"dev","bridge":"br0","accessVLANs":[4095]}}`,
		"repeated":  `{"firmware":"/fw.bin","network":{"physnet":"dev","bridge":"br0","accessVLANs":[120,120]}}`,
		"negative":  `{"firmware":"/fw.bin","network":{"physnet":"dev","bridge":"br0","accessVLANs":[-1]}}`,
		"too many":  `{"firmware":"/fw.bin","network":{"physnet":"dev","bridge":"br0","accessVLANs":[` + strings.Join(many, ",") + `]}}`,
		"entry":     `{"firmware":"/fw.bin","networks":[{"physnet":"dev","bridge":"br0"},{"physnet":"san","bridge":"br1","accessVLANs":[5000]}]}`,
	} {
		if _, err := config.ParseStorageConfig([]byte(withCH(sec))); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
