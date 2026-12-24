//go:build !virtrigaud_dev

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
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestReleaseCatalogIsPinned: a release build's catalog is exactly this one.
// The development build's components, its runtime files, compiled digests and
// attested versions are not in it, and no entry needs the host helper.
func TestReleaseCatalogIsPinned(t *testing.T) {
	assert.Equal(t, []CatalogEntry{
		{
			Name: "cloud-hypervisor", Required: true, Range: ">=1.0.0", Package: "cloud-hypervisor", ELFNoteFile: "cloud-hypervisor",
			Files: []CatalogFile{
				{Name: "cloud-hypervisor", Path: "/usr/bin/cloud-hypervisor"},
				{Name: "ch-remote", Path: "/usr/bin/ch-remote", Optional: true},
			},
			OverlayPaths: []string{"usr/bin/cloud-hypervisor", "usr/bin/ch-remote"},
		},
		{
			Name: "guest-kernel", Range: ">=0.0.0",
			Files:        []CatalogFile{{Name: "vmlinux", Path: "/usr/share/virtrigaud/guest-kernel/vmlinux"}},
			OverlayPaths: []string{"usr/share/virtrigaud/guest-kernel/vmlinux"},
		},
		{
			Name: "hypervisor-firmware", Range: ">=0.0.0",
			Files:        []CatalogFile{{Name: "hypervisor-fw", Path: "/usr/share/virtrigaud/firmware/hypervisor-fw"}},
			OverlayPaths: []string{"usr/share/virtrigaud/firmware/hypervisor-fw"},
		},
		{
			Name: "virtrigaud-agent", Required: true, Range: ">=0.0.0", SelfVersion: true,
			Files: []CatalogFile{{Name: "vrtg-agent", Self: true}},
		},
	}, DefaultCatalog())
}
