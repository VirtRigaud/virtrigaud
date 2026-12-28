# Development preview files

This guide is for an operator who downloads the development files of a
prerelease: how to check them, install them, upgrade them and remove them, and
what they do not give you.

**Status.** The workflow that makes these files,
[`release-dev.yml`](../.github/workflows/release-dev.yml), has never run on
GitHub. No prerelease tag is listed for it in
[`hack/release-dev-artefacts.txt`](../hack/release-dev-artefacts.txt), so it
refuses every tag today, and nothing has been published. **v0.5.0-beta.1 is
source-only: it has no such files.** For that tag, build the programs from source as its
[release notes](release-notes/v0.5.0-beta.1.md) say: the commands under
[Build it yourself](#build-it-yourself) are for later tags, and that tag has no
scripts for the host bundle or the images. Everything below describes what a
later prerelease will have if its tag is listed and the workflow is run with
`publish=true`. The verification commands have not been run against real
signatures or a real registry (see [What was tested](#what-was-tested)).

These are **development builds, not for production use** (see
[Limits](#limits)).

## What the files are

Every name says `dev`, so none can be taken for a release file. `TAG` is the
prerelease tag, for example `vX.Y.Z-beta.N`.

| Files in the GitHub prerelease | What it is |
|--------------------------------|------------|
| `manager-dev-linux-amd64`, `provider-cloudhypervisor-dev-linux-amd64`, `vrtg-dev-linux-amd64`, `vrtg-agent-dev-linux-amd64`, `vrtg-authority-signer-dev-linux-amd64` | The five development-build programs (Go build tag `virtrigaud_dev`), for linux/amd64. |
| `virtrigaud-host-dev-TAG-linux-amd64-without-upstream.tar.gz` | The host bundle as a tarball: the per-host agent, its helper and launcher, the systemd units, the host component manifests. |
| `virtrigaud-host-dev-TAG-x86-64-without-upstream.raw` | The same files as a systemd system extension image. |
| `sbom-dev-<file>.spdx.json` | One SPDX SBOM for each of the seven files above. |
| `THIRD_PARTY_NOTICES-dev`, `third-party-components-dev.json`, `LICENSE-dev` | Third-party attribution of all development builds. |
| `BUILD-INFO-dev.txt` | Version (`TAG+dev`), commit, toolchain. |
| `checksums-dev.txt` | SHA-256 of every file above (18 files). Not listed in itself, nor are the next two. |
| `checksums-dev.txt.bundle` | Cosign signature bundle of `checksums-dev.txt`. |
| `provenance-dev.sigstore.json` | Signed provenance statement for every file above and `checksums-dev.txt`. |

Two container images, in a separate namespace from the release images:

- `ghcr.io/virtrigaud/virtrigaud-dev/manager:TAG-dev`
- `ghcr.io/virtrigaud/virtrigaud-dev/provider-cloudhypervisor:TAG-dev`

The release files of the same tag, if it has any (`checksums.txt` and so on),
are separate and are not changed by these.

### What is deliberately absent

- **qemu-img.** Its redistribution has not been reviewed, and the launcher
  refuses every qemu-img. The bundle supports **raw disk images only**. For
  qcow2 you must build qemu-img, the launcher and the helper from source.
- **The upstream Cloud Hypervisor binary and its firmware.** The workflow
  builds with `--upstream omit` (the `without-upstream` in the file names)
  because whether the project redistributes them is not decided. You fetch
  both yourself. The bundle's `BUILD-INFO.txt` (in
  `/usr/share/doc/virtrigaud-host-dev/` once installed, or inside the archive)
  gives, for each, the URL, the install path, the mode and the SHA-256 it must
  have. The launcher refuses any other file, and the host stays not Ready
  until both are in place.
- **Trust configuration, keys, certificates, `/etc` content, enablement
  links.** All of it is yours to provide.

## Verify

Signing is keyless. The identity is the workflow file at the tag, issued by
GitHub Actions:

```bash
TAG=vX.Y.Z-beta.N
ID="https://github.com/VirtRigaud/virtrigaud/.github/workflows/release-dev.yml@refs/tags/${TAG}"
ISSUER=https://token.actions.githubusercontent.com
```

The workflow uses cosign v2.6.3. Use that version: cosign 2.2.2 has no
`--new-bundle-format` flag, which the provenance check needs.

### Files

```bash
gh release download "$TAG" -R VirtRigaud/virtrigaud \
  -p 'checksums-dev.txt*' -p 'provenance-dev.sigstore.json' \
  -p 'virtrigaud-host-dev-*' -p '*-dev-linux-amd64' -p 'BUILD-INFO-dev.txt'

# 1. The list was signed by this workflow, run from this tag.
cosign verify-blob --bundle checksums-dev.txt.bundle \
  --certificate-identity "$ID" --certificate-oidc-issuer "$ISSUER" checksums-dev.txt

# 2. Each downloaded file that the list names matches it.
sha256sum --check --strict --ignore-missing checksums-dev.txt

# 3. The provenance names the file, and this workflow signed it.
(
  set -e
  for f in virtrigaud-host-dev-*; do
    cosign verify-blob-attestation --bundle provenance-dev.sigstore.json --new-bundle-format \
      --type slsaprovenance1 --certificate-identity "$ID" --certificate-oidc-issuer "$ISSUER" "$f"
  done
)
```

Each step exits non-zero on failure, and step 3 stops at the first file that
fails. Do not use any file unless all three passed. Step 2 fails if a downloaded file was
changed, or if none of the listed files is present. It does not report a
downloaded file that has no line in the list. To check one file, use
`grep ' <name>$' checksums-dev.txt | sha256sum --check --strict`: it fails when
there is no line.

The provenance is a SLSA v1 statement that the workflow writes and signs
itself. It is **not SLSA Build L3**, and `slsa-verifier` does not accept it.
It records the workflow, the tag, the commit and the run. It does not prove
more than the workflow's identity does.

### Images

Get the digest of the tag, then check the signature, the SBOM attestation and
the provenance, all against that digest:

```bash
(
  set -e
  for c in manager provider-cloudhypervisor; do
    IMG=ghcr.io/virtrigaud/virtrigaud-dev/$c
    DIGEST="$(crane digest "$IMG:${TAG}-dev")"

    cosign verify "$IMG@$DIGEST" \
      --certificate-identity "$ID" --certificate-oidc-issuer "$ISSUER"
    cosign verify-attestation "$IMG@$DIGEST" --type spdxjson \
      --certificate-identity "$ID" --certificate-oidc-issuer "$ISSUER"
    slsa-verifier verify-image "$IMG@$DIGEST" \
      --source-uri github.com/VirtRigaud/virtrigaud --source-tag "$TAG"
    echo "verified: $IMG@$DIGEST"
  done
)
```

The block stops at the first failure. Use only an image for which it printed
`verified:`, by that digest.

The image signature and the SBOM attestation use the same identity as the
files. The image provenance is different: it comes from the SLSA container
generator (`generator_container_slsa3.yml`, v2.1.0), so `slsa-verifier` checks
it, as for the release images.

### What this proves, and what it does not

It proves that the workflow of this repository, started from this tag, made
the files, and that its two separate builds (same runner image and toolchain)
had identical digests. It does not prove that the maintainer published them: a
rehearsal of the workflow signs its files with the same identity, so take the
files from the GitHub prerelease. It does not prove the source is free of faults, and nobody outside
the project has reviewed these builds. The signatures are entries in the
public transparency log.

## Build it yourself

The builds are reproducible: the same commit gives the same bytes in any
directory, with the same Go toolchain (the `go` line of `go.mod`; the script
refuses any other). The host bundle also depends on gcc, and the image on
`mksquashfs` 4.5, 4.5.1 or 4.6.1 (the workflow pins squashfs-tools
1:4.5-3build1). The workflow uses an Ubuntu 22.04
runner; another gcc gives other bundle bytes.

To check the programs against the download, rebuild them from the tag in a
clean checkout and compare. Use the `checksums-dev.txt` you verified above.
Before you run anything from the clone, check that `git rev-parse HEAD` prints
the commit in the verified `BUILD-INFO-dev.txt`:

```bash
git clone --branch "$TAG" https://github.com/VirtRigaud/virtrigaud && cd virtrigaud
git rev-parse HEAD   # must be the commit in the verified BUILD-INFO-dev.txt
hack/build-dev-preview.sh --require-clean "$TAG" ../out/preview

(cd ../out/preview && sha256sum -- *-dev-linux-amd64 BUILD-INFO-dev.txt) | sort > ../out/mine.txt
grep -E ' (BUILD-INFO-dev\.txt|[a-z-]+-dev-linux-amd64)$' /path/to/checksums-dev.txt | sort | diff ../out/mine.txt -
```

No output from `diff` means the five programs and `BUILD-INFO-dev.txt` are
byte for byte the same. The workflow builds the bundle and the images with:

```bash
hack/build-host-bundle.sh --upstream omit --sysext --preview ../out/preview "$TAG" ../out/bundle
hack/build-dev-images.sh ../out/preview ../out/images   # needs Docker with buildx
```

`build-host-bundle.sh` downloads the upstream files into
`bin/host-bundle-downloads` to take their digests, and the musl source for
the launcher's toolchain, and accepts each only with its pinned SHA-256. For a bundle you have downloaded, also run
`hack/verify-host-bundle.sh <bundle>` in that clean checkout; it checks the
bundle against the source tree without mounting or executing anything.
For a tag
that has no such files, building from source is the only way to get them, as far
as the scripts exist at that tag.

## Install

The install, upgrade and removal steps are in
[`packaging/host-bundle/README`](../packaging/host-bundle/README), which is also
installed with the bundle. Read it before you start; this guide does not repeat
it. What to know first:

- **Requirements:** x86-64; Linux 6.8 or newer (the agent refuses to start on an
  older kernel); systemd 249 or newer for the tarball; **systemd 255 or newer for
  the image**, plus squashfs (with zlib) and overlayfs in the kernel. Do not use
  the image on systemd 252 to 254.
- **Use one form per host**, the tarball or the image, never both.
- **Give every manager the component allow-list first**, printed by
  `hack/verify-host-bundle.sh --allow-list <bundle> > allow-list.json`. A host is
  not Ready until the allow-list has all four components the host reports.
- **Install the upstream Cloud Hypervisor files** named in `BUILD-INFO.txt`, and
  the trust configuration, before you merge an image.
- The bundle creates four system users with fixed ids (564 to 567) at the next
  boot, or with an image possibly as soon as it is merged; check that they are
  free before you install.
- A tarball install is extracted as root over `/`; an image is installed as
  `/var/lib/extensions/virtrigaud-host-dev.raw`, exactly that name.
- The host-side steps (enrolment, helper configuration, drop-in files) are in
  [Per-host agent: development builds](per-host-agent-development.md#host-bundle-development-builds)
  and [Clustered Provider for per-host agents](clustered-agent-provider-development.md).

## Upgrade and remove

Upgrade: give every manager an allow-list with the entries of both bundles
first (a new image always needs one), put the new files in place as in the
README, then reload systemd and restart the agent and the helpers. An upgrade
that changes the launcher or Cloud Hypervisor was not tested. Remove: move or
delete the host's VMs, disable the units, then remove the files. It leaves the
four users, their directories, and what you created (trust configuration,
`/etc/virtrigaud/`, the upstream files). The exact commands are in the
sections "Upgrade" and "Removal" of the README.

## Limits

- **Development builds, not for production use.** Release builds of the same
  version refuse these features. Nothing here is a claim of production
  readiness or of compliance with any standard, and regulated environments are
  not qualified.
- **Not independently verified.** The reviews were done inside the project.
- **Nested hosts only so far.** Everything was run on nested virtual machines
  (Ubuntu 24.04, Linux 6.8, systemd 255). Not tested: physical
  hardware, more than one host, other systemd versions, the
  `without-upstream` form of the bundle, an upgrade that changes the launcher or
  Cloud Hypervisor. The README's "What was tested" lists the rest.
- **Raw disk images only** (no qemu-img).
- **The bundle itself is not signed inside**: the signature covers the list
  `checksums-dev.txt`, so check the file before you copy it to a host. No host
  checks where an image came from.
- **x86-64 only.**

## What was tested

Nothing in the publishing path has run on GitHub. What has been run, locally:

- `hack/release-rehearsal.sh --dev`, which writes and checks a set of small
  made-up files: `checksums-dev.txt`, the file-set checks of
  `hack/verify-release-artifacts.sh --dev`, the checks of a made-up release
  before and after a made-up upload, and the refusals (a modified program, a
  qemu-img, a second upload). It signs with a throwaway key only when the
  installed cosign can sign a statement.
- `sha256sum --check` and the program comparison above, on such files.

Not run: any keyless signature or its verification, the transparency log, the
registry commands (`crane`, `cosign verify`, `slsa-verifier`), a download from
a GitHub release, and the workflow itself. The build scripts it calls (programs,
images, host bundle) do run in the CI workflow, which publishes nothing.

## See also

- [RELEASING.md](../RELEASING.md#development-artefacts): how a maintainer runs
  the workflow, and what to do when a publishing run fails part-way.
- [Licensing](licensing.md#development-builds): attribution of the development
  builds.
- [`packaging/host-bundle/README`](../packaging/host-bundle/README).
