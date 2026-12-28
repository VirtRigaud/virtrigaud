# Development image of the manager: NOT FOR PRODUCTION USE and not a release
# artefact. hack/build-dev-images.sh builds it from the output of
# hack/build-dev-preview.sh. No release workflow publishes it; only
# .github/workflows/release-dev.yml can, as virtrigaud-dev/manager, for a
# prerelease that hack/release-dev-artefacts.txt lists (none yet; the workflow
# has never run). The release image is build/Dockerfile.manager.
#
# It only copies prebuilt files: the build context is a directory the script
# stages with the development program and its attribution, not the repository.
# internal/devgate checks that this file runs no command and fetches nothing
# but the base image, which is the release manager image's base pinned by
# digest.
FROM gcr.io/distroless/static:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5

ARG VERSION
ARG REVISION

LABEL org.opencontainers.image.title="virtrigaud-dev/manager" \
      org.opencontainers.image.description="VirtRigaud manager, development build. NOT FOR PRODUCTION USE. Not a release artefact." \
      org.opencontainers.image.source="https://github.com/VirtRigaud/virtrigaud" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.version="${VERSION}" \
      org.opencontainers.image.revision="${REVISION}"

WORKDIR /
COPY --chown=0:0 --chmod=0755 manager-dev-linux-amd64 /manager
# No --chmod here: it would also apply to the directories COPY creates, and
# 0644 would close them to the image's user. The script stages the files 0644.
COPY --chown=0:0 LICENSE THIRD_PARTY_NOTICES third-party-components.json /usr/share/licenses/virtrigaud/
USER 65532:65532

ENTRYPOINT ["/manager"]
