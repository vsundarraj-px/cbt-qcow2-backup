# syntax=docker/dockerfile:1

# go.mod declares `go 1.26.0`, so the builder must be >= 1.26 or `go build` fails
# with a toolchain error before it compiles anything.
FROM golang:1.26 AS build
WORKDIR /src
COPY go.mod go.sum* ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" \
        -o /out/cbt-backup ./cmd/cbt-backup

# qemu-img and qemu-nbd must be present at runtime. On RHEL/UBI the `qemu-img`
# RPM ships both binaries -- but UBI's own repos do NOT carry it (qemu-img lives
# in the subscription-gated RHEL AppStream). So we add the public, RHEL-9-ABI-
# compatible CentOS Stream 9 repos and install qemu-img from there.
FROM registry.access.redhat.com/ubi9-minimal:latest
# Canonical path, if the short name above does not resolve in your registry:
#   registry.access.redhat.com/ubi9/ubi-minimal:latest

RUN rpm --import https://www.centos.org/keys/RPM-GPG-KEY-CentOS-Official-SHA256 \
 && printf '%s\n' \
      '[centos9-baseos]' \
      'name=CentOS Stream 9 - BaseOS' \
      'baseurl=https://mirror.stream.centos.org/9-stream/BaseOS/$basearch/os/' \
      'gpgcheck=1' \
      'gpgkey=https://www.centos.org/keys/RPM-GPG-KEY-CentOS-Official-SHA256' \
      'enabled=1' \
      '[centos9-appstream]' \
      'name=CentOS Stream 9 - AppStream' \
      'baseurl=https://mirror.stream.centos.org/9-stream/AppStream/$basearch/os/' \
      'gpgcheck=1' \
      'gpgkey=https://www.centos.org/keys/RPM-GPG-KEY-CentOS-Official-SHA256' \
      'enabled=1' \
      > /etc/yum.repos.d/centos9-stream.repo \
 && microdnf install -y qemu-img ca-certificates \
 && microdnf clean all \
 && rm -rf /var/cache/dnf /var/cache/yum /etc/yum.repos.d/centos9-stream.repo

# Fail the build rather than discover at 3am that the base image shipped a qemu
# too old to honour NBD_CMD_FLAG_NO_HOLE. See research.md R3. Parse ONLY the
# first line's version token: the copyright line's third field ("2003-2025")
# would otherwise be string-compared and spuriously trip the guard.
RUN qemu-img --version && qemu-nbd --version \
 && qemu-img --version | head -n1 | awk '{print $3}' \
      | awk -F. '{ if ($1 < 6 || ($1 == 6 && $2 < 2)) { print "qemu " $0 " too old; need >= 6.2"; exit 1 } }'

COPY --from=build /out/cbt-backup /usr/local/bin/cbt-backup

# The kubelet creates block device nodes owned by root, and fsGroup does not
# apply to block volumes, so a non-root UID cannot open /data. This is the one
# privilege concession; everything else is dropped in the pod securityContext.
USER 0

ENTRYPOINT ["/usr/local/bin/cbt-backup"]
