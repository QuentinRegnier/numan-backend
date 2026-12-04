# ==============================================================================
# Standalone Numan Watermark Serverless Image
# Build context MUST be this directory only:
#   docker build -t numan-watermark:test serverless/watermark
# ==============================================================================
FROM golang:1.25-alpine AS builder

RUN apk add --no-cache ca-certificates

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY cmd ./cmd
COPY internal ./internal

# Pure-Go build (gen2brain/avif runs via wazero/purego with CGO_ENABLED=0),
# yielding a minimal static binary with zero C runtime libraries.
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-w -s" -o /out/numan-watermark ./cmd/watermark

# ==============================================================================
# Minimal Production Runtime (Non-root UID/GID 10001, read-only rootfs ready)
# ==============================================================================
FROM alpine:3.21 AS runtime

RUN apk add --no-cache ca-certificates tzdata \
    && addgroup -g 10001 -S numan \
    && adduser -u 10001 -S -G numan -H -s /sbin/nologin numan

WORKDIR /app

COPY --from=builder --chown=10001:10001 /out/numan-watermark ./numan-watermark
RUN chmod 0555 /app/numan-watermark

USER 10001:10001

EXPOSE 8080 9090

ENTRYPOINT ["./numan-watermark"]
