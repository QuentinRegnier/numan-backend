# ==========================================
# Numan Main Backend Server Image (server/)
# Note: The standalone watermark serverless image lives at:
#   serverless/watermark/Dockerfile
#   docker build -t numan-watermark:<tag> serverless/watermark
# ==========================================

# 1. BASE (Go 1.25 + CGo toolchain for server/)
FROM golang:1.25-alpine AS base

RUN apk add --no-cache gcc musl-dev libwebp-dev ca-certificates

WORKDIR /app

# Live-reload for the dev target only
RUN go install github.com/air-verse/air@latest

COPY server/go.mod server/go.sum ./
RUN go mod download

# 2. DEV (Local development with Air hot-reload)
FROM base AS dev

CMD ["air", "-c", "/repo/.air.toml"]

# 3. BUILDER-PROD (Compiles server/cmd/api -> numan and server/cmd/admin -> numan-admin)
FROM base AS builder-prod

COPY server/ .

RUN CGO_ENABLED=1 GOOS=linux go build -tags go_json -ldflags="-w -s" -o numan ./cmd/api \
    && CGO_ENABLED=0 GOOS=linux go build -tags go_json -ldflags="-w -s" -o numan-admin ./cmd/admin

# 4. PROD (Minimal non-root UID 10001 runtime image — API, WebSocket, Worker, Scheduler)
# Build: docker build --target prod -t <registry>/numan-api:<tag> .
FROM alpine:3.21 AS prod

RUN apk add --no-cache libwebp libavif ca-certificates tzdata \
    && find /usr/lib -maxdepth 1 -name 'libavif.so.*' -exec ln -sf {} /usr/lib/libavif.so \; \
    && addgroup -g 10001 -S numan \
    && adduser -u 10001 -S -G numan -H -s /sbin/nologin numan

WORKDIR /app

COPY --from=builder-prod --chown=10001:10001 /app/numan ./numan
COPY --from=builder-prod --chown=10001:10001 /app/numan-admin ./numan-admin
COPY --from=builder-prod --chown=10001:10001 /app/docs ./docs
COPY --from=builder-prod --chown=10001:10001 /app/docs.html ./docs.html
RUN chmod 0555 /app/numan /app/numan-admin

ENV GIN_MODE=release
USER 10001:10001
EXPOSE 8080 8081 9090

CMD ["./numan"]
