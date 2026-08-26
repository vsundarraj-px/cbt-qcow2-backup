# syntax=docker/dockerfile:1

FROM golang:1.24 AS build
WORKDIR /src
COPY go.mod go.sum* ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" \
        -o /out/cbt-backup ./cmd/cbt-backup

# qemu-img and qemu-nbd must be present at runtime. Distroless has no package
# manager and no qemu, so we use a slim Debian and install only qemu-utils.
FROM debian:bookworm-slim

RUN apt-get update \
 && apt-get install -y --no-install-recommends qemu-utils ca-certificates \
 && rm -rf /var/lib/apt/lists/*

# Fail the build rather than discover at 3am that the base image shipped a qemu
# too old to honour NBD_CMD_FLAG_NO_HOLE. See research.md R3.
RUN qemu-img --version && qemu-nbd --version \
 && qemu-img --version | awk '{print $3}' | awk -F. '$1 < 6 || ($1 == 6 && $2 < 2) { exit 1 }'

COPY --from=build /out/cbt-backup /usr/local/bin/cbt-backup

# The kubelet creates block device nodes owned by root, and fsGroup does not
# apply to block volumes, so a non-root UID cannot open /data. This is the one
# privilege concession; everything else is dropped in the pod securityContext.
USER 0

ENTRYPOINT ["/usr/local/bin/cbt-backup"]
