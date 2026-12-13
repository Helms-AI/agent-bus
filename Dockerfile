# Multi-stage hardened non-root polyglot OCI image for agent-bus v2.5+
# Bundles the static Go binary alongside Node 24 LTS and Python 3 so the built-in
# ExtensionSupervisor can run Go/native, Node.js, and Python extensions out of the box.
# For minimal Go-only deployments without polyglot runtimes, see deploy/Dockerfile.distroless.
FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS builder

ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG VERSION=2.8.2
ARG WIRE_VERSION=1.4.0
ARG MIN_PLUGIN_VERSION=2.0.0
ARG CHANNEL=stable
ARG COMMIT=""

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download

COPY cmd/ cmd/
COPY internal/ internal/

RUN mkdir -p /out /data && chown 65532:65532 /data && \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -trimpath \
      -ldflags="-s -w -X github.com/Helms-AI/agent-bus/internal/version.Version=${VERSION} -X github.com/Helms-AI/agent-bus/internal/version.WireVersion=${WIRE_VERSION} -X github.com/Helms-AI/agent-bus/internal/version.MinPluginVersion=${MIN_PLUGIN_VERSION} -X github.com/Helms-AI/agent-bus/internal/version.Channel=${CHANNEL} -X github.com/Helms-AI/agent-bus/internal/version.Commit=${COMMIT}" \
      -o /out/agent-bus ./cmd/agent-bus

FROM node:24-bookworm-slim

RUN apt-get update && \
    apt-get install -y --no-install-recommends ca-certificates python3 && \
    rm -rf /var/lib/apt/lists/* && \
    groupadd --gid 65532 nonroot && \
    useradd --uid 65532 --gid 65532 --home-dir /data --shell /usr/sbin/nologin --no-create-home nonroot && \
    mkdir -p /data && chown 65532:65532 /data

COPY --from=builder /out/agent-bus /usr/local/bin/agent-bus
COPY --from=builder --chown=65532:65532 /data /data

ENV HOME=/data \
    AGENT_BUS_ROOT=/data

WORKDIR /data
VOLUME ["/data"]
EXPOSE 4222

USER 65532:65532

HEALTHCHECK --interval=15s --timeout=5s --start-period=5s --retries=3 \
  CMD ["/usr/local/bin/agent-bus", "service", "status", "--healthy", "--root", "/data", "--json"]

ENTRYPOINT ["/usr/local/bin/agent-bus"]
CMD ["service", "run", "--foreground", "--host", "0.0.0.0"]
