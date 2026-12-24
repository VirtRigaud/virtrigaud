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

package inventory

import (
	"crypto/sha256"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/server"
	"github.com/projectbeskar/virtrigaud/internal/agent/launcher/artefact"
	"github.com/projectbeskar/virtrigaud/internal/agent/launcher/profile"
)

// TestDevCatalogEntries: a development build's catalog describes Cloud
// Hypervisor as the two files the launcher runs and adds the host helper, the
// launcher and the static qemu-img; only qemu-img is not required. Everything
// else is the release catalog's.
func TestDevCatalogEntries(t *testing.T) {
	want := map[string]struct {
		required bool
		files    []CatalogFile
	}{
		"cloud-hypervisor": {true, []CatalogFile{
			{Name: "cloud-hypervisor", Path: profile.CloudHypervisorPath, Runtime: RuntimeCloudHypervisor, SHA256: profile.CloudHypervisorReleaseSHA256},
			{Name: "CLOUDHV.fd", Path: profile.CloudHypervisorFirmwarePath, Runtime: RuntimeFirmware, SHA256: profile.CloudHypervisorFirmwareSHA256},
		}},
		"virtrigaud-helper":   {true, []CatalogFile{{Name: "vrtg-helper", Path: HelperPath}}},
		"virtrigaud-launcher": {true, []CatalogFile{{Name: "vrtg-launcher", Path: LauncherPath, Runtime: RuntimeLauncher}}},
		"qemu-img":            {false, []CatalogFile{{Name: "qemu-img", Path: QemuImgPath, Runtime: RuntimeQemuImg}}},
	}
	base := map[string]CatalogEntry{}
	for _, e := range baseCatalog() {
		base[e.Name] = e
	}
	found := 0
	for _, e := range DefaultCatalog() {
		w, ok := want[e.Name]
		if !ok {
			if !reflect.DeepEqual(e, base[e.Name]) {
				t.Errorf("%s differs from the release catalog's", e.Name)
			}
			continue
		}
		found++
		if e.Required != w.required || !reflect.DeepEqual(e.Files, w.files) {
			t.Errorf("%s: %+v", e.Name, e)
		}
		for i, f := range e.Files {
			if len(e.OverlayPaths) != len(e.Files) || "/"+e.OverlayPaths[i] != f.Path {
				t.Errorf("%s: overlay paths %v do not cover its files", e.Name, e.OverlayPaths)
			}
		}
		if e.Package != "" || e.ELFNoteFile != "" {
			t.Errorf("%s has a version source that is not a digest", e.Name)
		}
	}
	if found != len(want) || len(DefaultCatalog()) != len(base)+len(want)-1 {
		t.Fatalf("%d of %d development components in a catalog of %d", found, len(want), len(DefaultCatalog()))
	}
	if err := validateCatalog(DefaultCatalog()); err != nil {
		t.Fatal(err)
	}
	if LauncherPath != server.LauncherPath {
		t.Errorf("launcher: catalog %s, helper %s", LauncherPath, server.LauncherPath)
	}
	unit, err := os.ReadFile(filepath.Join("..", "..", "..", "packaging", "systemd", "vrtg-helper-vmm.service"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(unit), "ExecStart="+HelperPath+" ") {
		t.Errorf("the vmm helper unit does not start %s", HelperPath)
	}
}

// TestDevCatalogMatchesTheProfiles: every file a workload profile of the
// launcher runs or opens is a file of the catalog at the same path, and no
// other, with the version in the path and the digest the artefact check pins.
// (The bundle's test ties the modes.)
func TestDevCatalogMatchesTheProfiles(t *testing.T) {
	pins := map[string]string{ // by the profile's build digest name
		profile.CloudHypervisorBuildDigest:         profile.CloudHypervisorReleaseSHA256,
		profile.CloudHypervisorFirmwareBuildDigest: profile.CloudHypervisorFirmwareSHA256,
		profile.QemuImgBuildDigest:                 "", // built, not pinned
	}
	want := map[string]string{} // path to digest
	for _, p := range profile.All() {
		if _, ok := pins[p.Workload.BuildDigest]; !ok || p.TestOnly {
			continue
		}
		want[p.Workload.Path] = pins[p.Workload.BuildDigest]
		for _, a := range p.Assets {
			pin, ok := pins[a.BuildDigest]
			if !ok {
				t.Errorf("%s: asset %s has a digest this test does not know", p.Name, a.Name)
			}
			want[a.Path] = pin
		}
	}
	got := map[string]string{}
	for _, e := range DefaultCatalog() {
		for _, f := range e.Files {
			if f.Runtime != "" && f.Runtime != RuntimeLauncher {
				got[f.Path] = f.SHA256
			}
		}
		switch e.Name {
		case nameHypervisor:
			if e.PinnedVersion != profile.CloudHypervisorVersion || e.Range != "="+profile.CloudHypervisorVersion ||
				!strings.Contains(e.Files[0].Path, "/"+e.PinnedVersion+"/") {
				t.Errorf("version %s in range %s at %s", e.PinnedVersion, e.Range, e.Files[0].Path)
			}
		case nameQemuImg:
			if e.Range != ">="+profile.QemuImgVersion {
				t.Errorf("qemu-img range %s", e.Range)
			}
		}
	}
	if len(want) != 3 || !reflect.DeepEqual(got, want) {
		t.Errorf("catalog %v, profiles %v", got, want)
	}
}

// TestQemuImgManifestParses: the manifest the artefact build writes is a
// valid host-components manifest of the qemu-img component, with the file
// digest the catalog knows.
func TestQemuImgManifestParses(t *testing.T) {
	cat := map[string]*CatalogEntry{}
	for _, e := range DefaultCatalog() {
		cat[e.Name] = &e
	}
	sum := sha256.Sum256([]byte("qemu-img"))
	m := artefact.NewManifest("qemu-img", profile.QemuImgVersion, "qemu-img-"+profile.QemuImgVersion+"-x86_64-static", "qemu-img", sum)
	b, err := m.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	p := parseManifest(b, cat)
	if p.reason != "" || p.component != "qemu-img" || p.decl.version != profile.QemuImgVersion || p.decl.source != artefact.Source {
		t.Fatalf("parsed %+v", p)
	}
	if got := p.decl.fileDigests["qemu-img"]; string(got) != string(sum[:]) {
		t.Fatalf("file digest %x", got)
	}
}
