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

## Development builds

The development builds of a technology preview (built with
[`hack/build-dev-preview.sh`](../hack/build-dev-preview.sh) and the host
helper build) are not release artefacts, and nothing above changes for the
release. They have their own attribution, which covers both the Go code
compiled into them and the components of the per-host agent's host bundle
that are not Go modules. A workflow
([`release-dev.yml`](../.github/workflows/release-dev.yml)) can publish them
for a listed prerelease, with this attribution, but it has never run and no
tag is listed, so nothing is distributed yet. How a user checks the files is in
[Development preview files](dev-preview-artefacts.md).

### Development components

| Component | Programs | Distributed as |
|-----------|----------|----------------|
| `manager-dev` | `cmd/manager` | `manager-dev-linux-amd64`, development image `virtrigaud-dev/manager` |
| `provider-cloudhypervisor-dev` | `cmd/provider-cloudhypervisor` | `provider-cloudhypervisor-dev-linux-amd64`, development image `virtrigaud-dev/provider-cloudhypervisor` |
| `cli-dev` | `cmd/vrtg` | `vrtg-dev-linux-amd64` |
| `authority-signer-dev` | `cmd/vrtg-authority-signer` | `vrtg-authority-signer-dev-linux-amd64` |
| `agent-dev` | `cmd/vrtg-agent`, `cmd/vrtg-helper` | `vrtg-agent-dev-linux-amd64`; both in the host bundle |

Each is attributed for `linux/amd64` without cgo and with the development
build tag, so modules that only the development code imports are included.
The dev aggregate is their union plus the host bundle's other components:

```bash
go run ./hack/third-party-notices generate -o dist/third-party-dev -aggregate dev   # <component>/ and dev/
hack/verify-dev-notices.sh [bin/vrtg-helper]   # generate twice, compare, and check the development binaries
```

No make target runs these: the Makefile never builds a development program.

`dev/` holds the same three files as a release location (`THIRD_PARTY_NOTICES`,
`third-party-components.json`, `LICENSE`). The
[host bundle](per-host-agent-development.md#host-bundle-development-builds)
ships them under `/usr/share/doc/virtrigaud-host-dev/`, and its verifier
requires them to be what the source tree generates and to cover every program,
Go module and upstream file in the bundle. The development workflow publishes
them as `THIRD_PARTY_NOTICES-dev`, `third-party-components-dev.json` and
`LICENSE-dev`.

Go modules of the development builds go through the same review record
(`licenses.json`) as the release ones. `make verify-notices` runs go-licenses
over the development components too, with their build tag.
`hack/verify-dev-notices.sh`, which runs in the *Test (development build)* CI
job, checks every preview program with `check-binary`, using the output of
that job's reproducibility build (`PREVIEW_DIR`), together with the host
helper built in the same job. A module compiled into a development binary but
not attributed fails the job. Without `PREVIEW_DIR`, the script builds the
programs itself.

### Development images

[`packaging/dev-images/`](../packaging/dev-images) holds one Dockerfile per
development image: the manager and the Cloud Hypervisor Provider, for
`linux/amd64`. They are **not for production use** and are not release
artefacts. CI builds them on its runner, checks them and deletes them. Only
the development workflow (`release-dev.yml`) can push them, to
`ghcr.io/virtrigaud/virtrigaud-dev/`, for a listed prerelease; it has never
run.

A development image is the prebuilt program and its three attribution files in
`/usr/share/licenses/virtrigaud/` (the ones of `manager-dev` or
`provider-cloudhypervisor-dev`), copied into the release manager image's base,
pinned by digest. The Dockerfiles compile nothing, run no command and set the
user `65532:65532`; a test in `internal/devgate` refuses anything else in
them.

```bash
hack/build-dev-preview.sh --require-clean vX.Y.Z-beta.N ../preview-a 
hack/build-dev-images.sh ../preview-a ../images-a
hack/build-dev-images.sh --compare ../images-a ../images-b             # ../images-b: a second, separate build
```

`hack/build-dev-images.sh` needs Docker with buildx, Go and Python 3. It
writes one OCI image layout archive per image and has no option to push. The
commit of the programs must be checked out. The image's revision label names
that commit for everything in the image, so the Dockerfiles, the attribution
and its generator come from a fresh checkout of it: uncommitted changes are never
used, and the script refuses to run when it is not the commit's own version. It
pins BuildKit, takes the timestamps from the commit
(`SOURCE_DATE_EPOCH` with `rewrite-timestamp`) and turns the build attestations
off, so that two builds of one commit give the same manifest digest. The *Test
(development build)* CI job builds both images twice on one runner and fails
when a digest differs. `--compare` refuses symbolic links and two names of one
file, but it cannot tell a copy from a second build: it shows that two sets of
images are equal, not that they were built separately.

`hack/inspect-image.py --dev` checks such an archive, which it treats as
untrusted input. It accepts only the shape that BuildKit writes for these
images:

- the first layers are the layers of the pinned base image, by diff ID;
- the added layers hold only the program, the three attribution files and
  their parent directories, owned by root with fixed modes. Anything else is
  refused by its path: a second program, a `qemu-img`, a whiteout, a replaced
  file. Links and every tar extension are refused by their type, and so is a
  header with a number in any other form than BuildKit's, because tar readers
  disagree on those;
- the user, working directory, environment, entrypoint and labels have exactly
  the expected values, and the image's JSON documents have no other keys;
- the program's Go build information names the expected package, the
  development build tag and the commit of the image's revision label. That is
  what the file says about itself. With `--program-sha256`, which
  `hack/build-dev-images.sh` uses, the program must also be the given one.

The checks for release images are unchanged. They refuse a development image
of the manager and do not know the Cloud Hypervisor Provider.

```bash
python3 -I hack/inspect-image.py --dev manager ../images-a/manager-dev-image.oci.tar
```

These checks show what an image holds and that it can be rebuilt. They say
nothing about the security of the program in it.

#### Updating the base image

The base is pinned by the digest in the `FROM` line of both Dockerfiles.
`packaging/dev-images/base/` holds the base image's index, its `linux/amd64`
manifest and its configuration, byte for byte. Together they are one chain of
digests from the `FROM` line to the diff IDs of the base image's layers, and
the check follows it, so a digest that is updated without the documents (or
the reverse) is refused. Update both with:

```bash
hack/update-dev-images-base.sh                  # what the tag nonroot names now
hack/update-dev-images-base.sh sha256:<digest>  # a given build
```

The script needs curl and Python 3. It reads the registry without credentials
and checks every document against its digest. Nothing updates the pin
automatically, and no digest says what changed in the new base image: review
that before the update is merged. BuildKit is pinned separately, in
`hack/build-dev-images.sh`.

### Components that are not Go modules

[`hack/third-party-notices/host-components.json`](../hack/third-party-notices/host-components.json)
is the reviewed record of the other components of the host bundle. For each
one it records what it is, where in the bundle it is, the upstream file and
its pinned SHA-256, where its source code is, its licences and its licence
files, each with the URL it was taken from. The licence texts are stored
under `hack/third-party-notices/texts/`, named by their SHA-256, and
generation refuses a text whose content does not match its name.

| Component | Where | Licences |
|-----------|-------|----------|
| musl 1.2.6 | statically linked into `vrtg-launcher` (pinned in [`hack/launcher-toolchain.sh`](../hack/launcher-toolchain.sh)) | MIT |
| libgcc | runtime routines the GCC driver links into `vrtg-launcher`, if the program uses any | GPL-3.0-or-later WITH GCC-exception-3.1 |
| Cloud Hypervisor v55.0 | the upstream static release binary, unmodified | Apache-2.0, BSD-3-Clause, plus the Rust packages below |
| Rust 1.89.0 standard library | linked into the Cloud Hypervisor binary (`std`, `core`, `alloc`, `compiler_builtins` and their dependencies) | MIT OR Apache-2.0; `compiler_builtins` MIT AND Apache-2.0 WITH LLVM-exception |
| musl 1.2.3 (Rust's x86_64-unknown-linux-musl target) | linked into the Cloud Hypervisor binary | MIT |
| LLVM libunwind (Rust 1.89.0's `src/llvm-project`) | linked into the Cloud Hypervisor binary | Apache-2.0 WITH LLVM-exception |
| CloudHv EDK II firmware `ch-13b4963ec4` | the upstream `CLOUDHV.fd`, unmodified | BSD-2-Clause-Patent, MIT |
| OpenSSL 3.5.1 | compiled into the firmware (its cryptographic library, used by the iSCSI driver) | Apache-2.0 |
| LZMA SDK 19.00 | compiled into the firmware (LZMA decompression) | public domain |

The pins in the record are checked against the ones the code uses (the
Cloud Hypervisor and firmware digests of the launcher profile, the musl pin
of the toolchain script) by the tests of `hack/third-party-notices`.

The firmware's entry comes from its build description at the pinned commit:
the fork's release workflow builds `OvmfPkg/CloudHv/CloudHvX64.dsc`, which,
of the EDK II submodules, compiles in OpenSSL only. Brotli, Oniguruma,
libfdt, MIPI SyS-T, Mbed TLS, libspdm and jansson are not referenced by that
platform.

Facts a reviewer should know about these components:

- libgcc comes from the build host's GCC, whose version is not pinned. The
  record reproduces the GCC 13.3.0 licence texts. libatomic is not linked.
- Four Rust packages are under MPL-2.0 only: `epoll`, `fdt` and `option-ext`
  in the Cloud Hypervisor lockfile, and `fortanix-sgx-abi` (an SGX-target
  package) in the standard library's.
  MPL-2.0 requires the source of the covered files to be available to
  recipients of the executable; the record's conditions point to their
  crates.io archives at the versions the Cargo.lock pins.
- The accepted licence list of the record is separate from the Go list and
  includes BSD-2-Clause-Patent, MPL-2.0, GPL-3.0-or-later WITH
  GCC-exception-3.1 and the LZMA SDK's public-domain dedication. Whether the
  host bundle redistributes the upstream Cloud Hypervisor binary and firmware
  at all is a maintainer decision that is still open. The bundle's builder
  makes both forms (`--upstream include` or `omit`, with no default); the
  attribution is the same in both and covers the one that includes them.

Not included, and listed as such in the notices: `qemu-img` (its
redistribution has not been reviewed; the prebuilt launcher carries no
qemu-img digest, so the prebuilt bundle supports raw images only, see
[the static qemu-img and its profiles](per-host-agent-development.md#the-static-qemu-img-and-its-profiles-development-builds)),
`ch-remote` and the Linux kernel headers (the launcher includes musl's
headers only).

The Rust runtime entries come from upstream's release workflow at the tag,
which builds `cloud-hypervisor-static` for `x86_64-unknown-linux-musl` with
the Rust 1.89.0 toolchain, and from the binary's `.comment` section, which
names `rustc 1.89.0 (29483883e 2025-08-04)`. The musl version is the one
Rust's own build scripts at that tag use for the target. The binary does not
record it, so the entry assumes the build linked the musl and libunwind that
Rust ships for the target. The records say what could not be determined: for
example, the `.comment` section also names the build machine's GCC 15.2.0,
and whether that GCC's libgcc is linked in is not determined.

### The Rust packages of Cloud Hypervisor

[`hack/third-party-notices/cloud-hypervisor-crates.json`](../hack/third-party-notices/cloud-hypervisor-crates.json)
lists every package of the `Cargo.lock` of the Cloud Hypervisor release tag,
and
[`hack/third-party-notices/rust-std-crates.json`](../hack/third-party-notices/rust-std-crates.json)
every package of the Rust 1.89.0 `library/Cargo.lock` (the standard library's
own dependencies). Each entry has its version, source, the checksum the
`Cargo.lock` pins, the licence its `Cargo.toml` declares, and its licence and
notice files (`AUTHORS` and `COPYRIGHT` files count as notices). Each list is
the whole lockfile, so it also names packages that the x86-64 Linux build
does not compile in (Windows, SGX and UEFI packages, for example). The Rust
code of the binary is therefore covered by every package of the two
lockfiles plus the Rust runtime entries above. Generation refuses a package:

- without a licence file. A package whose only legal file is a notice that
  states its licence needs an entry with a reason in `licenseStatements` of
  `host-components.json`; the three `r-efi` packages have one;
- whose declared licence cannot be met with the accepted list (an `OR` needs
  one accepted operand, an `AND` all of them);
- that declares an `AND` without a licence file whose text matches each
  operand.

The list is generated, not written by hand:

```bash
hack/third-party-notices/update-cloud-hypervisor-crates.sh /tmp/ch-crates
```

For each of the two lockfiles, the script works in three steps:

1. It downloads the lockfile at its tag's commit and accepts it only with its
   pinned SHA-256.
2. It downloads every crates.io package with
   [`hack/fetch-pinned.sh`](../hack/fetch-pinned.sh) and accepts it only with
   the SHA-256 the lockfile pins for it.
3. It reads the archives, without building or running anything.

Some licence files come from the packages' upstream repositories at a pinned
commit, each file pinned by SHA-256 in the script:

- the one git package's files, from its locked commit (the script refuses a
  pin at any other commit);
- the files of the crates.io packages that ship none: five in the Cloud
  Hypervisor lockfile and one in the standard library's.

The notices say so for each of these packages. Both lists are generated in
the download directory and replace the committed ones only when both
succeed. When the Cloud Hypervisor pin moves:

1. Update `CH_VERSION`, `CH_COMMIT` and `CH_LOCK_SHA256`.
2. Update the Rust toolchain of its release workflow: `RUST_VERSION`,
   `RUST_COMMIT` and `RUST_LOCK_SHA256`.
3. Update the file pins.
4. Run the script and review the diff.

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
