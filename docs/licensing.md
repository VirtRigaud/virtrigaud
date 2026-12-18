# Licensing

## Project licence

VirtRigaud is licensed under the [Apache License, Version 2.0](../LICENSE).
Contributions are accepted under the same licence, certified by the Developer
Certificate of Origin sign-off on each commit (see
[CONTRIBUTING.md](../CONTRIBUTING.md#developer-certificate-of-origin)). The
project does not use a contributor licence agreement.

Go source files carry the Apache License 2.0 header from
[`hack/boilerplate.go.txt`](../hack/boilerplate.go.txt). Code generated from
the `.proto` files keeps the header the generators write.

## Go dependencies

The Go modules of this repository (the root module, `sdk/` and `proto/`) are
checked with [go-licenses](https://github.com/google/go-licenses):

```bash
make verify-licenses        # fail on a licence that is not allowed, or unknown
make third-party-licenses   # CSV of every dependency and its licence
make verify-notices         # check the attribution of the release artefacts
```

The *License Check* CI job runs `make verify-licenses` and `make
verify-notices` on every push and pull request. `make verify-licenses`
covers every package of the three modules, including tools and tests;
`make verify-notices` covers what the release artefacts contain. The allowed licences are listed in
[`hack/check-licenses.sh`](../hack/check-licenses.sh):

- Apache-2.0
- BSD-2-Clause
- BSD-3-Clause
- MIT
- ISC

These are the licences of the current dependency tree. A dependency under any
other licence, or one whose licence go-licenses cannot identify, fails the
check. Adding a licence to the list is a maintainer decision, recorded in the
pull request that introduces the dependency.

## Third-party attribution in releases

Every release artefact built from this repository ships the licence texts and
notices of the third-party Go code compiled into it:

| Artefact | Where the attribution is |
|----------|--------------------------|
| Images `manager`, `provider-libvirt`, `provider-proxmox`, `provider-vsphere` | `/usr/share/licenses/virtrigaud/` in the image |
| CLI binaries (`vrtg`, `vrtg-provider`, `vcts`, `virtrigaud-loadgen`) | `THIRD_PARTY_NOTICES`, `third-party-components.json` and `LICENSE` on the GitHub release |

Each location holds three files:

- `THIRD_PARTY_NOTICES`: the list of modules with their versions and
  licences, every licence and patent file the modules ship, and every
  `NOTICE` file verbatim, per module. A licence text shared by several
  modules is printed once with all of them named, but only when the texts
  are byte-identical; `NOTICE` files are never merged. The Go standard
  library's licence and patent grant are included.
- `third-party-components.json`: the same inventory in machine-readable form,
  with the SHA-256 of each file and the platforms each module is built into.
- `LICENSE`: VirtRigaud's own licence.

To read them from an image without running it:

```bash
cid=$(docker create ghcr.io/virtrigaud/virtrigaud/manager:vX.Y.Z)
docker cp "$cid:/usr/share/licenses/virtrigaud" ./virtrigaud-licenses
docker rm "$cid"
```

### How the attribution is generated

[`hack/third-party-notices`](../hack/third-party-notices) lists the modules
with `go list -deps` for each release platform, with the release `GOOS`,
`GOARCH` and `CGO_ENABLED`, so test-only dependencies and modules the build
does not use are excluded. For each module it copies the licence, `NOTICE`
and `PATENTS` files found from each package the build uses up to the module
root, from the module sources in the Go module cache. Replaced modules are
read from their replacement. The output is sorted, contains no local paths
or timestamps, and is identical for identical inputs; it changes when a
module version or the Go toolchain version changes.

- Images: the Dockerfile generates the files in the builder stage for the
  platform recorded in the built binary, then checks that binary against
  them. The build fails if the binary contains a module that is not
  attributed.
- CLI binaries: the release workflow generates the files for all of them
  together, checks every binary against them, and lists them in
  `checksums.txt`.

`make generate-notices` writes the files for every component to
`dist/third-party/`.

### Licence review record

The licence identifiers in the attribution come from
[`hack/third-party-notices/licenses.json`](../hack/third-party-notices/licenses.json),
a record of every module that a release artefact contains and the licences
of its files. It is generated from go-licenses and reviewed by a maintainer:
generation stops for a module that is not in the record, whose licence is
not in its `accepted` list, or that has no licence file.

`make verify-notices` (part of the *License Check* CI job) checks that every
distributed module is in the record with an accepted licence and a licence
file, that go-licenses still classifies each module as recorded, and that
two generations give identical output.

### Adding or updating a dependency

When `make verify-notices` fails after a dependency change:

1. Run `make update-notices-review`. It rewrites the module list of
   `licenses.json` from go-licenses.
2. Review the diff. For each new or changed entry, read the module's licence
   and `NOTICE` files and check that the identifier is right. A module with
   several identifiers carries code under several licences, usually a
   vendored or forked package.
3. Commit the record with the dependency change.

Dependabot pull requests that add a module, or change a module's licence,
fail this check until a maintainer adds the reviewed record to them.

Manual review is required, and the check cannot decide, when:

- go-licenses reports a licence outside the accepted list, or `Unknown`;
- a module has no licence file where the build uses it;
- a licence requires more than reproducing its text and notices, for
  example a copyleft licence or one with conditions on binary distribution;
- a module's licence changes between versions.

Adding a licence to the accepted lists (`licenses.json` and
`ALLOWED_LICENSES` in `hack/check-licenses.sh`) is a maintainer decision,
recorded in the pull request.

### Licence checks and vulnerability checks

The licence checks above answer whether the project may distribute a
dependency and what it must ship with it. They say nothing about security.
Vulnerabilities are checked separately: `govulncheck` and Trivy in CI,
Trivy on the release images, and Dependabot alerts. A passing licence check is not a legal
review, and a module can pass one check and fail the other.

## Container images and bundled tools

The attribution above covers the Go code compiled by this project. The
images also contain operating system packages from their base images, and
some provider images install additional tools from the distribution, for
example `qemu-utils` in the vSphere provider image and the libvirt client
tools in the libvirt provider image. Those packages keep their own licences,
which include copyleft licences such as the GPL, and their copyright files
stay in `/usr/share/doc/<package>/copyright` in the Debian-based images.
Changes that add a package or a binary to an image are reviewed for their
licence and distribution requirements in the pull request that adds them.

The `kubectl` image is the upstream `kubectl` binary on Alpine. It carries:

- `/usr/share/licenses/kubernetes/`: `LICENSE` and the `LICENSES/` tree of
  the Kubernetes source release of the same version
  (`LICENSES/vendor/<module>/LICENSE` for each vendored dependency, and
  `LICENSES/third_party/` for code Kubernetes includes from other projects,
  with its `NOTICE` files). The build downloads
  `kubernetes-src.tar.gz` for the pinned version, checks it against the
  SHA-256 pinned next to the version in
  [`build/Dockerfile.kubectl`](../build/Dockerfile.kubectl), and copies only
  those paths into the image.
- `/usr/share/licenses/virtrigaud/LICENSE`: VirtRigaud's own licence.

Alpine does not ship licence texts in its packages; each package's licence
identifier is recorded in `/lib/apk/db/installed`.

### Checking an image

[`hack/inspect-image.py`](../hack/inspect-image.py) checks a built image
without running it. It reads a `docker save` or `docker export` archive, an
OCI image layout (for example from `oras copy --to-oci-layout`) or a root
filesystem directory, and checks, per image:

- the attribution files in `/usr/share/licenses/virtrigaud/` (manager and
  provider images: `LICENSE`, `THIRD_PARTY_NOTICES` and
  `third-party-components.json` for that image and its platform), and for
  `kubectl` the Kubernetes `LICENSE` and `LICENSES/vendor` tree;
- a `/usr/share/doc/<package>/copyright` file for every installed Debian
  package, and a recorded licence for every Alpine package;
- that no development-only program (the static `qemu-img` and Cloud
  Hypervisor builds, the per-host agent and its helpers) is present. The
  vSphere provider's `qemu-img` from the Debian `qemu-utils` package is the
  distribution's program and is reported, not refused;
- the entrypoint, and that the image runs as UID 65532.

CI builds every release image for `linux/amd64` on each pull request and runs
this check on it.

```bash
oras copy --platform linux/amd64 \
  ghcr.io/virtrigaud/virtrigaud/kubectl:vX.Y.Z --to-oci-layout ./kubectl:vX.Y.Z
python3 -I hack/inspect-image.py kubectl ./kubectl
```

## Helm charts

The chart archives carry the repository `LICENSE` (`<chart>/LICENSE`) in
addition to the `licenses: Apache-2.0` annotation in `Chart.yaml`.
`make verify-chart-licenses` fails when a chart under `charts/` has no
`LICENSE`, when it differs from the repository `LICENSE` or when the chart's
`.helmignore` excludes it, and the release checks
(`hack/verify-release-artifacts.sh`) fail on a chart archive without it.

The SPDX software bills of materials published with each release list the
packages in each image (see [RELEASING.md](../RELEASING.md#release-artefacts)).

## Documentation and assets

Documentation in this repository is licensed under the Apache License 2.0
with the code. The [Code of Conduct](../CODE_OF_CONDUCT.md) is adapted from
the Contributor Covenant and keeps its Creative Commons Attribution 4.0
licence and attribution.
