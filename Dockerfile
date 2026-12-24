# The build stage always runs on the builder's own architecture and Go cross-compiles for
# the target, and the final stage has no RUN, so multi-arch builds need no emulation.
FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine AS build-stage

ARG TARGETOS TARGETARCH

WORKDIR /app

COPY go.mod go.sum ./
RUN go mod download

COPY ./ ./

RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -o /app/nova *.go
RUN chmod +x /app/nova
RUN rm -rf /go

# OpenShift's restricted-v2 SCC runs the container as a random UID in group 0, so HOME
# is writable by group 0 as well as by the image's own user.
RUN mkdir -p /rootfs/home/nonroot && chown -R 5000:0 /rootfs/home && chmod -R g=u /rootfs/home

# Red Hat UBI: certification needs a UBI base, the labels below and /licenses.
# ubi-micro still has /bin/sh, which Nudgebee's scan Job uses to run ./nova.
FROM registry.access.redhat.com/ubi9/ubi-micro AS release-stage

ARG IMAGE_VERSION=0.0.0
ARG IMAGE_RELEASE=1
LABEL name="nova" \
      maintainer="nudgebee" \
      vendor="nudgebee" \
      version="${IMAGE_VERSION}" \
      release="${IMAGE_RELEASE}" \
      summary="Helm chart update finder" \
      description="Find outdated or deprecated Helm charts running in your cluster (Nudgebee fork of FairwindsOps/nova)." \
      org.opencontainers.image.title="nova" \
      org.opencontainers.image.description="Find outdated or deprecated Helm charts running in your cluster (Nudgebee fork of FairwindsOps/nova)." \
      org.opencontainers.image.source="https://github.com/nudgebee/nova" \
      org.opencontainers.image.url="https://github.com/nudgebee/nova" \
      org.opencontainers.image.vendor="Nudgebee, Inc." \
      org.opencontainers.image.licenses="Apache-2.0" \
      io.nudgebee.upstream.source="https://github.com/FairwindsOps/nova"

# A static Go binary resolves the current user from USER and HOME when the UID is not in
# /etc/passwd, which is always the case for a random UID.
ENV HOME=/home/nonroot USER=nonroot

COPY --from=build-stage /rootfs/ /
COPY --from=build-stage /etc/ssl/certs/ca-certificates.crt /etc/pki/tls/certs/ca-bundle.crt
COPY LICENSE NOTICE /licenses/

WORKDIR /app
COPY --from=build-stage /app/nova /app/nova

USER 5000
