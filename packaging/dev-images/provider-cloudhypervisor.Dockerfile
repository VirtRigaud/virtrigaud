# Development image of the clustered Cloud Hypervisor Provider: NOT FOR
# PRODUCTION USE and not a release artefact. No release image of this Provider
# exists. hack/build-dev-images.sh builds it from the output of
# hack/build-dev-preview.sh. No release workflow publishes it; only
# .github/workflows/release-dev.yml can, as
# virtrigaud-dev/provider-cloudhypervisor, for a prerelease that
# hack/release-dev-artefacts.txt lists (none yet; the workflow has never run).
#
# It only copies prebuilt files: the build context is a directory the script
# stages with the development program and its attribution, not the repository.
# internal/devgate checks that this file runs no command and fetches nothing
# but the base image. The program is static, so the base is the manager
# image's (distroless static, pinned by digest), not the Debian base of the
# release providers, which need programs from Debian packages.
FROM gcr.io/distroless/static:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5

ARG VERSION
ARG REVISION

LABEL org.opencontainers.image.title="virtrigaud-dev/provider-cloudhypervisor" \
      org.opencontainers.image.description="VirtRigaud clustered Cloud Hypervisor Provider, development build. NOT FOR PRODUCTION USE. Not a release artefact." \
      org.opencontainers.image.source="https://github.com/VirtRigaud/virtrigaud" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.version="${VERSION}" \
      org.opencontainers.image.revision="${REVISION}"

WORKDIR /
COPY --chown=0:0 --chmod=0755 provider-cloudhypervisor-dev-linux-amd64 /usr/local/bin/provider-cloudhypervisor
# No --chmod here: it would also apply to the directories COPY creates, and
# 0644 would close them to the image's user. The script stages the files 0644.
COPY --chown=0:0 LICENSE THIRD_PARTY_NOTICES third-party-components.json /usr/share/licenses/virtrigaud/
USER 65532:65532

ENTRYPOINT ["/usr/local/bin/provider-cloudhypervisor"]
