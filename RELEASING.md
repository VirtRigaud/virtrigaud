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
| Build Helm chart | Generates the chart CRDs and packages the chart with the release version |
| Build CLI tools | Builds `vrtg`, `vrtg-provider`, `vcts` and `virtrigaud-loadgen` for Linux, macOS and Windows |
| Create GitHub Release | Publishes the release with the chart, the CLI binaries, the SBOMs, `checksums.txt` and its signature bundle |
| Update Helm repository | Adds the chart to the Helm repository served from the `gh-pages` branch |
| Tag Go modules | Tags `sdk/vX.Y.Z` and `proto/vX.Y.Z` on the release commit |

The workflow authenticates to GHCR with the repository's `GITHUB_TOKEN` and
signs with the workflow's OIDC identity. It uses no long-lived signing key.

## Release artefacts

| Artefact | Where |
|----------|-------|
| Container images `manager`, `provider-vsphere`, `provider-libvirt`, `provider-proxmox`, `kubectl` | `ghcr.io/virtrigaud/virtrigaud/<name>:vX.Y.Z` |
| Image signatures, SBOM attestations, SLSA provenance | Stored with the images in GHCR |
| Helm chart | The Helm repository at `https://virtrigaud.github.io/virtrigaud`, and the GitHub release |
| CLI binaries | The GitHub release |
| SBOMs (SPDX JSON) | The GitHub release, and as image attestations |
| `checksums.txt` (SHA-256) and `checksums.txt.bundle` | The GitHub release |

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
(releases after v0.4.3):

```bash
gh release download "$VERSION" -R VirtRigaud/virtrigaud \
  -p checksums.txt -p checksums.txt.bundle -p vrtg-linux-amd64

cosign verify-blob checksums.txt --bundle checksums.txt.bundle \
  --certificate-identity-regexp "$ID_RE" --certificate-oidc-issuer "$ISSUER"
sha256sum --check --ignore-missing checksums.txt
```

In v0.4.3 and earlier, `checksums.txt` is not signed and lists build paths
rather than file names; the website page above shows how to check a file
against it.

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
- [ ] Release notes in `docs/release-notes/vX.Y.Z.md`
- [ ] `docs/upgrading.md` updated if the upgrade needs any action
- [ ] `CHANGELOG.md` updated
- [ ] `make set-module-versions VERSION=vX.Y.Z` committed
- [ ] Preparation pull request merged
- [ ] `make check-module-versions VERSION=vX.Y.Z` passes on the merged commit
- [ ] Tag pushed and the release workflow succeeded
- [ ] Release page complete; images and checksums verified
- [ ] Website updated
- [ ] Maintenance branch changes merged back into `main` where they apply
- [ ] Security advisory published, for a security release
