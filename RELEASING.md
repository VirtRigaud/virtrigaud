# Releasing VirtRigaud

This document describes how VirtRigaud is released, what a release publishes,
and how to verify it. Releases are made by maintainers
([GOVERNANCE.md](GOVERNANCE.md#release-authority)). Most of the work is done
by the [release workflow](.github/workflows/release.yml) when a tag is pushed.

## Versions

Releases follow [Semantic Versioning](https://semver.org/) and are tagged
`vX.Y.Z`. Release candidates are tagged `vX.Y.Z-rcN` and are published as
GitHub pre-releases. VirtRigaud is pre-1.0: a minor release (`v0.Y.0`) may
include incompatible changes, which are listed in the release notes and in
[docs/upgrading.md](docs/upgrading.md). A patch release (`v0.Y.Z`) contains
fixes and compatible changes. See [docs/compatibility.md](docs/compatibility.md).

The root module, `sdk/` and `proto/` are released together at the same
version; the release workflow tags `sdk/vX.Y.Z` and `proto/vX.Y.Z` on the
release commit ([docs/go-modules.md](docs/go-modules.md)).

## Branches

- `main` is where development happens. Minor releases are prepared from it.
- `release/vX.Y.x` is the maintenance branch of a release line, for example
  `release/v0.4.x`. Patch releases of that line are tagged on it. CI runs on
  `release/**` branches as on `main`.
- Fixes are made on `main` first and then backported to the maintenance
  branch with `git cherry-pick -x`, unless the fix does not apply to `main`.
- Release preparation happens in a pull request against the branch that will
  be tagged.

## Preparing a release

1. **Choose the version.** A patch release for fixes on a maintenance branch;
   a minor release for new features or incompatible changes from `main`.
2. **Check the state of the branch.** CI is green, no pull request intended
   for the release is still open, and there are no unresolved security fixes
   that must be included.
3. **Validate.** Run the local checks and the tests that cover the changes:

   ```bash
   make ci
   make verify-project
   make test-integration
   make helm-lint
   ```

   Release candidates are validated on a non-production lab before the final
   release; the release notes record what was validated and how.
4. **Write the release notes** in `docs/release-notes/vX.Y.Z.md`: highlights,
   compatibility, security, known limitations, validation and upgrade notes.
   Add the upgrade steps to [docs/upgrading.md](docs/upgrading.md) when the
   upgrade needs any action.
5. **Update [CHANGELOG.md](CHANGELOG.md)** for the release.
6. **Set the module versions** and commit them:

   ```bash
   make set-module-versions VERSION=vX.Y.Z
   ```

   Do not edit `charts/virtrigaud/Chart.yaml` or the image tags in
   `charts/virtrigaud/values.yaml`: the release workflow sets the chart
   `version`, `appVersion` and the image tags from the tag.
7. **Merge the preparation pull request.**

## Tagging

From the merged preparation commit:

```bash
make check-module-versions VERSION=vX.Y.Z
git tag -a vX.Y.Z -m "VirtRigaud vX.Y.Z"
git push origin vX.Y.Z
```

Pushing the tag starts the release workflow. To re-run a release by hand
(`workflow_dispatch`), start the workflow from the tag ("Use workflow from:
vX.Y.Z"), not from a branch: the run refuses to build a commit other than the
tag's.

Tags are never moved or deleted once pushed. If a release turns out to be
broken, publish a new patch release.

## What the release workflow does

| Job | What it does |
|-----|--------------|
| Prepare Release | Resolves the tag and checks that the Go module versions match it; stops the release before anything is built if they do not |
| Build and push | Builds the manager, provider and kubectl images for `linux/amd64` and `linux/arm64` and pushes them to GHCR |
| Merge and sign | Creates the multi-architecture image indexes and signs each index and its images with keyless cosign |
| Provenance | Generates SLSA provenance for each image with the SLSA GitHub generator |
| Security Scan Images | Scans the images with Trivy |
| Generate SBOM | Generates an SPDX SBOM for each image with Syft and attaches it to the image as a cosign attestation |
| Build Helm chart | Generates the chart CRDs and packages the chart, with its `LICENSE`, with the release version |
| Build CLI tools | Builds `vrtg`, `vrtg-provider`, `vcts` and `virtrigaud-loadgen` for Linux, macOS and Windows, and checks each binary against its third-party attribution |
| Third-Party Notices | Generates `THIRD_PARTY_NOTICES`, `third-party-components.json` and `LICENSE` for the release files ([docs/licensing.md](docs/licensing.md)) |
| Verify Image Contents | Checks that both architectures of the manager and provider images carry the attribution for their own platform in `/usr/share/licenses/virtrigaud/` |
| Assemble Release Files | Collects the release files, writes `checksums.txt` and runs `hack/verify-release-artifacts.sh` on them (which also fails on a chart archive without `LICENSE`) |
| Sign Checksums | Signs `checksums.txt` with keyless cosign and verifies the bundle against the release workflow identity |
| Create GitHub Release | Re-checks the checksums and publishes the release with the chart, the CLI binaries, the SBOMs, the attribution, `checksums.txt` and its signature bundle |
| Update Helm repository | Adds the chart to the Helm repository served from the `gh-pages` branch: merges its entry into the served index, never replaces a published archive, and checks that every published entry is unchanged |
| Tag Go modules | Tags `sdk/vX.Y.Z` and `proto/vX.Y.Z` on the release commit |

The workflow authenticates to GHCR with the repository's `GITHUB_TOKEN` and
signs with the workflow's OIDC identity. It uses no long-lived signing key.

The token is read-only by default. Each job requests only what it needs:
`packages: write` to push images and attestations, `id-token: write` only in
the jobs that sign or attest (merge and sign, SBOM, provenance, sign
checksums), `security-events: write` only for the scan upload, and
`contents: write` only to publish the release, update `gh-pages` and tag the
Go modules. The jobs that publish the release and sign the checksums run no
repository code.

### Prereleases

A tag with a semver prerelease suffix (`vX.Y.Z-rcN`, `vX.Y.Z-beta.N`,
`vX.Y.Z-alpha.N`) is a prerelease, and only such a tag is
(`hack/release-tag.sh classify`, run by Prepare Release). For a prerelease the
workflow:

- pushes the images as `:X.Y.Z-pre` and `:vX.Y.Z-pre` only: no `latest`,
  `X.Y` or `X` tag, and a check before the push refuses any other tag;
- packages the chart as version `X.Y.Z-pre`, which Helm installs only when
  asked (`--version` or `--devel`), never as the newest chart;
- adds the chart to the Helm repository by merging its entry into the served
  `index.yaml`, refuses to replace an archive already published, and checks
  that every published entry is unchanged (`hack/check-helm-index.py`; the
  same applies to stable releases);
- publishes the GitHub release as a pre-release, which GitHub never marks as
  the latest release;
- tags the Go modules at the prerelease version, which `go get ...@latest`
  does not pick while a release exists.

The `latest` image tag is not a prerelease alias. The CI workflow moves it on
every push to `main`, and a stable release also moves `latest`, `X.Y` and `X`
to its own images. A stable patch tagged on an older maintenance branch
therefore moves `latest` and `X` back to that line: pin a full version
(`X.Y.Z`) or a digest in production.

### Source-only prereleases

A prerelease tag listed in `hack/release-source-only.txt` is source-only
(`hack/release-tag.sh classify` prints `source_only=true`; it refuses a stable
tag in the list). For such a tag the workflow runs Prepare Release (with its
module-version checks), then Create Source-Only Release, which publishes the
GitHub pre-release of the existing tag with no release file (GitHub adds the
source archives) and never marks it latest, then Tag Go Modules. Every job
that builds or publishes an image, a chart, a CLI binary, an SBOM, provenance
or a checksum file is skipped, and so is the Helm repository update:
`hack/release-tag_test.sh` checks that each of those jobs is gated. Add the
tag to the list through a reviewed pull request before you push it.

Release builds never include development-build programs (the `virtrigaud_dev`
build tag). A technology preview that needs them is built by its users from
the tag with `hack/build-dev-preview.sh`, or published by a separate workflow
(see [Development artefacts](#development-artefacts)), which has published
nothing yet and has never run. The guide for users of its files is
[Development preview files](docs/dev-preview-artefacts.md). `hack/release-dev-artefacts.txt` is the list of prerelease tags
that workflow accepts; it lists no tag. `hack/release-tag.sh classify-dev`
refuses a stable tag, a tag that is not listed and a tag that is also
source-only, and the release workflow never reads the list. The `internal/devgate` tests check that no
release path (the release workflow, every CI job but the development test
jobs, composite actions, any Dockerfile, the Makefile release targets) names
the development-artefact channel. See
the [v0.5.0-beta.1 checklist](docs/release-notes/v0.5.0-beta.1-checklist.md)
for the checks of a prerelease run.

The development builds are reproducible. `hack/build-dev-preview.sh` pins the
Go toolchain to the `go` line of `go.mod` (it refuses any other version),
ignores the Go environment file (`GOENV=off`), clears `GOFLAGS` and the other
variables that change the output (it refuses a non-empty `GOFLAGS`, `GOEXPERIMENT` or
`GOFIPS140` reported by `go env`), and builds
with `-trimpath -buildvcs=true`, so one commit gives the same bytes in any
directory. A tree without changes is not built in place: the script checks
the commit out in a new repository without the tags of yours, because the Go
toolchain stamps a module version derived from the tags it finds. A tree with
changes is built in place, recorded as `dirty: true` and stamped as modified in
the programs, whatever the git settings and index flags hide, and in a linked
`git worktree` refused, since the toolchain stamps no commit there. With
`--require-clean` (about the tree only; this script is not a release build) it
also refuses a working tree with uncommitted or untracked files or gitignored
Go sources. To check two builds of one commit, run
`hack/build-dev-preview.sh --compare OUT_A OUT_B`: each directory must be flat,
hold only regular files that match its `checksums-dev.txt`, which must list
exactly those files and every program, and the two must be different
directories; it then prints the first program whose digest differs, and exits 0
only when every digest is identical. `BUILD-INFO-dev.txt` records the pins. The CI workflow's
development-build test job builds twice, in two clones with separate build
caches, and compares.

### Development artefacts

`.github/workflows/release-dev.yml` builds, compares, signs and attests the
development-preview files of a listed prerelease. It is started by hand from
the tag. By default it is a rehearsal; with `publish=true` it also pushes two
images to `ghcr.io/virtrigaud/virtrigaud-dev/` and adds the files to the
existing GitHub prerelease. A rehearsal needs the maintainer's explicit approval
too: its files are public artefacts of the run, and its signatures stay in the
public transparency log. The tag must be in `hack/release-dev-artefacts.txt`
before it is created, because the workflow reads the list at the tag.

Before the first tag is listed, settle how the registry answers for the two
image packages, `virtrigaud-dev/manager` and
`virtrigaud-dev/provider-cloudhypervisor`, which do not exist yet. The
workflow accepts only "manifest unknown" and "name unknown" as "no such tag" and
stops on anything else, and an anonymous request for them is answered with
"denied". If a workflow's token gets the same answer, the first publication stops
before it pushes anything, and the tag's workflow cannot be corrected. A rehearsal
does not reach this check. So either find out what an Actions token of this
repository with `packages: write` gets for a package that does not exist, or have
the maintainer create both packages and give this repository write access to them.

The files are signed with one identity, exactly:

```text
https://github.com/VirtRigaud/virtrigaud/.github/workflows/release-dev.yml@refs/tags/vX.Y.Z-beta.N
```

with the issuer `https://token.actions.githubusercontent.com`. Check
`checksums-dev.txt` with `cosign verify-blob --bundle checksums-dev.txt.bundle`,
and any file with `cosign verify-blob-attestation --new-bundle-format --type
slsaprovenance1 --bundle provenance-dev.sigstore.json`, both with
`--certificate-identity` and `--certificate-oidc-issuer`. The provenance of the
files is a statement this workflow writes and signs itself: it is not SLSA
Build L3, and `slsa-verifier` does not accept it.

The two images are signed by digest with the same identity, and carry an SPDX
SBOM attestation signed with it. Their provenance is made by the SLSA container
generator (`generator_container_slsa3.yml` v2.1.0), so `slsa-verifier
verify-image` checks it. The commands, for a user, are in
[Development preview files](docs/dev-preview-artefacts.md#verify).

The workflow never deletes or replaces anything, so a publishing run that fails
part-way is finished by hand:

- **Before `upload-assets` started:** the release is unchanged. Re-run the failed
  jobs. An image that was pushed is accepted if it has the same digest.
- **`upload-assets` failed part-way:** remove the files the run added (names of
  `checksums-dev.txt`, that file, its `.bundle` and
  `provenance-dev.sigstore.json`) from the prerelease, and nothing else. Then
  re-run the failed jobs: the upload runs only if the release is again what it
  was.
- **`verify-upload` failed:** treat the release as changed by somebody else.
  Compare it with the run's artefact `dev-release-before` before anything else.

## Release artefacts

| Artefact | Where |
|----------|-------|
| Container images `manager`, `provider-vsphere`, `provider-libvirt`, `provider-proxmox`, `kubectl` | `ghcr.io/virtrigaud/virtrigaud/<name>:vX.Y.Z` |
| Image signatures, SBOM attestations, SLSA provenance | Stored with the images in GHCR |
| Helm chart | The Helm repository at `https://virtrigaud.github.io/virtrigaud`, and the GitHub release |
| CLI binaries | The GitHub release |
| SBOMs (SPDX JSON) | The GitHub release, and as image attestations |
| `checksums.txt` (SHA-256) and `checksums.txt.bundle` | The GitHub release |
| `THIRD_PARTY_NOTICES`, `third-party-components.json`, `LICENSE` | The GitHub release, for the CLI binaries and the images together |
| Per-image attribution | `/usr/share/licenses/virtrigaud/` in the manager and provider images; `/usr/share/licenses/kubernetes/` (the Kubernetes `LICENSE` and `LICENSES/` tree) and `/usr/share/licenses/virtrigaud/LICENSE` in the `kubectl` image (see [docs/licensing.md](docs/licensing.md#container-images-and-bundled-tools)) |
| Chart licence | `LICENSE` in each chart archive |

## Verifying a release

The website describes verification in full:
[Verify signatures, SBOMs and provenance](https://virtrigaud.io/docs/security/supply-chain/).
In short:

```bash
VERSION=vX.Y.Z
IMAGE=ghcr.io/virtrigaud/virtrigaud/manager:${VERSION}
ISSUER=https://token.actions.githubusercontent.com
ID_RE='(?i)^https://github\.com/virtrigaud/virtrigaud/\.github/workflows/release\.yml@refs/tags/v'

# Image signature and SBOM attestation
cosign verify "$IMAGE" --certificate-identity-regexp "$ID_RE" --certificate-oidc-issuer "$ISSUER"
cosign verify-attestation "$IMAGE" --type spdxjson \
  --certificate-identity-regexp "$ID_RE" --certificate-oidc-issuer "$ISSUER"

# SLSA provenance
slsa-verifier verify-image ghcr.io/virtrigaud/virtrigaud/manager@sha256:<digest> \
  --source-uri github.com/VirtRigaud/virtrigaud
```

For downloaded files, from a release that publishes `checksums.txt.bundle`
(releases after v0.4.3). The signing identity is the release workflow at the
release tag, issued by GitHub Actions:

```bash
gh release download "$VERSION" -R VirtRigaud/virtrigaud \
  -p checksums.txt -p checksums.txt.bundle -p vrtg-linux-amd64

# 1. The manifest was signed by this release's workflow run.
cosign verify-blob checksums.txt --bundle checksums.txt.bundle \
  --certificate-identity-regexp "${ID_RE}$(printf %s "${VERSION#v}" | sed 's/\./\\./g')\$" \
  --certificate-oidc-issuer "$ISSUER"

# 2. The file you downloaded has an entry, and it matches.
grep '  vrtg-linux-amd64$' checksums.txt | sha256sum --check --strict
```

Both commands exit non-zero on failure. The second fails when the file was
modified, and also when `checksums.txt` has no entry for it (`sha256sum`
then reads no checksum line). To check every file in a directory of
downloads at once, use `sha256sum --check --ignore-missing --strict
checksums.txt`: it fails on a modified file or when no listed file is
present, but it does not report downloaded files that have no entry.

In v0.4.3 and earlier, `checksums.txt` is not signed and lists build paths
rather than file names; the website page above shows how to check a file
against it.

## Rehearsing the release files

`make verify-release-artifacts` builds the standalone release files locally
with the release flags, generates the attribution, writes and verifies
`checksums.txt`, signs it with a throwaway cosign key without the
transparency log, and checks that a modified binary and a modified manifest
are rejected. It publishes nothing and uses no release credential. Set
`RELEASE_REHEARSAL_DIR` to keep the output.

It does not cover the container images, keyless signing with the release
workflow identity, the transparency log entry or publication. Those are
exercised only by a release run; check them on the first release candidate
after a change to the release workflow.

## After the release

- Check that the release page lists every artefact and that the images,
  signatures and attestations verify as above.
- Update the website for the release (version, install commands, upgrade
  guide) in its repository,
  [projectbeskar/virtrigaud-website](https://github.com/projectbeskar/virtrigaud-website).
- Merge the maintenance branch's release changes back into `main` where they
  apply (release notes, changelog, upgrade guide).
- For a security release, publish the GitHub security advisory
  ([SECURITY.md](SECURITY.md)).

## When a release fails

- **A job fails before the GitHub release is created:** fix the cause, then
  re-run the failed jobs, or re-run the workflow from the tag. Images may
  already have been pushed under the release tag; a re-run builds, pushes and
  signs them again.
- **The fix needs a code change:** do not move the tag. Merge the fix and
  release the next patch version, or the next release candidate.
- **A published release is broken:** mark the GitHub release as such in its
  notes, and publish a new patch release. Do not delete published images or
  tags that users may already depend on.

## Maintainer checklist

- [ ] CI is green on the branch to be tagged
- [ ] `make ci`, `make verify-project`, `make helm-lint` pass locally
- [ ] `make verify-notices` and `make verify-release-artifacts` pass locally
- [ ] Release notes in `docs/release-notes/vX.Y.Z.md`
- [ ] `docs/upgrading.md` updated if the upgrade needs any action
- [ ] `CHANGELOG.md` updated
- [ ] `make set-module-versions VERSION=vX.Y.Z` committed
- [ ] Preparation pull request merged
- [ ] `make check-module-versions VERSION=vX.Y.Z` passes on the merged commit
- [ ] Tag pushed and the release workflow succeeded
- [ ] Release page complete, including `THIRD_PARTY_NOTICES`, `third-party-components.json`, `LICENSE` and `checksums.txt.bundle`
- [ ] Images, image attribution and checksums verified as above
- [ ] For a release with the per-host agent (v0.5.0 prereleases and later): its operation stores added, as [the stores' README](internal/agent/opstore/testdata/release-stores/README.md#adding-a-release) says, and its agent API version added to `publishedAgents` in `internal/providers/cloudhypervisor/hello_version_test.go`
- [ ] Website updated
- [ ] Maintenance branch changes merged back into `main` where they apply
- [ ] Security advisory published, for a security release
