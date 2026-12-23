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
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

const (
	// devImagesDir holds the Dockerfiles of the development images.
	devImagesDir = "packaging/dev-images"
	// devImagesScript builds them.
	devImagesScript = "hack/build-dev-images.sh"
	// managerDockerfile is the release manager image's Dockerfile, whose base
	// image the development images use, pinned by digest.
	managerDockerfile = "build/Dockerfile.manager"
	// attributionCopy is the one COPY of the attribution files.
	attributionCopy = "COPY --chown=0:0 --chmod=0644 LICENSE THIRD_PARTY_NOTICES third-party-components.json /usr/share/licenses/virtrigaud/"
)

// devImagePrograms maps the development images to the path of their one
// program.
var devImagePrograms = map[string]string{
	"manager":                  "/manager",
	"provider-cloudhypervisor": "/usr/local/bin/provider-cloudhypervisor",
}

var (
	digestRE      = regexp.MustCompile(`^[^@\s]+@sha256:[0-9a-f]{64}$`)
	managerBaseRE = regexp.MustCompile(`(?m)^ARG BASE_IMAGE=(\S+)$`)
	// publishRE matches every way the build script could publish an image.
	publishRE = regexp.MustCompile(`(?i)--push|push=|docker\s+(image\s+)?push|\blogin\b|type=(registry|image)|--tag\b|\s-t\s|upload|\b(oras|crane|skopeo|cosign|gh)\s`)
)

// dockerfileInstructions returns the instructions of a Dockerfile, with
// continuation lines joined and spaces collapsed. It refuses a parser
// directive: "# syntax=" makes BuildKit fetch and run another frontend.
func dockerfileInstructions(text string) ([]string, error) {
	var out []string
	cur := ""
	for _, l := range strings.Split(text, "\n") {
		trimmed := strings.TrimSpace(l)
		if c, ok := strings.CutPrefix(trimmed, "#"); ok {
			if regexp.MustCompile(`(?i)^\s*(syntax|escape|check)\s*=`).MatchString(c) {
				return nil, fmt.Errorf("parser directive %q", trimmed)
			}
			continue
		}
		if part, ok := strings.CutSuffix(trimmed, `\`); ok {
			cur += " " + part
			continue
		}
		if ins := strings.Join(strings.Fields(cur+" "+trimmed), " "); ins != "" {
			out = append(out, ins)
		}
		cur = ""
	}
	if strings.TrimSpace(cur) != "" {
		return nil, fmt.Errorf("unterminated instruction %q", cur)
	}
	return out, nil
}

// checkDevImageDockerfile checks that a development image Dockerfile is
// exactly: the base image pinned by digest, two build arguments, the labels
// of a development build, one COPY of the program, one COPY of the
// attribution, the non-root user and the entrypoint. Everything else (RUN,
// ADD, a second stage, a remote source) is refused because it is not on the
// list.
func checkDevImageDockerfile(name, text, releaseBase string) error {
	if strings.Contains(text, BuildTag) {
		return fmt.Errorf("names the %s build tag", BuildTag)
	}
	ins, err := dockerfileInstructions(text)
	if err != nil {
		return err
	}
	if len(ins) == 0 {
		return fmt.Errorf("no instruction")
	}
	base, ok := strings.CutPrefix(ins[0], "FROM ")
	if !ok || !digestRE.MatchString(base) || !strings.HasPrefix(base, releaseBase+"@") {
		return fmt.Errorf("%q is not the release base %s pinned by digest", ins[0], releaseBase)
	}
	program := devImagePrograms[name]
	want := []string{
		"ARG VERSION",
		"ARG REVISION",
		"LABEL",
		"WORKDIR /",
		fmt.Sprintf("COPY --chown=0:0 --chmod=0755 %s-dev-linux-amd64 %s", name, program),
		attributionCopy,
		"USER 65532:65532",
		fmt.Sprintf("ENTRYPOINT [%q]", program),
	}
	got := slices.Clone(ins[1:])
	for i, l := range got {
		if !strings.HasPrefix(l, "LABEL ") {
			continue
		}
		if !strings.Contains(l, `image.title="virtrigaud-dev/`+name+`"`) ||
			!strings.Contains(l, "development build. NOT FOR PRODUCTION USE. Not a release artefact.") {
			return fmt.Errorf("the labels do not name a development build: %s", l)
		}
		got[i] = "LABEL"
	}
	if !slices.Equal(got, want) {
		return fmt.Errorf("the instructions are\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	return nil
}

// The development image Dockerfiles only copy prebuilt files into the release
// manager image's base, all pinned to the same digest, and there is exactly
// one per development image.
func TestDevImageDockerfilesOnlyCopy(t *testing.T) {
	root := filepath.Join("..", "..")
	manager, err := readRel(root, managerDockerfile)
	if err != nil {
		t.Fatal(err)
	}
	m := managerBaseRE.FindStringSubmatch(manager)
	if m == nil {
		t.Fatalf("no BASE_IMAGE in %s", managerDockerfile)
	}
	entries, err := os.ReadDir(filepath.Join(root, filepath.FromSlash(devImagesDir)))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != len(devImagePrograms) {
		t.Fatalf("%s holds %d files, want one Dockerfile per image (%d)", devImagesDir, len(entries), len(devImagePrograms))
	}
	bases := map[string]bool{}
	for name := range devImagePrograms {
		text, err := readRel(root, devImagesDir+"/"+name+".Dockerfile")
		if err != nil {
			t.Fatal(err)
		}
		if err := checkDevImageDockerfile(name, text, m[1]); err != nil {
			t.Errorf("%s.Dockerfile: %v", name, err)
			continue
		}
		ins, err := dockerfileInstructions(text)
		if err != nil {
			t.Fatal(err)
		}
		bases[ins[0]] = true
	}
	if len(bases) != 1 {
		t.Errorf("the development images use different bases: %v", bases)
	}
}

// The Dockerfile check catches every kind of change it exists for.
func TestDevImageDockerfileCheckCatchesRegressions(t *testing.T) {
	const releaseBase = "gcr.io/distroless/static:nonroot"
	text, err := readRel(filepath.Join("..", ".."), devImagesDir+"/manager.Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	if err := checkDevImageDockerfile("manager", text, releaseBase); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string][2]string{
		"a RUN":                  {"USER ", "RUN [\"/manager\"]\nUSER "},
		"an ADD":                 {"USER ", "ADD https://example.com/x /x\nUSER "},
		"another COPY":           {"USER ", "COPY qemu-img /usr/bin/qemu-img\nUSER "},
		"a second stage":         {"FROM ", "FROM golang:1.26 AS b\nFROM "},
		"a COPY from an image":   {"COPY --chown=0:0 --chmod=0755", "COPY --from=ghcr.io/x/y --chown=0:0 --chmod=0755"},
		"no digest":              {"@sha256:", ":"},
		"another base":           {"FROM gcr.io/distroless/static", "FROM gcr.io/distroless/base"},
		"root":                   {"USER 65532:65532", "USER 0:0"},
		"no user":                {"USER 65532:65532", ""},
		"another entrypoint":     {`["/manager"]`, `["/manager", "--dev"]`},
		"no development label":   {"development build. NOT FOR PRODUCTION USE. ", ""},
		"a frontend":             {"# Development image", "# syntax=docker/dockerfile:1\n# Development image"},
		"the build tag":          {"# It only", "# -tags " + BuildTag + "\n# It only"},
		"no attribution":         {"THIRD_PARTY_NOTICES ", ""},
		"an environment setting": {"USER ", "ENV GODEBUG=x\nUSER "},
	} {
		if !strings.Contains(text, change[0]) {
			t.Fatalf("%s: %q is not in the Dockerfile", name, change[0])
		}
		if err := checkDevImageDockerfile("manager", strings.Replace(text, change[0], change[1], 1), releaseBase); err == nil {
			t.Errorf("%s: not refused", name)
		}
	}
}

// The script that builds the development images holds no command that
// publishes one: no push, registry login, registry output, tag or upload.
func TestDevImagesScriptPublishesNothing(t *testing.T) {
	text, err := readRel(filepath.Join("..", ".."), devImagesScript)
	if err != nil {
		t.Fatal(err)
	}
	var code []string
	for _, l := range strings.Split(text, "\n") {
		if !strings.HasPrefix(strings.TrimSpace(l), "#") {
			code = append(code, l)
		}
	}
	body := strings.Join(code, "\n")
	if hits := publishRE.FindAllString(body, -1); len(hits) != 0 {
		t.Errorf("%s names %q", devImagesScript, hits)
	}
	if !strings.Contains(body, "type=oci,dest=") {
		t.Errorf("%s does not write local OCI archives", devImagesScript)
	}
	for _, bad := range []string{"docker push x", "docker login ghcr.io", "docker buildx build --push .",
		"--output type=image,push=true", "--output type=registry", "docker buildx build -t x .", "oras copy a b"} {
		if !publishRE.MatchString(bad) {
			t.Errorf("%q is not seen", bad)
		}
	}
}
