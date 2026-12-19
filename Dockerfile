# calmirror is a single static binary in a minimal runtime image with root CA
# certificates for HTTPS calls to CalDAV servers.
#
# CGO is disabled so buildx produces linux/amd64 and linux/arm64 cleanly.
# time/tzdata is embedded in the binary; alpine tzdata is also installed for
# standard container tooling.

# Stage 1: build
FROM golang:1.26-alpine AS builder

ARG TARGETOS=linux
ARG TARGETARCH
ARG VERSION=dev

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" \
    -o /calmirror ./cmd/calmirror

# Stage 2: runtime
FROM alpine:3.23

LABEL org.opencontainers.image.source="https://github.com/marriva/calmirror"
LABEL org.opencontainers.image.description="One-way CalDAV calendar mirror with built-in web UI and write-safety guards"
LABEL org.opencontainers.image.licenses="MIT"

# Run as non-root uid/gid 10001. Host bind-mounted directories must be owned by
# 10001:10001 so the first start can create config.yaml, accounts.json, etc.
RUN apk add --no-cache ca-certificates tzdata \
 && addgroup -S -g 10001 calmirror \
 && adduser -S -u 10001 -G calmirror -h /var/lib/calmirror -s /sbin/nologin calmirror \
 && mkdir -p /var/lib/calmirror /etc/calmirror \
 && chown 10001:10001 /var/lib/calmirror /etc/calmirror

COPY --from=builder /calmirror /calmirror

USER 10001:10001
EXPOSE 8088
ENTRYPOINT ["/calmirror"]
