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
)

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
