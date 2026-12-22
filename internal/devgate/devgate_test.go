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

package devgate

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
)

func TestParse(t *testing.T) {
	ch := infravirtrigaudiov1beta1.ProviderTypeCloudHypervisor
	tests := []struct {
		value   string
		want    []infravirtrigaudiov1beta1.ProviderType
		wantErr bool
	}{
		{"", nil, false},
		{" , ,", nil, false},
		{"cloudhypervisor", []infravirtrigaudiov1beta1.ProviderType{ch}, false},
		{" cloudhypervisor , cloudhypervisor,", []infravirtrigaudiov1beta1.ProviderType{ch}, false},
		{"libvirt", nil, true},
		{"cloudhypervisor,vsphere", nil, true},
		{"CloudHypervisor", nil, true},
		{"firecracker", nil, true},
	}
	for _, tc := range tests {
		t.Run(tc.value, func(t *testing.T) {
			got, err := Parse(tc.value)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("Parse(%q): expected an error, got %v", tc.value, got)
				}
				if !strings.Contains(err.Error(), "not a development-only provider type") {
					t.Fatalf("Parse(%q): unexpected error %v", tc.value, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Parse(%q): %v", tc.value, err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("Parse(%q) = %v, want %v", tc.value, got, tc.want)
			}
		})
	}
}

// An empty value enables none in every build, and an invalid value is a parse
// error in every build (before the build is consulted).
func TestResolve_EmptyAndInvalidInEveryBuild(t *testing.T) {
	enabled, err := Resolve("")
	if err != nil || len(enabled) != 0 {
		t.Fatalf("Resolve(\"\") = %v, %v; want an empty set", enabled, err)
	}
	if _, err := Resolve("vsphere"); err == nil || strings.Contains(err.Error(), "not compiled") {
		t.Fatalf("Resolve(\"vsphere\") = %v; want a parse error", err)
	}
}

func TestNames(t *testing.T) {
	if got := Names(map[infravirtrigaudiov1beta1.ProviderType]struct{}{
		infravirtrigaudiov1beta1.ProviderTypeCloudHypervisor: {},
	}); got != "cloudhypervisor" {
		t.Fatalf("Names = %q", got)
	}
}

// devTagHits returns the build files under root (the Makefile and every
// file buildFiles names, the development-artefact workflow included: it runs
// scripts that name the tag, never the tag itself) that name the build tag,
// and the number of files checked.
func devTagHits(root string) ([]string, int, error) {
	files, err := buildFiles(root)
	if err != nil {
		return nil, 0, err
	}
	var hits []string
	checked := 0
	for _, rel := range append([]string{"Makefile"}, files...) {
		text, err := readRel(root, rel)
		if err != nil {
			return nil, 0, err
		}
		checked++
		if strings.Contains(text, BuildTag) {
			hits = append(hits, rel)
		}
	}
	return hits, checked, nil
}

// No release build path may compile the gate in: no Makefile target,
// Dockerfile, goreleaser config or CI workflow names the build tag. The
// development-artefact workflow has no exemption here.
func TestNoReleaseBuildUsesTheDevTag(t *testing.T) {
	hits, checked, err := devTagHits(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	if checked == 0 {
		t.Fatal("found no build files to check")
	}
	for _, h := range hits {
		t.Errorf("%s names the %s build tag: release builds must never compile the development gate in", h, BuildTag)
	}
}

// The tag check on a copy of the repository catches the tag in the release
// workflow, a Dockerfile, the Makefile, and the development-artefact
// workflow too.
func TestDevTagCheckCatchesRegressions(t *testing.T) {
	for name, rel := range map[string]string{
		"release.yml":      ".github/workflows/release.yml",
		"ci.yml":           ".github/workflows/ci.yml",
		"a Dockerfile":     "build/Dockerfile.manager",
		"the Makefile":     "Makefile",
		"the dev workflow": devReleaseWorkflow,
	} {
		t.Run(name, func(t *testing.T) {
			root := copyBuildTree(t)
			if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(rel))); err != nil {
				writeRel(t, root, rel, "on:\n  workflow_dispatch:\n")
			}
			appendRel(t, root, rel, "# go build -tags "+BuildTag+" ./cmd/manager\n")
			hits, _, err := devTagHits(root)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Contains(hits, rel) {
				t.Fatalf("the build tag in %s is not seen (hits %v)", rel, hits)
			}
		})
	}
}
