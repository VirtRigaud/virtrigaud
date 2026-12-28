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
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"sort"
)

// The system extension image has the files of the tarball, but for the
// manifests, which name the image, and SHA256SUMS, which follows them, and one
// file more: the extension-release file.
const (
	// extensionName is the extension's name. systemd-sysext takes it from the
	// image's file name and requires the extension-release file of that name.
	extensionName = "virtrigaud-host-dev"
	// ImageName is the file name the image must be installed under, in a system
	// extension directory. The manifests name it, so the agent reports every
	// component missing when the image has another name. They cannot declare its
	// digest: they are in it.
	ImageName = extensionName + ".raw"

	extensionReleasePath = "usr/lib/extension-release.d/extension-release." + extensionName
)

// extensionRelease is the content of the extension-release file: any
// distribution (the programs are static), x86-64 only. The version describes
// the image, not a component.
//
// EXTENSION_RELOAD_MANAGER makes systemd-sysext reload the service manager
// after it merges the image (systemd 255 and later; older versions ignore it).
// At boot the manager computes its start transaction before the merge, so
// without the reload it never reads the drop-in that starts the image's units,
// and no VM would be stopped gracefully at the next shutdown.
func extensionRelease(info Info) []byte {
	return fmt.Appendf(nil, "ID=_any\nARCHITECTURE=x86-64\nEXTENSION_RELOAD_MANAGER=1\nSYSEXT_VERSION_ID=%s\n", info.Version)
}

// entries returns every entry of a form's tarball, or of its image, sorted by
// path. An image is a file system, so it has an entry for each directory.
func entries(form Form, image bool) []entry {
	es := layout(form)
	if !image {
		return es
	}
	es = append(es, entry{extensionReleasePath, kindExtension, modeData, ""})
	have := map[string]bool{}
	for _, e := range es {
		have[e.path] = true
	}
	for _, e := range es {
		for d := path.Dir(e.path); d != "." && !have[d]; d = path.Dir(d) {
			have[d] = true
			es = append(es, entry{path: d, kind: kindDir, mode: modeDir})
		}
	}
	sort.Slice(es, func(i, j int) bool { return es[i].path < es[j].path })
	return es
}

// imageTime is the time in the superblock of an image readImage accepted,
// which is that of every entry.
func imageTime(img []byte) int64 { return int64(binary.LittleEndian.Uint32(img[8:])) }

// Stage writes the tree of the verified bundle's system extension image into
// dir, which must not exist, for hack/host-sysext.sh: the bundle of a tarball
// gives the tree its image is made from, that of an image its own tree. The
// files belong to the caller; mksquashfs records root.
func (b *Bundle) Stage(dir string, pins Pins) error {
	files := maps.Clone(b.files)
	if err := addManifests(files, b.files, pins, b.Info, ImageName); err != nil {
		return err
	}
	es := entries(b.Info.Form, true)
	files[extensionReleasePath] = extensionRelease(b.Info)
	files[sumsPath] = renderSums(es, files)
	if err := os.Mkdir(dir, 0o700); err != nil {
		return err
	}
	for _, e := range es { // a directory sorts before what is in it
		name := filepath.Join(dir, filepath.FromSlash(e.path))
		if err := stageEntry(name, e, files[e.path]); err != nil {
			return fmt.Errorf("stage %s: %w", e.path, err)
		}
	}
	return nil
}

// stageEntry creates one entry with its exact mode, whatever the umask.
func stageEntry(name string, e entry, data []byte) error {
	if e.kind == kindDir {
		return errors.Join(os.Mkdir(name, fs.ModePerm&e.mode), os.Chmod(name, e.mode)) // #nosec G302 -- a directory of the image, 0755
	}
	f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) // #nosec G304 -- a fixed name below the caller's directory
	if err != nil {
		return err
	}
	_, werr := f.Write(data)
	return errors.Join(werr, f.Chmod(e.mode), f.Close())
}
