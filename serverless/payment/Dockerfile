# ==============================================================================
# Standalone Numan Payment Serverless Image (Zero External Production Deps)
# Build context MUST be this directory only:
#   docker build -t numan-payment:test serverless/payment
# ==============================================================================
FROM golang:1.25-alpine AS builder

RUN apk add --no-cache ca-certificates tzdata

WORKDIR /src

COPY go.mod ./
RUN go mod download

COPY ["./cmd", "./cmd"]
COPY ./internal ./internal

# Pure-Go static binary with zero C runtime libraries and zero database/cache drivers.
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-w -s" -o /out/numan-payment ./cmd/payment \
    && chmod 0555 /out/numan-payment

# ==============================================================================
# Minimal Distroless Scratch Runtime (No shell, non-root UID/GID 10001, read-only rootfs ready)
# ==============================================================================
FROM scratch AS runtime

COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder /usr/share/zoneinfo /usr/share/zoneinfo
COPY --from=builder --chown=10001:10001 /out/numan-payment /app/numan-payment

WORKDIR /app

USER 10001:10001

EXPOSE 8080 9090

ENTRYPOINT ["/app/numan-payment"]
