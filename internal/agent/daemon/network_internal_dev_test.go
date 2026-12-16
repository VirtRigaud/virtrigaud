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
	"errors"
	"net"
	"os"
	"slices"
	"testing"

	"github.com/go-logr/logr"

	"github.com/projectbeskar/virtrigaud/internal/agent/config"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/client"
	hsconfig "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/config"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
	"github.com/projectbeskar/virtrigaud/internal/agent/netlife"
)

// fakeNetHelper answers IDENTIFY for the net role and nothing else.
type fakeNetHelper struct {
	identified []role.Role
	idErr      error
}

func (f *fakeNetHelper) Identify(_ context.Context, r role.Role) (*client.Identity, error) {
	f.identified = append(f.identified, r)
	if f.idErr != nil {
		return nil, f.idErr
	}
	return &client.Identity{Role: r.String()}, nil
}

func (f *fakeNetHelper) EnsureTap(context.Context, string, string, uint32, string, net.HardwareAddr, client.TapSegment) (client.TapInfo, error) {
	return client.TapInfo{}, errors.New("not used")
}
func (f *fakeNetHelper) OpenTap(context.Context, string, string) (*os.File, error) {
	return nil, errors.New("not used")
}
func (f *fakeNetHelper) SetTapState(context.Context, string, string, bool) (client.TapInfo, error) {
	return client.TapInfo{}, errors.New("not used")
}
func (f *fakeNetHelper) ActivateTap(context.Context, string, string, client.TapFilter) (client.TapInfo, error) {
	return client.TapInfo{}, errors.New("not used")
}
func (f *fakeNetHelper) ListTapsFiltering(context.Context) ([]client.TapInfo, bool, error) {
	return nil, false, nil
}
func (f *fakeNetHelper) DeleteTap(context.Context, string, string) error {
	return errors.New("not used")
}
func (f *fakeNetHelper) ListTaps(context.Context) ([]client.TapInfo, error) {
	return nil, nil
}

// The network backend is built only for a storage configuration with a
// network section, only on a bridge the helper configuration names too, and
// only after the net role identified.
func TestNewNetBackend(t *testing.T) {
	ctx := context.Background()
	withNet := &config.StorageConfig{CloudHypervisor: &config.CloudHypervisorConfig{
		Network: &config.CloudHypervisorNetwork{Physnet: "dev", Bridge: "vrtgbr0"}}}
	f := &fakeNetHelper{}
	h := &hostHelpers{cfg: &hsconfig.Config{Network: &hsconfig.Network{Bridges: []string{"vrtgbr0"}}}, net: f, log: logr.Discard()}

	if b, _, err := h.newNetBackend(ctx, &config.StorageConfig{CloudHypervisor: &config.CloudHypervisorConfig{}}); b != nil || err != nil {
		t.Fatalf("no network section: %v %v", b, err)
	}
	if len(f.identified) != 0 {
		t.Fatal("the net role was identified without a network section")
	}
	b, physnets, err := h.newNetBackend(ctx, withNet)
	if err != nil || b == nil || len(physnets) != 1 || physnets[0].Name != "dev" || physnets[0].Segment != (netlife.Segment{}) ||
		len(f.identified) != 1 || f.identified[0] != role.Net {
		t.Fatalf("backend %v %v %v, identified %v", b, physnets, err, f.identified)
	}
	other := &hostHelpers{cfg: &hsconfig.Config{Network: &hsconfig.Network{Bridges: []string{"br-other"}}}, net: f, log: logr.Discard()}
	if _, _, err := other.newNetBackend(ctx, withNet); err == nil {
		t.Error("a bridge the helper configuration does not name")
	}
	none := &hostHelpers{cfg: &hsconfig.Config{}, net: f, log: logr.Discard()}
	if _, _, err := none.newNetBackend(ctx, withNet); err == nil {
		t.Error("a helper configuration without a network section")
	}
	bad := &hostHelpers{cfg: h.cfg, net: &fakeNetHelper{idErr: client.ErrConfig}, log: logr.Discard()}
	if _, _, err := bad.newNetBackend(ctx, withNet); !errors.Is(err, client.ErrConfig) {
		t.Errorf("a net role that does not identify: %v", err)
	}
	var nilHelpers *hostHelpers
	if _, _, err := nilHelpers.newNetBackend(ctx, withNet); err == nil {
		t.Error("no host helpers")
	}
}

// An access VLAN and an MTU in the network section become the physical
// network's segment, only when the helper configuration allows the VLAN on
// the bridge.
func TestNewNetBackendSegment(t *testing.T) {
	ctx := context.Background()
	withVLAN := &config.StorageConfig{CloudHypervisor: &config.CloudHypervisorConfig{
		Network: &config.CloudHypervisorNetwork{Physnet: "lab", Bridge: "vrtgbr0", AccessVLAN: 120, MTU: 9000}}}
	allowed := &hsconfig.Network{Bridges: []string{"vrtgbr0"}, AccessVLANs: map[string][]uint16{"vrtgbr0": {120}}}
	h := &hostHelpers{cfg: &hsconfig.Config{Network: allowed}, net: &fakeNetHelper{}, log: logr.Discard()}
	b, physnets, err := h.newNetBackend(ctx, withVLAN)
	seg := netlife.Segment{AccessVLAN: 120, MTU: 9000}
	if err != nil || b == nil || len(physnets) != 1 || physnets[0].Name != "lab" || physnets[0].Segment != seg {
		t.Fatalf("backend %v %+v %v", b, physnets, err)
	}
	if got, ok := b.Segment("lab"); !ok || got != seg {
		t.Fatalf("the backend's segment %+v", got)
	}
	f := &fakeNetHelper{}
	for name, n := range map[string]*hsconfig.Network{
		"no allow-list":    {Bridges: []string{"vrtgbr0"}},
		"another VLAN":     {Bridges: []string{"vrtgbr0"}, AccessVLANs: map[string][]uint16{"vrtgbr0": {130}}},
		"another bridge's": {Bridges: []string{"vrtgbr0", "br1"}, AccessVLANs: map[string][]uint16{"br1": {120}}},
	} {
		h := &hostHelpers{cfg: &hsconfig.Config{Network: n}, net: f, log: logr.Discard()}
		if _, _, err := h.newNetBackend(ctx, withVLAN); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if len(f.identified) != 0 {
		t.Error("the net role was identified for a VLAN the helper does not allow")
	}
}

// A physical network's catalogue access VLANs reach the backend and the
// executor only when the helper configuration allows each on the bridge.
func TestNewNetBackendAccessVLANs(t *testing.T) {
	ctx := context.Background()
	sc := &config.StorageConfig{CloudHypervisor: &config.CloudHypervisorConfig{
		Network: &config.CloudHypervisorNetwork{Physnet: "lab", Bridge: "vrtgbr0", AccessVLANs: []uint16{120, 121}}}}
	allowed := &hsconfig.Network{Bridges: []string{"vrtgbr0"}, AccessVLANs: map[string][]uint16{"vrtgbr0": {120, 121, 122}}}
	h := &hostHelpers{cfg: &hsconfig.Config{Network: allowed}, net: &fakeNetHelper{}, log: logr.Discard()}
	b, physnets, err := h.newNetBackend(ctx, sc)
	if err != nil || b == nil || len(physnets) != 1 || !slices.Equal(physnets[0].AccessVLANs, []uint16{120, 121}) ||
		physnets[0].Segment != (netlife.Segment{}) {
		t.Fatalf("backend %v %+v %v", b, physnets, err)
	}
	f := &fakeNetHelper{}
	h = &hostHelpers{cfg: &hsconfig.Config{Network: &hsconfig.Network{Bridges: []string{"vrtgbr0"},
		AccessVLANs: map[string][]uint16{"vrtgbr0": {120}}}}, net: f, log: logr.Discard()}
	if _, _, err := h.newNetBackend(ctx, sc); err == nil {
		t.Error("a catalogue VLAN the helper does not allow is accepted")
	}
	if len(f.identified) != 0 {
		t.Error("the net role was identified for a VLAN the helper does not allow")
	}
}

// Several physical networks become one backend with each network's bridge
// and segment, sorted by name; one that the helper configuration does not
// allow refuses them all, before the net role is identified.
func TestNewNetBackendSeveralPhysnets(t *testing.T) {
	ctx := context.Background()
	sc := &config.StorageConfig{CloudHypervisor: &config.CloudHypervisorConfig{Networks: []config.CloudHypervisorNetwork{
		{Physnet: "san", Bridge: "vrtgbr1", MTU: 9000},
		{Physnet: "dev", Bridge: "vrtgbr0"},
		{Physnet: "lab", Bridge: "vrtgbr2", AccessVLAN: 120},
	}}}
	allowed := &hsconfig.Network{Bridges: []string{"vrtgbr0", "vrtgbr1", "vrtgbr2"}, AccessVLANs: map[string][]uint16{"vrtgbr2": {120}}}
	h := &hostHelpers{cfg: &hsconfig.Config{Network: allowed}, net: &fakeNetHelper{}, log: logr.Discard()}
	b, physnets, err := h.newNetBackend(ctx, sc)
	if err != nil || b == nil || len(physnets) != 3 {
		t.Fatalf("backend %v %+v %v", b, physnets, err)
	}
	want := []struct {
		name string
		seg  netlife.Segment
	}{{"dev", netlife.Segment{}}, {"lab", netlife.Segment{AccessVLAN: 120}}, {"san", netlife.Segment{MTU: 9000}}}
	for i, w := range want {
		if physnets[i].Name != w.name || physnets[i].Segment != w.seg {
			t.Fatalf("physnet %d = %+v, want %s %+v", i, physnets[i], w.name, w.seg)
		}
		if got, ok := b.Segment(w.name); !ok || got != w.seg {
			t.Fatalf("the backend's segment of %s: %+v", w.name, got)
		}
	}
	f := &fakeNetHelper{}
	for name, n := range map[string]*hsconfig.Network{
		"one bridge not named": {Bridges: []string{"vrtgbr0", "vrtgbr1"}, AccessVLANs: map[string][]uint16{"vrtgbr2": {120}}},
		"one VLAN not allowed": {Bridges: []string{"vrtgbr0", "vrtgbr1", "vrtgbr2"}},
	} {
		h := &hostHelpers{cfg: &hsconfig.Config{Network: n}, net: f, log: logr.Discard()}
		if _, _, err := h.newNetBackend(ctx, sc); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if len(f.identified) != 0 {
		t.Error("the net role was identified for a configuration the helper does not allow")
	}
}
