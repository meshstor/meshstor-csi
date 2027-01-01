# Copyright 2025, 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

# Build the manager binary. Both base images are Docker's official images,
# pulled from their Amazon ECR Public copy instead of Docker Hub.
FROM public.ecr.aws/docker/library/golang:1.25-alpine AS builder
ARG TARGETOS
ARG TARGETARCH
ARG GIT_COMMIT
ARG DRIVER_VERSION
ARG BUILD_DATE

WORKDIR /workspace
# Copy the Go Modules manifests
COPY go.mod go.mod
COPY go.sum go.sum
# cache deps before building and copying source so that we don't need to re-download as much
# and so that source changes don't invalidate our downloaded layer
RUN go mod download

RUN apk add --no-cache musl-dev gcc util-linux-dev util-linux-static
RUN apk add --no-cache git make linux-headers coreutils

# Copy the go source
COPY cmd/ cmd/
COPY api/ api/
COPY pkg/ pkg/
COPY internal/ internal/

# Build
# the GOARCH has not a default value to allow the binary be built according to the host where the command
# was called. For example, if we call make docker-build in a local env which has the Apple Silicon M1 SO
# the docker BUILDPLATFORM arg will be linux/arm64 when for Apple x86 it will be linux/amd64. Therefore,
# by leaving it empty we can ensure that the container and binary shipped on it will have the same platform.
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -a \
    -ldflags "-X github.com/meshstor/meshstor-csi/internal/csidriver.driverVersion=${DRIVER_VERSION} \
              -X github.com/meshstor/meshstor-csi/internal/csidriver.gitCommit=${GIT_COMMIT} \
              -X github.com/meshstor/meshstor-csi/internal/csidriver.buildDate=${BUILD_DATE}" \
    -o manager cmd/main.go

RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -a \
    -o meshstor-cleanup ./cmd/meshstor-cleanup/

RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -a \
    -o csi-client ./cmd/csi-client/

# Build mdadm
RUN git clone --depth 1 https://github.com/meshstor/mdadm /workspace/mdadm
# VERSION is set explicitly: the Makefile derives it from `git describe`, which
# fails on this tagless shallow clone ("fatal: No names found") once per compiled
# file and leaves the binary reporting the bare upstream fallback. Take the base
# from that same fallback and mark the fork build via EXTRAVERSION.
# NO_LIBUDEV: only `mdadm --monitor` calls libudev, and the driver never runs it.
RUN cd /workspace/mdadm && git log -n 1 && make \
    VERSION="$(sed -n 's/^#define VERSION "\(.*\)"/\1/p' ReadMe.c)" \
    EXTRAVERSION="meshstor-$(git rev-parse --short HEAD)" \
    CXFLAGS="-D_LARGEFILE64_SOURCE -D_FILE_OFFSET_BITS=64 -DNO_LIBUDEV"

# Use distroless as minimal base image to package the manager binary
# Refer to https://github.com/GoogleContainerTools/distroless for more details
#FROM gcr.io/distroless/static:nonroot
FROM public.ecr.aws/docker/library/alpine:latest
LABEL org.opencontainers.image.source=https://github.com/meshstor/meshstor-csi
WORKDIR /

RUN apk add --no-cache nvme-cli parted partx xfsprogs xfsprogs-extra blkid wipefs sfdisk iproute2-rdma iptables
COPY --from=builder /workspace/manager .
COPY --from=builder /workspace/meshstor-cleanup /usr/local/bin/meshstor-cleanup
COPY --from=builder /workspace/csi-client /usr/local/bin/csi-client
COPY --from=builder /workspace/mdadm/mdadm /sbin/mdadm
USER 65532:65532

ENTRYPOINT ["/manager"]
