# Copyright Mykola Marzhan 2025, 2026
# SPDX-License-Identifier: Apache-2.0

FROM golang:alpine AS builder
COPY timestamp-writer.go /build/timestamp-writer.go
RUN go build -o /timestamp-writer /build/timestamp-writer.go

FROM alpine:latest
LABEL org.opencontainers.image.source https://github.com/meshstor/meshstor-csi

RUN set -ex \
    && echo "http://dl-cdn.alpinelinux.org/alpine/edge/main" >> /etc/apk/repositories \
    && echo "http://dl-cdn.alpinelinux.org/alpine/edge/testing" >> /etc/apk/repositories \
    && echo "http://dl-cdn.alpinelinux.org/alpine/edge/community" >> /etc/apk/repositories \
    && apk update \
    && apk upgrade \
    && apk add --no-cache fio curl wget bash util-linux vim git parted sgdisk strace \
           tcptraceroute bind-tools ethtool file iperf3 iptables jq mtr netcat-openbsd \
           nmap nmap-nping socat tcpdump speedtest-cli

COPY --from=builder /timestamp-writer /usr/local/bin/timestamp-writer

USER root
WORKDIR /root
ENV HOSTNAME netshoot
RUN chmod -R g=u /root

CMD ["bash"]
