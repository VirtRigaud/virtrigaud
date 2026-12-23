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

package hostbundle

import (
	"path"
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/server"
	"github.com/projectbeskar/virtrigaud/internal/agent/inventory"
	"github.com/projectbeskar/virtrigaud/internal/agent/launcher/artefact"
)

// The bundle installs the files the inventory asks the helper about at the
// catalog's paths, with the modes the launcher and the helper require.
func TestRuntimeFilesMatchTheCatalog(t *testing.T) {
	want := map[inventory.RuntimeFile]entry{
		inventory.RuntimeLauncher:        {mode: modeProgram, kind: kindLauncher},
		inventory.RuntimeCloudHypervisor: {mode: artefact.WorkloadMode, kind: kindUpstreamELF},
		inventory.RuntimeFirmware:        {mode: artefact.FirmwareMode, kind: kindUpstreamData},
	}
	installed := map[string]entry{}
	for _, e := range layout(FormWithUpstream) {
		installed["/"+e.path] = e
	}
	found := 0
	for _, c := range inventory.DefaultCatalog() {
		for _, f := range c.Files {
			w, ok := want[f.Runtime]
			if !ok {
				continue
			}
			found++
			if e := installed[f.Path]; e.mode != w.mode || e.kind != w.kind {
				t.Errorf("%s: the bundle has %+v at %s", f.Runtime, e, f.Path)
			}
		}
	}
	if found != len(want) {
		t.Errorf("%d of %d runtime files in the catalog", found, len(want))
	}
}

// The manifests name components of the agent's inventory catalog and the
// files the catalog hashes, at the paths the bundle installs, so a host's
// report never holds an unknown component because of the bundle.
func TestManifestsMatchTheCatalog(t *testing.T) {
	if "/"+manifestDir != inventory.ReadOnlyManifestDir {
		t.Errorf("manifests are in /%s, the agent reads %s", manifestDir, inventory.ReadOnlyManifestDir)
	}
	if "/"+launcherPath != server.LauncherPath {
		t.Errorf("the launcher is /%s, the helper starts %s", launcherPath, server.LauncherPath)
	}
	catalog := map[string]inventory.CatalogEntry{}
	for _, e := range inventory.DefaultCatalog() {
		catalog[e.Name] = e
	}
	for _, c := range components {
		e, ok := catalog[c.name]
		if !ok || len(e.Files) != 1 || e.Files[0].Name != path.Base(c.path) {
			t.Errorf("component %s (%s): catalog entry %+v", c.name, c.path, e)
			continue
		}
		if f := e.Files[0]; !f.Self && f.Path != "/"+c.path {
			t.Errorf("component %s is /%s, the catalog looks for %s", c.name, c.path, f.Path)
		}
	}
}
