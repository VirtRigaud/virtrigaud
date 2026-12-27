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
	"encoding/json"
	"errors"
	"fmt"
	"path"

	"github.com/projectbeskar/virtrigaud/internal/agent/launcher/artefact"
	"github.com/projectbeskar/virtrigaud/internal/hostinventory"
)

// ErrAllowList means a bundle gives no complete allow-list.
var ErrAllowList = errors.New("no complete component allow-list")

// The manager's allow-list file (package hostinventory).
type (
	allowList struct {
		Version    int              `json:"version"`
		Required   []string         `json:"required"`
		Components []allowComponent `json:"components"`
	}
	allowComponent struct {
		Name         string             `json:"name"`
		Version      string             `json:"version"`
		Alternatives []allowAlternative `json:"alternatives"`
	}
	allowAlternative struct {
		ArtifactDigest string      `json:"artifactDigest"`
		Files          []allowFile `json:"files"`
	}
	allowFile struct {
		Name   string `json:"name"`
		Digest string `json:"digest"`
	}
)

// AllowList renders the manager's component allow-list of the bundle from its
// manifests, which Verify compared with the source tree: every component of a
// bundle, each one required and with its complete set of files. A bundle that
// lacks one gives none. The same bundle gives the same bytes.
//
// Every component has the alternative of a tarball, without an artifact. That
// of a system extension image has a second one with the image's digest: the
// agent reports that digest for each component the image delivers.
func (b *Bundle) AllowList() ([]byte, error) {
	l := allowList{Version: hostinventory.FormatVersion}
	for _, c := range components {
		m, err := artefact.ParseManifest(b.files[c.manifestPath()])
		if err != nil {
			return nil, fmt.Errorf("%w: %s: %w", ErrAllowList, c.name, err)
		}
		if m.Component != c.name || len(m.Files) != len(c.paths) {
			return nil, fmt.Errorf("%w: %s declares %s with %d files", ErrAllowList, c.manifestPath(), m.Component, len(m.Files))
		}
		alt := allowAlternative{ArtifactDigest: hostinventory.NoArtifact}
		for _, p := range c.paths {
			alt.Files = append(alt.Files, allowFile{path.Base(p), m.Files[path.Base(p)]})
		}
		alts := []allowAlternative{alt}
		if b.Image != "" {
			alts = append(alts, allowAlternative{ArtifactDigest: digestPrefix + b.Image, Files: alt.Files})
		}
		l.Required = append(l.Required, c.name)
		l.Components = append(l.Components, allowComponent{c.name, m.Version, alts})
	}
	out, err := json.MarshalIndent(l, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("render the allow-list: %w", err)
	}
	out = append(out, '\n')
	// The manager's own parser; it also refuses a file without a digest.
	if _, err := hostinventory.Parse(out); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrAllowList, err)
	}
	return out, nil
}
