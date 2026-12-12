# Numan Standalone Payment Gateway Service (`serverless/payment`)

Completely standalone, independently buildable and deployable European Payment Service Provider (PSP) isolation microservice (`numan-payment`).

## Isolation Guarantees

- **Own Go module:** `github.com/QuentinRegnier/numan-backend/serverless/payment` (`go 1.25.0`), **zero external dependencies** (pure Go standard library).
- **Zero parent coupling:** Does not import any package from `server/` and uses no `replace` directives. Verified automatically by `internal/auth/isolation_guard_test.go`.
- **Zero database / cache / user-auth access:** Never imports or receives credentials for PostgreSQL, MongoDB, Redis, MinIO, or JWT signing.
- **IBAN Privacy Boundary:** Raw IBANs are normalized, ISO 7064 mod-97 validated, hashed with a versioned keyed HMAC-SHA256 (`v1:<hex>`), and redacted from logs before crossing the boundary to `server/`.
- **Dual-Direction HMAC v1 Trust Boundary:** Direction 1 (`server -> payment`) and Direction 2 (`payment -> server`) enforce separate HMAC key rings, body SHA-256 verification, timestamp skew bounds, and bounded anti-replay nonce caching.

## Supported Providers

- `mock` (deterministic in-memory adapter with dual webhook secret rotation)
- `gocardless` (GoCardless REST API v2 + `Webhook-Signature` dual-secret verification)
- `mollie` (Mollie REST API v2 + optional `X-Mollie-Signature` + authoritative server-side `GET /payments/{id}` fetch)
- `novalnet` (Novalnet REST API v2 + `X-NN-Access-Key` + `X-Novalnet-Checksum` SHA-256 dual-secret verification)

## Build & Test

```bash
# Run unit tests standalone with race detector (no go.work required)
cd serverless/payment && GOWORK=off go test -race -v ./...

# Run go vet standalone
cd serverless/payment && GOWORK=off go vet ./...

# Build standalone container image using ONLY this directory as build context
docker build -t numan-payment:test serverless/payment
```

## Runtime Endpoints

### Main Port (`PORT`, default `8080`)
- `GET /healthz` — Liveness probe
- `GET /readyz` — Readiness probe (`503` when shutting down or active PSP unhealthy)
- `POST /webhooks/v1/{provider}` and `POST /webhooks/payment/{provider}` — Public PSP webhook intake (returns `200` ONLY after `server/` confirms durable commit; returns `503` on transient downstream errors)
- Direction-1 HMAC v1 authenticated internal command API:
  - `POST /internal/payment/v1/checkouts`
  - `POST /internal/payment/v1/mandates/cancel`
  - `POST /internal/payment/v1/refunds`
  - `POST /internal/payment/v1/status`
  - `GET /internal/payment/v1/providers/health`

### Metrics Port (`METRICS_PORT`, default `9090`)
- `GET /metrics` — Zero-dependency Prometheus text-format v0.0.4 metrics
