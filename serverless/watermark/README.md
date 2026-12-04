# Numan Standalone Watermark Service (`serverless/watermark`)

Completely standalone, independently buildable and deployable zero-disk AVIF DCT/BCH5 watermarking microservice.

## Isolation Guarantees

- **Own Go module:** `github.com/QuentinRegnier/numan-backend/serverless/watermark` (`go.mod` + `go.sum`).
- **Zero parent coupling:** Does not import any package from `server/` and uses no `replace ../../...` directive. Builds cleanly when copied outside the repository by itself.
- **Zero database / client-auth access:** Receives **only** Ed25519 public verification keys (cannot mint capabilities), local worker-ingest credentials, read-only MinIO hot credentials, and `DATACENTER_ID`. Never receives PostgreSQL, MongoDB, Redis, JWT, or session HMAC secrets.
- **Zero-disk in-memory AVIF processing:** Source AVIF objects are read into bounded RAM, decoded, watermarked in the luminance DCT domain with a BCH(127, 92, t=5) 61-bit canonical ID, and re-encoded to AVIF in RAM.

## Build & Test

```bash
# Run unit tests standalone (no go.work required)
cd serverless/watermark && GOWORK=off go test -v ./...

# Build standalone container image using ONLY this directory as build context
docker build -t numan-watermark:test serverless/watermark
```

## Runtime Endpoints

- `GET /process?cap=<opaque-signed-capability>` (port `8080`, public via Traefik)
  - Enforces `GET` only, verifies Ed25519 (or optional HMAC-SHA256) capability signature, audience (`numan-watermark`), method, `iat`/`exp`, and safe object key.
  - Resolves canonical 61-bit `watermark_id` atomically via local `worker-ingest` (`POST /internal/watermark/v1/id-leases` + `POST /internal/watermark/v1/resolve`) before rendering; fails closed (`503`) if unavailable.
  - Always sets `Cache-Control: private, no-store` and `Referrer-Policy: no-referrer`.
- `GET /healthz` (port `8080`, liveness probe)
- `GET /readyz` (port `8080`, readiness probe; returns `503` during graceful shutdown)
- `GET /metrics` (port `9090`, internal Prometheus scrape endpoint)

## Required Environment Variables

| Variable | Description |
|---|---|
| `DATACENTER_ID` | Local datacenter identifier (e.g. `fr-par`), sent and enforced on every `worker-ingest` call |
| `WORKER_INGEST_URL` | Local ClusterIP worker-ingest endpoint (e.g. `http://worker-ingest:8081`) |
| `WATERMARK_CAPABILITY_ALG` | `ed25519` (default, recommended) or `hmac-sha256` |
| `WATERMARK_CAPABILITY_PUBLIC_KEYS` | Key ring `kid1:<base64-pub>,kid2:<base64-pub>` (for `ed25519`) |
| `WATERMARK_WORKER_INGEST_KEY_ID` | Active key ID for worker-ingest request signing |
| `WATERMARK_WORKER_INGEST_SECRET` / `WATERMARK_WORKER_INGEST_KEYS` | Dedicated secret for signing internal worker-ingest calls |
| `MINIO_ENDPOINT` | Local MinIO hot endpoint (e.g. `minio-hot:9000`) |
| `MINIO_BUCKET_NAME` | Source media bucket name |
| `WATERMARK_S3_ACCESS_KEY` / `WATERMARK_S3_SECRET_KEY` | Dedicated read-only S3 IAM credentials (`s3:GetObject` only) |
