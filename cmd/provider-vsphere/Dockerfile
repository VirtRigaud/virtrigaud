# Build stage for vSphere provider (pure Go, no CGO)
ARG BUILDER_IMAGE=golang:1.26.12-bookworm
ARG BASE_IMAGE=debian:bookworm-slim
FROM ${BUILDER_IMAGE} AS builder

WORKDIR /workspace

# Copy go mod files and local modules (needed for replace directives)
COPY go.mod go.mod
COPY go.sum go.sum
COPY proto/ proto/
COPY sdk/ sdk/

ARG GOPROXY=""
ENV GOPROXY=${GOPROXY}
ARG GOINSECURE=""
ENV GOINSECURE=${GOINSECURE}
ARG GOPRIVATE=""
ENV GOPRIVATE=${GOPRIVATE}
ARG GOSUMDB="sum.golang.org"
ENV GOSUMDB=${GOSUMDB}

COPY *.crt /etc/ssl/certs/
RUN update-ca-certificates

# cache deps before building and copying source so that we don't need to re-download as much
# and so that source changes don't invalidate our downloaded layer
RUN go mod download

# Copy source code
COPY cmd/provider-vsphere/ cmd/provider-vsphere/
COPY api/ api/
COPY internal/ internal/

# Protobuf files are already generated in proto/rpc/
# No need to regenerate them during Docker build

# Build the provider binary (no CGO needed for vSphere)
ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev
ARG GIT_SHA=unknown
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build \
    -ldflags "-X github.com/projectbeskar/virtrigaud/internal/version.Version=${VERSION} -X github.com/projectbeskar/virtrigaud/internal/version.GitSHA=${GIT_SHA}" \
    -a -o provider-vsphere cmd/provider-vsphere/main.go

# Third-party attribution for this image: the licence, NOTICE and patent
# files of every Go module compiled into the binary, the Go standard
# library's licence and VirtRigaud's own licence (docs/licensing.md). The
# platform is read from the binary, and the binary is checked against the
# result, so the build fails if a compiled-in module is not attributed. The
# go command's own GOOS/GOARCH/CGO_ENABLED are unset so that the generator
# runs on the build host.
COPY LICENSE LICENSE
COPY hack/third-party-notices/ hack/third-party-notices/
RUN env -u GOOS -u GOARCH -u CGO_ENABLED go run ./hack/third-party-notices generate \
      -component provider-vsphere -binary provider-vsphere -o /out/licenses

# Runtime stage - use Debian slim for qemu-img support
FROM ${BASE_IMAGE} as runtime

# Install qemu-img and CA certificates, then upgrade any installed packages
# to pick up security fixes that may not yet be baked into the base image
# layer (matches the pattern used in cmd/provider-libvirt/Dockerfile).
# qemu-block-extra ships qemu's block-nfs.so (libnfs) driver, which the
# ADR-0006 Slice 4 NFS migration backend uses to read/write nfs:// directly
# from the pod's qemu-img — without it, qemu-img cannot open an nfs:// URL.
RUN apt-get update && apt-get install -y \
    qemu-utils \
    qemu-block-extra \
    ca-certificates \
    && apt-get upgrade -y \
    && rm -rf /var/lib/apt/lists/* \
    && echo "DEBIAN BUILD SUCCESS - QEMU-IMG AVAILABLE" \
    && which qemu-img \
    && qemu-img --version

# Create non-root user
RUN groupadd -r app -g 65532 && \
    useradd -r -g app -u 65532 -m -d /home/app -s /bin/bash app

# Copy the binary from builder stage
COPY --from=builder /workspace/provider-vsphere /usr/local/bin/provider-vsphere
COPY --from=builder /out/licenses/provider-vsphere/ /usr/share/licenses/virtrigaud/

# Switch to non-root user
USER 65532:65532

# Expose gRPC and metrics ports
EXPOSE 9443 8080

ENTRYPOINT ["/usr/local/bin/provider-vsphere"]
