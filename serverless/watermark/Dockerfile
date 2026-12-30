# ==============================================================================
# Standalone Numan Watermark Serverless Image
# Build context MUST be this directory only:
#   docker build -t numan-watermark:test serverless/watermark
# ==============================================================================
FROM golang:1.25-alpine AS builder

RUN apk add --no-cache gcc musl-dev ca-certificates

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY ["cmd", "./cmd"]
COPY internal ./internal

# Dynamic-binary build (CGO_ENABLED=1) so gen2brain/avif loads native libavif.so via purego
# instead of falling back to the wazero WASM runtime.
RUN CGO_ENABLED=1 GOOS=linux go build -trimpath -ldflags="-w -s" -o /out/numan-watermark ./cmd/watermark

# ==============================================================================
# Minimal Production Runtime (Non-root UID/GID 10001, read-only rootfs ready)
# ==============================================================================
FROM alpine:3.21 AS runtime

RUN apk add --no-cache libavif ca-certificates tzdata \
    && find /usr/lib -maxdepth 1 -name 'libavif.so.*' -exec ln -sf {} /usr/lib/libavif.so \; \
    && addgroup -g 10001 -S numan \
    && adduser -u 10001 -S -G numan -H -s /sbin/nologin numan

WORKDIR /app

COPY --from=builder --chown=10001:10001 /out/numan-watermark ./numan-watermark
RUN chmod 0555 /app/numan-watermark

USER 10001:10001

EXPOSE 8080 9090

ENTRYPOINT ["./numan-watermark"]
