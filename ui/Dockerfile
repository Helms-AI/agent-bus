# Multi-stage portable Agent Bus Web UI image.
# Zero runtime npm dependencies in the Node bridge; static Preact/Vite assets built cleanly in stage 1.
ARG AGENT_BUS_IMAGE=ghcr.io/helms-ai/agent-bus:v2.12.2@sha256:e3d8cdf245c5c201a764939e42718fcc6fdb00c4b8ff148fbc317564454f92ea
FROM ${AGENT_BUS_IMAGE} AS bus

FROM node:22-alpine AS builder
WORKDIR /build
COPY package.json package-lock.json .npmrc ./
# @helms-ai/tokens and @helms-ai/ui come from GitHub Packages. The token is a
# build secret, so it never lands in an image layer.
RUN --mount=type=secret,id=npm_token \
    NODE_AUTH_TOKEN="$(cat /run/secrets/npm_token 2>/dev/null || true)" npm ci
COPY tsconfig.json tsconfig.server.json vite.config.ts index.html ./
COPY public ./public
COPY src ./src
COPY server ./server
RUN npm run typecheck && npm run build

FROM node:22-alpine AS runtime
COPY --from=bus /usr/local/bin/agent-bus /usr/local/bin/agent-bus
WORKDIR /app
COPY --from=builder /build/dist/server /app/server
COPY --from=builder /build/dist/public /app/public
RUN printf '{"type":"module"}\n' > /app/package.json && \
    mkdir -p /tmp/ui-state && \
    chown -R 65532:65532 /app /tmp/ui-state

USER 65532:65532
ENV PORT=4173 \
    HOST=0.0.0.0 \
    HOME=/tmp/ui-state \
    AGENT_BUS_BIN=/usr/local/bin/agent-bus \
    AGENT_BUS_UI_MODE=readonly \
    AGENT_BUS_UI_PUBLIC_DIR=/app/public

EXPOSE 4173
HEALTHCHECK --interval=15s --timeout=5s --start-period=5s --retries=3 \
  CMD ["node", "-e", "fetch('http://127.0.0.1:' + (process.env.PORT || 4173) + '/api/health').then(r => process.exit(r.ok ? 0 : 1)).catch(() => process.exit(1))"]

CMD ["node", "/app/server/index.js"]
