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
	"crypto/sha256"
	"encoding/hex"
	"errors"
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
	// devImagesBaseDir, below it, records the documents of their base image.
	devImagesBaseDir = "base"
	// devImagesScript builds them.
	devImagesScript = "hack/build-dev-images.sh"
	// managerDockerfile is the release manager image's Dockerfile, whose base
	// image the development images use, pinned by digest.
	managerDockerfile = "build/Dockerfile.manager"
	// attributionCopy is the one COPY of the attribution files.
	attributionCopy = "COPY --chown=0:0 LICENSE THIRD_PARTY_NOTICES third-party-components.json /usr/share/licenses/virtrigaud/"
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
	// dockerRE matches the word docker, but not the name of the buildx driver.
	dockerRE = regexp.MustCompile(`docker\b(-container)?`)
	// buildFlagRE matches a long or short option of a command.
	buildFlagRE = regexp.MustCompile(`(?:^|\s)(--?[A-Za-z][A-Za-z-]*)`)
	// uploadToolRE matches the names of other programs that could upload an
	// image. It is a denylist, so it only catches the obvious ones.
	uploadToolRE = regexp.MustCompile(`\b(oras|crane|skopeo|cosign|regctl|podman|buildah|nerdctl|ctr|gh|curl|wget)\b`)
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
	if len(entries) != len(devImagePrograms)+1 {
		t.Fatalf("%s holds %d entries, want one Dockerfile per image (%d) and %s", devImagesDir, len(entries),
			len(devImagePrograms), devImagesBaseDir)
	}
	// The documents of the base image (hack/update-dev-images-base.sh).
	index, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(devImagesDir), devImagesBaseDir, "index.json")) // #nosec G304 -- a repository file
	if err != nil {
		t.Fatal(err)
	}
	indexSum := sha256.Sum256(index)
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
		if want := "@sha256:" + hex.EncodeToString(indexSum[:]); !strings.HasSuffix(ins[0], want) {
			t.Errorf("%s.Dockerfile: %q does not pin the recorded base image index (%s); run hack/update-dev-images-base.sh",
				name, ins[0], want)
		}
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
		"a RUN":                      {"USER ", "RUN [\"/manager\"]\nUSER "},
		"an ADD":                     {"USER ", "ADD https://example.com/x /x\nUSER "},
		"another COPY":               {"USER ", "COPY qemu-img /usr/bin/qemu-img\nUSER "},
		"a second stage":             {"FROM ", "FROM golang:1.26 AS b\nFROM "},
		"a COPY from an image":       {"COPY --chown=0:0 --chmod=0755", "COPY --from=ghcr.io/x/y --chown=0:0 --chmod=0755"},
		"no digest":                  {"@sha256:", ":"},
		"another base":               {"FROM gcr.io/distroless/static", "FROM gcr.io/distroless/base"},
		"root":                       {"USER 65532:65532", "USER 0:0"},
		"no user":                    {"USER 65532:65532", ""},
		"another entrypoint":         {`["/manager"]`, `["/manager", "--dev"]`},
		"no development label":       {"development build. NOT FOR PRODUCTION USE. ", ""},
		"a frontend":                 {"# Development image", "# syntax=docker/dockerfile:1\n# Development image"},
		"the build tag":              {"# It only", "# -tags " + BuildTag + "\n# It only"},
		"a mode for the attribution": {"COPY --chown=0:0 LICENSE", "COPY --chown=0:0 --chmod=0644 LICENSE"},
		"no attribution":             {"THIRD_PARTY_NOTICES ", ""},
		"an environment setting":     {"USER ", "ENV GODEBUG=x\nUSER "},
	} {
		if !strings.Contains(text, change[0]) {
			t.Fatalf("%s: %q is not in the Dockerfile", name, change[0])
		}
		if err := checkDevImageDockerfile("manager", strings.Replace(text, change[0], change[1], 1), releaseBase); err == nil {
			t.Errorf("%s: not refused", name)
		}
	}
}

// dockerCommands are the only docker commands the build script may run, by
// how each begins.
var dockerCommands = []string{
	`docker pull --quiet "${BUILDKIT_IMAGE}"`,
	`docker buildx create --name "${builder}" `,
	`docker buildx rm --force "${builder}" `,
	`docker buildx build --builder "${builder}" `,
}

// dockerBuildFlags are the only options its docker buildx build may use.
var dockerBuildFlags = []string{"--builder", "--platform", "--no-cache", "--provenance", "--sbom", "--progress",
	"--build-arg", "--file", "--output"}

// dockerBuildOutput is the one output it may have: a local archive.
const dockerBuildOutput = `--output "type=oci,dest=${archive},rewrite-timestamp=true" `

// buildKitPinRE matches the builder image pinned by digest; BuildKit decides
// the bytes of a layer.
var buildKitPinRE = regexp.MustCompile(`(?m)^BUILDKIT_IMAGE="moby/buildkit:[^@"\s]+@sha256:[0-9a-f]{64}"$`)

// dockerBuilderImage makes the builder run that image.
const dockerBuilderImage = `--driver docker-container --driver-opt "image=${BUILDKIT_IMAGE}" `

// checkDevImagesScript checks the docker commands of the build script
// against dockerCommands, and the options and output of the build against
// dockerBuildFlags and dockerBuildOutput. It reads the text of the script:
// every use of the word docker outside a comment must be one of the allowed
// commands, so an unknown docker command is refused, whatever it is called.
// A command that does not contain the word (built from variables, or another
// program that is not on uploadToolRE's list) is not seen; the review of the
// script covers that.
func checkDevImagesScript(text string) error {
	var code []string
	for _, l := range strings.Split(text, "\n") {
		if !strings.HasPrefix(strings.TrimSpace(l), "#") {
			code = append(code, l)
		}
	}
	body := strings.ReplaceAll(strings.Join(code, "\n"), "\\\n", " ")
	if !buildKitPinRE.MatchString(body) || strings.Count(body, "BUILDKIT_IMAGE=") != 1 {
		return errors.New("the builder image BUILDKIT_IMAGE is not set once, to an image pinned by digest")
	}
	builds := 0
	for _, l := range strings.Split(body, "\n") {
		l = strings.Join(strings.Fields(l), " ") + " "
		if hit := uploadToolRE.FindString(l); hit != "" {
			return fmt.Errorf("%q names %s", l, hit)
		}
		for _, at := range dockerRE.FindAllStringIndex(l, -1) {
			rest := l[at[0]:]
			if strings.HasPrefix(rest, "docker-container ") {
				continue
			}
			if !slices.ContainsFunc(dockerCommands, func(c string) bool { return strings.HasPrefix(rest, c) }) {
				return fmt.Errorf("%q is not an allowed docker command", rest)
			}
			if strings.HasPrefix(rest, "docker buildx create ") && !strings.Contains(rest, dockerBuilderImage) {
				return fmt.Errorf("the builder is not made with %s", dockerBuilderImage)
			}
			if !strings.HasPrefix(rest, "docker buildx build ") {
				continue
			}
			builds++
			for _, f := range buildFlagRE.FindAllStringSubmatch(rest, -1) {
				if !slices.Contains(dockerBuildFlags, f[1]) {
					return fmt.Errorf("the build uses the option %s", f[1])
				}
			}
			if strings.Count(rest, "--output") != 1 || !strings.Contains(rest, dockerBuildOutput) {
				return fmt.Errorf("the build's output is not only %s", dockerBuildOutput)
			}
		}
	}
	if builds != 1 {
		return fmt.Errorf("found %d docker buildx build commands, want 1", builds)
	}
	return nil
}

// The script that builds the development images runs only the docker commands
// it needs: none logs in to a registry or pushes, and the build writes a
// local archive.
func TestDevImagesScriptRunsOnlyAllowedDockerCommands(t *testing.T) {
	text, err := readRel(filepath.Join("..", ".."), devImagesScript)
	if err != nil {
		t.Fatal(err)
	}
	if err := checkDevImagesScript(text); err != nil {
		t.Fatal(err)
	}
	for _, added := range []string{
		"docker push x", "docker  image  push x", "docker login ghcr.io", "docker tag a b", "docker manifest push x",
		"docker buildx imagetools create -t x y", "docker compose push", "docker --config d push x", "docker run x",
		"docker trust sign x", "docker plugin push x", "docker context use remote", "docker buildx bake --push",
		"docker buildx build --push .", "docker load -i x && docker push x", "/usr/bin/docker push x", "oras copy a b",
		"docker \\\n  push x", "docker buildx rm --force \"${builder}\" ; docker push x",
	} {
		if err := checkDevImagesScript(text + "\n" + added + "\n"); err == nil {
			t.Errorf("%q is not refused", added)
		}
	}
	for name, change := range map[string][2]string{
		"--push":            {"--no-cache ", "--no-cache --push "},
		"a tag":             {"--no-cache ", "--no-cache -t ghcr.io/x/y "},
		"a cache export":    {"--no-cache ", "--no-cache --cache-to type=registry,ref=x "},
		"a second output":   {"--no-cache ", "--no-cache --output type=registry "},
		"a registry output": {"type=oci,dest=${archive}", "type=image,push=true"},
		"no build":          {"docker buildx build", "echo"},
		"a builder by tag":  {"moby/buildkit:v0.35.2@sha256:", "moby/buildkit:v0.35.2 # "},
		"another builder":   {"image=${BUILDKIT_IMAGE}", "image=moby/buildkit:latest"},
		"no builder image":  {`--driver-opt "image=${BUILDKIT_IMAGE}" `, ""},
		"a second value":    {"\nBUILDKIT_IMAGE=", "\nBUILDKIT_IMAGE=x\nBUILDKIT_IMAGE="},
	} {
		if !strings.Contains(text, change[0]) {
			t.Fatalf("%s: %q is not in the script", name, change[0])
		}
		if err := checkDevImagesScript(strings.Replace(text, change[0], change[1], 1)); err == nil {
			t.Errorf("%s: not refused", name)
		}
	}
}
