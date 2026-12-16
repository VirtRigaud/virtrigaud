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

package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
)

// Review is the maintainers' record of the licence of every third-party
// module in a release artefact (hack/third-party-notices/licenses.json).
// A module that is not in the record, or whose recorded licence is not
// accepted, stops generation until a maintainer reviews it.
type Review struct {
	// Accepted are the SPDX identifiers the project has reviewed for
	// distribution in its artefacts. Kept in step with ALLOWED_LICENSES in
	// hack/check-licenses.sh.
	Accepted []string `json:"accepted"`
	// Modules maps a module path to the SPDX identifiers of its licence
	// files, as the licence classifier identified and a maintainer checked.
	Modules map[string][]string `json:"modules"`
}

// loadReview reads the record. A missing file is an error.
func loadReview(path string) (*Review, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read licence review record: %w", err)
	}
	var r Review
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&r); err != nil {
		return nil, fmt.Errorf("parse licence review record %s: %w", path, err)
	}
	if r.Modules == nil {
		r.Modules = map[string][]string{}
	}
	return &r, nil
}

// marshal returns the record as stable, indented JSON.
func (r *Review) marshal() ([]byte, error) {
	sort.Strings(r.Accepted)
	for k := range r.Modules {
		sort.Strings(r.Modules[k])
	}
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

// apply sets each module's licences from the record and returns one
// problem per module that cannot be distributed as reviewed: missing from
// the record, under a licence that is not accepted, or with no licence file.
func (r *Review) apply(mods []*Module) []string {
	var problems []string
	for _, m := range mods {
		lic, ok := r.Modules[m.Path]
		switch {
		case !ok:
			problems = append(problems, fmt.Sprintf("%s: not in the licence review record; run make update-notices-review and review the result", m.key()))
		case len(lic) == 0:
			problems = append(problems, fmt.Sprintf("%s: the review record lists no licence", m.key()))
		default:
			for _, l := range lic {
				if !contains(r.Accepted, l) {
					problems = append(problems, fmt.Sprintf("%s: licence %q is not accepted for distribution; it needs a maintainer review (docs/licensing.md)", m.key(), l))
				}
			}
		}
		if !m.hasKind(KindLicense) {
			problems = append(problems, fmt.Sprintf("%s: no licence file found from the used packages up to the module root", m.key()))
		}
		m.Licenses = append([]string(nil), lic...)
	}
	return problems
}

// classifierReport maps a module path to the licence identifiers reported
// for its packages by go-licenses (`report` CSV: package,url,licence).
func classifierReport(rd io.Reader, mods []*Module) (map[string][]string, error) {
	paths := make([]string, 0, len(mods))
	for _, m := range mods {
		paths = append(paths, m.Path)
	}
	// Longest module path first, so that nested modules win.
	sort.Slice(paths, func(i, j int) bool { return len(paths[i]) > len(paths[j]) })
	out := map[string][]string{}
	sc := bufio.NewScanner(rd)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		fields := strings.Split(line, ",")
		if len(fields) < 3 {
			return nil, fmt.Errorf("classifier report: malformed line %q", line)
		}
		pkg, lic := fields[0], strings.TrimSpace(fields[len(fields)-1])
		mod := ""
		for _, p := range paths {
			if pkg == p || strings.HasPrefix(pkg, p+"/") {
				mod = p
				break
			}
		}
		if mod == "" {
			// A package of a module that no release artefact compiles in.
			continue
		}
		if !contains(out[mod], lic) {
			out[mod] = append(out[mod], lic)
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	for k := range out {
		sort.Strings(out[k])
	}
	return out, nil
}

// compare returns one problem per module whose classified licences differ
// from the record, or that the classifier did not report.
func (r *Review) compare(classified map[string][]string, mods []*Module) []string {
	var problems []string
	seen := map[string]bool{}
	for _, m := range mods {
		if seen[m.Path] {
			continue
		}
		seen[m.Path] = true
		got, ok := classified[m.Path]
		want := r.Modules[m.Path]
		switch {
		case !ok:
			problems = append(problems, fmt.Sprintf("%s: the licence classifier reported no licence", m.Path))
		case strings.Join(got, ",") != strings.Join(want, ","):
			problems = append(problems, fmt.Sprintf("%s: classifier reports %s, review record says %s; review the change and run make update-notices-review",
				m.Path, strings.Join(got, ","), strings.Join(want, ",")))
		}
	}
	return problems
}

// update rewrites the record's module list from the classifier: modules no
// artefact uses are dropped, new ones added. The accepted list is kept.
func (r *Review) update(classified map[string][]string, mods []*Module) {
	next := map[string][]string{}
	for _, m := range mods {
		next[m.Path] = append([]string(nil), classified[m.Path]...)
	}
	r.Modules = next
}
