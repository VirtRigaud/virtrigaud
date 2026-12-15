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

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/go-logr/logr/funcr"

	"github.com/projectbeskar/virtrigaud/internal/agent/netfilter"
	"github.com/projectbeskar/virtrigaud/internal/agent/netfilter/nfttest"
)

// probeBackend starts a backend over an nft stand-in listing as version,
// after prepare changes the fakes.
func probeBackend(t *testing.T, version string, prepare func(*fakeNet, *fakeNft)) (*netBackend, *fakeNet, *fakeNft) {
	t.Helper()
	f := newFakeNet()
	nft := &fakeNft{nf: nfttest.New(), net: f}
	nft.nf.Version = version
	if prepare != nil {
		prepare(f, nft)
	}
	b := &netBackend{cfg: netCfg(t), ops: f}
	b.initFilters(nft)
	return b, f, nft
}

// TestFilterStartCheckLogsSuccess: a start check that passes says so once,
// with the nft version and whether devices came from the text listing; one
// that fails does not.
func TestFilterStartCheckLogsSuccess(t *testing.T) {
	for _, c := range []struct {
		version string
		fail    bool
		want    string
	}{
		{nfttest.V109, false, `"nft_version":"1.0.9","devices_from_text_listing":true`},
		{nfttest.V117, false, `"nft_version":"1.1.7","devices_from_text_listing":false`},
		{nfttest.V109, true, ""},
	} {
		var lines []string
		f := newFakeNet()
		nft := &fakeNft{nf: nfttest.New(), net: f}
		nft.nf.Version = c.version
		if c.fail {
			nft.nf.FailListText = errors.New("nft: list failed")
		}
		b := &netBackend{cfg: netCfg(t), ops: f,
			log: funcr.NewJSON(func(obj string) { lines = append(lines, obj) }, funcr.Options{})}
		b.initFilters(nft)
		passed := 0
		for _, l := range lines {
			if strings.Contains(l, "filter start check passed") {
				passed++
				if !strings.Contains(l, c.want) {
					t.Errorf("%s: %s", c.version, l)
				}
			}
		}
		if want := map[bool]int{false: 1, true: 0}[c.fail]; passed != want {
			t.Errorf("%s fail=%v: %d success lines, want %d", c.version, c.fail, passed, want)
		}
	}
}

// noProbeLeft checks that the start check left neither its TAP nor any of
// its filter's objects.
func noProbeLeft(t *testing.T, f *fakeNet, nft *fakeNft) {
	t.Helper()
	if _, ok := f.ls[netfilter.ProbeDevice]; ok {
		t.Error("the probe TAP was left")
	}
	l, err := nft.nf.List(netfilter.Family, netfilter.Table)
	if err != nil {
		t.Fatal(err)
	}
	p, err := netfilter.Objects(l)
	if err != nil {
		t.Fatal(err)
	}
	if p[netfilter.ProbeDevice].Any() {
		t.Errorf("the probe filter's objects were left: %+v", p[netfilter.ProbeDevice])
	}
}

// TestFilterStartCheckInstallsOnProbeTap: the start check makes a
// throwaway TAP, installs every kind of filter on it in the helper's table
// and reads each back, under nft 1.0.9 (the device from the text listing)
// and 1.1.7 (from the JSON one); then it deletes the TAP and the objects,
// and the helper filters.
func TestFilterStartCheckInstallsOnProbeTap(t *testing.T) {
	for _, v := range []string{nfttest.V109, nfttest.V117} {
		t.Run(v, func(t *testing.T) {
			b, f, nft := probeBackend(t, v, nil)
			if !b.filtering() {
				t.Fatal("the helper does not filter")
			}
			if !slices.Contains(f.writes, "create "+netfilter.ProbeDevice) {
				t.Errorf("no probe TAP was made: %v", f.writes)
			}
			installs := 0
			for _, s := range nft.nf.Scripts {
				if strings.Contains(s, `hook ingress device "`+netfilter.ProbeDevice+`"`) {
					installs++
				}
			}
			if want := len(netfilter.ProbeSpecs()); installs != want {
				t.Errorf("%d probe filters installed, want %d", installs, want)
			}
			if (nft.texts > 0) != (v == nfttest.V109) {
				t.Errorf("nft %s: %d text listings", v, nft.texts)
			}
			noProbeLeft(t, f, nft)
			o := b.list()
			if !o.list.GetFiltering() {
				t.Error("TAP_LIST says the helper does not filter")
			}
		})
	}
}

// TestFilterStartCheckFailsWhenReadBackCannotJudge: an nft whose listings
// do not establish a base chain's device (the text listing fails, or names
// another device than the JSON one would) fails the start check: the helper
// filters nothing and TAP_LIST says so, so the host reports no
// anti-spoofing capability rather than refusing every filtered TAP later.
// The probe TAP is deleted all the same.
func TestFilterStartCheckFailsWhenReadBackCannotJudge(t *testing.T) {
	for name, prep := range map[string]func(*fakeNet, *fakeNft){
		"text listing fails": func(_ *fakeNet, n *fakeNft) { n.nf.FailListText = errors.New("nft: list failed") },
		"text names another device": func(_ *fakeNet, n *fakeNft) {
			n.nf.TextDevices = map[string][]string{netfilter.ChainName(netfilter.ProbeDevice): {"vrbbbbbbbbbbbbb"}}
		},
		"text names two devices": func(_ *fakeNet, n *fakeNft) {
			n.nf.TextDevices = map[string][]string{netfilter.ChainName(netfilter.ProbeDevice): {netfilter.ProbeDevice, "vrbbbbbbbbbbbbb"}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			b, f, _ := probeBackend(t, nfttest.V109, prep)
			if b.filtering() {
				t.Fatal("the helper filters with an nft whose read-back it cannot judge")
			}
			if o := b.list(); o.list.GetFiltering() {
				t.Error("TAP_LIST says the helper filters")
			}
			if _, ok := f.ls[netfilter.ProbeDevice]; ok {
				t.Error("the probe TAP was left")
			}
		})
	}
}

// TestFilterStartCheckProbeTapCleanup: a probe TAP and filter left by a
// helper that stopped during its check are deleted at the next start; a
// device of the probe's name that is not such a TAP (stamped, up, on a
// bridge, or not a TAP) is never touched and fails the check.
func TestFilterStartCheckProbeTapCleanup(t *testing.T) {
	left := func(f *fakeNet, n *fakeNft) {
		if err := f.createTap(netfilter.ProbeDevice); err != nil {
			t.Fatal(err)
		}
		n.sync()
		for _, script := range []string{"add table netdev vrtg\n", applyScript(t, netfilter.ProbeSpecs()[1])} {
			if err := n.nf.Run(script, false); err != nil {
				t.Fatal(err)
			}
		}
	}
	b, f, nft := probeBackend(t, nfttest.V109, left)
	if !b.filtering() {
		t.Fatal("a left probe TAP failed the check")
	}
	noProbeLeft(t, f, nft)

	for name, change := range map[string]func(l *link){
		"stamped":      func(l *link) { l.Alias = "x" },
		"up":           func(l *link) { l.Up = true },
		"on a bridge":  func(l *link) { l.Master = 2 },
		"not a TAP":    func(l *link) { l.Kind = "dummy" },
		"other owner":  func(l *link) { l.Tun.Owner++ },
		"no vnet hdr":  func(l *link) { l.Tun.VnetHdr = false },
		"multi-queue":  func(l *link) { l.Tun.MultiQueue = true },
		"not persist":  func(l *link) { l.Tun.Persist = false },
		"has a group":  func(l *link) { l.Tun.HasGroup = true },
		"packet infos": func(l *link) { l.Tun.PI = true },
	} {
		t.Run(name, func(t *testing.T) {
			b, f, _ := probeBackend(t, nfttest.V109, func(f *fakeNet, _ *fakeNft) {
				if err := f.createTap(netfilter.ProbeDevice); err != nil {
					t.Fatal(err)
				}
				change(f.ls[netfilter.ProbeDevice])
			})
			if b.filtering() {
				t.Error("the check passed over a device it does not own")
			}
			if _, ok := f.ls[netfilter.ProbeDevice]; !ok {
				t.Error("a device the helper does not own was deleted")
			}
		})
	}
}

// TestProbeTapNotListed: the probe TAP is never an agent TAP.
func TestProbeTapNotListed(t *testing.T) {
	f := newFakeNet()
	if err := f.createTap(netfilter.ProbeDevice); err != nil {
		t.Fatal(err)
	}
	if isAgentTap(*f.ls[netfilter.ProbeDevice]) {
		t.Error("the probe TAP is an agent TAP")
	}
}

func applyScript(t *testing.T, s netfilter.Spec) string {
	t.Helper()
	script, err := netfilter.Apply(s)
	if err != nil {
		t.Fatal(err)
	}
	return script
}
