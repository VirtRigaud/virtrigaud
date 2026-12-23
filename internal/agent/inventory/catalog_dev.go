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

package inventory

import (
	"slices"

	"github.com/projectbeskar/virtrigaud/internal/agent/launcher/profile"
)

// The host paths of the development-only components (the units, the helper
// and the launcher's profile table name the same paths; a test compares).
const (
	// HelperPath is the host helper.
	HelperPath = "/usr/lib/virtrigaud/vrtg-helper"
	// LauncherPath is the workload launcher.
	LauncherPath = "/usr/lib/virtrigaud/vrtg-launcher"
	// QemuImgVersion is the static qemu-img's version.
	QemuImgVersion = profile.QemuImgVersion
	// QemuImgPath is the static qemu-img.
	QemuImgPath = profile.QemuImgPath
)

// Names in the development catalog.
const (
	// nameHypervisor names the component and its binary.
	nameHypervisor = "cloud-hypervisor"
	// nameQemuImg names the component and its binary.
	nameQemuImg = "qemu-img"
)

// devCatalog returns the catalog of a development build: base with Cloud
// Hypervisor described as the two files the launcher runs, and with the host
// helper, the launcher and the static qemu-img added.
//
// Cloud Hypervisor is its binary and its firmware, at the paths the
// launcher's profile compiles in and with the digests it pins; a copy anywhere
// else, such as /usr/bin, is neither looked at nor a reason to be ready. The
// launcher needs both files, so the firmware is a file of the component. The
// programs are mode 0711 and the agent cannot read them: the helper checks and
// hashes them.
//
// All but qemu-img are required: without one of them no VM starts. qemu-img
// serves the conversion of images only; a host without it omits it.
func devCatalog(base []CatalogEntry) []CatalogEntry {
	out := slices.DeleteFunc(base, func(e CatalogEntry) bool { return e.Name == nameHypervisor })
	return append(out,
		CatalogEntry{
			Name: nameHypervisor, Required: true, Range: "=" + profile.CloudHypervisorVersion,
			PinnedVersion: profile.CloudHypervisorVersion, PinnedVersionFile: nameHypervisor,
			Files: []CatalogFile{
				{Name: nameHypervisor, Path: profile.CloudHypervisorPath, Runtime: RuntimeCloudHypervisor, SHA256: profile.CloudHypervisorReleaseSHA256},
				{Name: "CLOUDHV.fd", Path: profile.CloudHypervisorFirmwarePath, Runtime: RuntimeFirmware, SHA256: profile.CloudHypervisorFirmwareSHA256},
			},
			OverlayPaths: []string{profile.CloudHypervisorPath[1:], profile.CloudHypervisorFirmwarePath[1:]},
		},
		CatalogEntry{
			Name: "virtrigaud-helper", Required: true, Range: ">=0.0.0", AttestedVersion: true,
			Files:        []CatalogFile{{Name: "vrtg-helper", Path: HelperPath}},
			OverlayPaths: []string{HelperPath[1:]},
		},
		CatalogEntry{
			Name: "virtrigaud-launcher", Required: true, Range: ">=0.0.0", AttestedVersion: true,
			Files:        []CatalogFile{{Name: "vrtg-launcher", Path: LauncherPath, Runtime: RuntimeLauncher}},
			OverlayPaths: []string{LauncherPath[1:]},
		},
		CatalogEntry{
			Name: nameQemuImg, Range: ">=" + QemuImgVersion, AttestedVersion: true,
			Files:        []CatalogFile{{Name: nameQemuImg, Path: QemuImgPath, Runtime: RuntimeQemuImg}},
			OverlayPaths: []string{QemuImgPath[1:]},
		},
	)
}
